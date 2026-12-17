package telegram

import (
	"brandbot/internal/providerhttp"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"brandbot/internal/media"
)

type Gateway struct {
	Enabled bool
	Uploads string
	HTTP    *http.Client
}
type Failure struct {
	Code       int
	RetryAfter int
}

func (f *Failure) Error() string { return fmt.Sprintf("Telegram status %d", f.Code) }
func Status(err error) int {
	var f *Failure
	if errors.As(err, &f) {
		return f.Code
	}
	return 0
}
func NewGateway(enabled bool, dir string) *Gateway {
	return &Gateway{Enabled: enabled, Uploads: dir, HTTP: providerhttp.New(55 * time.Second)}
}
func (g *Gateway) Call(ctx context.Context, token, method string, fields map[string]any, result any) error {
	data, err := json.Marshal(fields)
	if err != nil {
		return ErrUnavailable
	}
	return g.request(ctx, token, method, "application/json", bytes.NewReader(data), result)
}
func (g *Gateway) request(ctx context.Context, token, method, contentType string, body io.Reader, result any) error {
	if !g.Enabled || !validToken.MatchString(token) {
		return ErrUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, "POST", "https://api.telegram.org/bot"+token+"/"+method, body)
	if err != nil {
		return ErrUnavailable
	}
	req.Header.Set("Content-Type", contentType)
	res, err := g.HTTP.Do(req)
	if err != nil {
		return ErrUnavailable
	}
	defer res.Body.Close()
	var reply struct {
		OK         bool
		Result     json.RawMessage
		Code       int `json:"error_code"`
		Parameters struct {
			Retry int `json:"retry_after"`
		}
	}
	if json.NewDecoder(io.LimitReader(res.Body, 16<<20)).Decode(&reply) != nil {
		return ErrUnavailable
	}
	if !reply.OK || res.StatusCode != 200 {
		if reply.Code == 0 {
			reply.Code = res.StatusCode
		}
		return &Failure{reply.Code, reply.Parameters.Retry}
	}
	if result != nil && json.Unmarshal(reply.Result, result) != nil {
		return ErrUnavailable
	}
	return nil
}

// Stream attachments using Telegram attach:// references without buffering albums.
func (g *Gateway) Upload(ctx context.Context, token, method string, fields map[string]any, files map[string]string) error {
	reader, writer := io.Pipe()
	defer reader.Close()
	form := multipart.NewWriter(writer)
	go func() {
		err := g.writeForm(form, fields, files)
		if err == nil {
			err = form.Close()
		}
		writer.CloseWithError(err)
	}()
	return g.request(ctx, token, method, form.FormDataContentType(), reader, nil)
}
func (g *Gateway) writeForm(form *multipart.Writer, fields map[string]any, files map[string]string) error {
	for k, v := range fields {
		s, ok := v.(string)
		if !ok {
			b, err := json.Marshal(v)
			if err != nil {
				return err
			}
			s = string(b)
		}
		if err := form.WriteField(k, s); err != nil {
			return err
		}
	}
	for k, name := range files {
		if !filepath.IsLocal(name) || strings.ContainsAny(name, "\r\n") {
			return ErrUnavailable
		}
		in, err := os.OpenInRoot(g.Uploads, name)
		if err != nil {
			return err
		}
		part, err := form.CreateFormFile(k, filepath.Base(name))
		if err == nil {
			_, err = io.Copy(part, in)
		}
		in.Close()
		if err != nil {
			return err
		}
	}
	return nil
}
func (g *Gateway) Available(files []File) []File {
	result := make([]File, 0, len(files))
	for _, f := range files {
		if !media.Filename(f.Filename) {
			continue
		}
		stat, err := os.Lstat(filepath.Join(g.Uploads, f.Filename))
		if err == nil && stat.Mode().IsRegular() {
			result = append(result, f)
		}
	}
	return result
}
func (g *Gateway) Send(ctx context.Context, token string, chat int64, plan PlanResult) error {
	for _, op := range plan.Operations {
		err := g.operation(ctx, token, chat, op)
		if err == nil {
			continue
		}
		if Status(err) != 400 || len(op.Media) == 0 {
			return err
		}
		for _, fallback := range plan.Fallback {
			if err = g.operation(ctx, token, chat, fallback); err != nil {
				return err
			}
		}
		break
	}
	return nil
}

