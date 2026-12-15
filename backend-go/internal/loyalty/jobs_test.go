package loyalty

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"brandbot/internal/periods"
	"brandbot/internal/rewards"
	"brandbot/internal/schema"
	"brandbot/internal/telegram"
	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type jobFixture struct {
	*testing.T
	*Service
	mux *http.ServeMux
}

func newJobFixture(t *testing.T) jobFixture {
	t.Helper()
	if os.Getenv("LOYALTY_DISPOSABLE_MONGO") != "1" {
		t.Skip("requires disposable local MongoDB")
	}
	ctx := t.Context()
	client, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:27017/?directConnection=true"))
	if err != nil {
		t.Fatal(err)
	}
	db := client.Database("loyalty_jobs_" + bson.NewObjectID().Hex())
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := db.Drop(c); err != nil {
			t.Error(err)
		}
		_ = client.Disconnect(c)
	})
	if err = schema.Ensure(ctx, db); err != nil {
		t.Fatal(err)
	}
	store, err := rewards.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	s := Register(ctx, mux, db, telegram.NewGateway(false, ""), store)
	f := jobFixture{t, s, mux}
	f.insert("bots", bson.M{"id": "b", "isActive": true, "token": "test-1"})
	return f
}
func (f jobFixture) insert(name string, docs ...bson.M) {
	f.Helper()
	if _, err := f.db.Collection(name).InsertMany(f.Context(), docs); err != nil {
		f.Fatal(err)
	}
}
func (f jobFixture) call(method, path, body string, want int) bson.M {
	f.Helper()
	w := httptest.NewRecorder()
	f.mux.ServeHTTP(w, httptest.NewRequestWithContext(f.Context(), method, "/api/"+path, strings.NewReader(body)))
	var response bson.M
	if w.Code != want || json.Unmarshal(w.Body.Bytes(), &response) != nil {
		f.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
	}
	return response
}
func (f jobFixture) wait(job bson.M, status string) bson.M {
	f.Helper()
	end := time.Now().Add(5 * time.Second)
	for {
		latest := web.Map(f.call("GET", "loyalty-check/b", "", 200)["job"])
		if latest["_id"] != job["_id"] || time.Now().After(end) {
			f.Fatalf("unexpected latest job %v for %v", latest, job)
		}
		if latest["status"] != "running" {
			if latest["status"] != status || latest["finishedAt"] == nil {
				f.Fatalf("expected %s, got %v", status, latest)
			}
			return latest
		}
		time.Sleep(10 * time.Millisecond)
	}
}

const (
	studioPath = "studio/loyalty/b"
	enable     = `{"enabled":true,"auto":true,"requires":false,"channel":"","channelUsername":"","channelTitle":"","missing":""}`
	periodBody = `{"enabled":true,"name":" Награда ","amount":1,"unit":"hour","message":" Подарок "}`
)

