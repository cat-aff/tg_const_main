package crm

import (
	"context"
	"errors"
	"log"
	"time"

	"brandbot/internal/promo"
	"brandbot/internal/telegram"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const pace = 100 * time.Millisecond
const lease = 45 * time.Second

type task struct {
	Promo                  *promo.Content
	PromoUntil             time.Time     `bson:"promoUntil"`
	PromoAudience          string        `bson:"promoAudience"`
	ID                     bson.ObjectID `bson:"_id"`
	Bot                    string        `bson:"botId"`
	Fingerprint            string
	Text                   string
	Target                 int64
	Position, Total, Retry int
	ApprovedBy             string `bson:"approvedBy"`
}

// Run never initiates a delivery from a draft. A single runner also bounds
// aggregate request pressure without sleeping inside an HTTP request.
func (s *Service) Run(ctx context.Context) {
	if s.tg == nil || !s.tg.Enabled {
		return
	}
	for ctx.Err() == nil {
		work, cancel := context.WithTimeout(ctx, 30*time.Second)
		delay, err := s.step(work)
		cancel()
		if err != nil && ctx.Err() == nil {
			log.Printf("messaging worker temporarily unavailable (%T)", err)
			delay = 5 * time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(max(pace, delay)):
		}
	}
}
func due() doc {
	return doc{"status": doc{"$in": bson.A{"queued", "running"}}, "due": doc{"$lte": now()}}
}

func (s *Service) step(ctx context.Context) (time.Duration, error) {
	fields := project("_id botId fingerprint text position total retry approvedBy promo promoUntil promoAudience")
	fields["target"] = doc{"$arrayElemAt": bson.A{"$targets", "$position"}}
	opts := options.FindOne().SetProjection(fields).SetSort(bson.D{{Key: "due", Value: 1}})
	var job task
	err := s.jobs.FindOne(ctx, due(), opts).Decode(&job)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return time.Second, nil
	}
	if err != nil {
		return 0, err
	}
	filter := due()
	filter["_id"], filter["position"] = job.ID, job.Position

	if job.Position >= job.Total {
		return 0, s.finish(ctx, filter, "completed")
	}
	if !validID(job.Target) || job.Text == "" {
		return 0, s.finish(ctx, filter, "failed")
	}
	actor, err := bson.ObjectIDFromHex(job.ApprovedBy)
	if err != nil {
		return 0, s.finish(ctx, filter, "failed")
	}
	access := doc{"_id": actor, "isActive": true, "role": "superadmin", "mustChangePassword": doc{"$ne": true}}
	err = s.db.Collection("adminaccounts").FindOne(ctx, access, options.FindOne().SetProjection(doc{"_id": 1})).Err()
	if errors.Is(err, mongo.ErrNoDocuments) {
		return 0, s.finish(ctx, filter, "failed")
	}
	if err != nil {
		return 0, err
	}
	b, err := s.active(ctx, job.Bot)
	if errors.Is(err, mongo.ErrNoDocuments) || err == nil && b.fingerprint() != job.Fingerprint {
		return 0, s.finish(ctx, filter, "failed")
	}
	if err != nil {
		return 0, err
	}
	if b.Resume.After(now()) {
		_, err = s.jobs.UpdateOne(ctx, filter, doc{"$set": doc{"due": b.Resume}})
		return 0, err
	}
	target := eligible(job.Bot)
	target["userId"] = job.Target
	if job.Promo != nil {
		if !s.promoReady(job) {
			return 0, s.pausePromo(ctx, filter, job)
		}
		target["promoOptOut"] = doc{"$ne": true}
	}
	err = s.db.Collection("users").FindOne(ctx, target, options.FindOne().SetProjection(doc{"_id": 1})).Err()
	if errors.Is(err, mongo.ErrNoDocuments) {
		_, err = s.jobs.UpdateOne(ctx, filter, doc{"$inc": doc{"skipped": 1, "position": 1}, "$set": doc{"retry": 0, "due": now()}})
		return 0, err
	}
	if err != nil {
		return 0, err
	}

	// Reserve before crossing the Telegram boundary. If the process dies
	// after acceptance the next worker skips this recipient after lease expiry.
	claim := bson.NewObjectID()
	update := doc{"$inc": doc{"position": 1, "uncertain": 1}, "$set": doc{"status": "running", "claim": claim, "due": now().Add(lease)}}
	if job.Promo != nil {
		filter["promoUntil"] = doc{"$gt": now()}
	}
	res, err := s.jobs.UpdateOne(ctx, filter, update)
	if err != nil || res.MatchedCount == 0 {
		return 0, err
	}
	sendCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	method, fields := job.payload()
	delivery := s.tg.Call(sendCtx, b.Token, method, fields, nil)
	cancel()
	ack, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	return s.record(ack, job, claim, delivery)
}

func (s *Service) finish(ctx context.Context, filter doc, status string) error {
	_, err := s.jobs.UpdateOne(ctx, filter, doc{"$set": doc{"status": status, "finished": now()}, "$unset": doc{"targets": 1, "claim": 1}})
	return err
}

func (s *Service) record(ctx context.Context, job task, claim bson.ObjectID, delivery error) (time.Duration, error) {
	filter := doc{"_id": job.ID, "claim": claim}
	delay := pace
	if cfg := s.promoConfigs[job.Bot]; job.Promo != nil && cfg.Rate > 0 {
		delay = max(pace, time.Second/time.Duration(cfg.Rate))
	}
	inc := doc{"uncertain": -1}
	set := doc{"retry": 0}
	var failure *telegram.Failure
	switch {
	case delivery == nil:
		inc["sent"] = 1
	case errors.As(delivery, &failure) && failure.Code == 429:
		delay = time.Duration(min(86400, max(1, failure.RetryAfter))) * time.Second
		if job.Retry < 3 {
			inc["position"] = -1
			set["retry"] = job.Retry + 1
		} else {
			inc["failed"] = 1
		}
	case telegram.Status(delivery) >= 400 && telegram.Status(delivery) < 500:
		inc["failed"] = 1
	default:
		// A lost response does not prove that Telegram rejected the message.
		delete(inc, "uncertain")
		delay = 3 * time.Second
	}
	set["due"] = now().Add(delay)
	// Persist flood control for this token only. Longer cooldowns must not
	// stall an unrelated campaign on another bot.
	if failure != nil && failure.Code == 429 {
		_, err := s.db.Collection("bots").UpdateOne(ctx, doc{"id": job.Bot}, doc{"$max": doc{"notificationsResumeAt": set["due"]}})
		if err != nil {
			return 0, err
		}
		delay = pace
	}
	_, err := s.jobs.UpdateOne(ctx, filter, doc{"$set": set, "$inc": inc, "$unset": doc{"claim": 1}})
	return delay, err
}
