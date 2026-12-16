package studio

import (
	"fmt"
	"maps"
	"math"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"brandbot/internal/botcopy"
	"brandbot/internal/keyboard"
	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
)

const iso = "2006-01-02T15:04:05.000Z"

func timestamp(values ...any) string {
	for _, v := range values {
		var t time.Time
		switch x := v.(type) {
		case bson.DateTime:
			t = x.Time()
		case bson.ObjectID:
			t = x.Timestamp()
		case time.Time:
			t = x
		case string:
			for _, layout := range []string{time.RFC3339Nano, "2006-01-02", "2006-01-02T15:04:05.999999999"} {
				var err error
				if t, err = time.Parse(layout, x); err == nil {
					break
				}
			}
		default:
			if n, ok := integer(v); ok && n != 0 {
				t = time.UnixMilli(n)
			}
		}
		if !t.IsZero() {
			return t.UTC().Format(iso)
		}
	}
	return ""
}
func first(values ...any) string {
	for _, v := range values {
		if s := str(v); s != "" {
			return s
		}
	}
	return ""
}
func id(v any) string { return strings.TrimSpace(web.String(v)) }
func metadata(row doc) doc {
	status := "draft"
	if row["isActive"] == true {
		status = "active"
	} else if row["hasPublished"] == true || len(list(obj(row["editorState"])["blocks"])) > 0 {
		status = "paused"
	}
	handle := first(row["username"], row["botUsername"], row["handle"])
	m := doc{"id": row["id"], "name": first(row["name"], row["id"]), "handle": strings.TrimPrefix(handle, "@"), "status": status}
	if row["updatedAt"] != nil {
		m["updated"] = row["updatedAt"]
	}
	return m
}

// ResultMessage supplies Russian defaults for missing or untranslated results.
func ResultMessage(typ, outcome, value string) string {
	s := strings.TrimSpace(value)
	if typ != "quiz" && typ != "trivia" {
		return value
	}
	switch outcome {
	case "success":
		if s == "" || botcopy.Ukrainian(s) || s == "Отлично! Задание выполнено." || typ == "quiz" && s == "🏆 Поздравляем! Вы успешно прошли квиз!" {
			if typ == "trivia" {
				return "Отлично! Задание выполнено."
			}
			return "Поздравляем! Вы успешно прошли квиз!\nВажно: бонус доступен для игроков с 5+ депозитами и пополнением от 2000р за текущий или предыдущий месяц. Ваучер активен для использования один раз в неделю. Новый период использования начинается каждый понедельник."
		}
	case "failure":
		if s == "" || botcopy.Ukrainian(s) || s == "Попробуй ещё раз." {
			if typ == "trivia" {
				return "Попробуй ещё раз."
			}
			return "❌ Квест завершен. Попробуйте еще раз!"
		}
	}
	return value
}
func defaults(blocks []any) []any {
	out := make([]any, len(blocks))
	for i, v := range blocks {
		b := obj(v)
		typ := str(b["type"])
		if typ == "quiz" || typ == "trivia" {
			b = maps.Clone(b)
			for _, k := range []string{"success", "failure"} {
				// Preserve editable author text so publication can flag the offending block.
				if text := str(b[k]); !botcopy.Ukrainian(text) || botcopy.OldResult(text) {
					b[k] = ResultMessage(typ, k, text)
				}
			}
		}
		out[i] = b
	}
	return out
}

