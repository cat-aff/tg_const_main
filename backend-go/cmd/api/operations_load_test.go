package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"brandbot/internal/adminauth"
	"brandbot/internal/rewards"
	"brandbot/internal/schema"
	"brandbot/internal/work"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const (
	loadBots    = 12
	queuedTasks = 80
)

func loadBot(n int) string { return fmt.Sprint(1000000000000 + n%loadBots) }

// All collections are synthetic, and test tokens cannot reach Telegram.
func seedOperations(t *testing.T, db *mongo.Database, day time.Time, usersPerBot, periods int) {
	t.Helper()
	type row = bson.M
	for b := range loadBots {
		bot := loadBot(b)
		batches := map[string][]row{}
		add := func(collection string, data row) { batches[collection] = append(batches[collection], data) }
		state := row{"blocks": []row{{"id": "start", "type": "start", "message": "Старт"}}, "connections": []row{}}
		add("bots", row{"id": bot, "name": "Bot " + bot, "token": "test-" + bot, "isActive": true, "editorState": state})
		for i := range usersPerBot {
			id := 100000 + i
			stamp := day.AddDate(0, 0, -i%30)
			add("users", row{"botId": bot, "userId": id, "username": fmt.Sprint("test", i), "firstSource": "direct", "firstSourceDate": stamp, "firstSubscribedAt": stamp, "isSubscribed": true})
			add("dailyuseractivities", row{"botId": bot, "userId": id, "date": stamp})
			add("usernavigationpaths", row{"botId": bot, "userId": id, "timestamp": stamp, "action": "enter", "blockId": "start", "sessionId": "1"})
			if i%4 == 0 {
				add("quizstats", row{"botId": bot, "userId": id, "blockId": "q", "completedAt": stamp})
			}
			for _, collection := range []string{"promocodes", "loyaltypromocodes"} {
				code := row{"botId": bot, "code": fmt.Sprintf("CODE-%d-%d", b, i), "activated": i%2 == 0}
				if collection == "promocodes" {
					code["quizId"] = "q"
				} else {
					for p := 1; p < periods; p++ {
						add(collection, row{"botId": bot, "period": fmt.Sprint(30 + p), "code": fmt.Sprintf("EXTRA-%d-%d-%d", b, i, p), "activated": false})
					}
					code["period"] = "30"
				}
				if i%2 == 0 {
					code["activatedBy"] = id
					code["activatedAt"] = stamp
				}
				add(collection, code)
			}
		}
		for d := range 30 {
			add("dailyactivitystats", row{"botId": bot, "date": day.AddDate(0, 0, -d), "activeUsers": usersPerBot / 30})
		}
		for name, batch := range batches {
			if _, err := db.Collection(name).InsertMany(t.Context(), batch); err != nil {
				t.Fatal(name, err)
			}
		}
	}
}

