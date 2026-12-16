package media

import (
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"brandbot/internal/web"
	"brandbot/internal/work"
	"go.mongodb.org/mongo-driver/v2/bson"
)

type service struct {
	dir      string
	previews *previewer
}

func Register(mux *http.ServeMux, dir string) { RegisterWithQueue(mux, dir, nil) }
func RegisterWithQueue(mux *http.ServeMux, dir string, q *work.Queue) {
	p := diskPreviewer(dir)
	if q != nil {
		q.Register("preview", func(ctx context.Context, payload bson.M) (bson.M, error) {
			name := web.String(payload["file"])
			if !Filename(name) || !visual.MatchString(name) {
				return nil, os.ErrInvalid
			}
			path := filepath.Join(dir, name)
			info, err := os.Lstat(path)
			if err != nil || !info.Mode().IsRegular() {
				return nil, os.ErrInvalid
			}
			_, err = p.get(previewKey(info), path)
			return nil, err
		})
		p.enqueue = func(ctx context.Context, name string) error {
			_, err := q.Submit(ctx, "preview", bson.M{"file": name})
			return err
		}
	}
	s := &service{dir, p}
	mux.HandleFunc("POST /api/upload-media", s.upload)
	mux.HandleFunc("DELETE /api/delete-media", s.remove)
	mux.HandleFunc("POST /api/cleanup-unused-media", s.cleanup)
	mux.HandleFunc("GET /api/studio/media/preview/{file}", s.preview)
	mux.HandleFunc("GET /uploads/{path...}", s.serve)
}

var supported = regexp.MustCompile("^(image/(jpeg|png|gif|webp)|video/(mp4|avi|mov|wmv)|audio/(mpeg|wav|ogg|mp3)|application/(pdf|msword|vnd[.]openxmlformats-officedocument[.]wordprocessingml[.]document)|text/plain)$")
var ext = regexp.MustCompile("^[.][a-zA-Z0-9]{1,10}$")

func (s *service) upload(w http.ResponseWriter, r *http.Request) {
	const max = 50 << 20
	r.Body = http.MaxBytesReader(w, r.Body, max+(1<<20))
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		web.Error(w, 400, "Файл не был загружен")
		return
	}
	defer r.MultipartForm.RemoveAll()
	if len(r.MultipartForm.File) != 1 || len(r.MultipartForm.File["media"]) != 1 {
		web.Error(w, 400, "Файл не был загружен")
		return
	}
	src, f, err := r.FormFile("media")
	if err != nil {
		web.Error(w, 400, "Файл не был загружен")
		return
	}
	defer src.Close()
	typ, _, err := mime.ParseMediaType(f.Header.Get("Content-Type"))
	if err != nil || !supported.MatchString(typ) || f.Size > max {
		web.Error(w, 400, "Неподдерживаемый тип или размер файла")
		return
	}
	suffix := filepath.Ext(f.Filename)
	if !ext.MatchString(suffix) {
		suffix = ""
	}
	if err := os.MkdirAll(s.dir, 0750); err != nil {
		web.Error(w, 500, "Не удалось загрузить файл.")
		return
	}
	// The editor also recognizes this legacy filename format.
	name := fmt.Sprintf("media-%d-%d%s", time.Now().UnixMilli(), rand.IntN(1_000_000_001), suffix)
	path := filepath.Join(s.dir, name)
	out, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		web.Error(w, 500, "Не удалось загрузить файл.")
		return
	}
	_, err = io.Copy(out, src)
	closeErr := out.Close()
	if err != nil || closeErr != nil {
		os.Remove(path)
		web.Error(w, 500, "Не удалось загрузить файл.")
		return
	}
	// Start the preview before the editor asks for it. If the editor
	// arrives first it shares the same render via singleflight.
	if visual.MatchString(name) {
		if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
			if s.previews.enqueue == nil || s.previews.enqueue(r.Context(), name) != nil {
				go s.previews.get(previewKey(info), path)
			}
		}
	}
	web.JSON(w, 200, bson.M{"success": true, "file": bson.M{"filename": name, "originalname": f.Filename, "mimetype": typ, "size": f.Size, "path": "/uploads/" + name}})
}

func Filename(name string) bool {
	return filepath.IsLocal(name) && filepath.Base(name) == name && !strings.HasPrefix(name, ".") && !strings.ContainsAny(name, "/\\:\x00")
}

func (s *service) remove(w http.ResponseWriter, r *http.Request) {
	var body struct{ Filename string }
	if web.Decode(r, &body, 4096) != nil || !Filename(body.Filename) {
		web.Error(w, 400, "Имя файла не указано")
		return
	}
	path := filepath.Join(s.dir, body.Filename)
	info, err := os.Lstat(path)
	if err == nil {
		if !info.Mode().IsRegular() {
			web.Error(w, 400, "Ошибка при удалении файла")
			return
		}
		err = s.deleteFile(path, info)
	}
	message := "Файл успешно удален"
	if os.IsNotExist(err) {
		message = "Файл уже удален или не существует"
	} else if err != nil {
		web.Error(w, 500, "Ошибка при удалении файла")
		return
	}
	web.JSON(w, 200, bson.M{"success": true, "message": message})
}

func (s *service) cleanup(w http.ResponseWriter, r *http.Request) {
	var input struct{ UsedFilenames []string }
	if web.Decode(r, &input, 8<<20) != nil || input.UsedFilenames == nil {
		web.Error(w, 400, "Список используемых файлов не указан")
		return
	}
	used := map[string]bool{}
	for _, name := range input.UsedFilenames {
		used[name] = true
	}
	files, err := os.ReadDir(s.dir)
	if os.IsNotExist(err) {
		web.JSON(w, 200, bson.M{"success": true, "deletedCount": 0, "message": "Папка uploads не существует"})
		return
	}
	if err != nil {
		web.Error(w, 500, "Ошибка при очистке неиспользуемых файлов")
		return
	}
	n := 0
	var failures []bson.M
	for _, f := range files {
		if !f.Type().IsRegular() || used[f.Name()] || !Filename(f.Name()) {
			continue
		}
		info, err := f.Info()
		if err == nil {
			err = s.deleteFile(filepath.Join(s.dir, f.Name()), info)
		}
		if err != nil {
			failures = append(failures, bson.M{"file": f.Name(), "error": "delete failed"})
		} else {
			n++
		}
	}
	result := bson.M{"success": true, "deletedCount": n, "message": fmt.Sprintf("Очистка завершена. Удалено файлов: %d", n)}
	if len(failures) > 0 {
		result["errors"] = failures
	}
	web.JSON(w, 200, result)
}

func (s *service) serve(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("path")
	for _, part := range strings.Split(name, "/") {
		if !Filename(part) {
			http.NotFound(w, r)
			return
		}
	}
	f, err := os.OpenInRoot(s.dir, name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	http.ServeContent(w, r, name, info.ModTime(), f)
}
