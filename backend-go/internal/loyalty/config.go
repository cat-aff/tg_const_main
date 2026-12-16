// Package loyalty implements the administrative and Telegram loyalty flows.
// All code issuance goes through the shared rewards store.
package loyalty

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"brandbot/internal/botcopy"
	"brandbot/internal/periods"
	"brandbot/internal/rewards"
	"brandbot/internal/telegram"
	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type Service struct {
	db        *mongo.Database
	tg        *telegram.Gateway
	ctx       context.Context
	member    rewards.Membership
	store     *rewards.Store
	scheduler *rewards.Scheduler
	auto      sync.Map
	manual    sync.WaitGroup
	external  bool
}

func Register(ctx context.Context, mux *http.ServeMux, db *mongo.Database, tg *telegram.Gateway, store *rewards.Store) *Service {
	member := telegram.New(db).Membership
	if !tg.Enabled {
		member = func(context.Context, string, string, int64) (string, error) { return "", telegram.ErrUnavailable }
	}
	s := &Service{db: db, ctx: ctx, tg: tg, store: store, member: member, scheduler: rewards.NewScheduler(store, member)}
	for _, p := range []string{"GET /api/studio/loyalty/{botId}", "PUT /api/studio/loyalty/{botId}", "POST /api/studio/loyalty/{botId}/periods", "PUT /api/studio/loyalty/{botId}/periods/{periodId}", "GET /api/loyalty-config/{botId}", "PUT /api/loyalty-config/{botId}", "POST /api/loyalty-channel/{botId}", "GET /api/loyalty-channel/{botId}"} {
		mux.HandleFunc(p, s.settings)
	}
	mux.HandleFunc("GET /api/export-loyalty-stats/{botId}", s.export)
	mux.HandleFunc("POST /api/resend-loyalty-promocode-messages/{botId}", s.resend)
	s.registerJobs(mux)
	return s
}
func studioConfig(m bson.M) bson.M {
	ch := web.Map(m["channelSettings"])
	return bson.M{"enabled": m["isEnabled"] == true, "auto": m["autoCheck"] != false, "requires": ch["isRequired"] == true,
		"channel": web.String(ch["channelId"]), "channelUsername": web.String(ch["channelUsername"]), "channelTitle": web.String(ch["channelTitle"]),
		"missing": web.String(ch["notSubscribedMessage"]), "rewards": periods.All(m)}
}
func validFields(m bson.M, flags []string, fields map[string]int) bool {
	for _, k := range flags {
		if _, ok := m[k].(bool); !ok {
			return false
		}
	}
	for k, limit := range fields {
		v, ok := m[k].(string)
		if !ok || len(utf16.Encode([]rune(v))) > limit || strings.ContainsRune(v, 0) {
			return false
		}
		m[k] = strings.TrimSpace(v)
	}
	return true
}
func configUpdate(m bson.M) (bson.M, bool) {
	if !validFields(m, []string{"enabled", "auto", "requires"}, map[string]int{"channel": 128, "channelUsername": 128, "channelTitle": 256, "missing": 2000}) || m["enabled"] == true && m["requires"] == true && m["channel"] == "" {
		return nil, false
	}
	return bson.M{"isEnabled": m["enabled"], "autoCheck": m["auto"], "channelSettings": bson.M{"isRequired": m["requires"], "channelId": m["channel"], "channelUsername": m["channelUsername"], "channelTitle": m["channelTitle"], "notSubscribedMessage": m["missing"]}}, true
}
func periodUpdate(id string, m bson.M) (bson.M, bool) {
	_, num := m["amount"].(float64)
	if !num || periods.Threshold(m) == 0 || !validFields(m, []string{"enabled"}, map[string]int{"name": 80, "message": 2000}) {
		return nil, false
	}
	settings := bson.M{"name": m["name"], "duration": bson.M{"amount": m["amount"], "unit": m["unit"]}}
	fields := bson.M{"periodSettings." + id: settings}
	if periods.BuiltIn[id] != nil {
		fields["messages."+id] = bson.M{"enabled": m["enabled"], "message": m["message"]}
	} else {
		settings["message"] = m["message"]
		settings["enabled"] = m["enabled"]
	}
	return fields, true
}

