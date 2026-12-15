package approver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"brandbot/internal/studio"
	"brandbot/internal/web"
)

const testSecret = "0123456789abcdef0123456789abcdef"

func TestSettingsInterop(t *testing.T) {
	t.Setenv("APPROVER_MCP_URL", "https://example.test/mcp")
	t.Setenv("APPROVER_MCP_CHANNELS", `{"-100":"Title"}`)
	t.Setenv("BRANDBOT_PUBLIC_URL", "http://127.0.0.1:3000")
	s := newService(nil, testSecret, false)
	if s.invalid || s.defaults["-100"] != "Title" {
		t.Fatal("bad settings")
	}
	const fromNode = "ABEiM0RVZneImaq7.dECSxdbay2ObyMzJPZXKaA.lXNH5FXhxcjqUGgdAQ"
	if k, err := s.unseal(fromNode); err != nil || k != "test-only-key" {
		t.Fatal("Node interoperability failed")
	}
	sealed := s.seal("test-only-key")
	if k, err := s.unseal(sealed); err != nil || k != "test-only-key" || sealed == s.seal(k) {
		t.Fatal("AES-GCM roundtrip or nonce reuse")
	}
	for _, raw := range []string{"", "..", "abc.def.ghi", "A.B.C.D", fromNode + "XX", "@@.@@.abc"} {
		if _, err := s.unseal(raw); err == nil {
			t.Error("accepted invalid ciphertext")
		}
	}
	key, ids, err := s.input(doc{"key": " Bearer test-key ", "channelIds": "-100,-100\n200"})
	if err != nil || key != "test-key" || strings.Join(ids, ",") != "-100,200" {
		t.Fatal("bad input normalization")
	}
	for _, input := range []doc{{"key": " "}, {"key": "wrong spaces"}, {"key": "valid", "channelIds": "-0"}, {"key": "x", "channelIds": []int{}}, {"key": strings.Repeat("x", 4097)}} {
		if _, _, err = s.input(input); err == nil {
			t.Error("expected invalid settings")
		}
	}
	if _, err = s.save(t.Context(), doc{"key": "test-only-key"}); err != unavailable {
		t.Fatal("disabled provider must not send requests")
	}
}

// Serve a synthetic MCP server on loopback. A request to a real endpoint is
// impossible here: provider clients use only the test TLS trust store.
func stub(t *testing.T, tools []doc, fn func(string, doc) (doc, int)) *client {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test" {
			t.Error("missing authorization")
		}
		var request struct {
			ID     int64
			Method string
			Params doc
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		if request.Method != "initialize" && (r.Header.Get("MCP-Session-Id") != "test-session" || r.Header.Get("MCP-Protocol-Version") != "test-protocol") {
			t.Error("missing negotiated headers")
		}
		result := doc{}
		switch request.Method {
		case "initialize":
			w.Header().Set("MCP-Session-Id", "test-session")
			result["protocolVersion"] = "test-protocol"
		case "notifications/initialized":
			if request.ID != 0 {
				t.Error("notification should have no id")
			}
			w.WriteHeader(202)
			return
		case "tools/list":
			result["tools"] = tools
		case "tools/call":
			content, status := fn(str(request.Params["name"]), web.Map(request.Params["arguments"]))
			if status != 200 {
				w.WriteHeader(status)
				return
			}
			result["structuredContent"] = content
		default:
			t.Error("unknown method")
		}
		web.JSON(w, 200, doc{"result": result, "id": request.ID})
	}))
	c := newClient(server.Client(), server.URL, "test", map[string]string{"-100": "Saved title"})
	t.Cleanup(func() { c.close(); server.Close() })
	return c
}

func TestMCP(t *testing.T) {
	var calls atomic.Int32
	row := doc{"chat_id": "-100", "referral_link_id": "42", "name": "Sale", "url": "https://example.test/new"}
	tools := []doc{{"name": "referral_links_list", "inputSchema": doc{"properties": doc{"q": doc{}}}}, {"name": "referral_link_get"}, {"name": "dataset_catalog"}, {"name": "mcp_capabilities_get"}}
	c := stub(t, tools, func(name string, args doc) (doc, int) {
		switch name {
		case "mcp_capabilities_get":
			return doc{"channels": []string{"-100", "200"}}, 200
		case "dataset_catalog":
			calls.Add(1)
			if args["after_chat_id"] == nil {
				return doc{"channels": []doc{}, "channels_next_after_id": "99"}, 200
			}
			return doc{"channels": []doc{{"chat_id": "-100", "title": " New title "}, {"chat_id": "200", "title": "Other"}}}, 200
		case "referral_links_list":
			if args["q"] != "sale" {
				t.Error("q not sent")
			}
			return doc{"items": []doc{row}, "next_after_id": nil}, 200
		case "referral_link_get":
			return row, 200
		}
		return nil, 400
	})
	ctx := t.Context()
	if granted, err := c.check(ctx); err != nil || len(granted) != 1 {
		t.Fatal("channel restriction failed", err)
	}
	var workers sync.WaitGroup
	for range 5 {
		workers.Go(func() {
			rows := c.list(ctx)
			if len(rows) != 1 || rows[0]["name"] != "New title" {
				t.Error("wrong titles")
			}
		})
	}
	workers.Wait()
	if calls.Load() != 2 {
		t.Fatal("catalog was not shared")
	}
	if _, err := c.search(ctx, doc{"chatId": "200"}); err != notAllowed {
		t.Error("bad channel accepted")
	}
	if _, err := c.search(ctx, doc{"chatId": "-100", "cursor": "0"}); err == nil {
		t.Error("invalid cursor")
	}
	result, err := c.search(ctx, doc{"chatId": "-100", "q": "sale"})
	if err != nil || len(result["items"].([]item)) != 1 {
		t.Fatal("missing result", err)
	}
	if link, err := c.get(ctx, "-100", "42"); err != nil || link.Name != "Sale" {
		t.Fatal("wrong link")
	}
	if _, err := c.get(ctx, "-100", "43"); err == nil {
		t.Fatal("accepted wrong id")
	}
	c.close()
	if _, err := c.get(ctx, "-100", "42"); err != unavailable {
		t.Fatal("client still active")
	}
}

