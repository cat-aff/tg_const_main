package vouchers

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"brandbot/internal/rewards"
	"brandbot/internal/telegram"
	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func codeList(raw []any) ([]string, error) {
	bad := failure{400, "Проверьте список кодов. За раз можно добавить до 20 000 кодов."}
	if len(raw) == 0 || len(raw) > 20000 {
		return nil, bad
	}
	seen := map[string]bool{}
	codes := make([]string, 0, len(raw))
	for _, item := range raw {
		code, ok := item.(string)
		if !ok || telegram.UTF16Length(code) > 256 || strings.ContainsAny(code, "\r\n\x00") {
			return nil, bad
		}
		code = strings.TrimSpace(code)
		if code == "" {
			return nil, bad
		}
		if !seen[code] {
			seen[code] = true
			codes = append(codes, code)
		}
	}
	return codes, nil
}

func duplicateOnly(err error) bool {
	var bulk mongo.BulkWriteException
	if !errors.As(err, &bulk) || bulk.WriteConcernError != nil || len(bulk.WriteErrors) == 0 {
		return false
	}
	for _, item := range bulk.WriteErrors {
		if item.Code != 11000 {
			return false
		}
	}
	return true
}

// A quiz voucher is unique across campaigns. Loyalty vouchers are unique
// inside a bot and period. Neither path overwrites an existing assignment.
func (p pool) insert(ctx context.Context, key doc, codes []string, a audit) (int64, error) {
	writes := make([]mongo.WriteModel, len(codes))
	fields := a.fields()
	if p.interactive {
		fields["studioImport"] = true
	}
	for i, code := range codes {
		filter := merge(key, doc{"code": code})
		row := merge(p.filter, fields, doc{"_id": bson.NewObjectID(), "code": code, "activated": false})
		writes[i] = mongo.NewUpdateOneModel().SetFilter(filter).SetUpdate(doc{"$setOnInsert": row}).SetUpsert(true)
	}
	result, err := p.collection.BulkWrite(ctx, writes, options.BulkWrite().SetOrdered(false))
	if err != nil && !duplicateOnly(err) {
		return 0, err
	}
	if result == nil {
		return 0, err
	}
	return result.UpsertedCount, nil
}

func (s service) refill(r *http.Request, p pool) (any, error) {
	body, err := web.Read(r)
	if err != nil {
		return nil, failure{400, "Некорректный запрос."}
	}
	codes, err := codeList(web.List(body["codes"]))
	if err != nil {
		return nil, err
	}
	key := p.filter
	if p.interactive {
		key = doc{}
	}
	query := merge(key, doc{"code": doc{"$in": codes}})
	status := p.statuses()
	transferable := merge(status["available"], doc{"$nor": bson.A{p.filter}})
	var added, moved int64
	var expiry *time.Time
	op := "import"
	if body["moveUnused"] == true {
		if !p.interactive {
			return nil, failure{400, "Этот запас не поддерживает перенос кодов."}
		}
		op = "move"
	}
	if raw, ok := body["expiresAt"]; ok && raw != nil {
		at, err := time.Parse(time.RFC3339, web.String(raw))
		if err != nil || !at.After(time.Now()) || op == "move" {
			return nil, failure{400, "Укажите будущий срок действия для новых кодов."}
		}
		expiry = &at
	}
	a, err := s.begin(r, p, op, len(codes), expiry)
	if err != nil {
		return nil, err
	}
	if op == "move" {
		// Recheck expiration and unissued status at the moment of transfer.
		result, e := p.collection.UpdateMany(r.Context(), merge(query, transferable, rewards.NotExpired(time.Now())), a.transfer(p.filter))
		err = e
		if result != nil {
			moved = result.ModifiedCount
		}
	} else {
		added, err = p.insert(r.Context(), key, codes, a)
	}
	if err = a.finish(r.Context(), added, moved, err); err != nil {
		return nil, err
	}
	states := map[string]doc{"issued": status["used"], "expired": status["expired"], "availableHere": p.unused()}
	if p.interactive {
		states["transferable"] = transferable
		states["protected"] = status["protected"]
	}
	facets := doc{}
	for name, filter := range states {
		facets[name] = bson.A{doc{"$match": filter}, doc{"$count": "n"}}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	cursor, err := p.collection.Aggregate(ctx, bson.A{doc{"$match": query}, doc{"$facet": facets}})
	if err != nil {
		return nil, err
	}
	var counts []doc
	if err = cursor.All(ctx, &counts); err != nil {
		return nil, err
	}
	result := doc{"added": added, "moved": moved, "skipped": int64(len(codes)) - added - moved, "transferable": 0, "protected": 0}
	for name := range states {
		result[name] = 0
		if len(counts) > 0 {
			if rows := web.List(counts[0][name]); len(rows) > 0 {
				result[name] = web.Int(web.Map(rows[0])["n"])
			}
		}
	}
	return result, nil
}