// Bot returns the public Studio projection without the Telegram token.
func Bot(row doc) doc {
	result := metadata(row)
	editor, draft := obj(row["editorState"]), obj(row["studioDraft"])
	studio := obj(editor["studio"])
	revision, ok := integer(studio["revision"])
	published := list(studio["blocks"])
	blocks := published
	when := ""
	if !ok || web.Int(studio["schemaVersion"]) != 1 || published == nil {
		studio = nil
		blocks, revision = legacyBlocks(editor)
		published = []any{}
		if revision > 0 && result["status"] != "draft" {
			published = blocks
		}
		when = timestamp(row["updatedAt"], row["createdAt"], row["_id"])
	}
	if saved := list(draft["blocks"]); saved != nil {
		blocks = saved
	}
	result["blocks"] = defaults(blocks)
	result["archivedCampaigns"] = or(draft["archivedCampaigns"], doc{})
	result["color"], result["icon"] = "blue", "pulse"
	result["published"] = defaults(published)
	result["revision"] = revision
	result["legacyDirectIds"] = or(studio["legacyDirectIds"], []any{})
	versions := list(row["studioVersions"])
	if versions == nil {
		versions = []any{}
		if len(published) > 0 {
			versions = append(versions, doc{"revision": revision, "blocks": result["published"], "when": when})
		}
	}
	result["versions"] = versions
	return result
}

// Decode old multipart filenames only if the byte sequence is valid UTF-8
// containing Cyrillic. A modern name must never be transcoded twice.
func attachmentName(name string) string {
	if !strings.ContainsAny(name, "ÐÑÒÓ") || strings.ContainsFunc(name, func(r rune) bool { return unicode.Is(unicode.Cyrillic, r) }) {
		return name
	}
	const extra = "€\u0081‚ƒ„…†‡ˆ‰Š‹Œ\u008dŽ\u008f\u0090‘’“”•–—˜™š›œ\u009džŸ"
	raw := []byte{}
	for _, r := range name {
		if r > 255 {
			i := strings.IndexRune(extra, r)
			if i < 0 {
				return name
			}
			r = rune(128 + utf8.RuneCountInString(extra[:i]))
		}
		raw = append(raw, byte(r))
	}
	decoded := string(raw)
	if !utf8.Valid(raw) || strings.ContainsFunc(decoded, unicode.IsControl) || !strings.ContainsFunc(decoded, func(r rune) bool { return unicode.Is(unicode.Cyrillic, r) }) {
		return name
	}
	return decoded
}

func importedFiles(files any) []any {
	out := []any{}
	for _, v := range list(files) {
		f := obj(v)
		filename := first(f["filename"], filenameFromPath(first(f["path"], v)))
		name := attachmentName(strings.TrimSpace(filepath.Base(strings.ReplaceAll(first(f["originalname"], f["name"], filename, f["path"], v), "\\", "/"))))
		mime := first(f["mimetype"], f["type"])
		n := web.Int(f["size"])
		if !filenamePattern.MatchString(filename) {
			if name != "" && name != "." && f["originalname"] == name {
				out = append(out, doc{"name": name, "type": mime, "kind": kind(mime), "size": max(n, 0), "unavailable": true})
			}
			continue
		}
		out = append(out, fileAsset(filename, name, mime, n))
	}
	return out
}

func legacyQuestions(b doc) []any {
	questions := list(b["questions"])
	if len(questions) == 0 && len(list(b["buttons"])) > 0 {
		questions = []any{b}
	}
	result := make([]any, 0, len(questions))
	for _, v := range questions {
		q := obj(v)
		choices := []any{}
		correct := -1
		for i, item := range list(q["buttons"]) {
			answer := obj(item)
			choices = append(choices, str(answer["text"]))
			if correct < 0 && answer["isCorrect"] == true {
				correct = i
			}
		}
		result = append(result, doc{"text": str(q["message"]), "assets": importedFiles(q["mediaFiles"]), "correct": correct, "options": choices})
	}
	return result
}

type edge struct{ from, button string }

var titles = map[string]string{"start": "Старт", "message": "Сообщение", "quiz": "Квиз", "trivia": "Викторина"}

