package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCheckMember(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
		status           int
		fails            bool
	}{
		{"member", `{"ok":true,"result":{"status":"member"}}`, "", 200, false},
		{"admin", `{"ok":true,"result":{"status":"administrator"}}`, "", 200, false},
		{"owner", `{"ok":true,"result":{"status":"creator"}}`, "", 200, false},
		{"restricted member", `{"ok":true,"result":{"status":"restricted","is_member":true}}`, "", 200, false},
		{"restricted", `{"ok":true,"result":{"status":"restricted"}}`, "not_subscribed", 200, false},
		{"left", `{"ok":true,"result":{"status":"left"}}`, "not_subscribed", 200, false},
		{"banned", `{"ok":true,"result":{"status":"kicked"}}`, "not_subscribed", 200, false},
		{"unknown", `{"ok":false,"error_code":400,"description":"Bad Request: member not found"}`, "member_unavailable", 400, false},
		{"historical", `{"ok":false,"error_code":400,"description":"Bad Request: PARTICIPANT_ID_INVALID"}`, "member_unavailable", 400, false},
		{"channel error", `{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`, "", 400, true},
		{"login", `{"ok":false,"error_code":401}`, "", 401, true},
		{"rate limit", `{"ok":false,"error_code":429}`, "", 429, true},
		{"invalid JSON", "<html>", "", 200, true},
		{"timeout", "", "", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Client{cache: map[string]credential{"bot": {"123:dummy", time.Now().Add(time.Minute)}}}
			c.http = &http.Client{Transport: transport(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != "/bot123:dummy/getChatMember" || req.Method != "POST" {
					t.Fatal("unexpected method")
				}
				var data map[string]any
				if err := json.NewDecoder(req.Body).Decode(&data); err != nil || data["chat_id"] != "-100123" || data["user_id"] != float64(42) {
					t.Fatal(data, err)
				}
				if tc.status == 0 {
					return nil, errors.New("URL contains 123:dummy")
				}
				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})}
			got, err := c.Membership(context.Background(), "bot", " 100123 ", 42)
			if got != tc.want || (err != nil) != tc.fails {
				t.Fatal(got, err)
			}
			if err != nil && !errors.Is(err, ErrUnavailable) {
				t.Fatal("unsafe transport error")
			}
			if tc.status == 401 && len(c.cache) > 0 {
				t.Fatal("token not invalidated")
			}
		})
	}
}
