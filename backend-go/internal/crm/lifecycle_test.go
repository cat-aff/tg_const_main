package crm

import (
	"fmt"
	"net/http/httptest"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func (f *fixture) queued(t *testing.T, when *time.Time) bson.ObjectID {
	t.Helper()
	p, err := f.prepare(t.Context(), "a", bson.NilObjectID.Hex(), "", compose{Text: "Сообщение", Segment: "user", Value: "101", ScheduledAt: when})
	if err != nil || p.Total != 1 {
		t.Fatal("preview", err, p.Total)
	}
	f.approve(t, p.ID, 200)
	return p.ID
}

func TestScheduledCancellation(t *testing.T) {
	f := setup(t)
	tomorrow := now().Add(24 * time.Hour)
	id := f.queued(t, &tomorrow)
	f.dispatch(t)
	if f.sent.Load() != 0 {
		t.Fatal("sent early")
	}
	r := httptest.NewRequest("POST", "/", nil)
	r.SetPathValue("botId", "a")
	r.SetPathValue("id", id.Hex())
	w := httptest.NewRecorder()
	f.cancel(w, r)
	if w.Code != 200 {
		t.Fatalf("cancel %d", w.Code)
	}
	if _, err := f.jobs.UpdateOne(t.Context(), doc{"_id": id}, doc{"$set": doc{"due": now()}}); err != nil {
		t.Fatal(err)
	}
	f.dispatch(t)
	if f.sent.Load() != 0 {
		t.Fatal("sent cancelled")
	}
}

func TestCrashAndRotation(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	id := f.queued(t, nil)
	// Simulate a crash after reservation but before acknowledgement.
	_, err := f.jobs.UpdateOne(ctx, doc{"_id": id}, doc{"$set": doc{"position": 1, "uncertain": 1, "status": "running", "due": now().Add(-lease)}})
	if err != nil {
		t.Fatal(err)
	}
	f.dispatch(t)
	if f.jobs.FindOne(ctx, doc{"_id": id, "status": "completed", "uncertain": 1, "targets": doc{"$exists": false}}).Err() != nil {
		t.Fatal("lease not recovered")
	}
	next := f.queued(t, nil)
	if _, err = f.db.Collection("bots").UpdateOne(ctx, doc{"id": "a"}, doc{"$set": doc{"token": "456:replaced"}}); err != nil {
		t.Fatal(err)
	}
	f.dispatch(t)
	if f.sent.Load() != 0 || f.jobs.FindOne(ctx, doc{"_id": next, "status": "failed"}).Err() != nil {
		t.Fatal("message sent to replacement bot")
	}
}

func TestBulkPreviewLoad(t *testing.T) {
	if os.Getenv("CRM_LOAD_TEST") != "1" {
		t.Skip("opt-in synthetic load")
	}
	f := setup(t)
	ctx := t.Context()
	const total = 20000
	people := make([]doc, 0, total)
	for i := range total {
		people = append(people, doc{"botId": "a", "userId": 10000 + i, "isSubscribed": true, "username": fmt.Sprintf("visitor%d", i)})
	}
	if _, err := f.db.Collection("users").InsertMany(ctx, people); err != nil {
		t.Fatal(err)
	}
	rows := make([]time.Duration, 20)
	var wg sync.WaitGroup
	for worker := range 4 {
		wg.Go(func() {
			for i := worker; i < len(rows); i += 4 {
				start := time.Now()
				p, err := f.prepare(ctx, "a", bson.NilObjectID.Hex(), "", compose{Text: "Привет", Segment: "all"})
				rows[i] = time.Since(start)
				if err != nil || p.Total != total+1 {
					t.Error(err, p.Total)
				}
			}
		})
	}
	wg.Wait()
	slices.Sort(rows)
	t.Logf("20 previews, concurrency=4, recipients=%d p50=%v p95=%v max=%v", total+1, rows[9], rows[18], rows[19])
	f.dispatch(t)
	if f.sent.Load() != 0 {
		t.Fatal("unconfirmed preview sent")
	}
}
