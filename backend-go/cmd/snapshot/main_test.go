package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/jpeg"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func TestSourceDatabase(t *testing.T) {
	if err := export(t.Context(), "mongodb://localhost/test"); err == nil {
		t.Fatal("unexpected source allowed")
	}
}

func TestSanitization(t *testing.T) {
	id := bson.NewObjectID()
	when := time.Now().Truncate(time.Millisecond)
	value := bson.M{"_id": id, "token": "secret-value", "secret": "secret-value", "when": when,
		"nested": bson.A{bson.M{"encryptedKey": "secret-value", "botToken": "secret-value", "url": "https://example.test/secret-value", "secret-value": "123456789:abcdefghijklmnopqrstuvwxyz"}}}
	raw, err := bson.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	s := &sanitizer{map[string]string{}, strings.NewReplacer("secret-value", "test-3")}
	if _, err = s.document("bots", raw); err == nil {
		t.Fatal("unexpected new bot")
	}
	s.aliases[bson.Raw(raw).Lookup("_id").String()] = "test-3"
	doc, err := s.document("bots", raw)
	if err != nil {
		t.Fatal(err)
	}
	got, err := bson.MarshalExtJSON(doc, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(got, []byte("secret-value")) || bytes.Contains(got, []byte("encryptedKey")) ||
		!bytes.Contains(got, []byte(`"test-3":"test-redacted"`)) || !bytes.Contains(got, []byte("https://example.test/test-3")) ||
		!bytes.Contains(got, []byte(id.Hex())) || !bytes.Contains(got, []byte("$date")) {
		t.Fatal(string(got))
	}
}

func TestExportRecords(t *testing.T) {
	if os.Getenv("SNAPSHOT_DISPOSABLE_MONGO") != "1" {
		t.Skip("requires disposable MongoDB on 127.0.0.1")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	client, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:27017/?directConnection=true"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Disconnect(context.Background())
	db := client.Database("snapshot_test_" + bson.NewObjectID().Hex())
	defer db.Drop(context.Background())
	add := func(name string, doc bson.M) {
		t.Helper()
		if _, err := db.Collection(name).InsertOne(ctx, doc); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"integrationSettings", "admin_sessions", "sessions", "go_scenario_sessions", "bot_dialogs"} {
		add(name, bson.M{"data": "protected-value"})
	}
	add("adminaccounts", bson.M{"isActive": true, "mustChangePassword": false, "passwordHash": "protected-value", "sessionVersion": 99})
	add("studioReferralUrls", bson.M{"url": "https://example.test/path"})
	add("bots", bson.M{"_id": 2, "token": "protected-value-2", "counter": int64(10000000000)})
	add("bots", bson.M{"_id": 1, "token": "protected-value", "link": "https://example.test/protected-value-2"})
	_, err = db.Collection("bots").Indexes().CreateOne(ctx, mongo.IndexModel{Keys: bson.D{{Key: "token", Value: 1}, {Key: "id", Value: -1}}})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err = exportRecords(ctx, db, &out); err != nil {
		t.Fatal(err)
	}
	input, err := gzip.NewReader(&out)
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	lines := bufio.NewScanner(input)
	var stream strings.Builder
	for lines.Scan() {
		var rec bson.M
		if err = bson.UnmarshalExtJSON(lines.Bytes(), true, &rec); err != nil {
			t.Fatal(err)
		}
		stream.WriteString(lines.Text())
	}
	if err = lines.Err(); err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"protected-value", "integrationSettings", "admin_sessions", "bot_dialogs", "passwordHash", "sessionVersion"} {
		if strings.Contains(stream.String(), part) {
			t.Fatalf("unexpected %q", part)
		}
	}
	for _, part := range []string{`"source":"tg_const_main"`, `"studioReferralUrls"`, `"mustChangePassword":true`, `"isActive":false`, `"token":"test-1"`, `"token":"test-2"`, `"link":"https://example.test/test-2"`, `"key":{"token":{"$numberInt":"1"},"id":{"$numberInt":"-1"}}`, `"$numberLong":"10000000000"`, `"complete":true`} {
		if !strings.Contains(stream.String(), part) {
			t.Fatalf("missing %q in %s", part, stream.String())
		}
	}
}

func TestThumbnails(t *testing.T) {
	dir := t.TempDir()
	var out bytes.Buffer
	if err := thumbnails(t.Context(), dir, strings.NewReader(`["../media-1-2.jpg","media-1-2.png","foo.png"]`), &out); err != nil || out.Len() != 0 {
		t.Fatal(err, out.String())
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg unavailable")
	}
	name := "media-123-45.png"
	path := filepath.Join(dir, name)
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = png.Encode(file, image.NewRGBA(image.Rect(0, 0, 640, 320))); err != nil {
		t.Fatal(err)
	}
	if err = file.Close(); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(path, filepath.Join(dir, "media-1-2.png")); err != nil {
		t.Fatal(err)
	}
	if err = thumbnails(t.Context(), dir, strings.NewReader(`["media-1-2.png","media-123-45.png"]`), &out); err != nil {
		t.Fatal(err)
	}
	var row []string
	if err = json.Unmarshal(out.Bytes(), &row); err != nil || len(row) != 2 || row[0] != name {
		t.Fatal(err, out.String())
	}
	config, err := jpeg.DecodeConfig(base64.NewDecoder(base64.StdEncoding, strings.NewReader(row[1])))
	if err != nil || config.Width != 320 || config.Height != 160 {
		t.Fatal(err, config)
	}
}
