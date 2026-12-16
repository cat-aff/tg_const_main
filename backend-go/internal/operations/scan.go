// Package operations prepares the cross-bot inventory outside the request path.
package operations

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"brandbot/internal/approver"
	"brandbot/internal/media"
	"brandbot/internal/periods"
	"brandbot/internal/studio"
	"brandbot/internal/vouchers"
	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type doc = bson.M

func (s *Service) Run(ctx context.Context) {
	ticker := time.NewTicker(3 * time.Minute)
	defer ticker.Stop()
	for ctx.Err() == nil {
		c, cancel := context.WithTimeout(ctx, 100*time.Second)
		issues, targets, err := s.scan(c)
		cancel()
		state := doc{"scanFailed": err != nil}
		if err == nil {
			state["issues"] = issues
			state["targets"] = targets
			state["checkedAt"] = time.Now()
		}
		if ctx.Err() != nil {
			return
		}
		_, _ = s.state().UpdateOne(ctx, doc{"_id": "inventory"}, doc{"$set": state}, options.UpdateOne().SetUpsert(true))
		s.cleanup()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Service) cleanup() {
	files, _ := os.ReadDir(s.dir)
	for _, f := range files {
		name := f.Name()
		if !(strings.HasPrefix(name, ".stats-") && strings.HasSuffix(name, ".xlsx") || strings.HasPrefix(name, ".roulette-") && strings.HasSuffix(name, ".mp4")) {
			continue
		}
		if info, e := f.Info(); e == nil && info.Mode().IsRegular() && time.Since(info.ModTime()) > time.Hour {
			_ = os.Remove(filepath.Join(s.dir, name))
		}
	}
}

func (s *Service) scan(ctx context.Context) ([]doc, []doc, error) {
	targets := []doc{}
	out := []doc{}
	cur, err := s.db.Collection("bots").Find(ctx, doc{"isActive": true}, options.Find().SetBatchSize(1).SetProjection(doc{"id": 1, "isActive": 1, "username": 1, "botUsername": 1, "handle": 1, "editorState": 1}))
	if err != nil {
		return nil, nil, err
	}
	defer cur.Close(ctx)
	for cur.Next(ctx) {
		var bot doc
		if err := cur.Decode(&bot); err != nil {
			return nil, nil, err
		}
		id := web.String(bot["id"])
		stock, err := vouchers.Stock(ctx, s.db, id)
		if err != nil {
			return nil, nil, err
		}
		var cfg doc
		err = s.db.Collection("loyaltyconfigs").FindOne(ctx, doc{"botId": id}).Decode(&cfg)
		if err != nil && err != mongo.ErrNoDocuments {
			return nil, nil, err
		}
		routes := web.List(web.Map(web.Map(bot["editorState"])["studio"])["referralRoutes"])
		refs, err := s.references(ctx, routes)
		if err != nil {
			return nil, nil, err
		}
		blocks := studio.PublishedReachable(bot)
		for _, item := range blocks {
			block := web.Map(item)
			if block["type"] != "start" {
				targets = append(targets, doc{"bot": id, "scope": block["id"], "label": block["title"]})
			}
		}
		out = append(out, s.inspect(id, blocks, stock, cfg, routes, refs)...)
	}
	return out, targets, cur.Err()
}

func (s *Service) references(ctx context.Context, routes []any) (map[string]doc, error) {
	cache := map[string]doc{}
	if len(routes) == 0 {
		return cache, nil
	}
	keys := []string{}
	for _, v := range routes {
		keys = append(keys, approver.RouteKey(web.Map(v)))
	}
	cur, err := s.db.Collection("studioReferralUrls").Find(ctx, doc{"_id": doc{"$in": keys}})
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	for cur.Next(ctx) {
		var v doc
		if err := cur.Decode(&v); err != nil {
			return nil, err
		}
		cache[web.String(v["_id"])] = v
	}
	return cache, cur.Err()
}

func (s *Service) inspect(id string, blocks []any, stock map[string]vouchers.StockInfo, cfg doc, routes []any, refs map[string]doc) []doc {
	issues := []doc{}
	visible := map[string]string{}
	alert := func(kind, scope, label string, critical bool) doc {
		item := doc{"bot": id, "type": kind, "scope": scope, "label": label, "critical": critical}
		issues = append(issues, item)
		return item
	}
	pool := func(kind, key, label string) {
		family := "interactive"
		if kind == "loyalty" {
			family = kind
		}
		info, ok := stock[family+"/"+key]
		// A quiz can intentionally have no prize. Warn only for tracked pools.
		if !ok && family == "interactive" {
			return
		}
		if info.Available == 0 || info.Low || info.Expired > 0 {
			row := alert("stock", key, label, info.Available == 0)
			row["kind"] = kind
			row["available"] = info.Available
			row["expired"] = info.Expired
			row["days"] = info.DaysLeft
		}
	}
	for _, raw := range blocks {
		block := web.Map(raw)
		key, title, kind := web.String(block["id"]), web.String(block["title"]), web.String(block["type"])
		if title == "" {
			title = key
		}
		visible[key] = title
		if kind == "quiz" || kind == "trivia" {
			pool(kind, key, title)
		}
		missing := 0
		for _, raw := range append([]any{block}, web.List(block["questions"])...) {
			for _, v := range web.List(web.Map(raw)["assets"]) {
				asset := web.Map(v)
				file := web.String(asset["filename"])
				if !media.Filename(file) || asset["unavailable"] == true {
					missing++
					continue
				}
				info, err := os.Lstat(filepath.Join(s.dir, file))
				if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
					missing++
				}
			}
		}
		if missing > 0 {
			alert("media", key, title, true)["count"] = missing
		}
	}
	if len(blocks) == 0 {
		alert("empty", "", "", true)
	}
	for _, r := range routes {
		route := web.Map(r)
		key := web.String(route["blockId"])
		if title, ok := visible[key]; ok {
			state := approver.CachedReferenceState(refs[approver.RouteKey(route)])
			if state != "" {
				alert("referral", key, title, state != "stale")["reason"] = state
			}
		}
	}
	if cfg["isEnabled"] == true {
		for key, raw := range periods.All(cfg) {
			p := web.Map(raw)
			if p["enabled"] == true {
				pool("loyalty", key, web.String(p["name"]))
			}
		}
	}
	return issues
}
