package vouchers

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"brandbot/internal/studio"
	"brandbot/internal/web"
	"github.com/xuri/excelize/v2"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func TestAvailabilityAndInput(t *testing.T) {
	for k := range noHistory {
		if !protected(doc{k: 1}) || protected(doc{k: nil}) || protected(doc{"activated": true, k: 1}) {
			t.Fatal(k)
		}
	}
	got, err := codeList([]any{" x ", "y", "x"})
	if err != nil || !slices.Equal(got, []string{"x", "y"}) {
		t.Fatal(got, err)
	}
	for _, test := range [][]any{nil, {"x\ny"}, {""}, {nil}, {1}, {strings.Repeat("😀", 129)}, make([]any, 20001)} {
		if _, err := codeList(test); err == nil {
			t.Fatal("invalid codes accepted")
		}
	}
	for _, test := range []string{"status=protected", "page=0", "page=10001", "status=missing", "search=x&search=y"} {
		if _, err := parseFilters(httptest.NewRequest("GET", "/?"+test, nil), false); err == nil {
			t.Fatal(test)
		}
	}
	for _, quiz := range []bool{false, true} {
		codes, err := parseCSV(strings.NewReader("\uFEFFCode,User\r\n first,1\r\n\nsecond\n"), quiz)
		if err != nil || !slices.Equal(codes, []string{"first", "second"}) {
			t.Fatal(codes, err)
		}
	}
}
func send(mux *http.ServeMux, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	return w
}
func payload(t *testing.T, w *httptest.ResponseRecorder) doc {
	t.Helper()
	var result doc
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	return result
}
func upload(t *testing.T, mux *http.ServeMux, path, codes string) doc {
	t.Helper()
	var data bytes.Buffer
	writer := multipart.NewWriter(&data)
	if err := writer.WriteField("botId", "bot"); err != nil {
		t.Fatal(err)
	}
	if err := writer.WriteField("quizId", "42"); err != nil {
		t.Fatal(err)
	}
	file, err := writer.CreateFormFile("promocodes", "stock.csv")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = file.Write([]byte(codes)); err != nil {
		t.Fatal(err)
	}
	if err = writer.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", path, &data)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	return payload(t, w)
}

func race(mux *http.ServeMux, method, path, body string) []*httptest.ResponseRecorder {
	out := make([]*httptest.ResponseRecorder, 2)
	var wg sync.WaitGroup
	for i := range out {
		wg.Go(func() { out[i] = send(mux, method, path, body) })
	}
	wg.Wait()
	return out
}

