package studio

import (
	"encoding/json"
	"html"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"brandbot/internal/keyboard"
	"brandbot/internal/telegram"
)

var (
	commandPattern = regexp.MustCompile("^[a-z0-9_]{1,32}$")
	emojiPattern   = regexp.MustCompile("^[0-9]+$")
	anchorPattern  = regexp.MustCompile(`<a href="([^"]+)">`)
)

func action(b doc) string {
	if name := str(b["action"]); name != "" {
		return name
	}
	if b["target"] == "url" {
		return "url"
	}
	return "transition"
}
func buttonURL(b doc) string {
	var button keyboard.Button
	raw, err := json.Marshal(b)
	if err != nil || json.Unmarshal(raw, &button) != nil {
		return ""
	}
	return button.URLValue()
}
func startTarget(href, handle string) string {
	if href == "" || handle == "" {
		return ""
	}
	u, err := url.Parse(href)
	if err != nil {
		return ""
	}
	var name string
	switch {
	case u.Hostname() == "t.me":
		name = strings.Trim(u.EscapedPath(), "/")
	case u.Scheme == "tg" && u.Hostname() == "resolve":
		name = u.Query().Get("domain")
	}
	if !strings.EqualFold(name, handle) {
		return ""
	}
	target := strings.TrimSpace(u.Query().Get("start"))
	if _, suffix, ok := strings.Cut(target, ":"); ok {
		target, _, _ = strings.Cut(suffix, ":")
	}
	return strings.TrimSpace(target)
}

// Reuse the message formatter so links in code spans, unsafe markup or
// invalid URLs cannot accidentally make an unfinished block reachable.
func messageTargets(b doc, handle string, visit func(string)) {
	read := func(m doc, k, flag string) {
		body := str(m[k])
		if !strings.Contains(body, "](") {
			return
		}
		formatted := telegram.Format(telegram.FormatRequest{Text: body, Formatted: m[flag] == true})
		for _, match := range anchorPattern.FindAllStringSubmatch(formatted.HTML, -1) {
			visit(startTarget(html.UnescapeString(match[1]), handle))
		}
	}
	read(b, "text", "textFormatted")
	if b["type"] == "quiz" {
		for _, item := range list(b["questions"]) {
			read(obj(item), "text", "formatted")
		}
	}
	if campaign(b) {
		read(b, "success", "successFormatted")
		read(b, "failure", "failureFormatted")
	}
}
func campaign(b doc) bool { return b["type"] == "quiz" || b["type"] == "trivia" }
func filterTargets(v any, allowed func(string) bool) doc {
	b := maps.Clone(obj(v))
	buttons := []any{}
	for _, item := range list(b["buttons"]) {
		btn := obj(item)
		target := str(btn["target"])
		if action(btn) != "transition" || target == "" || allowed(target) {
			buttons = append(buttons, btn)
		}
	}
	b["buttons"] = buttons
	if !allowed(str(b["successTarget"])) {
		b["successTarget"] = ""
	}
	return b
}

// PublishedReachable deliberately ignores draft changes and archived draft metadata.
func PublishedReachable(row doc) []any {
	bot := Bot(doc{"id": row["id"], "isActive": row["isActive"], "editorState": row["editorState"], "username": row["username"], "botUsername": row["botUsername"], "handle": row["handle"]})
	bot["blocks"] = bot["published"]
	return reachable(bot)
}
func reachable(bot doc) []any {
	handle := strings.TrimPrefix(str(bot["handle"]), "@")
	archive := obj(bot["archivedCampaigns"])
	active := func(key string) bool { _, archived := archive[key]; return !archived }
	graph := map[string]doc{}
	queue := []string{}
	seen := map[string]bool{}
	visit := func(key string) {
		if !seen[key] && graph[key] != nil {
			seen[key] = true
			queue = append(queue, key)
		}
	}
	blocks := list(bot["blocks"])
	for _, item := range blocks {
		key := str(obj(item)["id"])
		if !active(key) {
			continue
		}
		b := filterTargets(item, active)
		graph[key] = b
		if b["type"] == "start" || b["directEntry"] == true || strings.TrimSpace(str(b["command"])) != "" {
			visit(key)
		}
	}
	for len(queue) > 0 {
		b := graph[queue[0]]
		queue = queue[1:]
		if campaign(b) {
			visit(str(b["successTarget"]))
		}
		for _, item := range list(b["buttons"]) {
			btn := obj(item)
			switch action(btn) {
			case "transition":
				if str(btn["url"]) == "" {
					visit(str(btn["target"]))
				}
			case "url":
				if handle != "" {
					visit(startTarget(buttonURL(btn), handle))
				}
			}
		}
		if handle != "" {
			messageTargets(b, handle, visit)
		}
	}
	// Keep authored order even when cycles or multiple deep links exist.
	result := make([]any, 0, len(seen))
	for _, item := range blocks {
		key := str(obj(item)["id"])
		if seen[key] {
			result = append(result, graph[key])
		}
	}
	return result
}
func ids(blocks []any) map[string]bool {
	out := map[string]bool{}
	for _, item := range blocks {
		out[str(obj(item)["id"])] = true
	}
	return out
}

