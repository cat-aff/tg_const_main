package media

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/image/webp"
)

const maxPreview = 256 << 10

// Uploads have unique filenames. File metadata also invalidates the cache
// when an operator replaces an image outside the editor.
func previewKey(info os.FileInfo) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("webp-v1:%s:%d:%d", info.Name(), info.ModTime().UnixNano(), info.Size()))))
}

func (p *previewer) diskFile(key string) string {
	return filepath.Join(p.dir, key+".webp")
}

func (p *previewer) readDisk(key string) []byte {
	if p.dir == "" {
		return nil
	}
	f, err := os.Open(p.diskFile(key))
	if err != nil {
		return nil
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxPreview+1))
	if err != nil || len(data) > maxPreview {
		return nil
	}
	if _, err = webp.DecodeConfig(bytes.NewReader(data)); err != nil {
		return nil
	}
	return data
}

// Publish complete files only. A read-only filesystem must never prevent
// delivery of a successfully rendered thumbnail.
func (p *previewer) writeDisk(key, source string, data []byte) error {
	if p.dir == "" {
		return nil
	}
	if err := os.MkdirAll(p.dir, 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(p.dir, ".render-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	closeErr := tmp.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	dest := p.diskFile(key)
	if err := os.Rename(tmp.Name(), dest); err != nil {
		return err
	}
	// An upload may be deleted while FFmpeg is still running.
	if info, err := os.Lstat(source); os.IsNotExist(err) || (err == nil && previewKey(info) != key) {
		_ = os.Remove(dest)
	}
	return nil
}

func (s *service) deleteFile(path string, info os.FileInfo) error {
	if err := os.Remove(path); err != nil {
		return err
	}
	if s.previews.dir != "" && visual.MatchString(info.Name()) {
		_ = os.Remove(s.previews.diskFile(previewKey(info)))
	}
	return nil
}

// WarmPreviews can run without MongoDB, Telegram or the HTTP server.
func WarmPreviews(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	p := diskPreviewer(dir)
	jobs := make(chan os.FileInfo)
	var group sync.WaitGroup
	var mu sync.Mutex
	ready, failed := 0, 0
	for range cap(p.workers) {
		group.Go(func() {
			for info := range jobs {
				key := previewKey(info)
				_, err := p.get(key, filepath.Join(dir, info.Name()))
				if err == nil {
					_, err = os.Stat(p.diskFile(key))
				}
				mu.Lock()
				if err != nil {
					failed++
				} else {
					ready++
				}
				mu.Unlock()
			}
		})
	}
	for _, entry := range entries {
		if !visual.MatchString(entry.Name()) {
			continue
		}
		info, err := entry.Info()
		if err == nil && info.Mode().IsRegular() {
			jobs <- info
		}
	}
	close(jobs)
	group.Wait()
	fmt.Printf("previews ready=%d failed=%d\n", ready, failed)
	if failed > 0 {
		return fmt.Errorf("%d previews unavailable", failed)
	}
	return nil
}