// Retry only a rejected operation. Replaying a whole plan here would
// duplicate earlier messages when a later attachment hits a rate limit.
func (g *Gateway) operation(ctx context.Context, token string, chat int64, op Operation) error {
	err := g.sendOnce(ctx, token, chat, op)
	var failure *Failure
	if !errors.As(err, &failure) || failure.Code != http.StatusTooManyRequests || failure.RetryAfter <= 0 {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Duration(failure.RetryAfter) * time.Second):
		return g.sendOnce(ctx, token, chat, op)
	}
}

func (g *Gateway) sendOnce(ctx context.Context, token string, chat int64, op Operation) error {
	timeout := time.Duration(op.TimeoutMS) * time.Millisecond
	if len(op.Media) == 1 && op.Media[0].upload != nil {
		timeout = 50 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	fields := map[string]any{"chat_id": chat}
	if op.Options.ParseMode != "" {
		fields["parse_mode"] = op.Options.ParseMode
	}
	if op.Options.ReplyMarkup != nil {
		fields["reply_markup"] = op.Options.ReplyMarkup
	}
	if op.Method == "reply" {
		fields["text"] = op.Text
		return g.Call(ctx, token, "sendMessage", fields, nil)
	}
	if op.Options.Caption != "" {
		fields["caption"] = op.Options.Caption
	}
	files := map[string]string{}
	if len(op.Media) == 1 {
		item := op.Media[0]
		if item.upload != nil {
			return g.sendAttachment(ctx, token, "send"+strings.TrimPrefix(op.Method, "replyWith"), fields, item)
		}
		if item.fileID != "" {
			fields[item.Type] = item.fileID
			return g.Call(ctx, token, "send"+strings.TrimPrefix(op.Method, "replyWith"), fields, nil)
		}
		files[item.Type] = item.Filename
		return g.Upload(ctx, token, "send"+strings.TrimPrefix(op.Method, "replyWith"), fields, files)
	}
	group := []map[string]string{}
	for i, item := range op.Media {
		key := "file" + strconv.Itoa(i)
		files[key] = item.Filename
		group = append(group, map[string]string{"type": item.Type, "media": "attach://" + key})
	}
	fields["media"] = group
	return g.Upload(ctx, token, "sendMediaGroup", fields, files)
}

func (g *Gateway) sendAttachment(ctx context.Context, token, method string, fields map[string]any, item Media) error {
	a := item.upload
	if item.Type == "video" {
		fields["supports_streaming"] = true
	}
	if id := a.id.Load(); id != nil {
		fields[item.Type] = *id
		err := g.Call(ctx, token, method, fields, nil)
		if Status(err) != 400 {
			return err
		}
		// Only a definitive rejection permits retrying with the original bytes.
		a.id.CompareAndSwap(id, nil)
		delete(fields, item.Type)
	}
	var envelope bytes.Buffer
	form := multipart.NewWriter(&envelope)
	if err := g.writeForm(form, fields, nil); err != nil {
		return err
	}
	if _, err := form.CreateFormFile(item.Type, a.Name); err != nil {
		return err
	}
	split := envelope.Len()
	if err := form.Close(); err != nil {
		return err
	}
	body := io.MultiReader(bytes.NewReader(envelope.Bytes()[:split]), bytes.NewReader(a.Data), bytes.NewReader(envelope.Bytes()[split:]))
	type file struct {
		ID string `json:"file_id"`
	}
	var message struct {
		Photo            []file
		Video, Animation file
	}
	if err := g.request(ctx, token, method, form.FormDataContentType(), body, &message); err != nil {
		return err
	}
	var id string
	switch item.Type {
	case "video":
		id = message.Video.ID
	case "animation":
		id = message.Animation.ID
	case "photo":
		if n := len(message.Photo); n > 0 {
			id = message.Photo[n-1].ID
		}
	}
	if telegramHandle.MatchString(id) {
		a.id.Store(&id)
	}
	return nil
}