const missingMessage = "Для участия в программе лояльности необходимо подписаться на наш канал!"

func channel(m bson.M) bson.M {
	ch := bson.M{"isRequired": m["isRequired"] == true}
	for _, k := range []string{"channelId", "channelTitle", "channelUsername", "notSubscribedMessage"} {
		ch[k] = web.String(m[k])
	}
	if ch["notSubscribedMessage"] == "" {
		ch["notSubscribedMessage"] = missingMessage
	}
	return ch
}
func (s *Service) settings(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	bot := r.PathValue("botId")
	studio := strings.Contains(r.Pattern, "/studio/")
	onlyChannel := strings.Contains(r.Pattern, "loyalty-channel")
	if studio {
		err := s.db.Collection("bots").FindOne(ctx, bson.M{"id": bot}, options.FindOne().SetProjection(bson.M{"_id": 1})).Err()
		if errors.Is(err, mongo.ErrNoDocuments) {
			web.Error(w, 404, "Бот не найден.")
			return
		}
		if err != nil {
			web.Error(w, 503, "Сервис недоступен")
			return
		}
	}
	coll := s.db.Collection("loyaltyconfigs")
	filter := bson.M{"botId": bot}
	var cfg bson.M
	period := r.PathValue("periodId")
	status := 200
	if r.Method == "GET" || r.Method == "HEAD" {
		err := coll.FindOne(ctx, filter).Decode(&cfg)
		if errors.Is(err, mongo.ErrNoDocuments) {
			messages := bson.M{}
			for k := range periods.BuiltIn {
				messages[k] = bson.M{"enabled": false, "message": ""}
			}
			cfg = bson.M{"isEnabled": false, "messages": messages}
		} else if err != nil {
			web.Error(w, 503, "Не удалось загрузить настройки лояльности.")
			return
		}
	} else {
		m, err := web.Read(r)
		if err != nil {
			web.Error(w, 400, "Некорректный запрос.")
			return
		}
		for _, key := range []string{"name", "message", "missing", "notSubscribedMessage"} {
			if botcopy.Ukrainian(web.String(m[key])) {
				web.Error(w, 422, botcopy.Validation())
				return
			}
		}
		fields := bson.M{}
		valid := true
		upsert := true
		switch {
		case onlyChannel:
			fields["channelSettings"] = channel(m)
		case !studio:
			for _, k := range []string{"isEnabled", "autoCheck", "channelSettings", "messages", "periodSettings"} {
				if value, ok := m[k]; ok {
					fields[k] = value
				}
			}
			if !validLegacy(fields) {
				web.Error(w, 422, "Некорректная конфигурация.")
				return
			}
		case strings.Contains(r.Pattern, "/periods"):
			if r.Method == "POST" {
				period = "period-" + bson.NewObjectID().Hex()
				status = 201
			} else if periods.BuiltIn[period] == nil {
				if !periods.Custom.MatchString(period) {
					web.Error(w, 404, "Период не найден.")
					return
				}
				filter["periodSettings."+period] = bson.M{"$exists": true}
				upsert = false
			}
			fields, valid = periodUpdate(period, m)
		default:
			fields, valid = configUpdate(m)
		}
		if !valid {
			web.Error(w, 422, "Проверьте значения полей.")
			return
		}
		fields["updatedAt"] = time.Now()
		err = coll.FindOneAndUpdate(ctx, filter, bson.M{"$set": fields, "$setOnInsert": bson.M{"createdAt": time.Now()}}, options.FindOneAndUpdate().SetUpsert(upsert).SetReturnDocument(options.After)).Decode(&cfg)
		if errors.Is(err, mongo.ErrNoDocuments) {
			web.Error(w, 404, "Период не найден.")
			return
		}
		if err != nil {
			web.Error(w, 503, "Не удалось сохранить настройки лояльности.")
			return
		}
	}
	switch {
	case studio:
		body := bson.M{"config": studioConfig(cfg)}
		if period != "" {
			body["periodId"] = period
		}
		web.JSON(w, status, body)
	case onlyChannel:
		body := bson.M{"success": true, "channelSettings": channel(web.Map(cfg["channelSettings"]))}
		if r.Method == "POST" {
			body["message"] = "Настройки канала успешно сохранены"
		}
		web.JSON(w, 200, body)
	case r.Method == "PUT":
		web.JSON(w, 200, bson.M{"success": true})
	default:
		web.JSON(w, 200, cfg)
	}
}
func validLegacy(m bson.M) bool {
	for _, k := range []string{"isEnabled", "autoCheck"} {
		if v, ok := m[k]; ok {
			if _, ok = v.(bool); !ok {
				return false
			}
		}
	}
	for _, k := range []string{"messages", "periodSettings"} {
		if raw, ok := m[k]; ok {
			if web.Map(raw) == nil {
				return false
			}
			for id, value := range web.Map(raw) {
				if periods.BuiltIn[id] == nil && !periods.Custom.MatchString(id) || web.Map(value) == nil {
					return false
				}
			}
		}
	}
	var cfg rewards.Config
	raw, err := bson.Marshal(m)
	return err == nil && bson.Unmarshal(raw, &cfg) == nil
}
func (s *Service) Info(ctx context.Context, bot string, user int64) (string, error) {
	var cfg bson.M
	err := s.db.Collection("loyaltyconfigs").FindOne(ctx, bson.M{"botId": bot, "isEnabled": true}).Decode(&cfg)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return "❌ Программа лояльности не настроена", nil
	}
	if err != nil {
		return "", err
	}
	ch := channel(web.Map(cfg["channelSettings"]))
	if ch["isRequired"] == true {
		status, err := s.member(ctx, bot, web.String(ch["channelId"]), user)
		if err != nil {
			return "", err
		}
		if status != "" {
			title := ""
			for _, k := range []string{"channelTitle", "channelUsername", "channelId"} {
				title = botcopy.Safe(web.String(ch[k]), "")
				if title != "" {
					break
				}
			}
			legacy := func(text string) string {
				return telegram.Format(telegram.FormatRequest{Text: text, Legacy: true}).HTML
			}
			return "<b>🔒 Доступ ограничен</b>\n\n" + legacy(botcopy.Safe(web.String(ch["notSubscribedMessage"]), missingMessage)) + "\n\n📢 Канал: " + legacy(title) + "\n\n💡 Подпишитесь на канал и попробуйте снова!", nil
		}
	}
	req := rewards.Check{BotID: bot}
	if err = s.db.Collection("users").FindOne(ctx, bson.M{"botId": bot, "userId": user}).Decode(&req.User); err != nil {
		return "", err
	}
	raw, err := bson.Marshal(cfg)
	if err != nil {
		return "", err
	}
	if err = bson.Unmarshal(raw, &req.Config); err != nil {
		return "", err
	}
	// Membership was checked immediately above for this exact user and configuration.
	if _, err = s.store.Check(ctx, req, func(context.Context, string, string, int64) (string, error) { return "", nil }); err != nil {
		return "", err
	}
	cur, err := s.db.Collection("loyaltypromocodes").Find(ctx, bson.M{"botId": bot, "activatedBy": user, "activated": true}, options.Find().SetSort(bson.D{{Key: "activatedAt", Value: -1}, {Key: "_id", Value: -1}}))
	if err != nil {
		return "", err
	}
	var rows []bson.M
	if err = cur.All(ctx, &rows); err != nil {
		return "", err
	}
	return FormatMessage(req.User.Elapsed(time.Now()), req.User.Subscribed, cfg, rows), nil
}
