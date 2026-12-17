// Package studio reads and publishes the versioned bot editor document.
package studio

import (
	"bytes"
	"encoding/json"
	"math"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"brandbot/internal/telegram"
	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
)

type doc = bson.M

const (
	snapshotLimit = 2 << 20
	versionsLimit = 4 << 20
	maxInt        = 1<<53 - 1
)

var (
	identifierPattern = regexp.MustCompile("^[A-Za-z0-9_.-]{1,128}$")
	filenamePattern   = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9_.-]{0,250}$")
	chatPattern       = regexp.MustCompile("^-?[1-9][0-9]{0,18}$")
	linkPattern       = regexp.MustCompile("^[1-9][0-9]{0,18}$")
	chatKeys          = []string{"allow_user_chats", "allow_bot_chats", "allow_group_chats", "allow_channel_chats"}
	actions           = []string{"transition", "url", "web_app", "copy_text", "login_url", "switch_inline_query_current_chat", "switch_inline_query", "switch_inline_query_chosen_chat", "disabled"}
)

type Error struct {
	Status  int
	Message string
	BlockID string
}

func (e *Error) Error() string { return e.Message }

func str(v any) string { s, _ := v.(string); return s }
func obj(v any) doc    { return web.Map(v) }
func list(v any) []any { return web.List(v) }
func or(v, defaultValue any) any {
	if v == nil {
		return defaultValue
	}
	return v
}
func number(v any) (float64, bool) {
	switch x := v.(type) {
	case int:
		return float64(x), true
	case int32:
		return float64(x), true
	case int64:
		return float64(x), true
	case float64:
		return x, !math.IsNaN(x) && !math.IsInf(x, 0)
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	}
	return 0, false
}
func integer(v any) (int64, bool) {
	n, ok := number(v)
	return int64(n), ok && n == math.Trunc(n) && math.Abs(n) <= maxInt
}

// Count UTF-8 bytes like JSON.stringify, without HTML escaping.
func size(v any) int {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return versionsLimit + 1
	}
	return b.Len() - 1
}

// A draft can have incomplete links. Reject malformed fields here and
// whitelist the stored shape. Content checks belong to publication only.
type parser struct{ err error }

func (p *parser) reject(msg string) {
	if p.err == nil {
		p.err = &Error{422, msg, ""}
	}
}
func (p *parser) require(ok bool) {
	if !ok {
		p.reject("Некорректные данные сценария.")
	}
}
func (p *parser) record(v any) doc {
	switch v.(type) {
	case doc, map[string]any:
		return obj(v)
	}
	p.require(false)
	return nil
}
func (p *parser) array(v any) []any {
	switch v.(type) {
	case bson.A, []any:
		return list(v)
	}
	p.require(false)
	return nil
}
func (p *parser) records(v any, fn func(doc) doc) []any {
	input := p.array(v)
	out := make([]any, 0, len(input))
	for _, value := range input {
		if p.err != nil {
			break
		}
		out = append(out, fn(p.record(value)))
	}
	return out
}
func (p *parser) text(m doc, key string, maxLen int) string {
	v, found := m[key]
	if !found {
		return ""
	}
	s, ok := v.(string)
	p.require(ok && telegram.UTF16Length(s) <= maxLen && !strings.ContainsRune(s, 0))
	return s
}
func (p *parser) id(v any) string {
	s := str(v)
	p.require(identifierPattern.MatchString(s) && s != "__proto__" && s != "prototype" && s != "constructor")
	return s
}
func (p *parser) unique(items []any) {
	ids := map[string]bool{}
	for _, v := range items {
		id := str(obj(v)["id"])
		p.require(!ids[id])
		ids[id] = true
	}
}
func (p *parser) options(src doc, field string, keys ...string) doc {
	out := doc{}
	if raw, ok := src[field]; ok {
		m := p.record(raw)
		for _, k := range keys {
			if v, present := m[k]; present {
				b, ok := v.(bool)
				p.require(ok)
				out[k] = b
			}
		}
	}
	return out
}
func (p *parser) choice(src, dst doc, k string, choices ...string) {
	if src[k] != nil {
		x, ok := src[k].(string)
		p.require(ok && slices.Contains(choices, x))
		dst[k] = x
	}
}

