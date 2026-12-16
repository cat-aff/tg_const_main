package crm

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"brandbot/internal/telegram"
	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type fixture struct {
	*Service
	mux      *http.ServeMux
	sent     atomic.Int64
	throttle atomic.Bool
}

func setup(t *testing.T) *fixture {
	t.Helper()
	if os.Getenv("CRM_DISPOSABLE_MONGO") != "1" {
		t.Skip("requires disposable MongoDB")
	}
	c, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:27017/?directConnection=true"))
	if err != nil {
		t.Fatal(err)
	}
	db := c.Database("crm_test_" + bson.NewObjectID().Hex())
	t.Cleanup(func() { db.Drop(context.Background()); c.Disconnect(context.Background()) })
	tg := telegram.NewGateway(true, "")
	mux := http.NewServeMux()
	f := &fixture{Service: Register(mux, db, tg), mux: mux}
	f.secret = ""
	tg.HTTP = &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
		var payload struct {
			ID   int64 `json:"chat_id"`
			Text string
		}
		if json.NewDecoder(r.Body).Decode(&payload) != nil || payload.ID != 101 || !strings.HasSuffix(payload.Text, footer) {
			t.Error("unexpected delivery")
		}
		f.sent.Add(1)
		if f.throttle.Swap(false) {
			return &http.Response{StatusCode: 429, Body: io.NopCloser(strings.NewReader(`{"ok":false,"error_code":429,"parameters":{"retry_after":5}}`))}, nil
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true}`))}, nil
	})}
	ctx := t.Context()
	if err := f.EnsureIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	for name, row := range map[string]doc{"adminaccounts": {"_id": bson.NilObjectID, "isActive": true, "role": "superadmin"}, "bots": {"id": "a", "token": "123:test", "isActive": true}} {
		if _, err := db.Collection(name).InsertOne(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	_, err = db.Collection("users").InsertMany(ctx, []doc{
		{"botId": "a", "userId": 101, "username": "alice", "isSubscribed": true, "crmTags": bson.A{"vip"}},
		{"botId": "a", "userId": 102, "isSubscribed": true, "notificationsDisabled": true},
		{"botId": "a", "userId": 103, "isSubscribed": false},
		{"botId": "b", "userId": 101, "isSubscribed": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	return f
}
func (f *fixture) call(t *testing.T, method, path, body string, status int) doc {
	t.Helper()
	r := httptest.NewRequest(method, "/api/studio/crm/a/"+path, strings.NewReader(body))
	w := httptest.NewRecorder()
	f.mux.ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("%s expected %d got %d: %s", path, status, w.Code, w.Body.String())
	}
	var result doc
	json.Unmarshal(w.Body.Bytes(), &result)
	return result
}
func (f *fixture) approve(t *testing.T, id bson.ObjectID, status int) {
	r := httptest.NewRequest("POST", "/", strings.NewReader(`{"confirmed":true,"total":1}`))
	r.SetPathValue("botId", "a")
	r.SetPathValue("id", id.Hex())
	w := httptest.NewRecorder()
	f.confirm(w, r)
	if w.Code != status {
		t.Fatalf("confirm %d want %d", w.Code, status)
	}
}
func (f *fixture) dispatch(t *testing.T) time.Duration {
	delay, err := f.step(t.Context())
	if err != nil {
		t.Error(err)
	}
	return delay
}
func TestCRM(t *testing.T) {
	f := setup(t)
	if len(web.List(f.call(t, "GET", "users?search=alice&tag=vip", "", 200)["users"])) != 1 {
		t.Fatal("search")
	}
	data := `{"tags":["VIP","VIP"],"note":"note","revision":0}`
	f.call(t, "PATCH", "users/101", data, 200)
	f.call(t, "PATCH", "users/101", data, 409)
	if web.Map(f.call(t, "GET", "users/101", "", 200)["user"])["crmNote"] != "note" {
		t.Fatal("note lost")
	}
	f.call(t, "POST", "preview", "{}", 403)
	f.call(t, "POST", "campaigns/"+bson.NewObjectID().Hex()+"/confirm", "{}", 403)
}
func TestAudience(t *testing.T) {
	for _, c := range []compose{{Segment: "all", Text: "Вітаю!"}, {Segment: "all", Text: "Привет", Value: "surprise"}, {Segment: "user", Text: "Привет", Value: "-123"}, {Text: "Привет"}, {Text: strings.Repeat("🌍", 2048), Segment: "all"}} {
		if c.valid() {
			t.Fatal("unsafe message accepted")
		}
	}
	f := setup(t)
	ctx := t.Context()
	result, err := f.prepare(ctx, "a", bson.NilObjectID.Hex(), "", compose{Text: "Привет", Segment: "all"})
	if err != nil || result.Total != 1 {
		t.Fatal("audience", result.Total, err)
	}
	f.dispatch(t)
	if f.sent.Load() != 0 {
		t.Fatal("sent without approval")
	}
	f.approve(t, result.ID, 200)
	f.approve(t, result.ID, 404)
	var group sync.WaitGroup
	for range 12 {
		group.Go(func() { f.dispatch(t) })
	}
	group.Wait()
	if f.sent.Load() != 1 {
		t.Fatalf("duplicate delivery %d", f.sent.Load())
	}
	if f.jobs.FindOne(ctx, doc{"_id": result.ID, "sent": 1, "uncertain": 0}).Err() != nil {
		t.Fatal("missing outcome")
	}
}
func TestThrottleAndOptOut(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	result, err := f.prepare(ctx, "a", bson.NilObjectID.Hex(), "", compose{Text: "Привет", Segment: "tag", Value: "vip"})
	if err != nil || result.Total != 1 {
		t.Fatal(err, result)
	}
	f.approve(t, result.ID, 200)
	f.throttle.Store(true)
	if f.dispatch(t) != pace {
		t.Fatal("429 on one bot stalled all bots")
	}
	if f.db.Collection("bots").FindOne(ctx, doc{"id": "a", "notificationsResumeAt": doc{"$gt": now().Add(4 * time.Second)}}).Err() != nil {
		t.Fatal("ignored 429")
	}
	f.dispatch(t)
	if f.sent.Load() != 1 {
		t.Fatal("ignored cooldown")
	}
	if _, err := f.db.Collection("users").UpdateOne(ctx, doc{"botId": "a", "userId": 101}, doc{"$set": doc{"notificationsDisabled": true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Collection("bots").UpdateOne(ctx, doc{"id": "a"}, doc{"$unset": doc{"notificationsResumeAt": 1}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.jobs.UpdateOne(ctx, doc{"_id": result.ID}, doc{"$set": doc{"due": now()}}); err != nil {
		t.Fatal(err)
	}
	f.dispatch(t)
	f.dispatch(t)
	if f.sent.Load() != 1 || f.jobs.FindOne(ctx, doc{"_id": result.ID, "status": "completed", "skipped": 1}).Err() != nil {
		t.Fatal("ignored opt-out")
	}
}

func TestSignedDraft(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	id := bson.NewObjectID()
	_, err := f.db.Collection("giveaways").InsertOne(ctx, doc{"_id": id, "botId": "a", "status": "completed", "prizes": bson.A{doc{"winner": doc{"userId": 101}}}})
	if err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"eventId":"winner-345","botId":"a","giveawayId":"%s","text":"Поздравляем!"}`, id.Hex())
	submit := func(key string, want int, stamp int64) {
		t.Helper()
		r := httptest.NewRequest("POST", HookPath, strings.NewReader(body))
		ts := strconv.FormatInt(stamp, 10)
		mac := hmac.New(sha256.New, []byte(key))
		mac.Write([]byte(ts + "." + body))
		r.Header.Set("X-Approver-Timestamp", ts)
		r.Header.Set("X-Approver-Signature", hex.EncodeToString(mac.Sum(nil)))
		w := httptest.NewRecorder()
		f.mux.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("hook %d want %d", w.Code, want)
		}
	}
	ts := now().Unix()
	submit("", 404, ts)
	f.secret = strings.Repeat("a", 32)
	submit("bad", 401, ts)
	submit(f.secret, 401, ts-301)
	submit(f.secret, 201, ts)
	submit(f.secret, 409, ts)
	f.dispatch(t)
	if f.sent.Load() != 0 {
		t.Fatal("draft dispatched")
	}
}
