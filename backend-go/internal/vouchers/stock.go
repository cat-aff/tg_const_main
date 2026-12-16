package vouchers

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"brandbot/internal/rewards"
	"brandbot/internal/telegram"
	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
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
	filters := map[string]doc{"used": {"activated": true}}
	if p.interactive {
		filters["protected"] = merge(unused, doc{"$nor": bson.A{noHistory}})
		unused = merge(unused, noHistory)
	}
	at := time.Now()
	filters["available"] = merge(unused, rewards.NotExpired(at))
	filters["expired"] = merge(unused, doc{"expiresAt": doc{"$lte": at}})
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

func (p pool) counts(ctx context.Context, field string, now time.Time) ([]doc, error) {
	issued := doc{"$eq": bson.A{"$activated", true}}
	eligible := bson.A{doc{"$ne": bson.A{"$activated", true}}}
	if p.interactive {
		for k := range noHistory {
			eligible = append(eligible, doc{"$eq": bson.A{doc{"$ifNull": bson.A{"$" + k, nil}}, nil}})
		}
	}
	count := func(test any) doc { return doc{"$sum": doc{"$cond": bson.A{test, 1, 0}}} }
	fresh := doc{"$gt": bson.A{doc{"$ifNull": bson.A{"$expiresAt", now.Add(time.Hour)}}, now}}
	week := doc{"$and": bson.A{issued, doc{"$gte": bson.A{"$activatedAt", now.Add(-7 * 24 * time.Hour)}}, doc{"$lte": bson.A{"$activatedAt", now}}}}
	group := doc{"_id": "$" + field, "total": doc{"$sum": 1}, "used": count(issued), "eligible": count(doc{"$and": eligible}), "available": count(doc{"$and": bson.A{doc{"$and": eligible}, fresh}}), "issued7d": count(week)}
	match := p.filter
	if match[field] == "" {
		match = doc{"botId": p.filter["botId"]}
	}
	cur, err := p.collection.Aggregate(ctx, bson.A{doc{"$match": match}, doc{"$group": group}}, options.Aggregate().SetHint(stockIndex(field)))
	if err != nil {
		return nil, err
	}
	var rows []doc
	err = cur.All(ctx, &rows)
	return rows, err
}

func (s service) overview(r *http.Request) (any, error) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	bot := r.PathValue("botId")
	if _, err := s.findBot(ctx, bot, false); err != nil {
		return nil, err
	}
	all, err := s.summary(ctx, bot)
	if err != nil {
		return nil, err
	}
	cfg, err := s.config(ctx, bot)
	if err != nil {
		return nil, err
	}
	return doc{"interactive": stockRows(all, "interactive"), "loyalty": stockRows(all, "loyalty"), "config": cfg, "defaultThreshold": DefaultThreshold}, nil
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
	validStatus := out.status == "all" || out.status == "expired" || out.status == "used" || out.status == "available" || out.status == "protected" && interactive
	if err != nil || out.page < 1 || out.page > 10000 || !validStatus || telegram.UTF16Length(q.Get("search")) > 128 || len(q["search"]) > 1 || len(q["status"]) > 1 || len(q["page"]) > 1 {
		return filters{}, failure{400, "Некорректный фильтр ваучеров."}
	}
	return out, nil
}

var codeFields = doc{"code": 1, "expiresAt": 1, "createdAt": 1, "batchId": 1, "activated": 1, "activatedAt": 1, "activatedBy": 1, "allocationKey": 1}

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
	field := "period"
	if p.interactive {
		field = "quizId"
	}
	g, ctx := errgroup.WithContext(r.Context())
	var rows []doc
	g.Go(func() error {
		opts := options.Find().SetHint(stockIndex(field)).SetSort(doc{"_id": 1}).SetProjection(codeFields).SetLimit(pageSize).SetSkip(int64(f.page-1) * pageSize)
		cur, err := p.collection.Find(ctx, query, opts)
		if err != nil {
			return err
		}
		return cur.All(ctx, &rows)
	})
	var total int64
	if f.search != "" {
		g.Go(func() error { var err error; total, err = p.collection.CountDocuments(ctx, query); return err })
	}
	var counts []doc
	g.Go(func() error {
		var err error
		counts, err = p.counts(ctx, field, time.Now())
		return err
	})
	var setting doc
	g.Go(func() error {
		err := s.db.Collection(settings).FindOne(ctx, doc{"_id": r.PathValue("botId") + "/" + p.key()}).Decode(&setting)
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil
		}
		return err
	})
	if err = g.Wait(); err != nil {
		return nil, err
	}
	threshold := int64(DefaultThreshold)
	if setting != nil {
		threshold = web.Int(setting["threshold"])
	}
	var summary doc
	if len(counts) > 0 {
		summary = counts[0]
	}
	stock := forecast(summary, threshold)
	out := doc{"available": stock.Available, "used": stock.Used, "protected": stock.Protected, "expired": stock.Expired, "threshold": threshold, "page": f.page, "pageSize": pageSize}
	if f.search == "" {
		if f.status == "all" {
			total = web.Int(summary["total"])
		} else {
			total = web.Int(out[f.status])
		}
	}
	result := make([]doc, len(rows))
	for i, row := range rows {
		result[i] = doc{"id": web.String(row["_id"]), "code": row["code"], "used": row["activated"] == true, "usedBy": owner(row), "protected": p.interactive && protected(row), "expired": expired(row, p.interactive), "expiresAt": row["expiresAt"], "usedAt": row["activatedAt"]}
	}
	out["rows"], out["total"] = result, total
	return out, nil
}
