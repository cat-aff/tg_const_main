package media

import (
	"bytes"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func check(t *testing.T, h http.Handler, req *http.Request, code int) *httptest.ResponseRecorder {
	t.Helper()
	res := httptest.NewRecorder()
	h.ServeHTTP(res, req)
	if res.Code != code {
		t.Fatalf("%s %s: got %d want %d: %s", req.Method, req.URL, res.Code, code, res.Body)
	}
	return res
}

func form(t *testing.T, typ string, keys ...string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for _, key := range keys {
		head := textproto.MIMEHeader{}
		head.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"; filename="привіт.txt"`, key))
		head.Set("Content-Type", typ)
		part, err := writer.CreatePart(head)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write([]byte("sample")); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/api/upload-media", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	return req
}

func TestUploadAndRemove(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "uploads")
	mux := http.NewServeMux()
	Register(mux, dir)
	check(t, mux, httptest.NewRequest("POST", "/api/upload-media", nil), 400)
	check(t, mux, form(t, "image/png", "other"), 400)
	check(t, mux, form(t, "image/png", "media", "media"), 400)
	check(t, mux, form(t, "image/png", "media", "other"), 400)
	check(t, mux, form(t, "image/svg+xml", "media"), 400)
	res := check(t, mux, form(t, "text/plain; charset=utf-8", "media"), 200)
	var data struct {
		Success bool
		File    struct {
			Filename, Originalname, Mimetype, Path string
			Size                                   int
		}
	}
	if err := json.Unmarshal(res.Body.Bytes(), &data); err != nil {
		t.Fatal(err)
	}
	f := data.File
	if !data.Success || !regexp.MustCompile(`^media-[0-9]{13}-[0-9]+\.txt$`).MatchString(f.Filename) || f.Originalname != "привіт.txt" || f.Mimetype != "text/plain" || f.Size != 6 || f.Path != "/uploads/"+f.Filename {
		t.Fatal(data)
	}
	res = check(t, mux, httptest.NewRequest("GET", f.Path, nil), 200)
	if res.Body.String() != "sample" || res.Header().Get("X-Content-Type-Options") != "nosniff" || res.Header().Get("Content-Security-Policy") == "" {
		t.Fatal(res)
	}
	req := httptest.NewRequest("GET", f.Path, nil)
	req.Header.Set("Range", "bytes=1-3")
	if res = check(t, mux, req, 206); res.Body.String() != "amp" {
		t.Fatal(res)
	}
	for _, message := range []string{"Файл успешно удален", "Файл уже удален или не существует"} {
		req = httptest.NewRequest("DELETE", "/api/delete-media", strings.NewReader(fmt.Sprintf(`{"filename":%q}`, f.Filename)))
		if res = check(t, mux, req, 200); !strings.Contains(res.Body.String(), message) {
			t.Fatal(res)
		}
	}
	check(t, mux, httptest.NewRequest("GET", f.Path, nil), 404)
}

func put(t *testing.T, dir, name, data string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestCleanupAndBoundaries(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "uploads")
	mux := http.NewServeMux()
	Register(mux, dir)
	cleanup := func(input string, code int) string {
		return check(t, mux, httptest.NewRequest("POST", "/api/cleanup-unused-media", strings.NewReader(input)), code).Body.String()
	}
	if res := cleanup(`{"usedFilenames":[]}`, 200); !strings.Contains(res, `"deletedCount":0`) {
		t.Fatal(res)
	}
	if err := os.MkdirAll(filepath.Join(dir, "generated"), 0750); err != nil {
		t.Fatal(err)
	}
	put(t, dir, "used.jpg", "keep")
	put(t, dir, "expired.mp4", "remove")
	put(t, dir, ".private", "keep")
	put(t, root, "outside.png", "keep")
	put(t, filepath.Join(dir, "generated"), "video.mp4", "keep")
	if err := os.Symlink(filepath.Join(root, "outside.png"), filepath.Join(dir, "link.png")); err != nil && !os.IsPermission(err) {
		t.Fatal(err)
	}
	for _, name := range []string{"", "..", "../outside.png", `..\outside.png`, ".private", "/outside.png", "C:outside", "generated"} {
		req := httptest.NewRequest("DELETE", "/api/delete-media", strings.NewReader(fmt.Sprintf(`{"filename":%q}`, name)))
		check(t, mux, req, 400)
	}
	for _, url := range []string{"/uploads/", "/uploads/.private", "/uploads/%2e%2e/outside.png", "/uploads/generated", "/uploads/link.png", "/api/studio/media/preview/link.png"} {
		check(t, mux, httptest.NewRequest("GET", url, nil), 404)
	}
	cleanup(`{}`, 400)
	cleanup(`{"usedFilenames":null}`, 400)
	if res := cleanup(`{"usedFilenames":["used.jpg"]}`, 200); !strings.Contains(res, `"deletedCount":1`) {
		t.Fatal(res)
	}
	check(t, mux, httptest.NewRequest("GET", "/uploads/expired.mp4", nil), 404)
	check(t, mux, httptest.NewRequest("GET", "/uploads/used.jpg", nil), 200)
	check(t, mux, httptest.NewRequest("GET", "/uploads/generated/video.mp4", nil), 200)
	for _, path := range []string{filepath.Join(dir, ".private"), filepath.Join(root, "outside.png")} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
}