func loadClient(t *testing.T, db *mongo.Database, server *httptest.Server) *http.Client {
	t.Helper()
	const pass = "OnlySynthetic-2348"
	if err := adminauth.Bootstrap(t.Context(), db, "benchmark", "Benchmark", pass); err != nil {
		t.Fatal(err)
	}
	client := server.Client()
	client.Timeout = 10 * time.Second
	client.Jar, _ = cookiejar.New(nil)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/api/auth/login", strings.NewReader(`{"login":"benchmark","password":"`+pass+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Origin", "https://studio.test")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Requested-With", "admin-ui")
	response, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != 200 || len(response.Cookies()) == 0 {
		t.Fatal("synthetic login failed", response.StatusCode)
	}
	return client
}

type loadEndpoint struct {
	name, path, field string
	count             int
}

func (e loadEndpoint) read(client *http.Client, base string, n int) error {
	path := strings.Replace(e.path, "{bot}", loadBot(n), 1)
	response, err := client.Get(base + "/api/studio/" + path)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		return err
	}
	var obj map[string]json.RawMessage
	if response.StatusCode != 200 || json.Unmarshal(raw, &obj) != nil || bytes.Contains(raw, []byte(`"token"`)) {
		return fmt.Errorf("invalid %s response (HTTP %d)", e.name, response.StatusCode)
	}
	if e.field == "user" {
		var user struct {
			ID int64 `json:"userId"`
		}
		if json.Unmarshal(obj[e.field], &user) != nil || user.ID != 100000 {
			return fmt.Errorf("wrong CRM profile")
		}
	} else {
		var data []json.RawMessage
		if json.Unmarshal(obj[e.field], &data) != nil || len(data) != e.count {
			return fmt.Errorf("%s: expected %d rows, got %d", e.name, e.count, len(data))
		}
	}
	return nil
}

func timings(t *testing.T, name string, values []time.Duration) {
	t.Helper()
	slices.Sort(values)
	p := func(n int) time.Duration { return values[(n*len(values)+99)/100-1] }
	t.Logf("%s n=%d p50=%v p95=%v p99=%v max=%v", name, len(values), p(50), p(95), p(99), p(100))
}

// OPS_LOAD_TEST=1 go test -run '^TestOperationsLoad$' -count=1 -v ./cmd/api
// Run with an isolated localhost MongoDB only. No application URI is used.
func TestOperationsLoad(t *testing.T) {
	if os.Getenv("OPS_LOAD_TEST") != "1" {
		t.Skip("isolated Mongo load test")
	}
	t.Setenv("CORS_ORIGIN", "https://studio.test")
	t.Setenv("BRANDBOT_HOST_STATUS", "")
	ctx := t.Context()
	mongoClient, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:27017/?directConnection=true").SetTimeout(10 * time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer mongoClient.Disconnect(ctx)
	db := mongoClient.Database("ops_load_" + bson.NewObjectID().Hex())
	defer db.Drop(ctx)
	if err := schema.Ensure(ctx, db); err != nil {
		t.Fatal(err)
	}
	store, err := rewards.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	app := routes(ctx, db, store, config{secret: strings.Repeat("x", 32), uploads: t.TempDir(), backups: t.TempDir()})
	for _, ensure := range app.ensure {
		if err := ensure(ctx); err != nil {
			t.Fatal(err)
		}
	}
	today := time.Now().UTC().Truncate(24 * time.Hour)
	usersPerBot, periods := 1200, 1
	if os.Getenv("OPS_LOAD_LARGE") == "1" {
		usersPerBot, periods = 8000, 5
	}
	seedOperations(t, db, today, usersPerBot, periods)
	t.Logf("seeded %d users and %d codes", loadBots*usersPerBot, loadBots*usersPerBot*(1+periods))
	server := httptest.NewServer(app.auth.Middleware(app.mux))
	defer server.Close()
	client := loadClient(t, db, server)
	window := "?start=" + today.AddDate(0, 0, -29).Format(time.DateOnly) + "&end=" + today.Format(time.DateOnly)
	routes := []loadEndpoint{
		{"CRM list", "crm/{bot}/users", "users", 30},
		{"CRM profile", "crm/{bot}/users/100000", "user", 0},
		{"operations", "operations", "bots", loadBots},
		{"overview", "reports/overview" + window, "daily", 30},
		{"stock", "vouchers/{bot}", "interactive", 1},
	}
	// Populate the shared snapshot before timing ordinary dashboard reads.
	for _, route := range routes {
		if err := route.read(client, server.URL, 0); err != nil {
			t.Fatal(err)
		}
	}

	queue := work.New(db)

	// Work against the same indexed collection the API reads while bot
	// activity is recorded. The job has no external side effects.
	const task = "ops_load"
	queue.Register(task, func(ctx context.Context, payload bson.M) (bson.M, error) {
		n, err := db.Collection("users").CountDocuments(ctx, bson.M{"botId": payload["bot"]})
		return bson.M{"total": n}, err
	})
	for i := range queuedTasks {
		if _, err := queue.Submit(ctx, task, bson.M{"bot": loadBot(i)}); err != nil {
			t.Fatal(err)
		}
	}
	gate := make(chan struct{})
	workCtx, stop := context.WithCancel(ctx)
	var worker sync.WaitGroup
	app.worker = append(app.worker, queue.Run)
	worker.Go(func() {
		<-gate
		if err := app.runWorker(workCtx, db); err != nil {
			t.Error(err)
		}
	})
	defer func() { stop(); worker.Wait() }()

	const clients, rounds, writers = 32, 6, 4
	reads := make([][]time.Duration, len(routes))
	for i := range reads {
		reads[i] = make([]time.Duration, clients*rounds)
	}
	writes := make([]time.Duration, 400)
	var group sync.WaitGroup
	for c := range clients {
		group.Go(func() {
			<-gate
			for r := range rounds {
				for i := range routes {
					index := (i + c) % len(routes)
					before := time.Now()
					err := routes[index].read(client, server.URL, c+r)
					reads[index][c*rounds+r] = time.Since(before)
					if err != nil {
						t.Error(err)
						return
					}
				}
			}
		})
	}
	for w := range writers {
		group.Go(func() {
			<-gate
			for i := w; i < len(writes); i += writers {
				filter := bson.M{"botId": loadBot(i), "userId": 100000 + i, "date": today.AddDate(0, 0, -i%30)}
				start := time.Now()
				result, err := db.Collection("dailyuseractivities").UpdateOne(ctx, filter, bson.M{"$inc": bson.M{"goUpdate": 1}})
				writes[i] = time.Since(start)
				if err != nil || result.ModifiedCount != 1 {
					t.Errorf("lost activity %d: %v", i, err)
					return
				}
			}
		})
	}
	start := time.Now()
	close(gate)
	group.Wait()
	if t.Failed() {
		return
	}
	t.Logf("%d concurrent clients sharing one authenticated session, elapsed %v", clients, time.Since(start))
	var all []time.Duration
	for i, values := range reads {
		all = append(all, values...)
		if routes[i].name == "stock" {
			var first, repeat []time.Duration
			for j, v := range values {
				if j%rounds == 0 {
					first = append(first, v)
				} else {
					repeat = append(repeat, v)
				}
			}
			timings(t, "stock first round", first)
			timings(t, "stock later rounds", repeat)
		}
		timings(t, routes[i].name, values)
	}
	timings(t, "all HTTP", all)
	timings(t, "Mongo activity writes", writes)
	for deadline := time.Now().Add(8 * time.Second); ; time.Sleep(30 * time.Millisecond) {
		n, err := db.Collection("backgroundJobs").CountDocuments(ctx, bson.M{"kind": task, "status": "done", "attempts": 1, "result.total": usersPerBot})
		if err != nil {
			t.Fatal(err)
		}
		if n == queuedTasks {
			t.Logf("%d queue jobs completed once", n)
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d/%d jobs finished correctly", n, queuedTasks)
		}
	}
}
