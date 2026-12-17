package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestSendRateLimit(t *testing.T) {
	g := NewGateway(true, t.TempDir())
	var sent []string
	g.HTTP.Transport = transport(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		var fields struct{ Text string }
		if err := json.NewDecoder(req.Body).Decode(&fields); err != nil {
			t.Fatal(err)
		}
		sent = append(sent, fields.Text)
		status, body := 200, `{"ok":true}`
		if len(sent) == 2 {
			status, body = 429, `{"ok":false,"error_code":429,"parameters":{"retry_after":1}}`
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	plan := PlanResult{Operations: append(textOperations("one", nil), textOperations("two", nil)...)}
	if err := g.Send(t.Context(), "123:stub", 1, plan); err != nil || !reflect.DeepEqual(sent, []string{"one", "two", "two"}) {
		t.Fatal(sent, err)
	}
}

func TestSendMediaFailure(t *testing.T) {
	for _, code := range []int{400, 403, 502} {
		g := NewGateway(true, t.TempDir())
		if err := os.WriteFile(filepath.Join(g.Uploads, "a.png"), []byte("png"), 0600); err != nil {
			t.Fatal(err)
		}
		var sent []string
		g.HTTP.Transport = transport(func(r *http.Request) (*http.Response, error) {
			defer r.Body.Close()
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				t.Fatal(err)
			}
			sent = append(sent, filepath.Base(r.URL.Path))
			status, body := 200, `{"ok":true}`
			if len(sent) == 1 {
				status, body = code, `{"ok":false}`
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		plan := Plan(PlanRequest{HTML: "intro", Files: []File{{Filename: "a.png", Mimetype: "image/png"}}})
		err := g.Send(t.Context(), "123:stub", 1, plan)
		if code == 400 {
			if err != nil || !reflect.DeepEqual(sent, []string{"sendPhoto", "sendMessage"}) {
				t.Fatal(sent, err)
			}
		} else if Status(err) != code || len(sent) != 1 {
			t.Fatal(sent, err)
		}
	}
}

func TestSendDisabled(t *testing.T) {
	g := NewGateway(false, t.TempDir())
	g.HTTP.Transport = transport(func(*http.Request) (*http.Response, error) { t.Fatal("unexpected network call"); return nil, nil })
	if err := g.Call(context.Background(), "123:stub", "getMe", nil, nil); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
	g.Enabled = true
	if err := g.Call(context.Background(), "test-1", "getMe", nil, nil); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
}

func TestAttachmentReuse(t *testing.T) {
	for _, kind := range []string{"video", "photo", "animation"} {
		t.Run(kind, func(t *testing.T) {
			g := NewGateway(true, t.TempDir())
			calls := 0
			g.HTTP.Transport = transport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				calls++
				if !strings.HasSuffix(r.URL.Path, "/send"+strings.ToUpper(kind[:1])+kind[1:]) {
					t.Fatal(r.URL.Path)
				}
				if calls == 1 {
					f, _, err := r.FormFile(kind)
					if err != nil {
						t.Fatal(err)
					}
					defer f.Close()
					data, _ := io.ReadAll(f)
					if string(data) != "asset" || r.FormValue("caption") != "promo" {
						t.Fatal("bad multipart")
					}
				} else {
					var fields map[string]any
					if json.NewDecoder(r.Body).Decode(&fields) != nil || fields[kind] != "handle" {
						t.Fatal(fields)
					}
				}
				result := `{"ok":true,"result":{"photo":[{"file_id":"small"},{"file_id":"handle"}],"animation":{"file_id":"handle"},"video":{"file_id":"handle"}}}`
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(result))}, nil
			})
			a := &Attachment{Name: "asset", Data: []byte("asset")}
			for _, chat := range []int64{1, 2} {
				if err := g.Send(t.Context(), "123:stub", chat, PlanAttachment(PlanRequest{HTML: "promo"}, kind, a)); err != nil {
					t.Fatal(err)
				}
			}
			if calls != 2 {
				t.Fatal(calls)
			}
		})
	}
}
