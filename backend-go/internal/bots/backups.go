package bots

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"time"

	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

var related = map[string]string{"users": "users", "quizStats": "quizstats", "loyalties": "loyalties", "promoCodes": "promocodes", "loyaltyPromoCodes": "loyaltypromocodes"}
var safeID = regexp.MustCompile("^[a-zA-Z0-9_-]{10,80}$")

func (s *service) snapshot(ctx context.Context, b bson.M) (bson.M, error) {
	out := bson.M{"bot": b}
	for k, coll := range related {
		if k == "loyaltyPromoCodes" {
			continue
		}
		cur, err := s.db.Collection(coll).Find(ctx, bson.M{"botId": b["id"]})
		if err != nil {
			return nil, err
		}
		rows := []bson.M{}
		if err = cur.All(ctx, &rows); err != nil {
			return nil, err
		}
		out[k] = rows
	}
	return out, nil
}

func (s *service) full(w http.ResponseWriter, r *http.Request) {
	b := s.find(w, r)
	if b == nil {
		return
	}
	data, err := s.snapshot(r.Context(), b)
	if !failed(w, err) {
		web.JSON(w, 200, data)
	}
}

// Preserve the Node backup shape while streaming users and rewards from Mongo.
// Large bots must not require building and encoding the entire database in RAM.
func (s *service) writeBackup(ctx context.Context, dst io.Writer, bot bson.M) error {
	buf := bufio.NewWriterSize(dst, 64<<10)
	encoder := json.NewEncoder(buf)
	buf.WriteString(`{"bot":`)
	if err := encoder.Encode(bot); err != nil {
		return err
	}
	for key, name := range related {
		fmt.Fprintf(buf, `,%q:[`, key)
		if err := s.writeRows(ctx, buf, encoder, name, bot["id"]); err != nil {
			return err
		}
		buf.WriteByte(']')
	}
	buf.WriteByte('}')
	return buf.Flush()
}

func (s *service) writeRows(ctx context.Context, buf *bufio.Writer, encoder *json.Encoder, name string, id any) error {
	cur, err := s.db.Collection(name).Find(ctx, bson.M{"botId": id})
	if err != nil {
		return err
	}
	defer cur.Close(ctx)
	first := true
	for cur.Next(ctx) {
		var row bson.M
		if err := cur.Decode(&row); err != nil {
			return err
		}
		if !first {
			buf.WriteByte(',')
		}
		first = false
		if err := encoder.Encode(row); err != nil {
			return err
		}
	}
	return cur.Err()
}

func (s *service) backup(ctx context.Context, bot bson.M) error {
	if err := os.MkdirAll(s.backups, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(s.backups, ".pending-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = s.writeBackup(ctx, f, bot)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	name := "backup_" + web.String(bot["id"]) + "_" + strconv.FormatInt(time.Now().UnixMilli(), 10) + ".json"
	return os.Rename(f.Name(), filepath.Join(s.backups, name))
}

func (s *service) remove(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !safeID.MatchString(id) {
		web.Error(w, 400, "Некорректный ID бота.")
		return
	}
	b := s.find(w, r)
	if b == nil {
		return
	}
	ctx := r.Context()
	_, err := s.bots.UpdateOne(ctx, bson.M{"_id": b["_id"]}, bson.M{"$set": bson.M{"isActive": false}})
	if failed(w, err) {
		return
	}
	s.runtime.Stop(id)
	b["isActive"] = false
	if failed(w, s.backup(ctx, b)) {
		return
	}
	// Keep the parent document until every scoped delete has succeeded.
	for _, name := range related {
		if _, err = s.db.Collection(name).DeleteMany(ctx, bson.M{"botId": id}); failed(w, err) {
			return
		}
	}
	_, err = s.bots.DeleteOne(ctx, bson.M{"_id": b["_id"], "id": id})
	if !failed(w, err) {
		web.JSON(w, 200, bson.M{"success": true})
	}
}

func (s *service) restore(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	list := func() ([]bson.M, error) {
		cur, err := s.bots.Find(ctx, bson.M{}, options.Find().SetProjection(bson.M{"id": 1, "name": 1, "isActive": 1, "_id": 0}))
		if err != nil {
			return nil, err
		}
		rows := []bson.M{}
		err = cur.All(ctx, &rows)
		return rows, err
	}
	rows, err := list()
	if failed(w, err) {
		return
	}
	if len(rows) > 0 {
		web.JSON(w, 200, bson.M{"success": true, "message": fmt.Sprintf("Восстановление не требуется, найдено %d ботов", len(rows)), "bots": rows})
		return
	}
	if _, err := os.Stat(s.backups); os.IsNotExist(err) {
		web.Error(w, 404, "Папка backups не найдена")
		return
	}
	files, err := filepath.Glob(filepath.Join(s.backups, "backup_*.json"))
	if err != nil || len(files) == 0 {
		web.Error(w, 404, "Резервные копии не найдены")
		return
	}
	slices.Reverse(files)
	restored := 0
	for _, path := range files[:min(10, len(files))] {
		b, err := readBot(path)
		if err != nil {
			continue
		}
		res, err := s.bots.UpdateOne(ctx, bson.M{"id": b["id"]}, bson.M{"$setOnInsert": b}, options.UpdateOne().SetUpsert(true))
		if mongo.IsDuplicateKeyError(err) {
			continue
		}
		if failed(w, err) {
			return
		}
		restored += int(res.UpsertedCount)
	}
	rows, err = list()
	if failed(w, err) {
		return
	}
	web.JSON(w, 200, bson.M{"success": true, "message": "Восстановлено " + strconv.Itoa(restored) + " ботов", "restoredCount": restored, "totalBots": len(rows), "bots": rows})
}

func readBot(path string) (bson.M, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("invalid backup file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := readConfiguration(f)
	if err != nil {
		return nil, err
	}
	id, ok := b["id"].(string)
	if !ok || !safeID.MatchString(id) {
		return nil, errors.New("invalid ID")
	}
	if value, ok := b["_id"]; ok {
		objectID, err := bson.ObjectIDFromHex(web.String(value))
		if err != nil {
			return nil, err
		}
		b["_id"] = objectID
	}
	for _, key := range []string{"createdAt", "updatedAt"} {
		if v, err := time.Parse(time.RFC3339Nano, web.String(b[key])); err == nil {
			b[key] = v
		} else {
			delete(b, key)
		}
	}
	if b["createdAt"] == nil {
		b["createdAt"] = time.Now().UTC()
	}
	return b, nil
}

// Node restores the bot configuration only. Validate the rest of the file
// one row at a time so a truncated backup cannot result in a partial restore.
func readConfiguration(src io.Reader) (bson.M, error) {
	dec := json.NewDecoder(src)
	invalid := errors.New("invalid bot backup")
	if start, err := dec.Token(); err != nil || start != json.Delim('{') {
		return nil, invalid
	}
	var bot bson.M
	var discard json.RawMessage
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if key == "bot" {
			if err := dec.Decode(&bot); err != nil {
				return nil, err
			}
			continue
		}
		if start, err := dec.Token(); err != nil || start != json.Delim('[') {
			return nil, invalid
		}
		for dec.More() {
			if err := dec.Decode(&discard); err != nil {
				return nil, err
			}
		}
		if end, err := dec.Token(); err != nil || end != json.Delim(']') {
			return nil, invalid
		}
	}
	if end, err := dec.Token(); err != nil || end != json.Delim('}') {
		return nil, invalid
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, invalid
	}
	return bot, nil
}
