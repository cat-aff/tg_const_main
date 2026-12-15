package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type credential struct {
	token string
	until time.Time
}
type Client struct {
	http  *http.Client
	bots  *mongo.Collection
	mu    sync.Mutex
	cache map[string]credential
}

func New(db *mongo.Database) *Client {
	return &Client{
		bots:  db.Collection("bots"),
		http:  &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		cache: map[string]credential{},
	}
}

var ErrUnavailable = errors.New("telegram unavailable")
var positiveChannel = regexp.MustCompile("^100[0-9]+$")
var validToken = regexp.MustCompile("^[0-9]+:[A-Za-z0-9_-]+$")

// Reuse a token across users in a sweep. Never cache membership itself.
func (c *Client) token(ctx context.Context, bot string) (string, error) {
	c.mu.Lock()
	cached := c.cache[bot]
	c.mu.Unlock()
	if time.Now().Before(cached.until) {
		return cached.token, nil
	}
	var row struct{ Token string }
	err := c.bots.FindOne(ctx, bson.M{"id": bot}, options.FindOne().SetProjection(bson.M{"token": 1})).Decode(&row)
	if err != nil || !validToken.MatchString(row.Token) {
		return "", ErrUnavailable
	}
	c.mu.Lock()
	c.cache[bot] = credential{row.Token, time.Now().Add(10 * time.Second)}
	c.mu.Unlock()
	return row.Token, nil
}

func (c *Client) Membership(ctx context.Context, bot, channel string, user int64) (string, error) {
	channel = strings.TrimSpace(channel)
	if channel == "" {
		return "", ErrUnavailable
	}
	if positiveChannel.MatchString(channel) {
		channel = "-" + channel
	}
	token, err := c.token(ctx, bot)
	if err != nil {
		return "", err
	}
	data, _ := json.Marshal(map[string]any{"chat_id": channel, "user_id": user})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.telegram.org/bot"+token+"/getChatMember", bytes.NewReader(data))
	if err != nil {
		return "", ErrUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	// Transport errors can include the token in the URL.
	if err != nil {
		return "", ErrUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode == 401 {
		c.mu.Lock()
		delete(c.cache, bot)
		c.mu.Unlock()
	}
	var body struct {
		OK          bool
		Code        int `json:"error_code"`
		Description string
		Result      struct {
			Status   string
			IsMember bool `json:"is_member"`
		}
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 65536)).Decode(&body) != nil {
		return "", ErrUnavailable
	}
	if !body.OK || resp.StatusCode != 200 {
		if body.Code == 400 && (body.Description == "Bad Request: member not found" || body.Description == "Bad Request: PARTICIPANT_ID_INVALID") {
			return "member_unavailable", nil
		}
		return "", ErrUnavailable
	}
	switch body.Result.Status {
	case "member", "administrator", "creator":
		return "", nil
	case "restricted":
		if body.Result.IsMember {
			return "", nil
		}
	case "kicked", "left":
	default:
		return "", ErrUnavailable
	}
	return "not_subscribed", nil
}
