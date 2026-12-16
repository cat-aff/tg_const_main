// Package work schedules repeatable computations only. Telegram deliveries have
// their own recipient ledger and must never be retried by this queue.
package work

import (
	"context"
	"errors"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type M = bson.M
type Handler func(context.Context, M) (M, error)
type Queue struct {
	jobs     *mongo.Collection
	handlers map[string]Handler
}

func New(db *mongo.Database) *Queue {
	return &Queue{jobs: db.Collection("backgroundJobs"), handlers: map[string]Handler{}}
}
func (q *Queue) Register(kind string, fn Handler) { q.handlers[kind] = fn }
func (q *Queue) Ensure(ctx context.Context) error {
	_, err := q.jobs.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{{Key: "kind", Value: 1}, {Key: "pending", Value: 1}, {Key: "available", Value: 1}}},
		{Keys: bson.D{{Key: "expires", Value: 1}}, Options: options.Index().SetExpireAfterSeconds(0)},
		{Keys: bson.D{{Key: "created", Value: -1}}},
	})
	return err
}

var ErrFailed = errors.New("background operation failed")

type task struct {
	ID       bson.ObjectID `bson:"_id"`
	Attempts int
	Payload  M
	Result   M
	Status   string
}

func (q *Queue) Submit(ctx context.Context, kind string, payload M) (bson.ObjectID, error) {
	id := bson.NewObjectID()
	now := time.Now()
	_, err := q.jobs.InsertOne(ctx, M{"_id": id, "kind": kind, "payload": payload, "pending": true, "status": "queued", "available": now, "created": now, "expires": now.Add(time.Hour)})
	return id, err
}

// Requests wait only for their own result. There is no global lock or
// transaction around the expensive work.
func (q *Queue) Do(ctx context.Context, kind string, payload M) (M, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	id, err := q.Submit(ctx, kind, payload)
	if err != nil {
		return nil, err
	}
	probe := time.Now().Add(3 * time.Second)
	delay := 50 * time.Millisecond
	for pause(ctx, delay) {
		var t task
		err = q.jobs.FindOne(ctx, M{"_id": id}, options.FindOne().SetProjection(M{"status": 1, "result": 1})).Decode(&t)
		if err != nil {
			return nil, err
		}
		switch t.Status {
		case "done":
			return t.Result, nil
		case "failed":
			return nil, ErrFailed
		}
		if time.Now().After(probe) {
			// Bound the wait when a worker dies or never starts.
			alive := M{"_id": "worker", "until": M{"$gt": time.Now()}}
			if q.jobs.Database().Collection("operationState").FindOne(ctx, alive).Err() != nil {
				return nil, ErrFailed
			}
			probe = time.Now().Add(10 * time.Second)
		}
		delay = min(750*time.Millisecond, delay*2)
	}
	return nil, ctx.Err()
}
func pause(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
func (q *Queue) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for kind, fn := range q.handlers {
		wg.Go(func() {
			for ctx.Err() == nil {
				err := q.execute(ctx, kind, fn)
				if err != nil {
					pause(ctx, 500*time.Millisecond)
				}
			}
		})
	}
	wg.Wait()
}
func (q *Queue) execute(ctx context.Context, kind string, fn Handler) error {
	now := time.Now()
	var job task
	lease := bson.NewObjectID()
	filter := M{"kind": kind, "pending": true, "available": M{"$lte": now}, "expires": M{"$gt": now}}
	update := M{"$set": M{"available": now.Add(35 * time.Second), "status": "running", "lease": lease}, "$inc": M{"attempts": 1}}
	err := q.jobs.FindOneAndUpdate(ctx, filter, update, options.FindOneAndUpdate().SetSort(bson.D{{Key: "available", Value: 1}}).SetReturnDocument(options.After)).Decode(&job)
	if err != nil {
		return err
	}
	match := M{"_id": job.ID, "lease": lease}
	run, cancel := context.WithTimeout(ctx, 225*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for pause(run, 10*time.Second) {
			r, e := q.jobs.UpdateOne(run, match, M{"$set": M{"available": time.Now().Add(35 * time.Second)}})
			if e != nil || r.MatchedCount != 1 {
				cancel()
				return
			}
		}
	}()
	result, taskErr := fn(run, job.Payload)
	cancel()
	<-done
	set := M{"pending": false, "status": "done", "finished": time.Now(), "result": result}
	unset := M{"lease": 1, "payload": 1}
	if taskErr != nil {
		if job.Attempts < 3 || ctx.Err() != nil {
			set = M{"status": "queued", "available": time.Now().Add(time.Duration(min(job.Attempts, 5)) * time.Second)}
			delete(unset, "payload")
		} else {
			set["status"] = "failed"
		}
	}
	commit, stop := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
	defer stop()
	_, err = q.jobs.UpdateOne(commit, match, M{"$set": set, "$unset": unset})
	return err
}
