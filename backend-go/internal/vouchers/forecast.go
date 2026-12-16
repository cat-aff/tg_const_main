package vouchers

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"
)

const DefaultThreshold = 10
const settings = "voucher_thresholds"
const importsCollection = "voucher_imports"

type StockInfo struct {
	Available int64    `json:"available"`
	Used      int64    `json:"used"`
	Protected int64    `json:"protected"`
	Expired   int64    `json:"expired"`
	Threshold int64    `json:"threshold"`
	Issued7d  int64    `json:"issued7d"`
	DaysLeft  *float64 `json:"daysLeft"`
	Low       bool     `json:"low"`
}

func date(value any) time.Time {
	switch d := value.(type) {
	case bson.DateTime:
		return d.Time()
	case time.Time:
		return d
	}
	return time.Time{}
}
func expired(row doc, interactive bool) bool {
	expiry := date(row["expiresAt"])
	return row["activated"] != true && !(interactive && protected(row)) && !expiry.IsZero() && !expiry.After(time.Now())
}

func forecast(row doc, threshold int64) StockInfo {
	available, used, eligible := web.Int(row["available"]), web.Int(row["used"]), web.Int(row["eligible"])
	info := StockInfo{Available: available, Used: used, Expired: eligible - available, Protected: web.Int(row["total"]) - eligible - used, Threshold: threshold, Issued7d: web.Int(row["issued7d"]), Low: available <= threshold}
	if info.Issued7d > 0 {
		days := math.Round(float64(available)*70/float64(info.Issued7d)) / 10
		info.DaysLeft = &days
	}
	return info
}

// Only the summary screen uses a short snapshot. Claims, exports, detailed
// pages and the worker always read Mongo directly. A concurrent admin write
// detaches the entire entry, so an older scan cannot repopulate the cache.
type stockView struct {
	until time.Time
	stock map[string]StockInfo
}
type viewEntry struct {
	reads  singleflight.Group
	latest atomic.Pointer[stockView]
}

func (s service) summary(ctx context.Context, bot string) (map[string]StockInfo, error) {
	v, _ := s.views.LoadOrStore(bot, &viewEntry{})
	entry := v.(*viewEntry)
	if item := entry.latest.Load(); item != nil && time.Now().Before(item.until) {
		return item.stock, nil
	}
	return mergedStock(ctx, &entry.reads, "view", func(scan context.Context) (map[string]StockInfo, error) {
		start := time.Now()
		stock, err := readStock(scan, s.db, bot)
		if err == nil {
			entry.latest.Store(&stockView{until: start.Add(15 * time.Second), stock: stock})
		}
		return stock, err
	})
}

var stockReads singleflight.Group

// Stock groups data in Mongo, with a fixed query count independent of the
// number of campaigns. Missing pools are resolved by the caller from the
// published scenario. A custom threshold is retained even for an empty pool.
func Stock(ctx context.Context, db *mongo.Database, bot string) (map[string]StockInfo, error) {
	return mergedStock(ctx, &stockReads, fmt.Sprintf("%p/%s", db, bot), func(scan context.Context) (map[string]StockInfo, error) { return readStock(scan, db, bot) })
}
func mergedStock(ctx context.Context, group *singleflight.Group, key string, load func(context.Context) (map[string]StockInfo, error)) (map[string]StockInfo, error) {
	result := group.DoChan(key, func() (any, error) {
		scan, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		return load(scan)
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case out := <-result:
		if out.Err != nil {
			return nil, out.Err
		}
		return out.Val.(map[string]StockInfo), nil
	}
}
func readStock(ctx context.Context, db *mongo.Database, bot string) (map[string]StockInfo, error) {
	s := service{db: db}
	var interactive, loyalty, limits []doc
	group, ctx := errgroup.WithContext(ctx)
	now := time.Now()
	group.Go(func() error {
		var err error
		interactive, err = s.quizPool(bot, "").counts(ctx, "quizId", now)
		return err
	})
	group.Go(func() error {
		var err error
		loyalty, err = s.loyaltyPool(bot, "").counts(ctx, "period", now)
		return err
	})
	group.Go(func() error {
		var err error
		limits, err = find(ctx, db.Collection(settings), doc{"botId": bot}, options.Find())
		return err
	})
	if err := group.Wait(); err != nil {
		return nil, err
	}
	result := map[string]StockInfo{}
	for _, item := range limits {
		result[web.String(item["pool"])] = forecast(nil, web.Int(item["threshold"]))
	}
	for family, rows := range map[string][]doc{"interactive": interactive, "loyalty": loyalty} {
		for _, row := range rows {
			id := web.String(row["_id"])
			if id == "" {
				continue
			}
			k := family + "/" + id
			threshold := int64(DefaultThreshold)
			if saved, ok := result[k]; ok {
				threshold = saved.Threshold
			}
			result[k] = forecast(row, threshold)
		}
	}
	return result, nil
}

type stockRow struct {
	ID string `json:"id"`
	StockInfo
}

func stockRows(stock map[string]StockInfo, family string) []stockRow {
	rows := []stockRow{}
	for key, item := range stock {
		if scope, ok := strings.CutPrefix(key, family+"/"); ok {
			rows = append(rows, stockRow{scope, item})
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	return rows
}

func (p pool) key() string {
	if p.interactive {
		return "interactive/" + web.String(p.filter["quizId"])
	}
	return "loyalty/" + web.String(p.filter["period"])
}
func (s service) threshold(r *http.Request, p pool) (any, error) {
	var input struct {
		Threshold *int `json:"threshold"`
	}
	if web.Decode(r, &input, 1024) != nil || input.Threshold == nil || *input.Threshold < 0 || *input.Threshold > 1000000 {
		return nil, failure{400, "Порог должен быть целым числом от 0 до 1000000."}
	}
	bot := r.PathValue("botId")
	settingsDoc := doc{"pool": p.key(), "botId": bot, "threshold": *input.Threshold}
	_, err := s.db.Collection(settings).UpdateOne(r.Context(), doc{"_id": bot + "/" + p.key()}, doc{"$set": settingsDoc}, options.UpdateOne().SetUpsert(true))
	return settingsDoc, err
}
