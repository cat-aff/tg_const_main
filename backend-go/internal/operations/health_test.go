package operations

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"brandbot/internal/studio"
	"brandbot/internal/vouchers"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func TestPublishedIssues(t *testing.T) {
	blocks := bson.A{
		doc{"id": "start", "type": "start", "buttons": bson.A{doc{"label": "play", "target": "game"}}},
		doc{"id": "game", "type": "quiz", "title": "Quiz", "questions": bson.A{doc{"assets": bson.A{doc{"filename": "missing.png"}}}}},
		doc{"id": "hidden", "type": "trivia", "title": "Hidden"},
	}
	bot := doc{"id": "pilot", "editorState": doc{"studio": doc{"schemaVersion": 1, "revision": 1, "blocks": blocks}}, "studioDraft": doc{"blocks": bson.A{}}}
	active := studio.PublishedReachable(bot)
	s := Service{dir: t.TempDir()}
	issues := s.inspect("pilot", active, map[string]vouchers.StockInfo{"interactive/game": {Available: 2, Low: true}, "interactive/hidden": {}}, nil, nil, nil)
	if len(issues) != 2 || issues[0]["type"] != "stock" || issues[0]["critical"] != false || issues[1]["type"] != "media" {
		t.Fatal(issues)
	}
}

func TestOperations(t *testing.T) {
	if os.Getenv("API_DISPOSABLE_MONGO") != "1" {
		t.Skip("requires disposable Mongo")
	}
	ctx := t.Context()
	c, e := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:27017/?directConnection=true"))
	if e != nil {
		t.Fatal(e)
	}
	defer c.Disconnect(ctx)
	db := c.Database("ops_test_" + bson.NewObjectID().Hex())
	defer db.Drop(ctx)
	mux := http.NewServeMux()
	s := Register(mux, db, t.TempDir(), func() map[string]doc { return map[string]doc{"pilot": {"poll": time.Now().Unix()}} })
	vouchers.Register(mux, db)
	if e = vouchers.EnsureIndexes(ctx, db); e != nil {
		t.Fatal(e)
	}
	add := func(coll string, data doc) {
		if _, e := db.Collection(coll).InsertOne(ctx, data); e != nil {
			t.Fatal(e)
		}
	}
	add("bots", doc{"id": "pilot", "isActive": true, "token": "unpublished", "editorState": doc{"studio": doc{"blocks": bson.A{doc{"id": "game", "type": "quiz"}}}}})
	add("operationState", doc{"_id": "inventory", "checkedAt": time.Now(), "targets": bson.A{doc{"bot": "pilot", "scope": "game"}}})
	add("operationState", doc{"_id": "worker", "until": time.Now().Add(time.Minute)})
	add("backgroundJobs", doc{"status": "failed", "payload": "unpublished", "finished": time.Now()})
	add("message_campaigns", doc{"status": "preview", "text": "unpublished"})
	call := func(method, path, body string, want int) string {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, "/api/studio/"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		mux.ServeHTTP(rec, req)
		if rec.Code != want || strings.Contains(rec.Body.String(), "unpublished") {
			t.Fatalf("%s %d %s", path, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	call("GET", "vouchers/pilot/quiz/game", "", 200)
	deadline := func(scope, until string, want int) {
		call("PUT", "operations/deadline", fmt.Sprintf(`{"bot":"pilot","scope":%q,"until":%q}`, scope, until), want)
	}
	past := time.Now().Add(-time.Hour).Format(time.RFC3339)
	deadline("hidden", past, 400)
	deadline("game", past, 200)
	body := call("GET", "operations", "", 200)
	if s.critical.Load() != 2 || !strings.Contains(body, `"messages":[]`) {
		t.Fatal(body)
	}
	deadline("game", "", 200)
	call("GET", "operations", "", 200)
	if s.critical.Load() != 1 {
		t.Fatal("stale issue count")
	}
}
