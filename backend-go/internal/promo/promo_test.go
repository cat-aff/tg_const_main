package promo

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPageStatus(t *testing.T) {
	c := &Client{}
	check := func(expected string) {
		t.Helper()
		if actual := c.PageStatus(); actual != expected {
			t.Fatalf("expected %s, got %s", expected, actual)
		}
	}
	check("offline")
	c.lastSync.Store(time.Now().Unix())
	check("disabled")
	c.config.Testers = []int64{42}
	check("testOnly")
	j := Job{Delivery: "page", Audience: "test", Lease: time.Now().Add(time.Second * 30), Expires: time.Now().Add(time.Hour)}
	c.current.Store(&j)
	check("test")
	c.config.AllowSubscribers = true
	j.Audience = "subscribers"
	check("subscribers")
	j.Lease = time.Now().Add(-time.Second)
	check("waiting")
	c.lastSync.Store(time.Now().Unix() - 50)
	check("offline")
}

func TestPilot(t *testing.T) {
	for _, pair := range [][2]string{{"1785315642907", "1785315850296"}, {"1794917561567", "1794917639172"}} {
		t.Run(pair[0], func(t *testing.T) {
			bot, block := pair[0], pair[1]
			cfg := Config{Key: strings.Repeat("x", 32), PageBlockID: block, Testers: []int64{7, 7}}
			encoded, _ := json.Marshal(map[string]Config{bot: cfg})
			t.Setenv("PROMO_BOTS", string(encoded))
			t.Setenv("PROMO_API_URL", "http://bad.test/")
			if New(bot, nil) != nil {
				t.Fatal("plaintext connection")
			}
			var j = Job{Page: "Page", Message: "Message", RequestID: strings.Repeat("1", 32), Lease: time.Now().Add(35 * time.Second), Expires: time.Now().Add(time.Hour), Delivery: "both", Audience: "test", Completed: []string{}}
			requests := make(chan string, 12)
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var in struct {
					BotID          string `json:"bot_id"`
					Action, Result string
					Capabilities   struct{ Testers int }
				}
				if json.NewDecoder(r.Body).Decode(&in) != nil || in.BotID != bot || r.Header.Get("Authorization") != "Bearer "+cfg.Key {
					t.Error("wrong bot or credentials")
				}
				if r.URL.Path == "/current" {
					if in.Capabilities.Testers != 1 {
						t.Error("duplicate testers")
					}
					json.NewEncoder(w).Encode(map[string]any{"job": j})
				} else {
					requests <- in.Action + ":" + in.Result
					w.Write([]byte("{}"))
				}
			}))
			defer server.Close()
			t.Setenv("PROMO_API_URL", server.URL+"/")
			reviews := 0
			c := New(bot, func(_ context.Context, id string, _ Config, _ Job) (Report, error) {
				reviews++
				return Report{Result: "running"}, nil
			})
			c.http = server.Client()
			if !c.Matches(block, "message", false) || c.Matches("other", "message", true) || c.Matches(block, "quiz", true) || New("other", nil) != nil {
				t.Fatal("incorrect binding")
			}
			refresh := func(page bool) {
				if err := c.refresh(t.Context(), page); err != nil {
					t.Fatal(err)
				}
			}
			expect := func(want string) {
				select {
				case got := <-requests:
					if got != want {
						t.Fatal(got)
					}
				default:
					t.Fatal("missing", want)
				}
			}
			refresh(false)
			expect("page:missing")
			if reviews != 0 {
				t.Fatal("missing block allowed broadcast")
			}
			refresh(true)
			expect("page:done")
			expect("broadcast:running")
			yes := func() bool { return true }
			if reviews != 1 || c.Page(7, yes).Page != "Page" || c.Page(8, yes) != nil || c.Page(7, func() bool { return false }).Page == "Page" {
				t.Fatal("pilot access")
			}
			j.Audience = "subscribers"
			refresh(true)
			if reviews != 1 || c.Page(7, yes).Page == "Page" || c.Page(8, yes) != nil {
				t.Fatal("subscriber delivery enabled")
			}
			j.Audience = "test"
			c.config.PageOnly = true
			for _, mode := range []string{"broadcast", "both"} {
				j.Delivery = mode
				refresh(true)
				if reviews != 1 || len(requests) != 0 {
					t.Fatal("unexpected broadcast in page-only mode")
				}
			}
			j.Delivery = "page"
			refresh(true)
			expect("page:done")
			if c.Page(7, yes).Page != "Page" || reviews != 1 {
				t.Fatal("page update required a broadcast")
			}
			j.Lease = time.Now().Add(-time.Second)
			refresh(true)
			if reviews != 1 || c.Page(7, yes).Page == "Page" {
				t.Fatal("stale page")
			}
		})
	}
}

