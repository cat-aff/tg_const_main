package main

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

var collectionName = regexp.MustCompile("^[a-z][a-z0-9_]+$")

func collections(ctx context.Context, db *mongo.Database) ([]string, error) {
	list, err := db.ListCollectionNames(ctx, bson.M{"type": "collection"})
	if err != nil {
		return nil, err
	}
	sizes := make(map[string]int64)
	var names []string
	for _, name := range list {
		switch name {
		case "admin_sessions", "sessions", "go_scenario_sessions", "bot_dialogs", "integrationSettings":
			continue
		}
		if strings.HasPrefix(name, "system.") {
			continue
		}
		if name != "studioReferralUrls" && !collectionName.MatchString(name) {
			return nil, errors.New("unexpected collection")
		}
		sizes[name], err = db.Collection(name).EstimatedDocumentCount(ctx)
		if err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool { return sizes[names[i]] < sizes[names[j]] })
	return names, nil
}

func exportRecords(ctx context.Context, db *mongo.Database, output io.Writer) error {
	filter, err := loadFilter(ctx, db.Collection("bots"))
	if err != nil {
		return err
	}
	names, err := collections(ctx, db)
	if err != nil {
		return err
	}
	stream, err := gzip.NewWriterLevel(output, gzip.BestSpeed)
	if err != nil {
		return err
	}
	write := func(record bson.M) error {
		line, err := bson.MarshalExtJSON(record, true, false)
		if err != nil {
			return err
		}
		if _, err = stream.Write(append(line, '\n')); err != nil {
			return err
		}
		return nil
	}
	if err = write(bson.M{"source": sourceDB, "format": 1, "exportedAt": time.Now()}); err != nil {
		return err
	}
	counts := bson.M{}
	for _, name := range names {
		count, err := exportCollection(ctx, db.Collection(name), filter, write)
		if err != nil {
			return err
		}
		counts[name] = count
		fmt.Fprintln(os.Stderr, "Exported", name, count)
	}
	if err = write(bson.M{"complete": true, "counts": counts}); err != nil {
		return err
	}
	return stream.Close()
}

func exportCollection(ctx context.Context, collection *mongo.Collection, filter *sanitizer, write func(bson.M) error) (int, error) {
	name := collection.Name()
	idx, err := collection.Indexes().List(ctx)
	if err != nil {
		return 0, err
	}
	indexes := bson.A{}
	if err = idx.All(ctx, &indexes); err != nil {
		return 0, err
	}
	// Keep index key names (including "token") and compound key order.
	filter.clean(indexes, false)
	if err = write(bson.M{"collection": name, "indexes": indexes}); err != nil {
		return 0, err
	}
	cursor, err := collection.Find(ctx, bson.M{}, options.Find().SetBatchSize(1000))
	if err != nil {
		return 0, err
	}
	defer cursor.Close(ctx)
	count := 0
	for cursor.Next(ctx) {
		doc, err := filter.document(name, cursor.Current)
		if err != nil {
			return 0, err
		}
		if err = write(bson.M{"document": doc}); err != nil {
			return 0, err
		}
		count++
	}
	return count, cursor.Err()
}
