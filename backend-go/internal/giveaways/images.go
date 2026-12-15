package giveaways

import (
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
	_ "golang.org/x/image/webp"
)

var imageName = regexp.MustCompile("(?i)^[a-z0-9_-]+[.](png|jpe?g|gif|webp)$")

// Accept both path separators left by earlier Node deployments. Resolve
// existing assets only under their specific public uploads subdirectory.
func imagePath(raw, sub string) string {
	path := strings.TrimPrefix(strings.ReplaceAll(raw, "\\", "/"), "/")
	name, ok := strings.CutPrefix(path, "uploads/"+sub+"/")
	if !ok || !imageName.MatchString(name) {
		return ""
	}
	return filepath.Join(sub, name)
}

func inspect(input io.ReadSeeker) (string, error) {
	cfg, kind, err := image.DecodeConfig(input)
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 24000000/cfg.Height {
		return "", invalid
	}
	if kind != "jpeg" && kind != "png" && kind != "gif" && kind != "webp" {
		return "", invalid
	}
	_, err = input.Seek(0, 0)
	return kind, err
}

func readImage(dir, sub string, value *string) image.Image {
	if value == nil {
		return nil
	}
	name := imagePath(*value, sub)
	if name == "" {
		return nil
	}
	source, err := os.OpenInRoot(dir, name)
	if err != nil {
		return nil
	}
	defer source.Close()
	if _, err := inspect(source); err != nil {
		return nil
	}
	img, _, err := image.Decode(source)
	if err != nil {
		return nil
	}
	return img
}

func (s *service) uploadImage(r *http.Request, g *giveaway) (doc, error) {
	if !g.draft() {
		return nil, missing
	}
	target := &g.Background
	sub, prefix, field := "giveaway_backgrounds", "bg_", "backgroundImage"
	if raw := r.PathValue("prizeIndex"); raw != "" {
		index, err := strconv.Atoi(raw)
		if err != nil || index < 0 {
			return nil, problem{400, "Некорректный номер приза."}
		}
		if index >= len(g.Prizes) {
			return nil, problem{404, fmt.Sprintf("Нет приза с индексом %d. Всего призов: %d", index, len(g.Prizes))}
		}
		target = &g.Prizes[index].Image
		sub, prefix, field = "prize_images", "prize_", "prizeImage"
	}
	file, header, err := r.FormFile(field)
	if err != nil {
		return nil, problem{400, "Изображение не загружено."}
	}
	defer file.Close()
	if header.Size > 10<<20 {
		return nil, problem{400, "Файл слишком большой."}
	}
	kind, err := inspect(file)
	if err != nil {
		return nil, problem{400, "Разрешены только изображения (JPEG, PNG, GIF, WebP)"}
	}
	name := prefix + bson.NewObjectID().Hex() + "." + kind
	root, err := os.OpenRoot(s.uploads)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if err = root.MkdirAll(sub, 0750); err != nil {
		return nil, err
	}
	rel := filepath.Join(sub, name)
	out, err := root.OpenFile(rel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	_, writeErr := io.Copy(out, file)
	closeErr := out.Close()
	if writeErr != nil || closeErr != nil {
		root.Remove(rel)
		return nil, problem{500, "Не удалось загрузить изображение."}
	}
	path := "uploads/" + sub + "/" + name
	previous := *target
	*target = &path
	result, err := s.save(r.Context(), g)
	if err != nil {
		root.Remove(rel)
		return nil, err
	}
	if previous != nil {
		if prior := imagePath(*previous, sub); prior != "" {
			// A previous prize image may still be referenced by another prize.
			count, err := s.db.Collection("giveaways").CountDocuments(r.Context(), doc{"$or": bson.A{doc{"backgroundImage": *previous}, doc{"prizes.prizeImage": *previous}}})
			if err == nil && count == 0 {
				_ = root.Remove(prior)
			}
		}
	}
	result[field] = path
	return result, nil
}
