package metrics

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf16"

	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"golang.org/x/sync/errgroup"
)

func userFilter(q url.Values, bot string) (doc, error) {
	window, err := dateRange(q)
	if err != nil {
		return nil, err
	}
	for _, key := range []string{"source", "search"} {
		if len(q[key]) > 1 || len(utf16.Encode([]rune(q.Get(key)))) > 120 {
			return nil, badFilter
		}
	}
	filter := doc{"botId": bot}
	if q.Get("members") == "1" {
		filter["isSubscribed"] = true
	}
	term := strings.TrimPrefix(strings.TrimSpace(q.Get("search")), "@")
	if term != "" {
		pattern := regexp.QuoteMeta(term)
		or := nameSearch(term, pattern)
		name := bson.A{doc{"$ifNull": bson.A{"$firstName", ""}}, " ", doc{"$ifNull": bson.A{"$lastName", ""}}}
		filter["$or"] = append(or, doc{"$expr": doc{"$regexMatch": doc{"input": doc{"$concat": name}, "regex": pattern, "options": "i"}}})
	}
	if q.Get("history") != "1" {
		joined := doc{"$ifNull": bson.A{"$firstSourceDate", "$firstSubscribedAt"}}
		predicates := bson.A{doc{"$gte": bson.A{joined, window["$gte"]}}, doc{"$lt": bson.A{joined, window["$lt"]}}}
		if source := q.Get("source"); source != "" {
			exists := doc{"$ne": bson.A{doc{"$ifNull": bson.A{"$firstSource", ""}}, ""}}
			key := doc{"$cond": bson.A{exists, "$firstSource", "direct"}}
			predicates = append(predicates, doc{"$eq": bson.A{key, doc{"$literal": source}}})
		}
		filter["$expr"] = doc{"$and": predicates}
	}
	return filter, nil
}
func nameSearch(term, pattern string) bson.A {
	or := bson.A{}
	for _, field := range []string{"firstName", "lastName", "username"} {
		or = append(or, doc{field: doc{"$regex": pattern, "$options": "i"}})
	}
	if id, err := telegramID(term); err == nil {
		or = append(or, doc{"userId": id})
	}
	return or
}

func (s *service) users(r *http.Request) (any, error) {
	q := r.URL.Query()
	filter, err := userFilter(q, r.PathValue("botId"))
	if err != nil {
		return nil, err
	}
	page, err := pagination(q, "page", 1)
	if err != nil {
		return nil, err
	}
	g, ctx := errgroup.WithContext(r.Context())
	var total int64
	var rows []doc
	g.Go(func() error {
		n, err := s.db.Collection("users").CountDocuments(ctx, filter)
		total = n
		return err
	})
	g.Go(func() error {
		opts := fields("userId username firstName lastName firstSource firstSourceDate firstSubscribedAt lastActivityTime isSubscribed").
			SetSort(bson.D{{Key: "firstSourceDate", Value: -1}, {Key: "_id", Value: -1}}).SetSkip((page - 1) * pageSize).SetLimit(pageSize)
		people, err := s.find(ctx, "users", filter, opts)
		rows = people
		return err
	})
	if err := g.Wait(); err != nil {
		return nil, err
	}
	for i, p := range rows {
		id := web.String(p["userId"])
		person := doc{"id": id, "name": personName(p, id), "handle": web.String(p["username"]), "source": first(p["firstSource"], "direct"), "subscribed": p["isSubscribed"] == true}
		joined := p["firstSourceDate"]
		if joined == nil {
			joined = p["firstSubscribedAt"]
		}
		if joined != nil {
			person["joined"] = isoOrNil(joined)
		}
		if last, ok := p["lastActivityTime"]; ok {
			person["lastSeen"] = isoOrNil(last)
		}
		rows[i] = person
	}
	return doc{"total": total, "page": page, "pageSize": pageSize, "users": rows}, nil
}

func (s *service) popularList(ctx context.Context, bot, block string, limit int64, buttons, legacy bool) ([]doc, error) {
	filter := doc{"botId": bot}
	name, id, title, count, stamp := "blockstats", "blockId", "blockName", "enterCount", "lastEnteredAt"
	if buttons {
		name, id, title, count, stamp = "buttonstats", "buttonId", "buttonText", "clickCount", "lastClickedAt"
		if block != "" {
			filter["blockId"] = block
		}
	}
	rows, err := s.find(ctx, name, filter, fields("blockId "+id+" "+title+" "+count+" uniqueUsers "+stamp).SetSort(doc{count: -1}).SetLimit(limit))
	if err != nil {
		return nil, err
	}
	for i, row := range rows {
		row[title] = first(row[title], row[id])
		if legacy {
			continue
		}
		out := doc{"id": row[id], "title": row[title], "count": row[count], "people": row["uniqueUsers"]}
		if buttons {
			out["blockId"] = row["blockId"]
		}
		rows[i] = out
	}
	return rows, nil
}

