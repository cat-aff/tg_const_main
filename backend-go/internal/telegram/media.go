package telegram

import (
	"regexp"
	"strings"
	"sync/atomic"

	"brandbot/internal/keyboard"
)

// File contains only upload names already resolved by the local sender.
// The planner never accepts or opens a filesystem path.
type File struct {
	Filename string `json:"filename"`
	Mimetype string `json:"mimetype"`
}

type PlanRequest struct {
	keyboard.Result
	HTML        string `json:"html"`
	Files       []File `json:"files"`
	RemoveReply bool   `json:"removeReply"`
}

type Media struct {
	fileID   string
	upload   *Attachment
	Filename string `json:"filename"`
	Type     string `json:"type"`
}

type SendOptions struct {
	ParseMode   string           `json:"parse_mode,omitempty"`
	Caption     string           `json:"caption,omitempty"`
	ReplyMarkup keyboard.Payload `json:"reply_markup,omitempty"`
}

type Operation struct {
	Method    string      `json:"method"`
	TimeoutMS int         `json:"timeoutMs"`
	Text      string      `json:"text,omitempty"`
	Media     []Media     `json:"media,omitempty"`
	Options   SendOptions `json:"options"`
}

type PlanResult struct {
	Operations []Operation `json:"operations"`
	Fallback   []Operation `json:"fallback,omitempty"`
}

// Plan returns ordered Telegraf calls. On Telegram error 400 from a media call,
// stop processing Operations and send Fallback once. Propagate other errors.
func Plan(request PlanRequest) PlanResult {
	return plan(request, availableMedia(request.Files))
}

// PlanFileID keeps Telegram handles separate from local upload filenames.
func PlanFileID(request PlanRequest, kind, id string) PlanResult {
	if (kind != "photo" && kind != "video" && kind != "animation") || !telegramHandle.MatchString(id) {
		return Plan(request)
	}
	return plan(request, []Media{{Type: kind, fileID: id}})
}

// Attachment belongs to one bot client. Never share Telegram handles across bots.
type Attachment struct {
	Name string
	Data []byte
	id   atomic.Pointer[string]
}

func PlanAttachment(request PlanRequest, kind string, upload *Attachment) PlanResult {
	return plan(request, []Media{{Type: kind, upload: upload}})
}

var telegramHandle = regexp.MustCompile("^[a-zA-Z0-9_-]{1,512}$")

func plan(request PlanRequest, media []Media) PlanResult {
	reply, inline, force := request.markups()
	primary := inline
	if primary == nil {
		primary = force
	}
	if primary == nil {
		primary = reply
	}

	var result PlanResult
	if reply != nil && (inline != nil || force != nil) {
		result.Operations = textOperations("", reply)
	}

	captioned := len(media) == 1 && captionFits(request.HTML)
	if captioned {
		options := SendOptions{ParseMode: "HTML", Caption: request.HTML, ReplyMarkup: primary}
		result.Operations = append(result.Operations, mediaOperation(media, options))
	} else {
		for left := media; len(left) > 0; {
			n := 1
			for n < len(left) && n < 10 && left[0].group() == left[n].group() {
				n++
			}
			result.Operations = append(result.Operations, mediaOperation(left[:n:n], SendOptions{}))
			left = left[n:]
		}
	}

	// Fallback contains text only. In particular, never repeat the preliminary
	// reply keyboard or successfully delivered media from an earlier batch.
	body := textOperations(request.HTML, primary)
	var tail []Operation
	if force != nil && inline != nil {
		tail = textOperations("", force)
	}
	if len(media) > 0 {
		result.Fallback = append(body, tail...)
	}
	if !captioned && (request.HTML != "" || primary != nil || len(media) == 0) {
		result.Operations = append(result.Operations, body...)
	}
	result.Operations = append(result.Operations, tail...)
	return result
}

func (r PlanRequest) markups() (reply, inline, force keyboard.Payload) {
	opts := r.ReplyOptions
	if len(r.Keyboard) > 0 {
		reply = keyboard.Payload{"keyboard": r.Keyboard, "resize_keyboard": true}
		for _, field := range []string{"resize_keyboard", "is_persistent", "one_time_keyboard", "selective"} {
			if flag, ok := opts[field].(bool); ok {
				reply[field] = flag
			}
		}
	} else if r.RemoveReply {
		reply = keyboard.Payload{"remove_keyboard": true}
	}
	if len(r.InlineKeyboard) > 0 {
		inline = keyboard.Payload{"inline_keyboard": r.InlineKeyboard}
	}
	if opts["force_reply"] == true {
		force = keyboard.Payload{"force_reply": true}
		if opts["selective"] == true {
			force["selective"] = true
		}
	}
	if value, ok := opts["input_field_placeholder"].(string); ok {
		runes := []rune(strings.TrimSpace(value))
		if len(runes) != 0 {
			placeholder := string(runes[:min(64, len(runes))])
			if len(r.Keyboard) > 0 {
				reply["input_field_placeholder"] = placeholder
			}
			if force != nil {
				force["input_field_placeholder"] = placeholder
			}
		}
	}
	return
}

func textOperations(html string, markup keyboard.Payload) []Operation {
	if strings.TrimSpace(html) == "" {
		switch {
		case markup["force_reply"] == true:
			html = "Напишите ответ"
		case markup["keyboard"] != nil || markup["remove_keyboard"] == true:
			html = "Клавиатура"
		default:
			html = "Выберите действие"
		}
	}
	parts := SplitHTML(html)
	ops := make([]Operation, len(parts))
	for i, part := range parts {
		ops[i] = Operation{Method: "reply", TimeoutMS: 10000, Text: part, Options: SendOptions{ParseMode: "HTML"}}
	}
	ops[len(ops)-1].Options.ReplyMarkup = markup
	return ops
}

var captionTag = regexp.MustCompile("<[^>]*>")
var captionEntity = regexp.MustCompile("&(amp|lt|gt|quot);")

func captionFits(html string) bool {
	plain := captionTag.ReplaceAllString(html, "")
	return UTF16Length(captionEntity.ReplaceAllString(plain, "x")) <= 1024
}

func availableMedia(files []File) []Media {
	media := make([]Media, 0, len(files))
	for _, f := range files {
		if f.Filename == "" || f.Filename == "." || f.Filename == ".." || strings.ContainsAny(f.Filename, "/\\:\x00") {
			continue
		}
		mime, _, _ := strings.Cut(f.Mimetype, "/")
		kind := "document"
		switch mime {
		case "image":
			kind = "photo"
		case "video", "audio":
			kind = mime
		}
		media = append(media, Media{Filename: f.Filename, Type: kind})
	}
	return media
}

func (m Media) group() string {
	if m.Type == "photo" || m.Type == "video" {
		return "visual"
	}
	return m.Type
}

var mediaMethods = map[string]string{
	"animation": "replyWithAnimation",
	"photo":     "replyWithPhoto", "video": "replyWithVideo", "audio": "replyWithAudio", "document": "replyWithDocument",
}

func mediaOperation(media []Media, options SendOptions) Operation {
	if len(media) > 1 {
		return Operation{Method: "replyWithMediaGroup", TimeoutMS: 20000, Media: media}
	}
	return Operation{Method: mediaMethods[media[0].Type], TimeoutMS: 15000, Media: media, Options: options}
}
