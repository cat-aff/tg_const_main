package loyalty

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"brandbot/internal/telegram"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func TestFormatMessage(t *testing.T) {
	cfg := bson.M{
		"messages":       bson.M{"24h": bson.M{"enabled": true, "message": "\"Награда <тут>\nУсловие \"бонус\"\n[Условия](https://example.test/)\n\""}, "7d": bson.M{"enabled": true}},
		"periodSettings": bson.M{"24h": bson.M{"name": "Старт & бонус"}},
	}
	vouchers := []bson.M{{"period": "24h", "code": "A<&>", "activatedAt": time.Date(2026, 12, 10, 12, 0, 0, 0, time.Local)}}
	text := FormatMessage(1441*60000, true, cfg, vouchers)
	want := `<b>🎁 Система лояльности</b>

📅 Вы с нами: <b>1 день, 1 минута</b>
Статус: 🟢 Подписан

⏳ <b>Следующий бонус · 7 дней</b>
Осталось: 5 дней, 23 часа, 59 минут

<b>🎫 Полученные промокоды</b>

<b>Старт &amp; бонус</b> · 10.12.2026
Награда &lt;тут&gt;
Условие "бонус"
<a href="https://example.test/">Условия</a>
🎫 Промокод: <code>A&lt;&amp;&gt;</code>`
	if text != want {
		t.Fatalf("loyalty message mismatch: %s", text)
	}
	if !strings.Contains(FormatMessage(0, false, nil, nil), "🔴 Отписан (время на паузе)") {
		t.Error("missing pause")
	}
	if !strings.Contains(FormatMessage(7*86400000, true, cfg, vouchers), "Бонус уже доступен!") {
		t.Error("threshold not reached")
	}
	vouchers = append(vouchers, bson.M{"period": "7d", "code": "B"})
	if !strings.Contains(FormatMessage(7*86400000, true, cfg, vouchers), "Вы получили все доступные награды!") {
		t.Error("incomplete")
	}
	for n, want := range map[int64]string{0: "0 минут", 1: "1 минута", 11: "11 минут", 14: "14 минут", 22: "22 минуты", 1000: "1\u00a0000 минут"} {
		if russianUnit(n, "minute") != want {
			t.Error(n)
		}
	}
}

type captureSend func(*http.Request) (*http.Response, error)

func (c captureSend) RoundTrip(req *http.Request) (*http.Response, error) { return c(req) }

func TestMongoLoyaltyExportAndResend(t *testing.T) {
	if os.Getenv("LOYALTY_DISPOSABLE_MONGO") != "1" {
		t.Skip("requires disposable local MongoDB")
	}
	ctx := t.Context()
	client, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:27017/?directConnection=true"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Disconnect(ctx)
	db := client.Database("loyalty_export_" + bson.NewObjectID().Hex())
	defer db.Drop(ctx)
	gateway := telegram.NewGateway(false, "")
	var notifications []string
	gateway.HTTP.Transport = captureSend(func(req *http.Request) (*http.Response, error) {
		var msg struct {
			Text  string `json:"text"`
			Chat  int64  `json:"chat_id"`
			Parse string `json:"parse_mode"`
		}
		if err := json.NewDecoder(req.Body).Decode(&msg); err != nil {
			t.Fatal(err)
		}
		if msg.Parse != "HTML" || msg.Chat != 42 {
			t.Error("unexpected recipient or mode")
		}
		notifications = append(notifications, msg.Text)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true}`))}, nil
	})
	s := Service{db: db, tg: gateway}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/export-loyalty-stats/{botId}", s.export)
	mux.HandleFunc("POST /api/resend-loyalty-promocode-messages/{botId}", s.resend)
	request := func(method, path string, want int) string {
		t.Helper()
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		if w.Code != want {
			t.Fatalf("%s got %d: %s", path, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	const download = "/api/export-loyalty-stats/b"
	const send = "/api/resend-loyalty-promocode-messages/b"
	const period = "period-0123456789abcdef01234567"
	request("GET", download, 404)
	if !strings.Contains(request("POST", send, 200), `"totalPromoCodes":0`) {
		t.Fatal("empty result")
	}
	now := time.Now()
	for name, rows := range map[string][]bson.M{
		"bots":           {{"id": "b", "token": "123:test-only"}},
		"users":          {{"botId": "b", "userId": 42, "username": "=fixture<&>", "isSubscribed": true, "firstSubscribedAt": time.Date(2025, 2, 1, 1, 2, 3, 0, time.UTC)}},
		"loyaltyconfigs": {{"botId": "b", "periodSettings": bson.M{period: bson.M{"enabled": true, "name": "Custom", "duration": bson.M{"unit": "minute", "amount": 2}}}}},
		"loyaltypromocodes": {
			{"botId": "b", "code": "EARLIER", "period": period, "activated": true, "activatedBy": 42, "activatedAt": now.Add(-25 * time.Hour)},
			{"botId": "b", "code": "TODAY", "period": period, "activated": true, "activatedBy": 42, "activatedAt": now.Add(-time.Hour)},
			{"botId": "b", "code": "<A>", "period": "1m", "activated": true, "activatedBy": 42, "activatedAt": now},
			{"botId": "b", "code": "STOCK", "period": period, "activated": false},
			{"botId": "other", "code": "OTHER", "period": period, "activated": true, "activatedBy": 42, "activatedAt": now},
		},
	} {
		if _, err := db.Collection(name).InsertMany(ctx, rows); err != nil {
			t.Fatal(err)
		}
	}
	csv := request("GET", download, 200)
	for _, want := range []string{"\ufeff\"ID пользователя\"", `"'=fixture<&>"`, "2025-02-01T01:02:03.000Z", period + " Промокод", `"EARLIER"`, `"Custom","2","минута"`, period + `","3","1","2"`} {
		if !strings.Contains(csv, want) {
			t.Errorf("missing CSV value %q", want)
		}
	}
	for _, wrong := range []string{"OTHER", "TODAY", "STOCK"} {
		if strings.Contains(csv, wrong) {
			t.Errorf("incorrect CSV value %s", wrong)
		}
	}
	request("POST", send, 503)
	gateway.Enabled = true
	report := request("POST", send, 200)
	if !strings.Contains(report, `"messagesSent":1`) || !strings.Contains(report, `"totalPromoCodes":2`) {
		t.Error("incorrect resend statistics")
	}
	if len(notifications) != 1 || !strings.Contains(notifications[0], "TODAY") || !strings.Contains(notifications[0], "&lt;A&gt;") || strings.Contains(notifications[0], "EARLIER") {
		t.Error("wrong resend group")
	}
}
