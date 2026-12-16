package vouchers

import (
	"context"
	"net/http"
	"time"

	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type duplicate struct {
	user   int64
	period string
	rows   []doc
}

// Scan in user / period / issuance order. Keep only the duplicate groups,
// not a copy of the complete activated stock.
func (s service) duplicates(ctx context.Context, bot string) ([]duplicate, int, error) {
	opts := options.Find().SetSort(bson.D{{Key: "activatedBy", Value: 1}, {Key: "period", Value: 1}, {Key: "activatedAt", Value: 1}, {Key: "_id", Value: 1}}).SetProjection(doc{"code": 1, "activatedBy": 1, "activatedAt": 1, "period": 1, "allocationKey": 1})
	cur, err := s.db.Collection(loyaltyCollection).Find(ctx, doc{"botId": bot, "activated": true}, opts)
	if err != nil {
		return nil, 0, err
	}
	defer cur.Close(ctx)
	var result []duplicate
	var group duplicate
	total := 0
	flush := func() {
		if len(group.rows) > 1 {
			result = append(result, group)
		}
	}
	for cur.Next(ctx) {
		var row doc
		if err := cur.Decode(&row); err != nil {
			return nil, 0, err
		}
		total++
		user, period := web.Int(row["activatedBy"]), web.String(row["period"])
		if user <= 0 || period == "" {
			continue
		}
		if user != group.user || period != group.period {
			flush()
			group = duplicate{user: user, period: period}
		}
		group.rows = append(group.rows, row)
	}
	flush()
	return result, total, cur.Err()
}

func (s service) diagnose(r *http.Request) (any, error) {
	bot := r.PathValue("botId")
	groups, n, err := s.duplicates(r.Context(), bot)
	if err != nil {
		return nil, err
	}
	accounts := map[int64]doc{}
	ids := []int64{}
	for _, d := range groups {
		if _, exists := accounts[d.user]; !exists {
			ids = append(ids, d.user)
			accounts[d.user] = doc{}
		}
	}
	if len(ids) > 0 {
		opts := options.Find().SetProjection(doc{"_id": 0, "userId": 1, "username": 1, "firstName": 1, "lastName": 1})
		users, err := find(r.Context(), s.db.Collection("users"), doc{"botId": bot, "userId": doc{"$in": ids}}, opts)
		if err != nil {
			return nil, err
		}
		for _, u := range users {
			accounts[web.Int(u["userId"])] = u
			delete(u, "userId")
		}
	}
	rows := []doc{}
	for _, d := range groups {
		codes := []doc{}
		remove := []any{}
		for i, row := range d.rows {
			item := doc{"_id": row["_id"], "code": row["code"]}
			if v, ok := row["activatedAt"]; ok {
				item["activatedAt"] = v
			}
			codes = append(codes, item)
			if i > 0 {
				remove = append(remove, row["code"])
			}
		}
		rows = append(rows, doc{"userId": d.user, "period": d.period, "totalPromoCodes": len(codes), "promoCodes": codes, "keepPromoCode": codes[0]["code"], "removePromoCodes": remove, "userInfo": accounts[d.user]})
	}
	return doc{"success": true, "message": "Диагностика дублированных промокодов завершена", "duplicates": rows,
		"statistics": doc{"totalActivatedPromoCodes": n, "duplicateCases": len(rows), "affectedUsers": len(ids)}}, nil
}

func (s service) release(ctx context.Context, bot string) ([]doc, int, error) {
	groups, _, err := s.duplicates(ctx, bot)
	if err != nil {
		return nil, 0, err
	}
	results := []doc{}
	cleaned := 0
	c := s.db.Collection(loyaltyCollection)
	for _, d := range groups {
		for _, row := range d.rows[1:] {
			item := doc{"userId": d.user, "period": d.period, "removedPromoCode": row["code"], "removedAt": row["activatedAt"]}
			// Never deactivate a voucher that was reassigned since the scan.
			filter := doc{"_id": row["_id"], "botId": bot, "period": d.period, "activated": true, "activatedBy": d.user, "activatedAt": row["activatedAt"], "allocationKey": row["allocationKey"]}
			result, err := c.UpdateOne(ctx, filter, doc{"$set": doc{"activated": false, "activatedBy": nil, "activatedAt": nil}, "$unset": doc{"allocationKey": 1}, "$push": doc{"voucherHistory": doc{"operation": "released", "at": time.Now(), "usedBy": d.user, "usedAt": row["activatedAt"]}}})
			if err != nil || result.ModifiedCount != 1 {
				item["status"], item["error"] = "error", "Запись изменилась или недоступна."
			} else {
				item["status"] = "deactivated"
				cleaned++
			}
			results = append(results, item)
			if ctx.Err() != nil {
				return nil, 0, ctx.Err()
			}
		}
	}
	return results, cleaned, nil
}
func (s service) cleanup(r *http.Request) (any, error) {
	rows, cleaned, err := s.release(r.Context(), r.PathValue("botId"))
	if err != nil {
		return nil, err
	}
	return doc{"success": true, "message": "Очистка дублированных промокодов завершена", "cleanupResults": rows,
		"statistics": doc{"totalDuplicatesFound": len(rows), "successfullyDeactivated": cleaned, "errors": len(rows) - cleaned}}, nil
}
func (s service) cleanupAll(r *http.Request) (any, error) {
	bots, err := find(r.Context(), s.db.Collection("bots"), doc{}, options.Find().SetProjection(doc{"id": 1}))
	if err != nil {
		return nil, err
	}
	results := []doc{}
	cleaned, failed := 0, 0
	for _, bot := range bots {
		id := web.String(bot["id"])
		rows, n, err := s.release(r.Context(), id)
		cleaned += n
		if err != nil || n != len(rows) {
			failed++
			results = append(results, doc{"botId": id, "status": "error", "error": "Не удалось завершить очистку."})
		} else if n > 0 {
			results = append(results, doc{"botId": id, "duplicatesFound": n, "status": "cleaned"})
		}
	}
	return doc{"success": true, "message": "Очистка дублированных промокодов завершена для всех ботов", "results": results,
		"statistics": doc{"totalBots": len(bots), "totalDuplicatesDeactivated": cleaned, "botsProcessed": len(results) - failed, "errors": failed}}, nil
}
