// Package crm provides bot-scoped customer profiles and reviewed Telegram messages.
package crm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"brandbot/internal/adminauth"
	"brandbot/internal/promo"
	"brandbot/internal/telegram"
	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type doc = bson.M
type Service struct {
	PromoEnabled bool
	promoConfigs map[string]promo.Config
	db           *mongo.Database
	tg           *telegram.Gateway
	jobs         *mongo.Collection
	secret       string
}

const prefix = "/api/studio/crm/{botId}"
const HookPath = "/api/integrations/approver/winner-drafts"

func Register(mux *http.ServeMux, db *mongo.Database, tg *telegram.Gateway) *Service {
	s := &Service{db: db, tg: tg, jobs: db.Collection("message_campaigns"), secret: os.Getenv("BRANDBOT_APPROVER_WEBHOOK_SECRET")}
	if json.Unmarshal([]byte(os.Getenv("PROMO_BOTS")), &s.promoConfigs) != nil {
		s.promoConfigs = nil
	}
	mux.HandleFunc("GET "+prefix+"/users", s.list)
	mux.HandleFunc("GET "+prefix+"/users/{userId}", s.profile)
	mux.HandleFunc("PATCH "+prefix+"/users/{userId}", s.edit)
	for pattern, h := range map[string]http.HandlerFunc{
		"GET " + prefix + "/campaigns":               s.campaigns,
		"POST " + prefix + "/preview":                s.preview,
		"POST " + prefix + "/campaigns/{id}/confirm": s.confirm,
		"POST " + prefix + "/campaigns/{id}/cancel":  s.cancel,
	} {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if !adminauth.IsSuperadmin(r) {
				web.Error(w, 403, "Недостаточно прав.")
				return
			}
			h(w, r)
		})
	}
	mux.HandleFunc("POST "+HookPath, s.draftHook)
	return s
}
func (s *Service) EnsureIndexes(ctx context.Context) error {
	for name, indexes := range map[string][]mongo.IndexModel{
		"message_campaigns": {
			{Keys: bson.D{{Key: "status", Value: 1}, {Key: "due", Value: 1}}},
			{Keys: bson.D{{Key: "botId", Value: 1}, {Key: "status", Value: 1}, {Key: "_id", Value: -1}}},
			{Keys: bson.D{{Key: "expires", Value: 1}}, Options: options.Index().SetExpireAfterSeconds(0)},
			{Keys: bson.D{{Key: "eventId", Value: 1}}, Options: options.Index().SetSparse(true).SetUnique(true)},
		},
		"users":       {{Keys: bson.D{{Key: "botId", Value: 1}, {Key: "crmTags", Value: 1}, {Key: "_id", Value: -1}}, Options: options.Index().SetPartialFilterExpression(doc{"crmTags.0": doc{"$exists": true}})}},
		"promocodes":  {{Keys: bson.D{{Key: "botId", Value: 1}, {Key: "activatedBy", Value: 1}, {Key: "activatedAt", Value: -1}}}},
		"triviastats": {{Keys: bson.D{{Key: "botId", Value: 1}, {Key: "userId", Value: 1}, {Key: "completedAt", Value: -1}}}},
	} {
		if _, err := s.db.Collection(name).Indexes().CreateMany(ctx, indexes); err != nil {
			return err
		}
	}
	return nil
}
func failed(w http.ResponseWriter, err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, mongo.ErrNoDocuments) {
		web.Error(w, 404, "Запись не найдена.")
	} else {
		web.Error(w, 503, "Временно недоступно.")
	}
	return true
}
func invalid(w http.ResponseWriter) {
	web.Error(w, 400, "Проверьте параметры запроса.")
}
func project(names string) doc {
	fields := doc{"_id": 0}
	for _, key := range strings.Fields(names) {
		fields[key] = 1
	}
	return fields
}
func (s *Service) find(ctx context.Context, name string, filter doc, fields, sort string, limit int64) ([]doc, error) {
	rows := []doc{}
	opts := options.Find().SetProjection(project(fields)).SetLimit(limit).SetSort(bson.D{{Key: sort, Value: -1}})
	cur, err := s.db.Collection(name).Find(ctx, filter, opts)
	if err != nil {
		return nil, err
	}
	err = cur.All(ctx, &rows)
	return rows, err
}
func now() time.Time { return time.Now().UTC().Truncate(time.Millisecond) }
