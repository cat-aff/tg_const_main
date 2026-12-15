package metrics

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strings"
	"time"

	"brandbot/internal/studio"
	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"golang.org/x/sync/errgroup"
)

func (s *service) results(r *http.Request) (any, error) {
	botID, blockID := r.PathValue("id"), r.PathValue("blockId")
	page, err := pagination(r.URL.Query(), "page", 1)
	if err != nil {
		return nil, requestError{400, "Некорректная страница результатов."}
	}
	var bot doc
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	err = s.db.Collection("bots").FindOne(ctx, doc{"id": botID}, options.FindOne().SetProjection(doc{"editorState.blocks": 1, "studioDraft": 1})).Decode(&bot)
	if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return nil, err
	}
	block := studio.InteractiveBlock(bot, blockID)
	trivia := block["type"] == "trivia"
	if !trivia && block["type"] != "quiz" {
		return nil, requestError{404, "Квиз или викторина не найдены."}
	}
	collection := "quizstats"
	scope := doc{"botId": botID, "blockId": blockID}
	passed := doc{"botId": botID, "blockId": blockID, "percentage": doc{"$gte": 100}}
	if trivia {
		collection = "triviastats"
		passed = doc{"botId": botID, "blockId": blockID, "success": true}
	}
	unused := doc{"botId": botID, "quizId": blockID, "activated": doc{"$ne": true}, "activatedAt": nil, "activatedBy": nil, "allocationKey": nil}
	used := doc{"botId": botID, "quizId": blockID, "activated": true}
	g, queryCtx := errgroup.WithContext(ctx)
	var counts [4]int64
	for i, match := range []doc{scope, passed, unused, used} {
		g.Go(func() error {
			name := collection
			if i >= 2 {
				name = "promocodes"
			}
			n, err := s.db.Collection(name).CountDocuments(queryCtx, match)
			counts[i] = n
			return err
		})
	}
	var records []doc
	g.Go(func() error {
		opts := fields("_id userId completedAt percentage success userAnswer answers promoCode").
			SetSort(bson.D{{Key: "completedAt", Value: -1}, {Key: "_id", Value: -1}}).SetSkip((page - 1) * pageSize).SetLimit(pageSize)
		rows, err := s.find(queryCtx, collection, scope, opts)
		records = rows
		return err
	})
	if err := g.Wait(); err != nil {
		return nil, err
	}
	ids := make([]int64, len(records))
	for i, row := range records {
		ids[i] = web.Int(row["userId"])
	}
	people, err := s.lookupPeople(ctx, botID, ids)
	if err != nil {
		return nil, err
	}
	rows := make([]doc, len(records))
	for i, record := range records {
		rows[i] = resultRow(record, people[web.Int(record["userId"])], trivia)
	}
	return doc{"title": first(block["title"], block["name"], blockID), "attempts": counts[0], "successes": counts[1], "available": counts[2], "used": counts[3], "rows": rows, "page": page, "pageSize": pageSize}, nil
}

func (s *service) lookupPeople(ctx context.Context, bot string, users []int64) (map[int64]doc, error) {
	people, err := s.find(ctx, "users", doc{"botId": bot, "userId": doc{"$in": users}}, fields("userId username firstName lastName"))
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]doc, len(people))
	for _, p := range people {
		byID[web.Int(p["userId"])] = p
	}
	return byID, nil
}

func resultRow(record, person doc, trivia bool) doc {
	answers := []doc{}
	row := doc{"id": web.String(record["_id"]), "name": personName(person, web.String(record["userId"])), "handle": web.String(person["username"]), "when": isoOrNil(record["completedAt"])}
	if code, ok := record["promoCode"]; ok {
		row["code"] = code
	}
	if trivia {
		success := record["success"] == true
		row["success"] = success
		row["score"] = 0
		if success {
			row["score"] = 100
		}
		if value := web.String(record["userAnswer"]); value != "" {
			answers = append(answers, doc{"answer": value, "correct": success})
		}
	} else {
		row["score"] = record["percentage"]
		row["success"] = number(record["percentage"]) >= 100
		for _, v := range web.List(record["answers"]) {
			answer := web.Map(v)
			answers = append(answers, doc{"answer": answer["answer"], "correct": answer["isCorrect"], "index": answer["questionIndex"]})
		}
	}
	row["answers"] = answers
	return row
}

