// Package schema declares the same ordered compound keys used by Mongoose.
package schema

import (
	"context"
	"fmt"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func index(fields string, opts ...*options.IndexOptionsBuilder) mongo.IndexModel {
	var keys bson.D
	for _, field := range strings.Fields(fields) {
		dir := 1
		if strings.HasPrefix(field, "-") {
			field = field[1:]
			dir = -1
		}
		keys = append(keys, bson.E{Key: field, Value: dir})
	}
	model := mongo.IndexModel{Keys: keys}
	if len(opts) > 0 {
		model.Options = opts[0]
	}
	return model
}
func Ensure(ctx context.Context, db *mongo.Database) error {
	// The driver appends generated names to option builders. Allocate one per key.
	unique := func() *options.IndexOptionsBuilder { return options.Index().SetUnique(true) }
	sparse := func() *options.IndexOptionsBuilder { return unique().SetSparse(true) }
	activated := index("activatedAt", options.Index().SetPartialFilterExpression(bson.M{"activated": true}))
	allocation := index("allocationKey", sparse())
	specs := map[string][]mongo.IndexModel{
		"bots":              {index("id", unique())},
		"users":             {index("botId userId", unique()), index("botId _id"), index("botId isSubscribed _id"), index("botId -firstSourceDate -_id")},
		"quizstats":         {index("botId userId blockId", unique()), index("completedAt"), index("botId completedAt userId")},
		"triviastats":       {index("botId blockId"), index("completedAt"), index("botId completedAt userId")},
		"promocodes":        {allocation, index("botId quizId activated _id"), index("botId quizId activatedBy activated"), index("botId activated activatedAt activatedBy"), activated},
		"loyalties":         {index("botId userId", unique()), index("identityKey", sparse())},
		"loyaltyconfigs":    {index("botId", unique())},
		"loyaltypromocodes": {index("botId period activated"), allocation, index("botId activatedBy period activated"), index("botId activated activatedAt activatedBy"), activated, index("botId period code", unique())},
		"loyaltycheckjobs": {
			index("botId", unique().SetPartialFilterExpression(bson.M{"status": "running"})),
			index("botId -createdAt"),
			index("served createdAt", options.Index().SetPartialFilterExpression(bson.M{"status": "running", "upper": bson.M{"$exists": true}})),
		},
		"dailyactivitystats":  {index("botId date", unique()), index("botId -date"), index("date")},
		"dailyuseractivities": {index("botId date userId", unique()), index("botId -date"), index("date botId userId")},
		"blockstats":          {index("botId blockId", unique()), index("botId -enterCount")},
		"buttonstats":         {index("botId blockId buttonId", unique()), index("botId -clickCount")},
		"usernavigationpaths": {index("botId userId -timestamp"), index("botId userId sessionId"), index("botId timestamp userId sessionId")},
		"giveaways":           {index("botId -createdAt"), index("botId status")},
	}
	for collection, models := range specs {
		if _, err := db.Collection(collection).Indexes().CreateMany(ctx, models); err != nil {
			return fmt.Errorf("cannot ensure indexes for %s", collection)
		}
	}
	return nil
}
