package crm

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf16"

	"brandbot/internal/adminauth"
	"brandbot/internal/botcopy"
	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const maxAudience = 100000
const footer = "\n\nОтключить уведомления: /unsubscribe"

type compose struct {
	Segment     string
	Value       string
	Text        string
	ScheduledAt *time.Time
}
type preview struct {
	ID          bson.ObjectID `json:"id"`
	Segment     string        `json:"segment"`
	Value       string        `json:"value"`
	Text        string        `json:"text"`
	Total       int           `json:"total"`
	ScheduledAt *time.Time    `json:"scheduledAt"`
}

var errInvalid = errors.New("invalid campaign")

func (c compose) valid() bool {
	if c.Text == "" || botcopy.Ukrainian(c.Text) || len(utf16.Encode([]rune(c.Text+footer))) > 4096 || len(c.Value) > 256 {
		return false
	}
	if c.ScheduledAt != nil && (c.ScheduledAt.Before(now()) || c.ScheduledAt.After(now().Add(365*24*time.Hour))) {
		return false
	}
	switch c.Segment {
	case "user":
		return validID(web.Int(c.Value))
	case "source", "tag":
		return c.Value != ""
	case "winners":
		_, err := bson.ObjectIDFromHex(c.Value)
		return err == nil
	case "all":
		return c.Value == ""
	}
	return false
}

func eligible(bot string) doc {
	return doc{"botId": bot, "isSubscribed": true, "notificationsDisabled": doc{"$ne": true}}
}

func (s *Service) audience(ctx context.Context, bot string, c compose) ([]int64, error) {
	filter := eligible(bot)
	switch c.Segment {
	case "user":
		filter["userId"] = web.Int(c.Value)
	case "source":
		filter["firstSource"] = c.Value
	case "tag":
		filter["crmTags"] = c.Value
		filter["crmTags.0"] = doc{"$exists": true}
	case "winners":
		id, err := bson.ObjectIDFromHex(c.Value)
		if err != nil {
			return nil, errInvalid
		}
		var record struct {
			Prizes []struct {
				Winner  doc
				Start   int `bson:"placeStart"`
				End     int `bson:"placeEnd"`
				Winners []doc
			}
		}
		sel := doc{"botId": bot, "_id": id, "status": "completed"}
		err = s.db.Collection("giveaways").FindOne(ctx, sel, options.FindOne().SetProjection(project("prizes.winner.userId prizes.winners.userId prizes.placeStart prizes.placeEnd"))).Decode(&record)
		if err != nil {
			return nil, err
		}
		ids := []int64{}
		for _, prize := range record.Prizes {
			people := prize.Winners
			if prize.Start == prize.End {
				people = []doc{prize.Winner}
			}
			for _, p := range people {
				if uid := web.Int(p["userId"]); validID(uid) {
					ids = append(ids, uid)
				}
			}
		}
		filter["userId"] = doc{"$in": ids}
	case "all":
	default:
		return nil, errInvalid
	}
	return s.recipients(ctx, filter)
}
func (s *Service) recipients(ctx context.Context, filter doc) ([]int64, error) {
	cursor, err := s.db.Collection("users").Find(ctx, filter, options.Find().SetProjection(project("userId")).SetLimit(maxAudience+1).SetBatchSize(1024))
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	ids := []int64{}
	seen := map[int64]bool{}
	for cursor.Next(ctx) {
		var row struct {
			ID int64 `bson:"userId"`
		}
		if err = cursor.Decode(&row); err != nil {
			return nil, err
		}
		if validID(row.ID) && !seen[row.ID] {
			seen[row.ID] = true
			ids = append(ids, row.ID)
		}
	}
	if len(ids) > maxAudience {
		return nil, errInvalid
	}
	return ids, cursor.Err()
}

type identity struct {
	ID     bson.ObjectID `bson:"_id"`
	Token  string        `bson:"token"`
	Resume time.Time     `bson:"notificationsResumeAt"`
}

func (s *Service) active(ctx context.Context, id string) (identity, error) {
	var b identity
	err := s.db.Collection("bots").FindOne(ctx, doc{"id": id, "isActive": true}, options.FindOne().SetProjection(doc{"token": 1, "notificationsResumeAt": 1})).Decode(&b)
	return b, err
}

// Pin a reviewed message to the original bot identity, even across token rotation.
func (b identity) fingerprint() string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(b.ID.Hex()+":"+b.Token)))
}

