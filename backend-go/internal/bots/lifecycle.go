package bots

import (
	"context"
	"errors"
	"net/http"
	"time"

	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func (s *service) exclusive(handle http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		handle(w, r)
	}
}

// Serialize writes to one bot or token without blocking unrelated bots
// while Telegram confirms polling. The API owns a single polling process.
func (s *service) acquire(ctx context.Context, key string) func() {
	done := make(chan struct{})
	for ctx.Err() == nil {
		existing, loaded := s.operations.LoadOrStore(key, done)
		if !loaded {
			return func() { s.operations.Delete(key); close(done) }
		}
		select {
		case <-ctx.Done():
			return nil
		case <-existing.(chan struct{}):
		}
	}
	return nil
}

func (s *service) claimToken(w http.ResponseWriter, r *http.Request, token string) func() {
	release := s.acquire(r.Context(), "token:"+token)
	if release == nil {
		return nil
	}
	filter := bson.M{"token": token}
	if id := r.PathValue("id"); id != "" {
		filter["id"] = bson.M{"$ne": id}
	}
	err := s.bots.FindOne(r.Context(), filter, options.FindOne().SetProjection(bson.M{"_id": 1})).Err()
	if errors.Is(err, mongo.ErrNoDocuments) {
		return release
	}
	release()
	if !failed(w, err) {
		web.Error(w, 409, "Цей токен уже використовується іншим ботом.")
	}
	return nil
}

// Start only schedules a worker. An accepted token does not imply that
// Telegram has accepted its first getUpdates request.
func (s *service) start(ctx context.Context, id string) error {
	if err := s.runtime.Start(ctx, id); err != nil {
		return err
	}
	ready, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		if s.runtime.Active()[id] {
			return nil
		}
		select {
		case <-ready.Done():
			return ready.Err()
		case <-tick.C:
		}
	}
}
