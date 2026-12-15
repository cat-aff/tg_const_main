package vouchers

import (
	"context"
	"maps"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"brandbot/internal/telegram"
	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"golang.org/x/sync/errgroup"
)

const pageSize = 50

var noHistory = doc{"activatedAt": nil, "activatedBy": nil, "allocationKey": nil}

func merge(parts ...doc) doc {
	result := doc{}
	for _, m := range parts {
		maps.Copy(result, m)
	}
	return result
}
func protected(row doc) bool {
	if row["activated"] == true {
		return false
	}
	for k := range noHistory {
		if row[k] != nil {
			return true
		}
	}
	return false
}
func (p pool) statuses() map[string]doc {
	unused := doc{"activated": doc{"$ne": true}}
	filters := map[string]doc{"used": {"activated": true}, "available": unused}
	if p.interactive {
		filters["available"] = merge(unused, noHistory)
		filters["protected"] = merge(unused, doc{"$nor": bson.A{noHistory}})
	}
	return filters
}
func (p pool) unused() doc { return merge(p.filter, p.statuses()["available"]) }
func (p pool) remove(ctx context.Context) (int64, error) {
	result, err := p.collection.DeleteMany(ctx, p.unused())
	if err != nil {
		return 0, err
	}
	return result.DeletedCount, nil
}
func (s service) remove(r *http.Request, p pool) (any, error) {
	deleted, err := p.remove(r.Context())
	return doc{"deleted": deleted}, err
}

func (p pool) stock(ctx context.Context, field string) ([]doc, error) {
	// Aggregate counts in Mongo instead of reading every promo code into Go.
	issued := doc{"$eq": bson.A{"$activated", true}}
	checks := bson.A{doc{"$ne": bson.A{doc{"$ifNull": bson.A{"$activated", false}}, true}}}
	if p.interactive {
		for k := range noHistory {
			checks = append(checks, doc{"$eq": bson.A{doc{"$ifNull": bson.A{"$" + k, nil}}, nil}})
		}
	}
	count := func(test any) doc { return doc{"$sum": doc{"$cond": bson.A{test, 1, 0}}} }
	group := doc{"_id": "$" + field, "total": doc{"$sum": 1}, "used": count(issued), "available": count(doc{"$and": checks})}
	cursor, err := p.collection.Aggregate(ctx, bson.A{doc{"$match": doc{"botId": p.filter["botId"]}}, doc{"$group": group}, doc{"$sort": doc{"_id": 1}}})
	if err != nil {
		return nil, err
	}
	var rows []doc
	if err = cursor.All(ctx, &rows); err != nil {
		return nil, err
	}
	out := []doc{}
	for _, row := range rows {
		if row["_id"] == nil {
			continue
		}
		used, available := web.Int(row["used"]), web.Int(row["available"])
		item := doc{"id": web.String(row["_id"]), "used": used, "available": available}
		if n := web.Int(row["total"]) - used - available; n > 0 {
			item["protected"] = n
		}
		out = append(out, item)
	}
	return out, nil
}
func (s service) overview(r *http.Request) (any, error) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	bot := r.PathValue("botId")
	if _, err := s.findBot(ctx, bot, false); err != nil {
		return nil, err
	}
	g, ctx := errgroup.WithContext(ctx)
	var quiz, loyalty []doc
	var cfg doc
	g.Go(func() error { var err error; quiz, err = s.quizPool(bot, "").stock(ctx, "quizId"); return err })
	g.Go(func() error { var err error; loyalty, err = s.loyaltyPool(bot, "").stock(ctx, "period"); return err })
	g.Go(func() error { var err error; cfg, err = s.config(ctx, bot); return err })
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return doc{"interactive": quiz, "loyalty": loyalty, "config": cfg}, nil
}

type filters struct {
	page   int
	status string
	search string
}

func parseFilters(r *http.Request, interactive bool) (filters, error) {
	q := r.URL.Query()
	out := filters{page: 1, status: "all", search: strings.TrimSpace(q.Get("search"))}
	var err error
	if q.Has("page") {
		out.page, err = strconv.Atoi(q.Get("page"))
	}
	if q.Has("status") {
		out.status = q.Get("status")
	}
	validStatus := out.status == "all" || out.status == "used" || out.status == "available" || out.status == "protected" && interactive
	if err != nil || out.page < 1 || out.page > 10000 || !validStatus || telegram.UTF16Length(q.Get("search")) > 128 || len(q["search"]) > 1 || len(q["status"]) > 1 || len(q["page"]) > 1 {
		return filters{}, failure{400, "Некорректный фильтр ваучеров."}
	}
	return out, nil
}

var codeFields = doc{"code": 1, "activated": 1, "activatedAt": 1, "activatedBy": 1, "allocationKey": 1}

func owner(row doc) any {
	if row["activatedBy"] != nil {
		return row["activatedBy"]
	}
	return ""
}
func (s service) page(r *http.Request, p pool) (any, error) {
	f, err := parseFilters(r, p.interactive)
	if err != nil {
		return nil, err
	}
	status := p.statuses()
	query := merge(p.filter, status[f.status])
	if f.search != "" {
		query["code"] = doc{"$regex": regexp.QuoteMeta(f.search), "$options": "i"}
	}
	g, ctx := errgroup.WithContext(r.Context())
	var rows []doc
	g.Go(func() error {
		opts := options.Find().SetSort(doc{"_id": 1}).SetProjection(codeFields).SetLimit(pageSize).SetSkip(int64(f.page-1) * pageSize)
		cur, err := p.collection.Find(ctx, query, opts)
		if err != nil {
			return err
		}
		return cur.All(ctx, &rows)
	})
	counts := map[string]*int64{}
	for k, filter := range status {
		var n int64
		counts[k] = &n
		g.Go(func() error {
			var err error
			n, err = p.collection.CountDocuments(ctx, merge(p.filter, filter))
			return err
		})
	}
	var total int64
	if f.search != "" {
		g.Go(func() error { var err error; total, err = p.collection.CountDocuments(ctx, query); return err })
	}
	if err = g.Wait(); err != nil {
		return nil, err
	}
	out := doc{"protected": 0, "page": f.page, "pageSize": pageSize}
	for key, n := range counts {
		out[key] = *n
		if f.search == "" && (f.status == "all" || f.status == key) {
			total += *n
		}
	}
	result := make([]doc, len(rows))
	for i, row := range rows {
		result[i] = doc{"id": web.String(row["_id"]), "code": row["code"], "used": row["activated"] == true, "usedBy": owner(row), "protected": p.interactive && protected(row)}
	}
	out["rows"], out["total"] = result, total
	return out, nil
}
