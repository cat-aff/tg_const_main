package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"brandbot/internal/adminauth"
	"brandbot/internal/rewards"
	"brandbot/internal/schema"
	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func TestStandalone(t *testing.T) {
	if os.Getenv("API_DISPOSABLE_MONGO") != "1" {
		t.Skip("requires disposable MongoDB")
	}
	t.Setenv("CORS_ORIGIN", "https://studio.test")
	ctx := t.Context()
	client, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:27017/?directConnection=true"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Disconnect(ctx)
	db := client.Database("api_test_" + bson.NewObjectID().Hex())
	defer db.Drop(ctx)
	for range 2 {
		if err = schema.Ensure(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	store, err := rewards.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	app := routes(ctx, db, store, config{secret: strings.Repeat("x", 32), uploads: t.TempDir(), backups: t.TempDir()})
	for _, ensure := range app.ensure {
		if err = ensure(ctx); err != nil {
			t.Fatal(err)
		}
	}
	workerCtx, stop := context.WithCancel(ctx)
	stopped := make(chan error, 1)
	go func() { stopped <- app.runWorker(workerCtx, db) }()
	defer func() {
		stop()
		if err := <-stopped; err != nil {
			t.Error(err)
		}
	}()
	const pass = "Test-only-43091751"
	if err = adminauth.Bootstrap(ctx, db, "demo", "Admin", pass); err != nil {
		t.Fatal(err)
	}
	handler := app.auth.Middleware(app.mux)
	cookie, csrf := "", ""
	type M = bson.M
	call := func(method, path string, data M, status int) M {
		t.Helper()
		var body bytes.Buffer
		if data != nil {
			if err := json.NewEncoder(&body).Encode(data); err != nil {
				t.Fatal(err)
			}
		}
		req := httptest.NewRequest(method, "/api/"+path, &body)
		req.Header.Set("Cookie", cookie)
		req.Header.Set("Origin", "https://studio.test")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", csrf)
		req.Header.Set("X-Requested-With", "admin-ui")
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		if out.Code != status {
			t.Fatalf("%s %s expected %d got %d: %s", method, path, status, out.Code, out.Body.String())
		}
		if path == "auth/login" {
			cookie = strings.Split(out.Header().Get("Set-Cookie"), ";")[0]
		}
		var result M
		if err := json.Unmarshal(out.Body.Bytes(), &result); err != nil {
			t.Fatal(path, err)
		}
		return result
	}
	call("GET", "health", nil, 200)
	call("GET", "bots", nil, 401)
	call("GET", "studio/operations", nil, 401)
	csrf = web.String(call("POST", "auth/login", M{"login": "demo", "password": pass}, 200)["csrfToken"])
	call("GET", "studio/operations", nil, 200)
	create := M{"name": "Приклад", "token": "test-1", "username": "examplebot"}
	bot := web.String(call("POST", "bots", create, 200)["id"])
	if bot == "" {
		t.Fatal("missing id")
	}
	call("POST", "bots", create, 409)
	path := "bots/" + bot
	call("GET", path, nil, 200)
	call("GET", path+"/status", nil, 200)
	call("GET", path+"/full", nil, 200)
	call("PUT", path+"/settings", M{"name": "Новий"}, 200)
	call("POST", path+"/activate", nil, 503)
	call("POST", path+"/deactivate", nil, 200)
	call("GET", "system-stats", nil, 200)
	call("GET", "active-processes", nil, 200)
	call("POST", "stop-all-bots", nil, 200)
	detail := call("GET", "studio/"+path, nil, 200)
	blocks := web.List(web.Map(detail["bot"])["blocks"])
	web.Map(blocks[0])["text"] = "Привіт!"
	draft := M{"blocks": blocks, "revision": 0}
	call("PUT", "studio/"+path+"/draft", draft, 200)
	call("PUT", "studio/"+path+"/draft", draft, 409)
	call("POST", "studio/"+path+"/publish", M{"revision": 1}, 422)
	web.Map(blocks[0])["text"] = "Привет!"
	draft["revision"] = 1
	call("PUT", "studio/"+path+"/draft", draft, 200)
	call("POST", "studio/"+path+"/publish", M{"revision": 2}, 200)
	call("PUT", path, M{"editorState": M{"blocks": []M{{"id": "start"}}, "connections": []any{}}}, 409)
	cfg := "studio/loyalty/" + bot
	call("PUT", cfg, M{"enabled": true, "requires": false, "auto": true, "channel": "", "channelUsername": "", "channelTitle": "", "missing": ""}, 200)
	period := M{"amount": 1, "unit": "minute", "enabled": true, "message": "🎁", "name": "Бонус"}
	pid := web.String(call("POST", cfg+"/periods", period, 201)["periodId"])
	call("PUT", cfg+"/periods/"+pid, period, 200)
	call("GET", cfg, nil, 200)
	call("GET", "loyalty-config/"+bot, nil, 200)
	call("POST", "loyalty-channel/"+bot, M{"channelTitle": "Канал"}, 200)
	call("GET", "loyalty-channel/"+bot, nil, 200)
	for _, user := range []int64{12, 13} {
		if _, err = db.Collection("users").InsertOne(ctx, M{"botId": bot, "userId": user, "isSubscribed": true, "loyaltyStartedAt": time.Now().Add(-2 * time.Minute)}); err != nil {
			t.Fatal(err)
		}
		if _, err = db.Collection("loyaltypromocodes").InsertOne(ctx, M{"botId": bot, "period": pid, "activated": false, "code": web.String(user)}); err != nil {
			t.Fatal(err)
		}
	}
	result := call("POST", "force-give-loyalty-rewards/"+bot+"/12", nil, 200)
	if web.Int(web.Map(result["result"])["issued"]) != 1 {
		t.Fatal(result)
	}
	call("POST", "force-give-loyalty-rewards-period/"+bot+"/"+pid, nil, 202)
	for deadline := time.Now().Add(5 * time.Second); ; {
		job := web.Map(call("GET", "loyalty-check/"+bot, nil, 200)["job"])
		if job["status"] == "completed" {
			if web.Int(job["issued"]) != 1 || web.Int(job["checked"]) != 2 || web.Int(job["alreadyIssued"]) != 1 {
				t.Fatal(job)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(job)
		}
		time.Sleep(10 * time.Millisecond)
	}
	call("GET", "loyalty-auto-progress/"+bot, nil, 200)
	call("POST", "loyalty-check/"+bot+"/cancel", nil, 200)
	if text, err := app.loyalty.Info(ctx, bot, 12); err != nil || !strings.Contains(text, "<code>12</code>") {
		t.Fatal(text, err)
	}
	call("DELETE", path, nil, 200)
	call("GET", path, nil, 404)
	if got := call("POST", "restore-bots", nil, 200); web.Int(got["restoredCount"]) != 1 {
		t.Fatal(got)
	}
	call("GET", path, nil, 200)
	call("POST", "auth/logout", nil, 200)
	call("GET", path, nil, 401)
}
