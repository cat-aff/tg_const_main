package studio

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func sample(t *testing.T) doc {
	t.Helper()
	var row doc
	if err := json.Unmarshal([]byte(`{"id":"bot","token":"hidden","name":"Example","isActive":true,"editorState":{
 "blocks":[{"id":"start","type":"start","message":"Hello","position":{"x":0,"y":0},"buttons":[{"id":44,"text":"Quiz"}],
 "mediaFiles":[{"filename":"media-10000-1.png","originalname":"Привіт.png","mimetype":"image/png","size":1}]},
 {"id":42,"type":"quiz","name":"Quiz","position":{"x":250,"y":10},"questions":[{"message":"Question?","buttons":[{"text":"Yes","isCorrect":true},{"text":"No"}]}]},
 {"id":67,"type":"message","message":"Old"}],
 "connections":[{"from":{"blockId":"start","buttonId":44},"to":42}]}}`), &row); err != nil {
		t.Fatal(err)
	}
	// Exercise the same number and array types the Mongo driver returns.
	raw, err := bson.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	var result doc
	if err = bson.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	return result
}
func TestRussianResultMessages(t *testing.T) {
	if ResultMessage("trivia", "success", "Чудово! Завдання виконано.") != "Отлично! Задание выполнено." ||
		ResultMessage("trivia", "failure", "Спробуй ще раз.") != "Попробуй ещё раз." ||
		!strings.Contains(ResultMessage("quiz", "success", "Мій текст"), "Поздравляем!") ||
		ResultMessage("quiz", "success", "Мой текст") != "Мой текст" {
		t.Fatal("expected Russian results")
	}
}

