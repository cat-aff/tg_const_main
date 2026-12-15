package loyalty

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"brandbot/internal/periods"
	"brandbot/internal/rewards"
	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

var invalid = errors.New("Программа лояльности отключена или период не существует")

func (s *Service) jobs() *mongo.Collection { return s.db.Collection("loyaltycheckjobs") }
func (s *Service) registerJobs(mux *http.ServeMux) {
	for _, path := range []string{"force-give-loyalty-rewards-all/{botId}", "force-give-loyalty-rewards-period/{botId}/{period}", "fix-missed-loyalty-promocodes/{botId}", "diagnose-loyalty-mismatch/{botId}"} {
		mux.HandleFunc("POST /api/"+path, func(w http.ResponseWriter, r *http.Request) {
			job, err := s.Start(r.Context(), r.PathValue("botId"), r.PathValue("period"))
			switch {
			case errors.Is(err, mongo.ErrNoDocuments):
				web.Error(w, 404, "Бот не найден")
			case errors.Is(err, invalid):
				web.Error(w, 400, invalid.Error())
			case err != nil:
				web.Error(w, 503, "Не удалось начать проверку")
			default:
				web.JSON(w, 202, bson.M{"success": true, "job": job})
			}
		})
	}
	mux.HandleFunc("GET /api/loyalty-check/{botId}", s.latest)
	mux.HandleFunc("POST /api/loyalty-check/{botId}/cancel", s.latest)
	mux.HandleFunc("GET /api/loyalty-auto-progress/{botId}", func(w http.ResponseWriter, r *http.Request) {
		p, _ := s.auto.Load(r.PathValue("botId"))
		web.JSON(w, 200, bson.M{"progress": p})
	})
	mux.HandleFunc("POST /api/force-give-loyalty-rewards/{botId}/{userId}", s.checkOne)
}
func (s *Service) latest(w http.ResponseWriter, r *http.Request) {
	coll := s.jobs()
	bot := r.PathValue("botId")
	ctx := r.Context()
	if r.Method == "POST" {
		_, err := coll.UpdateOne(ctx, bson.M{"botId": bot, "status": "running"}, bson.M{"$set": bson.M{"cancelRequested": true}})
		if err != nil {
			web.Error(w, 503, "Не удалось отменить проверку")
			return
		}
	}
	var job bson.M
	err := coll.FindOne(ctx, bson.M{"botId": bot}, options.FindOne().SetSort(bson.D{{Key: "createdAt", Value: -1}, {Key: "_id", Value: -1}})).Decode(&job)
	if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		web.Error(w, 503, "Не удалось получить проверку")
		return
	}
	web.JSON(w, 200, bson.M{"job": job})
}
func (s *Service) checkOne(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("userId"), 10, 64)
	if err != nil || id <= 0 {
		web.Error(w, 400, "Некорректный пользователь.")
		return
	}
	req := rewards.Check{BotID: r.PathValue("botId")}
	ctx := r.Context()
	if err = s.db.Collection("users").FindOne(ctx, bson.M{"botId": req.BotID, "userId": id}).Decode(&req.User); err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			web.Error(w, 404, "Пользователь не найден")
		} else {
			web.Error(w, 503, "Ошибка чтения пользователя")
		}
		return
	}
	err = s.db.Collection("loyaltyconfigs").FindOne(ctx, bson.M{"botId": req.BotID}).Decode(&req.Config)
	if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		web.Error(w, 503, "Ошибка чтения настроек")
		return
	}
	result, err := s.store.Check(ctx, req, s.member)
	if err != nil {
		web.Error(w, 502, "Ошибка проверки/выдачи")
		return
	}
	web.JSON(w, 200, bson.M{"success": true, "result": result})
}

