// Private migration service. Only the existing Node backend can request a
// claim. This process never polls for updates or sends Telegram messages.
package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"brandbot/internal/rewards"
	"brandbot/internal/telegram"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func main() {
	if err := run(); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}

func run() error {
	key := os.Getenv("GO_REWARDS_KEY")
	uri := os.Getenv("MONGO_URI")
	dbName := os.Getenv("GO_REWARDS_DB")
	port, err := strconv.ParseUint(os.Getenv("GO_REWARDS_PORT"), 10, 16)
	if len(key) < 32 || uri == "" || dbName == "" || err != nil {
		return errors.New("set MONGO_URI, GO_REWARDS_DB, GO_REWARDS_PORT and GO_REWARDS_KEY (at least 32 bytes)")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	client, err := mongo.Connect(options.Client().ApplyURI(uri).SetServerSelectionTimeout(5 * time.Second).SetTimeout(10 * time.Second))
	if err != nil {
		return errors.New("invalid MongoDB configuration")
	}
	defer client.Disconnect(context.Background())
	db := client.Database(dbName)
	store, err := rewards.Open(ctx, db)
	if err != nil {
		return errors.New("cannot verify reward indexes, check MongoDB and unique sparse allocationKey and identityKey indexes")
	}
	var member rewards.Membership = func(context.Context, string, string, int64) (string, error) { return "", telegram.ErrUnavailable }
	if os.Getenv("GO_REWARDS_TELEGRAM") == "enabled" {
		member = telegram.New(db).Membership
	}
	server := http.Server{Handler: handler(key, dbName, store, member), ReadTimeout: 5 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 30 * time.Second}
	listener, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return errors.New("cannot bind loopback port")
	}
	fmt.Println(listener.Addr())
	failed := make(chan error, 1)
	go func() { failed <- server.Serve(listener) }()
	select {
	case <-ctx.Done():
		drain, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return server.Shutdown(drain)
	case err := <-failed:
		return err
	}
}

type quizRequest struct {
	BotID  string `json:"botId"`
	QuizID string `json:"quizId"`
	UserID int64  `json:"userId"`
}

func decode(w http.ResponseWriter, r *http.Request, target any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024*1024))
	return d.Decode(target) == nil && d.Decode(new(any)) == io.EOF
}
func valid(bot string, user int64) bool { return bot != "" && user > 0 && user < 1<<53 }
func handler(key, dbName string, store *rewards.Store, member rewards.Membership) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /quiz", func(w http.ResponseWriter, r *http.Request) {
		var input quizRequest
		if !decode(w, r, &input) || !valid(input.BotID, input.UserID) || input.QuizID == "" {
			w.WriteHeader(400)
			return
		}
		claim, err := store.Quiz(r.Context(), input.BotID, input.QuizID, input.UserID)
		if err != nil {
			w.WriteHeader(503)
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"code": claim.Code})
	})
	mux.HandleFunc("POST /loyalty", func(w http.ResponseWriter, r *http.Request) {
		var input rewards.Check
		if !decode(w, r, &input) || !valid(input.BotID, input.User.ID) {
			w.WriteHeader(400)
			return
		}
		result, err := store.Check(r.Context(), input, member)
		if errors.Is(err, rewards.ErrPeriod) {
			w.WriteHeader(400)
			return
		}
		if err != nil {
			w.WriteHeader(503)
			return
		}
		json.NewEncoder(w).Encode(result)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+key)) != 1 {
			w.WriteHeader(401)
			return
		}
		if r.Header.Get("X-Rewards-DB") != dbName {
			w.WriteHeader(409)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
		defer cancel()
		w.Header().Set("Content-Type", "application/json")
		mux.ServeHTTP(w, r.WithContext(ctx))
	})
}
