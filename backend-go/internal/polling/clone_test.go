package polling

import (
	"os"
	"strings"
	"testing"

	"brandbot/internal/keyboard"
	"brandbot/internal/studio"
	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Optional read-only check on a sanitized local snapshot. No Manager or
// Telegram client is created, even if a document contains an unexpected token.
func TestSnapshotWorkers(t *testing.T) {
	if os.Getenv("BRANDBOT_CHECK_CLONE") != "1" {
		t.Skip("requires sanitized snapshot")
	}
	ctx := t.Context()
	client, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:27017/?directConnection=true"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Disconnect(ctx)
	db := client.Database("tg_const_main_clone")
	if err = db.Collection("_brandbot_snapshot").FindOne(ctx, doc{"source": "tg_const_main"}).Err(); err != nil {
		t.Fatal("missing snapshot metadata")
	}
	cursor, err := db.Collection("bots").Find(ctx, doc{})
	if err != nil {
		t.Fatal(err)
	}
	defer cursor.Close(ctx)
	bots, blocks, questions := 0, 0, 0
	for cursor.Next(ctx) {
		var row doc
		if cursor.Decode(&row) != nil || !strings.HasPrefix(web.String(row["token"]), "test-") {
			t.Fatal("expected sanitized bot")
		}
		bots++
		projected := doc{"studio": doc{"revision": 1, "blocks": studio.Bot(row)["blocks"]}}
		for _, state := range []doc{web.Map(row["editorState"]), projected} {
			var w worker
			if err := w.compile(state); err != nil {
				t.Fatalf("bot %d: %v", bots, err)
			}
			for _, b := range w.blocks {
				blocks++
				if _, err := w.navigation(b, keyboard.Options{}); err != nil {
					t.Fatalf("bot %d navigation: %v", bots, err)
				}
				for i := range b.Questions {
					questions++
					if _, err := w.navigation(b, keyboard.Options{QuestionIndex: &i}); err != nil {
						t.Fatalf("bot %d question %d: %v", bots, i, err)
					}
				}
			}
		}
	}
	if cursor.Err() != nil || bots == 0 {
		t.Fatal("snapshot read failed")
	}
	t.Logf("compiled %d bots, %d blocks and %d question layouts", bots, blocks, questions)
}
