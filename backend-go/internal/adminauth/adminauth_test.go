package adminauth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Generated with the Node.js implementation using synthetic test values.
func TestNodeCompatibility(t *testing.T) {
	hash := "scrypt-v1$000102030405060708090a0b0c0d0e0f$398d5cd77fc04a0d797b10c69b4f4612e04d4730c3da319d5f4f285a2765c635f2f52c9f9500b8686fe5765a3f4455d9ac00230a2a2e50372ae1701da124a9c4"
	if !verify("local-password-🇺🇦", hash) || verify("wrong", hash) || verify("a", "scrypt-v1$00$00") {
		t.Fatal("scrypt mismatch")
	}
	if !passwordOK(strings.Repeat("💡", 6)) || passwordOK(strings.Repeat("💡", 65)) {
		t.Fatal("wrong UTF-16 length")
	}
	if normalize("  Test@Example.COM  ") != "test@example.com" || normalize("що") != "" {
		t.Fatal("login normalization")
	}
	a, err := newAccount("ROOT", "Ім’я", "admin", "this-is-a-test-password")
	if err != nil || !verify("this-is-a-test-password", a.Hash) {
		t.Fatal("new password mismatch")
	}
	raw, _ := json.Marshal(a)
	if strings.Contains(string(raw), "sessionVersion") || strings.Contains(string(raw), "scrypt") {
		t.Fatal("account leaked secrets")
	}
	s := Service{secret: []byte("0123456789abcdef0123456789abcdef"), secure: true}
	id := "AaBbCcDdEeFfGgHhIiJjKkLlMmNnOoPp"
	cookie := "admin.sid=s%3A" + id + ".j0yn4kPv64ZKW0wkqVAcVaXN2h%2F5utBCOZ8VvJRy3bM"
	req := httptest.NewRequest("GET", "/api/auth/me", nil)
	req.Header.Set("Cookie", cookie)
	if s.sessionID(req) != id {
		t.Fatal("expected express-session cookie")
	}
	req.Header.Set("Cookie", cookie+"x")
	if s.sessionID(req) != "" {
		t.Fatal("tampered cookie accepted")
	}
	w := httptest.NewRecorder()
	s.setCookie(w, id, time.Now().Add(lifetime))
	value := w.Header().Get("Set-Cookie")
	if !strings.HasPrefix(value, cookie+";") || !strings.Contains(value, "HttpOnly; Secure; SameSite=Lax") {
		t.Fatalf("incorrect cookie attributes: %s", value)
	}
}

func TestGuards(t *testing.T) {
	t.Setenv("CORS_ORIGIN", "https://studio.test")
	s := New(nil, strings.Repeat("a", 32), true)
	mux := http.NewServeMux()
	s.Register(mux)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	for _, tc := range []struct {
		method, path, origin, body string
		status                     int
	}{
		{"GET", "/api/health", "", "", 204}, {"GET", "/api/referrals/r/bot/key", "", "", 204},
		{"GET", "/api/referrals/r/bot/key/other", "", "", 401}, {"POST", "/api/health", "", "", 401},
		{"GET", "/uploads/hello.txt", "", "", 401}, {"GET", "/api/admin-users", "", "", 401},
		{"GET", "/api/bots", "", "", 401}, {"GET", "/api/auth/me", "", "", 401},
		{"POST", "/api/auth/login", "null", "{}", 403}, {"POST", "/api/auth/login", "https://studio.test", `{"login":"` + strings.Repeat("x", 5000) + `"}`, 413},
		{"OPTIONS", "/api/bots", "https://studio.test", "", 200},
	} {
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		r.Header.Set("Origin", tc.origin)
		r.Header.Set("X-Requested-With", "admin-ui")
		w := httptest.NewRecorder()
		s.Middleware(mux).ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Errorf("%s %s: got %d", tc.method, tc.path, w.Code)
		}
	}
}

func TestLoginLimit(t *testing.T) {
	l := newLimiter("loopback")
	r := httptest.NewRequest("POST", "/api/auth/login", nil)
	r.Header.Set("X-Forwarded-For", "192.0.2.3,127.0.0.2")
	r.RemoteAddr = "127.0.0.1:8000"
	if l.client(r) != "192.0.2.3" {
		t.Fatal("trusted proxy")
	}
	r.RemoteAddr = "192.0.2.1:8000"
	if l.client(r) != "192.0.2.1" {
		t.Fatal("untrusted proxy")
	}
	for i := 0; i <= 15; i++ {
		if l.allow(httptest.NewRecorder(), r) != (i < 15) {
			t.Fatalf("attempt %d", i+1)
		}
	}
}
