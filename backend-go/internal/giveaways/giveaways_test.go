package giveaways

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"brandbot/internal/telegram"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func TestEntryImport(t *testing.T) {
	entries, err := parseCSV("\uFEFFid;project;weight\r\n10;\"Project A, East\";0\n11;North;3\n11;West;6\n-1;Invalid;1\n12;skip;-2")
	if err != nil || len(entries) != 2 || entries[0].Project != "Project A, East" || entries[0].Weight != 0 || entries[1].Weight != 6 || entries[1].Project != "West" {
		t.Fatal(entries, err)
	}
	if _, err := parseCSV("abc\n9007199254740992\n0,skip\n1,skip,NaN"); err == nil {
		t.Fatal("invalid records accepted")
	}
	for _, path := range []string{"uploads/prize_images/../bad.png", "uploads/giveaway_backgrounds/x.png", "/etc/passwd", "uploads/prize_images/x.txt"} {
		if imagePath(path, "prize_images") != "" {
			t.Fatal(path)
		}
	}
	if imagePath("uploads\\prize_images\\image-322.png", "prize_images") == "" {
		t.Fatal("old Windows upload")
	}
}

func TestDraw(t *testing.T) {
	entries, _ := parseCSV("1,x,0\n2,x,1\n3,x,9")
	winners := weighted(entries, 2, func() float64 { return .5 })
	if winners[0].User != 3 || winners[1].User != 2 || entries[0].User != 1 {
		t.Fatal(winners)
	}
	g := giveaway{Participants: entries}
	err := g.apply(doc{"prizes": []doc{{"place": 1, "winner": doc{"userId": "2"}}, {"placeStart": 2, "placeEnd": 3}}})
	if err != nil {
		t.Fatal(err)
	}
	if err = g.fillWinners(); err != nil {
		t.Fatal(err)
	}
	if g.Prizes[0].Winner.User != 2 || g.Prizes[1].Winners[0].User != 1 || g.Prizes[1].Winners[1].User != 3 {
		t.Fatal(g.Prizes)
	}
	g.Participants = g.Participants[:1]
	g.removeUnavailable()
	if g.Prizes[0].Winner != nil || len(g.Prizes[1].Winners) != 1 {
		t.Fatal(g.Prizes)
	}
	if err = g.fillWinners(); err == nil {
		t.Fatal("cannot draw twice from one person")
	}
	if _, err = destinations([]string{"@test", "invalid"}); err == nil {
		t.Fatal("invalid channel")
	}
}

func videoExample() giveaway {
	entries, _ := parseCSV("1,Alpha,1\n2,Тест,2")
	entries[0].First = "Анна"
	entries[1].Username = "runner"
	g := giveaway{Participants: entries, Prizes: []prize{{Start: 1, End: 1, Winner: &entries[1].Person, Name: "Суперприз <&>"}}}
	g.normalize()
	return g
}

func TestFrames(t *testing.T) {
	g := videoExample()
	v, err := newRenderer(t.TempDir(), &g)
	if err != nil {
		t.Fatal(err)
	}
	defer v.close()
	for _, count := range []int{1, 2, 100, maxParticipants} {
		for i := range count {
			if int(slotPosition(i, count, spinFrames))%count != i {
				t.Fatal(i, count)
			}
		}
	}
	v.spin(1, spinFrames)
	if v.frame.RGBAAt(202, 883) != parseColor("#ffd700") {
		t.Fatal("winning row missing")
	}
	v.reveal(v.card(g.Prizes[0], *g.Prizes[0].Winner, 1, image.NewRGBA(image.Rect(0, 0, 8, 8))), 3)
	for _, want := range []string{"РЕЗУЛЬТАТЫ РОЗЫГРЫША", "Суперприз &lt;&amp;&gt;", "(1 место)", "Проект: Тест"} {
		if !strings.Contains(g.message(nil), want) {
			t.Fatalf("missing %q in %s", want, g.message(nil))
		}
	}
}

func TestFFmpeg(t *testing.T) {
	if os.Getenv("GIVEAWAYS_TEST_VIDEO") != "1" {
		t.Skip("requires ffmpeg and ffprobe")
	}
	dir := t.TempDir()
	g := videoExample()
	rel, err := renderVideo(t.Context(), dir, &g)
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("ffprobe", "-loglevel", "error", "-select_streams", "v:0", "-show_entries", "stream=width,height,nb_frames,duration", "-of", "csv=p=0", filepath.Join(dir, rel)).Output()
	if err != nil || strings.TrimSpace(string(out)) != "1080,1920,7.500000,225" {
		t.Fatal(string(out), err)
	}
}

type fakeTelegram struct {
	calls    []string
	captions []string
}

func (f *fakeTelegram) RoundTrip(r *http.Request) (*http.Response, error) {
	defer r.Body.Close()
	var channel, text string
	switch {
	case strings.HasSuffix(r.URL.Path, "/sendVideo"):
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			return nil, err
		}
		channel, text = r.FormValue("chat_id"), r.FormValue("caption")
		if len(r.MultipartForm.File["video"]) != 1 {
			return nil, fmt.Errorf("video missing")
		}
	case strings.HasSuffix(r.URL.Path, "/sendMessage"):
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return nil, err
		}
		channel, text = body["chat_id"], body["text"]
	default:
		return nil, fmt.Errorf("unexpected method")
	}
	f.calls = append(f.calls, channel)
	f.captions = append(f.captions, text)
	response := `{"ok":true,"result":{}}`
	if channel == "@second" && len(f.calls) == 2 {
		response = `{"ok":false,"error_code":400}`
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(response)), Header: http.Header{}}, nil
}

