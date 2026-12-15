package polling

import (
	"context"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"

	"brandbot/internal/scenario"
	"brandbot/internal/telegram"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func TestConcurrentLifecycle(t *testing.T) {
	if os.Getenv("API_DISPOSABLE_MONGO") != "1" {
		t.Skip("requires disposable MongoDB")
	}
	ctx := t.Context()
	client, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:27017/?directConnection=true"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Disconnect(ctx)
	db := client.Database("lifecycle_" + bson.NewObjectID().Hex())
	defer db.Drop(ctx)
	const id = "pilot"
	state := doc{"blocks": []doc{{"id": "start", "type": "start", "message": "Меню"}}}
	for _, name := range []string{id, "duplicate"} {
		if _, err := db.Collection("bots").InsertOne(ctx, doc{"id": name, "token": "123:stub", "editorState": state, "isActive": true}); err != nil {
			t.Fatal(err)
		}
	}
	api := telegram.NewGateway(true, t.TempDir())
	mock := &transport{events: make(chan []doc, 1), offsets: make(chan int64, 128)}
	api.HTTP = &http.Client{Transport: mock}
	m := New(ctx, db, api, nil)
	defer m.Stop(id)
	defer m.Stop("duplicate")
	if err = m.Start(ctx, id); err != nil {
		t.Fatal(err)
	}
	mock.offset(t, 0)
	if m.Start(ctx, "duplicate") == nil {
		t.Fatal("second worker for same token")
	}
	if _, err = db.Collection("bots").DeleteOne(ctx, doc{"id": "duplicate"}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Go(func() {
			switch i % 4 {
			case 0:
				m.Stop(id)
			case 1:
				m.Reload(id)
			case 2:
				m.reconcile()
			case 3:
				if err := m.Start(ctx, id); err != nil {
					t.Error(err)
				}
			}
			_ = m.Active()
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("lifecycle blocked")
	}
	m.reconcile()
	if len(m.Active()) != 1 || len(mock.messages()) != 0 {
		t.Fatal("unexpected startup side effects")
	}
	if _, err = db.Collection("bots").UpdateOne(ctx, doc{"id": id}, doc{"$set": doc{"isActive": false}}); err != nil {
		t.Fatal(err)
	}
	m.reconcile()
	if len(m.Active()) != 0 {
		t.Fatal("inactive worker restarted")
	}
}

func TestCheckpointOnShutdown(t *testing.T) {
	if os.Getenv("API_DISPOSABLE_MONGO") != "1" {
		t.Skip("requires disposable MongoDB")
	}
	ctx := t.Context()
	client, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:27017/?directConnection=true"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Disconnect(ctx)
	db := client.Database("shutdown_" + bson.NewObjectID().Hex())
	defer db.Drop(ctx)
	state := doc{"blocks": []doc{{"id": "start", "type": "start", "message": "Меню"}}}
	if _, err := db.Collection("bots").InsertOne(ctx, doc{"id": "pilot", "editorState": state, "isActive": true}); err != nil {
		t.Fatal(err)
	}
	id := int64(52)
	e := scenario.Event{BotID: "pilot", UserID: 5, ChatID: 5, UpdateID: &id, Update: scenario.Update{Text: "/start"}}
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	calls := 0
	send := func(*scenario.Delivery) error { calls++; cancel(); return nil }
	if _, err := scenario.NewLiveSessions(db).Process(run, e, "", send); err != nil {
		t.Fatal(err)
	}
	result, err := scenario.NewLiveSessions(db).Process(ctx, e, "", send)
	if err != nil || !result.Duplicate || calls != 1 {
		t.Fatal("already delivered on shutdown", result, err, calls)
	}
}
