package operations

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"sync/atomic"
	"time"

	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"golang.org/x/sync/singleflight"
)

type Service struct {
	db       *mongo.Database
	dir      string
	snapshot func() map[string]doc
	reads    singleflight.Group
	critical atomic.Int64
}

func Register(mux *http.ServeMux, db *mongo.Database, dir string, snapshot func() map[string]doc) *Service {
	s := &Service{db: db, dir: dir, snapshot: snapshot}
	mux.HandleFunc("GET /api/studio/operations/count", func(w http.ResponseWriter, r *http.Request) {
		web.JSON(w, 200, doc{"critical": s.critical.Load()})
	})
	mux.HandleFunc("GET /api/studio/operations", s.status)
	mux.HandleFunc("PUT /api/studio/operations/deadline", s.deadline)
	return s
}

func (s *Service) state() *mongo.Collection { return s.db.Collection("operationState") }
func (s *Service) Ensure(ctx context.Context) error {
	_, err := s.db.Collection("operationHistory").Indexes().CreateOne(ctx, mongo.IndexModel{Keys: bson.D{{Key: "when", Value: 1}}, Options: options.Index().SetExpireAfterSeconds(30 * 86400)})
	return err
}

func (s *Service) Watch(ctx context.Context) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	prior := map[string]string{}
	var previous struct{ Keys map[string]string }
	if s.state().FindOne(ctx, doc{"_id": "openIssues"}).Decode(&previous) == nil && previous.Keys != nil {
		prior = previous.Keys
	}
	// Avoid transient failures while the first Telegram requests connect.
	select {
	case <-ctx.Done():
		return
	case <-ticker.C:
	}
	for ctx.Err() == nil {
		c, cancel := context.WithTimeout(ctx, 6*time.Second)
		current, err := s.read(c)
		if err == nil {
			next := map[string]string{}
			for _, issue := range current.Issues {
				key := web.String(issue["bot"]) + "/" + web.String(issue["type"]) + "/" + web.String(issue["scope"])
				next[key] = web.String(issue["label"])
			}
			changes := []doc{}
			for key, label := range next {
				if _, ok := prior[key]; !ok {
					changes = append(changes, doc{"key": key, "label": label, "open": true, "when": time.Now()})
				}
			}
			for key, label := range prior {
				if _, ok := next[key]; !ok {
					changes = append(changes, doc{"key": key, "label": label, "open": false, "when": time.Now()})
				}
			}
			if len(changes) > 0 {
				_, err = s.db.Collection("operationHistory").InsertMany(c, changes)
			}
			if err == nil {
				if len(changes) > 0 {
					_, _ = s.state().UpdateOne(c, doc{"_id": "openIssues"}, doc{"$set": doc{"keys": next}}, options.UpdateOne().SetUpsert(true))
				}
				prior = next
			}
		}
		cancel()
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}

type report struct {
	journal
	Issues  []doc      `json:"issues"`
	Targets []doc      `json:"targets"`
	Bots    []doc      `json:"bots"`
	Worker  bool       `json:"worker"`
	Checked time.Time  `json:"checkedAt"`
	Host    *hostStats `json:"host"`
}
type hostStats struct {
	Date     int64   `json:"date"`
	Backup   int64   `json:"backup"`
	CPU      float64 `json:"cpu"`
	RAM      float64 `json:"ram"`
	Disk     float64 `json:"disk"`
	Free     float64 `json:"free"`
	BackupOK bool    `json:"backupOK"`
}

func (s *Service) read(ctx context.Context) (report, error) {
	var data struct {
		Issues  []doc
		Targets []doc
		Checked time.Time `bson:"checkedAt"`
		Failed  bool      `bson:"scanFailed"`
	}
	var r report
	err := s.state().FindOne(ctx, doc{"_id": "inventory"}).Decode(&data)
	if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return r, err
	}
	r.Issues = append([]doc{}, data.Issues...)
	r.Checked = data.Checked
	r.Targets = data.Targets
	if err = s.reminders(ctx, &r); err != nil {
		return r, err
	}
	add := func(kind string) { r.Issues = append(r.Issues, doc{"type": kind, "critical": true}) }
	err = s.state().FindOne(ctx, doc{"_id": "worker", "until": doc{"$gt": time.Now()}}).Err()
	if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return r, err
	}
	r.Worker = err == nil
	if !r.Worker {
		add("worker")
	}
	if data.Failed || !r.Checked.IsZero() && time.Since(r.Checked) > 8*time.Minute {
		add("scan")
	}
	if name := os.Getenv("BRANDBOT_HOST_STATUS"); name != "" {
		var h hostStats
		raw, e := os.ReadFile(name)
		if e != nil || json.Unmarshal(raw, &h) != nil || time.Since(time.Unix(h.Date, 0)) > 3*time.Minute {
			add("monitor")
		} else {
			r.Host = &h
			if !h.BackupOK || time.Since(time.Unix(h.Backup, 0)) > 36*time.Hour {
				add("backup")
			}
			if h.Disk > 90 {
				add("disk")
			}
		}
	}
	cur, err := s.db.Collection("bots").Find(ctx, doc{"isActive": true}, options.Find().SetProjection(doc{"id": 1, "name": 1}).SetSort(bson.D{{Key: "name", Value: 1}}))
	if err != nil {
		return r, err
	}
	if err = cur.All(ctx, &r.Bots); err != nil {
		return r, err
	}
	live := s.snapshot()
	for _, bot := range r.Bots {
		id := web.String(bot["id"])
		item := live[id]
		delete(bot, "_id")
		for k, v := range item {
			bot[k] = v
		}
		bot["ok"] = time.Since(time.Unix(web.Int(item["poll"]), 0)) < 150*time.Second
		kind := ""
		if bot["ok"] == false {
			kind = "poll"
		} else if web.Int(item["failures"]) > 0 && time.Since(time.Unix(web.Int(item["failedAt"]), 0)) < 5*time.Minute {
			kind = "telegram"
		}
		if kind != "" {
			r.Issues = append(r.Issues, doc{"bot": id, "type": kind, "critical": kind == "poll", "label": bot["name"]})
		}
	}
	if err = s.recent(ctx, &r); err != nil {
		return r, err
	}
	count := int64(0)
	for _, item := range r.Issues {
		if item["critical"] == true {
			count++
		}
	}
	s.critical.Store(count)
	return r, nil
}

func (s *Service) status(w http.ResponseWriter, r *http.Request) {
	result := s.reads.DoChan("status", func() (any, error) {
		ctx, stop := context.WithTimeout(context.WithoutCancel(r.Context()), 4*time.Second)
		defer stop()
		return s.read(ctx)
	})
	select {
	case <-r.Context().Done():
		return
	case out := <-result:
		if out.Err != nil {
			web.Error(w, 503, "Нет доступа к данным мониторинга.")
			return
		}
		web.JSON(w, 200, out.Val)
	}
}
