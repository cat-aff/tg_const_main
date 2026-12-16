package crm

import (
	"context"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"brandbot/internal/adminauth"
	"brandbot/internal/rewards"
	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"golang.org/x/sync/errgroup"
)

const userFields = "userId username firstName lastName firstSource isSubscribed notificationsDisabled firstSubscribedAt lastActivityTime crmTags"

func validID(id int64) bool { return id > 0 && id < 1<<53 }
func (s *Service) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	filter := doc{"botId": r.PathValue("botId")}
	if before := q.Get("before"); before != "" {
		id, err := bson.ObjectIDFromHex(before)
		if err != nil {
			invalid(w)
			return
		}
		filter["_id"] = doc{"$lt": id}
	}
	term := strings.TrimPrefix(strings.TrimSpace(q.Get("search")), "@")
	tag := strings.TrimSpace(q.Get("tag"))
	if len(term) > 256 || len(tag) > 128 || strings.ContainsRune(term, 0) {
		invalid(w)
		return
	}
	if tag != "" {
		filter["crmTags"] = tag
		filter["crmTags.0"] = doc{"$exists": true}
	}
	if term != "" {
		if id, err := strconv.ParseInt(term, 10, 64); err == nil && validID(id) {
			filter["userId"] = id
		} else {
			rx := bson.Regex{Pattern: regexp.QuoteMeta(term), Options: "i"}
			filter["$or"] = bson.A{doc{"username": rx}, doc{"firstName": rx}, doc{"lastName": rx}}
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()
	const page = 30
	rows, err := s.find(ctx, "users", filter, "_id "+userFields, "_id", page+1)
	if failed(w, err) {
		return
	}
	next := ""
	if len(rows) > page {
		rows = rows[:page]
		next = web.String(rows[page-1]["_id"])
	}
	web.JSON(w, 200, doc{"users": rows, "next": next})
}
func profileFilter(r *http.Request) doc {
	return doc{"botId": r.PathValue("botId"), "userId": web.Int(r.PathValue("userId"))}
}
func (s *Service) profile(w http.ResponseWriter, r *http.Request) {
	filter := profileFilter(r)
	if !validID(filter["userId"].(int64)) {
		invalid(w)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
	defer cancel()
	var user doc
	fields := project(userFields + " firstSourceDate sourceDetails totalSessions loyaltyStartedAt pausedTime lastUnsubscribedAt crmNote crmRevision")
	err := s.db.Collection("users").FindOne(ctx, filter, options.FindOne().SetProjection(fields)).Decode(&user)
	if failed(w, err) {
		return
	}
	bot, uid := filter["botId"], filter["userId"]
	earned := doc{"botId": bot, "activatedBy": uid, "activated": true}
	giveaways := doc{"botId": bot, "$or": bson.A{doc{"participants.userId": uid}, doc{"prizes.winner.userId": uid}, doc{"prizes.winners.userId": uid}}}
	sections := []struct {
		name, fields, sort string
		filter             doc
		rows               []doc
	}{
		{"usernavigationpaths", "blockName buttonText action timestamp", "timestamp", filter, nil},
		{"quizstats", "blockId quizName percentage completedAt", "completedAt", filter, nil},
		{"triviastats", "blockId success completedAt", "completedAt", filter, nil},
		{"promocodes", "quizId code activatedAt", "activatedAt", earned, nil},
		{"loyaltypromocodes", "period code activatedAt", "activatedAt", earned, nil},
		{"giveaways", "_id status name createdAt", "createdAt", giveaways, nil},
	}
	group, query := errgroup.WithContext(ctx)
	group.SetLimit(3)
	for i := range sections {
		section := &sections[i]
		group.Go(func() error {
			rows, err := s.find(query, section.name, section.filter, section.fields, section.sort, 20)
			section.rows = rows
			return err
		})
	}
	if failed(w, group.Wait()) {
		return
	}
	if started, ok := user["loyaltyStartedAt"].(bson.DateTime); ok {
		start := started.Time()
		member := rewards.User{Started: &start, Paused: web.Int(user["pausedTime"]), Subscribed: user["isSubscribed"] == true}
		if left, ok := user["lastUnsubscribedAt"].(bson.DateTime); ok {
			stamp := left.Time()
			member.Left = &stamp
		}
		user["loyaltyDays"] = member.Elapsed(now()) / (24 * time.Hour).Milliseconds()
	}
	result := doc{"user": user}
	for _, sec := range sections {
		result[sec.name] = sec.rows
	}
	web.JSON(w, 200, result)
}
func (s *Service) edit(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Tags     []string
		Note     string
		Revision int64
	}
	filter := profileFilter(r)
	if web.Decode(r, &input, 16384) != nil || !validID(filter["userId"].(int64)) || input.Revision < 0 || len(input.Tags) > 20 || utf8.RuneCountInString(input.Note) > 2000 {
		invalid(w)
		return
	}
	tags := []string{}
	seen := map[string]bool{}
	for _, tag := range input.Tags {
		tag = strings.TrimSpace(tag)
		if tag == "" || strings.ContainsAny(tag, ",\n\r") || utf8.RuneCountInString(tag) > 32 {
			invalid(w)
			return
		}
		if !seen[tag] {
			tags = append(tags, tag)
			seen[tag] = true
		}
	}
	if input.Revision == 0 {
		filter["crmRevision"] = doc{"$exists": false}
	} else {
		filter["crmRevision"] = input.Revision
	}
	update := doc{"crmTags": tags, "crmNote": strings.TrimSpace(input.Note), "crmEditedBy": adminauth.ActorID(r), "crmEditedAt": now()}
	result, err := s.db.Collection("users").UpdateOne(r.Context(), filter, doc{"$set": update, "$inc": doc{"crmRevision": 1}})
	if failed(w, err) {
		return
	}
	if result.MatchedCount == 0 {
		web.Error(w, 409, "Карточка изменена, обновите данные.")
		return
	}
	web.JSON(w, 200, doc{"revision": input.Revision + 1})
}
