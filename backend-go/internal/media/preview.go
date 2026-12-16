package media

import (
	"container/list"
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

var visual = regexp.MustCompile("(?i)^[a-z0-9][a-z0-9_.-]{0,250}[.](avif|gif|jpe?g|png|webp|mp4|mov|webm|m4v|mkv)$")
var errQueueFull = errors.New("preview queue is full")

type previewer struct {
	enqueue        func(context.Context, string) error
	dir            string
	diskWarning    sync.Once
	render         func(string) ([]byte, error)
	renders        singleflight.Group
	queue, workers chan struct{}
	mu             sync.Mutex
	cache          map[string]*list.Element
	recency        list.List
	used           int
}

type previewEntry struct {
	key  string
	data []byte
}

func newPreviewer(render func(string) ([]byte, error)) *previewer {
	return &previewer{render: render, queue: make(chan struct{}, 128), workers: make(chan struct{}, 2), cache: make(map[string]*list.Element)}
}

func diskPreviewer(dir string) *previewer {
	p := newPreviewer(renderPreview)
	p.dir = filepath.Join(dir, ".previews")
	return p
}

func renderPreview(path string) ([]byte, error) {
	// Multiple viewers share the render, independently of any one request's lifetime.
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-nostdin", "-threads", "1", "-filter_threads", "1", "-protocol_whitelist", "file,pipe", "-i", path,
		"-vf", "scale=w='min(192,iw)':h='min(128,ih)':force_original_aspect_ratio=decrease", "-frames:v", "1", "-an", "-c:v", "libwebp", "-quality", "75", "-f", "webp", "pipe:1").Output()
}

func (p *previewer) cached(key string) []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	if elem := p.cache[key]; elem != nil {
		p.recency.MoveToFront(elem)
		return elem.Value.(previewEntry).data
	}
	return nil
}

// Singleflight guarantees only one insertion per cache miss.
func (p *previewer) remember(key string, data []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cache[key] = p.recency.PushFront(previewEntry{key, data})
	p.used += len(data)
	for p.used > 16<<20 {
		old := p.recency.Remove(p.recency.Back()).(previewEntry)
		delete(p.cache, old.key)
		p.used -= len(old.data)
	}
}

func (p *previewer) get(key, path string) ([]byte, error) {
	data, err, _ := p.renders.Do(key, func() (any, error) {
		if hit := p.cached(key); hit != nil {
			return hit, nil
		}
		if hit := p.readDisk(key); hit != nil {
			p.remember(key, hit)
			return hit, nil
		}
		select {
		case p.queue <- struct{}{}:
			defer func() { <-p.queue }()
		default:
			return nil, errQueueFull
		}
		p.workers <- struct{}{}
		defer func() { <-p.workers }()
		image, err := p.render(path)
		if err != nil || len(image) == 0 || len(image) > maxPreview {
			return nil, errors.New("preview unavailable")
		}
		if err := p.writeDisk(key, path, image); err != nil {
			p.diskWarning.Do(func() { log.Print("cannot persist media previews, using memory cache") })
		}
		p.remember(key, image)
		return image, nil
	})
	if err != nil {
		return nil, err
	}
	return data.([]byte), nil
}

func (s *service) preview(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("file")
	if !visual.MatchString(name) || !Filename(name) {
		http.NotFound(w, r)
		return
	}
	path := filepath.Join(s.dir, name)
	f, err := os.Lstat(path)
	if err != nil || !f.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	key := previewKey(f)
	etag := "\"" + key + "\""
	// The auth middleware runs before this route, including revalidation.
	// Partition the browser cache by session and keep errors non-cacheable.
	setHeaders := func() {
		w.Header().Set("Cache-Control", "private, max-age=300, must-revalidate")
		w.Header().Add("Vary", "Cookie")
		w.Header().Set("ETag", etag)
	}
	if r.Header.Get("If-None-Match") == etag {
		setHeaders()
		w.WriteHeader(http.StatusNotModified)
		return
	}
	data, err := s.previews.get(key, path)
	if errors.Is(err, errQueueFull) {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if err != nil {
		w.WriteHeader(http.StatusUnprocessableEntity)
		return
	}
	setHeaders()
	w.Header().Set("Content-Type", "image/webp")
	_, _ = w.Write(data)
}
