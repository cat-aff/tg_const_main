package metrics

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"brandbot/internal/reports"
	"brandbot/internal/schema"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// Match production query shapes using synthetic data only. This includes
// repeat users, multiple bots for a Telegram ID, and 30 days of reward data.
func seedOverview(t *testing.T, db *mongo.Database, today time.Time) {
	t.Helper()
	for offset := range 30 {
		stamp := today.AddDate(0, 0, -offset)
		batches := map[string][]doc{}
		add := func(name string, data doc) { batches[name] = append(batches[name], data) }
		for b := range 12 {
			bot := fmt.Sprint(100 + b)
			add("dailyactivitystats", doc{"botId": bot, "date": stamp, "activeUsers": 100, "totalCommands": 240, "totalButtonClicks": 500})
			for i := range 100 {
				user := 100000 + i + 25*offset
				add("dailyuseractivities", doc{"botId": bot, "date": stamp, "userId": user})
				code := fmt.Sprintf("%d-%d", offset, i)
				if i%4 == 0 {
					add("quizstats", doc{"botId": bot, "userId": user, "blockId": code, "completedAt": stamp})
				}
				if i%10 == 0 {
					add("triviastats", doc{"botId": bot, "userId": user, "blockId": code, "completedAt": stamp})
				}
				if i%6 == 0 {
					add("promocodes", doc{"botId": bot, "activatedBy": user, "activated": true, "activatedAt": stamp, "code": code})
				}
				if i%2 == 0 {
					add("loyaltypromocodes", doc{"botId": bot, "activatedBy": user, "activated": true, "activatedAt": stamp, "period": "30", "code": code})
				}
			}
		}
		for name, batch := range batches {
			if _, err := db.Collection(name).InsertMany(t.Context(), batch); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func latency(times []time.Duration) string {
	slices.Sort(times)
	return fmt.Sprintf("n=%d p50=%v p95=%v max=%v", len(times), times[(len(times)-1)/2], times[(len(times)*95+99)/100-1], times[len(times)-1])
}

// Opt in with both METRICS_DISPOSABLE_MONGO=1 and METRICS_LOAD_TEST=1.
func TestOverviewLoad(t *testing.T) {
	if os.Getenv("METRICS_LOAD_TEST") != "1" {
		t.Skip("load test")
	}
	db := disposableDB(t)
	ctx := t.Context()
	if err := schema.Ensure(ctx, db); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	today := now.Truncate(24 * time.Hour)
	end := today.Format(time.DateOnly)
	seedOverview(t, db, today)
	source := reports.New(db)
	rolling := source.Rolling()
	original, err := source.Overview(ctx, end)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = rolling.Refresh(ctx, now); err != nil {
		t.Fatal(err)
	}
	var full, incremental []time.Duration
	for range 12 {
		start := time.Now()
		baseline, err := source.Overview(ctx, end)
		full = append(full, time.Since(start))
		if err != nil {
			t.Fatal(err)
		}
		start = time.Now()
		data, err := rolling.Refresh(ctx, now)
		incremental = append(incremental, time.Since(start))
		if err != nil || !reflect.DeepEqual(data, baseline) {
			t.Fatal("report mismatch", err)
		}
	}
	t.Log("full refresh:", latency(full))
	t.Log("incremental refresh:", latency(incremental))
	worker := service{db: db, reports: source}
	if _, err = worker.publish(ctx, end, original); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	Register(mux, db)
	server := httptest.NewServer(mux)
	defer server.Close()
	client := server.Client()
	client.Timeout = 3 * time.Second
	const readers, requests = 64, 64
	const writes = 200
	durations := make([]time.Duration, readers*requests)
	persistence := make([]time.Duration, writes)
	var group sync.WaitGroup
	gate := make(chan struct{})
	for reader := range readers {
		group.Go(func() {
			<-gate
			for i := range requests {
				days := [...]int{7, 14, 30}[(i+reader)%3]
				start := today.AddDate(0, 0, 1-days).Format(time.DateOnly)
				url := server.URL + "/api/studio/reports/overview?start=" + start + "&end=" + end
				before := time.Now()
				response, err := client.Get(url)
				if err != nil {
					t.Error(err)
					return
				}
				body, err := io.ReadAll(response.Body)
				response.Body.Close()
				durations[reader*requests+i] = time.Since(before)
				var report reports.Report
				if err != nil || response.StatusCode != 200 || json.Unmarshal(body, &report) != nil || !reflect.DeepEqual(report, original[start]) {
					t.Errorf("invalid dashboard %s: %d %v", start, response.StatusCode, err)
					return
				}
			}
		})
	}
	group.Go(func() {
		<-gate
		for i := range writes {
			start := time.Now()
			_, err := db.Collection("dailyuseractivities").UpdateOne(ctx, doc{"botId": "100", "userId": 100000 + i%100, "date": today}, doc{"$inc": doc{"goUpdate": 1}})
			persistence[i] = time.Since(start)
			if err != nil {
				t.Error(err)
				return
			}
		}
	})
	group.Go(func() {
		<-gate
		// Include one full reconciliation alongside ordinary incremental updates.
		workerCache := source.Rolling()
		for range 8 {
			data, err := workerCache.Refresh(ctx, now)
			if err != nil {
				t.Error(err)
				return
			}
			if _, err = worker.publish(ctx, end, data); err != nil {
				t.Error(err)
				return
			}
		}
	})
	begin := time.Now()
	close(gate)
	group.Wait()
	t.Logf("localhost dashboard (%d concurrent): %s", readers, latency(durations))
	t.Log("parallel activity writes:", latency(persistence))
	t.Log("mixed load duration:", time.Since(begin))
}
