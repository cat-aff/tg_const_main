package botcopy

import (
	"strings"
	"testing"

	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestPrepare(t *testing.T) {
	// Match the nested bson.D returned for the embedded worker state.
	state := bson.M{"studio": bson.D{{Key: "blocks", Value: bson.A{
		bson.D{{Key: "id", Value: "start"}, {Key: "buttons", Value: bson.A{bson.D{
			{Key: "label", Value: "Продовжити"}, {Key: "target", Value: "quiz"}, {Key: "url", Value: "https://example.org/підписка"},
		}}}},
		bson.M{"id": "quiz", "type": "quiz", "questions": bson.A{bson.M{"options": bson.A{"Так", "Ні"}}}, "failure": "Спробуй ще раз."},
		bson.M{"id": "other", "type": "trivia", "text": "Отримати подарунок", "answer": "Київ"},
	}}}}
	Prepare(state)
	blocks := web.List(web.Map(state["studio"])["blocks"])
	first := web.Map(web.List(web.Map(blocks[0])["buttons"])[0])
	if first["label"] != "Продолжить" || first["target"] != "quiz" || first["url"] != "https://example.org/підписка" {
		t.Fatal(first)
	}
	quiz := web.Map(blocks[1])
	options := web.List(web.Map(web.List(quiz["questions"])[0])["options"])
	if options[0] != "Да" || options[1] != "Нет" || quiz["failure"] != "" {
		t.Fatal(quiz)
	}
	other := web.Map(blocks[2])
	if other["id"] != "other" || other["type"] != "message" || !strings.Contains(web.String(other["text"]), "/start") {
		t.Fatal(other)
	}
}

func TestCommandDescription(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		for _, test := range []struct{ description, title, want string }{
			{"Бонусы", "Повідомлення 2", "Бонусы"},
			{"", "Почати", "bonuses"},
			{"Повідомлення 2", "Бонусы", "Бонусы"},
			{"", "Weekly бонусы", "Weekly бонусы"},
		} {
			b := bson.M{"command": "/bonuses", "title": test.title, "description": test.description, "text": "Сделай шаг к выигрышу"}
			if !Block(b, legacy) || b["description"] != test.want || b["title"] != test.title {
				t.Fatal(b)
			}
		}
	}
}

func TestPublicationFields(t *testing.T) {
	for _, b := range []bson.M{
		{"buttons": bson.A{bson.M{"label": "Отримати подарунок"}}},
		{"replyKeyboard": bson.M{"input_field_placeholder": "Введіть слово"}},
		{"questions": bson.A{bson.M{"options": bson.A{"Так", "Ні"}}}},
		{"success": "Ваші бонуси"},
	} {
		if Block(b, false) {
			t.Fatal(b)
		}
	}
	if !Block(bson.M{"text": "Как получить бонус?", "answer": "Київ, Киев", "buttons": bson.A{bson.M{"label": "Начать"}}}, false) {
		t.Fatal("valid Russian copy")
	}
	for _, value := range rules.Replacements {
		if Ukrainian(value) {
			t.Fatal(value)
		}
	}
	if Ukrainian(Validation()) || Ukrainian(rules.Unavailable) || !OldResult("Спробуй ще раз.") {
		t.Fatal("invalid language rules")
	}
}
