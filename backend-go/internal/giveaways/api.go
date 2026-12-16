// Package giveaways handles participant imports, drawing and channel publication.
package giveaways

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"brandbot/internal/telegram"
	"brandbot/internal/web"
	"brandbot/internal/work"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type doc = bson.M

type service struct {
	db      *mongo.Database
	uploads string
	gateway *telegram.Gateway
	busy    sync.Map
	render  func(context.Context, string, *giveaway) (string, error)
}
type problem struct {
	code    int
	message string
}

func (p problem) Error() string { return p.message }

var (
	missing        = problem{404, "Розыгрыш не найден."}
	busy           = problem{409, "Розыгрыш уже публикуется."}
	sent           = problem{409, "Результаты розыгрыша уже отправлены."}
	invalid        = problem{400, "Некорректные данные розыгрыша."}
	invalidWinners = problem{400, "Укажите название и заполните все призовые места, чтобы создать видео или опубликовать результаты."}
)

type action func(*http.Request, *giveaway) (doc, error)

func Register(mux *http.ServeMux, db *mongo.Database, uploadsDir string, gateway *telegram.Gateway) {
	RegisterWithQueue(mux, db, uploadsDir, gateway, nil)
}

func RegisterWithQueue(mux *http.ServeMux, db *mongo.Database, uploadsDir string, gateway *telegram.Gateway, q *work.Queue) {
	s := &service{db: db, uploads: uploadsDir, gateway: gateway, render: renderVideo}
	if q != nil {
		// A job may render the already committed draw, never send to Telegram.
		q.Register("video", func(ctx context.Context, filter doc) (doc, error) {
			var g giveaway
			if err := db.Collection("giveaways").FindOne(ctx, filter).Decode(&g); err != nil {
				return nil, err
			}
			path, err := renderVideo(ctx, uploadsDir, &g)
			return doc{"file": path}, err
		})
		s.render = func(ctx context.Context, dir string, g *giveaway) (string, error) {
			filter := g.filter()
			filter["updatedAt"] = g.UpdatedAt
			result, err := q.Do(ctx, "video", filter)
			return web.String(result["file"]), err
		}
	}
	s.routes(mux)
}

func (s *service) routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/giveaways/{botId}", s.handle(s.list))
	mux.HandleFunc("POST /api/giveaways/{botId}", s.handle(s.create))
	mux.HandleFunc("GET /api/giveaways/{botId}/{giveawayId}", s.handle(s.get))
	mux.HandleFunc("PUT /api/giveaways/{botId}/{giveawayId}", s.handle(s.update))
	mux.HandleFunc("DELETE /api/giveaways/{botId}/{giveawayId}", s.handle(s.remove))
	mux.HandleFunc("POST /api/giveaways/{botId}/{giveawayId}/upload", s.handle(s.importCSV))
	mux.HandleFunc("POST /api/giveaways/{botId}/{giveawayId}/participants/audience", s.handle(s.addAudience))
	mux.HandleFunc("PATCH /api/giveaways/{botId}/{giveawayId}/participants/{userId}", s.handle(s.editParticipant))
	mux.HandleFunc("POST /api/giveaways/{botId}/{giveawayId}/upload-background", s.handle(s.uploadImage))
	mux.HandleFunc("POST /api/giveaways/{botId}/{giveawayId}/prize/{prizeIndex}/upload-image", s.handle(s.uploadImage))
	mux.HandleFunc("POST /api/giveaways/{botId}/{giveawayId}/random-winners", s.handle(s.draw))
	mux.HandleFunc("POST /api/giveaways/{botId}/{giveawayId}/publish", s.handle(s.publish))
}

