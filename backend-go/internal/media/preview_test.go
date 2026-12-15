package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/image/webp"
)

const previewURL = "/api/studio/media/preview/"

func TestPreviewCacheAndErrors(t *testing.T) {
	dir := t.TempDir()
	put(t, dir, "photo.JPG", "first")
	put(t, dir, "notes.txt", "ignore")
	if err := os.Mkdir(filepath.Join(dir, "directory.png"), 0750); err != nil {
		t.Fatal(err)
	}
	var renders int
	p := newPreviewer(func(path string) ([]byte, error) {
		renders++
		return os.ReadFile(path)
	})
	s := service{dir, p}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+previewURL+"{file}", s.preview)
	get := func(name string, code int) string {
		return check(t, mux, httptest.NewRequest("GET", previewURL+name, nil), code).Body.String()
	}
	for _, file := range []string{"notes.txt", ".hidden.png", "missing.png", "directory.png", "a%2fphoto.JPG"} {
		get(file, 404)
	}
	if get("photo.JPG", 200) != "first" || get("photo.JPG", 200) != "first" || renders != 1 {
		t.Fatalf("preview renders: %d", renders)
	}
	put(t, dir, "photo.JPG", "second")
	if get("photo.JPG", 200) != "second" || renders != 2 {
		t.Fatalf("refresh renders: %d", renders)
	}
	put(t, dir, "broken.png", "")
	get("broken.png", 422)
	if err := os.Remove(filepath.Join(dir, "photo.JPG")); err != nil {
		t.Fatal(err)
	}
	get("photo.JPG", 404)
	for len(p.queue) < cap(p.queue) {
		p.queue <- struct{}{}
	}
	get("broken.png", 503)
}

func TestPreviewDedupAndWorkers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var calls atomic.Int32
		p := newPreviewer(func(path string) ([]byte, error) {
			calls.Add(1)
			<-release
			return []byte(path), nil
		})
		for _, name := range []string{"a", "a", "b", "b", "c", "c"} {
			go func() {
				data, err := p.get(name, name)
				if err != nil || string(data) != name {
					t.Errorf("%q: %v %q", name, err, data)
				}
			}()
		}
		synctest.Wait()
		if len(p.queue) != 3 || calls.Load() != 2 {
			t.Errorf("queued %d running %d", len(p.queue), calls.Load())
		}
		close(release)
		synctest.Wait()
		if calls.Load() != 3 || len(p.queue) != 0 {
			t.Errorf("rendered %d remaining %d", calls.Load(), len(p.queue))
		}
	})
}

func TestLeastRecentlyUsed(t *testing.T) {
	block := make([]byte, 256<<10)
	p := newPreviewer(func(path string) ([]byte, error) { return block, nil })
	for i := range 64 {
		if _, err := p.get(fmt.Sprint(i), ""); err != nil {
			t.Fatal(err)
		}
	}
	if p.cached("0") == nil || p.used != 16<<20 {
		t.Fatal("cache should be full")
	}
	if _, err := p.get("new", ""); err != nil {
		t.Fatal(err)
	}
	if p.cached("0") == nil || p.cached("1") != nil || p.used != 16<<20 {
		t.Fatal("expected to evict entry 1")
	}
	p.render = func(path string) ([]byte, error) { return nil, errors.New("cannot decode") }
	if _, err := p.get("bad", ""); err == nil || p.cached("bad") != nil {
		t.Fatal("failed renders must not be cached")
	}
}

func TestFFmpegVideoPreview(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("requires ffmpeg with libx264 and libwebp")
	}
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-nostdin", "-f", "lavfi", "-i", "color=c=red:size=640x360:d=0.1", "-threads", "1", "-c:v", "libx264", filepath.Join(dir, "source.mp4"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate video: %v: %s", err, out)
	}
	mux := http.NewServeMux()
	Register(mux, dir)
	res := check(t, mux, httptest.NewRequest("GET", previewURL+"source.mp4", nil), 200)
	cfg, err := webp.DecodeConfig(bytes.NewReader(res.Body.Bytes()))
	if err != nil || cfg.Width != 192 || cfg.Height != 108 || res.Header().Get("Content-Type") != "image/webp" {
		t.Fatalf("invalid preview: %v %v", cfg, err)
	}
	put(t, dir, "invalid.png", "invalid")
	check(t, mux, httptest.NewRequest("GET", previewURL+"invalid.png", nil), 422)
}
