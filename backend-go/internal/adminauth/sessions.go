package adminauth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const cookieName = "admin.sid"
const lifetime = 8 * time.Hour

var sessionIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{32}$`)
var csrfPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

type session struct {
	Cookie    map[string]any `json:"cookie"`
	AccountID string         `json:"accountId"`
	Version   *int64         `json:"authVersion"`
	Expires   int64          `json:"expiresAt"`
	CSRF      string         `json:"csrfToken"`
}

type principal struct {
	Account account
	Token   string
}
type principalKey struct{}

func current(r *http.Request) principal {
	p, _ := r.Context().Value(principalKey{}).(principal)
	return p
}

// ActorID identifies the authenticated author of an administrative change.
func ActorID(r *http.Request) string { return current(r).Account.ID.Hex() }

func IsSuperadmin(r *http.Request) bool {
	return current(r).Account.Role == "superadmin"
}

func (s *Service) EnsureIndexes(ctx context.Context) error {
	if s.configErr != nil {
		return s.configErr
	}
	if err := ensureAccounts(ctx, s.db); err != nil {
		return err
	}
	_, err := s.db.Collection("admin_sessions").Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "expires", Value: 1}}, Options: options.Index().SetExpireAfterSeconds(0),
	})
	return err
}

// Cookie encoding and HMAC follow express-session and cookie-signature.
// Sessions use connect-mongo's default JSON serialization.
func (s *Service) signed(id string) string {
	mac := hmac.New(sha256.New, s.secret)
	mac.Write([]byte(id))
	return "s:" + id + "." + base64.RawStdEncoding.EncodeToString(mac.Sum(nil))
}

func (s *Service) sessionID(r *http.Request) string {
	cookie, err := r.Cookie(cookieName)
	if err != nil {
		return ""
	}
	decoded, err := url.PathUnescape(cookie.Value)
	if err != nil {
		return ""
	}
	raw, _, ok := strings.Cut(decoded, ".")
	id := strings.TrimPrefix(raw, "s:")
	if !ok || !sessionIDPattern.MatchString(id) || subtle.ConstantTimeCompare([]byte(decoded), []byte(s.signed(id))) != 1 {
		return ""
	}
	return id
}

func (s *Service) setCookie(w http.ResponseWriter, id string, expires time.Time) {
	c := &http.Cookie{Name: cookieName, Path: "/", Expires: expires, Secure: s.secure, HttpOnly: true, SameSite: http.SameSiteLaxMode}
	if id != "" {
		c.Value = url.QueryEscape(s.signed(id))
	} else {
		c.MaxAge = -1
	}
	http.SetCookie(w, c)
}

func (s *Service) destroy(r *http.Request) error {
	id := s.sessionID(r)
	if id == "" {
		return nil
	}
	_, err := s.db.Collection("admin_sessions").DeleteOne(r.Context(), bson.M{"_id": id})
	return err
}

func (s *Service) authenticate(r *http.Request) (principal, error) {
	id := s.sessionID(r)
	if id == "" {
		return principal{}, nil
	}
	var data struct {
		Session string `bson:"session"`
	}
	err := s.db.Collection("admin_sessions").FindOne(r.Context(), bson.M{"_id": id, "expires": bson.M{"$gt": time.Now()}}).Decode(&data)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return principal{}, nil
	}
	if err != nil {
		return principal{}, err
	}
	var stored session
	if json.Unmarshal([]byte(data.Session), &stored) != nil || stored.Version == nil || stored.Expires <= time.Now().UnixMilli() || !csrfPattern.MatchString(stored.CSRF) {
		return principal{}, s.destroy(r)
	}
	userID, err := bson.ObjectIDFromHex(stored.AccountID)
	if err != nil {
		return principal{}, s.destroy(r)
	}
	var a account
	filter := bson.M{"_id": userID, "sessionVersion": *stored.Version, "isActive": true}
	err = s.db.Collection("adminaccounts").FindOne(r.Context(), filter, options.FindOne().SetProjection(bson.M{"passwordHash": 0})).Decode(&a)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return principal{}, s.destroy(r)
	}
	if err != nil {
		return principal{}, err
	}
	return principal{Account: a, Token: stored.CSRF}, nil
}

func (s *Service) signIn(w http.ResponseWriter, r *http.Request, a account) error {
	if err := s.destroy(r); err != nil {
		return err
	}
	id := base64.RawURLEncoding.EncodeToString(randomBytes(24))
	now := time.Now().UTC().Truncate(time.Millisecond)
	expires := now.Add(lifetime)
	token := hex.EncodeToString(randomBytes(32))
	payload, err := json.Marshal(session{AccountID: a.ID.Hex(), Version: &a.Version, Expires: expires.UnixMilli(), CSRF: token,
		Cookie: map[string]any{"originalMaxAge": lifetime.Milliseconds(), "expires": expires, "secure": s.secure, "httpOnly": true, "path": "/", "sameSite": "lax"},
	})
	if err != nil {
		return err
	}
	_, err = s.db.Collection("admin_sessions").InsertOne(r.Context(), bson.M{"_id": id, "session": string(payload), "expires": expires, "lastModified": now})
	if err != nil {
		return err
	}
	s.setCookie(w, id, expires)
	web.JSON(w, 200, bson.M{"user": a, "csrfToken": token})
	return nil
}
