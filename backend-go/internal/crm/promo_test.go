package crm

import (
	"strings"
	"testing"
	"time"

	"brandbot/internal/promo"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestPromoReview(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	f.PromoEnabled = true
	cfg := promo.Config{Testers: []int64{101, 102, 103}}
	f.promoConfigs = map[string]promo.Config{"a": cfg}
	j := promo.Job{RequestID: strings.Repeat("a", 32), Audience: "test", Lease: now().Add(35 * time.Second), Expires: now().Add(time.Hour), Message: "Тест"}
	poll := func() promo.Report {
		r, err := f.ReviewPromo(ctx, "a", cfg, j)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if poll().Result != "review" || poll().Result != "review" {
		t.Fatal("missing review status")
	}
	if n, err := f.jobs.CountDocuments(ctx, doc{}); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	var row struct {
		ID bson.ObjectID `bson:"_id"`
	}
	if err := f.jobs.FindOne(ctx, doc{"status": "draft", "total": 1, "targets": 101}).Decode(&row); err != nil {
		t.Fatal(err)
	}
	f.dispatch(t)
	if f.sent.Load() != 0 {
		t.Fatal("unreviewed draft sent")
	}
	update := func(fields doc) {
		if _, err := f.jobs.UpdateOne(ctx, doc{"_id": row.ID}, doc{"$set": fields}); err != nil {
			t.Fatal(err)
		}
	}
	update(doc{"promoUntil": now().Add(-time.Second)})
	f.approve(t, row.ID, 404)
	poll()
	f.approve(t, row.ID, 200)
	update(doc{"promoUntil": now().Add(-time.Second)})
	f.dispatch(t)
	if f.sent.Load() != 0 {
		t.Fatal("expired lease sent")
	}
	if r := poll(); r.Result != "running" {
		t.Fatal(r)
	}
	update(doc{"due": now()})
	f.dispatch(t)
	update(doc{"due": now()})
	f.dispatch(t)
	if r := poll(); f.sent.Load() != 1 || r.Result != "done" || r.Sent != 1 {
		t.Fatal(r, f.sent.Load())
	}
	j.Message = "Подмена"
	if _, err := f.ReviewPromo(ctx, "a", cfg, j); err == nil {
		t.Fatal("changed payload accepted")
	}
}
func TestPromoPayload(t *testing.T) {
	job := task{Target: 101, Text: "Promo", Promo: &promo.Content{MediaID: "file_id", MediaKind: "video", Buttons: []promo.Button{{Label: "Go", URL: "https://example.test"}}}}
	method, body := job.payload()
	if method != "sendVideo" || body["video"] != "file_id" || body["caption"] != "Promo" || body["reply_markup"] == nil {
		t.Fatal(method, body)
	}
}