// Always use a new isolated DB on the local container. Do not read MONGO_URI.
func TestStudioMongo(t *testing.T) {
	if os.Getenv("STUDIO_DISPOSABLE_MONGO") != "1" {
		t.Skip("requires disposable local MongoDB")
	}
	ctx := context.Background()
	client, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:27017/?directConnection=true"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Disconnect(ctx)
	db := client.Database("studio_test_" + bson.NewObjectID().Hex())
	defer db.Drop(ctx)
	bots := db.Collection("bots")
	codes := db.Collection(quizCollection)
	if _, err = codes.Indexes().CreateOne(ctx, mongo.IndexModel{Keys: doc{"code": 1}, Options: options.Index().SetUnique(true)}); err != nil {
		t.Fatal(err)
	}
	if _, err = bots.InsertOne(ctx, doc{"id": "bot", "isActive": true, "token": "never-expose", "editorState": doc{
		"blocks": bson.A{doc{"id": "start", "type": "start", "buttons": bson.A{doc{"id": 44, "text": "quiz"}}}, doc{"id": 42, "type": "quiz", "questions": bson.A{
			doc{"message": "Question?", "buttons": bson.A{doc{"text": "a", "isCorrect": true}, doc{"text": "b"}}}}}},
		"connections": bson.A{doc{"from": doc{"blockId": "start", "buttonId": 44}, "to": 42}},
	}}); err != nil {
		t.Fatal(err)
	}
	if err = EnsureIndexes(ctx, db); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	reload := make(chan string, 1)
	studio.Register(mux, db, t.TempDir(), func(id string) { reload <- id }, nil)
	Register(mux, db, func(ctx context.Context, bot, period string) (doc, error) {
		return doc{"botId": bot, "period": period}, nil
	})
	const root = "/api/studio/bots"
	const detail = root + "/bot"
	get := func(path string) doc { t.Helper(); return payload(t, send(mux, "GET", path, "")) }
	if len(web.List(get(root)["bots"])) != 1 {
		t.Fatal("list")
	}
	raw := send(mux, "GET", detail, "")
	if strings.Contains(raw.Body.String(), "never-expose") {
		t.Fatal("token exposed")
	}
	blocks := web.List(web.Map(payload(t, raw)["bot"])["blocks"])
	body, err := json.Marshal(doc{"blocks": blocks, "revision": 0})
	if err != nil {
		t.Fatal(err)
	}
	writes := race(mux, "PUT", detail+"/draft", string(body))
	statuses := []int{writes[0].Code, writes[1].Code}
	slices.Sort(statuses)
	if !slices.Equal(statuses, []int{200, 409}) {
		t.Fatal(statuses, writes[0].Body.String())
	}
	saved := payload(t, send(mux, "POST", detail+"/publish", `{"revision":1}`))
	if web.Int(saved["revision"]) != 2 || saved["restartPending"] != true {
		t.Fatal(saved)
	}
	select {
	case id := <-reload:
		if id != "bot" {
			t.Fatal(id)
		}
	case <-time.After(time.Second):
		t.Fatal("missing reload")
	}
	if send(mux, "POST", detail+"/publish", `{"revision":1}`).Code != 409 {
		t.Fatal("stale revision accepted")
	}

	const overview = "/api/studio/vouchers/bot"
	const quiz = overview + "/quiz/42"
	const loyalty = overview + "/loyalty/7d"
	if _, err = codes.InsertMany(ctx, []doc{
		{"code": "safe", "botId": "old", "quizId": "a"},
		{"code": "issued", "botId": "old", "quizId": "a", "activated": true, "activatedBy": 42},
		{"code": "history", "botId": "bot", "quizId": "42", "activatedAt": time.Now()},
	}); err != nil {
		t.Fatal(err)
	}
	const batch = `"codes":["safe","issued","history","new+","new+"]`
	out := payload(t, send(mux, "POST", quiz, "{"+batch+"}"))
	for _, key := range []string{"added", "transferable", "issued", "protected", "availableHere"} {
		if web.Int(out[key]) != 1 {
			t.Fatal(out)
		}
	}
	moves := race(mux, "POST", quiz, "{"+batch+`,"moveUnused":true}`)
	if web.Int(payload(t, moves[0])["moved"])+web.Int(payload(t, moves[1])["moved"]) != 1 {
		t.Fatal("transfer race")
	}
	if web.Int(get(quiz + "?status=available&search=%2B")["total"]) != 1 || web.Int(get(quiz + "?status=protected")["total"]) != 1 {
		t.Fatal("wrong filters")
	}
	if web.Int(web.Map(web.List(get(overview)["interactive"])[0])["available"]) != 2 {
		t.Fatal("overview")
	}
	if send(mux, "GET", overview+"/trivia/42", "").Code != 404 {
		t.Fatal("wrong scope")
	}
	book, err := excelize.OpenReader(send(mux, "GET", quiz+"/export", "").Body)
	if err != nil {
		t.Fatal(err)
	}
	defer book.Close()
	rows, err := book.GetRows("Ваучеры")
	if err != nil || len(rows) != 4 || rows[0][3] != "Выдавался ранее" {
		t.Fatal(err, rows)
	}
	if web.Int(payload(t, send(mux, "DELETE", quiz, ""))["deleted"]) != 2 {
		t.Fatal("deleted history")
	}
	if web.Int(payload(t, send(mux, "POST", loyalty, `{"codes":["birthday"]}`))["added"]) != 1 {
		t.Fatal("loyalty")
	}
	const legacy = "/api/quiz-promocodes/42?botId=bot"
	if web.Int(upload(t, mux, "/api/upload-promocodes", "code,user\nnew\nissued\nhistory\n")["count"]) != 1 {
		t.Fatal("legacy quiz")
	}
	if web.Int(get(legacy)["totalPromoCodes"]) != 2 {
		t.Fatal("legacy count")
	}
	if send(mux, "GET", "/api/available-promocodes/bot", "").Code != 200 {
		t.Fatal("availability")
	}
	if web.Int(payload(t, send(mux, "DELETE", legacy, ""))["deletedCount"]) != 1 {
		t.Fatal("protected quiz")
	}
	const legacyLoyalty = "/api/loyalty-promocodes/bot/7d"
	data := upload(t, mux, legacyLoyalty, "Code,User\nother\nbirthday\n")
	if web.Int(data["duplicatesCount"]) != 1 || web.Map(data["autoDistribution"])["job"] == nil {
		t.Fatal(data)
	}
	if web.Int(web.Map(get(legacyLoyalty)["stats"])["total"]) != 2 {
		t.Fatal("loyalty count")
	}
	if _, err = db.Collection(loyaltyCollection).UpdateMany(ctx, doc{"botId": "bot"}, doc{"$set": doc{"activated": true, "activatedBy": 42, "activatedAt": time.Now()}}); err != nil {
		t.Fatal(err)
	}
	if len(web.List(get("/api/diagnose-duplicate-promocodes/bot")["duplicates"])) != 1 {
		t.Fatal("duplicate count")
	}
	if web.Int(web.Map(payload(t, send(mux, "POST", "/api/cleanup-duplicate-promocodes/bot", ""))["statistics"])["successfullyDeactivated"]) != 1 {
		t.Fatal("duplicate cleanup")
	}
	if web.Int(web.Map(payload(t, send(mux, "POST", "/api/cleanup-duplicate-promocodes-all", ""))["statistics"])["totalDuplicatesDeactivated"]) != 0 {
		t.Fatal("double cleanup")
	}
	payload(t, send(mux, "DELETE", legacyLoyalty, ""))
}
