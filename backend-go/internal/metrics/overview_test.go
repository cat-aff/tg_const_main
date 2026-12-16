package metrics

import (
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"brandbot/internal/reports"
	"brandbot/internal/schema"
)

func TestIncrementalDashboard(t *testing.T) {
	db := disposableDB(t)
	ctx := t.Context()
	if err := schema.Ensure(ctx, db); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 15, 23, 40, 0, 0, time.UTC)
	day := func(offset int) time.Time { return now.Truncate(24*time.Hour).AddDate(0, 0, offset) }
	add := func(collection string, row doc) {
		if _, err := db.Collection(collection).InsertOne(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	for _, offset := range []int{-30, -29, -14, -13, -7, -6, -1, 0, 1} {
		for _, bot := range []string{"a", "b"} {
			// A returning user, a new one and one alternating between bots.
			for _, id := range []int{7, 100 + offset, 1000 + (offset+30)%3} {
				add("dailyuseractivities", doc{"botId": bot, "date": day(offset), "userId": id})
			}
			add("dailyactivitystats", doc{"botId": bot, "date": day(offset), "activeUsers": 3, "totalCommands": 10, "totalButtonClicks": 5})
			add("quizstats", doc{"botId": bot, "completedAt": day(offset), "userId": 100 + offset, "blockId": "q"})
			add("promocodes", doc{"botId": bot, "activatedAt": day(offset), "activated": offset%2 == 0})
		}
	}
	source := reports.New(db)
	worker := source.Rolling()
	compare := func(at time.Time) {
		t.Helper()
		result, err := worker.Refresh(ctx, at)
		if err != nil {
			t.Fatal(err)
		}
		original, err := source.Overview(ctx, at.UTC().Format(time.DateOnly))
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(original, result) {
			t.Fatalf("diverged at %v: %v vs %v", at, result, original)
		}
	}
	compare(now)
	add("dailyuseractivities", doc{"botId": "a", "userId": 95, "date": day(0)})
	add("dailyuseractivities", doc{"botId": "b", "userId": 71, "date": day(0)})
	add("loyaltypromocodes", doc{"botId": "a", "activated": true, "activatedAt": now})
	compare(now.Add(time.Minute))
	if _, err := db.Collection("dailyuseractivities").DeleteMany(ctx, doc{"date": day(0)}); err != nil {
		t.Fatal(err)
	}
	compare(now.Add(2 * time.Minute))
	// Corrections for sealed days appear at the next reconciliation.
	if _, err := db.Collection("dailyuseractivities").DeleteMany(ctx, doc{"date": day(-13)}); err != nil {
		t.Fatal(err)
	}
	add("triviastats", doc{"botId": "b", "completedAt": day(-1)})
	compare(now.Add(16 * time.Minute))
	compare(now.Add(20 * time.Minute))
	compare(now.Add(21 * time.Minute))
}

func TestCrossProcessDashboard(t *testing.T) {
	db := disposableDB(t)
	ctx := t.Context()
	today := time.Now().UTC().Truncate(24 * time.Hour)
	start, end := today.AddDate(0, 0, -6).Format(time.DateOnly), today.Format(time.DateOnly)
	worker := service{db: db, reports: reports.New(db)}
	api := service{db: db, reports: reports.New(db)}
	req := httptest.NewRequestWithContext(ctx, "GET", "/api/studio/reports/overview?start="+start+"&end="+end, nil)
	check := func(expected int64) {
		t.Helper()
		data, err := api.dashboard(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(data)
		var got reports.Report
		if err != nil || json.Unmarshal(raw, &got) != nil || got.Active != expected {
			t.Fatalf("got %s, expected active=%d", raw, expected)
		}
	}
	check(0)
	if _, err := db.Collection("dailyuseractivities").InsertOne(ctx, doc{"botId": "b", "date": today, "userId": 123}); err != nil {
		t.Fatal(err)
	}
	rolling := worker.reports.Rolling()
	next, err := rolling.Refresh(ctx, today)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = worker.publish(ctx, end, next); err != nil {
		t.Fatal(err)
	}
	api.overview.pollAfter.Store(0)
	check(1)
	// A read that began before this update may finish afterwards.
	api.overview.accept(&snapshot{End: end, UpdatedAt: time.Now().Add(-time.Minute), Reports: doc{start: doc{"active": 99}}})
	check(1)
}
