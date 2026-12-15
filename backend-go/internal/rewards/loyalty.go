package rewards

import (
	"context"
	"errors"
	"regexp"
	"sort"
	"time"
)

type Check struct {
	BotID    string `json:"botId"`
	User     User   `json:"user"`
	Config   Config `json:"config"`
	Selected string `json:"selectedPeriod"`
}
type User struct {
	ID         int64           `json:"userId"`
	Subscribed bool            `json:"isSubscribed"`
	Started    *time.Time      `json:"loyaltyStartedAt"`
	Left       *time.Time      `json:"lastUnsubscribedAt"`
	Paused     int64           `json:"pausedTime"`
	BuiltIn    map[string]bool `json:"loyaltyRewards"`
	Custom     map[string]bool `json:"customLoyaltyRewards"`
}
type Config struct {
	Enabled  bool               `json:"isEnabled"`
	Messages map[string]Setting `json:"messages"`
	Settings map[string]Setting `json:"periodSettings"`
	Channel  struct {
		Required bool   `json:"isRequired"`
		ID       string `json:"channelId"`
	} `json:"channelSettings"`
}
type Setting struct {
	Enabled  bool `json:"enabled"`
	Duration struct {
		Unit   string  `json:"unit"`
		Amount float64 `json:"amount"`
	} `json:"duration"`
}
type Result struct {
	Status        string `json:"status"`
	Issued        int    `json:"issued"`
	AlreadyIssued int    `json:"alreadyIssued"`
	NoStock       int    `json:"noStock"`
	Errors        int    `json:"errors"`
	Error         string `json:"error,omitempty"`
}

const day = 86400000

var defaults = map[string]int64{"1m": 60000, "24h": day, "7d": 7 * day, "30d": 30 * day, "90d": 90 * day, "180d": 180 * day, "360d": 360 * day}
var units = map[string]int64{"minute": 60000, "hour": 3600000, "day": day}
var customID = regexp.MustCompile("^period-[a-f0-9]{24}$")
var ErrPeriod = errors.New("unknown period")

func (c Config) threshold(id string) int64 {
	if _, builtin := defaults[id]; !builtin && !customID.MatchString(id) {
		return 0
	}
	d := c.Settings[id].Duration
	unit := units[d.Unit]
	if unit > 0 && d.Amount > 0 && d.Amount <= float64(((1<<53)-1)/unit) && float64(int64(d.Amount)) == d.Amount {
		return int64(d.Amount) * unit
	}
	return defaults[id]
}

func (u User) elapsed(now time.Time) int64 {
	if u.Started == nil {
		return 0
	}
	if !u.Subscribed && u.Left != nil {
		now = *u.Left
	}
	return max(0, now.UnixMilli()-u.Started.UnixMilli()-max(0, u.Paused))
}

func (r Check) due(now time.Time) ([]string, string, error) {
	c := r.Config
	if r.Selected != "" && c.threshold(r.Selected) == 0 {
		return nil, "", ErrPeriod
	}
	if !c.Enabled {
		return nil, "disabled", nil
	}
	if r.User.Started == nil {
		return nil, "not_started", nil
	}
	elapsed := r.User.elapsed(now)
	var due []string
	add := func(id string, enabled bool) {
		if !enabled || r.Selected != "" && r.Selected != id {
			return
		}
		if ms := c.threshold(id); ms > 0 && elapsed >= ms {
			due = append(due, id)
		}
	}
	for id := range defaults {
		add(id, c.Messages[id].Enabled)
	}
	for id, s := range c.Settings {
		if customID.MatchString(id) {
			add(id, s.Enabled)
		}
	}
	if len(due) == 0 {
		return nil, "not_due", nil
	}
	sort.Slice(due, func(i, j int) bool {
		a, b := c.threshold(due[i]), c.threshold(due[j])
		if a == b {
			return due[i] < due[j]
		}
		return a < b
	})
	return due, "processed", nil
}

type Membership func(context.Context, string, string, int64) (string, error)

func (s *Store) Check(ctx context.Context, req Check, member Membership) (Result, error) {
	due, status, err := req.due(time.Now())
	res := Result{Status: status}
	if err != nil || len(due) == 0 {
		return res, err
	}
	if ch := req.Config.Channel; ch.Required {
		skip, err := member(ctx, req.BotID, ch.ID, req.User.ID)
		if err != nil {
			return res, err
		}
		if skip != "" {
			return Result{Status: skip}, nil
		}
	} else if !req.User.Subscribed {
		return Result{Status: "not_subscribed"}, nil
	}
	done, err := s.complete(ctx, req, due)
	if err != nil {
		return res, err
	}
	for _, period := range due {
		if done[period] {
			res.AlreadyIssued++
			continue
		}
		claim, err := s.allocate(ctx, req.BotID, req.User.ID, period)
		switch {
		case err != nil:
			res.Errors++
			res.Error = "Ошибка проверки/выдачи (MONGO)"
		case !claim.Found:
			res.NoStock++
		case claim.Created:
			res.Issued++
		default:
			res.AlreadyIssued++
		}
	}
	return res, nil
}
