package approver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"brandbot/internal/adminauth"
	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Run only in an isolated container with a disposable loopback MongoDB. No
// deployment URI, existing accounts or provider credentials are used here.
func TestMongoSettingsAndAccess(t *testing.T) {
	if os.Getenv("APPROVER_DISPOSABLE_MONGO") != "1" {
		t.Skip("requires disposable local MongoDB")
	}
	t.Setenv("CORS_ORIGIN", "https://studio.test")
	t.Setenv("BRANDBOT_PUBLIC_URL", "https://studio.test")
	t.Setenv("APPROVER_MCP_CHANNELS", "")
	ctx := t.Context()
	client, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:27017/?directConnection=true"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Disconnect(ctx)
	db := client.Database("auth_referral_test_" + bson.NewObjectID().Hex())
	defer db.Drop(ctx)
	var lookups atomic.Int32
	provider := stub(t, []doc{{"name": "referral_links_list"}, {"name": "referral_link_get"}, {"name": "mcp_capabilities_get"}}, func(name string, args doc) (doc, int) {
		switch name {
		case "mcp_capabilities_get":
			return doc{"channels": []string{"-100"}}, 200
		case "referral_links_list":
			return doc{"items": []doc{}}, 200
		case "referral_link_get":
			raw := "https://example.test/first?sig=a%20b"
			if lookups.Add(1) > 1 {
				raw = "https://example.test/next"
			}
			return doc{"chat_id": "-100", "referral_link_id": "42", "name": "Sale", "url": raw}, 200
		}
		return nil, 400
	})
	t.Setenv("APPROVER_MCP_URL", provider.endpoint)
	mux := http.NewServeMux()
	auth := adminauth.New(db, testSecret, false)
	if err := auth.EnsureIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	const pass = "local-test-password"
	if err := adminauth.Bootstrap(ctx, db, "owner", "Owner", pass); err != nil {
		t.Fatal(err)
	}
	if err := adminauth.Bootstrap(ctx, db, "other", "Other", pass); err == nil {
		t.Fatal("duplicate bootstrap allowed")
	}
	auth.Register(mux)
	s := Register(mux, db, testSecret, true)
	s.http = provider.http
	handler := auth.Middleware(mux)
	type session struct{ cookie, csrf string }
	request := func(login session, method, path, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Origin", "https://studio.test")
		req.Header.Set("X-Requested-With", "admin-ui")
		req.Header.Set("X-CSRF-Token", login.csrf)
		req.Header.Set("Cookie", login.cookie)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s %s got %d, want %d", method, path, w.Code, want)
		}
		return w
	}
	response := func(w *httptest.ResponseRecorder) doc {
		t.Helper()
		var body doc
		if e := json.Unmarshal(w.Body.Bytes(), &body); e != nil {
			t.Fatal(e)
		}
		return body
	}
	readSession := func(w *httptest.ResponseRecorder) session {
		return session{strings.Split(w.Header().Get("Set-Cookie"), ";")[0], str(response(w)["csrfToken"])}
	}
	login := func(name string) session {
		return readSession(request(session{}, "POST", "/api/auth/login", `{"login":"`+name+`","password":"`+pass+`"}`, 200))
	}
	const path = "/api/integrations/approver"
	request(session{}, "GET", path, "", 401)
	root := login("OWNER")
	if str(response(request(root, "GET", "/api/auth/me", "", 200))["csrfToken"]) != root.csrf {
		t.Fatal("session mismatch")
	}
	request(session{root.cookie, ""}, "DELETE", path, "", 403)
	request(root, "GET", "/api/admin-users", "", 200)
	request(root, "PATCH", "/api/admin-users/000000000000000000000001", `{"isActive":false}`, 409)
	created := request(root, "POST", "/api/admin-users", `{"login":"operator","name":"Operator","password":"local-test-password"}`, 201)
	operatorPath := "/api/admin-users/" + str(web.Map(response(created)["user"])["id"])
	temp := login("operator")
	request(temp, "GET", "/api/studio/referrals/channels", "", 403)
	operator := readSession(request(temp, "POST", "/api/auth/password", `{"currentPassword":"local-test-password","newPassword":"changed-test-password"}`, 200))
	request(temp, "GET", "/api/auth/me", "", 401)
	request(operator, "GET", path, "", 403)
	request(operator, "POST", path, `{"key":"test"}`, 403)
	request(operator, "POST", "/api/studio/referrals/search", "{}", 409)
	request(root, "POST", path, `{"key":"Bearer test"}`, 200)
	stored, err := s.read(ctx)
	if err != nil || stored.Encrypted == "" || stored.Encrypted == "test" {
		t.Fatal("expected encrypted key")
	}
	request(operator, "GET", "/api/studio/referrals/channels", "", 200)
	request(operator, "GET", "/api/studio/referrals/reference?chatId=-100&linkId=42", "", 200)
	request(operator, "POST", "/api/studio/referrals/search", `{"chatId":"-100"}`, 200)
	request(operator, "POST", "/api/studio/referrals/search", `{"chatId":"-200"}`, 403)
	request(root, "POST", path, `{"key":"test","channelIds":"-100"}`, 200)
	blocks := []any{doc{"id": "start", "buttons": []any{doc{"id": "link", "action": "url", "referral": doc{"chatId": "-100", "linkId": "42", "parameters": []any{doc{"key": "utm", "value": "demo"}}}}}}}
	routes, err := s.Prepare(ctx, "bot", blocks, nil)
	if err != nil || len(routes) != 1 || lookups.Load() != 1 {
		t.Fatal("publish or cache issue", err)
	}
	_, err = db.Collection("bots").InsertOne(ctx, doc{"id": "bot", "isActive": true, "editorState": doc{"studio": doc{"referralRoutes": routes}}})
	if err != nil {
		t.Fatal(err)
	}
	redirect := "/api/referrals/r/bot/" + str(web.Map(routes[0])["key"]) + "?utm=spoof"
	check := func(expected string) {
		w := request(session{}, "GET", redirect, "", 302)
		if w.Header().Get("Location") != expected {
			t.Fatal("wrong location")
		}
	}
	check("https://example.test/first?sig=a%20b&utm=demo")
	_, err = db.Collection("studioReferralUrls").UpdateOne(ctx, doc{"_id": "-100:42"}, doc{"$set": doc{"checkedAt": time.Now().Add(-11 * time.Minute)}})
	if err != nil {
		t.Fatal(err)
	}
	run, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); s.Run(run) }()
	defer func() { cancel(); <-done }()
	for start := time.Now(); time.Since(start) < 5*time.Second; {
		cached, err := s.cachedURL(ctx, binding{"-100", "42"})
		if err == nil && cached.URL == "https://example.test/next" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	check("https://example.test/next?utm=demo")
	request(root, "DELETE", path, "", 200)
	request(operator, "POST", "/api/studio/referrals/search", "{}", 409)
	request(root, "POST", operatorPath+"/reset-password", `{"password":"local-test-password"}`, 200)
	request(operator, "GET", "/api/auth/me", "", 401)
	temp = login("operator")
	request(root, "PATCH", operatorPath, `{"role":"superadmin"}`, 200)
	request(temp, "GET", "/api/auth/me", "", 401)
	request(root, "POST", "/api/auth/logout", "", 200)
	request(root, "GET", "/api/auth/me", "", 401)
}
