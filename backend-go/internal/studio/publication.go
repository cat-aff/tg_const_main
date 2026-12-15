package studio

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"brandbot/internal/botcopy"
	"brandbot/internal/web"
)

func compatibleID(v any) any {
	key := str(v)
	if n, err := strconv.ParseInt(key, 10, 64); err == nil && n >= -maxInt && n <= maxInt && strconv.FormatInt(n, 10) == key {
		return n
	}
	return key
}
func answers(text string) []any {
	out := []any{}
	for value := range strings.SplitSeq(text, ",") {
		if s := strings.TrimSpace(value); s != "" {
			out = append(out, s)
		}
	}
	return out
}
func media(assets any) []any {
	files := []any{}
	for _, v := range list(assets) {
		asset := obj(v)
		name := str(asset["filename"])
		if filenamePattern.MatchString(name) {
			files = append(files, doc{"filename": name, "originalname": asset["name"], "mimetype": asset["type"], "size": asset["size"], "path": "/uploads/" + name})
		}
	}
	return files
}
func questions(input any) []any {
	out := []any{}
	for i, v := range list(input) {
		q := obj(v)
		buttons := []any{}
		for j, label := range list(q["options"]) {
			buttons = append(buttons, doc{"id": j + 1, "text": label, "isCorrect": int64(j) == web.Int(q["correct"])})
		}
		out = append(out, doc{"id": i + 1, "message": q["text"], "mediaFiles": media(q["assets"]), "buttons": buttons})
	}
	return out
}

// Keep the legacy graph and published Studio graph in the same atomic update.
func editorState(blocks []any, previous doc, revision int64, direct []any) doc {
	legacy, connections := []any{}, []any{}
	for _, v := range blocks {
		b := obj(v)
		key := compatibleID(b["id"])
		connect := func(buttonID, target any) {
			connections = append(connections, doc{"from": doc{"blockId": key, "buttonId": buttonID}, "to": compatibleID(target)})
		}
		buttons := []any{}
		for _, item := range list(b["buttons"]) {
			btn := obj(item)
			buttonID, target := compatibleID(btn["id"]), str(btn["target"])
			if action(btn) == "transition" && target != "" && target != "loyalty" && target != "url" {
				connect(buttonID, target)
			}
			data := doc{"id": buttonID, "text": btn["label"]}
			if target == "url" || btn["action"] == "url" {
				data["url"] = btn["url"]
			}
			buttons = append(buttons, data)
		}
		if target := str(b["successTarget"]); target != "" && campaign(b) && target != "loyalty" {
			connect(str(b["type"])+"_success", target)
		}
		legacy = append(legacy, doc{
			"id": key, "name": b["title"], "type": b["type"], "message": b["text"], "command": b["command"], "description": first(b["description"], b["title"]),
			"buttons": buttons, "mediaFiles": media(b["assets"]), "position": doc{"x": b["x"], "y": b["y"]}, "questions": questions(b["questions"]),
			"correctAnswerVariants": answers(str(b["answer"])), "successMessage": b["success"], "failureMessage": b["failure"],
			"finalSuccessMessage": b["success"], "finalFailureMessage": b["failure"], "returnToStartOnComplete": b["returnToStart"],
		})
	}
	return doc{"blocks": legacy, "connections": connections, "pan": or(previous["pan"], doc{"x": 0, "y": 0}), "scale": or(previous["scale"], 1),
		"studio": doc{"schemaVersion": 1, "revision": revision, "blocks": blocks, "legacyDirectIds": direct}}
}
func versions(previous []any, next doc) []any {
	out := append(previous, next)
	total := 0
	for i := len(out) - 1; i >= 0; i-- {
		total += size(out[i])
		if total > versionsLimit {
			return out[i+1:]
		}
	}
	return out
}

// Clone at the publication boundary. Preparing redirect URLs must not
// modify the draft, previous snapshots, or archived blocks.
func copyBlocks(blocks []any) ([]any, error) {
	raw, err := json.Marshal(blocks)
	if err != nil {
		return nil, err
	}
	var values []doc
	if err = json.Unmarshal(raw, &values); err != nil {
		return nil, err
	}
	return web.List(values), nil
}

type prepareLinks func(context.Context, string, []any, []any) ([]any, error)

func publish(ctx context.Context, row doc, uploadsDir string, prepare prepareLinks, now time.Time) (doc, error) {
	bot := Bot(row)
	previous := obj(row["editorState"])
	studio := obj(previous["studio"])
	blocks := reachable(bot)
	if err := validate(blocks); err != nil {
		return nil, err
	}
	if err := verifyMedia(blocks, uploadsDir); err != nil {
		return nil, err
	}
	blocks, direct := preserve(bot, blocks, studio == nil)
	published, err := copyBlocks(blocks)
	if err != nil {
		return nil, err
	}
	for _, item := range published {
		block := obj(item)
		if !botcopy.Block(block, false) {
			return nil, &Error{422, botcopy.Validation(), str(block["id"])}
		}
	}
	revision := web.Int(bot["revision"]) + 1
	var routes []any
	if prepare != nil {
		routes, err = prepare(ctx, str(row["id"]), published, list(studio["referralRoutes"]))
		if err != nil {
			return nil, err
		}
	}
	editor := editorState(published, previous, revision, direct)
	if len(routes) > 0 {
		obj(editor["studio"])["referralRoutes"] = routes
	}
	snapshot := doc{"revision": revision, "blocks": published, "when": timestamp(now)}
	return doc{"editorState": editor, "studioDraft": doc{"blocks": bot["blocks"], "archivedCampaigns": bot["archivedCampaigns"]},
		"studioVersions": versions(list(bot["versions"]), snapshot), "updatedAt": now}, nil
}