// Legacy /start links can refer to an unconnected published block. Keep
// its old content, never unsaved edits, until it is removed or archived.
func preserve(bot doc, blocks []any, legacy bool) ([]any, []any) {
	previous := map[string]bool{}
	for _, v := range list(bot["legacyDirectIds"]) {
		previous[str(v)] = true
	}
	current, draft := ids(blocks), ids(list(bot["blocks"]))
	current["loyalty"] = true
	retained, keys := []any{}, []any{}
	for _, item := range list(bot["published"]) {
		key := str(obj(item)["id"])
		_, archived := obj(bot["archivedCampaigns"])[key]
		if (legacy || previous[key]) && draft[key] && !current[key] && !archived {
			retained = append(retained, item)
			keys = append(keys, key)
			current[key] = true
		}
	}
	for _, item := range retained {
		blocks = append(blocks, filterTargets(item, func(key string) bool { return current[key] }))
	}
	return blocks, keys
}

func configured(btn doc, dest map[string]bool) bool {
	if strings.TrimSpace(str(btn["label"])) == "" || !slices.Contains([]string{"", "success", "danger", "primary"}, str(btn["style"])) {
		return false
	}
	if emoji := str(btn["icon_custom_emoji_id"]); emoji != "" && !emojiPattern.MatchString(emoji) {
		return false
	}
	switch action(btn) {
	case "transition":
		return dest[str(btn["target"])]
	case "url", "web_app", "login_url":
		return buttonURL(btn) != ""
	case "copy_text":
		n := utf8.RuneCountInString(str(btn["value"]))
		return n > 0 && n <= 256
	case "switch_inline_query_chosen_chat":
		for _, k := range chatKeys {
			if obj(btn["chatTypes"])[k] == true {
				return true
			}
		}
	case "switch_inline_query", "switch_inline_query_current_chat", "disabled":
		return true
	}
	return false
}
func questionReady(q doc) bool {
	opts := list(q["options"])
	correct, ok := integer(q["correct"])
	if !ok || correct < 0 || correct >= int64(len(opts)) || len(opts) < 2 || strings.TrimSpace(str(q["text"])) == "" {
		return false
	}
	for _, v := range opts {
		if strings.TrimSpace(str(v)) == "" {
			return false
		}
	}
	return true
}
func validate(blocks []any) error {
	destinations := ids(blocks)
	destinations["loyalty"] = true
	if !destinations["start"] {
		return &Error{422, "Добавьте стартовый блок.", ""}
	}
	commands := map[string]bool{"start": true, "loyalty": true}
	for _, item := range blocks {
		b := obj(item)
		title := str(b["title"])
		fail := func(message string) error {
			return &Error{422, strings.ReplaceAll(message, "{title}", title), str(b["id"])}
		}
		if strings.TrimSpace(title) == "" {
			return fail("Введите название блока.")
		}
		if cmd := strings.TrimSpace(str(b["command"])); cmd != "" && b["type"] != "start" {
			cmd = strings.ToLower(strings.TrimPrefix(cmd, "/"))
			if !commandPattern.MatchString(cmd) || commands[cmd] {
				return fail("Укажите уникальную команду в блоке «{title}».")
			}
			commands[cmd] = true
		}
		switch b["type"] {
		case "quiz":
			questions := list(b["questions"])
			if len(questions) == 0 || slices.ContainsFunc(questions, func(v any) bool { return !questionReady(obj(v)) }) {
				return fail("Заполните вопросы и варианты ответов в квизе «{title}».")
			}
		case "trivia":
			if len(answers(str(b["answer"]))) == 0 {
				return fail("Добавьте ответ к викторине «{title}».")
			}
		}
		if target := str(b["successTarget"]); campaign(b) && target != "" && !destinations[target] {
			return fail("Выберите переход после правильного ответа в блоке «{title}».")
		}
		for _, button := range list(b["buttons"]) {
			if !configured(obj(button), destinations) {
				return fail("Укажите текст и действие кнопки в блоке «{title}».")
			}
		}
	}
	return nil
}
func verifyMedia(blocks []any, dir string) error {
	if dir == "" {
		return nil
	}
	for _, v := range blocks {
		b := obj(v)
		for _, source := range append([]any{v}, list(b["questions"])...) {
			for _, asset := range list(obj(source)["assets"]) {
				name := str(obj(asset)["filename"])
				if filenamePattern.MatchString(name) {
					file, err := os.Lstat(filepath.Join(dir, name))
					if err == nil && file.Mode().IsRegular() {
						continue
					}
				}
				return &Error{422, "Вложение недоступно. Загрузите его ещё раз или удалите перед публикацией.", str(b["id"])}
			}
		}
	}
	return nil
}
