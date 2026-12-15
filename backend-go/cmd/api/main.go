// Command api runs the standalone Brandbot server. No Node process or sidecar
// is required. External integrations are explicit so a copied database is safe.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"brandbot/internal/adminauth"
	"brandbot/internal/approver"
	"brandbot/internal/bots"
	"brandbot/internal/giveaways"
	"brandbot/internal/loyalty"
	"brandbot/internal/media"
	"brandbot/internal/metrics"
	"brandbot/internal/polling"
	"brandbot/internal/rewards"
	"brandbot/internal/schema"
	"brandbot/internal/studio"
	"brandbot/internal/telegram"
	"brandbot/internal/vouchers"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type config struct {
	secret, uploads, backups   string
	secure, telegram, approver bool
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

type application struct {
	mux        *http.ServeMux
	auth       *adminauth.Service
	loyalty    *loyalty.Service
	background []func()
}

func routes(ctx context.Context, db *mongo.Database, store *rewards.Store, c config) *application {
	mux := http.NewServeMux()
	auth := adminauth.New(db, c.secret, c.secure)
	auth.Register(mux)
	gateway := telegram.NewGateway(c.telegram, c.uploads)
	runtime := polling.New(ctx, db, gateway, store)
	jobs := loyalty.Register(ctx, mux, db, gateway, store)
	runtime.Loyalty = jobs.Info
	runtime.Sweep = jobs.Sweep
	bots.Register(mux, db, runtime, c.backups)
	media.Register(mux, c.uploads)
	refs := approver.Register(mux, db, c.secret, c.approver)
	studio.Register(mux, db, c.uploads, runtime.Reload, refs.Prepare)
	vouchers.Register(mux, db, jobs.Start)
	giveaways.Register(mux, db, c.uploads, gateway)
	refresh := metrics.Register(mux, db)
	return &application{mux: mux, auth: auth, loyalty: jobs, background: []func(){runtime.Run, func() { refs.Run(ctx) }, func() { refresh(ctx) }}}
}
func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	uri := os.Getenv("MONGO_URI")
	parsed, err := url.Parse(uri)
	if err != nil || parsed.Path == "" || parsed.Path == "/" {
		return errors.New("MONGO_URI must contain a database name")
	}
	c := config{secret: os.Getenv("AUTH_SESSION_SECRET"), uploads: env("UPLOADS_DIR", "uploads"), backups: env("BACKUPS_DIR", "backups"),
		secure: os.Getenv("NODE_ENV") == "production", telegram: os.Getenv("BRANDBOT_TELEGRAM") == "enabled", approver: os.Getenv("BRANDBOT_APPROVER") == "enabled"}
	if len(c.secret) < 32 {
		return errors.New("AUTH_SESSION_SECRET must have at least 32 characters")
	}
	if secure, ok := os.LookupEnv("AUTH_COOKIE_SECURE"); ok {
		if secure != "true" && secure != "false" {
			return errors.New("invalid AUTH_COOKIE_SECURE")
		}
		c.secure = secure == "true"
	}
	if c.uploads, err = filepath.Abs(c.uploads); err != nil {
		return err
	}
	client, err := mongo.Connect(options.Client().ApplyURI(uri).SetServerSelectionTimeout(5 * time.Second).SetTimeout(60 * time.Second))
	if err != nil {
		return errors.New("invalid MongoDB configuration")
	}
	defer client.Disconnect(context.Background())
	db := client.Database(strings.TrimPrefix(parsed.Path, "/"))
	listener, err := net.Listen("tcp", net.JoinHostPort(env("HOST", "127.0.0.1"), env("PORT", "3001")))
	if err != nil {
		return errors.New("cannot bind API port")
	}
	defer listener.Close()
	if err = os.MkdirAll(c.uploads, 0750); err != nil {
		return err
	}
	if err = schema.Ensure(ctx, db); err != nil {
		return err
	}
	store, err := rewards.Open(ctx, db)
	if err != nil {
		return errors.New("reward index check failed")
	}
	app := routes(ctx, db, store, c)
	if err = app.auth.EnsureIndexes(ctx); err != nil {
		return errors.New("cannot initialize admin configuration or indexes")
	}
	if err = app.loyalty.Recover(ctx); err != nil {
		return errors.New("cannot recover loyalty jobs")
	}
	server := http.Server{Handler: app.auth.Middleware(app.mux), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 2 * time.Minute, WriteTimeout: 6 * time.Minute, IdleTimeout: 60 * time.Second}
	var bg sync.WaitGroup
	for _, task := range app.background {
		bg.Go(task)
	}
	failures := make(chan error, 1)
	go func() { failures <- server.Serve(listener) }()
	fmt.Println(listener.Addr())
	select {
	case <-ctx.Done():
	case err = <-failures:
		stop()
	}
	drain, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if shutdown := server.Shutdown(drain); shutdown != nil {
		return shutdown
	}
	bg.Wait()
	app.loyalty.Wait()
	return err
}
func main() {
	if len(os.Args) == 2 && os.Args[1] == "warm-previews" {
		if err := media.WarmPreviews(env("UPLOADS_DIR", "uploads")); err != nil {
			log.Fatal(err)
		}
		return
	}
	if err := run(); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}