func TestMongoLoyaltySettingsAndAwards(t *testing.T) {
	f := newJobFixture(t)
	f.call("GET", "studio/loyalty/missing", "", 404)
	f.call("POST", "force-give-loyalty-rewards-all/b", "", 400)
	if c := web.Map(f.call("GET", studioPath, "", 200)["config"]); c["enabled"] != false || c["auto"] != true || len(web.Map(c["rewards"])) != 7 {
		t.Fatal(c)
	}
	f.call("PUT", studioPath, strings.Replace(enable, "false", "true", 1), 422)
	f.call("PUT", studioPath, enable, 200)
	f.call("POST", studioPath+"/periods", strings.Replace(periodBody, "1", "1.5", 1), 422)
	f.call("PUT", studioPath+"/periods/period-0123456789abcdef01234567", periodBody, 404)
	pid := web.String(f.call("POST", studioPath+"/periods", periodBody, 201)["periodId"])
	if !periods.Custom.MatchString(pid) {
		t.Fatal(pid)
	}
	f.call("PUT", studioPath+"/periods/"+pid, strings.Replace(periodBody, "1", "2", 1), 200)
	f.call("PUT", studioPath+"/periods/1m", periodBody, 200)
	cfg := web.Map(f.call("GET", studioPath, "", 200)["config"])
	rules := web.Map(cfg["rewards"])
	for id, ms := range map[string]int64{pid: 7200000, "1m": 3600000} {
		p := web.Map(rules[id])
		if p["enabled"] != true || web.Int(p["threshold"]) != ms || p["message"] != "Подарок" || p["name"] != "Награда" {
			t.Fatal(p)
		}
	}
	f.call("POST", "force-give-loyalty-rewards-period/b/bad", "", 400)
	f.wait(web.Map(f.call("POST", "force-give-loyalty-rewards-all/b", "", 202)["job"]), "completed")
	now := time.Now()
	for i := 1; i <= 7; i++ {
		row := bson.M{"botId": "b", "userId": i, "isSubscribed": i != 3}
		if i != 4 {
			row["loyaltyStartedAt"] = now.Add(-3 * time.Hour)
		}
		if i >= 5 {
			row["pausedTime"] = int64(2 * time.Hour / time.Millisecond)
		}
		f.insert("users", row)
	}
	f.insert("loyaltypromocodes", bson.M{"botId": "b", "period": pid, "code": "CUSTOM", "activated": false}, bson.M{"botId": "b", "period": "1m", "code": "ONE", "activated": false})
	path := "force-give-loyalty-rewards-period/b/" + pid
	job := f.wait(web.Map(f.call("POST", path, "", 202)["job"]), "completed")
	skipped := web.Map(job["skipped"])
	if web.Int(job["total"]) != 7 || web.Int(job["checked"]) != 7 || web.Int(job["issued"]) != 1 || web.Int(job["noStock"]) != 1 || web.Int(job["processed"]) != 2 || web.Int(skipped["not_subscribed"]) != 1 || web.Int(skipped["not_started"]) != 1 || web.Int(skipped["not_due"]) != 3 {
		t.Fatal(job)
	}
	for name, field := range map[string]string{"users": "customLoyaltyRewards.", "loyalties": "customRewards."} {
		if err := f.db.Collection(name).FindOne(t.Context(), bson.M{"botId": "b", "userId": 1, field + pid: true}).Err(); err != nil {
			t.Fatal(name, err)
		}
	}
	result := web.Map(f.call("POST", "force-give-loyalty-rewards/b/1", "", 200)["result"])
	if web.Int(result["alreadyIssued"]) != 1 || web.Int(result["issued"]) != 1 {
		t.Fatal(result)
	}
	msg, err := f.Info(t.Context(), "b", 1)
	if err != nil || !strings.Contains(msg, "CUSTOM") || !strings.Contains(msg, "ONE") {
		t.Fatal(msg, err)
	}
	job = f.wait(web.Map(f.call("POST", path, "", 202)["job"]), "completed")
	if web.Int(job["issued"]) != 0 || web.Int(job["alreadyIssued"]) != 1 {
		t.Fatal(job)
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	done := make(chan struct{})
	go func() { defer close(done); f.Sweep(ctx, "b") }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		p := web.Map(f.call("GET", "loyalty-auto-progress/b", "", 200)["progress"])
		if p != nil {
			if p["status"] != "completed" || web.Int(p["checked"]) != 5 {
				t.Fatal(p)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("missing sweep progress")
		}
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	<-done
	if f.call("GET", "loyalty-auto-progress/b", "", 200)["progress"] != nil {
		t.Fatal("sweep progress retained after stop")
	}
}

func TestMongoLoyaltyCancellation(t *testing.T) {
	f := newJobFixture(t)
	f.call("PUT", "loyalty-config/b", `{"isEnabled":true,"messages":{"1m":{"enabled":true}}}`, 200)
	ch := f.call("POST", "loyalty-channel/b", `{"isRequired":true,"channelId":"-10042","channelTitle":"Название"}`, 200)
	if ch["message"] == nil || web.Map(f.call("GET", "loyalty-channel/b", "", 200)["channelSettings"])["channelTitle"] != "Название" {
		t.Fatal(ch)
	}
	for i := 1; i <= 7; i++ {
		f.insert("users", bson.M{"botId": "b", "userId": i, "isSubscribed": true, "loyaltyStartedAt": time.Now().Add(-time.Hour)})
	}
	f.insert("loyaltypromocodes", bson.M{"botId": "b", "period": "1m", "code": "NO", "activated": false})
	if _, err := f.Info(t.Context(), "b", 1); !errors.Is(err, telegram.ErrUnavailable) {
		t.Fatal(err)
	}
	f.call("POST", "force-give-loyalty-rewards/b/1", "", 502)
	const path = "force-give-loyalty-rewards-all/b"
	job := f.wait(web.Map(f.call("POST", path, "", 202)["job"]), "failed")
	if web.Int(job["errorCount"]) != 3 || web.Int(job["checked"]) != 3 {
		t.Fatal(job)
	}
	entered, resume := make(chan struct{}, 1), make(chan struct{})
	f.mux = http.NewServeMux()
	f.Service = Register(t.Context(), f.mux, f.db, f.tg, f.store)
	f.member = func(ctx context.Context, bot, ch string, user int64) (string, error) {
		if user == 1 {
			entered <- struct{}{}
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-resume:
			}
		}
		return "not_subscribed", nil
	}
	for _, manual := range []bool{true, false} {
		running := web.Map(f.call("POST", path, "", 202)["job"])
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("membership check never started")
		}
		if duplicate := web.Map(f.call("POST", "fix-missed-loyalty-promocodes/b", "", 202)["job"]); duplicate["_id"] != running["_id"] {
			t.Fatal(duplicate)
		}
		if manual {
			if cancel := web.Map(f.call("POST", "loyalty-check/b/cancel", "", 200)["job"]); cancel["cancelRequested"] != true {
				t.Fatal(cancel)
			}
		} else {
			f.call("PUT", "loyalty-config/b", `{"isEnabled":false}`, 200)
		}
		resume <- struct{}{}
		job = f.wait(running, "cancelled")
		if web.Int(job["checked"]) != 1 || !manual && job["error"] == nil {
			t.Fatal(job)
		}
	}
	if n, err := f.db.Collection("loyaltypromocodes").CountDocuments(t.Context(), bson.M{"activated": true}); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	f.insert("loyaltycheckjobs", bson.M{"botId": "b", "status": "running", "createdAt": time.Now()})
	if err := f.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	recovered := web.Map(f.call("GET", "loyalty-check/b", "", 200)["job"])
	if recovered["status"] != "interrupted" || recovered["finishedAt"] == nil {
		t.Fatal(recovered)
	}
}
