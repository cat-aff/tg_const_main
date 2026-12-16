package work

import (
	"context"
	"errors"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// An old worker can overlap a replacement during a rolling restart. Only the
// current owner may start periodic scans. Renewals are independent of job time.
func Lead(ctx context.Context, db *mongo.Database, run func(context.Context)) error {
	coll := db.Collection("operationState")
	owner := bson.NewObjectID()
	match := M{"_id": "worker", "owner": owner}
	for ctx.Err() == nil {
		now := time.Now()
		_, err := coll.UpdateOne(ctx, M{"_id": "worker", "until": M{"$lt": now}}, M{"$set": M{"owner": owner, "updated": now, "until": now.Add(30 * time.Second)}}, options.UpdateOne().SetUpsert(true))
		if mongo.IsDuplicateKeyError(err) {
			pause(ctx, 3*time.Second)
			continue
		}
		if err != nil {
			return err
		}
		child, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); run(child); cancel() }()
		for pause(child, 7*time.Second) {
			c, stop := context.WithTimeout(child, 5*time.Second)
			now = time.Now()
			r, e := coll.UpdateOne(c, match, M{"$set": M{"updated": now, "until": now.Add(30 * time.Second)}})
			stop()
			if e != nil || r.MatchedCount != 1 {
				break
			}
		}
		cancel()
		<-done
		c, stop := context.WithTimeout(context.Background(), 3*time.Second)
		_, _ = coll.DeleteOne(c, match)
		stop()
		if ctx.Err() == nil {
			return errors.New("worker lease lost")
		}
	}
	return nil
}
