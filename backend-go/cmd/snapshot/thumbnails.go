package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"time"
)

// Keep in sync with demo/server/flow-thumbnails.js.
var mediaFilename = regexp.MustCompile("(?i)^media-[0-9]+-[0-9]+[.](?:png|jpe?g|gif|webp|bmp)$")

func thumbnails(ctx context.Context, dir string, input io.Reader, output io.Writer) error {
	var filenames []string
	if err := json.NewDecoder(input).Decode(&filenames); err != nil {
		return err
	}
	encoder := json.NewEncoder(output)
	for _, filename := range filenames {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !mediaFilename.MatchString(filename) {
			continue
		}
		path := filepath.Join(dir, filename)
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		limited, cancel := context.WithTimeout(ctx, 15*time.Second)
		image, err := exec.CommandContext(limited, "ffmpeg", "-nostdin", "-v", "error", "-threads", "1", "-filter_threads", "1",
			"-protocol_whitelist", "file,pipe", "-f", "image2", "-pattern_type", "none", "-i", path,
			"-vf", "scale=320:224:force_original_aspect_ratio=decrease", "-frames:v", "1", "-threads", "1",
			"-q:v", "4", "-f", "image2pipe", "-vcodec", "mjpeg", "pipe:1").Output()
		cancel()
		if errors.Is(err, exec.ErrNotFound) {
			return err
		}
		if err != nil || len(image) < 2 || image[0] != 0xff || image[1] != 0xd8 || len(image) > 256<<10 {
			continue
		}
		// []byte is encoded as standard base64 by encoding/json.
		if err = encoder.Encode([2]any{filename, image}); err != nil {
			return err
		}
	}
	return ctx.Err()
}
