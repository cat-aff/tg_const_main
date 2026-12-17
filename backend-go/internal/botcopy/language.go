// Package botcopy checks Telegram-facing copy, independently of the admin locale.
package botcopy

import (
	_ "embed"
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
)

//go:embed rules.json
var data []byte
var rules struct {
	Letters, Words, Unavailable, Validation string
	Replacements                            map[string]string
	OldResults                              []string
}
var words = map[string]bool{}
var letters = regexp.MustCompile(`[а-яё]+`)

func init() {
	if err := json.Unmarshal(data, &rules); err != nil {
		panic(err)
	}
	for _, word := range strings.Fields(rules.Words) {
		words[word] = true
	}
}

func OldResult(text string) bool { return slices.Contains(rules.OldResults, strings.TrimSpace(text)) }

func Validation() string { return rules.Validation }

func Ukrainian(s string) bool {
	if _, ok := rules.Replacements[strings.TrimSpace(s)]; ok {
		return true
	}
	s = strings.ToLower(s)
	if strings.ContainsAny(s, rules.Letters) {
		return true
	}
	for _, word := range letters.FindAllString(s, -1) {
		if words[word] {
			return true
		}
	}
	return false
}

func Safe(s, fallback string) string {
	if Ukrainian(s) {
		return fallback
	}
	return s
}

// Nested Mongo documents can be ordered bson.D values. Retain the converted
// maps so both the keyboard renderer and the router see the same labels.
func object(parent bson.M, key string) bson.M {
	item := web.Map(parent[key])
	if item != nil {
		parent[key] = item
	}
	return item
}

func objects(parent bson.M, key string) []bson.M {
	values := web.List(parent[key])
	if values == nil {
		return nil
	}
	result := make([]bson.M, 0, len(values))
	for _, v := range values {
		if m := web.Map(v); m != nil {
			result = append(result, m)
		}
	}
	parent[key] = result
	return result
}

// Only inspect display fields. URLs, commands, IDs, accepted trivia answers
// and referral settings must retain their exact values.
func Block(b bson.M, legacy bool) bool {
	valid := true
	check := func(s string) string {
		if legacy {
			if replacement := rules.Replacements[strings.TrimSpace(s)]; replacement != "" {
				return replacement
			}
		}
		if Ukrainian(s) {
			valid = false
		}
		return s
	}
	fields := func(m bson.M, keys ...string) {
		for _, k := range keys {
			if s, ok := m[k].(string); ok {
				m[k] = check(s)
			}
		}
	}
	for _, key := range []string{"success", "failure", "successMessage", "failureMessage", "finalSuccessMessage", "finalFailureMessage"} {
		if legacy && Ukrainian(web.String(b[key])) {
			b[key] = ""
		} else {
			fields(b, key)
		}
	}
	// Titles and names belong to the editor. Only the selected description
	// reaches setMyCommands. Never disable an entire branch for its metadata.
	if cmd := strings.TrimPrefix(strings.TrimSpace(web.String(b["command"])), "/"); cmd != "" {
		for _, label := range []string{web.String(b["description"]), web.String(b["name"]), web.String(b["title"]), cmd} {
			if strings.TrimSpace(label) != "" && !Ukrainian(label) {
				b["description"] = label
				break
			}
		}
	}
	fields(object(b, "replyKeyboard"), "input_field_placeholder")
	for _, row := range append([]bson.M{b}, objects(b, "questions")...) {
		fields(row, "text", "message")
		for _, button := range objects(row, "buttons") {
			fields(button, "text", "label", "forwardText", "value", "query")
		}
		if options := web.List(row["options"]); options != nil {
			for i, v := range options {
				if s, ok := v.(string); ok {
					options[i] = check(s)
				}
			}
			row["options"] = options
		}
	}
	return valid
}

// Prepare an in-memory publication for both routing and rendering. Never
// change the database or let an old, untranslated quiz issue a reward.
func Prepare(state bson.M) {
	for _, source := range []bson.M{state, object(state, "studio")} {
		for _, b := range objects(source, "blocks") {
			if Block(b, true) {
				continue
			}
			id, cmd := b["id"], b["command"]
			clear(b)
			b["id"], b["command"], b["type"] = id, cmd, "message"
			if id == "start" {
				b["type"] = "start"
			}
			b["text"], b["message"] = rules.Unavailable, rules.Unavailable
			b["buttons"] = bson.A{}
		}
	}
}
