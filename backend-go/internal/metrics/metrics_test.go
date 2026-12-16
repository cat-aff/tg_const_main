package metrics

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/xuri/excelize/v2"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func invoke(t *testing.T, mux *http.ServeMux, path, body string, status int) *httptest.ResponseRecorder {
	t.Helper()
	verb := "GET"
	if body != "" {
		verb = "POST"
	}
	r := httptest.NewRequest(verb, path, strings.NewReader(body))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("%s: %d %q", path, w.Code, w.Body.String())
	}
	return w
}
func TestValidation(t *testing.T) {
	mux := http.NewServeMux()
	Register(mux, nil)
	for _, path := range []string{
		"activity?start=2026-02-30&end=2026-03-01",
		"users?start=2026-02-20&end=2026-03-01&page=0",
		"users?start=2026-02-20&end=2026-03-01&source=" + strings.Repeat("x", 121),
		"paths/9007199254740992?start=2026-02-20&end=2026-03-01",
		"sources?start=2026-01-02&end=2026-01-01",
	} {
		invoke(t, mux, "/api/studio/reports/bot/"+path, "", 400)
	}
	invoke(t, mux, "/api/studio/bots/bot/results/q?page=abc", "", 400)
	invoke(t, mux, "/api/quiz-stats", "{}", 400)
	invoke(t, mux, "/api/statistics/daily/bot?date=invalid", "", 400)
}
func TestDownloads(t *testing.T) {
	mux := http.NewServeMux()
	Register(mux, nil)
	w := invoke(t, mux, "/api/test-excel", "", 200)
	book, err := excelize.OpenReader(w.Body)
	if err != nil {
		t.Fatal(err)
	}
	defer book.Close()
	if cell, _ := book.GetCellValue("Проверка", "A2"); cell != "Тестовые данные" {
		t.Fatal(cell)
	}
	payload := `{"blocks":[{"id":42,"message":"Квіз, «тест»","questions":[{}]}],"stats":{"42":{"totalAttempts":1,"successfulCompletions":1,"userAttempts":[{"userId":42,"userName":"=1+1","success":true,"answers":[{"selectedAnswer":"a,b","isCorrect":true}]}]}},"promoCodesStats":{"42":{"promoCodesList":[{"code":"ABC","protected":true}]}}}`
	for _, kind := range []string{"quiz", "trivia"} {
		response := invoke(t, mux, "/api/export-"+kind+"-stats", payload, 200)
		reader := csv.NewReader(response.Body)
		reader.FieldsPerRecord = -1
		rows, err := reader.ReadAll()
		if err != nil {
			t.Fatal(err)
		}
		if rows[5][1] != "Квіз, «тест»" || rows[8][3] != "'=1+1" {
			t.Fatal(rows)
		}
		if kind == "quiz" && rows[11][3] != "С историей выдачи" {
			t.Fatal(rows)
		}
	}
}
func TestSubscriberScope(t *testing.T) {
	d := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	data := grouped{
		people:   []doc{{"userId": 1, "firstSource": "promo", "firstSubscribedAt": d}},
		active:   []doc{{"_id": doc{"user": 1, "day": "2026-01-01"}, "count": 1}, {"_id": doc{"user": 2, "day": "2026-01-01"}, "count": 1}},
		sessions: []doc{{"_id": 1, "count": 3}},
		outcomes: [][]doc{{{"_id": doc{"user": 1, "day": "2026-01-02"}, "count": 2}}},
	}
	daily := data.subscriberDays()
	if daily["active"] != 1 || len(daily["daily"].([]doc)) != 2 {
		t.Fatal(daily)
	}
	src := data.sources(doc{"$gte": d, "$lt": d.AddDate(0, 0, 1)}, true)
	if len(src) != 1 || src[0]["sessions"] != int64(3) || src[0]["quizzes"] != int64(2) {
		t.Fatal(src)
	}
	if !preset("2025-12-26", "2026-01-01", d) || preset("2025-12-25", "2026-01-01", d) {
		t.Fatal("UTC preset")
	}
}

// Opt in only within an isolated Mongo container. Never read an application URI.
func disposableDB(t *testing.T) *mongo.Database {
	t.Helper()
	if os.Getenv("METRICS_DISPOSABLE_MONGO") != "1" {
		t.Skip("requires disposable local MongoDB")
	}
	ctx := context.Background()
	client, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:27017/?directConnection=true"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Disconnect(ctx) })
	db := client.Database("metrics_test_" + bson.NewObjectID().Hex())
	t.Cleanup(func() { _ = db.Drop(ctx) })
	return db
}

