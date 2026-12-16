package reports

import (
	"context"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"golang.org/x/sync/errgroup"
)

func dayKey(field string) bson.M {
	return bson.M{"$dateToString": bson.M{"date": "$" + field, "format": "%Y-%m-%d"}}
}

func visitorGroup() bson.M {
	pair := bson.D{{Key: "botId", Value: "$botId"}, {Key: "userId", Value: "$userId"}}
	return bson.M{"$group": bson.M{"_id": pair, "lastSeen": bson.M{"$max": "$date"}}}
}

func audienceStages(presets bool) []bson.M {
	if !presets {
		return []bson.M{visitorGroup(), {"$count": "count"}}
	}
	return []bson.M{
		visitorGroup(),
		{"$group": bson.M{"_id": dayKey("lastSeen"), "count": bson.M{"$sum": 1}}},
	}
}

func (s *Service) load(ctx context.Context, first, last time.Time, bot string, presets bool) (snapshot, error) {
	var audience []audienceCount
	days, err := s.totals(ctx, first, last, bot, &audience, audienceStages(presets)...)
	return snapshot{daily: days, audience: audience}, err
}

// The dashboard worker needs per-visitor last dates to merge overlapping
// windows. Ad hoc reports only need counts, so Mongo groups those in place.
func (s *Service) totals(ctx context.Context, first, last time.Time, bot string, audience any, stages ...bson.M) ([]Day, error) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	g, ctx := errgroup.WithContext(ctx)
	bounds := bson.M{"$gte": first, "$lt": last.AddDate(0, 0, 1)}
	query := func(collection, field string, target any, stages ...bson.M) {
		match := bson.M{field: bounds}
		if bot != "" {
			match["botId"] = bot
		}
		if field == "activatedAt" {
			match["activated"] = true
		}
		pipeline := append([]bson.M{{"$match": match}}, stages...)
		g.Go(func() error {
			cursor, err := s.db.Collection(collection).Aggregate(ctx, pipeline)
			if err != nil {
				return err
			}
			return cursor.All(ctx, target)
		})
	}
	var activity, quizzes, trivias, promos, loyalty []Day
	query("dailyuseractivities", "date", audience, stages...)
	query("dailyactivitystats", "date", &activity, bson.M{"$group": bson.M{
		"_id": dayKey("date"), "active": bson.M{"$sum": "$activeUsers"},
		"starts": bson.M{"$sum": "$totalCommands"}, "clicks": bson.M{"$sum": "$totalButtonClicks"},
	}})
	count := func(collection, field, metric string, rows *[]Day) {
		query(collection, field, rows, bson.M{"$group": bson.M{"_id": dayKey(field), metric: bson.M{"$sum": 1}}})
	}
	count("quizstats", "completedAt", "quizzes", &quizzes)
	count("triviastats", "completedAt", "quizzes", &trivias)
	count("promocodes", "activatedAt", "vouchers", &promos)
	count("loyaltypromocodes", "activatedAt", "vouchers", &loyalty)
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return merge(activity, quizzes, trivias, promos, loyalty), nil
}
