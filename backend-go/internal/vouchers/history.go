package vouchers

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"brandbot/internal/adminauth"
	"brandbot/internal/studio"
	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// A claim moves its index key from activated=false to activated=true.
// Scans on that index can double count the same document after a Mongo
// cursor yield. Stock and page scans instead follow immutable order by ID.
func stockIndex(field string) bson.D {
	return bson.D{{Key: "botId", Value: 1}, {Key: field, Value: 1}, {Key: "_id", Value: 1}}
}

// Reuse existing code-first indexes (including legacy unique indexes). Do not
// enforce global uniqueness on loyalty codes, which belong to one period.
func EnsureIndexes(ctx context.Context, db *mongo.Database) error {
	for name, scope := range map[string]string{quizCollection: "quizId", loyaltyCollection: "period"} {
		c := db.Collection(name)
		if _, err := c.Indexes().CreateOne(ctx, mongo.IndexModel{Keys: stockIndex(scope)}); err != nil {
			return err
		}
		indexes, err := c.Indexes().ListSpecifications(ctx)
		if err != nil {
			return err
		}
		found, uniqueCode := false, false
		for _, i := range indexes {
			fields, err := i.KeysDocument.Elements()
			if err != nil {
				return err
			}
			if len(fields) > 0 && fields[0].Key() == "code" && !(len(fields) > 1 && fields[1].Key() == "studioImport") {
				found = true
				if len(fields) == 1 && i.Unique != nil && *i.Unique {
					uniqueCode = true
				}
			}
		}
		// Some legacy quiz databases have no unique code index. Preserve
		// their rows, but fence concurrent upserts of new codes in Mongo.
		if name == quizCollection && !uniqueCode {
			opts := options.Index().SetUnique(true).SetPartialFilterExpression(doc{"studioImport": true})
			keys := bson.D{{Key: "code", Value: 1}, {Key: "studioImport", Value: 1}}
			if _, err := c.Indexes().CreateOne(ctx, mongo.IndexModel{Keys: keys, Options: opts}); err != nil {
				return err
			}
		}
		if !found {
			if _, err := c.Indexes().CreateOne(ctx, mongo.IndexModel{Keys: bson.D{{Key: "code", Value: 1}, {Key: "botId", Value: 1}}}); err != nil {
				return err
			}
		}
	}
	if _, err := db.Collection(settings).Indexes().CreateOne(ctx, mongo.IndexModel{Keys: doc{"botId": 1}}); err != nil {
		return err
	}
	_, err := db.Collection(importsCollection).Indexes().CreateOne(ctx, mongo.IndexModel{Keys: bson.D{{Key: "botId", Value: 1}, {Key: "pool", Value: 1}, {Key: "_id", Value: -1}}})
	return err
}

// Store a batch summary, never another copy of the raw codes. The batch ID
// is linked atomically to each successful insert or move. An interrupted batch
// remains visible even if its request was cancelled after a partial write.
type audit struct {
	collection *mongo.Collection
	id         bson.ObjectID
	at         time.Time
	expires    *time.Time
}

func (s service) begin(r *http.Request, p pool, operation string, n int, expiry *time.Time) (audit, error) {
	a := audit{s.db.Collection(importsCollection), bson.NewObjectID(), time.Now().UTC(), expiry}
	_, err := a.collection.InsertOne(r.Context(), doc{"_id": a.id, "createdAt": a.at, "actor": adminauth.ActorID(r), "botId": p.filter["botId"], "pool": p.key(), "operation": operation, "total": n, "expiresAt": expiry, "status": "pending"})
	return a, err
}

func (a audit) fields() doc {
	row := doc{"batchId": a.id, "createdAt": a.at}
	if a.expires != nil {
		row["expiresAt"] = *a.expires
	}
	return row
}
func (a audit) finish(ctx context.Context, added, moved int64, err error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
	defer cancel()
	status := "complete"
	if err != nil {
		status = "interrupted"
	}
	_, saveErr := a.collection.UpdateOne(ctx, doc{"_id": a.id}, doc{"$set": doc{"status": status, "added": added, "moved": moved}})
	if err != nil {
		return err
	}
	return saveErr
}

