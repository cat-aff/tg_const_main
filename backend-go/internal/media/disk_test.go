package media

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func sampleWebP(t *testing.T) []byte {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString("UklGRiIAAABXRUJQVlA4IBYAAAAwAQCdASoBAAEADsD+JaQAA3AAAAAA")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestDiskCacheRevalidationAndCleanup(t *testing.T) {
	dir := t.TempDir()
	put(t, dir, "photo.png", "source")
	image := sampleWebP(t)
	calls := 0
	reopen := func() *http.ServeMux {
		s := service{dir, diskPreviewer(dir)}
		s.previews.render = func(path string) ([]byte, error) { calls++; return image, nil }
		mux := http.NewServeMux()
		mux.HandleFunc("GET "+previewURL+"{file}", s.preview)
		mux.HandleFunc("DELETE /api/delete-media", s.remove)
		mux.HandleFunc("GET /uploads/{path...}", s.serve)
		return mux
	}
	get := func(etag string, want int) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", previewURL+"photo.png", nil)
		if etag != "" {
			req.Header.Set("If-None-Match", etag)
		}
		return check(t, reopen(), req, want)
	}
	first := get("", 200)
	etag := first.Header().Get("ETag")
	if etag == "" || first.Header().Get("Vary") != "Cookie" || !strings.Contains(first.Header().Get("Cache-Control"), "private, max-age=") {
		t.Fatal(first.Header())
	}
	if !bytes.Equal(get("", 200).Body.Bytes(), image) || calls != 1 {
		t.Fatal("did not reuse preview after restart", calls)
	}
	if get(etag, 304).Body.Len() != 0 || calls != 1 {
		t.Fatal("unexpected render or response body")
	}
	info, _ := os.Stat(filepath.Join(dir, "photo.png"))
	file := previewKey(info) + ".webp"
	check(t, reopen(), httptest.NewRequest("GET", "/uploads/.previews/"+file, nil), 404)
	put(t, filepath.Join(dir, ".previews"), file, "truncated")
	get("", 200)
	if calls != 2 {
		t.Fatal("broken cache not repaired")
	}
	put(t, dir, "photo.png", "updated source")
	next := get(etag, 200)
	if next.Header().Get("ETag") == etag || calls != 3 {
		t.Fatal("stale preview reused")
	}
	current, _ := os.Stat(filepath.Join(dir, "photo.png"))
	check(t, reopen(), httptest.NewRequest("DELETE", "/api/delete-media", strings.NewReader(`{"filename":"photo.png"}`)), 200)
	if _, err := os.Stat(filepath.Join(dir, ".previews", previewKey(current)+".webp")); !os.IsNotExist(err) {
		t.Fatal("cache file left behind")
	}
	if get(etag, 404).Header().Get("ETag") != "" {
		t.Fatal("cached missing original")
	}
}

func TestUploadStartsSharedPreview(t *testing.T) {
	dir := t.TempDir()
	rendered := make(chan string, 2)
	image := sampleWebP(t)
	s := service{dir, diskPreviewer(dir)}
	s.previews.render = func(path string) ([]byte, error) { rendered <- filepath.Base(path); return image, nil }
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/upload-media", s.upload)
	mux.HandleFunc("GET "+previewURL+"{file}", s.preview)
	req := form(t, "image/png", "media")
	if err := req.ParseMultipartForm(1 << 20); err != nil {
		t.Fatal(err)
	}
	req.MultipartForm.File["media"][0].Filename = "example.PNG"
	res := check(t, mux, req, 200)
	var data struct{ File struct{ Filename string } }
	if err := json.Unmarshal(res.Body.Bytes(), &data); err != nil {
		t.Fatal(err)
	}
	select {
	case name := <-rendered:
		if name != data.File.Filename {
			t.Fatal(name)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no preview before first request")
	}
	check(t, mux, httptest.NewRequest("GET", previewURL+data.File.Filename, nil), 200)
	if len(rendered) > 0 {
		t.Fatal("rendered upload twice")
	}
}

func TestUnwritableDiskFallback(t *testing.T) {
	dir := t.TempDir()
	put(t, dir, ".previews", "blocked")
	put(t, dir, "photo.png", "source")
	s := service{dir, diskPreviewer(dir)}
	image := sampleWebP(t)
	s.previews.render = func(string) ([]byte, error) { return image, nil }
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+previewURL+"{file}", s.preview)
	check(t, mux, httptest.NewRequest("GET", previewURL+"photo.png", nil), 200)
}