func TestFallbackSearchAndCatalog(t *testing.T) {
	c := stub(t, []doc{{"name": "referral_links_list"}, {"name": "referral_link_get"}, {"name": "dataset_catalog"}}, func(name string, args doc) (doc, int) {
		if name == "dataset_catalog" {
			return nil, 503
		}
		if args["q"] != nil {
			t.Error("query sent to old MCP")
		}
		row := doc{"chat_id": "-100", "referral_link_id": "42", "description": "Sale", "url": "https://example.test/"}
		if args["after_id"] == nil {
			return doc{"items": []doc{}, "next_after_id": "40"}, 200
		}
		return doc{"items": []doc{row}}, 200
	})
	if _, err := c.check(t.Context()); err != nil {
		t.Fatal(err)
	}
	if c.list(t.Context())[0]["name"] != "Saved title" {
		t.Fatal("lost saved name")
	}
	result, err := c.search(t.Context(), doc{"chatId": "-100", "q": "SALE example.test"})
	if err != nil || len(result["items"].([]item)) != 1 {
		t.Fatal("old API fallback failed")
	}
}

func TestPublishedReferral(t *testing.T) {
	block := func(id string) doc {
		return doc{"id": id, "action": "url", "referral": doc{"chatId": "-100", "linkId": "42", "parameters": []any{doc{"key": "ref", "value": "ignore"}, doc{"key": "utm_source", "value": "channel"}}}}
	}
	a, b := block("button1"), block("button2")
	blocks := []any{doc{"id": "start", "buttons": []any{a, b}}}
	calls := 0
	lookup := func(binding) (reference, error) {
		calls++
		return reference{URL: "https://example.test/go?ref=old&sig=a%20b#offer", Name: "Weekly"}, nil
	}
	routes, err := prepare("https://studio.test", "bot", blocks, nil, lookup)
	if err != nil || calls != 1 || len(routes) != 2 {
		t.Fatal("expected unique lookup", err)
	}
	route := web.Map(routes[0])
	if destination(str(a["url"]), route) != "https://example.test/go?ref=old&sig=a%20b&utm_source=channel#offer" {
		t.Error("parameters changed")
	}
	expected := "https://studio.test/api/referrals/r/bot/" + str(route["key"])
	if web.Map(a["referral"])["redirectUrl"] != expected {
		t.Error("missing redirect")
	}
	again, err := prepare("https://studio.test", "bot", blocks, routes, lookup)
	if err != nil || web.Map(again[0])["key"] != route["key"] {
		t.Fatal("changed route key")
	}
	b["id"] = a["id"]
	if _, err = prepare("https://studio.test", "bot", blocks, nil, lookup); err == nil {
		t.Error("duplicate key allowed")
	}
	_, err = prepare("https://studio.test", "bot", blocks, nil, func(binding) (reference, error) { return reference{}, unconfigured })
	var e *studio.Error
	if !errors.As(err, &e) || e.BlockID != "start" || e.Status != 409 {
		t.Error("missing block error")
	}
}

func TestStaleCacheAndEndpoint(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if pause(ctx, time.Hour) {
		t.Error("worker failed to stop")
	}
	ref := reference{URL: "https://example.test", Checked: time.Now()}
	broken := func() (reference, error) { return reference{}, unavailable }
	if _, err := resolve(ref, func() (reference, error) { t.Fatal("unexpected refetch"); return reference{}, nil }); err != nil {
		t.Fatal(err)
	}
	ref.Checked = ref.Checked.Add(-11 * time.Minute)
	if _, err := resolve(ref, broken); err != nil {
		t.Fatal("temporary outage must reuse cache")
	}
	if _, err := resolve(ref, func() (reference, error) { return reference{}, notAllowed }); err != notAllowed {
		t.Fatal("forbidden URL reused")
	}
	ref.Checked = ref.Checked.Add(-24 * time.Hour)
	if _, err := resolve(ref, broken); err != unavailable {
		t.Fatal("stale URL reused")
	}
	for _, endpoint := range []string{"http://test", "https://user:test@host", "https://example.test/?q=abc", "https://host/#x"} {
		if validEndpoint(endpoint) {
			t.Error("unsafe endpoint")
		}
	}
	if newHTTPClient().CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Fatal("redirects allowed")
	}
}
