package crm

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"brandbot/internal/adminauth"
	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestApprovalSession(t *testing.T) {
	t.Setenv("CORS_ORIGIN", "https://admin.test")
	f := setup(t)
	ctx := t.Context()
	if _, err := f.db.Collection("adminaccounts").DeleteOne(ctx, doc{"_id": bson.NilObjectID}); err != nil {
		t.Fatal(err)
	}
	auth := adminauth.New(f.db, strings.Repeat("z", 32), true)
	if err := auth.EnsureIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	if err := adminauth.Bootstrap(ctx, f.db, "reviewer", "Reviewer", "OnlyForLocalTests123"); err != nil {
		t.Fatal(err)
	}
	auth.Register(f.mux)
	handler := auth.Middleware(f.mux)
	cookie, csrf := "", ""
	const path = "/api/studio/crm/a"
	call := func(method, endpoint, body string, status int) doc {
		t.Helper()
		r := httptest.NewRequest(method, endpoint, strings.NewReader(body))
		r.Header.Set("X-Requested-With", "admin-ui")
		r.Header.Set("Origin", "https://admin.test")
		r.Header.Set("X-CSRF-Token", csrf)
		r.Header.Set("Cookie", cookie)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s got %d want %d", method, endpoint, w.Code, status)
		}
		var response doc
		if json.Unmarshal(w.Body.Bytes(), &response) != nil {
			t.Fatal("invalid API response")
		}
		if endpoint == "/api/auth/login" {
			cookie = strings.Split(w.Header().Get("Set-Cookie"), ";")[0]
		}
		return response
	}
	call("POST", path+"/preview", "{}", 401)
	session := call("POST", "/api/auth/login", `{"login":"reviewer","password":"OnlyForLocalTests123"}`, 200)
	call("POST", path+"/preview", "{}", 403)
	csrf = web.String(session["csrfToken"])
	result := call("POST", path+"/preview", `{"segment":"user","value":"101","text":"Добрый день"}`, 200)
	id := web.String(result["id"])
	if id == "" || web.Int(result["total"]) != 1 {
		t.Fatal("missing preview")
	}
	confirm := path + "/campaigns/" + id + "/confirm"
	call("POST", confirm, `{"confirmed":false,"total":1}`, 400)
	f.tg.Enabled = false
	call("POST", confirm, `{"confirmed":true,"total":1}`, 503)
	f.tg.Enabled = true
	call("POST", confirm, `{"confirmed":true,"total":1}`, 200)
	f.dispatch(t)
	history := call("GET", path+"/campaigns", "", 200)
	row := web.Map(web.List(history["campaigns"])[0])
	if f.sent.Load() != 1 || web.Int(row["sent"]) != 1 || row["targets"] != nil || row["fingerprint"] != nil {
		t.Fatal("incorrect history")
	}
}
