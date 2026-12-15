// Package bots manages persisted bot configuration and the polling lifecycle.
package bots

import (
	"context"
	"errors"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"brandbot/internal/telegram"
	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type Runtime interface {
	Validate(context.Context, string) error
	Start(context.Context, string) error
	Stop(string)
	Active() map[string]bool
}

type service struct {
	db         *mongo.Database
	bots       *mongo.Collection
	runtime    Runtime
	backups    string
	mu         sync.RWMutex
	operations sync.Map
}

func Register(mux *http.ServeMux, db *mongo.Database, runtime Runtime, backups string) {
	s := &service{db: db, bots: db.Collection("bots"), runtime: runtime, backups: backups}
	mux.HandleFunc("GET /api/bots", s.list)
	mux.HandleFunc("GET /api/bots/{id}", s.get)
	mux.HandleFunc("GET /api/bots/{id}/status", s.status)
	mux.HandleFunc("GET /api/bots/{id}/full", s.full)
	mux.HandleFunc("GET /api/health", s.health)
	mux.HandleFunc("GET /api/system-stats", s.stats)
	mux.HandleFunc("GET /api/active-processes", s.processes)
	mux.HandleFunc("POST /api/restore-bots", s.exclusive(s.restore))
	mux.HandleFunc("POST /api/stop-all-bots", s.exclusive(s.stopAll))
	for pattern, fn := range map[string]http.HandlerFunc{
		"POST /api/bots": s.create, "PUT /api/bots/{id}": s.update, "PUT /api/bots/{id}/settings": s.update,
		"POST /api/bots/{id}/activate": s.activation, "POST /api/bots/{id}/deactivate": s.activation,
		"DELETE /api/bots/{id}": s.remove,
	} {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			s.mu.RLock()
			defer s.mu.RUnlock()
			release := s.acquire(r.Context(), "bot:"+r.PathValue("id"))
			if release == nil {
				return
			}
			defer release()
			fn(w, r)
		})
	}
}

func failed(w http.ResponseWriter, err error) bool {
	if err == nil {
		return false
	}
	switch {
	case errors.Is(err, mongo.ErrNoDocuments):
		web.Error(w, 404, "Бот не найден.")
	case mongo.IsDuplicateKeyError(err):
		web.Error(w, 409, "Конфликт записи")
	default:
		web.Error(w, 503, "Сервис ботов временно недоступен.")
	}
	return true
}

func (s *service) find(w http.ResponseWriter, r *http.Request) bson.M {
	var bot bson.M
	if failed(w, s.bots.FindOne(r.Context(), bson.M{"id": r.PathValue("id")}).Decode(&bot)) {
		return nil
	}
	return bot
}

func (s *service) list(w http.ResponseWriter, r *http.Request) {
	cur, err := s.bots.Find(r.Context(), bson.M{}, options.Find().SetSort(bson.M{"_id": 1}))
	if failed(w, err) {
		return
	}
	rows := []bson.M{}
	if failed(w, cur.All(r.Context(), &rows)) {
		return
	}
	active := s.runtime.Active()
	for _, row := range rows {
		// The list shows worker presence. The status route checks polling readiness.
		_, row["isRunning"] = active[web.String(row["id"])]
	}
	web.JSON(w, 200, bson.M{"bots": rows, "activeBot": nil})
}

func (s *service) get(w http.ResponseWriter, r *http.Request) {
	if b := s.find(w, r); b != nil {
		web.JSON(w, 200, b)
	}
}

func (s *service) status(w http.ResponseWriter, r *http.Request) {
	b := s.find(w, r)
	if b == nil {
		return
	}
	running := s.runtime.Active()[r.PathValue("id")]
	status := "stopped"
	if running {
		status = "running"
	}
	web.JSON(w, 200, bson.M{"id": b["id"], "isActive": b["isActive"], "isRunning": running, "status": status})
}

var username = regexp.MustCompile("^[a-zA-Z0-9_]{3,48}$")

