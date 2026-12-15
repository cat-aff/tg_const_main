package studio

import (
	"context"
	"errors"
	"net/http"
	"time"

	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type service struct {
	bots       *mongo.Collection
	uploadsDir string
	reload     func(string)
	prepare    prepareLinks
}

func Register(mux *http.ServeMux, db *mongo.Database, uploadsDir string, reload func(string), prepare func(context.Context, string, []any, []any) ([]any, error)) {
	s := service{db.Collection("bots"), uploadsDir, reload, prepare}
	mux.HandleFunc("GET /api/studio/bots", route(s.all))
	mux.HandleFunc("GET /api/studio/bots/{id}", route(s.detail))
	mux.HandleFunc("PUT /api/studio/bots/{id}/draft", route(s.write))
	mux.HandleFunc("POST /api/studio/bots/{id}/publish", route(s.write))
}

func route(handler func(*http.Request) (doc, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data, err := handler(r)
		if err == nil {
			web.JSON(w, 200, data)
			return
		}
		var e *Error
		if errors.As(err, &e) && e.Status >= 400 && e.Status < 500 {
			body := doc{"error": e.Message}
			if e.BlockID != "" {
				body["blockId"] = e.BlockID
			}
			web.JSON(w, e.Status, body)
			return
		}
		web.Error(w, 503, "Сервис конструктора временно недоступен.")
	}
}
func (s service) all(r *http.Request) (doc, error) {
	ctx := r.Context()
	fields := doc{"id": 1, "name": 1, "username": 1, "botUsername": 1, "handle": 1, "isActive": 1, "updatedAt": 1,
		"hasPublished": doc{"$cond": bson.A{doc{"$isArray": "$editorState.blocks"}, doc{"$gt": bson.A{doc{"$size": "$editorState.blocks"}, 0}}, false}}}
	cursor, err := s.bots.Aggregate(ctx, bson.A{doc{"$sort": doc{"_id": 1}}, doc{"$project": fields}})
	if err != nil {
		return nil, err
	}
	var rows []doc
	if err = cursor.All(ctx, &rows); err != nil {
		return nil, err
	}
	result := make([]doc, len(rows))
	for i, row := range rows {
		result[i] = metadata(row)
	}
	return doc{"bots": result}, nil
}

var fields = doc{"id": 1, "name": 1, "username": 1, "botUsername": 1, "handle": 1, "isActive": 1, "createdAt": 1, "updatedAt": 1,
	"editorState": 1, "studioDraft": 1, "studioRevision": 1, "studioVersions": 1}

func (s service) find(r *http.Request) (doc, error) {
	var row doc
	err := s.bots.FindOne(r.Context(), doc{"id": r.PathValue("id")}, options.FindOne().SetProjection(fields)).Decode(&row)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, &Error{404, "Бот не найден.", ""}
	}
	return row, err
}
func response(row doc) doc { return doc{"bot": Bot(row), "revision": web.Int(row["studioRevision"])} }
func (s service) detail(r *http.Request) (doc, error) {
	row, err := s.find(r)
	if err != nil {
		return nil, err
	}
	return response(row), nil
}
func revisionFilter(row doc, revision int64) doc {
	filter := doc{"_id": row["_id"]}
	if revision == 0 {
		filter["$or"] = bson.A{doc{"studioRevision": 0}, doc{"studioRevision": doc{"$exists": false}}}
	} else {
		filter["studioRevision"] = revision
	}
	return filter
}

var conflict = &Error{409, "Черновик изменён в другом сеансе. Обновите конструктор.", ""}

func (s service) write(r *http.Request) (doc, error) {
	var body doc
	if err := web.Decode(r, &body, 2*snapshotLimit); err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			return nil, &Error{413, "Сценарий слишком большой.", ""}
		}
		return nil, &Error{400, "Некорректный запрос.", ""}
	}
	revision, ok := integer(body["revision"])
	if !ok || revision < 0 || revision >= maxInt {
		return nil, &Error{400, "Требуется текущая версия черновика.", ""}
	}
	row, err := s.find(r)
	if err != nil {
		return nil, err
	}
	if web.Int(row["studioRevision"]) != revision {
		return nil, conflict
	}
	var changes doc
	publishing := r.Method == http.MethodPost
	if publishing {
		changes, err = publish(r.Context(), row, s.uploadsDir, s.prepare, time.Now())
	} else {
		var draft doc
		draft, err = readDraft(body)
		changes = doc{"studioDraft": draft}
	}
	if err != nil {
		return nil, err
	}
	changes["studioRevision"] = revision + 1
	var saved doc
	opts := options.FindOneAndUpdate().SetReturnDocument(options.After).SetProjection(fields)
	err = s.bots.FindOneAndUpdate(r.Context(), revisionFilter(row, revision), doc{"$set": changes}, opts).Decode(&saved)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, conflict
	}
	if err != nil {
		return nil, err
	}
	out := response(saved)
	if publishing {
		pending := saved["isActive"] == true && s.reload != nil
		out["restartPending"] = pending
		if pending {
			go s.reload(str(saved["id"]))
		}
	}
	return out, nil
}
