// Private migration service for the existing Node backend.
// This process never polls for updates or sends Telegram messages.
package main

import (
	"context"
	"errors"
	"fmt"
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
	server := http.Server{Handler: handler(key, db, store, member), ReadTimeout: 5 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 30 * time.Second}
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
