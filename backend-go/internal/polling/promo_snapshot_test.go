package polling

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"brandbot/internal/promo"
	"brandbot/internal/rewards"
	"brandbot/internal/schema"
	"brandbot/internal/telegram"
	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func TestPromoStatusHonorsManualOverride(t *testing.T) {
	t.Setenv("PROMO_BOTS", `{"bot":{"key":"12345678123456781234567812345678","pageBlockId":"offer"}}`)
	t.Setenv("PROMO_API_URL", "https://example.invalid/api/promo-delivery/")
	b := &block{Type: "message"}
	w := &worker{promos: promo.New("bot", nil), blocks: map[string]*block{"offer": b}, revision: 5, done: make(chan struct{})}
	m := &Manager{bots: map[string]*worker{"bot": w}}
	status := m.PromoStatus("bot")
	if ids := status["blocks"].([]string); len(ids) != 1 || ids[0] != "offer" || status["revision"] != int64(5) {
		t.Fatal(status)
	}
	b.PromoManual = true
	if w.promoPage("offer", b) || len(m.PromoStatus("bot")["blocks"].([]string)) != 0 {
		t.Fatal("manual block still accepts an automatic page")
	}
	close(w.done)
	if m.PromoStatus("bot")["state"] != "stopped" {
		t.Fatal("stopped bot reported live")
	}
}

// Opt-in replay on a sanitized, isolated copy. Only the two editor states
// are read. Telegram and ApproverBot both use local test transports.
func TestPromoSnapshot(t *testing.T) {
	if os.Getenv("PROMO_REPLAY_CLONE") != "1" {
		t.Skip("requires sanitized snapshot")
	}
	ctx := t.Context()
	conn, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:27017/?directConnection=true"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Disconnect(ctx)
	source := conn.Database("tg_const_main_clone")
	if source.Collection("_brandbot_snapshot").FindOne(ctx, doc{"source": "tg_const_main"}).Err() != nil {
		t.Fatal("missing snapshot marker")
	}
	db := conn.Database("promo_replay_" + bson.NewObjectID().Hex())
	defer db.Drop(ctx)
	if err = schema.Ensure(ctx, db); err != nil {
		t.Fatal(err)
	}
	store, err := rewards.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	bindings := map[string][3]string{"1785315642907": {"1785315850296", "🎁 Промокод", "VEL-TEST"}, "1794917561567": {"1794917639172", "➡️ Промокод", "NAV-TEST"}}
	cfg := map[string]doc{}
	for id, pair := range bindings {
		cfg[id] = doc{"key": strings.Repeat(id, 3), "testers": []int{77}, "pageBlockId": pair[0], "pageOnly": true}
	}
	encoded, _ := json.Marshal(cfg)
	t.Setenv("PROMO_BOTS", string(encoded))
	receipts := make(chan string, 8)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body doc
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			t.Error("invalid payload")
			return
		}
		id := web.String(body["bot_id"])
		if cfg[id] == nil || r.Header.Get("Authorization") != "Bearer "+strings.Repeat(id, 3) {
			t.Error("wrong bot key")
			return
		}
		if r.URL.Path == "/current" {
			if web.Map(body["capabilities"])["has_page"] != true {
				t.Error("block not bound")
			}
			json.NewEncoder(w).Encode(doc{"job": doc{"request_id": strings.Repeat("a", 32), "audience": "test", "delivery": "page", "completed": []string{}, "lease_until": time.Now().Add(35 * time.Second), "expires_at": time.Now().Add(time.Hour), "page": bindings[id][2], "message": "test", "buttons": []any{}, "media_kind": "video", "media_id": "native_video"}})
		} else if body["result"] == "done" && body["action"] == "page" {
			receipts <- id
			w.Write([]byte("{}"))
		}
	}))
	defer server.Close()
	cert := filepath.Join(t.TempDir(), "test.pem")
	if err = os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", cert)
	t.Setenv("PROMO_API_URL", server.URL+"/")
	for bot, pair := range bindings {
		t.Run(bot, func(t *testing.T) {
			var row doc
			err := source.Collection("bots").FindOne(ctx, doc{"id": bot, "isActive": true, "token": doc{"$regex": "^test-"}}, options.FindOne().SetProjection(doc{"editorState": 1})).Decode(&row)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = db.Collection("bots").InsertOne(ctx, doc{"id": bot, "isActive": true, "token": "123:stub", "editorState": row["editorState"]}); err != nil {
				t.Fatal(err)
			}
			mock := &transport{events: make(chan []doc, 1), offsets: make(chan int64, 2)}
			gateway := telegram.NewGateway(true, t.TempDir())
			gateway.HTTP = &http.Client{Transport: mock}
			m := New(ctx, db, gateway, store)
			m.PromoReview = func(context.Context, string, promo.Config, promo.Job) (promo.Report, error) {
				t.Error("unexpected broadcast")
				return promo.Report{}, nil
			}
			if err = m.Start(ctx, bot); err != nil {
				t.Fatal(err)
			}
			defer m.Stop(bot)
			mock.offset(t, 0)
			push := func(n, uid int, text string) doc {
				person := doc{"id": uid}
				mock.events <- []doc{{"update_id": n, "message": doc{"from": person, "chat": person, "text": text}}}
				mock.offset(t, int64(n+1))
				list := mock.messages()
				if len(list) == 0 {
					t.Fatal("no response")
				}
				return list[len(list)-1]
			}
			push(1, 77, "/start")
			select {
			case id := <-receipts:
				if id != bot {
					t.Fatal("receipt for wrong bot")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("no receipt")
			}
			message := push(2, 77, pair[1])
			if message["method"] != "sendVideo" || message["video"] != "native_video" || message["caption"] != pair[2] || message["reply_markup"] == nil {
				t.Fatalf("wrong pilot page, method %v", message["method"])
			}
			push(3, 78, "/start")
			message = push(4, 78, pair[1])
			if !strings.Contains(web.String(message["text"]), "БЕЗДЕП") {
				t.Fatal("non-tester page changed")
			}
		})
	}
}
