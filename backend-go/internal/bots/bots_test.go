package bots

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type doc = bson.M

type fakeRuntime struct {
	mu            sync.Mutex
	workers       map[string]bool
	starts, stops int
	pending, fail bool
}

func (f *fakeRuntime) Validate(_ context.Context, token string) error {
	if token == "invalid" {
		return errors.New("invalid")
	}
	return nil
}
func (f *fakeRuntime) Start(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts++
	if f.fail {
		return errors.New("unavailable")
	}
	f.workers[id] = !f.pending
	return nil
}
func (f *fakeRuntime) Stop(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stops++
	delete(f.workers, id)
}
func (f *fakeRuntime) Active() map[string]bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.workers)
}

func TestWaitForPolling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt := &fakeRuntime{pending: true, workers: map[string]bool{}}
		s := service{runtime: rt}
		done := make(chan error, 1)
		go func() { done <- s.start(t.Context(), "a") }()
		synctest.Wait()
		if len(done) != 0 {
			t.Fatal("started before getUpdates confirmed")
		}
		rt.workers["a"] = true
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if err := s.start(t.Context(), "b"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("stalled worker: %v", err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		first := s.acquire(ctx, "bot:a")
		defer first()
		other := s.acquire(ctx, "bot:b")
		if other == nil {
			t.Fatal("unrelated bot blocked")
		}
		other()
		if retry := s.acquire(ctx, "bot:a"); retry != nil {
			t.Fatal("concurrent write allowed")
		}
	})
}

type fixture struct {
	db  *mongo.Database
	mux *http.ServeMux
	rt  *fakeRuntime
	dir string
}

func setup(t *testing.T) *fixture {
	t.Helper()
	if os.Getenv("API_DISPOSABLE_MONGO") != "1" {
		t.Skip("requires disposable MongoDB")
	}
	client, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:27017/?directConnection=true"))
	if err != nil {
		t.Fatal(err)
	}
	db := client.Database("bot_test_" + bson.NewObjectID().Hex())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := db.Drop(ctx); err != nil {
			t.Error(err)
		}
		if err := client.Disconnect(ctx); err != nil {
			t.Error(err)
		}
	})
	_, err = db.Collection("bots").Indexes().CreateOne(t.Context(), mongo.IndexModel{Keys: doc{"id": 1}, Options: options.Index().SetUnique(true)})
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{db, http.NewServeMux(), &fakeRuntime{workers: map[string]bool{}}, filepath.Join(t.TempDir(), "backups")}
	Register(f.mux, db, f.rt, f.dir)
	return f
}

