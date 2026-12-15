package periods

import (
	"regexp"

	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
)

type doc = bson.M

var Custom = regexp.MustCompile("^period-[a-f0-9]{24}$")
var BuiltIn = map[string]doc{
	"1m": {"amount": 1, "unit": "minute"}, "24h": {"amount": 24, "unit": "hour"}, "7d": {"amount": 7, "unit": "day"},
	"30d": {"amount": 30, "unit": "day"}, "90d": {"amount": 90, "unit": "day"}, "180d": {"amount": 180, "unit": "day"}, "360d": {"amount": 360, "unit": "day"},
}
var units = map[string]int64{"minute": 60000, "hour": 3600000, "day": 86400000}

func Threshold(d doc) int64 {
	amount, ok := d["amount"].(float64)
	if !ok {
		amount = float64(web.Int(d["amount"]))
	}
	return Milliseconds(amount, web.String(d["unit"]))
}

// Milliseconds validates custom durations identically for the editor and allocator.
func Milliseconds(amount float64, unit string) int64 {
	scale := units[unit]
	if scale == 0 || amount <= 0 || amount > float64(((1<<53)-1)/scale) || float64(int64(amount)) != amount {
		return 0
	}
	return int64(amount) * scale
}
func All(cfg doc) doc {
	messages, settings := web.Map(cfg["messages"]), web.Map(cfg["periodSettings"])
	out := doc{}
	add := func(id string, defaultDuration doc) {
		setting := web.Map(settings[id])
		duration := web.Map(setting["duration"])
		if Threshold(duration) == 0 {
			duration = defaultDuration
		}
		if duration == nil {
			return
		}
		reward := setting
		if defaultDuration != nil {
			reward = web.Map(messages[id])
		}
		out[id] = doc{"id": id, "name": web.String(setting["name"]), "enabled": reward["enabled"] == true, "message": web.String(reward["message"]), "duration": duration, "threshold": Threshold(duration)}
	}
	for id, d := range BuiltIn {
		add(id, d)
	}
	for id := range settings {
		if Custom.MatchString(id) {
			add(id, nil)
		}
	}
	return out
}