func TestGiveawaysMongoAPI(t *testing.T) {
	if os.Getenv("GIVEAWAYS_DISPOSABLE_MONGO") != "1" {
		t.Skip("requires disposable MongoDB on localhost")
	}
	ctx := context.Background()
	client, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:27017/?directConnection=true"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Disconnect(ctx)
	db := client.Database("giveaway_test_" + bson.NewObjectID().Hex())
	defer db.Drop(ctx)
	if _, err = db.Collection("bots").InsertOne(ctx, doc{"id": "b", "token": "123:offline"}); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Collection("users").InsertMany(ctx, []doc{{"botId": "b", "userId": 1, "firstName": "Іван"}, {"botId": "b", "userId": 4, "firstName": "Роман"}}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	tg := telegram.NewGateway(true, dir)
	fake := &fakeTelegram{}
	tg.HTTP.Transport = fake
	mux := http.NewServeMux()
	s := &service{db: db, uploads: dir, gateway: tg, render: func(_ context.Context, dir string, _ *giveaway) (string, error) {
		return "movie.mp4", os.WriteFile(filepath.Join(dir, "movie.mp4"), []byte("test video"), 0600)
	}}
	s.routes(mux)
	call := func(method, path, body string, status int) string {
		t.Helper()
		var content io.Reader = strings.NewReader(body)
		mime := "application/json"
		if strings.HasPrefix(body, "multipart:") {
			buf := new(bytes.Buffer)
			writer := multipart.NewWriter(buf)
			key := strings.TrimPrefix(body, "multipart:")
			part, err := writer.CreateFormFile(key, "test")
			if err != nil {
				t.Fatal(err)
			}
			if key == "file" {
				io.WriteString(part, "1,A,2\n2,B,4\n3,C,1")
			} else if err = png.Encode(part, image.NewRGBA(image.Rect(0, 0, 10, 10))); err != nil {
				t.Fatal(err)
			}
			writer.Close()
			content, mime = buf, writer.FormDataContentType()
		}
		r := httptest.NewRequest(method, "/api/giveaways/b"+path, content)
		r.Header.Set("Content-Type", mime)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	create := func() string {
		var result struct{ Giveaway giveaway }
		if err := json.Unmarshal([]byte(call("POST", "", "{}", 200)), &result); err != nil {
			t.Fatal(err)
		}
		return "/" + result.Giveaway.ID.Hex()
	}
	path := create()
	call("DELETE", create(), "", 200)
	if strings.Contains(call("GET", "?summary=1", "", 200), "participants") {
		t.Fatal("summary contains participant list")
	}
	call("PUT", path, `{"prizes":[{"place":1,"name":"A","winner":{"userId":1}},{"placeStart":2,"placeEnd":3,"name":"B"}]}`, 200)
	call("POST", path+"/upload", "multipart:file", 200)
	call("POST", path+"/participants/audience", "", 200)
	call("PATCH", path+"/participants/1", `{"weight":1.5}`, 200)
	call("PATCH", path+"/participants/4", `{"remove":true}`, 200)
	call("POST", path+"/upload-background", "multipart:backgroundImage", 200)
	call("POST", path+"/prize/0/upload-image", "multipart:prizeImage", 200)
	call("POST", path+"/random-winners", "{}", 200)
	if !strings.Contains(call("GET", path, "", 200), "Іван") {
		t.Fatal("round-trip dropped profile")
	}
	body := `{"selectedChannels":["@first","@first","@second"],"description":"Поздравляем"}`
	call("POST", path+"/publish", strings.ReplaceAll(body, "Поздравляем", "Вітаємо"), 422)
	tg.Enabled = false
	call("POST", path+"/publish", body, 503)
	tg.Enabled = true
	if reply := call("POST", path+"/publish", body, 200); !strings.Contains(reply, `"failed":1`) {
		t.Fatal(reply)
	}
	if _, err := os.Stat(filepath.Join(dir, "movie.mp4")); !os.IsNotExist(err) {
		t.Fatal("temp video not cleaned")
	}
	call("PUT", path, `{"name":"blocked"}`, 409)
	call("DELETE", path, "", 409)
	s.render = func(context.Context, string, *giveaway) (string, error) { return "", fmt.Errorf("no ffmpeg") }
	if reply := call("POST", path+"/publish", strings.ReplaceAll(body, "Поздравляем", "changed"), 200); !strings.Contains(reply, `"sent":2`) {
		t.Fatal(reply)
	}
	if strings.Contains(fake.captions[0], "Іван") {
		t.Fatal("unfiltered name")
	}
	if strings.Join(fake.calls, ",") != "@first,@second,@second" || fake.captions[0] != fake.captions[2] {
		t.Fatal(fake)
	}
	var result struct{ Giveaway giveaway }
	if err := json.Unmarshal([]byte(call("GET", path, "", 200)), &result); err != nil {
		t.Fatal(err)
	}
	published := result.Giveaway
	if len(published.Results) != 2 || published.Results[0].WithVideo == nil || !*published.Results[0].WithVideo ||
		published.Results[1].WithVideo == nil || *published.Results[1].WithVideo {
		t.Fatal("expected video delivery followed by text-only fallback", published.Results)
	}
	call("POST", path+"/publish", body, 409)
}
