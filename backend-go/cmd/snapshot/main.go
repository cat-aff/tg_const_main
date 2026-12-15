// Command snapshot streams sanitized data or builder previews to the ops pull scripts.
package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
)

const sourceDB = "tg_const_main"

func main() {
	if len(os.Args) != 2 || (os.Args[1] != "export" && os.Args[1] != "thumbnails") {
		fmt.Fprintln(os.Stderr, "Usage: snapshot export | thumbnails")
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var err error
	if os.Args[1] == "export" {
		err = export(ctx, os.Getenv("MONGO_URI"))
	} else {
		dir := os.Getenv("UPLOADS_DIR")
		if dir == "" {
			dir = "uploads"
		}
		err = thumbnails(ctx, dir, os.Stdin, os.Stdout)
	}
	if err != nil {
		// The driver can include credentials, source records or URIs in errors.
		fmt.Fprintf(os.Stderr, "Snapshot %s failed (%T)\n", os.Args[1], err)
		os.Exit(1)
	}
}

func export(ctx context.Context, uri string) error {
	parsed, err := url.Parse(uri)
	if err != nil || parsed.Path != "/"+sourceDB {
		return errors.New("unexpected source database")
	}
	client, err := mongo.Connect(options.Client().ApplyURI(uri).SetReadPreference(readpref.Primary()).
		SetMaxPoolSize(1).SetServerSelectionTimeout(5 * time.Second).SetTimeout(15 * time.Second))
	if err != nil {
		return err
	}
	defer client.Disconnect(context.Background())
	return exportRecords(ctx, client.Database(sourceDB), os.Stdout)
}
