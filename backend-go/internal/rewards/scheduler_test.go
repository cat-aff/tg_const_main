package rewards

import (
	"context"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestSweepDeadlines(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	now := start.Add(2 * time.Minute)
	const custom = "period-0123456789abcdef01234567"
	active := Setting{Enabled: true}
	later := active
	later.Duration.Amount = 5
	later.Duration.Unit = "minute"
	c := Config{Enabled: true, Messages: map[string]Setting{"1m": active, "7d": active}, Settings: map[string]Setting{custom: later}}
	u := User{ID: 1, Started: &start, Subscribed: true, Paused: 30000, BuiltIn: map[string]bool{"1m": true}}
	req := Check{BotID: "a", User: u, Config: c}
	due, _, next, err := req.plan(now)
	at := start.Add(330 * time.Second)
	if err != nil || next != at.UnixMilli() || len(due) != 1 || due[0] != "1m" {
		t.Fatal(due, next, err)
	}
	id := bson.NewObjectID()
	state := botSchedule{}
	state.reset(c)
	state.remember(id, u, now, next, Result{Status: "processed", AlreadyIssued: 1})
	mark := state.pending[id]
	if !mark.valid(req, at.Add(-time.Millisecond), due) || mark.valid(req, at, due) {
		t.Fatal("missed threshold")
	}
	for _, edit := range []func(*User){
		func(u *User) { u.Paused++ },
		func(u *User) { u.Started = &now },
		func(u *User) { u.Subscribed = false },
		func(u *User) { u.BuiltIn = nil },
		func(u *User) { u.ID++ },
	} {
		r := req
		edit(&r.User)
		if mark.valid(r, now, due) {
			t.Fatal("changed user must invalidate deferred check")
		}
	}
	state.remember(id, u, now, 0, Result{Status: "processed", AlreadyIssued: 1})
	if state.pending[id].valid(req, now.Add(reconcileAfter), due) {
		t.Fatal("must periodically verify allocations")
	}
	for _, result := range []Result{
		{Status: "processed", NoStock: 1}, {Status: "processed", Errors: 1}, {Status: "member_unavailable"}, {Status: "not_subscribed"},
	} {
		state.remember(id, u, now, 0, result)
		if _, ok := state.pending[id]; ok {
			t.Fatalf("unresolved check deferred: %+v", result)
		}
	}
}

func TestSweepDoesNotContactTelegramWhileDeferred(t *testing.T) {
	start := time.Now().Add(-time.Hour)
	person := sweepUser{ID: bson.NewObjectID(), User: User{ID: 1, Started: &start, Subscribed: true, BuiltIn: map[string]bool{"1m": true}}}
	state := botSchedule{}
	cfg := Config{Enabled: true, Messages: map[string]Setting{"1m": {Enabled: true}}}
	cfg.Channel.Required = true
	state.reset(cfg)
	state.remember(person.ID, person.User, time.Now(), 0, Result{Status: "processed", AlreadyIssued: 1})
	calls := 0
	s := NewScheduler(&Store{}, func(context.Context, string, string, int64) (string, error) { calls++; return "not_subscribed", nil })
	s.check(context.Background(), &state, "b", person)
	if calls != 0 || state.progress.Deferred != 1 {
		t.Fatal("deferred check contacted Telegram")
	}
	person.BuiltIn = nil
	s.check(context.Background(), &state, "b", person)
	s.check(context.Background(), &state, "b", person)
	if calls != 2 {
		t.Fatal("stale flags and unconfirmed membership cannot be cached")
	}
}

func TestSweepGuards(t *testing.T) {
	s := NewScheduler(&Store{}, nil)
	b := &botSchedule{}
	b.mu.Lock()
	defer b.mu.Unlock()
	s.bots.Store("busy", b)
	for _, tc := range []struct {
		id   string
		size int
	}{{"busy", 50}, {"", 1}, {"bad", 0}, {"bad", 51}} {
		if _, err := s.RunBatch(context.Background(), tc.id, tc.size); err == nil {
			t.Fatal("invalid or overlapping batch allowed", tc)
		}
	}
}