func (s *service) settings(w http.ResponseWriter, r *http.Request, create bool) bson.M {
	body, err := web.Read(r)
	if err != nil {
		web.Error(w, 400, "Некорректный запрос.")
		return nil
	}
	changes := bson.M{}
	settings := create || strings.HasSuffix(r.Pattern, "/settings")
	if settings {
		changes["updatedAt"] = time.Now().UTC()
	}
	for _, k := range []string{"name", "token", "username"} {
		if !settings && k == "username" {
			continue
		}
		v, ok := body[k]
		if !ok {
			if create && k != "username" {
				web.Error(w, 400, "Укажите название бота и токен Telegram.")
				return nil
			}
			continue
		}
		text, ok := v.(string)
		trimmed := strings.TrimSpace(text)
		switch k {
		case "name":
			if !ok || trimmed == "" || telegram.UTF16Length(text) > 70 {
				web.Error(w, 400, "Введите название бота.")
				return nil
			}
		case "token":
			if !ok || trimmed == "" || telegram.UTF16Length(text) > 128 {
				web.Error(w, 400, "Укажите токен Telegram.")
				return nil
			}
		case "username":
			if !ok || text != "" && !username.MatchString(text) {
				web.Error(w, 400, "Укажите имя в Telegram латиницей, не короче 3 символов.")
				return nil
			}
		}
		changes[k] = trimmed
	}
	if state, ok := body["editorState"]; ok && !settings {
		m := web.Map(state)
		_, studio := m["studio"]
		start := false
		for _, item := range web.List(m["blocks"]) {
			if web.Map(item)["id"] == "start" {
				start = true
			}
		}
		if !start || web.List(m["connections"]) == nil {
			web.Error(w, 400, "Сценарий должен содержать стартовый блок и список связей.")
			return nil
		}
		if studio {
			web.Error(w, 400, "Некорректный формат сценария.")
			return nil
		}
		changes["editorState"] = state
		changes["updatedAt"] = time.Now().UTC()
	}
	return changes
}

func (s *service) create(w http.ResponseWriter, r *http.Request) {
	b := s.settings(w, r, true)
	if b == nil {
		return
	}
	release := s.claimToken(w, r, b["token"].(string))
	if release == nil {
		return
	}
	defer release()
	b["createdAt"] = b["updatedAt"]
	b["isActive"] = false
	b["__v"] = 0
	b["editorState"] = bson.M{"scale": 1, "pan": bson.M{"x": 0, "y": 0}, "connections": bson.A{},
		"blocks": bson.A{bson.M{"id": "start", "type": "start", "position": bson.M{"x": 2500, "y": 2500}, "message": "Начало диалога", "buttons": bson.A{}, "mediaFiles": nil}}}
	for i := range 5 {
		b["id"] = strconv.FormatInt(time.Now().UnixMilli()+int64(i), 10)
		_, err := s.bots.InsertOne(r.Context(), b)
		if mongo.IsDuplicateKeyError(err) {
			continue
		}
		if failed(w, err) {
			return
		}
		web.JSON(w, 200, bson.M{"id": b["id"], "name": b["name"], "isActive": false})
		return
	}
	web.Error(w, 409, "Конфликт ID")
}

func (s *service) update(w http.ResponseWriter, r *http.Request) {
	bot := s.find(w, r)
	if bot == nil {
		return
	}
	changes := s.settings(w, r, false)
	if changes == nil {
		return
	}
	id := r.PathValue("id")
	ctx := r.Context()
	filter := bson.M{"_id": bot["_id"]}
	update := bson.M{"$set": changes}
	_, scenario := changes["editorState"]
	if scenario {
		if bot["studioDraft"] != nil || web.Map(bot["editorState"])["studio"] != nil {
			web.Error(w, 409, "Сценарий этого бота редактируется в новом конструкторе.")
			return
		}
		filter["studioDraft"] = bson.M{"$exists": false}
		filter["editorState.studio"] = bson.M{"$exists": false}
		update["$inc"] = bson.M{"studioRevision": 1}
	}
	token, ok := changes["token"].(string)
	rotating := ok && token != bot["token"]
	if rotating {
		release := s.claimToken(w, r, token)
		if release == nil {
			return
		}
		defer release()
		if bot["isActive"] == true && s.runtime.Validate(ctx, token) != nil {
			web.Error(w, 400, "Telegram не подтвердил новый токен.")
			return
		}
	}
	result, err := s.bots.UpdateOne(ctx, filter, update)
	if failed(w, err) {
		return
	}
	if result.MatchedCount == 0 {
		web.Error(w, 409, "Конфигурация бота уже изменена. Обновите страницу.")
		return
	}
	apply := bot["isActive"] == true && (rotating || scenario)
	if apply {
		s.runtime.Stop(id)
		if s.start(ctx, id) != nil {
			web.JSON(w, 503, bson.M{"saved": true, "error": "Изменения сохранены. Бот пока не подтвердил запуск."})
			return
		}
	}
	web.JSON(w, 200, bson.M{"success": true, "applied": apply})
}