func legacyBlock(b doc, i int, origin map[string]float64, links map[edge]string) doc {
	key, typ := id(b["id"]), str(b["type"])
	if key == "start" {
		typ = "start"
	} else if _, ok := titles[typ]; !ok {
		typ = "message"
	}
	title := strings.TrimSpace(first(b["name"], b["title"]))
	if title == "" {
		title = titles[typ]
		if typ != "start" {
			title += fmt.Sprintf(" %d", i+1)
		}
	}
	cmd, message := str(b["command"]), str(b["message"])
	if typ == "start" {
		cmd = "start"
	}
	questions, buttons := []any{}, []any{}
	success, failure := str(b["successMessage"]), str(b["failureMessage"])
	if typ == "quiz" {
		questions = legacyQuestions(b)
		if len(questions) > 0 && obj(questions[0])["text"] == message {
			message = ""
		}
		success, failure = str(b["finalSuccessMessage"]), str(b["finalFailureMessage"])
	} else {
		for idx, v := range list(b["buttons"]) {
			button := obj(v)
			buttonID := id(button["id"])
			url := keyboard.WebURL(str(button["url"]))
			target := links[edge{key, buttonID}]
			if url != "" {
				target = "url"
			}
			if buttonID == "" {
				buttonID = fmt.Sprintf("button-%d", idx)
			}
			buttons = append(buttons, doc{"id": buttonID, "label": str(button["text"]), "target": target, "url": url})
		}
	}
	answers := []string{}
	for _, v := range list(b["correctAnswerVariants"]) {
		if s := str(v); s != "" {
			answers = append(answers, s)
		}
	}
	out := doc{"id": key, "type": typ, "title": title, "text": message, "command": cmd, "description": str(b["description"]),
		"x": 36 + i%3*280, "y": 36 + i/3*165, "buttons": buttons, "questions": questions, "assets": importedFiles(b["mediaFiles"]),
		"answer": first(strings.Join(answers, ", "), b["correctAnswer"]), "success": success, "failure": failure,
		"successTarget": links[edge{key, "trivia_success"}], "returnToStart": typ == "trivia" || b["returnToStartOnComplete"] == true}
	for axis, offset := range origin {
		if n, ok := number(obj(b["position"])[axis]); ok {
			out[axis] = n - offset + 36
		}
	}
	return out
}
func legacyBlocks(editor doc) ([]any, int64) {
	source := []doc{}
	ids := map[string]bool{}
	origin := map[string]float64{"x": math.Inf(1), "y": math.Inf(1)}
	for _, item := range list(editor["blocks"]) {
		b := obj(item)
		key := id(b["id"])
		if key == "" {
			continue
		}
		ids[key] = true
		source = append(source, b)
		for axis, offset := range origin {
			if n, ok := number(obj(b["position"])[axis]); ok {
				origin[axis] = min(n, offset)
			}
		}
	}
	links := map[edge]string{}
	for _, v := range list(editor["connections"]) {
		c := obj(v)
		from := obj(c["from"])
		key := edge{id(from["blockId"]), id(from["buttonId"])}
		if to := id(c["to"]); key.from != "" && key.button != "" && ids[to] {
			links[key] = to
		}
	}
	out := make([]any, 0, len(source)+1)
	start := false
	for i, b := range source {
		block := legacyBlock(b, i, origin, links)
		start = start || block["type"] == "start"
		out = append(out, block)
	}
	if !start {
		opening := legacyBlock(doc{"id": "start"}, 0, origin, links)
		delete(opening, "successTarget")
		out = append([]any{opening}, out...)
	}
	if len(source) == 0 {
		return out, 0
	}
	return out, 1
}

// InteractiveBlock resolves archived records first so their results and
// voucher stock remain accessible after a new publication.
func InteractiveBlock(bot doc, key string) doc {
	draft := obj(bot["studioDraft"])
	if block := obj(obj(obj(draft["archivedCampaigns"])[key])["block"]); block != nil {
		return block
	}
	for _, data := range []doc{draft, obj(obj(bot["editorState"])["studio"]), obj(bot["editorState"])} {
		for _, v := range list(data["blocks"]) {
			b := obj(v)
			if web.String(b["id"]) == key {
				return b
			}
		}
	}
	return nil
}
