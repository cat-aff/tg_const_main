package work

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func queueFixture(t *testing.T) (*Queue, *mongo.Database) {
	t.Helper()
	if os.Getenv("API_DISPOSABLE_MONGO") != "1" {
		t.Skip("requires disposable local MongoDB")
	}
	client, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:27017/?directConnection=true").SetTimeout(5 * time.Second))
	if err != nil {
		t.Fatal(err)
	}
	db := client.Database("work_test_" + bson.NewObjectID().Hex())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := db.Drop(ctx); err != nil {
			t.Error(err)
		}
		_ = client.Disconnect(ctx)
	})
	q := New(db)
	if err := q.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	return q, db
}

func await[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(12 * time.Second):
		t.Fatal("worker did not make progress")
		var empty T
		return empty
	}
}

func checkTask(t *testing.T, q *Queue, id bson.ObjectID, check M) {
	t.Helper()
	check["_id"] = id
	if err := q.jobs.FindOne(t.Context(), check).Err(); err != nil {
		t.Fatal(check, err)
	}
}

func readyNow(t *testing.T, q *Queue, id bson.ObjectID) {
	t.Helper()
	active := M{"_id": id, "pending": true}
	result, err := q.jobs.UpdateOne(t.Context(), active, M{"$set": M{"available": time.Now().Add(-time.Minute)}})
	if err != nil || result.MatchedCount != 1 {
		t.Fatal("job is not pending", err)
	}
}

func TestQueueLeaseFencesStaleResult(t *testing.T) {
	q, db := queueFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	next := New(db)
	id, err := q.Submit(ctx, "preview", M{"file": "a"})
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- q.execute(ctx, "preview", func(run context.Context, data M) (M, error) {
			close(entered)
			select {
			case <-release:
				return M{"version": "stale"}, nil
			case <-run.Done():
				return nil, run.Err()
			}
		})
	}()
	await(t, entered)
	render := func(context.Context, M) (M, error) { return M{"version": "fresh"}, nil }
	if err := next.execute(ctx, "preview", render); !errors.Is(err, mongo.ErrNoDocuments) {
		t.Fatal("two live owners", err)
	}
	// Simulate a stopped process outliving its heartbeat.
	readyNow(t, q, id)
	if err := next.execute(ctx, "preview", render); err != nil {
		t.Fatal(err)
	}
	close(release)
	_ = await(t, done)
	checkTask(t, q, id, M{"status": "done", "result.version": "fresh", "attempts": 2, "lease": M{"$exists": false}, "payload": M{"$exists": false}})
	if err := next.execute(ctx, "preview", render); !errors.Is(err, mongo.ErrNoDocuments) {
		t.Fatal("completed job replayed", err)
	}
}

func TestQueueResumeAndRetryLimit(t *testing.T) {
	q, db := queueFixture(t)
	ctx := t.Context()
	id, err := q.Submit(ctx, "excel", M{"marker": "resume"})
	if err != nil {
		t.Fatal(err)
	}
	worker, cancel := context.WithCancel(ctx)
	defer cancel()
	entered := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- q.execute(worker, "excel", func(run context.Context, payload M) (M, error) {
			close(entered)
			<-run.Done()
			return nil, run.Err()
		})
	}()
	await(t, entered)
	cancel()
	if err := await(t, done); err != nil {
		t.Fatal(err)
	}
	checkTask(t, q, id, M{"status": "queued", "payload.marker": "resume", "lease": M{"$exists": false}})
	readyNow(t, q, id)
	next := New(db)
	if err := next.execute(ctx, "excel", func(_ context.Context, payload M) (M, error) { return payload, nil }); err != nil {
		t.Fatal(err)
	}
	checkTask(t, q, id, M{"status": "done", "pending": false, "result.marker": "resume"})
	bad, err := next.Submit(ctx, "video", M{"marker": "bad"})
	if err != nil {
		t.Fatal(err)
	}
	fail := func(context.Context, M) (M, error) { return nil, errors.New("render failed") }
	for attempt := 1; attempt <= 3; attempt++ {
		readyNow(t, next, bad)
		if err := next.execute(ctx, "video", fail); err != nil {
			t.Fatal(err)
		}
		if attempt < 3 {
			checkTask(t, next, bad, M{"pending": true, "status": "queued", "attempts": attempt})
		}
	}
	checkTask(t, next, bad, M{"pending": false, "status": "failed", "attempts": 3, "payload": M{"$exists": false}})
	if err := next.execute(ctx, "video", fail); !errors.Is(err, mongo.ErrNoDocuments) {
		t.Fatal("retry persisted after terminal error", err)
	}
}

func TestQueueSlowJobCannotBlockAnotherKind(t *testing.T) {
	q, _ := queueFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	entered := make(chan struct{})
	q.Register("video", func(run context.Context, _ M) (M, error) { close(entered); <-run.Done(); return nil, run.Err() })
	q.Register("preview", func(_ context.Context, data M) (M, error) { return data, nil })
	if _, err := q.Submit(ctx, "video", M{}); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); q.Run(ctx) }()
	await(t, entered)
	req, stop := context.WithTimeout(ctx, 4*time.Second)
	defer stop()
	result, err := q.Do(req, "preview", M{"image": "present"})
	cancel()
	await(t, done)
	if err != nil || result["image"] != "present" {
		t.Fatal(result, err)
	}
}
