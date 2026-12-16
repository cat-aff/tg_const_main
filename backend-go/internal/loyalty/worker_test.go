package loyalty

import (
	"context"
	"fmt"
	"testing"
	"time"

	"brandbot/internal/rewards"
	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func newWorkerFixture(t *testing.T, count int) jobFixture {
	t.Helper()
	f := newJobFixture(t)
	f.External()
	f.call("PUT", "loyalty-config/b", `{"isEnabled":true,"messages":{"1m":{"enabled":true}}}`, 200)
	var users, codes []bson.M
	for i := 1; i <= count; i++ {
		users = append(users, eligibleUser(i))
	}
	for i := 1; i <= count+2; i++ {
		codes = append(codes, bson.M{"botId": "b", "period": "1m", "code": fmt.Sprintf("C%d", i), "activated": false})
	}
	f.insert("users", users...)
	f.insert("loyaltypromocodes", codes...)
	return f
}

func eligibleUser(id int) bson.M {
	return bson.M{"botId": "b", "userId": id, "isSubscribed": true, "loyaltyStartedAt": time.Now().Add(-time.Hour)}
}

func (f jobFixture) startWorker(run func(context.Context)) func() {
	f.Helper()
	ctx, stop := context.WithCancel(f.Context())
	done := make(chan struct{})
	go func() { defer close(done); run(ctx) }()
	shutdown := func() {
		f.Helper()
		stop()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			f.Fatal("worker failed to shut down")
		}
	}
	f.Cleanup(shutdown)
	return shutdown
}

func (f jobFixture) queueCheck() bson.M {
	f.Helper()
	return web.Map(f.call("POST", "force-give-loyalty-rewards-period/b/1m", "", 202)["job"])
}

func (f jobFixture) checkIssued(count int) {
	f.Helper()
	coll := f.db.Collection("loyaltypromocodes")
	filter := bson.M{"botId": "b", "period": "1m", "activated": true}
	n, err := coll.CountDocuments(f.Context(), filter)
	if err != nil || n != int64(count) {
		f.Fatalf("expected %d activated codes, got %d: %v", count, n, err)
	}
	var owners []int64
	if err := coll.Distinct(f.Context(), "activatedBy", filter).Decode(&owners); err != nil || len(owners) != count {
		f.Fatalf("expected %d unique recipients, got %v: %v", count, owners, err)
	}
}

func TestManualWorkerResumesAtCheckpoint(t *testing.T) {
	// More than one page also exercises lease release at a batch boundary.
	const total = 55
	f := newWorkerFixture(t, total)
	f.call("POST", "loyalty-channel/b", `{"isRequired":true,"channelId":"-10042","channelTitle":"Название"}`, 200)
	job := f.queueCheck()
	entered := make(chan struct{})
	f.member = func(ctx context.Context, bot, ch string, user int64) (string, error) {
		if user == 3 {
			close(entered)
			<-ctx.Done()
			return "", ctx.Err()
		}
		return "", nil
	}
	stop := f.startWorker(f.RunManual)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("third membership check never started")
	}
	if duplicate := f.queueCheck(); duplicate["_id"] != job["_id"] {
		t.Fatal("parallel duplicate job", duplicate)
	}
	stop()
	if err := f.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	pending := web.Map(f.call("GET", "loyalty-check/b", "", 200)["job"])
	if pending["status"] != "running" || pending["cursor"] == nil || web.Int(pending["checked"]) != 2 || web.Int(pending["issued"]) != 2 {
		t.Fatal("unexpected checkpoint", pending)
	}
	f.checkIssued(2)
	f.insert("users", eligibleUser(total+1))
	f.member = func(context.Context, string, string, int64) (string, error) { return "", nil }
	f.startWorker(f.RunManual)
	completed := f.wait(job, "completed")
	if web.Int(completed["checked"]) != total || web.Int(completed["issued"]) != total || web.Int(completed["errorCount"]) != 0 {
		t.Fatal("resumed job skipped or replayed users", completed)
	}
	f.checkIssued(total)
	repeat := f.wait(f.queueCheck(), "completed")
	if web.Int(repeat["issued"]) != 1 || web.Int(repeat["alreadyIssued"]) != total || web.Int(repeat["checked"]) != total+1 {
		t.Fatal("only new user should receive a code", repeat)
	}
	f.checkIssued(total + 1)
}

func TestManualWorkerHonorsQueuedCancellationWhileOtherBotIsBusy(t *testing.T) {
	f := newWorkerFixture(t, 3)
	f.insert("bots", bson.M{"id": "slow", "isActive": true, "token": "test-2"})
	f.call("PUT", "loyalty-config/slow", `{"isEnabled":true,"messages":{"1m":{"enabled":true}}}`, 200)
	f.call("POST", "loyalty-channel/slow", `{"isRequired":true,"channelId":"-10042","channelTitle":"Название"}`, 200)
	u := eligibleUser(4)
	u["botId"] = "slow"
	f.insert("users", u)
	entered := make(chan struct{})
	f.member = func(ctx context.Context, bot, ch string, user int64) (string, error) {
		close(entered)
		<-ctx.Done()
		return "", ctx.Err()
	}
	f.call("POST", "force-give-loyalty-rewards-period/slow/1m", "", 202)
	job := f.queueCheck()
	f.call("POST", "loyalty-check/b/cancel", "", 200)
	f.startWorker(f.RunManual)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("slow job never started")
	}

	cancelled := f.wait(job, "cancelled")
	if web.Int(cancelled["checked"]) != 0 {
		t.Fatal(cancelled)
	}
	f.checkIssued(0)
}