// Recover only at standalone server startup, before accepting requests.
func (s *Service) Recover(ctx context.Context) error {
	_, err := s.jobs().UpdateMany(ctx, bson.M{"status": "running"}, bson.M{"$set": bson.M{"status": "interrupted", "finishedAt": time.Now(), "error": "Проверка прервана перезапуском сервера. Можно запустить повторно."}})
	return err
}
func (s *Service) Start(ctx context.Context, bot, period string) (bson.M, error) {
	if err := s.db.Collection("bots").FindOne(ctx, bson.M{"id": bot}, options.FindOne().SetProjection(bson.M{"_id": 1})).Err(); err != nil {
		return nil, err
	}
	scope := bson.M{"botId": bot}
	var cfg bson.M
	err := s.db.Collection("loyaltyconfigs").FindOne(ctx, scope).Decode(&cfg)
	if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return nil, err
	}
	if cfg["isEnabled"] != true || period != "" && periods.All(cfg)[period] == nil {
		return nil, invalid
	}
	running := bson.M{"botId": bot, "status": "running"}
	var existing bson.M
	if err = s.jobs().FindOne(ctx, running).Decode(&existing); err == nil {
		return existing, nil
	} else if !errors.Is(err, mongo.ErrNoDocuments) {
		return nil, err
	}
	users := s.db.Collection("users")
	var upper struct {
		ID bson.ObjectID `bson:"_id"`
	}
	err = users.FindOne(ctx, scope, options.FindOne().SetSort(bson.M{"_id": -1}).SetProjection(bson.M{"_id": 1})).Decode(&upper)
	if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return nil, err
	}
	scope["_id"] = bson.M{"$lte": upper.ID}
	total, err := users.CountDocuments(ctx, scope)
	if err != nil {
		return nil, err
	}
	id := bson.NewObjectID()
	job := bson.M{"_id": id, "createdAt": time.Now(), "botId": bot, "status": "running", "total": total, "checked": 0, "processed": 0, "issued": 0, "alreadyIssued": 0, "noStock": 0, "errorCount": 0, "skipped": bson.M{}, "cancelRequested": false}
	if period != "" {
		job["period"] = period
	}
	if _, err = s.jobs().InsertOne(ctx, job); mongo.IsDuplicateKeyError(err) {
		err = s.jobs().FindOne(ctx, running).Decode(&existing)
		return existing, err
	} else if err != nil {
		return nil, err
	}
	s.manual.Go(func() { s.execute(id, bot, period, upper.ID) })
	return job, nil
}

// Wait is called after the HTTP server has drained all job submissions.
func (s *Service) Wait() { s.manual.Wait() }

func (s *Service) execute(id bson.ObjectID, bot, period string, upper bson.ObjectID) {
	ctx := s.ctx
	match := bson.M{"_id": id, "status": "running"}
	finish := bson.M{"status": "failed", "error": "Ошибка проверки/выдачи"}
	defer func() {
		if ctx.Err() != nil && finish["status"] == "failed" {
			finish = bson.M{"status": "interrupted", "error": "Проверка прервана перезапуском сервера. Можно запустить повторно."}
		}
		finish["finishedAt"] = time.Now()
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = s.jobs().UpdateOne(c, match, bson.M{"$set": finish})
	}()
	users := s.db.Collection("users")
	var cursor bson.ObjectID
	consecutive := 0
	for !upper.IsZero() {
		cur, err := users.Find(ctx, bson.M{"botId": bot, "_id": bson.M{"$gt": cursor, "$lte": upper}}, options.Find().SetSort(bson.M{"_id": 1}).SetLimit(5))
		if err != nil {
			return
		}
		var page []struct {
			ID   bson.ObjectID `bson:"_id"`
			User rewards.User  `bson:",inline"`
		}
		if err = cur.All(ctx, &page); err != nil {
			return
		}
		if len(page) == 0 {
			break
		}
		for _, row := range page {
			var state struct {
				Cancel bool `bson:"cancelRequested"`
			}
			if err = s.jobs().FindOne(ctx, match).Decode(&state); err != nil {
				return
			}
			if state.Cancel {
				finish = bson.M{"status": "cancelled"}
				return
			}
			req := rewards.Check{BotID: bot, Selected: period, User: row.User}
			err = s.db.Collection("loyaltyconfigs").FindOne(ctx, bson.M{"botId": bot}).Decode(&req.Config)
			if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
				return
			}
			if !req.Config.Enabled {
				finish = bson.M{"status": "cancelled", "error": "Программа лояльности отключена. Проверка остановлена."}
				return
			}
			result, err := s.store.Check(ctx, req, s.member)
			inc := bson.M{"checked": 1, "issued": result.Issued, "alreadyIssued": result.AlreadyIssued, "noStock": result.NoStock}
			set := bson.M{"currentUser": row.User.ID}
			if err != nil || result.Errors > 0 {
				consecutive++
				inc["errorCount"] = max(1, result.Errors)
				set["error"] = "Ошибка проверки/выдачи"
			} else {
				consecutive = 0
			}
			if err == nil {
				if result.Status == "processed" {
					inc["processed"] = 1
				} else {
					inc["skipped."+result.Status] = 1
				}
			}
			if _, err = s.jobs().UpdateOne(ctx, match, bson.M{"$set": set, "$inc": inc}); err != nil {
				return
			}
			if consecutive >= 3 {
				finish["error"] = "Три последовательные ошибки. Проверка остановлена, повторите позже."
				return
			}
			cursor = row.ID
		}
	}
	finish = bson.M{"status": "completed"}
}

// Sweep is called once per polling worker. No timers run in offline mode.
func (s *Service) Sweep(ctx context.Context, id string) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	defer s.auto.Delete(id)
	for ctx.Err() == nil {
		batch, cancel := context.WithTimeout(ctx, 25*time.Second)
		p, err := s.scheduler.RunBatch(batch, id, 50)
		cancel()
		if err == nil {
			s.auto.Store(id, p)
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}
