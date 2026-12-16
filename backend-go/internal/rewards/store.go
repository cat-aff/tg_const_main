package rewards

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"brandbot/internal/periods"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type Store struct{ db *mongo.Database }

// Both the standalone API and the migration adapter require the same
// uniqueness guarantees before issuing any rewards.
func Open(ctx context.Context, db *mongo.Database) (*Store, error) {
	for collection, key := range map[string]string{"promocodes": "allocationKey", "loyaltypromocodes": "allocationKey", "loyalties": "identityKey"} {
		indexes, err := db.Collection(collection).Indexes().ListSpecifications(ctx)
		if err != nil {
			return nil, err
		}
		ok := false
		for _, idx := range indexes {
			fields, err := idx.KeysDocument.Elements()
			if err != nil {
				return nil, err
			}
			if len(fields) == 1 && fields[0].Key() == key && idx.Unique != nil && *idx.Unique && idx.Sparse != nil && *idx.Sparse {
				ok = true
			}
		}
		if !ok {
			return nil, fmt.Errorf("missing unique sparse index on %s.%s", collection, key)
		}
	}
	return &Store{db: db}, nil
}

// JSON.stringify preserves line separators. Skip already escaped backslashes.
var jsEscapes = strings.NewReplacer(`\\`, `\\`, `\u2028`, "\u2028", `\u2029`, "\u2029")

// Same field order and escaping as JSON.stringify in the Node writers.
func identity(values ...any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(values); err != nil {
		panic(err)
	}
	return jsEscapes.Replace(string(bytes.TrimSpace(buf.Bytes())))
}

type Claim struct {
	Code    string
	Created bool
	Found   bool
}

func (s *Store) Quiz(ctx context.Context, bot, quiz string, user int64) (Claim, error) {
	return s.claim(ctx, "promocodes", bson.M{"botId": bot, "quizId": quiz}, user, identity(bot, quiz, user))
}

// NotExpired is shared by the stock screens and the atomic claim filter.
// Older uploads have no expiry. Issued codes keep their original owner.
func NotExpired(at time.Time) bson.M {
	return bson.M{"$or": bson.A{bson.M{"expiresAt": nil}, bson.M{"expiresAt": bson.M{"$gt": at}}}}
}

func (s *Store) claim(ctx context.Context, collection string, scope bson.M, user int64, key string) (Claim, error) {
	codes := s.db.Collection(collection)
	assigned := bson.M{"activated": true, "activatedBy": user}
	for k, v := range scope {
		assigned[k] = v
	}
	projection := bson.M{"code": 1}
	var voucher struct{ Code string }
	existing := func() (Claim, error) {
		err := codes.FindOne(ctx, assigned, options.FindOne().SetProjection(projection)).Decode(&voucher)
		if errors.Is(err, mongo.ErrNoDocuments) {
			return Claim{}, nil
		}
		if err != nil {
			return Claim{}, err
		}
		return Claim{Code: voucher.Code, Found: true}, nil
	}
	if c, err := existing(); err != nil || c.Found {
		return c, err
	}

	if collection == "promocodes" {
		// A reimported quiz voucher with issuance history is protected.
		scope["activated"] = bson.M{"$ne": true}
		for _, k := range []string{"activatedBy", "activatedAt", "allocationKey"} {
			scope[k] = nil
		}
	} else {
		scope["activated"] = false
	}
	now := time.Now()
	scope["$or"] = NotExpired(now)["$or"]
	update := bson.M{"$set": bson.M{"activated": true, "activatedBy": user, "activatedAt": now, "allocationKey": key}}
	opts := options.FindOneAndUpdate().SetSort(bson.D{{Key: "_id", Value: 1}}).SetReturnDocument(options.After).SetProjection(projection)
	err := codes.FindOneAndUpdate(ctx, scope, update, opts).Decode(&voucher)
	if err == nil {
		return Claim{Code: voucher.Code, Found: true, Created: true}, nil
	}
	// A parallel Node or Go request may have claimed the last available code.
	if !errors.Is(err, mongo.ErrNoDocuments) && !mongo.IsDuplicateKeyError(err) {
		return Claim{}, err
	}
	c, readErr := existing()
	if readErr == nil && !c.Found && mongo.IsDuplicateKeyError(err) {
		return Claim{}, err
	}
	return c, readErr
}

func (s *Store) allocate(ctx context.Context, bot string, user int64, period string) (Claim, error) {
	c, err := s.claim(ctx, "loyaltypromocodes", bson.M{"botId": bot, "period": period}, user, identity(bot, user, period))
	if err != nil || !c.Found {
		return c, err
	}
	// A retry repairs flags after an interrupted write. Historical databases
	// may contain multiple loyalty records for a user.
	userField, field := "loyaltyRewards.", "rewards."
	if periods.Custom.MatchString(period) {
		userField, field = "customLoyaltyRewards.", "customRewards."
	}
	filter := bson.M{"botId": bot, "userId": user}
	_, err = s.db.Collection("users").UpdateMany(ctx, filter, bson.M{"$set": bson.M{userField + period: true}})
	if err != nil {
		return c, err
	}
	records := s.db.Collection("loyalties")
	flags := bson.M{"$set": bson.M{field + period: true}}
	result, err := records.UpdateMany(ctx, filter, flags)
	if err != nil || result.MatchedCount > 0 {
		return c, err
	}
	upsert := bson.M{"$set": flags["$set"], "$setOnInsert": bson.M{"identityKey": identity(bot, user)}}
	_, err = records.UpdateOne(ctx, filter, upsert, options.UpdateOne().SetUpsert(true))
	if mongo.IsDuplicateKeyError(err) {
		result, retryErr := records.UpdateMany(ctx, filter, flags)
		if retryErr != nil {
			return c, retryErr
		}
		if result.MatchedCount > 0 {
			return c, nil
		}
	}
	return c, err
}

func (s *Store) complete(ctx context.Context, req Check, due []string) (map[string]bool, error) {
	filter := bson.M{"botId": req.BotID, "activatedBy": req.User.ID, "activated": true, "period": bson.M{"$in": due}}
	cursor, err := s.db.Collection("loyaltypromocodes").Find(ctx, filter, options.Find().SetProjection(bson.M{"period": 1}))
	if err != nil {
		return nil, err
	}
	var rows []struct{ Period string }
	if err = cursor.All(ctx, &rows); err != nil {
		return nil, err
	}
	var flags struct {
		BuiltIn map[string]bool `bson:"rewards"`
		Custom  map[string]bool `bson:"customRewards"`
	}
	err = s.db.Collection("loyalties").FindOne(ctx, bson.M{"botId": req.BotID, "userId": req.User.ID},
		options.FindOne().SetProjection(bson.M{"rewards": 1, "customRewards": 1})).Decode(&flags)
	if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return nil, err
	}
	done := map[string]bool{}
	for _, row := range rows {
		id := row.Period
		if periods.Custom.MatchString(id) {
			done[id] = flags.Custom[id] && req.User.Custom[id]
		} else {
			done[id] = flags.BuiltIn[id] && req.User.BuiltIn[id]
		}
	}
	return done, nil
}