func TestMongoAPI(t *testing.T) {
	ctx := t.Context()
	db := disposableDB(t)
	stamp := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	for name, rows := range map[string][]doc{
		"bots":                {{"id": "b", "studioDraft": doc{"archivedCampaigns": doc{"42": doc{"block": doc{"id": "42", "title": "Archived", "type": "quiz"}}}}}},
		"users":               {{"botId": "b", "userId": 80, "firstSource": "promo", "lastName": "G.", "firstName": "Ada", "firstSourceDate": stamp, "sourceActiveTime": 7200000, "loyaltyStartedAt": stamp, "isSubscribed": true}, {"botId": "b", "userId": 81, "isSubscribed": false}},
		"loyalties":           {{"botId": "b", "userId": 80}},
		"dailyuseractivities": {{"botId": "b", "userId": 80, "date": stamp}, {"botId": "b", "userId": 81, "date": stamp}},
		"dailyactivitystats":  {{"botId": "b", "date": stamp, "activeUsers": 2}},
		"blockstats":          {{"botId": "b", "blockName": "Quiz", "blockId": "42", "enterCount": 1}},
		"buttonstats":         {{"botId": "b", "buttonText": "Next", "blockId": "42", "buttonId": "ok", "clickCount": 1}},
		"usernavigationpaths": {{"botId": "b", "userId": 80, "sessionId": "a", "timestamp": stamp, "blockName": "Quiz", "action": "enter"}},
		"triviastats":         {{"botId": "b", "userId": 80, "blockId": "t", "completedAt": stamp, "success": true, "userAnswer": "yes"}},
		"promocodes":          {{"botId": "b", "quizId": "42", "activated": true, "activatedAt": stamp, "activatedBy": 80, "code": "CODE"}, {"botId": "b", "quizId": "42", "activated": false, "activatedBy": 81}, {"botId": "b", "quizId": "42"}},
	} {
		if _, err := db.Collection(name).InsertMany(ctx, rows); err != nil {
			t.Fatal(err)
		}
	}
	mux := http.NewServeMux()
	Register(mux, db)
	for range 2 {
		invoke(t, mux, "/api/quiz-stats", `{"botId":"b","quizId":"42","userAttempt":{"timestamp":1767571200000,"userId":80,"score":1,"success":true}}`, 200)
	}
	const date = "?start=2026-01-05&end=2026-01-06"
	for path, match := range map[string]string{
		"studio/reports/overview" + date:                                `"active":2`,
		"studio/reports/b/activity" + date + "&members=1":               `"active":1`,
		"studio/reports/b/sources" + date + "&members=1":                `"quizzes":2`,
		"studio/reports/b/users" + date + "&search=Ada+G.&source=promo": `"total":1`,
		"studio/reports/b/paths/80" + date:                              `"block":"Quiz"`,
		"studio/reports/b/popular":                                      `"title":"Next"`,
		"studio/bots/b/results/42":                                      `"available":1`,
		"statistics/daily/b?date=2026-01-05":                            `"activeUsers":2`,
		"statistics/active-users/b":                                     `"period":"day"`,
		"statistics/sources/b?endDate=2030-01-01":                       `"totalQuizzes":1`,
		"statistics/users/b?loyaltyOnly=true":                           `"isLoyaltyUser":true`,
		"statistics/popular-blocks/b":                                   `"blockName":"Quiz"`,
		"statistics/popular-buttons/b":                                  `"buttonText":"Next"`,
		"statistics/user-path/b/80":                                     `"totalEvents":1`,
		"quiz-stats":                                                    `"promoCode":"CODE"`,
		"trivia-stats":                                                  `"userAnswer":"yes"`,
	} {
		w := invoke(t, mux, "/api/"+path, "", 200)
		if !json.Valid(w.Body.Bytes()) || !strings.Contains(w.Body.String(), match) {
			t.Errorf("%s: %s", path, w.Body.String())
		}
	}
	w := invoke(t, mux, "/api/statistics/export/b", `{"endDate":"2030-01-01"}`, 200)
	book, err := excelize.OpenReader(bytes.NewReader(w.Body.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	defer book.Close()
	if len(book.GetSheetList()) != 4 {
		t.Fatal(book.GetSheetList())
	}
	if value, _ := book.GetCellValue("По источникам", "C2"); value != "02:00" {
		t.Fatal(value)
	}
	// Presets are shared with Node. The day key must be "when", not
	// Mongo's aggregation "_id", after restoring a saved snapshot.
	today := time.Now().UTC().Truncate(24 * time.Hour)
	if _, err := db.Collection("dailyactivitystats").InsertOne(ctx, doc{"botId": "b", "date": today, "activeUsers": 10}); err != nil {
		t.Fatal(err)
	}
	route := "/api/studio/reports/overview?start=" + today.AddDate(0, 0, -6).Format(time.DateOnly) + "&end=" + today.Format(time.DateOnly)
	first := invoke(t, mux, route, "", 200)
	if !strings.Contains(first.Body.String(), today.Format(time.DateOnly)) {
		t.Fatal(first.Body.String())
	}
	if _, err := db.Collection("dailyactivitystats").DeleteOne(ctx, doc{"date": today}); err != nil {
		t.Fatal(err)
	}
	restarted := http.NewServeMux()
	Register(restarted, db)
	cached := invoke(t, restarted, route, "", 200)
	var restored, live any
	if json.Unmarshal(cached.Body.Bytes(), &restored) != nil || json.Unmarshal(first.Body.Bytes(), &live) != nil || !reflect.DeepEqual(restored, live) {
		t.Fatalf("saved report mismatch: %s vs %s", cached.Body.String(), first.Body.String())
	}
}
