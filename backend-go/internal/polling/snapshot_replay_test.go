package polling

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"

	"brandbot/internal/rewards"
	"brandbot/internal/schema"
	"brandbot/internal/telegram"
	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Replay the active snapshot against a fresh database and a mock Telegram
// transport. Production tokens are never accepted or used in the test.
func TestSnapshotReplay(t *testing.T) {
	if os.Getenv("BRANDBOT_REPLAY_CLONE") != "1" {
		t.Skip("requires disposable MongoDB with sanitized snapshot")
	}
	ctx := t.Context()
	client, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:27017/?directConnection=true"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Disconnect(ctx)
	source := client.Database("tg_const_main_clone")
	if source.Collection("_brandbot_snapshot").FindOne(ctx, doc{"source": "tg_const_main"}).Err() != nil {
		t.Fatal("missing snapshot marker")
	}
	db := client.Database("replay_" + bson.NewObjectID().Hex())
	defer db.Drop(ctx)
	if err = schema.Ensure(ctx, db); err != nil {
		t.Fatal(err)
	}
	store, err := rewards.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	cur, err := source.Collection("bots").Find(ctx, doc{"isActive": true}, options.Find().SetProjection(doc{"id": 1, "editorState": 1, "token": 1}))
	if err != nil {
		t.Fatal(err)
	}
	defer cur.Close(ctx)
	t.Setenv("BRANDBOT_TELEGRAM_CUTOVER_UNIX", "100")
	count := 0
	for cur.Next(ctx) {
		var row doc
		if cur.Decode(&row) != nil || !strings.HasPrefix(web.String(row["token"]), "test-") {
			t.Fatal("invalid snapshot")
		}
		count++
		id := web.String(row["id"])
		row["isActive"] = true
		row["token"] = fmt.Sprintf("%d:stub", count)
		if _, err = db.Collection("bots").InsertOne(ctx, row); err != nil {
			t.Fatal(err)
		}
		mock := &transport{events: make(chan []doc, 1), offsets: make(chan int64, 2)}
		dir := os.Getenv("BRANDBOT_TEST_UPLOADS")
		if dir == "" {
			dir = t.TempDir()
		}
		api := telegram.NewGateway(true, dir)
		api.HTTP = &http.Client{Transport: mock}
		m := New(ctx, db, api, store)
		person := doc{"id": 12345}
		start := func(id, date int) doc {
			return doc{"update_id": id, "message": doc{"date": date, "chat": person, "from": person, "text": "/start"}}
		}
		for run := range 2 {
			if err = m.Start(ctx, id); err != nil {
				t.Fatal(err)
			}
			mock.offset(t, 0)
			before := len(mock.messages())
			mock.events <- []doc{start(1, 99)}
			mock.offset(t, 2)
			if len(mock.messages()) != before {
				t.Fatal("unexpected startup message")
			}
			mock.events <- []doc{start(2, 100)}
			mock.offset(t, 3)
			m.Stop(id)
			sent := mock.messages()
			if len(sent) == 0 || run == 1 && len(sent) != before {
				t.Fatalf("bot %d invalid start or duplicate on restart", count)
			}
			for _, msg := range sent {
				if strings.Contains(web.String(msg["text"]), "Этот блок недоступен") {
					t.Fatalf("bot %d fallback", count)
				}
			}
		}
	}
	if cur.Err() != nil || count == 0 {
		t.Fatal("failed to replay snapshot")
	}
	t.Logf("verified /start, stale update and restart replay with %d active bots", count)
}
