package crm

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"brandbot/internal/promo"
	"brandbot/internal/telegram"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// ReviewPromo is invoked only by an authenticated poll. Refreshing a lease
// cannot change the reviewed text, attachments, audience, or approval state.
func (s *Service) ReviewPromo(ctx context.Context, bot string, cfg promo.Config, j promo.Job) (promo.Report, error) {
	var report promo.Report
	if !s.PromoEnabled || cfg.PageOnly || s.promoConfigs[bot].PageOnly || !j.Lease.After(now()) {
		return report, errInvalid
	}
	event := "daily:" + bot + ":" + j.RequestID
	fingerprint, _ := json.Marshal([]any{j.Audience, j.Message, j.Content, cfg.Testers, cfg.AllowSubscribers})
	digest := fmt.Sprintf("%x", sha256.Sum256(fingerprint))
	filter := doc{"eventId": event, "botId": bot, "promoDigest": digest}
	var existing struct {
		Status                  string
		Sent, Failed, Uncertain int
	}
	err := s.jobs.FindOneAndUpdate(ctx, filter, doc{"$set": doc{"promoUntil": j.Lease}}, options.FindOneAndUpdate().SetProjection(project("status sent failed uncertain"))).Decode(&existing)
	if err == nil {
		report.Sent, report.Failed, report.Unknown = existing.Sent, existing.Failed, existing.Uncertain
		switch existing.Status {
		case "draft":
			report.Result = "review"
		case "completed":
			report.Result = "done"
			if report.Failed+report.Unknown > 0 || report.Sent == 0 {
				report.Result = "partial"
			}
		case "failed", "cancelled":
			report.Result = "partial"
		case "queued", "running":
			report.Result = "running"
		}
		return report, nil
	}
	if !errors.Is(err, mongo.ErrNoDocuments) {
		return report, err
	}
	c := compose{Segment: "all", Text: j.Message}
	if !c.valid() || j.MediaID != "" && telegram.UTF16Length(j.Message+footer) > 1024 {
		return promo.Report{Result: "missing"}, nil
	}
	audience := eligible(bot)
	audience["promoOptOut"] = doc{"$ne": true}
	label := "Промокод · подписчики"
	if j.Audience == "test" {
		audience["userId"] = doc{"$in": cfg.Testers}
		label = "Промокод · тест"
	} else if j.Audience != "subscribers" || !cfg.AllowSubscribers {
		return report, errInvalid
	}
	ids, err := s.recipients(ctx, audience)
	if err != nil {
		return report, err
	}
	if len(ids) == 0 {
		return promo.Report{Result: "missing"}, nil
	}
	b, err := s.active(ctx, bot)
	if err != nil {
		return report, err
	}
	_, err = s.jobs.InsertOne(ctx, doc{"_id": bson.NewObjectID(), "eventId": event, "botId": bot, "fingerprint": b.fingerprint(),
		"status": "draft", "author": "approver", "created": now(), "expires": j.Expires,
		"segment": "promo", "value": label, "text": j.Message + footer, "targets": ids, "total": len(ids), "position": 0,
		"promo": j.Content, "promoDigest": digest, "promoUntil": j.Lease, "promoAudience": j.Audience})
	return promo.Report{Result: "review"}, err
}

func (s *Service) promoReady(job task) bool {
	if !s.PromoEnabled || !job.PromoUntil.After(now()) {
		return false
	}
	cfg := s.promoConfigs[job.Bot]
	if cfg.PageOnly {
		return false
	}
	if job.PromoAudience == "subscribers" {
		return cfg.AllowSubscribers
	}
	return job.PromoAudience == "test" && slices.Contains(cfg.Testers, job.Target)
}

func (job task) payload() (string, doc) {
	fields := doc{"chat_id": job.Target}
	if job.Promo != nil && len(job.Promo.Buttons) > 0 {
		rows := bson.A{}
		for _, button := range job.Promo.Buttons {
			rows = append(rows, bson.A{doc{"text": button.Label, "url": button.URL}})
		}
		fields["reply_markup"] = doc{"inline_keyboard": rows}
	}
	if job.Promo != nil && job.Promo.MediaID != "" {
		fields["caption"] = job.Text
		fields[job.Promo.MediaKind] = job.Promo.MediaID
		return map[string]string{"photo": "sendPhoto", "video": "sendVideo", "animation": "sendAnimation"}[job.Promo.MediaKind], fields
	}
	fields["text"] = job.Text
	fields["link_preview_options"] = doc{"is_disabled": true}
	return "sendMessage", fields
}

func (s *Service) pausePromo(ctx context.Context, filter doc, job task) error {
	if now().After(job.PromoUntil.Add(time.Minute)) {
		return s.finish(ctx, filter, "failed")
	}
	_, err := s.jobs.UpdateOne(ctx, filter, doc{"$set": doc{"due": now().Add(5 * time.Second)}})
	return err
}
