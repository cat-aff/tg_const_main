// Package promo leases a bot-specific page and submits broadcasts for CRM review.
package promo

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"brandbot/internal/providerhttp"
	"brandbot/internal/telegram"
)

type Config struct {
	Key, PageBlockID, Fallback string
	Testers                    []int64
	AllowSubscribers           bool
	PageOnly                   bool
	Rate                       int
}
type Button struct {
	Label string `json:"label"`
	URL   string `json:"url"`
}
type Content struct {
	MediaID   string   `json:"media_id" bson:"media_id"`
	MediaKind string   `json:"media_kind" bson:"media_kind"`
	Buttons   []Button `json:"buttons"`
}
type Job struct {
	Content
	Asset                             string               `json:"media_asset,omitempty"`
	Upload                            *telegram.Attachment `json:"-"`
	RequestID                         string               `json:"request_id"`
	Lease                             time.Time            `json:"lease_until"`
	Expires                           time.Time            `json:"expires_at"`
	Audience, Delivery, Page, Message string
	Completed                         []string
}
type Report struct {
	Result  string `json:"result"`
	Sent    int    `json:"sent"`
	Failed  int    `json:"failed"`
	Unknown int    `json:"unknown"`
}
type Review func(context.Context, string, Config, Job) (Report, error)

type Client struct {
	config        Config
	bot, endpoint string
	http          *http.Client
	review        Review
	current       atomic.Pointer[Job]
	lastSync      atomic.Int64
}

var invalid = errors.New("invalid promo response")
var requestID = regexp.MustCompile("^[a-f0-9]{32}$")
var mediaID = regexp.MustCompile("^[a-zA-Z0-9_-]{1,512}$")

func New(bot string, review Review) *Client {
	return NewBound(bot, review, "", "")
}

var identifier = regexp.MustCompile("^[a-zA-Z0-9_-]{1,128}$")
var chatID = regexp.MustCompile("^-?[1-9][0-9]{0,18}$")

func NewBound(bot string, review Review, chat, block string) *Client {
	var configs map[string]Config
	if raw := os.Getenv("PROMO_BOTS"); raw != "" && json.Unmarshal([]byte(raw), &configs) != nil {
		return nil
	}
	cfg, static := configs[bot]
	if !static {
		secret := os.Getenv("PROMO_STUDIO_SECRET")
		if len(secret) < 32 || !identifier.MatchString(bot) || !identifier.MatchString(block) || !chatID.MatchString(chat) {
			return nil
		}
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte(strings.Join([]string{"promo-v1", bot, chat, block}, ":")))
		cfg = Config{Key: hex.EncodeToString(mac.Sum(nil)), PageBlockID: block, PageOnly: true,
			AllowSubscribers: os.Getenv("PROMO_STUDIO_SUBSCRIBERS") == "true"}
		if ids := os.Getenv("PROMO_STUDIO_TESTERS"); ids != "" && json.Unmarshal([]byte(ids), &cfg.Testers) != nil {
			return nil
		}
	}
	raw := os.Getenv("PROMO_API_URL")
	u, err := url.Parse(raw)
	if len(cfg.Key) < 32 || err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || !strings.HasSuffix(raw, "/") {
		return nil
	}
	slices.Sort(cfg.Testers)
	cfg.Testers = slices.Compact(cfg.Testers)
	for _, id := range cfg.Testers {
		if id <= 0 || id >= 1<<53 {
			return nil
		}
	}
	if static && cfg.PageBlockID != "" && cfg.Fallback == "" {
		cfg.Fallback = "Сейчас нет активного промокода."
	}
	return &Client{bot: bot, config: cfg, endpoint: raw, review: review, http: providerhttp.New(6 * time.Second)}
}

func (c *Client) Matches(id, kind string, marked bool) bool {
	if c == nil || kind != "message" {
		return false
	}
	if c.config.PageBlockID != "" {
		return c.config.PageBlockID == id
	}
	return marked
}

func (c *Client) post(ctx context.Context, action string, body map[string]any) (*http.Response, error) {
	body["bot_id"] = c.bot
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", c.endpoint+action, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.config.Key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Promo-Media", "1")
	if action == "media" {
		download := *c.http
		download.Timeout = 12 * time.Second
		return download.Do(req)
	}
	return c.http.Do(req)
}

func (c *Client) call(ctx context.Context, action string, body map[string]any, out any) error {
	res, err := c.post(ctx, action, body)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return invalid
	}
	return json.NewDecoder(io.LimitReader(res.Body, 128<<10)).Decode(out)
}

var assetID = regexp.MustCompile("^[a-f0-9]{64}[.](jpg|png|gif|mp4)$")