func (s *service) popular(r *http.Request) (any, error) {
	bot := r.PathValue("botId")
	blocks, err := s.popularList(r.Context(), bot, "", 20, false, false)
	if err != nil {
		return nil, err
	}
	buttons, err := s.popularList(r.Context(), bot, "", 20, true, false)
	if err != nil {
		return nil, err
	}
	return doc{"blocks": blocks, "buttons": buttons}, nil
}
func (s *service) legacyPopular(r *http.Request) (any, error) {
	q := r.URL.Query()
	limit, err := pagination(q, "limit", 10)
	if err != nil {
		return nil, err
	}
	buttons := strings.Contains(r.Pattern, "popular-buttons/")
	key := "blocks"
	if buttons {
		key = "buttons"
	}
	rows, err := s.popularList(r.Context(), r.PathValue("botId"), q.Get("blockId"), limit, buttons, true)
	if err != nil {
		return nil, err
	}
	return doc{"success": true, key: rows}, nil
}

func (s *service) paths(r *http.Request) (any, error) {
	user, err := telegramID(r.PathValue("userId"))
	if err != nil {
		return nil, err
	}
	window, err := dateRange(r.URL.Query())
	if err != nil {
		return nil, err
	}
	filter := doc{"botId": r.PathValue("botId"), "userId": user, "timestamp": window}
	opts := fields("_id sessionId timestamp action blockName blockId buttonText buttonId").
		SetSort(bson.D{{Key: "timestamp", Value: -1}, {Key: "_id", Value: -1}}).SetLimit(101)
	rows, err := s.find(r.Context(), "usernavigationpaths", filter, opts)
	if err != nil {
		return nil, err
	}
	events := make([]doc, 0, min(len(rows), 100))
	for _, row := range rows[:min(100, len(rows))] {
		event := doc{"id": web.String(row["_id"]), "session": row["sessionId"], "when": isoOrNil(row["timestamp"]), "type": row["action"], "block": first(row["blockName"], row["blockId"])}
		if button := first(row["buttonText"], row["buttonId"]); button != "" {
			event["button"] = button
		}
		events = append(events, event)
	}
	return doc{"truncated": len(rows) > 100, "events": events}, nil
}

func (s *service) legacyPaths(r *http.Request) (any, error) {
	user, err := telegramID(r.PathValue("userId"))
	if err != nil {
		return nil, err
	}
	limit, err := pagination(r.URL.Query(), "limit", 100)
	if err != nil {
		return nil, err
	}
	filter := doc{"botId": r.PathValue("botId"), "userId": user}
	var person doc
	if err = s.db.Collection("users").FindOne(r.Context(), filter).Decode(&person); err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, requestError{404, "Пользователь не найден."}
		}
		return nil, err
	}
	opts := fields("sessionId timestamp action blockName blockId buttonText buttonId previousBlockId").SetSort(doc{"timestamp": 1}).SetLimit(limit)
	rows, err := s.find(r.Context(), "usernavigationpaths", filter, opts)
	if err != nil {
		return nil, err
	}
	result := legacyPerson(person)
	result["success"] = true
	result["totalEvents"] = len(rows)
	bySession := map[string]doc{}
	sessions := []doc{}
	for _, row := range rows {
		key := web.String(row["sessionId"])
		stamp := row["timestamp"]
		group := bySession[key]
		if group == nil {
			group = doc{"sessionId": key, "startTime": stamp, "events": []doc{}}
			bySession[key] = group
			sessions = append(sessions, group)
		}
		delete(row, "sessionId")
		row["blockName"] = first(row["blockName"], row["blockId"])
		group["events"] = append(group["events"].([]doc), row)
		group["endTime"] = stamp
		group["duration"] = when(stamp).Sub(when(group["startTime"])).Milliseconds()
	}
	result["sessions"] = sessions
	return result, nil
}

func legacyPerson(person doc) doc {
	return doc{"userId": person["userId"], "firstName": web.String(person["firstName"]), "lastName": web.String(person["lastName"]), "username": first(person["username"], "N/A")}
}

func (s *service) active(r *http.Request) (any, error) {
	period := first(r.URL.Query().Get("period"), "day")
	bot := r.PathValue("botId")
	now := time.Now().UTC()
	start := now.AddDate(0, 0, -1)
	switch period {
	case "week":
		start = now.AddDate(0, 0, -7)
	case "month":
		start = now.AddDate(0, -1, 0)
	}
	start = start.Truncate(24 * time.Hour)
	since := doc{"$gte": start}
	rows, err := s.find(r.Context(), "dailyactivitystats", doc{"botId": bot, "date": since}, options.Find().SetSort(doc{"date": -1}))
	if err != nil {
		return nil, err
	}
	total, err := s.db.Collection("users").CountDocuments(r.Context(), doc{"botId": bot, "lastActivityTime": since})
	if err != nil {
		return nil, err
	}
	return doc{"success": true, "period": period, "startDate": iso(start), "endDate": iso(now), "dailyStats": rows, "totalDays": len(rows), "totalActiveUsers": total}, nil
}

func (s *service) daily(r *http.Request) (any, error) {
	date, err := parseDate(r.URL.Query().Get("date"), time.Now().UTC())
	if err != nil {
		return nil, err
	}
	date = date.Truncate(24 * time.Hour)
	var row doc
	err = s.db.Collection("dailyactivitystats").FindOne(r.Context(), doc{"botId": r.PathValue("botId"), "date": date}).Decode(&row)
	if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return nil, err
	}
	result := doc{"success": true, "date": iso(date)}
	for _, key := range []string{"activeUsers", "startCommandUsers", "buttonClickUsers", "totalButtonClicks", "totalCommands"} {
		result[key] = web.Int(row[key])
	}
	return result, nil
}
