// Package metrics exposes the Studio reports and their original API counterparts.
package metrics

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"brandbot/internal/reports"
	"brandbot/internal/web"
	"brandbot/internal/work"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type doc = bson.M
type service struct {
	db       *mongo.Database
	reports  *reports.Service
	overview overviewCache
	queue    *work.Queue
	uploads  string
}
type route func(*http.Request) (any, error)
type file struct {
	name, mime string
	data       []byte
}
type requestError struct {
	status  int
	message string
}

func (e requestError) Error() string { return e.message }

var badFilter = requestError{400, "Некорректный фильтр."}

const pageSize = 30

func Register(mux *http.ServeMux, db *mongo.Database) func(ctx context.Context) {
	return RegisterWithQueue(mux, db, nil, "")
}
func RegisterWithQueue(mux *http.ServeMux, db *mongo.Database, q *work.Queue, uploads string) func(context.Context) {
	s := &service{db: db, reports: reports.New(db), queue: q, uploads: uploads}
	if q != nil {
		q.Register("excel", s.buildExport)
	}
	mux.HandleFunc("GET /api/studio/reports/overview", handle(s.dashboard))
	mux.HandleFunc("GET /api/studio/reports/{botId}/activity", handle(s.activity))
	mux.HandleFunc("GET /api/studio/reports/{botId}/sources", handle(s.sources))
	mux.HandleFunc("GET /api/studio/reports/{botId}/users", handle(s.users))
	mux.HandleFunc("GET /api/studio/reports/{botId}/paths/{userId}", handle(s.paths))
	mux.HandleFunc("GET /api/studio/reports/{botId}/popular", handle(s.popular))
	mux.HandleFunc("GET /api/studio/bots/{id}/results/{blockId}", handle(s.results))
	mux.HandleFunc("GET /api/statistics/sources/{botId}", handle(s.legacySources))
	mux.HandleFunc("GET /api/statistics/users/{botId}", handle(s.legacyUsers))
	mux.HandleFunc("GET /api/statistics/popular-blocks/{botId}", handle(s.legacyPopular))
	mux.HandleFunc("GET /api/statistics/popular-buttons/{botId}", handle(s.legacyPopular))
	mux.HandleFunc("GET /api/statistics/active-users/{botId}", handle(s.active))
	mux.HandleFunc("GET /api/statistics/daily/{botId}", handle(s.daily))
	mux.HandleFunc("GET /api/statistics/user-path/{botId}/{userId}", handle(s.legacyPaths))
	mux.HandleFunc("POST /api/statistics/export/{botId}", handle(s.exportStatistics))
	mux.HandleFunc("GET /api/quiz-stats", handle(s.quizStats))
	mux.HandleFunc("GET /api/trivia-stats", handle(s.quizStats))
	mux.HandleFunc("POST /api/quiz-stats", handle(s.recordAttempt))
	mux.HandleFunc("POST /api/export-quiz-stats", handle(exportCSV))
	mux.HandleFunc("POST /api/export-trivia-stats", handle(exportCSV))
	mux.HandleFunc("GET /api/test-excel", handle(testExcel))
	return s.refreshLoop
}

func handle(fn route) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		deadline := 8 * time.Second
		if r.Method == "POST" || strings.HasSuffix(r.URL.Path, "-stats") {
			deadline = 60 * time.Second
		}
		if strings.HasSuffix(r.URL.Path, "/overview") {
			deadline = 15 * time.Second
		}
		ctx, cancel := context.WithTimeout(r.Context(), deadline)
		defer cancel()
		value, err := fn(r.WithContext(ctx))
		if err != nil {
			var invalid requestError
			switch {
			case errors.As(err, &invalid):
				web.Error(w, invalid.status, invalid.message)
			case errors.Is(err, reports.ErrInvalidPeriod):
				web.Error(w, 400, err.Error())
			case mongo.IsTimeout(err) || errors.Is(err, context.DeadlineExceeded):
				web.Error(w, 504, "Не удалось загрузить статистику.")
			default:
				web.Error(w, 503, "Не удалось загрузить статистику.")
			}
			return
		}
		if f, ok := value.(file); ok {
			w.Header().Set("Content-Type", f.mime)
			w.Header().Set("Content-Disposition", "attachment; filename=\""+url.PathEscape(f.name)+"\"")
			_, _ = w.Write(f.data)
			return
		}
		web.JSON(w, 200, value)
	}
}

func (s *service) find(ctx context.Context, name string, filter doc, opt *options.FindOptionsBuilder) ([]doc, error) {
	c, err := s.db.Collection(name).Find(ctx, filter, opt)
	if err != nil {
		return nil, err
	}
	rows := []doc{}
	if err = c.All(ctx, &rows); err != nil {
		return nil, err
	}
	return rows, nil
}
func (s *service) aggregate(ctx context.Context, name string, pipeline ...doc) ([]doc, error) {
	c, err := s.db.Collection(name).Aggregate(ctx, pipeline)
	if err != nil {
		return nil, err
	}
	rows := []doc{}
	if err = c.All(ctx, &rows); err != nil {
		return nil, err
	}
	return rows, nil
}
func fields(names string) *options.FindOptionsBuilder {
	p := doc{"_id": 0}
	for _, key := range strings.Fields(names) {
		p[key] = 1
	}
	return options.Find().SetProjection(p)
}
func first(values ...any) string {
	for _, v := range values {
		if s := web.String(v); s != "" {
			return s
		}
	}
	return ""
}
func personName(person doc, id string) string {
	return first(strings.TrimSpace(web.String(person["firstName"])+" "+web.String(person["lastName"])), person["username"], id)
}
func when(v any) time.Time {
	switch d := v.(type) {
	case time.Time:
		return d.UTC()
	case bson.DateTime:
		return d.Time().UTC()
	}
	return time.Time{}
}
func iso(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }
func isoOrNil(v any) any {
	if t := when(v); !t.IsZero() {
		return iso(t)
	}
	return nil
}
func pagination(q url.Values, key string, def int64) (int64, error) {
	if !q.Has(key) {
		return def, nil
	}
	n, err := strconv.ParseInt(q.Get(key), 10, 64)
	if err != nil || n < 1 || n > 10000 || len(q[key]) > 1 {
		return 0, badFilter
	}
	return n, nil
}

var digits = regexp.MustCompile("^[0-9]+$")

func telegramID(s string) (int64, error) {
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || !digits.MatchString(s) || id >= 1<<53 {
		return 0, requestError{400, "Некорректный пользователь."}
	}
	return id, nil
}

func dateRange(q url.Values) (doc, error) {
	start, err := time.Parse(time.DateOnly, q.Get("start"))
	end, errEnd := time.Parse(time.DateOnly, q.Get("end"))
	if err != nil || errEnd != nil || len(q["start"]) != 1 || len(q["end"]) != 1 || end.Before(start) || end.Sub(start) > 365*24*time.Hour {
		return nil, reports.ErrInvalidPeriod
	}
	return doc{"$gte": start, "$lt": end.AddDate(0, 0, 1)}, nil
}
