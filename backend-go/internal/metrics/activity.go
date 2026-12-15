package metrics

import (
	"context"
	"net/http"
	"sort"
	"time"

	"brandbot/internal/web"
	"golang.org/x/sync/errgroup"
)

type outcome struct{ collection, date, user, field string }

var outcomeTypes = []outcome{
	{"quizstats", "completedAt", "userId", "quizzes"},
	{"triviastats", "completedAt", "userId", "quizzes"},
	{"promocodes", "activatedAt", "activatedBy", "vouchers"},
	{"loyaltypromocodes", "activatedAt", "activatedBy", "vouchers"},
}

type grouped struct {
	people, active, sessions []doc
	outcomes                 [][]doc
}

// Aggregate at most once per collection. Do not query Mongo for each person.
func (s *service) groupByUser(ctx context.Context, bot string, window doc, members, byDay bool) (grouped, error) {
	var data grouped
	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		filter := doc{"botId": bot}
		if members {
			filter["isSubscribed"] = true
		}
		projection := "userId firstSource firstSourceDate firstSubscribedAt"
		if byDay {
			projection = "userId"
		}
		rows, err := s.find(ctx, "users", filter, fields(projection))
		data.people = rows
		return err
	})
	group := func(name string, match, keys doc, target *[]doc) {
		g.Go(func() error {
			rows, err := s.aggregate(ctx, name, doc{"$match": match}, doc{"$group": doc{"_id": keys, "count": doc{"$sum": 1}}})
			*target = rows
			return err
		})
	}
	key := func(user, date string) doc {
		k := doc{"user": "$" + user}
		if byDay {
			k["day"] = doc{"$dateToString": doc{"date": "$" + date, "format": "%Y-%m-%d"}}
		}
		return k
	}
	group("dailyuseractivities", doc{"botId": bot, "date": window}, key("userId", "date"), &data.active)
	if !byDay {
		g.Go(func() error {
			rows, err := s.aggregate(ctx, "usernavigationpaths", doc{"$match": doc{"botId": bot, "timestamp": window}},
				doc{"$group": doc{"_id": doc{"user": "$userId", "session": "$sessionId"}}},
				doc{"$group": doc{"_id": "$_id.user", "count": doc{"$sum": 1}}})
			data.sessions = rows
			return err
		})
	}
	data.outcomes = make([][]doc, len(outcomeTypes))
	for i, out := range outcomeTypes {
		match := doc{"botId": bot, out.date: window}
		if out.field == "vouchers" {
			match["activated"] = true
		}
		group(out.collection, match, key(out.user, out.date), &data.outcomes[i])
	}
	if err := g.Wait(); err != nil {
		return grouped{}, err
	}
	return data, nil
}

func (s *service) activity(r *http.Request) (any, error) {
	bot := r.PathValue("botId")
	q := r.URL.Query()
	window, err := dateRange(q)
	if err != nil {
		return nil, err
	}
	if q.Get("members") != "1" {
		return s.reports.Summary(r.Context(), q.Get("start"), q.Get("end"), bot)
	}
	data, err := s.groupByUser(r.Context(), bot, window, true, true)
	if err != nil {
		return nil, err
	}
	return data.subscriberDays(), nil
}

func (data grouped) subscriberDays() doc {
	subscribed := map[int64]bool{}
	for _, person := range data.people {
		subscribed[web.Int(person["userId"])] = true
	}
	days := map[string]doc{}
	active := map[int64]bool{}
	add := func(row doc, field string) {
		key := web.Map(row["_id"])
		user := web.Int(key["user"])
		if !subscribed[user] {
			return
		}
		if field == "active" {
			active[user] = true
		}
		day := web.String(key["day"])
		if days[day] == nil {
			days[day] = doc{"when": day, "active": 0, "starts": nil, "clicks": nil, "quizzes": 0, "vouchers": 0}
		}
		days[day][field] = web.Int(days[day][field]) + web.Int(row["count"])
	}
	for _, row := range data.active {
		add(row, "active")
	}
	for i, rows := range data.outcomes {
		for _, row := range rows {
			add(row, outcomeTypes[i].field)
		}
	}
	daily := make([]doc, 0, len(days))
	for _, d := range days {
		daily = append(daily, d)
	}
	sort.Slice(daily, func(i, j int) bool { return daily[i]["when"].(string) < daily[j]["when"].(string) })
	return doc{"active": len(active), "daily": daily}
}

func (s *service) sources(r *http.Request) (any, error) {
	q := r.URL.Query()
	window, err := dateRange(q)
	if err != nil {
		return nil, err
	}
	members := q.Get("members") == "1"
	data, err := s.groupByUser(r.Context(), r.PathValue("botId"), window, members, false)
	if err != nil {
		return nil, err
	}
	return doc{"sources": data.sources(window, members)}, nil
}

func (data grouped) sources(window doc, members bool) []doc {
	byID := map[int64]string{}
	bySource := map[string]doc{}
	result := []doc{}
	add := func(user int64, field string, n int64) {
		src, ok := byID[user]
		if !ok {
			if members {
				return
			}
			src = "direct"
		}
		if bySource[src] == nil {
			bySource[src] = doc{"source": src, "count": 0, "active": 0, "sessions": 0, "quizzes": 0, "codes": 0}
			result = append(result, bySource[src])
		}
		bySource[src][field] = web.Int(bySource[src][field]) + n
	}
	for _, person := range data.people {
		user := web.Int(person["userId"])
		byID[user] = first(person["firstSource"], "direct")
		joined := when(person["firstSourceDate"])
		if joined.IsZero() {
			joined = when(person["firstSubscribedAt"])
		}
		if !joined.IsZero() && !joined.Before(window["$gte"].(time.Time)) && joined.Before(window["$lt"].(time.Time)) {
			add(user, "count", 1)
		}
	}
	for _, row := range data.active {
		add(web.Int(web.Map(row["_id"])["user"]), "active", 1)
	}
	for _, row := range data.sessions {
		add(web.Int(row["_id"]), "sessions", web.Int(row["count"]))
	}
	for i, rows := range data.outcomes {
		field := outcomeTypes[i].field
		if field == "vouchers" {
			field = "codes"
		}
		for _, row := range rows {
			add(web.Int(web.Map(row["_id"])["user"]), field, web.Int(row["count"]))
		}
	}
	sort.SliceStable(result, func(i, j int) bool {
		a, b := web.Int(result[i]["count"]), web.Int(result[j]["count"])
		if a == b {
			return web.Int(result[i]["active"]) > web.Int(result[j]["active"])
		}
		return a > b
	})
	return result
}
