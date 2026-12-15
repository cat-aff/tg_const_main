// Package reports calculates the same UTC snapshots as demo/server/snapshot-summary.js.
// The Node caller owns caching so both report engines can share a saved snapshot.
package reports

import (
	"context"
	"errors"
	"sort"
	"time"
	"unicode/utf16"

	"go.mongodb.org/mongo-driver/v2/mongo"
)

var ErrInvalidPeriod = errors.New("Некорректный период статистики.")

type Day struct {
	When     string `json:"when" bson:"_id"`
	Active   int64  `json:"active" bson:"active"`
	Starts   int64  `json:"starts" bson:"starts"`
	Clicks   int64  `json:"clicks" bson:"clicks"`
	Quizzes  int64  `json:"quizzes" bson:"quizzes"`
	Vouchers int64  `json:"vouchers" bson:"vouchers"`
}

type Report struct {
	Active   int64 `json:"active"`
	Attempts int64 `json:"attempts"`
	Vouchers int64 `json:"vouchers"`
	Daily    []Day `json:"daily"`
}

type Service struct{ db *mongo.Database }

func New(db *mongo.Database) *Service { return &Service{db: db} }

// JavaScript measures the 100-character limit in UTF-16 code units.
func validBotID(bot string) bool {
	remaining := 100
	for _, r := range bot {
		remaining -= utf16.RuneLen(r)
		if remaining < 0 {
			return false
		}
	}
	return true
}

func parseWindow(start, end, bot string) (time.Time, time.Time, error) {
	first, err := time.Parse(time.DateOnly, start)
	if err != nil {
		return time.Time{}, time.Time{}, ErrInvalidPeriod
	}
	last, err := time.Parse(time.DateOnly, end)

	if err != nil || last.Before(first) || last.Sub(first) > 365*24*time.Hour || !validBotID(bot) {
		return time.Time{}, time.Time{}, ErrInvalidPeriod
	}
	return first, last, nil
}

func (s *Service) Summary(ctx context.Context, start, end, bot string) (Report, error) {
	first, last, err := parseWindow(start, end, bot)
	if err != nil {
		return Report{}, err
	}
	data, err := s.load(ctx, first, last, bot, false)
	if err != nil {
		return Report{}, err
	}
	return data.report(start), nil
}

var periods = [...]int{7, 14, 30}

func (s *Service) Overview(ctx context.Context, end string) (map[string]Report, error) {
	last, err := time.Parse(time.DateOnly, end)
	if err != nil {
		return nil, ErrInvalidPeriod
	}
	first := last.AddDate(0, 0, 1-periods[len(periods)-1])
	data, err := s.load(ctx, first, last, "", true)
	if err != nil {
		return nil, err
	}
	return data.presets(last), nil
}

func (data snapshot) presets(last time.Time) map[string]Report {
	reports := make(map[string]Report, len(periods))
	for _, days := range periods {
		start := last.AddDate(0, 0, 1-days).Format(time.DateOnly)
		reports[start] = data.report(start)
	}
	return reports
}

type audienceCount struct {
	When  string `bson:"_id"`
	Count int64  `bson:"count"`
}

type snapshot struct {
	daily    []Day
	audience []audienceCount
}

func (s snapshot) report(start string) Report {
	result := Report{Daily: make([]Day, 0, len(s.daily))}
	// Summary counts the whole range in one row. Presets split this count by
	// the last day a bot/user pair appeared, never by summing daily actives.
	for _, row := range s.audience {
		if row.When == "" || row.When >= start {
			result.Active += row.Count
		}
	}
	for _, row := range s.daily {
		if row.When < start {
			continue
		}
		result.Daily = append(result.Daily, row)
		result.Attempts += row.Quizzes
		result.Vouchers += row.Vouchers
	}
	return result
}

func merge(sources ...[]Day) []Day {
	byDate := make(map[string]Day)
	for _, rows := range sources {
		for _, row := range rows {
			dst := byDate[row.When]
			dst.When = row.When
			dst.Active += row.Active
			dst.Starts += row.Starts
			dst.Clicks += row.Clicks
			dst.Quizzes += row.Quizzes
			dst.Vouchers += row.Vouchers
			byDate[row.When] = dst
		}
	}
	days := make([]Day, 0, len(byDate))
	for _, day := range byDate {
		days = append(days, day)
	}
	sort.Slice(days, func(i, j int) bool { return days[i].When < days[j].When })
	return days
}
