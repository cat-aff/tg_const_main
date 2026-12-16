package adminauth

import (
	"context"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

type Service struct {
	db        *mongo.Database
	secret    []byte
	secure    bool
	origins   map[string]bool
	limiter   *limiter
	dummy     string
	mutation  sync.Mutex
	configErr error
}

func New(db *mongo.Database, secret string, secure bool) *Service {
	s := &Service{db: db, secret: []byte(secret), secure: secure, origins: map[string]bool{}, limiter: newLimiter(os.Getenv("AUTH_TRUST_PROXY"))}
	origins := os.Getenv("CORS_ORIGIN")
	if origins == "" {
		origins = "http://localhost:3000,http://127.0.0.1:3000"
	}
	for _, origin := range strings.Split(origins, ",") {
		if origin = strings.TrimSpace(origin); origin != "" {
			s.origins[origin] = true
		}
	}
	if len(secret) < 32 || len(s.origins) == 0 || s.origins["*"] || s.origins["null"] {
		s.configErr = errors.New("invalid AUTH_SESSION_SECRET or CORS_ORIGIN")
	}
	s.dummy, _ = hashPassword(hex.EncodeToString(randomBytes(32)))
	return s
}

var publicReferral = regexp.MustCompile(`^/api/referrals/r/[^/]+/[^/]+$`)

func (s *Service) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		w.Header().Set("Cache-Control", "no-store")
		if s.configErr != nil {
			authError(w, s.configErr)
			return
		}
		origin := r.Header.Get("Origin")
		w.Header().Add("Vary", "Origin")
		if s.origins[origin] {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Credentials", "true")
			if r.Method == "OPTIONS" {
				w.Header().Set("Access-Control-Allow-Methods", "GET,HEAD,PUT,PATCH,POST,DELETE")
				w.Header().Set("Access-Control-Allow-Headers", r.Header.Get("Access-Control-Request-Headers"))
				w.Header().Add("Vary", "Access-Control-Request-Headers")
				w.WriteHeader(200)
				return
			}
		}
		read := r.Method == "GET" || r.Method == "HEAD"
		if read && (path == "/api/health" || publicReferral.MatchString(path)) {
			next.ServeHTTP(w, r)
			return
		}
		mutation := !read && r.Method != "OPTIONS"
		authPath := strings.HasPrefix(path, "/api/auth/")
		invalidOrigin := mutation && (!s.origins[origin] || r.Header.Get("X-Requested-With") != "admin-ui")
		if authPath && invalidOrigin {
			originError(w)
			return
		}
		if path == "/api/auth/login" && r.Method == "POST" {
			next.ServeHTTP(w, r)
			return
		}
		// The ApproverBot webhook authenticates the raw payload with its
		// own timestamped HMAC. No browser credentials are accepted here.
		if r.Method == "POST" && path == "/api/integrations/approver/winner-drafts" {
			next.ServeHTTP(w, r)
			return
		}
		actor, err := s.authenticate(r)
		if err != nil {
			authError(w, err)
			return
		}
		if actor.Account.ID.IsZero() {
			s.setCookie(w, "", time.Unix(0, 0))
			web.JSON(w, 401, bson.M{"error": "Войдите в админпанель.", "code": "AUTH_REQUIRED"})
			return
		}
		if !authPath && actor.Account.Temporary {
			web.JSON(w, 403, bson.M{"error": "Сначала измените временный пароль.", "code": "PASSWORD_CHANGE_REQUIRED"})
			return
		}
		if invalidOrigin {
			originError(w)
			return
		}
		if mutation && subtle.ConstantTimeCompare([]byte(actor.Token), []byte(r.Header.Get("X-CSRF-Token"))) != 1 {
			web.JSON(w, 403, bson.M{"error": "Обновите страницу и повторите действие.", "code": "CSRF_REJECTED"})
			return
		}
		if strings.HasPrefix(path, "/uploads/") {
			w.Header().Set("Cache-Control", "private, no-store")
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, actor)))
	})
}

func originError(w http.ResponseWriter) {
	web.JSON(w, 403, bson.M{"error": "Недопустимый источник запроса.", "code": "ORIGIN_REJECTED"})
}

func authError(w http.ResponseWriter, err error) {
	var fail failure
	switch {
	case errors.As(err, &fail):
		web.Error(w, fail.status, fail.message)
	case mongo.IsDuplicateKeyError(err):
		web.Error(w, 409, "Этот логин уже используется.")
	default:
		web.Error(w, 503, "Сервис авторизации временно недоступен.")
	}
}
