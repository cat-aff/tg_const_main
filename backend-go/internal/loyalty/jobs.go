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
		id := r.PathValue("botId")
		p, _ := s.auto.Load(id)
		if s.external {
			var state struct{ Progress rewards.SweepProgress }
			if s.db.Collection("sweepStatus").FindOne(r.Context(), bson.M{"_id": id, "until": bson.M{"$gt": time.Now()}}).Decode(&state) == nil {
				p = state.Progress
			}
		}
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
	_, err := s.jobs().UpdateMany(ctx, bson.M{"status": "running", "upper": bson.M{"$exists": false}}, bson.M{"$set": bson.M{"status": "interrupted", "finishedAt": time.Now(), "error": "Проверка прервана перезапуском сервера. Можно запустить повторно."}})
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
	job := bson.M{"_id": id, "upper": upper.ID, "createdAt": time.Now(), "botId": bot, "status": "running", "total": total, "checked": 0, "processed": 0, "issued": 0, "alreadyIssued": 0, "noStock": 0, "errorCount": 0, "skipped": bson.M{}, "cancelRequested": false}
	if period != "" {
		job["period"] = period
	}
	if _, err = s.jobs().InsertOne(ctx, job); mongo.IsDuplicateKeyError(err) {
		err = s.jobs().FindOne(ctx, running).Decode(&existing)
		return existing, err
	} else if err != nil {
		return nil, err
	}
	if !s.external {
		s.manual.Go(func() { s.executePage(s.ctx, manualJob{ID: id, Bot: bot, Period: period, Upper: upper.ID}) })
	}
	return job, nil
}

// Wait is called after the HTTP server has drained all job submissions.
func (s *Service) Wait() { s.manual.Wait() }

func (s *Service) executePage(ctx context.Context, job manualJob) {
	cursor, upper := job.Cursor, job.Upper
	match := bson.M{"_id": job.ID, "status": "running"}
	leased := !job.Owner.IsZero()
	if leased {
		match["owner"] = job.Owner
		if cursor.IsZero() {
			match["cursor"] = bson.M{"$exists": false}
		} else {
			match["cursor"] = cursor
		}
	}
	processed := 0
	finish := bson.M{"status": "failed", "error": "Ошибка проверки/выдачи"}
	defer func() {
		update := bson.M{"$unset": bson.M{"owner": 1, "lease": 1}}
		if finish != nil && !(ctx.Err() != nil && finish["status"] == "failed") {
			finish["finishedAt"] = time.Now()
			update["$set"] = finish
		}
		c, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_, _ = s.jobs().UpdateOne(c, match, update)
	}()
	const stopped = "Три последовательные ошибки. Проверка остановлена, повторите позже."
	if job.Consecutive >= 3 {
		finish["error"] = stopped
		return
	}
	users := s.db.Collection("users")
	for !upper.IsZero() {
		cur, err := users.Find(ctx, bson.M{"botId": job.Bot, "_id": bson.M{"$gt": cursor, "$lte": upper}}, options.Find().SetSort(bson.M{"_id": 1}).SetLimit(5))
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
			req := rewards.Check{BotID: job.Bot, Selected: job.Period, User: row.User}
			err = s.db.Collection("loyaltyconfigs").FindOne(ctx, bson.M{"botId": job.Bot}).Decode(&req.Config)
			if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
				return
			}
			if !req.Config.Enabled {
				finish = bson.M{"status": "cancelled", "error": "Программа лояльности отключена. Проверка остановлена."}
				return
			}
			result, err := s.store.Check(ctx, req, s.member)
			inc := bson.M{"checked": 1, "issued": result.Issued, "alreadyIssued": result.AlreadyIssued, "noStock": result.NoStock}
			set := bson.M{"currentUser": row.User.ID, "cursor": row.ID}
			if err != nil || result.Errors > 0 {
				job.Consecutive++
				inc["errorCount"] = max(1, result.Errors)
				set["error"] = "Ошибка проверки/выдачи"
			} else {
				job.Consecutive = 0
			}
			if err == nil {
				if result.Status == "processed" {
					inc["processed"] = 1
				} else {
					inc["skipped."+result.Status] = 1
				}
			}
			set["consecutive"] = job.Consecutive
			if leased {
				set["lease"] = time.Now().Add(manualLease)
			}
			saved, saveErr := s.jobs().UpdateOne(ctx, match, bson.M{"$set": set, "$inc": inc})
			if saveErr != nil || saved.MatchedCount != 1 {
				finish = nil
				return
			}
			if leased {
				match["cursor"] = row.ID
			}
			if job.Consecutive >= 3 {
				finish["error"] = stopped
				return
			}
			cursor = row.ID
			processed++
			if leased && processed >= 50 {
				finish = nil
				return
			}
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
		s.sweepBatch(ctx, id)
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}

// Recheck the live poller for each batch. RunAuto's discovery timer may
// still have this bot in its local list just after a shutdown or handoff.
func (s *Service) sweepBatch(ctx context.Context, id string) {
	var signal struct {
		Owner bson.ObjectID
		Until time.Time
	}
	status := s.db.Collection("sweepStatus")
	deadline := time.Now().Add(25 * time.Second)
	if s.external {
		active := bson.M{"_id": id, "until": bson.M{"$gt": time.Now()}}
		if err := status.FindOne(ctx, active).Decode(&signal); err != nil || signal.Owner.IsZero() {
			return
		}
		if signal.Until.Before(deadline) {
			deadline = signal.Until
		}
	}
	batch, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	p, err := s.scheduler.RunBatch(batch, id, 50)
	if err != nil {
		return
	}
	if !s.external {
		s.auto.Store(id, p)
		return
	}
	current := bson.M{"_id": id, "owner": signal.Owner, "until": bson.M{"$gt": time.Now()}}
	_, _ = status.UpdateOne(batch, current, bson.M{"$set": bson.M{"progress": p}})
}
