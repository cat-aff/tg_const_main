package vouchers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"brandbot/internal/rewards"
	"brandbot/internal/schema"
	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func TestForecast(t *testing.T) {
	item := forecast(doc{"eligible": 15, "available": 12, "total": 25, "used": 9, "issued7d": 4}, 12)
	if !item.Low || item.DaysLeft == nil || *item.DaysLeft != 21 || item.Expired != 3 || item.Protected != 1 {
		t.Fatal(item)
	}
	if got := forecast(doc{"eligible": 2, "total": 2, "available": 2}, 1); got.Low || got.DaysLeft != nil {
		t.Fatal(got)
	}
}

const quizPath = "/api/studio/vouchers/a/quiz/test"
const loyaltyPath = "/api/studio/vouchers/a/loyalty/7d"
const searchPath = "/api/studio/voucher-search"

func stockFixture(t *testing.T) (*mongo.Database, *http.ServeMux, *rewards.Store) {
	t.Helper()
	if os.Getenv("STUDIO_DISPOSABLE_MONGO") != "1" {
		t.Skip("requires disposable MongoDB")
	}
	ctx := t.Context()
	client, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:27017/?directConnection=true"))
	if err != nil {
		t.Fatal(err)
	}
	db := client.Database("stock_test_" + bson.NewObjectID().Hex())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		defer client.Disconnect(ctx)
		db.Drop(ctx)
	})
	if err = schema.Ensure(ctx, db); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err = EnsureIndexes(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	store, err := rewards.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b"} {
		row := doc{"id": id, "editorState": doc{"blocks": []doc{{"id": "test", "type": "quiz", "title": "Question"}}}}
		if _, err = db.Collection("bots").InsertOne(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	mux := http.NewServeMux()
	Register(mux, db)
	return db, mux, store
}

func TestExpiryAndAudit(t *testing.T) {
	db, mux, store := stockFixture(t)
	ctx := t.Context()
	post := func(path, body string) doc { t.Helper(); return payload(t, send(mux, "POST", path, body)) }
	get := func(path string) doc { t.Helper(); return payload(t, send(mux, "GET", path, "")) }
	if send(mux, "POST", quizPath, `{"codes":["OLD"],"expiresAt":"2000-01-01T00:00:00Z"}`).Code != 400 {
		t.Fatal("expired batch accepted")
	}
	if send(mux, "PUT", quizPath+"/threshold", `{"threshold":-1}`).Code != 400 {
		t.Fatal("bad threshold accepted")
	}
	payload(t, send(mux, "PUT", quizPath+"/threshold", `{"threshold":0}`))
	get("/api/studio/vouchers/a")
	for _, path := range []string{quizPath, loyaltyPath} {
		post(path, `{"codes":["OLD","A+1"],"expiresAt":"2099-01-01T00:00:00Z"}`)
	}
	view := get("/api/studio/vouchers/a")
	if len(web.List(view["loyalty"])) != 1 || web.Int(web.Map(web.List(view["interactive"])[0])["available"]) != 2 {
		t.Fatal("stale stock after import", view)
	}
	for _, name := range []string{quizCollection, loyaltyCollection} {
		if _, err := db.Collection(name).UpdateOne(ctx, doc{"code": "OLD"}, doc{"$set": doc{"expiresAt": time.Now().Add(-time.Hour)}}); err != nil {
			t.Fatal(err)
		}
	}
	before, err := Stock(ctx, db, "a")
	if err != nil {
		t.Fatal(err)
	}
	if row := before["interactive/test"]; row.Threshold != 0 || row.Low || row.Expired != 1 || row.Available != 1 {
		t.Fatal(before)
	}
	if row := before["loyalty/7d"]; !row.Low || row.Expired != 1 || row.Available != 1 {
		t.Fatal(before)
	}
	for _, path := range []string{quizPath, loyaltyPath} {
		stale := get(path + "?status=expired")
		if web.Int(stale["total"]) != 1 || web.Map(web.List(stale["rows"])[0])["expired"] != true {
			t.Fatal(stale)
		}
	}
	if claim, err := store.Quiz(ctx, "a", "test", 1); err != nil || claim.Code != "A+1" || !claim.Created {
		t.Fatal(claim, err)
	}
	if claim, err := store.Quiz(ctx, "a", "test", 2); err != nil || claim.Found {
		t.Fatal(claim, err)
	}
	start := time.Now().Add(-9 * 24 * time.Hour)
	check := rewards.Check{BotID: "a", Config: rewards.Config{Enabled: true, Messages: map[string]rewards.Setting{"7d": {Enabled: true}}}, User: rewards.User{ID: 2, Subscribed: true, Started: &start}}
	if result, err := store.Check(ctx, check, nil); err != nil || result.Issued != 1 {
		t.Fatal(result, err)
	}
	check.User.ID++
	if result, err := store.Check(ctx, check, nil); err != nil || result.NoStock != 1 {
		t.Fatal(result, err)
	}
	matches := web.List(post(searchPath, `{"code":"A+1"}`)["rows"])
	if len(matches) != 2 || web.Map(matches[0])["kind"] != "quiz" || web.Map(matches[0])["usedBy"] == nil || web.Map(matches[1])["state"] != "used" {
		t.Fatal(matches)
	}
	part := post(searchPath, `{"code":"A+"}`)
	if len(web.List(part["rows"])) != 0 {
		t.Fatal("partial match")
	}
	if _, err := db.Collection(quizCollection).UpdateOne(ctx, doc{"code": "A+1"}, doc{"$set": doc{"expiresAt": time.Now().Add(-time.Hour)}}); err != nil {
		t.Fatal(err)
	}
	if claim, err := store.Quiz(ctx, "a", "test", 1); err != nil || claim.Code != "A+1" || claim.Created {
		t.Fatal("replay after expiry", claim, err)
	}
	other := "/api/studio/vouchers/b/quiz/test"
	post(quizPath, `{"codes":["NEW"],"expiresAt":"2099-01-01T00:00:00Z"}`)
	moved := post(other, `{"codes":["NEW","OLD","A+1"],"moveUnused":true}`)
	if web.Int(moved["moved"]) != 1 || web.Int(moved["expired"]) != 1 || web.Int(moved["issued"]) != 1 {
		t.Fatal(moved)
	}
	result := web.Map(web.List(post(searchPath, `{"code":"NEW"}`)["rows"])[0])
	if result["botId"] != "b" || result["expiresAt"] != "2099-01-01T00:00:00Z" || web.Map(web.List(result["history"])[0])["botId"] != "a" {
		t.Fatal(result)
	}
	log := web.List(get(quizPath + "/imports")["rows"])
	if len(log) != 2 || web.Map(log[0])["status"] != "complete" {
		t.Fatal(log)
	}
}

func TestStockLoad(t *testing.T) {
	if os.Getenv("VOUCHERS_LOAD_TEST") != "1" {
		t.Skip("opt-in load test")
	}
	db, mux, store := stockFixture(t)
	const count = 20000
	codes := make([]string, count)
	for i := range codes {
		codes[i] = fmt.Sprintf("test_%05d", i)
	}
	body, _ := json.Marshal(doc{"codes": codes})
	start := time.Now()
	res := payload(t, send(mux, "POST", quizPath, string(body)))
	if web.Int(res["added"]) != count {
		t.Fatal(res)
	}
	t.Log("insert", count, time.Since(start))
	var group sync.WaitGroup
	const total = 96
	var samples [3][]time.Duration
	for i := range samples {
		samples[i] = make([]time.Duration, total/3)
	}
	for worker := range 12 {
		group.Go(func() {
			for n := worker; n < total; n += 12 {
				start := time.Now()
				switch n % 3 {
				case 0:
					info, err := Stock(t.Context(), db, "a")
					if err != nil || info["interactive/test"].Available+info["interactive/test"].Used != count {
						t.Error("inconsistent stock", info, err)
					}
				case 1:
					got := send(mux, "POST", searchPath, `{"code":"test_18000"}`)
					if got.Code != 200 || !strings.Contains(got.Body.String(), "available") {
						t.Error("search", got.Code)
					}
				case 2:
					got, err := store.Quiz(t.Context(), "a", "test", int64(n%12))
					if err != nil || !got.Found {
						t.Error(got, err)
					}
				}
				samples[n%3][n/3] = time.Since(start)
			}
		})
	}
	group.Wait()
	for i, label := range []string{"overview", "search", "claim"} {
		values := samples[i]
		slices.Sort(values)
		t.Logf("%s n=%d p50=%s p95=%s max=%s", label, len(values), values[len(values)/2], values[len(values)*95/100], values[len(values)-1])
	}
	if n, err := db.Collection(quizCollection).CountDocuments(t.Context(), doc{"activated": true}); err != nil || n != 4 {
		t.Fatal("allocation duplicates", n, err)
	}
}

func TestRenewProtectedQuizCodes(t *testing.T) {
	db, mux, store := stockFixture(t)
	ctx := t.Context()
	codes := db.Collection(quizCollection)
	now := time.Now().UTC().Truncate(time.Millisecond)
	old := doc{"botId": "b", "quizId": "test", "activated": false, "activatedBy": 21, "activatedAt": now}
	_, err := codes.InsertMany(ctx, []doc{
		merge(old, doc{"code": "renew", "allocationKey": "old-key", "expiresAt": now.Add(time.Hour), "voucherHistory": bson.A{doc{"operation": "moved"}}}),
		merge(old, doc{"code": "expired", "expiresAt": now.Add(-time.Hour)}),
		merge(old, doc{"code": "issued", "activated": true}),
		merge(old, doc{"code": "omitted"}),
		{"code": "available", "botId": "b", "quizId": "test", "activated": false},
	})
	if err != nil {
		t.Fatal(err)
	}
	const list = `"codes":["renew","issued","expired","available","renew"]`
	const renew = "{" + list + `,"renewProtected":true}`
	if send(mux, "POST", loyaltyPath, renew).Code != 400 ||
		send(mux, "POST", quizPath, "{"+list+`,"renewProtected":true,"moveUnused":true}`).Code != 400 ||
		send(mux, "POST", quizPath, "{"+list+`,"renewProtected":true,"expiresAt":"2099-01-01T00:00:00Z"}`).Code != 400 {
		t.Fatal("invalid renewal accepted")
	}
	preview := payload(t, send(mux, "POST", quizPath, "{"+list+"}"))
	if web.Int(preview["protected"]) != 2 || web.Int(preview["renewable"]) != 1 || web.Int(preview["issued"]) != 1 || web.Int(preview["transferable"]) != 1 {
		t.Fatal(preview)
	}
	requests := race(mux, "POST", quizPath, renew)
	if web.Int(payload(t, requests[0])["renewed"])+web.Int(payload(t, requests[1])["renewed"]) != 1 {
		t.Fatal("concurrent renewals")
	}
	if n, err := codes.CountDocuments(ctx, doc{"botId": "b"}); err != nil || n != 4 {
		t.Fatal("other vouchers changed", n, err)
	}
	search := send(mux, "POST", searchPath, `{"code":"renew"}`)
	row := web.Map(web.List(payload(t, search)["rows"])[0])
	history := web.List(row["history"])
	if row["state"] != "available" || row["usedAt"] != nil || row["expiresAt"] == nil || len(history) != 2 || strings.Contains(search.Body.String(), "old-key") {
		t.Fatal(row)
	}
	event := web.Map(history[1])
	if event["operation"] != "renewed" || event["botId"] != "b" || web.Int(event["usedBy"]) != 21 || event["usedAt"] == nil {
		t.Fatal(event)
	}
	if claim, err := store.Quiz(ctx, "a", "test", 42); err != nil || claim.Code != "renew" || !claim.Created {
		t.Fatal(claim, err)
	}
	retry := payload(t, send(mux, "POST", quizPath, renew))
	if web.Int(retry["renewed"]) != 0 || web.Int(retry["issued"]) != 2 || web.Int(retry["availableHere"]) != 0 {
		t.Fatal(retry)
	}
	if claim, err := store.Quiz(ctx, "a", "test", 43); err != nil || claim.Found {
		t.Fatal("double claim", claim, err)
	}
}

func TestRenewMixedImport(t *testing.T) {
	db, mux, _ := stockFixture(t)
	const available, protected, issued = 41, 980, 132
	codes := make([]string, available+protected+issued)
	rows := make([]doc, len(codes))
	for i := range rows {
		codes[i] = fmt.Sprintf("voucher-%d", i)
		rows[i] = doc{"botId": "b", "quizId": "test", "code": codes[i], "activated": i >= available+protected}
		if i >= available {
			rows[i]["activatedBy"] = i
			rows[i]["activatedAt"] = time.Now()
		}
	}
	if _, err := db.Collection(quizCollection).InsertMany(t.Context(), rows); err != nil {
		t.Fatal(err)
	}
	submit := func(move, renew bool) doc {
		body, _ := json.Marshal(doc{"codes": codes, "moveUnused": move, "renewProtected": renew})
		return payload(t, send(mux, "POST", quizPath, string(body)))
	}
	if res := submit(false, false); web.Int(res["transferable"]) != available || web.Int(res["renewable"]) != protected {
		t.Fatal(res)
	}
	if res := submit(true, false); web.Int(res["availableHere"]) != available || web.Int(res["protected"]) != protected || web.Int(res["issued"]) != issued {
		t.Fatal(res)
	}
	if res := submit(false, true); web.Int(res["availableHere"]) != available+protected || web.Int(res["renewed"]) != protected || web.Int(res["issued"]) != issued || web.Int(res["renewable"]) != 0 {
		t.Fatal(res)
	}
	batches := payload(t, send(mux, "GET", quizPath+"/imports", ""))
	last := web.Map(web.List(batches["rows"])[0])
	if last["operation"] != "renew" || web.Int(last["added"]) != protected || last["status"] != "complete" {
		t.Fatal(last)
	}
}

func TestConcurrentImports(t *testing.T) {
	db, mux, _ := stockFixture(t)
	codes := make([]string, 500)
	for i := range codes {
		codes[i] = fmt.Sprintf("parallel_%d", i)
	}
	input, _ := json.Marshal(doc{"codes": codes})
	var group sync.WaitGroup
	for range 6 {
		group.Go(func() {
			r := send(mux, "POST", quizPath, string(input))
			if r.Code != 200 {
				t.Error(r.Code)
			}
		})
	}
	group.Wait()
	n, err := db.Collection(quizCollection).CountDocuments(t.Context(), doc{})
	if err != nil || n != int64(len(codes)) {
		t.Fatal("duplicate rows", n, err)
	}
}