func number(v any) float64 {
	if f, ok := v.(float64); ok {
		return f
	}
	return float64(web.Int(v))
}

type statsGroup struct {
	Total    int      `json:"totalAttempts"`
	Success  int      `json:"successfulCompletions"`
	Failed   int      `json:"failedAttempts"`
	Average  *float64 `json:"averageScore,omitempty"`
	Attempts []doc    `json:"userAttempts"`
	sum      float64
}

func (s *service) quizStats(r *http.Request) (any, error) {
	trivia := strings.Contains(r.Pattern, "trivia-stats")
	collection := "quizstats"
	if trivia {
		collection = "triviastats"
	}
	// Read only projected fields and join in batches, never one database
	// request per attempt. Keep the legacy grouping by block ID.
	cursor, err := s.db.Collection(collection).Find(r.Context(), doc{}, fields("botId userId blockId completedAt percentage correctAnswers completionTime answers success userAnswer promoCode"))
	if err != nil {
		return nil, err
	}
	defer cursor.Close(r.Context())
	stats := map[string]*statsGroup{}
	for cursor.Next(r.Context()) {
		var records []doc
		for {
			var row doc
			if err = cursor.Decode(&row); err != nil {
				return nil, err
			}
			records = append(records, row)
			if len(records) == 1000 || !cursor.Next(r.Context()) {
				break
			}
		}
		if err := s.addBatch(r.Context(), records, stats, trivia); err != nil {
			return nil, err
		}
	}
	if err = cursor.Err(); err != nil {
		return nil, err
	}
	if !trivia {
		for _, group := range stats {
			avg := math.Round(group.sum*10/float64(group.Total)) / 10
			group.Average = &avg
		}
	}
	return stats, nil
}

type player struct {
	bot  string
	user int64
}
type assignment struct {
	player
	block string
}

func (s *service) addBatch(ctx context.Context, records []doc, stats map[string]*statsGroup, trivia bool) error {
	ids := map[string][]int64{}
	people := map[player]doc{}
	codes := map[assignment]string{}
	for _, row := range records {
		bot := web.String(row["botId"])
		ids[bot] = append(ids[bot], web.Int(row["userId"]))
	}
	for bot, list := range ids {
		users, err := s.lookupPeople(ctx, bot, list)
		if err != nil {
			return err
		}
		for id, p := range users {
			people[player{bot, id}] = p
		}
		if trivia {
			continue
		}
		promos, err := s.find(ctx, "promocodes", doc{"botId": bot, "activatedBy": doc{"$in": list}, "activated": true}, fields("activatedBy code quizId"))
		if err != nil {
			return err
		}
		for _, p := range promos {
			key := assignment{player{bot, web.Int(p["activatedBy"])}, web.String(p["quizId"])}
			if _, exists := codes[key]; !exists {
				codes[key] = web.String(p["code"])
			}
		}
	}
	for _, row := range records {
		p := player{web.String(row["botId"]), web.Int(row["userId"])}
		id := web.String(row["blockId"])
		person := people[p]
		if stats[id] == nil {
			stats[id] = &statsGroup{}
		}
		group := stats[id]
		group.Total++
		stamp := when(row["completedAt"])
		if stamp.IsZero() {
			stamp = time.Now()
		}
		attempt := doc{"userId": p.user, "timestamp": stamp.UnixMilli(), "userName": first(person["firstName"], "Пользователь"), "userLastName": web.String(person["lastName"]), "username": web.String(person["username"])}
		success := row["success"] == true
		if trivia {
			attempt["userAnswer"] = web.String(row["userAnswer"])
			attempt["promoCode"] = web.String(row["promoCode"])
		} else {
			success = number(row["percentage"]) == 100
			attempt["promoCode"] = ""
			if success {
				attempt["promoCode"] = codes[assignment{p, id}]
			}
			attempt["score"], attempt["successRate"] = row["correctAnswers"], row["percentage"]
			group.sum += number(row["correctAnswers"])
			attempt["duration"] = number(row["completionTime"]) * 1000
			answers := []doc{}
			for _, v := range web.List(row["answers"]) {
				a := web.Map(v)
				answers = append(answers, doc{"selectedAnswer": a["answer"], "isCorrect": a["isCorrect"]})
			}
			attempt["answers"] = answers
		}
		attempt["success"] = success
		if success {
			group.Success++
		} else {
			group.Failed++
		}
		group.Attempts = append(group.Attempts, attempt)
	}
	return nil
}