func (f *fixture) call(t *testing.T, method, path string, body doc, status int) doc {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(t.Context(), method, "/api/"+path, bytes.NewReader(data))
	out := httptest.NewRecorder()
	f.mux.ServeHTTP(out, req)
	if out.Code != status {
		t.Fatalf("%s %s expected %d got %d: %s", method, path, status, out.Code, out.Body.String())
	}
	var result doc
	if err = json.Unmarshal(out.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func (f *fixture) create(t *testing.T, token string) string {
	t.Helper()
	res := f.call(t, "POST", "bots", doc{"name": " Приклад ", "token": token, "username": "examplebot"}, 200)
	id := web.String(res["id"])
	if !safeID.MatchString(id) || res["isActive"] != false || res["name"] != "Приклад" || res["token"] != nil {
		t.Fatal(res)
	}
	return id
}

func TestCrudAndPolling(t *testing.T) {
	f := setup(t)
	for _, bad := range []doc{{"name": "x"}, {"name": " ", "token": "x"}, {"name": "x", "token": 1}, {"name": "x", "token": "x", "username": " a "}, {"name": strings.Repeat("💡", 36), "token": "x"}} {
		f.call(t, "POST", "bots", bad, 400)
	}
	id := f.create(t, "test-1")
	path := "bots/" + id
	f.call(t, "POST", "bots", doc{"name": "duplicate", "token": " test-1 "}, 409)
	bot := f.call(t, "GET", path, nil, 200)
	state := web.Map(bot["editorState"])
	if web.Map(web.List(state["blocks"])[0])["id"] != "start" || len(web.List(state["connections"])) != 0 || state["connections"] == nil {
		t.Fatal(state)
	}
	f.call(t, "PUT", path, doc{"editorState": doc{"blocks": []doc{}, "connections": []doc{}}}, 400)
	f.call(t, "PUT", path, doc{"editorState": doc{"blocks": []doc{{"id": "start"}}, "connections": []doc{}, "studio": nil}}, 400)
	f.call(t, "PUT", path, doc{"editorState": state, "username": "other"}, 200)
	f.call(t, "PUT", path+"/settings", doc{"editorState": doc{}, "username": "@invalid"}, 400)
	if got := f.call(t, "GET", path, nil, 200); web.Int(got["studioRevision"]) != 1 || got["username"] != "examplebot" {
		t.Fatal(got)
	}
	f.call(t, "POST", path+"/activate", nil, 200)
	if got := f.call(t, "GET", path+"/status", nil, 200); got["status"] != "running" || got["isActive"] != true || got["isRunning"] != true {
		t.Fatal(got)
	}
	got := f.call(t, "GET", "health", nil, 200)
	if got["status"] != "OK" || web.Int(web.Map(got["bots"])["polling"]) != 1 {
		t.Fatal(got)
	}
	if got := f.call(t, "GET", "active-processes", nil, 200); web.Int(got["totalProcesses"]) != 1 || web.Map(web.List(got["processes"])[0])["botId"] != id {
		t.Fatal(got)
	}
	if got := f.call(t, "GET", "system-stats", nil, 200); web.Int(web.Map(got["bots"])["active"]) != 1 || web.Int(web.Map(got["bots"])["running"]) != 1 {
		t.Fatal(got)
	}
	if got := f.call(t, "PUT", path+"/settings", doc{"name": "Новий", "username": "", "editorState": doc{}}, 200); got["applied"] != false || f.rt.starts != 1 {
		t.Fatal(got)
	}
	f.call(t, "PUT", path+"/settings", doc{"token": "invalid"}, 400)
	if got := f.call(t, "GET", path, nil, 200); got["token"] != "test-1" || got["username"] != "" || web.Map(got["editorState"])["blocks"] == nil {
		t.Fatal(got)
	}
	if got := f.call(t, "PUT", path+"/settings", doc{"token": "test-2"}, 200); got["applied"] != true || f.rt.starts != 2 || f.rt.stops != 1 {
		t.Fatal(got)
	}
	f.rt.fail = true
	if got := f.call(t, "PUT", path+"/settings", doc{"token": "test-3"}, 503); got["saved"] != true {
		t.Fatal(got)
	}
	if got := f.call(t, "GET", path, nil, 200); got["token"] != "test-3" || got["isActive"] != true {
		t.Fatal(got)
	}
	if got := f.call(t, "GET", "health", nil, 503); got["status"] != "DEGRADED" || web.List(web.Map(got["bots"])["unavailable"])[0] != id {
		t.Fatal(got)
	}
	f.rt.fail = false
	f.call(t, "POST", path+"/activate", nil, 200)
	f.rt.workers[id] = false
	if got := f.call(t, "GET", "bots", nil, 200); web.Map(web.List(got["bots"])[0])["isRunning"] != true {
		t.Fatal(got)
	}
	if got := f.call(t, "GET", path+"/status", nil, 200); got["isRunning"] != false {
		t.Fatal(got)
	}
	if got := f.call(t, "POST", "stop-all-bots", nil, 200); web.Int(got["stoppedCount"]) != 1 {
		t.Fatal(got)
	}
	if got := f.call(t, "GET", path, nil, 200); got["isActive"] != false {
		t.Fatal("stop all did not persist deactivation")
	}
	f.call(t, "GET", "health", nil, 200)
	f.call(t, "POST", "stop-all-bots", nil, 200)
	f.call(t, "POST", path+"/deactivate", nil, 200)
	f.call(t, "GET", "health", nil, 200)
	if _, err := f.db.Collection("bots").UpdateOne(t.Context(), doc{"id": id}, doc{"$set": doc{"studioDraft": doc{"blocks": []any{}}}}); err != nil {
		t.Fatal(err)
	}
	f.call(t, "PUT", path, doc{"editorState": state}, 409)
	f.call(t, "PUT", path+"/settings", doc{"name": "still editable"}, 200)
}

func TestConcurrentTokenChanges(t *testing.T) {
	f := setup(t)
	ids := []string{f.create(t, "test-1"), f.create(t, "test-2")}
	codes := make(chan int, 2)
	for _, id := range ids {
		go func() {
			req := httptest.NewRequest("PUT", "/api/bots/"+id+"/settings", strings.NewReader(`{"token":"shared"}`))
			out := httptest.NewRecorder()
			f.mux.ServeHTTP(out, req)
			codes <- out.Code
		}()
	}
	a, b := <-codes, <-codes
	if min(a, b) != 200 || max(a, b) != 409 {
		t.Fatalf("shared token accepted %d/%d", a, b)
	}
}

func TestBackupAndRestore(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	f.call(t, "POST", "restore-bots", nil, 404)
	f.call(t, "DELETE", "bots/all", nil, 400)
	id := f.create(t, "test-1")
	path := "bots/" + id
	original := f.call(t, "GET", path, nil, 200)
	for _, name := range related {
		if _, err := f.db.Collection(name).InsertMany(ctx, []doc{{"botId": id}, {"botId": id}, {"botId": "other"}}); err != nil {
			t.Fatal(err)
		}
	}
	full := f.call(t, "GET", path+"/full", nil, 200)
	if full["loyaltyPromoCodes"] != nil || len(web.List(full["users"])) != 2 {
		t.Fatal(full)
	}
	if err := os.WriteFile(f.dir, []byte("file blocks directory"), 0600); err != nil {
		t.Fatal(err)
	}
	f.call(t, "DELETE", path, nil, 503)
	f.call(t, "GET", path, nil, 200)
	if err := os.Remove(f.dir); err != nil {
		t.Fatal(err)
	}
	f.call(t, "DELETE", path, nil, 200)
	f.call(t, "GET", path, nil, 404)
	files, err := filepath.Glob(filepath.Join(f.dir, "backup_"+id+"_*.json"))
	if err != nil || len(files) != 1 {
		t.Fatal(err, files)
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	var saved doc
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	for key, name := range related {
		rows := web.List(saved[key])
		if len(rows) != 2 || web.Map(rows[0])["botId"] != id {
			t.Fatal(key, rows)
		}
		if n, err := f.db.Collection(name).CountDocuments(ctx, doc{"botId": "other"}); err != nil || n != 1 {
			t.Fatal(name, n, err)
		}
		if n, err := f.db.Collection(name).CountDocuments(ctx, doc{"botId": id}); err != nil || n != 0 {
			t.Fatal(name, n, err)
		}
	}
	if err := os.WriteFile(filepath.Join(f.dir, "backup_bad.json"), []byte("{}{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := f.call(t, "POST", "restore-bots", nil, 200); web.Int(got["restoredCount"]) != 1 || web.Map(web.List(got["bots"])[0])["token"] != nil {
		t.Fatal(got)
	}
	restored := f.call(t, "GET", path, nil, 200)
	if restored["_id"] != original["_id"] || restored["createdAt"] != original["createdAt"] || restored["token"] != "test-1" {
		t.Fatal(restored)
	}
	// Node restore-bots recovers configurations only. Historical data remains in the backup.
	if after := f.call(t, "GET", path+"/full", nil, 200); len(web.List(after["users"])) != 0 {
		t.Fatal(after)
	}
	if got := f.call(t, "POST", "restore-bots", nil, 200); got["restoredCount"] != nil {
		t.Fatal(got)
	}
}

func TestReadLegacyBackup(t *testing.T) {
	input := `{"users":[{"name":"Леся"},{}],"bot":{"id":"1757925142179","name":"Тест","editorState":{"blocks":[]}},"promoCodes":[]}`
	cfg, err := readConfiguration(strings.NewReader(input))
	if err != nil || cfg["id"] != "1757925142179" || cfg["name"] != "Тест" {
		t.Fatal(cfg, err)
	}
	for _, bad := range []string{input[:len(input)-1], input[:len(input)-2], input + "{}", `{"bot":{},"users":[{},`, `[]`} {
		if _, err := readConfiguration(strings.NewReader(bad)); err == nil {
			t.Errorf("accepted corrupt backup %s", bad)
		}
	}
}
