package operations

import (
	"context"
	"runtime"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type journal struct {
	History    []doc `json:"history"`
	Jobs       []doc `json:"jobs"`
	Loyalty    []doc `json:"loyalty"`
	Messages   []doc `json:"messages"`
	Goroutines int   `json:"goroutines"`
}

// Read only bounded projections. The journal must never include payloads,
// message texts, recipient lists, credentials or unfinished previews.
func (s *Service) recent(ctx context.Context, r *report) error {
	r.Goroutines = runtime.NumGoroutine()
	for _, query := range []struct {
		name   string
		fields doc
		rows   *[]doc
	}{
		{"operationHistory", doc{"key": 1, "open": 1, "label": 1, "when": 1}, &r.History},
		{"backgroundJobs", doc{"kind": 1, "status": 1, "attempts": 1, "created": 1, "finished": 1}, &r.Jobs},
		{"loyaltycheckjobs", doc{"botId": 1, "createdAt": 1, "checked": 1, "total": 1, "status": 1, "finishedAt": 1}, &r.Loyalty},
		{"message_campaigns", doc{"botId": 1, "created": 1, "total": 1, "position": 1, "status": 1, "finished": 1}, &r.Messages},
	} {
		filter := doc{}
		if query.name == "message_campaigns" {
			filter["approvedAt"] = doc{"$exists": true}
		}
		opts := options.Find().SetProjection(query.fields).SetSort(bson.D{{Key: "_id", Value: -1}}).SetLimit(30)
		cur, err := s.db.Collection(query.name).Find(ctx, filter, opts)
		if err != nil {
			return err
		}
		*query.rows = []doc{}
		if err = cur.All(ctx, query.rows); err != nil {
			return err
		}
		for _, row := range *query.rows {
			if row["status"] != "failed" && row["status"] != "interrupted" {
				continue
			}
			when, ok := row["finished"].(bson.DateTime)
			if !ok {
				when, ok = row["finishedAt"].(bson.DateTime)
			}
			if ok && time.Since(when.Time()) < time.Hour {
				id, _ := row["_id"].(bson.ObjectID)
				r.Issues = append(r.Issues, doc{"type": "job", "bot": row["botId"], "scope": id.Hex(), "critical": true, "when": when})
			}
		}
	}
	return nil
}
