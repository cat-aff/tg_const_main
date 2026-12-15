package metrics

import (
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"golang.org/x/sync/singleflight"
)

type snapshot struct {
	End       string    `bson:"end"`
	UpdatedAt time.Time `bson:"updatedAt"`
	Reports   doc       `bson:"reports"`
}

type overviewCache struct {
	current atomic.Pointer[snapshot]
	load    singleflight.Group
}

func (s *service) restore(ctx context.Context) {
	if s.overview.current.Load() != nil {
		return
	}
	s.overview.load.Do("restore", func() (any, error) {
		var saved snapshot
		ctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if err := s.db.Collection("admin_overview_cache").FindOne(ctx, doc{"_id": "overview"}).Decode(&saved); err == nil {
			s.overview.current.CompareAndSwap(nil, &saved)
		}
		return nil, nil
	})
}

func (s *service) refresh(ctx context.Context, end string) (*snapshot, error) {
	result, err, _ := s.overview.load.Do(end, func() (any, error) {
		data, err := s.reports.Overview(ctx, end)
		if err != nil {
			return nil, err
		}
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
		s.overview.current.Store(saved)
		writeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		_, _ = s.db.Collection("admin_overview_cache").ReplaceOne(writeCtx, doc{"_id": "overview"}, saved, options.Replace().SetUpsert(true))
		return saved, nil
	})
	if err != nil {
		return nil, err
	}
	return result.(*snapshot), nil
}

func (s *service) refreshLoop(ctx context.Context) {
	s.restore(ctx)
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for ctx.Err() == nil {
		_, _ = s.refresh(ctx, time.Now().UTC().Format(time.DateOnly))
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