func TestManagedBinding(t *testing.T) {
	t.Setenv("PROMO_API_URL", "https://example.invalid/api/promo-delivery/")
	t.Setenv("PROMO_BOTS", "")
	t.Setenv("PROMO_STUDIO_SECRET", strings.Repeat("x", 32))
	t.Setenv("PROMO_STUDIO_TESTERS", "[7,7]")
	t.Setenv("PROMO_STUDIO_SUBSCRIBERS", "false")
	c := NewBound("new", nil, "-111", "offer")
	if c == nil || c.config.Key != "ed7e8f1717bc42181c1ee6dc4d2fbc7ceba5176f7280b5634cbf2310b113e831" || !c.config.PageOnly || c.config.AllowSubscribers || len(c.config.Testers) != 1 {
		t.Fatal("invalid derived configuration")
	}
	if !c.Matches("offer", "message", true) || c.Matches("other", "message", true) || NewBound("new", nil, "", "offer") != nil {
		t.Fatal("block must be scoped to a project")
	}
}

func TestPageUpload(t *testing.T) {
	name := fmt.Sprintf("%x.mp4", sha256.Sum256([]byte("sample")))
	j := Job{Asset: name, Content: Content{MediaKind: "video"}, Page: "P", Message: "P", RequestID: strings.Repeat("1", 32), Lease: time.Now().Add(30 * time.Second), Expires: time.Now().Add(time.Hour), Delivery: "page", Audience: "subscribers", Completed: []string{"page"}}
	downloads := make(chan bool, 4)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Promo-Media") != "1" || r.Header.Get("Authorization") != "Bearer key" {
			t.Error("credentials")
		}
		switch r.URL.Path {
		case "/current":
			json.NewEncoder(w).Encode(map[string]any{"job": j})
		case "/media":
			var body map[string]string
			if json.NewDecoder(r.Body).Decode(&body) != nil || body["block_id"] != "block" || body["asset"] == "" || body["request_id"] != j.RequestID {
				t.Error("binding")
			}
			downloads <- true
			w.Write([]byte("sample"))
		default:
			t.Error(r.URL.Path)
		}
	}))
	defer server.Close()
	c := Client{http: server.Client(), endpoint: server.URL + "/", bot: "bot", config: Config{PageOnly: true, AllowSubscribers: true, PageBlockID: "block", Key: "key"}}
	for range 2 {
		if err := c.refresh(t.Context(), true); err != nil {
			t.Fatal(err)
		}
	}
	page := c.Page(1, func() bool { return true })
	if page == nil || page.Upload == nil || string(page.Upload.Data) != "sample" || len(downloads) != 1 {
		t.Fatal("missing or repeated upload")
	}
	bad := j
	bad.Asset = strings.Repeat("0", 64) + ".mp4"
	if c.loadMedia(t.Context(), &bad) == nil {
		t.Fatal("wrong checksum")
	}
	bad.MediaKind = "photo"
	if c.valid(&bad) {
		t.Fatal("wrong kind")
	}
}
