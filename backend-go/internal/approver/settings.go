package approver

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"

	"brandbot/internal/telegram"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

var (
	changed    = failure(409, "Настройки ApproverBot изменились. Обновите страницу.")
	badSeal    = failure(503, "Не удалось расшифровать ключ ApproverBot. Сохраните его снова.")
	settingsID = doc{"_id": "approver"}
	bearer     = regexp.MustCompile(`(?i)^Bearer[ \t]+`)
	keyPattern = regexp.MustCompile(`^[A-Za-z0-9._~+/=-]+$`)
	separators = regexp.MustCompile(`[\s\p{Z},]+`)
)

type Service struct {
	db               *mongo.Database
	http             *http.Client
	cipher           cipher.AEAD
	endpoint, origin string
	defaults         map[string]string
	enabled          bool
	invalid          bool
	wake             chan struct{}
	mu               sync.Mutex
	cached           *client
	cachedKey        string
}

type settings struct {
	Encrypted string     `bson:"encryptedKey"`
	Channels  [][]string `bson:"channels"`
	IDs       string     `bson:"channelIds"`
}

func (cfg settings) status() doc {
	return doc{"hasKey": cfg.Encrypted != "", "channelCount": len(cfg.Channels), "channelIds": cfg.IDs}
}

func (cfg settings) channels() map[string]string {
	result := map[string]string{}
	for _, entry := range cfg.Channels {
		if len(entry) == 2 && channelPattern.MatchString(entry[0]) {
			result[entry[0]] = entry[1]
		}
	}
	return result
}

func newService(db *mongo.Database, secret string, enabled bool) *Service {
	s := &Service{db: db, http: newHTTPClient(), enabled: enabled, wake: make(chan struct{}, 1), defaults: map[string]string{},
		endpoint: os.Getenv("APPROVER_MCP_URL"), origin: os.Getenv("BRANDBOT_PUBLIC_URL")}
	if s.endpoint == "" {
		s.endpoint = "https://approverbot-backend.titanteam.org/mcp/technical/"
	}
	if s.origin == "" {
		s.origin = "https://brandbot.titanteam.org"
	}
	if u, err := url.Parse(s.origin); err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery || u.Path != "" && u.Path != "/" {
		s.invalid = true
	} else {
		local := u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1"
		if u.Scheme != "https" && !(u.Scheme == "http" && local) {
			s.invalid = true
		}
		s.origin = u.Scheme + "://" + u.Host
	}
	if raw := os.Getenv("APPROVER_MCP_CHANNELS"); raw != "" {
		if json.Unmarshal([]byte(raw), &s.defaults) != nil || s.defaults == nil {
			s.invalid = true
		}
		for id, title := range s.defaults {
			if !channelPattern.MatchString(id) || strings.TrimSpace(title) == "" {
				s.invalid = true
			}
		}
	}
	if !validEndpoint(s.endpoint) || len(secret) < 32 {
		s.invalid = true
	}
	key, err := hkdf.Key(sha256.New, []byte(secret), nil, "brandbot:approver-bearer:v1", 32)
	if err != nil {
		s.invalid = true
		return s
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		s.invalid = true
		return s
	}
	s.cipher, err = cipher.NewGCM(block)
	if err != nil {
		s.invalid = true
	}
	return s
}

// Node stores base64url(nonce).base64url(tag).base64url(ciphertext).
func (s *Service) seal(key string) string {
	nonce := make([]byte, s.cipher.NonceSize())
	rand.Read(nonce)
	body := s.cipher.Seal(nil, nonce, []byte(key), nil)
	cut := len(body) - s.cipher.Overhead()
	encode := base64.RawURLEncoding.EncodeToString
	return encode(nonce) + "." + encode(body[cut:]) + "." + encode(body[:cut])
}

func (s *Service) unseal(sealed string) (string, error) {
	parts := strings.Split(sealed, ".")
	if len(parts) != 3 {
		return "", badSeal
	}
	var data [3][]byte
	for i, part := range parts {
		b, err := base64.RawURLEncoding.DecodeString(part)
		if err != nil {
			return "", badSeal
		}
		data[i] = b
	}
	if len(data[0]) != s.cipher.NonceSize() || len(data[1]) != s.cipher.Overhead() {
		return "", badSeal
	}
	key, err := s.cipher.Open(nil, data[0], append(data[2], data[1]...), nil)
	if err != nil || len(key) == 0 {
		return "", badSeal
	}
	return string(key), nil
}

