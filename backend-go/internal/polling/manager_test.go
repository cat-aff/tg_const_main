package polling

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"brandbot/internal/keyboard"
	"brandbot/internal/rewards"
	"brandbot/internal/schema"
	"brandbot/internal/telegram"
	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type transport struct {
	mu         sync.Mutex
	calls      []doc
	events     chan []doc
	offsets    chan int64
	rejectNext int
}

func (m *transport) RoundTrip(r *http.Request) (*http.Response, error) {
	defer r.Body.Close()
	method := filepath.Base(r.URL.Path)
	body := doc{}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart") {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			return nil, err
		}
		defer r.MultipartForm.RemoveAll()
		for k := range r.MultipartForm.Value {
			body[k] = r.FormValue(k)
		}
		for k, v := range r.MultipartForm.File {
			body[k] = v[0].Filename
		}
	} else if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		return nil, err
	}
	body["method"] = method
	m.mu.Lock()
	if method == "sendMessage" && m.rejectNext != 0 {
		status := m.rejectNext
		m.rejectNext = 0
		m.mu.Unlock()
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(`{"ok":false}`))}, nil
	}
	m.calls = append(m.calls, body)
	m.mu.Unlock()
	var result any = true
	if method == "getMe" {
		result = doc{"id": 123, "username": "pilot_bot", "is_bot": true}
	}
	if method == "getUpdates" {
		select {
		case m.offsets <- web.Int(body["offset"]):
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
		select {
		case result = <-m.events:
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	}
	raw, _ := json.Marshal(doc{"ok": true, "result": result})
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
}
func (m *transport) messages() []doc {
	m.mu.Lock()
	defer m.mu.Unlock()
	var result []doc
	for _, call := range m.calls {
		if strings.HasPrefix(web.String(call["method"]), "send") {
			result = append(result, call)
		}
	}
	return result
}
func (m *transport) offset(t *testing.T, expected int64) {
	t.Helper()
	select {
	case offset := <-m.offsets:
		if offset != expected {
			t.Fatalf("offset got %d expected %d", offset, expected)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("no poll after update %d", expected)
	}
}
func callback(t *testing.T, msg doc, label string) string {
	t.Helper()
	buttons := web.List(web.Map(msg["reply_markup"])["inline_keyboard"])
	if len(buttons) == 0 {
		t.Fatal("missing buttons", msg)
	}
	for _, row := range buttons {
		for _, raw := range web.List(row) {
			b := web.Map(raw)
			if b["text"] == label && strings.HasPrefix(web.String(b["callback_data"]), "bb:") {
				return web.String(b["callback_data"])
			}
		}
	}
	t.Fatalf("no callback for %q in %v", label, buttons)
	return ""
}

func TestPollThroughRestart(t *testing.T) {
	if os.Getenv("API_DISPOSABLE_MONGO") != "1" {
		t.Skip("requires disposable MongoDB")
	}
	ctx := t.Context()
	client, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:27017/?directConnection=true"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Disconnect(ctx)
	db := client.Database("poll_test_" + bson.NewObjectID().Hex())
	defer db.Drop(ctx)
	if err = schema.Ensure(ctx, db); err != nil {
		t.Fatal(err)
	}
	store, err := rewards.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	const bot = "pilot"
	blocks := []doc{
		{"id": "start", "type": "start", "text": "**Привет**", "textFormatted": true, "buttons": []doc{{"id": "open", "label": "Почати", "placement": "inline", "target": "quiz"}}},
		{"id": "quiz", "type": "quiz", "systemKeyboardMode": "inline", "questions": []doc{
			{"text": "Первый вопрос", "options": []string{"Да", "Ні"}, "correct": 0},
			{"text": "Второй вопрос", "options": []string{"Ок", "Стоп"}, "correct": 0},
		}, "successTarget": "done"},
		{"id": "done", "type": "message", "text": "Готово", "command": "done", "assets": []doc{{"filename": "a.png", "type": "image/png"}}},
		{"id": "trivia", "type": "trivia", "text": "Город?", "answer": "Київ, Киев", "command": "ask"},
	}
	state := doc{"studio": doc{"revision": 7, "blocks": blocks}}
	if _, err = db.Collection("bots").InsertOne(ctx, doc{"id": bot, "isActive": true, "token": "123:stub", "editorState": state}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"quiz", "trivia"} {
		_, err = db.Collection("promocodes").InsertOne(ctx, doc{"botId": bot, "quizId": id, "code": "CODE-" + id, "activated": false})
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	if err = os.WriteFile(filepath.Join(dir, "a.png"), []byte("image"), 0600); err != nil {
		t.Fatal(err)
	}
	mock := &transport{events: make(chan []doc, 1), offsets: make(chan int64, 2)}
	start := func() *Manager {
		gateway := telegram.NewGateway(true, dir)
		gateway.HTTP = &http.Client{Transport: mock}
		m := New(ctx, db, gateway, store)
		m.Loyalty = func(context.Context, string, int64) (string, error) { return "Лояльность", nil }
		if err := m.Start(ctx, bot); err != nil {
			t.Fatal(err)
		}
		mock.offset(t, 0)
		return m
	}
	from := doc{"id": 301, "first_name": "Іван"}
	msg := func(id int, text string) doc {
		return doc{"update_id": id, "message": doc{"from": from, "chat": from, "text": text}}
	}
	cb := func(id int, key string) doc {
		return doc{"update_id": id, "callback_query": doc{"id": fmt.Sprint(id), "from": from, "data": key, "message": doc{"chat": from}}}
	}
	push := func(batch ...doc) doc {
		t.Helper()
		mock.events <- batch
		mock.offset(t, web.Int(batch[len(batch)-1]["update_id"])+1)
		list := mock.messages()
		if len(list) == 0 {
			t.Fatal("no messages")
		}
		return list[len(list)-1]
	}
	t.Setenv("BRANDBOT_TELEGRAM_CUTOVER_UNIX", "100")
	m := start()
	defer m.Stop(bot)
	old := msg(1, "/start")
	web.Map(old["message"])["date"] = 99
	botInput := msg(2, "/start")
	web.Map(botInput["message"])["from"] = doc{"id": 123, "is_bot": true}
	member := func(id int, date int, status string) doc {
		return doc{"update_id": id, "my_chat_member": doc{"from": from, "chat": from, "date": date, "new_chat_member": doc{"status": status}}}
	}
	missingID := msg(0, "/start")
	delete(missingID, "update_id")
	mock.events <- []doc{missingID, old, botInput, msg(3, "/unknown"), msg(4, "/start@other_bot"), cb(5, "bb:expired"),
		member(6, 99, "member"), {"update_id": 7, "message": doc{"text": []int{1}}}}
	mock.offset(t, 8)
	if len(mock.messages()) != 0 {
		t.Fatal("startup produced unsolicited messages")
	}
	for _, name := range []string{"users", "dailyactivitystats", "usernavigationpaths"} {
		if n, err := db.Collection(name).CountDocuments(ctx, doc{}); err != nil || n != 0 {
			t.Fatalf("unexpected startup writes to %s: %d %v", name, n, err)
		}
	}
	boundary := msg(10, "/start@PiLoT_BoT ad_launch")
	web.Map(boundary["message"])["date"] = 100
	first := push(boundary)
	if first["text"] != "<b>Привет</b>" || !m.Active()[bot] {
		t.Fatal(first)
	}
	click := cb(11, callback(t, first, "Начать"))
	web.Map(web.Map(click["callback_query"])["message"])["date"] = 99
	q := push(click)
	if q["text"] != "Первый вопрос" {
		t.Fatal(q)
	}
	callback(t, q, "Нет")
	q2 := push(cb(12, callback(t, q, "Да")))
	if q2["text"] != "Второй вопрос" {
		t.Fatal(q2)
	}
	m.Stop(bot)
	t.Setenv("BRANDBOT_TELEGRAM_CUTOVER_UNIX", "")
	next := start()
	defer next.Stop(bot)
	answer := cb(13, callback(t, q2, "Ок"))
	result := push(cb(12, callback(t, q, "Да")), answer)
	if !strings.Contains(web.String(result["text"]), "<code>CODE-quiz</code>") {
		t.Fatal(result)
	}
	after := push(answer, cb(14, callback(t, result, "Продолжить")))
	if after["caption"] != "Готово" || after["photo"] != "a.png" {
		t.Fatal(after)
	}
	trivia := push(msg(15, "/ask"), msg(16, "Ні"), msg(17, "КИЇВ"))
	if !strings.Contains(web.String(trivia["text"]), "CODE-trivia") {
		t.Fatal(trivia)
	}
	if push(msg(18, "/loyalty"))["text"] != "Лояльность" {
		t.Fatal("loyalty")
	}
	if push(msg(19, "/help"))["text"] != help {
		t.Fatal("help")
	}
	for name, filter := range map[string]doc{
		"users":               {"userId": 301, "firstSource": "ad_launch", "isSubscribed": true},
		"dailyactivitystats":  {"activeUsers": 1, "totalCommands": 1, "totalButtonClicks": 2},
		"quizstats":           {"percentage": 100, "correctAnswers": 2, "answers.1.answer": "Ок"},
		"triviastats":         {"success": true, "userAnswer": "КИЇВ"},
		"buttonstats":         {"clickCount": 1, "buttonId": "open"},
		"usernavigationpaths": {"action": "enter", "previousBlockId": "start", "blockId": "quiz"},
	} {
		if n, err := db.Collection(name).CountDocuments(ctx, filter); err != nil || n != 1 {
			t.Errorf("%s count=%d err=%v", name, n, err)
		}
	}
	if n, err := db.Collection("promocodes").CountDocuments(ctx, doc{"activatedBy": 301}); err != nil || n != 2 {
		t.Fatal("wrong number of allocations", n, err)
	}
	for _, filter := range []doc{
		{"action": "exit", "blockId": "start", "blockName": "start"},
		{"action": "enter", "blockId": "done", "buttonId": "quiz_success", "previousBlockId": "quiz"},
	} {
		if n, err := db.Collection("usernavigationpaths").CountDocuments(ctx, filter); err != nil || n != 1 {
			t.Fatalf("path %v: n=%d err=%v", filter, n, err)
		}
	}
	if n := len(mock.messages()); n != 10 {
		t.Fatalf("duplicate sends: %d", n)
	}
	pending := msg(20, "/start")
	web.Map(pending["message"])["date"] = 99
	if got := push(pending); got["text"] != "<b>Привет</b>" {
		t.Fatal("ordinary restart discarded pending update", got)
	}
	if got := push(msg(21, "/ask")); got["text"] != "Вы уже прошли эту викторину." {
		t.Fatal(got)
	}
	newUser := msg(22, "/start done")
	web.Map(newUser["message"])["from"] = doc{"id": 302}
	web.Map(newUser["message"])["chat"] = doc{"id": 302}
	if got := push(newUser); got["caption"] != "Готово" {
		t.Fatal(got)
	}
	if err := db.Collection("users").FindOne(ctx, doc{"userId": 302, "firstSource": "direct", "sourceDetails.type": "deep_link"}).Err(); err != nil {
		t.Fatal(err)
	}
	next.Stop(bot)
	// Publish a legacy flow and simulate a failure after allocation.
	{
		const quizID = 1757925142179
		legacy := doc{"blocks": []doc{
			{"id": "start", "type": "start", "message": "Меню", "buttons": []doc{{"text": "Поїхали", "id": 9}}},
			{"id": quizID, "type": "quiz", "returnToStartOnComplete": true, "questions": []doc{{"message": "Питання", "buttons": []doc{{"text": "Да", "isCorrect": true}}}}},
		}, "connections": []doc{{"from": doc{"blockId": "start", "buttonId": 9}, "to": quizID}}}
		if _, err := db.Collection("bots").UpdateOne(ctx, doc{"id": bot}, doc{"$set": doc{"editorState": legacy, "updatedAt": time.Now()}}); err != nil {
			t.Fatal(err)
		}
		for _, code := range []string{"ABC", "DEF"} {
			if _, err := db.Collection("promocodes").InsertOne(ctx, doc{"botId": bot, "quizId": fmt.Sprint(quizID), "code": code, "activated": false}); err != nil {
				t.Fatal(err)
			}
		}
		legacyWorker := start()
		defer legacyWorker.Stop(bot)
		if got := push(msg(23, "/start"), msg(24, "Поехали")); got["text"] != "Вопрос" {
			t.Fatal(got)
		}
		mock.mu.Lock()
		mock.rejectNext = 502
		mock.mu.Unlock()
		mock.events <- []doc{msg(25, "Да")}
		select {
		case <-legacyWorker.bots[bot].done:
		case <-time.After(5 * time.Second):
			t.Fatal("failed send should leave the update unacknowledged")
		}
		if legacyWorker.Active()[bot] {
			t.Fatal("worker reported healthy after exit")
		}
		legacyWorker.Stop(bot)
		restarted := start()
		defer restarted.Stop(bot)
		if got := push(msg(25, "Да")); got["text"] != "Меню" {
			t.Fatal(got)
		}
		sent := mock.messages()
		if !strings.Contains(web.String(sent[len(sent)-2]["text"]), "<code>ABC</code>") {
			t.Fatal("lost the original voucher")
		}
		for _, collection := range []string{"promocodes", "quizstats"} {
			if n, err := db.Collection(collection).CountDocuments(ctx, doc{"$or": []doc{{"quizId": fmt.Sprint(quizID), "activated": true}, {"blockId": fmt.Sprint(quizID)}}}); n != 1 || err != nil {
				t.Fatalf("%s count=%d err=%v", collection, n, err)
			}
		}
		batch := []doc{member(26, 101, "kicked"), msg(27, "/start")}
		push(batch...)
		restarted.Stop(bot)
		replay := start()
		defer replay.Stop(bot)
		before := len(mock.messages())
		push(batch...)
		if len(mock.messages()) != before {
			t.Fatal("replayed /start sent twice")
		}
		if err := db.Collection("users").FindOne(ctx, doc{"userId": 301, "isSubscribed": true, "subscriptionHistory": doc{"$size": 2}}).Err(); err != nil {
			t.Fatal("replayed member update overrode later subscription", err)
		}
		mock.mu.Lock()
		mock.rejectNext = 403
		mock.mu.Unlock()
		push(msg(28, "/start"))
		if len(mock.messages()) != before {
			t.Fatal("blocked chat received a fallback")
		}
		if err := db.Collection("users").FindOne(ctx, doc{"userId": 301, "isSubscribed": false}).Err(); err != nil {
			t.Fatal("blocked chat remained subscribed", err)
		}
		mock.mu.Lock()
		mock.rejectNext = 400
		mock.mu.Unlock()
		if got := push(msg(29, "/start"), msg(30, "/start")); got["text"] != "Меню" || len(mock.messages()) != before+2 {
			t.Fatal("bad message stalled polling", got)
		}
		for n, cmd := range []string{"/unsubscribe", "/subscribe"} {
			off := n == 0
			sent := len(mock.messages())
			event := msg(31+n, cmd)
			push(event, event)
			if len(mock.messages()) != sent+1 {
				t.Fatal("preference confirmation sent twice or missing")
			}
			if err := db.Collection("users").FindOne(ctx, doc{"userId": 301, "notificationsDisabled": off}).Err(); err != nil {
				t.Fatal(cmd, err)
			}
		}
	}
}

func TestCutoverRejectsInvalidConfiguration(t *testing.T) {
	for _, value := range []string{"not-a-date", "-1", "1700000000000"} {
		t.Setenv("BRANDBOT_TELEGRAM_CUTOVER_UNIX", value)
		if _, err := telegramCutover(); err == nil {
			t.Fatalf("invalid cutoff accepted: %s", value)
		}
	}
}

func TestCommandMenuDoesNotDisablePublishedBlocks(t *testing.T) {
	for _, studio := range []bool{true, false} {
		var w worker
		state := doc{"blocks": bson.A{
			doc{"id": "start", "type": "start", "text": "Старт"},
			doc{"id": "bonus", "type": "message", "command": "bonuses", "title": "Повідомлення 2", "name": "Повідомлення 2", "description": "Бонусы", "text": "Выбери бонус", "buttons": bson.A{doc{"id": "weekly", "label": "Weekly бонусы", "text": "Weekly бонусы", "target": "start"}}},
			doc{"id": "other", "type": "message", "command": "rules", "title": "Повідомлення 3", "name": "Повідомлення 3", "text": "Правила"},
		}}
		if studio {
			state["revision"] = 1
			state = doc{"studio": state}
		}
		if err := w.compile(state); err != nil {
			t.Fatal(err)
		}
		if len(w.commands) != 2 || w.commands[0]["description"] != "Бонусы" || w.commands[1]["description"] != "rules" {
			t.Fatal(w.commands)
		}
		b := w.blocks["bonus"]
		if b.Text != "Выбери бонус" || len(b.Buttons) != 1 || b.Buttons[0].Label != "Weekly бонусы" || w.blocks["other"].Text != "Правила" {
			t.Fatal(b)
		}
	}
}

func TestLegacyRuntime(t *testing.T) {
	var w worker
	state := doc{"blocks": bson.A{doc{"id": "start", "type": "start", "buttons": bson.A{doc{"text": "Поїхали", "id": 9}}},
		doc{"id": 1757925142179, "type": "quiz", "questions": bson.A{doc{"message": "Питання", "buttons": bson.A{doc{"text": "Да", "isCorrect": true}}}}}}}
	if err := w.compile(state); err != nil {
		t.Fatal(err)
	}
	i := 0
	layout, err := w.navigation(w.blocks["1757925142179"], keyboard.Options{QuestionIndex: &i})
	if err != nil || layout.Keyboard[0][0]["text"] != "Да" {
		t.Fatal(layout, err)
	}
}