func (c *Client) loadMedia(ctx context.Context, j *Job) error {
	if prev := c.current.Load(); prev != nil && prev.Asset == j.Asset && prev.Upload != nil {
		j.Upload = prev.Upload
		return nil
	}
	res, err := c.post(ctx, "media", map[string]any{"request_id": j.RequestID, "asset": j.Asset, "block_id": c.config.PageBlockID})
	if err != nil {
		return err
	}
	defer res.Body.Close()
	const limit = 50 << 20
	if res.StatusCode != 200 || res.ContentLength > limit {
		return invalid
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || len(data) == 0 || len(data) > limit {
		return invalid
	}
	digest := sha256.Sum256(data)
	if hex.EncodeToString(digest[:]) != j.Asset[:64] {
		return invalid
	}
	j.Upload = &telegram.Attachment{Name: j.Asset, Data: data}
	return nil
}

func (j *Job) live() bool {
	now := time.Now()
	return j != nil && j.Lease.After(now) && !j.Lease.After(now.Add(45*time.Second)) && !j.Lease.After(j.Expires)
}
func (c *Client) valid(j *Job) bool {
	if !j.live() || !requestID.MatchString(j.RequestID) || j.Completed == nil || !slices.Contains([]string{"both", "page", "broadcast"}, j.Delivery) {
		return false
	}
	if c.config.PageOnly && j.Delivery != "page" {
		return false
	}
	if !(j.Audience == "test" && len(c.config.Testers) > 0 || j.Audience == "subscribers" && c.config.AllowSubscribers) {
		return false
	}
	if j.Page == "" || j.Message == "" || telegram.UTF16Length(j.Page) > 4096 || telegram.UTF16Length(j.Message) > 4096 || len(j.Buttons) > 8 {
		return false
	}
	if j.MediaID != "" && (!mediaID.MatchString(j.MediaID) || !slices.Contains([]string{"photo", "video", "animation"}, j.MediaKind)) {
		return false
	}
	if j.Asset != "" {
		if !assetID.MatchString(j.Asset) || j.MediaID != "" || j.Delivery != "page" ||
			map[string]string{"jpg": "photo", "png": "photo", "gif": "animation", "mp4": "video"}[j.Asset[65:]] != j.MediaKind {
			return false
		}
	}
	for _, b := range j.Buttons {
		u, err := url.Parse(b.URL)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.TrimSpace(b.Label) == "" {
			return false
		}
	}
	return true
}

// Page returns nil to preserve the original page outside the pilot audience.
func (c *Client) Page(user int64, subscribed func() bool) *Job {
	tester := slices.Contains(c.config.Testers, user)
	if !tester && !c.config.AllowSubscribers {
		return nil
	}
	j := c.current.Load()
	if j.live() && j.Delivery != "broadcast" && (tester || j.Audience == "subscribers") && subscribed() && j == c.current.Load() && j.live() {
		return j
	}
	if c.config.Fallback != "" {
		return &Job{Page: c.config.Fallback}
	}
	return nil
}

func (c *Client) refresh(ctx context.Context, hasPage bool) error {
	var response struct{ Job *Job }
	err := c.call(ctx, "current", map[string]any{"capabilities": map[string]any{"block_id": c.config.PageBlockID, "has_page": hasPage, "testers": len(c.config.Testers), "subscribers": c.config.AllowSubscribers}}, &response)
	j := response.Job
	if err == nil {
		c.lastSync.Store(time.Now().Unix())
	} else {
		c.lastSync.Store(0)
	}
	if err != nil || !c.valid(j) {
		c.current.Store(nil)
		return err
	}
	if j.Asset != "" && !hasPage {
		c.current.Store(nil)
		return c.call(ctx, "receipt", map[string]any{"action": "page", "result": "missing", "request_id": j.RequestID}, &struct{}{})
	}
	if j.Asset != "" {
		if err := c.loadMedia(ctx, j); err != nil || !j.live() {
			c.current.Store(nil)
			return invalid
		}
	}
	c.current.Store(j)
	report := func(action string, r Report) error {
		return c.call(ctx, "receipt", map[string]any{"action": action, "request_id": j.RequestID, "result": r.Result, "sent": r.Sent, "unknown": r.Unknown, "failed": r.Failed}, &struct{}{})
	}
	if j.Delivery != "broadcast" {
		if !hasPage {
			return report("page", Report{Result: "missing"})
		}
		if !slices.Contains(j.Completed, "page") {
			if err := report("page", Report{Result: "done"}); err != nil {
				c.current.Store(nil)
				return err
			}
		}
	}
	if j.Delivery != "page" && !slices.Contains(j.Completed, "broadcast") && j.live() && c.review != nil {
		r, err := c.review(ctx, c.bot, c.config, *j)
		if err != nil {
			return err
		}
		if r.Result != "" {
			return report("broadcast", r)
		}
	}
	return nil
}

// PageStatus reports what the bot can show, without returning codes, user IDs
// or credentials. A successful poll does not imply that a page is active.
func (c *Client) PageStatus() string {
	if c == nil {
		return "unbound"
	}
	if time.Now().Unix()-c.lastSync.Load() > 45 {
		return "offline"
	}
	if !c.config.AllowSubscribers && len(c.config.Testers) == 0 {
		return "disabled"
	}
	if j := c.current.Load(); j.live() && j.Delivery != "broadcast" {
		return j.Audience
	}
	if !c.config.AllowSubscribers {
		return "testOnly"
	}
	return "waiting"
}

func (c *Client) Run(ctx context.Context, hasPage bool) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	defer c.current.Store(nil)
	for ctx.Err() == nil {
		work, cancel := context.WithTimeout(ctx, 14*time.Second)
		if err := c.refresh(work, hasPage); err != nil && ctx.Err() == nil {
			log.Printf("promo synchronization unavailable for bot %s (%T)", c.bot, err)
		}
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