func (s *Service) read(ctx context.Context) (settings, error) {
	var cfg settings
	err := s.db.Collection("integrationSettings").FindOne(ctx, settingsID).Decode(&cfg)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return settings{}, nil
	}
	return cfg, err
}

func (s *Service) clearLocked() {
	if s.cached != nil {
		s.cached.close()
	}
	s.cached = nil
	s.cachedKey = ""
}

func (s *Service) restart() {
	s.mu.Lock()
	s.clearLocked()
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Service) current(ctx context.Context) (*client, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	if cfg.Encrypted == s.cachedKey {
		return s.cached, nil
	}
	s.clearLocked()
	if cfg.Encrypted == "" {
		return nil, nil
	}
	if s.invalid || !s.enabled {
		return nil, unavailable
	}
	key, err := s.unseal(cfg.Encrypted)
	if err != nil {
		return nil, err
	}
	s.cached = newClient(s.http, s.endpoint, key, cfg.channels())
	s.cachedKey = cfg.Encrypted
	return s.cached, nil
}

func (s *Service) input(raw doc) (string, []string, error) {
	key := str(raw["key"])
	if len(key) > 4103 {
		key = ""
	}
	key = bearer.ReplaceAllString(strings.TrimSpace(key), "")
	if len(key) > 4096 || !keyPattern.MatchString(key) {
		return "", nil, failure(400, "Вставьте действующий Bearer-ключ ApproverBot.")
	}
	badChannels := failure(400, "Укажите корректные ID каналов ApproverBot.")
	text, ok := raw["channelIds"].(string)
	if !ok && raw["channelIds"] != nil || telegram.UTF16Length(text) > 4000 {
		return "", nil, badChannels
	}
	var ids []string
	seen := map[string]bool{}
	for _, id := range separators.Split(text, -1) {
		if id == "" || seen[id] {
			continue
		}
		if !channelPattern.MatchString(id) {
			return "", nil, badChannels
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return key, ids, nil
}

func (s *Service) save(ctx context.Context, raw doc) (settings, error) {
	key, ids, err := s.input(raw)
	if err != nil {
		return settings{}, err
	}
	if !s.enabled || s.invalid {
		return settings{}, unavailable
	}
	previous, err := s.read(ctx)
	if err != nil {
		return settings{}, err
	}
	selected := s.defaults
	if len(ids) > 0 {
		selected = map[string]string{}
		for _, id := range ids {
			title := s.defaults[id]
			if title == "" {
				title = id
			}
			selected[id] = title
		}
	}
	candidate := newClient(s.http, s.endpoint, key, selected)
	defer candidate.close()
	granted, err := candidate.check(ctx)
	if err != nil {
		return settings{}, err
	}
	names := previous.channels()
	saved := settings{Encrypted: s.seal(key), IDs: strings.Join(ids, "\n")}
	for id, title := range granted {
		if title == id && names[id] != "" {
			title = names[id]
		}
		saved.Channels = append(saved.Channels, []string{id, title})
	}
	sort.Slice(saved.Channels, func(i, j int) bool { return saved.Channels[i][0] < saved.Channels[j][0] })
	coll := s.db.Collection("integrationSettings")
	if previous.Encrypted == "" {
		_, err = coll.InsertOne(ctx, bson.M{"_id": "approver", "encryptedKey": saved.Encrypted, "channelIds": saved.IDs, "channels": saved.Channels})
		if mongo.IsDuplicateKeyError(err) {
			return settings{}, changed
		}
	} else {
		result, e := coll.UpdateOne(ctx, doc{"_id": "approver", "encryptedKey": previous.Encrypted}, doc{"$set": saved})
		if e != nil {
			return settings{}, e
		}
		if result.MatchedCount == 0 {
			return settings{}, changed
		}
	}
	if err != nil {
		return settings{}, err
	}
	s.restart()
	return saved, nil
}
