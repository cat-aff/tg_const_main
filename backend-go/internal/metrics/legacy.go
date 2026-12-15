package metrics

import (
	"context"
	"math"
	"net/http"
	"sort"
	"time"

	"brandbot/internal/web"
)

func parseDate(raw string, fallback time.Time) (time.Time, error) {
	if raw == "" {
		return fallback, nil
	}
	for _, layout := range []string{time.DateOnly, time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02T15:04"} {
		if d, err := time.Parse(layout, raw); err == nil {
			return d.UTC(), nil
		}
	}
	return time.Time{}, badFilter
}

type interval struct{ start, end time.Time }

func dates(start, end string) (interval, error) {
	a, err := parseDate(start, time.Unix(0, 0).UTC())
	if err != nil {
		return interval{}, err
	}
	b, err := parseDate(end, time.Now().UTC())
	if err != nil {
		return interval{}, err
	}
	return interval{a, b}, nil
}
func (d interval) period() doc { return doc{"start": iso(d.start), "end": iso(d.end)} }
func (d interval) contains(t time.Time) bool {
	return t.IsZero() || (!t.Before(d.start) && !t.After(d.end))
}

type counters struct {
	Users        int64 `json:"users"`
	ActiveTime   int64 `json:"activeTime"`
	Subscribed   int64 `json:"subscribed"`
	PromoCodes   int64 `json:"promoCodes"`
	Quizzes      int64 `json:"quizzes"`
	LoyaltyUsers int64 `json:"loyaltyUsers"`
}

func (c *counters) add(user doc, loyalty bool) {
	c.Users++
	c.ActiveTime += web.Int(user["sourceActiveTime"])
	if user["isSubscribed"] == true {
		c.Subscribed++
	}
	if loyalty {
		c.LoyaltyUsers++
	}
}
func (c *counters) hours() float64 { return math.Round(float64(c.ActiveTime)/36000) / 100 }
func (c *counters) minutes() int64 {
	return int64(math.Round(float64(c.ActiveTime) / float64(max(1, c.Users)) / 60000))
}

type sourceRow struct {
	counters
	Source  string  `json:"source"`
	Date    string  `json:"-"`
	Average int64   `json:"avgActiveTime"`
	Hours   float64 `json:"activeTimeHours"`
}
type breakdown struct {
	period         interval
	total          counters
	sources, daily []*sourceRow
	top            []doc
}

func (s *service) loyaltyUsers(ctx context.Context, bot string) (map[int64]bool, error) {
	rows, err := s.find(ctx, "loyalties", doc{"botId": bot}, fields("userId"))
	if err != nil {
		return nil, err
	}
	ids := make(map[int64]bool, len(rows))
	for _, row := range rows {
		ids[web.Int(row["userId"])] = true
	}
	return ids, nil
}

// The old analytics count only loyalty codes and quizzes, while Studio includes
// trivia and quiz codes too. Keep this distinction when exporting the workbook.
func (s *service) legacyTotals(ctx context.Context, bot string, d interval, loyaltyOnly, export bool) (breakdown, error) {
	out := breakdown{period: d, sources: []*sourceRow{}}
	var loyalty map[int64]bool
	var err error
	if !export {
		loyalty, err = s.loyaltyUsers(ctx, bot)
		if err != nil {
			return out, err
		}
	}
	people, err := s.find(ctx, "users", doc{"botId": bot}, fields("userId firstSource firstSourceDate sourceActiveTime isSubscribed loyaltyStartedAt"))
	if err != nil {
		return out, err
	}
	byID := make(map[int64]doc, len(people))
	bySource := map[string]*sourceRow{}
	byDay := map[[2]string]*sourceRow{}
	for _, person := range people {
		id := web.Int(person["userId"])
		byID[id] = person
		joined := when(person["firstSourceDate"])
		member := person["loyaltyStartedAt"] != nil && loyalty[id]
		if !d.contains(joined) || loyaltyOnly && !member {
			continue
		}
		src := first(person["firstSource"], "direct")
		if bySource[src] == nil {
			bySource[src] = &sourceRow{Source: src}
			out.sources = append(out.sources, bySource[src])
		}
		bySource[src].add(person, member)
		out.total.add(person, member)
		if export && !joined.IsZero() {
			day := joined.Format(time.DateOnly)
			key := [2]string{day, src}
			if byDay[key] == nil {
				byDay[key] = &sourceRow{Source: src, Date: day}
				out.daily = append(out.daily, byDay[key])
			}
			byDay[key].add(person, member)
		}
	}
	for _, kind := range legacyOutcomes {
		match := kind.match(bot)
		match[kind.date] = doc{"$gte": d.start, "$lte": d.end}
		id := doc{"user": "$" + kind.user}
		if export {
			id["day"] = doc{"$dateToString": doc{"date": "$" + kind.date, "format": "%Y-%m-%d"}}
		}
		actions, err := s.aggregate(ctx, kind.collection, doc{"$match": match}, doc{"$group": doc{"_id": id, "count": doc{"$sum": 1}}})
		if err != nil {
			return out, err
		}
		for _, row := range actions {
			key := web.Map(row["_id"])
			person := byID[web.Int(key["user"])]
			if person == nil {
				continue
			}
			src := first(person["firstSource"], "direct")
			n := web.Int(row["count"])
			add := func(c *counters) {
				if kind.field == "promoCodes" {
					c.PromoCodes += n
				} else {
					c.Quizzes += n
				}
			}
			if line := bySource[src]; line != nil {
				add(&line.counters)
				add(&out.total)
			}
			if export {
				person[kind.field] = web.Int(person[kind.field]) + n
				day := web.String(key["day"])
				if line := byDay[[2]string{day, src}]; line != nil && person["firstSourceDate"] != nil {
					add(&line.counters)
				}
			}
		}
	}
	for _, row := range out.sources {
		row.Average = row.minutes()
		row.Hours = row.hours()
	}
	sort.SliceStable(out.sources, func(i, j int) bool { return out.sources[i].Users > out.sources[j].Users })
	if export {
		sort.SliceStable(out.daily, func(i, j int) bool { return out.daily[i].Date < out.daily[j].Date })
		sort.SliceStable(people, func(i, j int) bool {
			return web.Int(people[i]["sourceActiveTime"]) > web.Int(people[j]["sourceActiveTime"])
		})
		for _, p := range people[:min(100, len(people))] {
			if web.Int(p["sourceActiveTime"]) > 0 {
				out.top = append(out.top, p)
			}
		}
	}
	return out, nil
}