// The old POST handler referenced an absent readQuizStats function. Write the
// existing QuizStats schema, scoped to a unique bot, without replacing history.
func (s *service) recordAttempt(r *http.Request) (any, error) {
	data, err := web.Read(r)
	if err != nil {
		return nil, badFilter
	}
	attempt := web.Map(data["userAttempt"])
	bot := first(data["botId"], attempt["botId"])
	block := web.String(data["quizId"])
	user, err := telegramID(web.String(attempt["userId"]))
	if err != nil || user == 0 || block == "" {
		return nil, badFilter
	}
	if bot == "" {
		ids := bson.A{block}
		if n, err := telegramID(block); err == nil {
			ids = append(ids, n)
		}
		bots, err := s.find(r.Context(), "bots", doc{"editorState.blocks.id": doc{"$in": ids}, "editorState.blocks": doc{"$elemMatch": doc{"id": doc{"$in": ids}, "type": "quiz"}}}, fields("id").SetLimit(2))
		if err != nil {
			return nil, err
		}
		if len(bots) != 1 {
			return nil, requestError{400, "Укажите идентификатор бота."}
		}
		bot = web.String(bots[0]["id"])
	}
	answers := []doc{}
	correct := 0
	for i, v := range web.List(attempt["answers"]) {
		answer := web.Map(v)
		if answer["isCorrect"] == true {
			correct++
		}
		answers = append(answers, doc{"questionIndex": i, "answer": web.String(answer["selectedAnswer"]), "isCorrect": answer["isCorrect"] == true})
	}
	if attempt["score"] != nil {
		correct = int(web.Int(attempt["score"]))
	}
	total := max(len(answers), int(web.Int(attempt["totalQuestions"])))
	if total == 0 {
		total = max(1, correct)
	}
	percentage := math.Round(float64(correct) * 100 / float64(total))
	if attempt["successRate"] != nil {
		percentage = number(attempt["successRate"])
	} else if attempt["success"] == true {
		percentage = 100
	}
	if correct < 0 || correct > total || percentage < 0 || percentage > 100 || number(attempt["duration"]) < 0 {
		return nil, badFilter
	}
	stamp := time.Now()
	if millis := web.Int(attempt["timestamp"]); millis > 0 {
		stamp = time.UnixMilli(millis)
	}
	key := doc{"botId": bot, "blockId": block, "userId": user}
	fields := doc{"answers": answers, "completedAt": stamp, "correctAnswers": correct, "totalQuestions": total, "percentage": percentage, "completionTime": number(attempt["duration"]) / 1000}
	_, err = s.db.Collection("quizstats").UpdateOne(r.Context(), key, doc{"$setOnInsert": fields}, options.UpdateOne().SetUpsert(true))
	if err != nil && !mongo.IsDuplicateKeyError(err) {
		return nil, err
	}
	return doc{"success": true}, nil
}
