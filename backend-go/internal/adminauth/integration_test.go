package adminauth

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type loginState struct{ cookie, csrf, id string }

func request(handler http.Handler, auth loginState, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Cookie", auth.cookie)
	r.Header.Set("X-CSRF-Token", auth.csrf)
	r.Header.Set("X-Requested-With", "admin-ui")
	r.Header.Set("Origin", "https://studio.test")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

func decodeAuth(t *testing.T, w *httptest.ResponseRecorder) loginState {
	t.Helper()
	var reply struct {
		CSRF string `json:"csrfToken"`
		User struct {
			ID string `json:"id"`
		} `json:"user"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}
	cookie := strings.Split(w.Header().Get("Set-Cookie"), ";")[0]
	return loginState{cookie, reply.CSRF, reply.User.ID}
}

func TestMongoAdmin(t *testing.T) {
	if os.Getenv("ADMIN_DISPOSABLE_MONGO") != "1" {
		t.Skip("requires disposable local MongoDB")
	}
	t.Setenv("CORS_ORIGIN", "https://studio.test")
	ctx := t.Context()
	client, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:27017/?directConnection=true"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Disconnect(ctx)
	db := client.Database("auth_test_" + bson.NewObjectID().Hex())
	defer db.Drop(ctx)
	const secret = "0123456789abcdef0123456789abcdef"
	const password = "local-test-password"
	mux := http.NewServeMux()
	service := New(db, secret, true)
	if err = service.EnsureIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	service.Register(mux)
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	mux.HandleFunc("POST /api/bots", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(201) })
	mux.HandleFunc("GET /uploads/photo", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	handler := service.Middleware(mux)
	expect := func(a loginState, method, path, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		w := request(handler, a, method, path, body)
		if w.Code != status {
			t.Fatalf("%s %s got %d expected %d", method, path, w.Code, status)
		}
		for _, field := range []string{"passwordHash", "sessionVersion", "scrypt-v1", password} {
			if strings.Contains(w.Body.String(), field) {
				t.Fatal("sensitive response")
			}
		}
		return w
	}
	blank := loginState{}
	const auth = "/api/auth/"
	const users = "/api/admin-users"
	const media = "/uploads/photo"
	login := func(name, pass string) loginState {
		t.Helper()
		w := expect(blank, "POST", auth+"login", fmt.Sprintf(`{"login":%q,"password":%q}`, name, pass), 200)
		a := decodeAuth(t, w)
		if !strings.Contains(w.Header().Get("Set-Cookie"), "HttpOnly; Secure; SameSite=Lax") || !csrfPattern.MatchString(a.csrf) || a.id == "" {
			t.Fatal("invalid login result")
		}
		return a
	}

	done := make(chan error, 2)
	for range 2 {
		go func() { done <- Bootstrap(ctx, db, "Admin@Example.Test", "Owner", password) }()
	}
	one, two := <-done, <-done
	if (one == nil) == (two == nil) {
		t.Fatal("expected a single bootstrap success")
	}
	expect(blank, "GET", "/api/health", "", 200)
	expect(blank, "POST", auth+"register", "{}", 401)
	expect(blank, "GET", users, "", 401)
	expect(blank, "GET", media, "", 401)
	for _, raw := range []string{
		`{"login":"admin@example.test","password":"wrong"}`,
		`{"login":"missing","password":"local-test-password"}`,
		`{"login":{"$ne":null},"password":"local-test-password"}`,
		`{"login":"admin@example.test","password":{"$ne":""}}`,
	} {
		w := expect(blank, "POST", auth+"login", raw, 401)
		if !strings.Contains(w.Body.String(), badLogin.message) {
			t.Error("account disclosure")
		}
	}

	root := login(" ADMIN@example.test ", password)
	expect(root, "GET", auth+"me", "", 200)
	if w := expect(root, "GET", media, "", 200); w.Header().Get("Cache-Control") != "private, no-store" {
		t.Error("cacheable upload")
	}
	forged := root
	forged.cookie += "x"
	expect(forged, "GET", media, "", 401)
	forged = root
	forged.csrf = strings.Repeat("é", 64)
	expect(forged, "POST", "/api/bots", "{}", 403)
	expect(forged, "POST", auth+"logout", "", 403)
	expect(root, "POST", "/api/bots", "{}", 201)
	expect(root, "PATCH", users+"/oops", "{}", 400)
	expect(root, "PATCH", users+"/"+root.id, `{"isActive":"false"}`, 400)
	expect(root, "PATCH", users+"/"+root.id, `{"isActive":false}`, 409)
	expect(root, "PATCH", users+"/"+root.id, `{"role":"admin"}`, 409)
	expect(root, "POST", users+"/"+root.id+"/reset-password", `{"password":"different-password"}`, 409)
	expect(root, "POST", users, `{"login":"admin@example.test","name":"Admin","password":"local-test-password"}`, 409)
	expect(root, "POST", users, `{"login":"helper","name":"Helper","role":"owner","password":"local-test-password"}`, 400)
	expect(root, "POST", users, `{"login":"helper","name":"Helper","password":"short"}`, 400)
	helper := decodeAuth(t, expect(root, "POST", users, `{"login":"Helper","name":"Helper","password":"local-test-password"}`, 201))
	target := users + "/" + helper.id
	staff := login("helper", password)
	if w := expect(staff, "GET", media, "", 403); !strings.Contains(w.Body.String(), "PASSWORD_CHANGE_REQUIRED") {
		t.Error("missing temporary password guard")
	}
	expect(staff, "POST", auth+"password", `{"currentPassword":"wrong","newPassword":"new-local-test-password"}`, 400)
	expect(staff, "POST", auth+"password", `{"currentPassword":"local-test-password","newPassword":"local-test-password"}`, 400)
	rotated := decodeAuth(t, expect(staff, "POST", auth+"password", `{"currentPassword":"local-test-password","newPassword":"new-local-test-password"}`, 200))
	if rotated.cookie == staff.cookie || staff.csrf == rotated.csrf {
		t.Fatal("session not regenerated")
	}
	expect(staff, "GET", auth+"me", "", 401)
	expect(rotated, "GET", media, "", 200)
	expect(rotated, "GET", users, "", 403)
	expect(rotated, "PATCH", target, `{"role":"superadmin"}`, 403)
	another := login("helper", "new-local-test-password")
	expect(root, "PATCH", target, `{"isActive":false}`, 200)
	expect(blank, "POST", auth+"login", `{"login":"helper","password":"new-local-test-password"}`, 401)
	expect(root, "PATCH", target, `{"isActive":true}`, 200)
	expect(another, "GET", auth+"me", "", 401)
	expect(rotated, "GET", auth+"me", "", 401)
	staff = login("helper", "new-local-test-password")
	expect(root, "POST", target+"/reset-password", `{"password":"local-test-password"}`, 200)
	expect(staff, "GET", auth+"me", "", 401)
	temp := login("helper", password)
	expect(temp, "GET", media, "", 403)
	expect(root, "PATCH", target, `{"role":"superadmin"}`, 200)
	expect(temp, "GET", auth+"me", "", 401)
	temp = login("helper", password)
	other := decodeAuth(t, expect(temp, "POST", auth+"password", `{"currentPassword":"local-test-password","newPassword":"different-password"}`, 200))
	expect(other, "GET", users, "", 200)
	checkSessions(t, db, expect, root)
	// Both requests target an active superadmin. Exactly one must remain active.
	var wg sync.WaitGroup
	results := make(chan int, 2)
	for _, pair := range [][2]loginState{{other, root}, {root, other}} {
		wg.Go(func() { results <- request(handler, pair[0], "PATCH", users+"/"+pair[1].id, `{"isActive":false}`).Code })
	}
	wg.Wait()
	if (<-results == 200) == (<-results == 200) {
		t.Fatal("reciprocal revocation race")
	}
	count, err := db.Collection("adminaccounts").CountDocuments(ctx, bson.M{"role": "superadmin", "isActive": true})
	if err != nil || count != 1 {
		t.Fatal("wrong number of superadmins")
	}
	if request(handler, root, "GET", auth+"me", "").Code != 200 {
		root = other
	}
	expect(root, "POST", auth+"logout", "", 200)
	expect(root, "GET", auth+"me", "", 401)
}

func checkSessions(t *testing.T, db *mongo.Database, expect func(loginState, string, string, string, int) *httptest.ResponseRecorder, root loginState) {
	t.Helper()
	ctx := context.Background()
	const path = "/api/auth/me"
	const id = "AaBbCcDdEeFfGgHhIiJjKkLlMmNnOoPp"
	const signed = "admin.sid=s%3A" + id + ".j0yn4kPv64ZKW0wkqVAcVaXN2h%2F5utBCOZ8VvJRy3bM"
	token := strings.Repeat("e", 64)
	sessions := db.Collection("admin_sessions")
	extract := func(expires time.Time, absolute int64, want int) {
		raw := fmt.Sprintf(`{"cookie":{"originalMaxAge":28800000,"expires":"2027-01-01T00:00:00.000Z","secure":true,"httpOnly":true,"path":"/","sameSite":"lax"},"accountId":"%s","authVersion":0,"expiresAt":%d,"csrfToken":"%s"}`, root.id, absolute, token)
		if _, err := sessions.InsertOne(ctx, bson.M{"_id": id, "session": raw, "expires": expires}); err != nil {
			t.Fatal(err)
		}
		expect(loginState{cookie: signed}, "GET", path, "", want)
		if _, err := sessions.DeleteOne(ctx, bson.M{"_id": id}); err != nil {
			t.Fatal(err)
		}
	}
	future := time.Now().Add(time.Hour)
	extract(future, future.UnixMilli(), 200)
	extract(time.Unix(0, 0), future.UnixMilli(), 401)
	extract(future, time.Now().UnixMilli()-1, 401)
}