func (s service) imports(r *http.Request, p pool) (any, error) {
	page := 1
	if raw := r.URL.Query().Get("page"); raw != "" {
		page, _ = strconv.Atoi(raw)
		if page < 1 || page > 10000 {
			return nil, failure{400, "Некорректная страница."}
		}
	}
	const limit = 20
	opts := options.Find().SetSort(doc{"_id": -1}).SetSkip(int64(page-1) * limit).SetLimit(limit + 1)
	rows, err := find(r.Context(), s.db.Collection(importsCollection), doc{"botId": p.filter["botId"], "pool": p.key()}, opts)
	if err != nil {
		return nil, err
	}
	return doc{"rows": rows[:min(limit, len(rows))], "more": len(rows) > limit}, nil
}

// Archive the old pool and any prior issuance in the same write that makes
// the code available. Neither operation extends the voucher's expiration.
func (a audit) transfer(target doc) mongo.Pipeline {
	return a.reassign(target, false)
}

func (a audit) reassign(target doc, renew bool) mongo.Pipeline {
	previous := doc{"botId": "$botId", "quizId": "$quizId", "batchId": "$batchId", "at": a.at, "operation": "moved"}
	fields := merge(target, doc{"activated": false, "batchId": a.id})
	if renew {
		previous["operation"] = "renewed"
		previous["usedBy"] = "$activatedBy"
		previous["usedAt"] = "$activatedAt"
		previous["allocationKey"] = "$allocationKey"
		for key := range noHistory {
			fields[key] = "$$REMOVE"
		}
	}
	fields["voucherHistory"] = doc{"$concatArrays": bson.A{doc{"$ifNull": bson.A{"$voucherHistory", bson.A{}}}, bson.A{previous}}}
	return mongo.Pipeline{bson.D{{Key: "$set", Value: fields}}}
}

func (s service) search(r *http.Request) (any, error) {
	var query struct{ Code string }
	if web.Decode(r, &query, 4096) != nil {
		return nil, failure{400, "Некорректный запрос."}
	}
	query.Code = strings.TrimSpace(query.Code)
	if _, err := codeList([]any{query.Code}); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()
	matches := []doc{}
	const limit = 100
	for _, name := range []string{quizCollection, loyaltyCollection} {
		fields := merge(codeFields, doc{"botId": 1, "quizId": 1, "period": 1})
		for _, key := range []string{"operation", "botId", "quizId", "batchId", "at", "usedAt", "usedBy"} {
			fields["voucherHistory."+key] = 1
		}
		rows, err := find(ctx, s.db.Collection(name), doc{"code": query.Code}, options.Find().SetProjection(fields).SetLimit(limit+1))
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			interactive := name == quizCollection
			state := "available"
			switch {
			case row["activated"] == true:
				state = "used"
			case interactive && protected(row):
				state = "protected"
			case expired(row, interactive):
				state = "expired"
			}
			matches = append(matches, doc{"id": row["_id"], "botId": row["botId"], "quizId": row["quizId"], "period": row["period"], "state": state, "createdAt": row["createdAt"], "usedAt": row["activatedAt"], "usedBy": owner(row), "expiresAt": row["expiresAt"], "history": row["voucherHistory"], "batchId": row["batchId"]})
		}
	}
	rows := matches[:min(limit, len(matches))]
	ids := []string{}
	for _, row := range rows {
		if row["quizId"] != nil {
			ids = append(ids, web.String(row["botId"]))
		}
	}
	if len(ids) > 0 {
		projection := doc{"id": 1, "studioDraft.archivedCampaigns": 1}
		for _, prefix := range []string{"editorState.blocks.", "studioDraft.blocks."} {
			for _, key := range []string{"id", "type", "title", "name"} {
				projection[prefix+key] = 1
			}
		}
		bots, err := find(ctx, s.db.Collection("bots"), doc{"id": doc{"$in": ids}}, options.Find().SetProjection(projection))
		if err != nil {
			return nil, err
		}
		byID := map[string]doc{}
		for _, bot := range bots {
			byID[web.String(bot["id"])] = bot
		}
		for _, row := range rows {
			if row["quizId"] == nil {
				continue
			}
			block := studio.InteractiveBlock(byID[web.String(row["botId"])], web.String(row["quizId"]))
			row["kind"] = block["type"]
			row["title"] = web.String(block["title"])
			if row["title"] == "" {
				row["title"] = web.String(block["name"])
			}
		}
	}
	return doc{"rows": rows, "truncated": len(matches) > limit}, nil
}
