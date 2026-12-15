package approver

import (
	"errors"
	"net/http"
	"time"

	"brandbot/internal/adminauth"
	"brandbot/internal/studio"
	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func Register(mux *http.ServeMux, db *mongo.Database, secret string, enabled bool) *Service {
	s := newService(db, secret, enabled)
	mux.HandleFunc("GET /api/integrations/approver", s.settings)
	mux.HandleFunc("POST /api/integrations/approver", s.settings)
	mux.HandleFunc("DELETE /api/integrations/approver", s.settings)
	mux.HandleFunc("GET /api/referrals/r/{botId}/{key}", s.redirect)
	mux.HandleFunc("GET /api/studio/referrals/channels", s.route("channels"))
	mux.HandleFunc("GET /api/studio/referrals/reference", s.route("reference"))
	mux.HandleFunc("POST /api/studio/referrals/search", s.route("search"))
	return s
}

func writeError(w http.ResponseWriter, err error) {
	var e *studio.Error
	if errors.As(err, &e) {
		web.Error(w, e.Status, e.Message)
	} else {
		web.Error(w, 503, unavailable.Message)
	}
}

func (s *Service) settings(w http.ResponseWriter, r *http.Request) {
	if !adminauth.IsSuperadmin(r) {
		web.Error(w, 403, "Доступ ограничен.")
		return
	}
	ctx := r.Context()
	var cfg settings
	var err error
	switch r.Method {
	case http.MethodPost:
		var input doc
		if e := web.Decode(r, &input, 16<<10); e != nil {
			web.Error(w, 400, "Некорректный запрос настроек ApproverBot.")
			return
		}
		cfg, err = s.save(ctx, input)
	case http.MethodDelete:
		_, err = s.db.Collection("integrationSettings").DeleteOne(ctx, settingsID)
		if err == nil {
			s.restart()
		}
	default:
		cfg, err = s.read(ctx)
	}
	if err != nil {
		writeError(w, err)
		return
	}
	web.JSON(w, 200, cfg.status())
}

func (s *Service) route(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		c, err := s.current(ctx)
		if err != nil {
			writeError(w, err)
			return
		}
		configured := c != nil && len(c.channels) > 0
		if kind == "channels" {
			channels := []doc{}
			if configured {
				channels = c.list(ctx)
			}
			web.JSON(w, 200, doc{"configured": configured, "channels": channels})
			return
		}
		if !configured {
			writeError(w, unconfigured)
			return
		}
		if kind == "reference" {
			args := r.URL.Query()
			saved, err := s.reference(ctx, c, binding{args.Get("chatId"), args.Get("linkId")})
			if err != nil {
				writeError(w, err)
				return
			}
			web.JSON(w, 200, saved)
			return
		}
		var body doc
		if web.Decode(r, &body, 16<<10) != nil {
			web.Error(w, 400, "Некорректные параметры поиска.")
			return
		}
		result, err := c.search(ctx, body)
		if err != nil {
			writeError(w, err)
			return
		}
		web.JSON(w, 200, result)
	}
}

func (s *Service) redirect(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	botID, key := r.PathValue("botId"), r.PathValue("key")
	if !botPattern.MatchString(botID) || !keyPattern32.MatchString(key) {
		http.NotFound(w, r)
		return
	}
	var bot doc
	filter := doc{"id": botID, "isActive": true, "editorState.studio.referralRoutes.key": key}
	err := s.db.Collection("bots").FindOne(r.Context(), filter, options.FindOne().SetProjection(doc{"editorState.studio.referralRoutes": 1})).Decode(&bot)
	if errors.Is(err, mongo.ErrNoDocuments) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		w.WriteHeader(503)
		return
	}
	for _, entry := range publishedRoutes(bot) {
		route := web.Map(entry)
		if str(route["key"]) != key {
			continue
		}
		saved, err := s.cachedURL(r.Context(), ref(route))
		if err != nil || time.Since(saved.Checked) >= maxStale {
			w.WriteHeader(503)
			return
		}
		target := destination(saved.URL, route)
		if target == "" {
			w.WriteHeader(503)
			return
		}
		// Incoming query parameters must never override the saved campaign.
		w.Header().Set("Location", target)
		w.WriteHeader(http.StatusFound)
		return
	}
	http.NotFound(w, r)
}