func filenameFromPath(input string) string {
	path, ok := strings.CutPrefix(input, "/uploads/")
	if !ok {
		return ""
	}
	name, err := url.PathUnescape(path)
	if err != nil || !filenamePattern.MatchString(name) {
		return ""
	}
	return name
}
func kind(mime string) string {
	group, _, ok := strings.Cut(mime, "/")
	if ok && (group == "audio" || group == "image" || group == "video") {
		return group
	}
	return "file"
}
func fileAsset(filename, name, mime string, bytes int64) doc {
	if name == "" {
		name = filename
	}
	return doc{"id": filename, "filename": filename, "name": name, "type": mime, "kind": kind(mime), "size": bytes, "url": "/uploads/" + filename}
}
func (p *parser) asset(src doc) doc {
	name, mime := p.text(src, "name", 255), p.text(src, "type", 100)
	n, ok := integer(src["size"])
	if !ok || n < 0 {
		n = 0
	}
	filename := str(src["filename"])
	if filename == "" {
		if src["filename"] != nil && src["filename"] != "" {
			p.require(false)
		}
		filename = filenameFromPath(str(src["url"]))
	}
	if filename == "" && src["unavailable"] == true {
		return doc{"name": name, "type": mime, "size": n, "unavailable": true}
	}
	if !filenamePattern.MatchString(filename) {
		p.reject("Сначала загрузите вложение на сервер.")
	}
	return fileAsset(filename, name, mime, n)
}
func (p *parser) referral(src doc) doc {
	chat, link := p.text(src, "chatId", 20), p.text(src, "linkId", 19)
	params := or(src["parameters"], []any{})
	p.require(chatPattern.MatchString(chat) && linkPattern.MatchString(link) && len(p.array(params)) <= 20)
	return doc{"chatId": chat, "linkId": link, "name": p.text(src, "name", 500), "replace": src["replace"] == true,
		"parameters": p.records(params, func(v doc) doc { return doc{"key": p.text(v, "key", 64), "value": p.text(v, "value", 512)} })}
}
func (p *parser) button(src doc) doc {
	target := p.text(src, "target", 128)
	if target != "" {
		p.id(target)
	}
	out := doc{"id": p.id(src["id"]), "target": target, "label": p.text(src, "label", 256), "url": p.text(src, "url", 4096),
		"icon_custom_emoji_id": p.text(src, "icon_custom_emoji_id", 24), "value": p.text(src, "value", 256), "query": p.text(src, "query", 256),
		"forwardText": p.text(src, "forwardText", 256), "loginBot": p.text(src, "loginBot", 32),
		"requestWriteAccess": src["requestWriteAccess"] == true, "chatTypes": p.options(src, "chatTypes", chatKeys...)}
	p.choice(src, out, "action", actions...)
	p.choice(src, out, "placement", "inline", "reply")
	p.choice(src, out, "style", "", "primary", "success", "danger")
	if out["action"] == "url" && src["referral"] != nil {
		out["referral"] = p.referral(p.record(src["referral"]))
	}
	return out
}
func (p *parser) question(src doc) doc {
	correct, ok := integer(src["correct"])
	p.require(ok)
	choices := p.array(src["options"])
	options := make([]any, len(choices))
	for i, v := range choices {
		s, ok := v.(string)
		p.require(ok && telegram.UTF16Length(s) <= 256 && !strings.ContainsRune(s, 0))
		options[i] = s
	}
	return doc{"text": p.text(src, "text", 8192), "formatted": src["formatted"] == true, "options": options, "correct": correct,
		"assets": p.records(or(src["assets"], []any{}), p.asset)}
}
func (p *parser) block(src doc) doc {
	id := p.id(src["id"])
	typ := str(src["type"])
	p.require(slices.Contains([]string{"start", "message", "quiz", "trivia"}, typ) && (typ == "start") == (id == "start"))
	buttons := p.records(src["buttons"], p.button)
	p.unique(buttons)
	target := p.text(src, "successTarget", 128)
	if target != "" {
		p.id(target)
	}
	reply := p.options(src, "replyKeyboard", "is_persistent", "resize_keyboard", "one_time_keyboard", "selective", "force_reply")
	reply["input_field_placeholder"] = p.text(obj(src["replyKeyboard"]), "input_field_placeholder", 64)
	out := doc{"id": id, "type": typ, "title": p.text(src, "title", 256), "command": p.text(src, "command", 64),
		"description": p.text(src, "description", 256), "buttons": buttons, "successTarget": target, "replyKeyboard": reply,
		"questions": p.records(src["questions"], p.question), "assets": p.records(or(src["assets"], []any{}), p.asset)}
	for _, k := range []string{"text", "answer", "success", "failure"} {
		out[k] = p.text(src, k, 8192)
	}
	if typ == "message" && (src["dailyPromo"] == true || src["promoManual"] == true) {
		if src["promoManual"] == true {
			out["promoManual"] = true
		} else {
			out["dailyPromo"] = true
		}
		if chat := p.text(src, "promoChatId", 20); chat != "" {
			out["promoChatId"] = chat
		}
	}
	for _, k := range []string{"directEntry", "returnToStart", "textFormatted", "successFormatted", "failureFormatted"} {
		out[k] = src[k] == true
	}
	for _, k := range []string{"keyboardMode", "systemKeyboardMode"} {
		p.choice(src, out, k, "inline", "reply")
	}
	for _, k := range []string{"keyboardColumns", "inlineColumns", "replyColumns"} {
		if src[k] != nil {
			n, ok := integer(src[k])
			p.require(ok && n >= 1 && n <= 8)
			out[k] = n
		}
	}
	for _, k := range []string{"x", "y"} {
		n, ok := number(src[k])
		p.require(ok)
		out[k] = n
	}
	return out
}
func readDraft(body doc) (doc, error) {
	if size(body) > snapshotLimit {
		return nil, &Error{413, "Сценарий слишком большой.", ""}
	}
	p := parser{}
	blocks := p.records(body["blocks"], p.block)
	p.unique(blocks)
	archive := doc{}
	for id, val := range p.record(or(body["archivedCampaigns"], doc{})) {
		entry := p.record(val)
		block := p.block(p.record(entry["block"]))
		when := timestamp(str(entry["when"]))
		p.require(block["id"] == id && block["type"] != "start" && when != "")
		archive[id] = doc{"block": block, "when": when}
	}
	if p.err != nil {
		return nil, p.err
	}
	return doc{"blocks": blocks, "archivedCampaigns": archive}, nil
}
