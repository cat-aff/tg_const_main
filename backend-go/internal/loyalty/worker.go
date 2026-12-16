package loyalty

import (
	"context"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func (s *Service) External() { s.external = true }

// Signal runs for the lifetime of a confirmed poller. A crashed API leaves
// only a short lease. The allocator also checks isActive before each batch.
func (s *Service) Signal(ctx context.Context, id string) {
	coll := s.db.Collection("sweepStatus")
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	owner := bson.NewObjectID()
	defer func() {
		c, stop := context.WithTimeout(context.Background(), 2*time.Second)
		defer stop()
		_, _ = coll.DeleteOne(c, bson.M{"_id": id, "owner": owner})
	}()
	for ctx.Err() == nil {
		s.refreshSignal(ctx, id, owner)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Only the live poller may extend its signal. A new owner starts without
// stale progress. Competing pollers retry on the next heartbeat.
func (s *Service) refreshSignal(ctx context.Context, id string, owner bson.ObjectID) {
	coll := s.db.Collection("sweepStatus")
	now := time.Now()
	lease := bson.M{"owner": owner, "until": now.Add(25 * time.Second)}
	active := bson.M{"_id": id, "owner": owner, "until": bson.M{"$gt": now}}
	r, err := coll.UpdateOne(ctx, active, bson.M{"$set": lease})
	if err != nil || r.MatchedCount != 0 {
		return
	}
	expired := bson.M{"_id": id, "until": bson.M{"$lte": now}}
	_, _ = coll.UpdateOne(ctx, expired, bson.M{"$set": lease, "$unset": bson.M{"progress": 1}}, options.UpdateOne().SetUpsert(true))
}

const manualLease = time.Minute

type manualJob struct {
	ID                   bson.ObjectID `bson:"_id"`
	Bot                  string        `bson:"botId"`
	Period               string
	Upper, Cursor, Owner bson.ObjectID
	Consecutive          int
}

func (s *Service) RunManual(ctx context.Context) {
	var wg sync.WaitGroup
	// Jobs rotate every 50 users. Two slow bots cannot starve all others.
	for range 3 {
		wg.Go(func() {
			for ctx.Err() == nil {
				now := time.Now()
				filter := bson.M{"status": "running", "upper": bson.M{"$exists": true}, "$or": []bson.M{
					{"lease": bson.M{"$exists": false}}, {"lease": bson.M{"$lt": now}},
				}}
				claim := bson.M{"$set": bson.M{"lease": now.Add(manualLease), "owner": bson.NewObjectID(), "served": now}}
				opt := options.FindOneAndUpdate().SetSort(bson.D{{Key: "served", Value: 1}, {Key: "createdAt", Value: 1}}).SetReturnDocument(options.After)
				var job manualJob
				if err := s.jobs().FindOneAndUpdate(ctx, filter, claim, opt).Decode(&job); err == nil {
					s.executePage(ctx, job)
					continue
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Second):
				}
			}
		})
	}
	wg.Wait()
}

func (s *Service) RunAuto(ctx context.Context) {
	if !s.tg.Enabled {
		return
	}
	type sweep struct {
		stop context.CancelFunc
		done chan struct{}
	}
	live := map[string]sweep{}
	var wg sync.WaitGroup
	defer wg.Wait()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		c, err := s.db.Collection("sweepStatus").Find(ctx, bson.M{"until": bson.M{"$gt": time.Now()}}, options.Find().SetProjection(bson.M{"_id": 1}))
		var rows []struct {
			ID string `bson:"_id"`
		}
		keep := map[string]bool{}
		if err == nil && c.All(ctx, &rows) == nil {
			for _, row := range rows {
				keep[row.ID] = true
				if _, ok := live[row.ID]; ok {
					continue
				}
				child, cancel := context.WithCancel(ctx)
				done := make(chan struct{})
				live[row.ID] = sweep{cancel, done}
				wg.Go(func() { defer close(done); s.Sweep(child, row.ID) })
			}
		}
		for id, r := range live {
			if !keep[id] {
				r.stop()
				<-r.done
				delete(live, id)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
