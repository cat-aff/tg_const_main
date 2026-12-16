package approver

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/url"
	"regexp"
	"time"

	"brandbot/internal/keyboard"
	"brandbot/internal/studio"
	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const refresh = 10 * time.Minute
const maxStale = 24 * time.Hour

var keyPattern32 = regexp.MustCompile("^[a-f0-9]{32}$")
var botPattern = regexp.MustCompile("^[A-Za-z0-9_.-]{1,128}$")

// CachedReferenceState checks only stored routes. Never fetch arbitrary URLs
// entered by editors or contact the provider during the inventory scan.
func CachedReferenceState(row doc) string {
	if web.String(row["url"]) == "" {
		return "missing"
	}
	checked, ok := row["checkedAt"].(bson.DateTime)
	if !ok || time.Since(checked.Time()) >= maxStale {
		return "expired"
	}
	if time.Since(checked.Time()) > 3*refresh {
		return "stale"
	}
	return ""
}
func RouteKey(row doc) string { return ref(row).key() }

type binding struct{ Chat, ID string }

func ref(row doc) binding     { return binding{str(row["chatId"]), str(row["linkId"])} }
func (b binding) key() string { return b.Chat + ":" + b.ID }
func (b binding) identity(row doc) [4]string {
	return [4]string{str(row["blockId"]), str(row["buttonId"]), b.Chat, b.ID}
}

type reference struct {
	Name    string    `bson:"name" json:"name"`
	URL     string    `bson:"url" json:"url"`
	Checked time.Time `bson:"checkedAt" json:"-"`
}

func (s *Service) cachedURL(ctx context.Context, b binding) (reference, error) {
	var saved reference
	err := s.db.Collection("studioReferralUrls").FindOne(ctx, doc{"_id": b.key()}).Decode(&saved)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return reference{}, nil
	}
	return saved, err
}

func denied(err error) bool {
	var e *studio.Error
	return errors.As(err, &e) && (e.Status == 403 || e.Status == 404)
}

func (s *Service) fetch(ctx context.Context, c *client, b binding) (reference, error) {
	value, err, _ := c.references.Do(b.key(), func() (any, error) {
		link, err := c.get(ctx, b.Chat, b.ID)
		if err != nil && !denied(err) {
			return nil, err
		}
		// Never update a URL from a superseded credential.
		if c.life.Err() != nil {
			return nil, unavailable
		}
		saved := reference{Name: link.Name, URL: keyboard.Referral{}.Link(link.URL), Checked: time.Now()}
		_, writeErr := s.db.Collection("studioReferralUrls").UpdateOne(ctx, doc{"_id": b.key()}, doc{"$set": saved}, options.UpdateOne().SetUpsert(true))
		if err != nil {
			return nil, err
		}
		return saved, writeErr
	})
	if err != nil {
		return reference{}, err
	}
	return value.(reference), nil
}

func (s *Service) reference(ctx context.Context, c *client, b binding) (reference, error) {
	if c == nil {
		return reference{}, unconfigured
	}
	if !c.allows(b.Chat) {
		return reference{}, notAllowed
	}
	if !linkPattern.MatchString(b.ID) {
		return reference{}, failure(400, "Некорректный ID ссылки.")
	}
	saved, err := s.cachedURL(ctx, b)
	if err != nil {
		return reference{}, err
	}
	return resolve(saved, func() (reference, error) { return s.fetch(ctx, c, b) })
}

func resolve(saved reference, fetch func() (reference, error)) (reference, error) {
	if time.Since(saved.Checked) >= refresh {
		fresh, err := fetch()
		if err == nil {
			saved = fresh
		} else if saved.URL == "" || time.Since(saved.Checked) >= maxStale || denied(err) {
			return reference{}, err
		}
	}
	if saved.URL == "" {
		return reference{}, failure(422, "В ApproverBot нет действующего адреса для этой ссылки.")
	}
	return saved, nil
}

func destination(raw string, route doc) string {
	r := keyboard.Referral{Replace: route["replace"] == true}
	for _, entry := range web.List(route["parameters"]) {
		p := web.Map(entry)
		key, k := p["key"].(string)
		value, v := p["value"].(string)
		if !k || !v {
			return ""
		}
		r.Parameters = append(r.Parameters, keyboard.Parameter{Key: key, Value: value})
	}
	return r.Link(raw)
}

func (s *Service) Prepare(ctx context.Context, botID string, blocks, previous []any) ([]any, error) {
	var c *client
	return prepare(s.origin, botID, blocks, previous, func(b binding) (reference, error) {
		if c == nil {
			current, err := s.current(ctx)
			if err != nil {
				return reference{}, err
			}
			c = current
		}
		return s.reference(ctx, c, b)
	})
}

// Prepare runs only after Studio has selected the published blocks. Drafts
// never receive the redirect key or influence the background sync.
func prepare(origin, botID string, blocks, previous []any, lookup func(binding) (reference, error)) ([]any, error) {
	old := map[[4]string]string{}
	for _, raw := range previous {
		row := web.Map(raw)
		old[ref(row).identity(row)] = str(row["key"])
	}
	used := map[[4]string]bool{}
	references := map[binding]reference{}
	routes := []any{}
	for _, raw := range blocks {
		block := web.Map(raw)
		id := str(block["id"])
		for _, entry := range web.List(block["buttons"]) {
			button := web.Map(entry)
			cfg := web.Map(button["referral"])
			if cfg == nil || str(button["action"]) != "url" {
				continue
			}
			b := ref(cfg)
			route := doc{"blockId": id, "buttonId": button["id"], "chatId": b.Chat, "linkId": b.ID, "parameters": cfg["parameters"], "replace": cfg["replace"] == true}
			identity := b.identity(route)
			if used[identity] {
				return nil, &studio.Error{Status: 422, Message: "В блоке есть кнопки с одинаковым ID.", BlockID: id}
			}
			used[identity] = true
			selected, found := references[b]
			if !found {
				saved, err := lookup(b)
				if err != nil {
					var e *studio.Error
					if !errors.As(err, &e) {
						e = failure(503, "Не удалось проверить ссылку ApproverBot.")
					}
					return nil, &studio.Error{Status: e.Status, Message: e.Message, BlockID: id}
				}
				selected = saved
				references[b] = saved
			}
			if destination(selected.URL, route) == "" {
				return nil, &studio.Error{Status: 422, Message: "Проверьте параметры реферальной ссылки.", BlockID: id}
			}
			key := old[identity]
			if !keyPattern32.MatchString(key) {
				var bytes [16]byte
				rand.Read(bytes[:])
				key = hex.EncodeToString(bytes[:])
			}
			route["key"] = key
			routes = append(routes, route)
			button["url"] = selected.URL
			cfg["name"] = selected.Name
			cfg["redirectUrl"] = origin + "/api/referrals/r/" + url.PathEscape(botID) + "/" + key
			button["referral"] = cfg
		}
	}
	return routes, nil
}

func publishedRoutes(row doc) []any {
	return web.List(web.Map(web.Map(row["editorState"])["studio"])["referralRoutes"])
}
