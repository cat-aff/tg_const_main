package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"time"

	"brandbot/internal/keyboard"
	"brandbot/internal/reports"
	"brandbot/internal/rewards"
	"brandbot/internal/scenario"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

var errInput = errors.New("invalid request")

// The existing API still owns user authentication, authorization and CSRF.
// All private operations share one authenticated, database-scoped listener.
func handler(key string, db *mongo.Database, store *rewards.Store, member rewards.Membership) http.Handler {
	mux := http.NewServeMux()
	registerRewards(mux, store, member)
	registerReports(mux, reports.New(db))
	registerTelegram(mux)
	if os.Getenv("GO_SCENARIO_SESSIONS") == "enabled" {
		post(mux, "/scenario/advance", 64<<10, scenario.NewSessions(db).Advance)
	}
	post(mux, "/scenario/replay", 8<<20, func(_ context.Context, input scenario.Request) (scenario.Result, error) {
		return scenario.Replay(input)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+key)) != 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get("X-Rewards-DB") != db.Name() {
			w.WriteHeader(http.StatusConflict)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
		defer cancel()
		mux.ServeHTTP(w, r.WithContext(ctx))
	})
}

func post[Input, Output any](mux *http.ServeMux, path string, limit int64, run func(context.Context, Input) (Output, error)) {
	mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
		var input Input
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
		if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		data, err := run(r.Context(), input)
		switch {
		case errors.Is(err, scenario.ErrConflict):
			w.WriteHeader(http.StatusConflict)
		case errors.Is(err, scenario.ErrInvalid), errors.Is(err, keyboard.ErrInvalid),
			errors.Is(err, errInput), errors.Is(err, rewards.ErrPeriod), errors.Is(err, reports.ErrInvalidPeriod):
			w.WriteHeader(http.StatusBadRequest)
		case mongo.IsTimeout(err), errors.Is(err, context.DeadlineExceeded):
			w.WriteHeader(http.StatusGatewayTimeout)
		case err != nil:
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(data)
		}
	})
}

type quizRequest struct {
	BotID  string `json:"botId"`
	QuizID string `json:"quizId"`
	UserID int64  `json:"userId"`
}

type sweepRequest struct {
	BotID     string `json:"botId"`
	BatchSize int    `json:"batchSize"`
}

func valid(bot string, user int64) bool { return bot != "" && user > 0 && user < 1<<53 }

func registerRewards(mux *http.ServeMux, store *rewards.Store, member rewards.Membership) {
	scheduler := rewards.NewScheduler(store, member)
	post(mux, "/quiz", 1<<20, func(ctx context.Context, input quizRequest) (map[string]string, error) {
		if !valid(input.BotID, input.UserID) || input.QuizID == "" {
			return nil, errInput
		}
		claim, err := store.Quiz(ctx, input.BotID, input.QuizID, input.UserID)
		return map[string]string{"code": claim.Code}, err
	})
	post(mux, "/loyalty", 1<<20, func(ctx context.Context, input rewards.Check) (rewards.Result, error) {
		if !valid(input.BotID, input.User.ID) {
			return rewards.Result{}, errInput
		}
		return store.Check(ctx, input, member)
	})
	post(mux, "/loyalty/sweep", 4096, func(ctx context.Context, input sweepRequest) (rewards.SweepProgress, error) {
		if input.BotID == "" || input.BatchSize < 1 || input.BatchSize > 50 {
			return rewards.SweepProgress{}, errInput
		}
		return scheduler.RunBatch(ctx, input.BotID, input.BatchSize)
	})
}

type periodRequest struct {
	Start string `json:"start"`
	End   string `json:"end"`
	Bot   string `json:"bot"`
}

func registerReports(mux *http.ServeMux, service *reports.Service) {
	post(mux, "/reports/summary", 4096, func(ctx context.Context, input periodRequest) (reports.Report, error) {
		return service.Summary(ctx, input.Start, input.End, input.Bot)
	})
	post(mux, "/reports/overview", 4096, func(ctx context.Context, input periodRequest) (map[string]reports.Report, error) {
		if input.Start != "" || input.Bot != "" {
			return nil, errInput
		}
		return service.Overview(ctx, input.End)
	})
}