func (s *service) activation(w http.ResponseWriter, r *http.Request) {
	bot := s.find(w, r)
	if bot == nil {
		return
	}
	id := r.PathValue("id")
	on := strings.HasSuffix(r.Pattern, "/activate")
	if on {
		state := web.Map(bot["editorState"])
		if web.String(bot["token"]) == "" {
			web.Error(w, 400, "Для запуска бота нужен токен.")
			return
		}
		if web.List(state["blocks"]) == nil || web.List(state["connections"]) == nil {
			web.Error(w, 400, "Некорректный сценарий бота.")
			return
		}
		if s.runtime.Validate(r.Context(), web.String(bot["token"])) != nil {
			web.Error(w, 503, "Telegram недоступен или отключён.")
			return
		}
	}
	_, err := s.bots.UpdateOne(r.Context(), bson.M{"_id": bot["_id"]}, bson.M{"$set": bson.M{"isActive": on}})
	if failed(w, err) {
		return
	}
	if !on {
		s.runtime.Stop(id)
	} else if s.start(r.Context(), id) != nil {
		web.Error(w, 503, "Не удалось запустить бота.")
		return
	}
	web.JSON(w, 200, bson.M{"success": true})
}

func (s *service) processes(w http.ResponseWriter, r *http.Request) {
	rows := []bson.M{}
	for id, ok := range s.runtime.Active() {
		rows = append(rows, bson.M{"botId": id, "isRunning": ok, "killed": false, "exitCode": nil, "pid": os.Getpid()})
	}
	web.JSON(w, 200, bson.M{"success": true, "totalProcesses": len(rows), "processes": rows})
}

func (s *service) stopAll(w http.ResponseWriter, r *http.Request) {
	// Persist the desired state first. Include workers still starting, even
	// when they have not registered with Active yet.
	filter := bson.M{"isActive": true}
	cur, err := s.bots.Find(r.Context(), filter, options.Find().SetProjection(bson.M{"id": 1}))
	var bots []struct{ ID string }
	if failed(w, err) || failed(w, cur.All(r.Context(), &bots)) {
		return
	}
	if _, err = s.bots.UpdateMany(r.Context(), filter, bson.M{"$set": bson.M{"isActive": false}}); failed(w, err) {
		return
	}
	active := s.runtime.Active()
	for _, b := range bots {
		active[b.ID] = true
	}
	if len(active) == 0 {
		web.JSON(w, 200, bson.M{"success": true, "message": "Нет активных процессов для остановки", "stoppedCount": 0})
		return
	}
	for id := range active {
		s.runtime.Stop(id)
	}
	web.JSON(w, 200, bson.M{"success": true, "stoppedCount": len(active), "remainingProcesses": len(s.runtime.Active()), "message": "Остановлено " + strconv.Itoa(len(active)) + " ботов"})
}

func (s *service) stats(w http.ResponseWriter, r *http.Request) {
	result := bson.M{"timestamp": time.Now().UTC()}
	for k, name := range map[string]string{"bots": "bots", "users": "users", "quizzes": "quizstats"} {
		n, err := s.db.Collection(name).CountDocuments(r.Context(), bson.M{}, options.Count().SetHint("_id_"))
		if failed(w, err) {
			return
		}
		result[k] = bson.M{"total": n}
	}
	n, err := s.bots.CountDocuments(r.Context(), bson.M{"isActive": true})
	if failed(w, err) {
		return
	}
	b := web.Map(result["bots"])
	b["active"] = n
	b["running"] = len(s.runtime.Active())
	web.JSON(w, 200, result)
}

func (s *service) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()
	cur, err := s.bots.Find(ctx, bson.M{"isActive": true}, options.Find().SetProjection(bson.M{"id": 1}))
	var rows []bson.M
	if err == nil {
		err = cur.All(ctx, &rows)
	}
	missing := []string{}
	active := s.runtime.Active()
	for _, row := range rows {
		if id := web.String(row["id"]); !active[id] {
			missing = append(missing, id)
		}
	}
	status, code := "OK", 200
	db := bson.M{"name": s.db.Name(), "state": 1, "stateText": "connected"}
	if err != nil {
		db["state"] = 0
		db["stateText"] = "disconnected"
	}
	if len(missing) > 0 || err != nil {
		status, code = "DEGRADED", 503
	}
	web.JSON(w, code, bson.M{"status": status, "mongodb": db, "timestamp": time.Now().UTC(), "bots": bson.M{"desired": len(rows), "polling": len(rows) - len(missing), "unavailable": missing}})
}
