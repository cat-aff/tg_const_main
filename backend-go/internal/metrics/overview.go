package metrics

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"sync/atomic"
	"time"

	"brandbot/internal/reports"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"golang.org/x/sync/singleflight"
)

type snapshot struct {
	End       string    `bson:"end"`
	UpdatedAt time.Time `bson:"updatedAt"`
	Reports   doc       `bson:"reports"`
}

type overviewCache struct {
	current   atomic.Pointer[snapshot]
	pollAfter atomic.Int64
	load      singleflight.Group
}

// The worker and HTTP server may be different processes. Poll the shared
// snapshot at most once per five seconds while the dashboard is being used.
// Concurrent requests keep serving the last good frame during this read.
func (s *service) restore(ctx context.Context) {
	now := time.Now().Unix()
	next := s.overview.pollAfter.Load()
	if s.overview.current.Load() != nil && (now < next || !s.overview.pollAfter.CompareAndSwap(next, now+5)) {
		return
	}
	s.overview.load.Do("restore", func() (any, error) {
		ctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		var saved snapshot
		if err := s.db.Collection("admin_overview_cache").FindOne(ctx, doc{"_id": "overview"}).Decode(&saved); err == nil {
			s.overview.accept(&saved)
			s.overview.pollAfter.Store(now + 5)
		}
		return nil, nil
	})
}

func (cache *overviewCache) accept(saved *snapshot) {
	for {
		old := cache.current.Load()
		if old != nil && !old.UpdatedAt.Before(saved.UpdatedAt) {
			return
		}
		if cache.current.CompareAndSwap(old, saved) {
			return
		}
	}
}

// Cold start and worker outage fallback. Coalesce all three preset periods
// into one scan, independent of the first browser's disconnect.
func (s *service) refresh(ctx context.Context, end string) (*snapshot, error) {
	result, err, _ := s.overview.load.Do(end, func() (any, error) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 14*time.Second)
		defer cancel()
		data, err := s.reports.Overview(ctx, end)
		if err != nil {
			return nil, err
		}
		return s.publish(ctx, end, data)
	})
	if err != nil {
		return nil, err
	}
	return result.(*snapshot), nil
}

func (s *service) publish(ctx context.Context, end string, data map[string]reports.Report) (*snapshot, error) {
	// Keep the original cache document readable by Node. The aggregation
	// decoder in reports.Day calls its date "_id", the persisted API uses "when".
	raw, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	saved := &snapshot{End: end, UpdatedAt: time.Now().UTC()}
	if err = json.Unmarshal(raw, &saved.Reports); err != nil {
		return nil, err
	}
	s.overview.accept(saved)
	writeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, err = s.db.Collection("admin_overview_cache").ReplaceOne(writeCtx, doc{"_id": "overview"}, saved, options.Replace().SetUpsert(true))
	if err != nil && ctx.Err() == nil {
		log.Printf("dashboard cache write failed (%T)", err)
	}
	return saved, nil
}

func (s *service) refreshLoop(ctx context.Context) {
	rolling := s.reports.Rolling()
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for ctx.Err() == nil {
		now := time.Now().UTC()
		data, err := rolling.Refresh(ctx, now)
		if err == nil {
			_, err = s.publish(ctx, now.Format(time.DateOnly), data)
		}
		if err != nil && ctx.Err() == nil {
			log.Printf("dashboard refresh failed (%T)", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func preset(start, end string, now time.Time) bool {
	now = now.UTC()
	if end != now.Format(time.DateOnly) {
		return false
	}
	for _, days := range []int{7, 14, 30} {
		if start == now.AddDate(0, 0, 1-days).Format(time.DateOnly) {
			return true
		}
	}
	return false
}

func (s *service) dashboard(r *http.Request) (any, error) {
	q := r.URL.Query()
	start, end := q.Get("start"), q.Get("end")
	if _, err := dateRange(q); err != nil {
		return nil, err
	}
	if !preset(start, end, time.Now()) {
		return s.reports.Summary(r.Context(), start, end, "")
	}
	s.restore(r.Context())
	saved := s.overview.current.Load()
	if saved != nil && saved.End == end && saved.Reports[start] != nil && time.Since(saved.UpdatedAt) <= 10*time.Minute {
		return saved.Reports[start], nil
	}
	updated, err := s.refresh(r.Context(), end)
	if err != nil {
		return nil, err
	}
	if report := updated.Reports[start]; report != nil {
		return report, nil
	}
	return s.reports.Summary(r.Context(), start, end, "")
}
