// Package vouchers manages the shared quiz/trivia stock and per-period
// loyalty stock. All writes recheck issuance history in the Mongo filter.
package vouchers

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"sync"
	"time"

	"brandbot/internal/periods"
	"brandbot/internal/studio"
	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type doc = bson.M
type service struct {
	views    *sync.Map
	db       *mongo.Database
	startJob func(context.Context, string, string) (doc, error)
}
type failure struct {
	status  int
	message string
}

func (f failure) Error() string { return f.message }
func Register(mux *http.ServeMux, db *mongo.Database, startJob ...func(context.Context, string, string) (doc, error)) {
	s := service{db: db, views: &sync.Map{}}
	if len(startJob) > 0 {
		s.startJob = startJob[0]
	}
	const root = "/api/studio/vouchers/{botId}"
	const stock = root + "/{kind}/{scope}"
	mux.HandleFunc("GET "+root, s.route(s.overview))
	mux.HandleFunc("GET "+stock, s.route(s.scoped(s.page)))
	mux.HandleFunc("POST "+stock, s.route(s.scoped(s.refill)))
	mux.HandleFunc("DELETE "+stock, s.route(s.scoped(s.remove)))
	mux.HandleFunc("GET "+stock+"/export", s.export)
	mux.HandleFunc("GET "+stock+"/imports", s.route(s.scoped(s.imports)))
	mux.HandleFunc("PUT "+stock+"/threshold", s.route(s.scoped(s.threshold)))
	mux.HandleFunc("POST /api/studio/voucher-search", s.route(s.search))
	mux.HandleFunc("GET /api/quiz-promocodes/{quizId}", s.route(s.quiz))
	mux.HandleFunc("DELETE /api/quiz-promocodes/{quizId}", s.route(s.quiz))
	mux.HandleFunc("POST /api/upload-promocodes", s.route(s.upload))
	mux.HandleFunc("GET /api/available-promocodes/{botId}", s.route(s.available))
	const loyalty = "/api/loyalty-promocodes/{botId}/{period}"
	mux.HandleFunc("GET "+loyalty, s.route(s.loyalty))
	mux.HandleFunc("POST "+loyalty, s.route(s.upload))
	mux.HandleFunc("DELETE "+loyalty, s.route(s.loyalty))
	mux.HandleFunc("GET /api/diagnose-duplicate-promocodes/{botId}", s.route(s.diagnose))
	mux.HandleFunc("POST /api/cleanup-duplicate-promocodes/{botId}", s.route(s.cleanup))
	mux.HandleFunc("POST /api/cleanup-duplicate-promocodes-all", s.route(s.cleanupAll))
}

type endpoint func(*http.Request) (any, error)

func (s service) route(fn endpoint) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data, err := fn(r)
		// A transfer may change several bots. Detach any in-flight reads too.
		if r.Method != http.MethodGet && r.URL.Path != "/api/studio/voucher-search" {
			s.views.Clear()
		}
		if err != nil {
			respondError(w, err)
			return
		}
		web.JSON(w, 200, data)
	}
}
func respondError(w http.ResponseWriter, err error) {
	var f failure
	if errors.As(err, &f) {
		web.Error(w, f.status, f.message)
		return
	}
	status := 503
	if mongo.IsTimeout(err) || errors.Is(err, context.DeadlineExceeded) {
		status = 504
	}
	web.Error(w, status, "Не удалось загрузить ваучеры.")
}

var identifier = regexp.MustCompile("^[A-Za-z0-9_.-]{1,128}$")

const quizCollection = "promocodes"
const loyaltyCollection = "loyaltypromocodes"

type pool struct {
	collection  *mongo.Collection
	filter      doc
	interactive bool
}

func (s service) quizPool(bot, quiz string) pool {
	return pool{s.db.Collection(quizCollection), doc{"botId": bot, "quizId": quiz}, true}
}
func (s service) loyaltyPool(bot, period string) pool {
	return pool{s.db.Collection(loyaltyCollection), doc{"botId": bot, "period": period}, false}
}

func (s service) findBot(ctx context.Context, key string, details bool) (doc, error) {
	missing := failure{404, "Бот не найден."}
	if !identifier.MatchString(key) {
		return nil, missing
	}
	projection := doc{"_id": 1}
	if details {
		projection = doc{"editorState.studio.blocks.id": 1, "editorState.studio.blocks.type": 1, "editorState.blocks.id": 1, "editorState.blocks.type": 1, "studioDraft.blocks.id": 1, "studioDraft.blocks.type": 1, "studioDraft.archivedCampaigns": 1}
	}
	var row doc
	err := s.db.Collection("bots").FindOne(ctx, doc{"id": key}, options.FindOne().SetProjection(projection)).Decode(&row)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, missing
	}
	return row, err
}
func (s service) config(ctx context.Context, bot string) (doc, error) {
	var config doc
	err := s.db.Collection("loyaltyconfigs").FindOne(ctx, doc{"botId": bot}, options.FindOne().SetProjection(doc{"isEnabled": 1, "messages": 1, "periodSettings": 1})).Decode(&config)
	if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return nil, err
	}
	rewards := periods.All(config)
	for _, item := range rewards {
		delete(web.Map(item), "id")
	}
	return doc{"enabled": config["isEnabled"] == true, "rewards": rewards}, nil
}
func (s service) pool(r *http.Request) (pool, error) {
	bot, kind, key := r.PathValue("botId"), r.PathValue("kind"), r.PathValue("scope")
	if !identifier.MatchString(key) || kind != "quiz" && kind != "trivia" && kind != "loyalty" {
		return pool{}, failure{400, "Некорректный запас ваучеров."}
	}
	row, err := s.findBot(r.Context(), bot, kind != "loyalty")
	if err != nil {
		return pool{}, err
	}
	if kind == "loyalty" {
		cfg, err := s.config(r.Context(), bot)
		if err != nil {
			return pool{}, err
		}
		if web.Map(cfg["rewards"])[key] != nil {
			return s.loyaltyPool(bot, key), nil
		}
	} else if studio.InteractiveBlock(row, key)["type"] == kind {
		return s.quizPool(bot, key), nil
	}
	return pool{}, failure{404, "Запас ваучеров не найден."}
}
func (s service) scoped(fn func(*http.Request, pool) (any, error)) endpoint {
	return func(r *http.Request) (any, error) {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		p, err := s.pool(r.WithContext(ctx))
		if err != nil {
			return nil, err
		}
		// A bulk refill can exceed the five-second read timeout.
		if r.Method != http.MethodPost {
			r = r.WithContext(ctx)
		}
		return fn(r, p)
	}
}
