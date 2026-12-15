package rewards

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestPeriods(t *testing.T) {
	const day = 86400000
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c := Config{Enabled: true, Messages: map[string]Setting{}, Settings: map[string]Setting{}}
	for id, ms := range map[string]int64{"1m": 60000, "24h": day, "7d": 7 * day, "30d": 30 * day, "90d": 90 * day, "180d": 180 * day, "360d": 360 * day} {
		c.Messages[id] = Setting{Enabled: true}
		req := Check{Config: c, User: User{Started: &start, Subscribed: true}, Selected: id}
		now := time.UnixMilli(start.UnixMilli() + ms)
		if _, status, err := req.due(now.Add(-time.Millisecond)); err != nil || status != "not_due" {
			t.Errorf("early %s: %v %v", id, status, err)
		}
		if ids, _, err := req.due(now); err != nil || !reflect.DeepEqual(ids, []string{id}) {
			t.Errorf("boundary %s: %v %v", id, ids, err)
		}
	}
	const custom = "period-abcdef0123456789abcdef01"
	s := Setting{Enabled: true}
	s.Duration.Unit = "minute"
	s.Duration.Amount = 3
	c.Settings[custom] = s
	s.Duration.Amount = 4
	c.Settings["1m"] = s
	r := Check{Config: c, User: User{Started: &start, Subscribed: true}}
	if ids, _, _ := r.due(start.Add(4 * time.Minute)); !reflect.DeepEqual(ids, []string{custom, "1m"}) {
		t.Fatal(ids)
	}
	s.Duration.Amount = 1.5
	c.Settings[custom] = s
	c.Settings["1m"] = s
	if c.threshold("1m") != 60000 || c.threshold(custom) != 0 {
		t.Fatal("invalid duration fallback")
	}
	for _, id := range []string{"period-ABCDEF0123456789ABCDEF01", "1m.x", "$set", custom} {
		r.Selected = id
		if _, _, err := r.due(start); !errors.Is(err, ErrPeriod) {
			t.Fatal(id)
		}
	}
}

func TestElapsed(t *testing.T) {
	start := time.UnixMilli(1000)
	left := time.UnixMilli(81000)
	now := time.UnixMilli(101000)
	u := User{Started: &start, Left: &left, Paused: 30000}
	if u.Elapsed(now) != 50000 {
		t.Fatal("unsubscribed clock must stop")
	}
	u.Subscribed = true
	if u.Elapsed(now) != 70000 {
		t.Fatal("resumed clock")
	}
	u.Paused = -1
	if u.Elapsed(now) != 100000 {
		t.Fatal("negative pause")
	}
	if u.Elapsed(time.UnixMilli(0)) != 0 {
		t.Fatal("future start")
	}
}

func TestMembershipOrdering(t *testing.T) {
	start := time.Now().Add(-1 * time.Hour)
	r := Check{BotID: "a", User: User{ID: 5, Started: &start}, Config: Config{Enabled: true, Messages: map[string]Setting{}}}
	r.Config.Channel.Required = true
	r.Config.Channel.ID = "@example"
	calls := 0
	member := func(_ context.Context, bot, ch string, user int64) (string, error) {
		calls++
		if bot != "a" || ch != "@example" || user != 5 {
			t.Fatal("wrong member")
		}
		return "member_unavailable", nil
	}
	store := &Store{}
	res, err := store.Check(context.Background(), r, member)
	if res.Status != "not_due" || calls != 0 || err != nil {
		t.Fatal(res, calls, err)
	}
	r.Config.Messages["1m"] = Setting{Enabled: true}
	res, err = store.Check(context.Background(), r, member)
	if res.Status != "member_unavailable" || calls != 1 || err != nil {
		t.Fatal(res, calls, err)
	}
}

func TestNodeKeys(t *testing.T) {
	if identity("бот", "<&>\n", int64(5000000001)) != `["бот","<&>\n",5000000001]` {
		t.Fatal("quiz allocation key")
	}
	if identity("b", int64(3), "1m") != `["b",3,"1m"]` {
		t.Fatal("loyalty allocation key")
	}
}