func TestLegacyProjectionPublicationAndArchive(t *testing.T) {
	row := sample(t)
	bot := Bot(row)
	blocks := list(bot["blocks"])
	start, quiz := obj(blocks[0]), obj(blocks[1])
	if bot["token"] != nil || bot["revision"] != int64(1) || bot["status"] != "active" || quiz["id"] != "42" || !strings.Contains(str(quiz["success"]), "5+ депозитами") || obj(list(start["buttons"])[0])["target"] != "42" {
		t.Fatal(bot)
	}
	obj(blocks[2])["text"] = "Disconnected edit"
	obj(list(start["buttons"])[0])["placement"] = "inline"
	start["token"] = "ignore"
	draft, err := readDraft(doc{"blocks": blocks})
	if err != nil || obj(list(draft["blocks"])[0])["token"] != nil {
		t.Fatal(err)
	}
	row["studioDraft"] = draft
	dir := t.TempDir()
	if _, err = publish(t.Context(), row, dir, nil, time.Now()); err == nil {
		t.Fatal("missing media")
	}
	if err = os.WriteFile(filepath.Join(dir, "media-10000-1.png"), []byte{1}, 0600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	changes, err := publish(t.Context(), row, dir, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	state := obj(changes["editorState"])
	studio := obj(state["studio"])
	if list(studio["legacyDirectIds"])[0] != "67" || obj(list(studio["blocks"])[2])["text"] != "Old" {
		t.Fatal(studio)
	}
	if obj(list(state["blocks"])[1])["id"] != int64(42) || obj(list(state["connections"])[0])["to"] != int64(42) {
		t.Fatal(state)
	}
	answers := list(obj(list(obj(list(state["blocks"])[1])["questions"])[0])["buttons"])
	if obj(answers[0])["isCorrect"] != true || obj(answers[1])["isCorrect"] != false {
		t.Fatal(answers)
	}
	archived := doc{}
	for _, v := range blocks[1:] {
		archived[str(obj(v)["id"])] = doc{"block": v, "when": timestamp(now)}
	}
	changes["studioDraft"], err = readDraft(doc{"blocks": blocks, "archivedCampaigns": archived})
	if err != nil {
		t.Fatal(err)
	}
	next, err := publish(t.Context(), changes, dir, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(list(obj(next["editorState"])["blocks"])) != 1 || len(list(next["studioVersions"])) != 3 {
		t.Fatal(next)
	}
}
func TestManualPromoKeepsProjectForReactivation(t *testing.T) {
	blocks := list(Bot(sample(t))["blocks"])
	b := obj(blocks[2])
	b["promoManual"], b["dailyPromo"], b["promoChatId"] = true, true, "-10042"
	draft, err := readDraft(doc{"blocks": blocks})
	if err != nil {
		t.Fatal(err)
	}
	saved := obj(list(draft["blocks"])[2])
	if saved["promoManual"] != true || saved["dailyPromo"] == true || saved["promoChatId"] != "-10042" {
		t.Fatal("manual mode lost")
	}
}

func TestDraftAndPublicationErrors(t *testing.T) {
	for _, test := range []func(doc){
		func(b doc) { b["id"] = "__proto__" }, func(b doc) { b["type"] = "quiz" }, func(b doc) { b["buttons"] = nil },
		func(b doc) { b["keyboardColumns"] = 9 }, func(b doc) { b["replyKeyboard"] = doc{"selective": "yes"} },
		func(b doc) { b["assets"] = []any{doc{"filename": "../outside"}} }, func(b doc) { b["text"] = strings.Repeat("😀", 4097) },
		func(b doc) { b["buttons"] = []any{doc{"id": "a"}, doc{"id": "a"}} },
		func(b doc) {
			b["buttons"] = []any{doc{"id": "a", "action": "url", "referral": doc{"chatId": "1", "linkId": "0"}}}
		},
	} {
		blocks := list(Bot(sample(t))["blocks"])
		test(obj(blocks[0]))
		if _, err := readDraft(doc{"blocks": blocks}); err == nil {
			t.Fatal("accepted invalid draft", blocks[0])
		}
	}
	row := sample(t)
	blocks := list(Bot(row)["blocks"])
	obj(list(obj(blocks[0])["buttons"])[0])["target"] = ""
	row["studioDraft"] = doc{"blocks": blocks}
	_, err := publish(t.Context(), row, "", nil, time.Now())
	var bad *Error
	if !errors.As(err, &bad) || bad.BlockID != "start" || bad.Status != 422 {
		t.Fatal(err)
	}
}
func TestPublishWithLocalizedEditorTitle(t *testing.T) {
	button := doc{"id": "weekly", "label": "Weekly бонусы", "target": "start"}
	bonus := doc{"id": "bonus", "type": "message", "command": "bonuses", "description": "Бонусы", "title": "Повідомлення 2", "text": "Выбери бонус", "buttons": []any{button}}
	start := doc{"id": "start", "type": "start", "title": "Старт", "text": "Новый текст"}
	row := doc{"id": "kent", "studioDraft": doc{"blocks": []any{start, bonus}}}
	changes, err := publish(t.Context(), row, "", nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	editor := obj(changes["editorState"])
	for _, source := range []doc{editor, obj(editor["studio"])} {
		got := obj(list(source["blocks"])[1])
		if got["description"] != "Бонусы" || got["command"] != "bonuses" {
			t.Fatal(got)
		}
	}
	if bonus["title"] != "Повідомлення 2" || button["label"] != "Weekly бонусы" {
		t.Fatal("draft changed", bonus)
	}
	button["label"] = "Отримати бонус"
	_, err = publish(t.Context(), row, "", nil, time.Now())
	var bad *Error
	if !errors.As(err, &bad) || bad.Status != 422 || bad.BlockID != "bonus" {
		t.Fatal(err)
	}
}

func TestReachableAndReferralIsolation(t *testing.T) {
	blocks := []any{doc{"type": "start", "title": "Start", "id": "start", "text": "[click](https://t.me/Example?start=src:direct)", "buttons": []any{
		doc{"id": "go", "label": "Open", "action": "url", "url": "tg://resolve?domain=example&start=linked"},
		doc{"id": "ref", "label": "Ref", "action": "url", "url": "https://example.test/", "referral": doc{"chatId": "-123", "linkId": "12"}},
	}}}
	for _, key := range []string{"direct", "linked", "unreachable", "command", "entry"} {
		b := doc{"id": key, "type": "message", "title": key, "directEntry": key == "entry"}
		if key == "command" {
			b["command"] = "/CMD"
		}
		blocks = append(blocks, b)
	}
	row := doc{"id": "x", "username": "example", "studioDraft": doc{"blocks": blocks}}
	got := reachable(Bot(row))
	if len(got) != 5 || ids(got)["unreachable"] {
		t.Fatal(got)
	}
	changes, err := publish(t.Context(), row, "", func(ctx context.Context, id string, published, prior []any) ([]any, error) {
		obj(list(obj(published[0])["buttons"])[1])["url"] = "https://new.test/"
		return []any{doc{"key": "ref"}}, nil
	}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(list(obj(obj(changes["editorState"])["studio"])["referralRoutes"])) != 1 || obj(list(obj(blocks[0])["buttons"])[1])["url"] != "https://example.test/" {
		t.Fatal(changes)
	}
}
