package operations

import (
	"context"
	"net/http"
	"time"

	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Reminders never edit or deactivate a published scenario.
func (s *Service) deadline(w http.ResponseWriter, r *http.Request) {
	var data struct{ Bot, Scope, Until string }
	if web.Decode(r, &data, 2048) != nil || data.Bot == "" || data.Scope == "" {
		web.Error(w, 400, "Проверьте блок")
		return
	}
	ctx := r.Context()
	key := doc{"_id": data.Bot + "/" + data.Scope}
	coll := s.db.Collection("campaignDeadlines")
	var err error
	if data.Until == "" {
		_, err = coll.DeleteOne(ctx, key)
	} else {
		until, e := time.Parse(time.RFC3339, data.Until)
		match := doc{"_id": "inventory", "targets": doc{"$elemMatch": doc{"bot": data.Bot, "scope": data.Scope}}}
		if e != nil || s.state().FindOne(ctx, match, options.FindOne().SetProjection(doc{"_id": 1})).Err() != nil {
			web.Error(w, 400, "Проверьте дату и опубликованный блок.")
			return
		}
		_, err = coll.UpdateOne(ctx, key, doc{"$set": doc{"until": until}}, options.UpdateOne().SetUpsert(true))
	}
	if err != nil {
		web.Error(w, 503, "Ошибка сохранения")
		return
	}
	web.JSON(w, 200, doc{"success": true})
}

func (s *Service) reminders(ctx context.Context, r *report) error {
	if len(r.Targets) == 0 {
		return nil
	}
	cur, err := s.db.Collection("campaignDeadlines").Find(ctx, doc{})
	if err != nil {
		return err
	}
	defer cur.Close(ctx)
	times := map[string]time.Time{}
	for cur.Next(ctx) {
		var row struct {
			Key   string `bson:"_id"`
			Until time.Time
		}
		if err = cur.Decode(&row); err != nil {
			return err
		}
		times[row.Key] = row.Until
	}
	for _, target := range r.Targets {
		key := web.String(target["bot"]) + "/" + web.String(target["scope"])
		if until, ok := times[key]; ok {
			target["until"] = until
			if time.Until(until) <= 24*time.Hour {
				r.Issues = append(r.Issues, doc{"type": "deadline", "bot": target["bot"], "scope": target["scope"], "label": target["label"], "until": until, "critical": time.Until(until) < 0})
			}
		}
	}
	return cur.Err()
}