func TestAutoWorkerPollerLease(t *testing.T) {
	f := newWorkerFixture(t, 1)
	// The gateway was created offline and the fixture has no channel requirement.
	f.tg.Enabled = true
	status := f.db.Collection("sweepStatus")
	signal := func(ctx context.Context) { f.Signal(ctx, "b") }
	stopPoller := f.startWorker(signal)
	until := time.Now().Add(5 * time.Second)
	for status.FindOne(t.Context(), bson.M{"_id": "b", "until": bson.M{"$gt": time.Now()}}).Err() != nil {
		if time.Now().After(until) {
			t.Fatal("missing poller lease")
		}
		time.Sleep(10 * time.Millisecond)
	}
	stopWorker := f.startWorker(f.RunAuto)
	until = time.Now().Add(5 * time.Second)
	for {
		p := web.Map(f.call("GET", "loyalty-auto-progress/b", "", 200)["progress"])
		if p["status"] == "completed" && web.Int(p["checked"]) == 1 {
			break
		}
		if time.Now().After(until) {
			t.Fatal("missing sweep progress", p)
		}
		time.Sleep(10 * time.Millisecond)
	}
	stopWorker()
	f.checkIssued(1)
	// Releasing the old poller's lease must leave a new poller's signal intact.
	successor := bson.NewObjectID()
	if r, err := status.UpdateOne(t.Context(), bson.M{"_id": "b"}, bson.M{"$set": bson.M{"owner": successor}}); err != nil || r.MatchedCount != 1 {
		t.Fatal(err)
	}
	stopPoller()
	if err := status.FindOne(t.Context(), bson.M{"_id": "b", "owner": successor}).Err(); err != nil {
		t.Fatal(err)
	}
}

func TestManualWorkerErrorLimitAcrossBatches(t *testing.T) {
	f := newWorkerFixture(t, 54)
	f.call("POST", "loyalty-channel/b", `{"isRequired":true,"channelId":"-10042","channelTitle":"Название"}`, 200)
	f.member = func(ctx context.Context, bot, ch string, user int64) (string, error) {
		if user >= 49 {
			return "", context.DeadlineExceeded
		}
		return "not_subscribed", nil
	}
	job := f.queueCheck()
	f.startWorker(f.RunManual)
	failed := f.wait(job, "failed")
	if web.Int(failed["checked"]) != 51 || web.Int(failed["errorCount"]) != 3 || failed["owner"] != nil || failed["lease"] != nil {
		t.Fatal("three failures should end the job even across page boundaries", failed)
	}
	f.checkIssued(0)
}

func TestAutoWorkerFencesExpiredAndReplacedPollers(t *testing.T) {
	f := newWorkerFixture(t, 1)
	ctx := t.Context()
	coll := f.db.Collection("sweepStatus")
	old, owner := bson.NewObjectID(), bson.NewObjectID()
	f.insert("sweepStatus", bson.M{"_id": "b", "owner": old, "until": time.Now().Add(-time.Minute), "progress": bson.M{"checked": 5}})
	f.sweepBatch(ctx, "b")
	f.checkIssued(0)

	f.refreshSignal(ctx, "b", owner)
	f.refreshSignal(ctx, "b", old)
	if err := coll.FindOne(ctx, bson.M{"_id": "b", "owner": owner, "progress": bson.M{"$exists": false}}).Err(); err != nil {
		t.Fatal("expired lease was not replaced cleanly", err)
	}

	// Simulate a handoff while the membership request is in flight.
	f.call("POST", "loyalty-channel/b", `{"isRequired":true,"channelId":"-10042","channelTitle":"Название"}`, 200)
	replacement := bson.NewObjectID()
	f.scheduler = rewards.NewScheduler(f.store, func(ctx context.Context, bot, ch string, user int64) (string, error) {
		r, err := coll.UpdateOne(ctx, bson.M{"_id": "b", "owner": owner}, bson.M{"$set": bson.M{"owner": replacement, "progress": bson.M{"checked": 42}}})
		if err != nil || r.MatchedCount != 1 {
			t.Fatal("handoff failed", err)
		}
		return "not_subscribed", nil
	})
	f.sweepBatch(ctx, "b")
	f.refreshSignal(ctx, "b", replacement)
	if err := coll.FindOne(ctx, bson.M{"_id": "b", "owner": replacement, "progress.checked": 42}).Err(); err != nil {
		t.Fatal("stale sweep overwrote the successor's progress", err)
	}
	f.checkIssued(0)
}