func (s *service) handle(fn action) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		g := &giveaway{BotID: r.PathValue("botId")}
		if key := r.PathValue("giveawayId"); key != "" {
			id, err := bson.ObjectIDFromHex(key)
			if err != nil {
				web.Error(w, 404, missing.message)
				return
			}
			g.ID = id
			if r.Method != "GET" && r.Method != "HEAD" {
				if _, exists := s.busy.LoadOrStore(id, true); exists {
					web.Error(w, busy.code, busy.message)
					return
				}
				defer s.busy.Delete(id)
				r.Body = http.MaxBytesReader(w, r.Body, 12<<20)
			}
			if r.Method != "DELETE" {
				err = s.db.Collection("giveaways").FindOne(r.Context(), g.filter()).Decode(g)
				if errors.Is(err, mongo.ErrNoDocuments) {
					web.Error(w, 404, missing.message)
					return
				}
				if err != nil {
					web.Error(w, 503, "Не удалось загрузить розыгрыш.")
					return
				}
				g.normalize()
			}
		}
		response, err := fn(r, g)
		if err != nil {
			var failure problem
			if errors.As(err, &failure) {
				web.Error(w, failure.code, failure.message)
			} else {
				web.Error(w, 503, "Не удалось обновить розыгрыш.")
			}
			return
		}
		response["success"] = true
		web.JSON(w, 200, response)
	}
}
func (s *service) list(r *http.Request, g *giveaway) (doc, error) {
	opts := options.Find().SetSort(doc{"createdAt": -1})
	if r.URL.Query().Get("summary") == "1" {
		opts.SetProjection(doc{"botId": 1, "name": 1, "status": 1, "createdAt": 1, "updatedAt": 1, "description": 1})
	}
	cursor, err := s.db.Collection("giveaways").Find(r.Context(), doc{"botId": g.BotID}, opts)
	if err != nil {
		return nil, err
	}
	rows := []doc{}
	if err = cursor.All(r.Context(), &rows); err != nil {
		return nil, err
	}
	return doc{"giveaways": rows}, nil
}

func (s *service) get(_ *http.Request, g *giveaway) (doc, error) { return doc{"giveaway": g}, nil }
func (s *service) remove(r *http.Request, g *giveaway) (doc, error) {
	filter := g.filter()
	filter["status"] = "draft"
	filter["publicationResults.success"] = doc{"$ne": true}
	result, err := s.db.Collection("giveaways").DeleteOne(r.Context(), filter)
	if err != nil {
		return nil, err
	}
	if result.DeletedCount == 0 {
		return nil, problem{409, "Можно удалять только черновики розыгрышей."}
	}
	return doc{}, nil
}

func (s *service) create(r *http.Request, g *giveaway) (doc, error) {
	data, err := web.Read(r)
	if err != nil {
		return nil, invalid
	}
	err = s.db.Collection("bots").FindOne(r.Context(), doc{"id": g.BotID}, options.FindOne().SetProjection(doc{"_id": 1})).Err()
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, problem{404, "Бот не найден."}
	}
	if err != nil {
		return nil, err
	}
	g.Name = "Розыгрыш"
	g.Status = "draft"
	g.ID = bson.NewObjectID()
	g.CreatedAt = time.Now().UTC()
	g.UpdatedAt = g.CreatedAt
	if err = g.apply(data); err != nil {
		return nil, err
	}
	if g.Name == "" {
		g.Name = "Розыгрыш"
	}
	if len(g.Prizes) == 0 {
		g.Prizes = []prize{{ID: bson.NewObjectID(), Start: 1, End: 1, Name: "Приз 1"}}
	}
	g.normalize()
	if _, err = s.db.Collection("giveaways").InsertOne(r.Context(), g); err != nil {
		return nil, err
	}
	return doc{"giveaway": g}, nil
}

func (s *service) update(r *http.Request, g *giveaway) (doc, error) {
	data, err := web.Read(r)
	if err != nil {
		return nil, invalid
	}
	if g.Status == "completed" {
		return nil, sent
	}
	if g.delivered() {
		for _, field := range []string{"name", "prizes", "description", "colorPalette", "clearBackground"} {
			if _, exists := data[field]; exists {
				return nil, sent
			}
		}
	}
	if err = g.apply(data); err != nil {
		return nil, err
	}
	return s.save(r.Context(), g)
}

func (s *service) save(ctx context.Context, g *giveaway) (doc, error) {
	// All mutations share a per-giveaway lock. A timestamp guard catches
	// concurrent admin edits from another process.
	filter := g.filter()
	if !g.UpdatedAt.IsZero() {
		filter["updatedAt"] = g.UpdatedAt
	}
	g.UpdatedAt = time.Now().UTC().Truncate(time.Millisecond)
	result, err := s.db.Collection("giveaways").UpdateOne(ctx, filter, doc{"$set": doc{
		"name": g.Name, "description": g.Description, "updatedAt": g.UpdatedAt, "status": g.Status,
		"prizes": g.Prizes, "participants": g.Participants, "colorPalette": g.Palette, "backgroundImage": g.Background,
		"publicationResults": g.Results, "selectedChannels": g.Channels,
	}})
	if err != nil {
		return nil, err
	}
	if result.MatchedCount != 1 {
		return nil, busy
	}
	return doc{"giveaway": g}, nil
}
