package work

import (
	"context"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestLeaderExclusionAndHandoff(t *testing.T) {
	_, db := queueFixture(t)
	leases := db.Collection("operationState")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// Simulate a crashed worker with an expired lease.
	if _, err := leases.InsertOne(ctx, M{"_id": "worker", "owner": bson.NewObjectID(), "until": time.Now().Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	stopped := make(chan error, 1)
	go func() {
		stopped <- Lead(ctx, db, func(run context.Context) {
			close(start)
			<-run.Done()
		})
	}()
	await(t, start)
	contender, stop := context.WithTimeout(ctx, 500*time.Millisecond)
	defer stop()
	entered := false
	if err := Lead(contender, db, func(context.Context) { entered = true }); err != nil || entered {
		t.Fatal("second leader entered", err)
	}
	cancel()
	if err := await(t, stopped); err != nil {
		t.Fatal(err)
	}
	if n, err := leases.CountDocuments(t.Context(), M{"_id": "worker"}); err != nil || n != 0 {
		t.Fatal("lease retained on shutdown", n, err)
	}
	next, finish := context.WithTimeout(t.Context(), 3*time.Second)
	defer finish()
	if err := Lead(next, db, func(context.Context) { entered = true; finish() }); err != nil || !entered {
		t.Fatal("replacement never started", err)
	}
}

func TestLeaderLeaseLossPreservesSuccessor(t *testing.T) {
	_, db := queueFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan struct{})
	stopped := make(chan error, 1)
	go func() { stopped <- Lead(ctx, db, func(child context.Context) { close(started); <-child.Done() }) }()
	await(t, started)
	leases := db.Collection("operationState")
	replacement := bson.NewObjectID()
	if r, err := leases.UpdateOne(ctx, M{"_id": "worker"}, M{"$set": M{"owner": replacement}}); err != nil || r.MatchedCount != 1 {
		t.Fatal(err)
	}
	// The next renewal must stop all child work, without deleting the new lease.
	if err := await(t, stopped); err == nil {
		t.Fatal("lost leadership was not detected")
	}
	if err := leases.FindOne(ctx, M{"_id": "worker", "owner": replacement}).Err(); err != nil {
		t.Fatal(err)
	}
}