func (s *Service) prepare(ctx context.Context, bot, actor, event string, c compose) (preview, error) {
	c.Text = strings.TrimSpace(c.Text)
	c.Value = strings.TrimSpace(c.Value)
	if !c.valid() {
		return preview{}, errInvalid
	}
	b, err := s.active(ctx, bot)
	if err != nil {
		return preview{}, err
	}
	ids, err := s.audience(ctx, bot, c)
	if err != nil {
		return preview{}, err
	}
	result := preview{bson.NewObjectID(), c.Segment, c.Value, c.Text + footer, len(ids), c.ScheduledAt}
	if len(ids) == 0 {
		return result, nil
	}
	at := now()
	job := doc{"_id": result.ID, "botId": bot, "fingerprint": b.fingerprint(), "author": actor, "created": at,
		"segment": c.Segment, "value": c.Value, "text": result.Text, "scheduledAt": c.ScheduledAt, "targets": ids, "total": len(ids),
		"status": "preview", "expires": at.Add(15 * time.Minute), "position": 0}
	if event != "" {
		job["status"] = "draft"
		job["eventId"] = event
		job["expires"] = at.Add(7 * 24 * time.Hour)
	}
	_, err = s.jobs.InsertOne(ctx, job)
	return result, err
}

func (s *Service) preview(w http.ResponseWriter, r *http.Request) {
	var c compose
	if web.Decode(r, &c, 32<<10) != nil {
		invalid(w)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	result, err := s.prepare(ctx, r.PathValue("botId"), adminauth.ActorID(r), "", c)
	if errors.Is(err, errInvalid) {
		invalid(w)
		return
	}
	if failed(w, err) {
		return
	}
	web.JSON(w, 200, result)
}
func (s *Service) campaigns(w http.ResponseWriter, r *http.Request) {
	bot := r.PathValue("botId")
	const fields = "_id created scheduledAt status segment value text promo total sent failed uncertain skipped position expires"
	rows := []doc{}
	// A long-running campaign must remain visible and cancellable even
	// when newer campaigns have filled the history page.
	for _, statuses := range []bson.A{{"queued", "running", "draft"}, {"completed", "cancelled", "failed"}} {
		batch, err := s.find(r.Context(), "message_campaigns", doc{"botId": bot, "status": doc{"$in": statuses}}, fields, "_id", 100)
		if failed(w, err) {
			return
		}
		rows = append(rows, batch...)
	}
	giveaways, err := s.find(r.Context(), "giveaways", doc{"botId": bot, "status": "completed"}, "_id name", "createdAt", 200)
	if failed(w, err) {
		return
	}
	web.JSON(w, 200, doc{"campaigns": rows, "giveaways": giveaways})
}

func (s *Service) confirm(w http.ResponseWriter, r *http.Request) {
	if s.tg == nil || !s.tg.Enabled {
		web.Error(w, 503, "Telegram отключён.")
		return
	}
	var in struct {
		Confirmed bool
		Total     int
	}
	id, err := bson.ObjectIDFromHex(r.PathValue("id"))
	if err != nil || web.Decode(r, &in, 1024) != nil || !in.Confirmed || in.Total < 1 {
		invalid(w)
		return
	}
	at := now()
	actor := adminauth.ActorID(r)
	filter := doc{"_id": id, "botId": r.PathValue("botId"), "expires": doc{"$gt": at}, "total": in.Total, "$or": bson.A{
		doc{"status": "preview", "author": actor}, doc{"status": "draft", "author": "approver", "$or": bson.A{doc{"promo": doc{"$exists": false}}, doc{"promoUntil": doc{"$gt": at}}}}}}
	var job struct {
		ScheduledAt *time.Time `bson:"scheduledAt"`
	}
	err = s.jobs.FindOne(r.Context(), filter, options.FindOne().SetProjection(project("scheduledAt"))).Decode(&job)
	if failed(w, err) {
		return
	}
	due := at
	if job.ScheduledAt != nil {
		if job.ScheduledAt.Before(at) {
			web.Error(w, 409, "Время отправки истекло.")
			return
		}
		due = *job.ScheduledAt
	}
	result, err := s.jobs.UpdateOne(r.Context(), filter, doc{"$set": doc{"approvedBy": actor, "approvedAt": at, "status": "queued", "due": due}, "$unset": doc{"expires": 1}})
	if failed(w, err) {
		return
	}
	if result.MatchedCount != 1 {
		web.Error(w, 409, "Запрос уже обработан.")
		return
	}
	web.JSON(w, 200, doc{"id": id, "status": "queued"})
}
func (s *Service) cancel(w http.ResponseWriter, r *http.Request) {
	id, err := bson.ObjectIDFromHex(r.PathValue("id"))
	if err != nil {
		invalid(w)
		return
	}
	filter := doc{"botId": r.PathValue("botId"), "_id": id, "status": doc{"$in": bson.A{"queued", "running", "draft"}}}
	result, err := s.jobs.UpdateOne(r.Context(), filter, doc{"$set": doc{"status": "cancelled", "cancelledBy": adminauth.ActorID(r), "finished": now()}, "$unset": doc{"targets": 1}})
	if failed(w, err) {
		return
	}
	if result.MatchedCount == 0 {
		web.Error(w, 409, "Кампания уже завершена.")
		return
	}
	web.JSON(w, 200, doc{"id": id, "status": "cancelled"})
}