var legacyOutcomes = []outcome{
	{"loyaltypromocodes", "activatedAt", "activatedBy", "promoCodes"},
	{"quizstats", "completedAt", "userId", "quizzes"},
}

func (o outcome) match(bot string) doc {
	m := doc{"botId": bot}
	if o.date == "activatedAt" {
		m["activated"] = true
	}
	return m
}
func (s *service) legacySources(r *http.Request) (any, error) {
	q := r.URL.Query()
	d, err := dates(q.Get("startDate"), q.Get("endDate"))
	if err != nil {
		return nil, err
	}
	data, err := s.legacyTotals(r.Context(), r.PathValue("botId"), d, q.Get("loyaltyOnly") == "true", false)
	if err != nil {
		return nil, err
	}
	t := data.total
	general := doc{"totalUsers": t.Users, "totalActiveTime": t.hours(), "avgActiveTime": t.minutes(), "totalPromoCodes": t.PromoCodes, "totalQuizzes": t.Quizzes, "totalLoyaltyUsers": t.LoyaltyUsers}
	return doc{"success": true, "general": general, "bySource": data.sources, "period": d.period()}, nil
}

func (s *service) legacyUsers(r *http.Request) (any, error) {
	bot := r.PathValue("botId")
	q := r.URL.Query()
	page, err := pagination(q, "page", 1)
	if err != nil {
		return nil, err
	}
	limit, err := pagination(q, "limit", 50)
	if err != nil {
		return nil, err
	}
	d, err := dates(q.Get("startDate"), q.Get("endDate"))
	if err != nil {
		return nil, err
	}
	filter := doc{"botId": bot}
	window := doc{}
	if q.Get("startDate") != "" {
		window["$gte"] = d.start
	}
	if q.Get("endDate") != "" {
		window["$lte"] = d.end
	}
	if len(window) > 0 {
		filter["firstSourceDate"] = window
	}
	if src := q.Get("source"); src != "" && src != "all" {
		filter["firstSource"] = src
	}
	if term := q.Get("search"); term != "" {
		filter["$or"] = nameSearch(term, term)
	}
	loyalty, err := s.loyaltyUsers(r.Context(), bot)
	if err != nil {
		return nil, err
	}
	opts := fields("userId username firstName lastName firstSource firstSourceDate sourceActiveTime totalSessions isSubscribed firstSubscribedAt lastActivityTime loyaltyStartedAt").
		SetSort(doc{"firstSourceDate": -1}).SetSkip((page - 1) * limit).SetLimit(limit)
	people, err := s.find(r.Context(), "users", filter, opts)
	if err != nil {
		return nil, err
	}
	// Match the old page-then-filter behavior for loyaltyOnly.
	only := q.Get("loyaltyOnly") == "true"
	if only {
		ids := make([]int64, 0, len(loyalty))
		for id := range loyalty {
			ids = append(ids, id)
		}
		filter["userId"] = doc{"$in": ids}
		filter["loyaltyStartedAt"] = doc{"$ne": nil}
	}
	total, err := s.db.Collection("users").CountDocuments(r.Context(), filter)
	if err != nil {
		return nil, err
	}
	users := []doc{}
	ids := []int64{}
	byID := map[int64]doc{}
	for _, person := range people {
		id := web.Int(person["userId"])
		member := person["loyaltyStartedAt"] != nil && loyalty[id]
		if only && !member {
			continue
		}
		data := legacyPerson(person)
		t := counters{Users: 1, ActiveTime: web.Int(person["sourceActiveTime"])}
		data["source"], data["sourceDate"] = first(person["firstSource"], "direct"), isoOrNil(person["firstSourceDate"])
		data["activeTime"], data["activeTimeHours"], data["activeTimeMinutes"] = t.ActiveTime, t.hours(), t.minutes()
		data["sessions"], data["isSubscribed"] = web.Int(person["totalSessions"]), person["isSubscribed"] == true
		data["registeredAt"], data["lastActivity"] = isoOrNil(person["firstSubscribedAt"]), isoOrNil(person["lastActivityTime"])
		if stamp, exists := person["loyaltyStartedAt"]; exists {
			if stamp == nil {
				data["isLoyaltyUser"] = nil
			} else {
				data["isLoyaltyUser"] = member
			}
		}
		data["promoCodes"], data["quizzes"] = 0, 0
		users = append(users, data)
		byID[id] = data
		ids = append(ids, id)
	}
	for _, kind := range legacyOutcomes {
		match := kind.match(bot)
		match[kind.user] = doc{"$in": ids}
		rows, err := s.aggregate(r.Context(), kind.collection, doc{"$match": match}, doc{"$group": doc{"_id": "$" + kind.user, "count": doc{"$sum": 1}}})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			byID[web.Int(row["_id"])][kind.field] = row["count"]
		}
	}
	return doc{"success": true, "users": users, "period": d.period(), "pagination": doc{"page": page, "limit": limit, "total": total, "pages": (total + limit - 1) / limit}}, nil
}
