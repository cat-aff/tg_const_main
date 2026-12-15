package reports

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestWindow(t *testing.T) {
	for _, test := range []struct{ start, end, bot string }{
		{"2026-02-30", "2026-03-01", ""},
		{"2026-01-03", "2026-1-07", ""},
		{"2026-01-01", "2026-01-02T00:00:00Z", ""},
		{"2026-01-02", "2026-01-01", ""},
		{"2024-01-01", "2025-01-01", ""},
		{"2026-01-01", "2026-01-01", strings.Repeat("🎁", 50) + "1"},
	} {
		_, err := New(nil).Summary(context.Background(), test.start, test.end, test.bot)
		if !errors.Is(err, ErrInvalidPeriod) {
			t.Fatalf("expected invalid window for %+v, got %v", test, err)
		}
	}
	if _, err := New(nil).Overview(context.Background(), ""); !errors.Is(err, ErrInvalidPeriod) {
		t.Fatalf("empty overview date: %v", err)
	}
	first, last, err := parseWindow("2024-02-29", "2025-02-28", strings.Repeat("🎁", 50))
	if err != nil || first.Location() != time.UTC || last.Sub(first) != 365*24*time.Hour {
		t.Fatalf("UTC window: %v to %v, %v", first, last, err)
	}
}

func TestSummary(t *testing.T) {
	const first = "2026-12-08"
	const last = "2026-12-09"
	data := snapshot{
		daily: merge(
			[]Day{{When: last, Active: 80, Starts: 58, Clicks: 100}},
			[]Day{{When: last, Quizzes: 12}},
			[]Day{{When: last, Quizzes: 2}},
			[]Day{{When: last, Vouchers: 4}},
			[]Day{{When: first, Vouchers: 1}, {When: last, Vouchers: 8}},
		),
		audience: []audienceCount{{Count: 90}},
	}
	want := Report{Active: 90, Attempts: 14, Vouchers: 13, Daily: []Day{
		{When: first, Vouchers: 1}, {When: last, Active: 80, Starts: 58, Clicks: 100, Quizzes: 14, Vouchers: 12},
	}}
	if got := data.report(first); !reflect.DeepEqual(got, want) {
		t.Fatalf("summary: %+v", got)
	}
	empty, err := json.Marshal(snapshot{}.report(first))
	if err != nil || string(empty) != `{"active":0,"attempts":0,"vouchers":0,"daily":[]}` {
		t.Fatalf("empty report: %s (%v)", empty, err)
	}
}

func TestOverview(t *testing.T) {
	end := time.Date(2026, 1, 7, 0, 0, 0, 0, time.UTC)
	data := snapshot{
		daily: []Day{
			{When: "2025-12-09", Active: 10, Quizzes: 1},
			{When: "2025-12-25", Active: 10, Vouchers: 1},
			{When: "2026-01-01", Active: 10, Quizzes: 3, Vouchers: 4},
		},
		audience: []audienceCount{{"2025-12-09", 1}, {"2025-12-25", 2}, {"2026-01-01", 4}, {"2026-01-07", 8}},
	}
	reports := data.presets(end)
	if len(reports) != 3 {
		t.Fatal(reports)
	}
	for _, test := range []struct {
		start                      string
		active, attempts, vouchers int64
		days                       int
	}{
		{"2025-12-09", 15, 4, 5, 3},
		{"2025-12-25", 14, 3, 5, 2},
		{"2026-01-01", 12, 3, 4, 1},
	} {
		got := reports[test.start]
		if got.Active != test.active || got.Attempts != test.attempts || got.Vouchers != test.vouchers || len(got.Daily) != test.days {
			t.Fatalf("window starting %s: %+v", test.start, got)
		}
	}
}
