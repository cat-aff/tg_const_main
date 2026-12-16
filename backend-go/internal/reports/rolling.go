package reports

import (
	"context"
	"time"
)

// Reconcile closed days periodically to pick up delayed imports, corrections
// and deletions. Today's data is always replaced in full, never added twice.
const reconcileAfter = 10 * time.Minute

type visitor struct {
	Bot  string `bson:"botId"`
	User int64  `bson:"userId"`
}

type visit struct {
	Visitor visitor   `bson:"_id"`
	Latest  time.Time `bson:"lastSeen"`
}

// RollingOverview belongs to one worker loop. Only the aggregated reports
// leave that process, never the set of Telegram IDs.
type RollingOverview struct {
	source   *Service
	built    time.Time
	daily    []Day
	lastSeen map[visitor]time.Time
	counts   [len(periods)]int64
}

func (s *Service) Rolling() *RollingOverview { return &RollingOverview{source: s} }

func (r *RollingOverview) Refresh(ctx context.Context, now time.Time) (map[string]Report, error) {
	today := now.UTC().Truncate(24 * time.Hour)
	var starts [len(periods)]time.Time
	for i, n := range periods {
		starts[i] = today.AddDate(0, 0, 1-n)
	}
	if r.built.Before(today) || now.Before(r.built) || now.Sub(r.built) >= reconcileAfter {
		var closed []visit
		days, err := r.source.totals(ctx, starts[len(starts)-1], today.AddDate(0, 0, -1), "", &closed, visitorGroup())
		if err != nil {
			return nil, err
		}
		r.build(now, days, closed, starts)
	}
	var live []visit
	daily, err := r.source.totals(ctx, today, today, "", &live, visitorGroup())
	if err != nil {
		return nil, err
	}
	counts := r.counts
	for _, row := range live {
		last := r.lastSeen[row.Visitor]
		for i, start := range starts {
			if last.Before(start) {
				counts[i]++
			}
		}
	}
	data := snapshot{daily: merge(r.daily, daily)}
	result := make(map[string]Report, len(periods))
	for i, start := range starts {
		key := start.Format(time.DateOnly)
		report := data.report(key)
		report.Active = counts[i]
		result[key] = report
	}
	return result, nil
}

func (r *RollingOverview) build(now time.Time, days []Day, closed []visit, starts [len(periods)]time.Time) {
	r.built = now
	r.daily = days
	r.lastSeen = make(map[visitor]time.Time, len(closed))
	r.counts = [len(periods)]int64{}
	for _, row := range closed {
		r.lastSeen[row.Visitor] = row.Latest
		for i, start := range starts {
			if !row.Latest.Before(start) {
				r.counts[i]++
			}
		}
	}
}
