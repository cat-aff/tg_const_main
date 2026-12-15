package telegram

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"brandbot/internal/keyboard"
)

func TestPlanMixedKeyboards(t *testing.T) {
	var request PlanRequest
	if err := json.Unmarshal([]byte(`{
 "html":"<i>Привіт</i>",
 "files":[{"filename":"фото.jpg","mimetype":"image/jpeg"}],
 "keyboard":[[{"text":"Далі"}]],
 "inlineKeyboard":[[{"text":"Перейти","url":"https://example.org"}]],
 "replyOptions":{"resize_keyboard":false,"one_time_keyboard":false,"selective":true,"is_persistent":"bad","force_reply":true}
 }`), &request); err != nil {
		t.Fatal(err)
	}
	placeholder := strings.Repeat("😀", 64)
	request.ReplyOptions["input_field_placeholder"] = " " + placeholder + "x "
	plan := Plan(request)
	if len(plan.Operations) != 3 || len(plan.Fallback) != 2 {
		t.Fatalf("bad plan %+v", plan)
	}
	reply, photo, force := plan.Operations[0], plan.Operations[1], plan.Operations[2]
	wantReply := keyboard.Payload{"keyboard": request.Keyboard, "resize_keyboard": false, "one_time_keyboard": false, "selective": true, "input_field_placeholder": placeholder}
	if reply.Text != "Клавиатура" || !reflect.DeepEqual(reply.Options.ReplyMarkup, wantReply) {
		t.Fatalf("bad reply %+v", reply)
	}
	if photo.Method != "replyWithPhoto" || photo.Options.Caption != request.HTML || photo.TimeoutMS != 15000 || photo.Options.ParseMode != "HTML" || !reflect.DeepEqual(photo.Options.ReplyMarkup, keyboard.Payload{"inline_keyboard": request.InlineKeyboard}) {
		t.Fatalf("bad photo %+v", photo)
	}
	if force.Text != "Напишите ответ" || !reflect.DeepEqual(force.Options.ReplyMarkup, keyboard.Payload{"force_reply": true, "selective": true, "input_field_placeholder": placeholder}) {
		t.Fatalf("bad force %+v", force)
	}
	if plan.Fallback[0].Method != "reply" || plan.Fallback[0].Text != request.HTML || !reflect.DeepEqual(plan.Fallback[0].Options.ReplyMarkup, photo.Options.ReplyMarkup) || !reflect.DeepEqual(plan.Fallback[1], force) {
		t.Fatalf("bad fallback %+v", plan.Fallback)
	}
}

func TestPlanCaptionLimit(t *testing.T) {
	request := PlanRequest{Files: []File{{"a.mp4", "video/mp4"}}, HTML: "<b>" + strings.Repeat("🎁", 511) + "&amp;&lt;</b>", RemoveReply: true}
	plan := Plan(request)
	if len(plan.Operations) != 1 || plan.Operations[0].Method != "replyWithVideo" || plan.Operations[0].Options.Caption != request.HTML || plan.Operations[0].Options.ReplyMarkup["remove_keyboard"] != true {
		t.Fatal("valid 1024-unit caption rejected")
	}
	request.HTML += "x"
	plan = Plan(request)
	if len(plan.Operations) != 2 || plan.Operations[0].Options.ParseMode != "" || plan.Operations[0].Options.Caption != "" || plan.Operations[0].Options.ReplyMarkup != nil || !reflect.DeepEqual(plan.Operations[1:], plan.Fallback) {
		t.Fatal("1025-unit caption must be separate")
	}
}

func TestPlanBatches(t *testing.T) {
	files := []File{{"p.jpg", "image/jpeg"}}
	for range 10 {
		files = append(files, File{"v.mp4", "video/mp4"})
	}
	files = append(files, File{"song", "audio/ogg"}, File{"doc", "application/pdf"}, File{"unknown", ""}, File{"etc", "audio/wav"}, File{"file", "application/binary"})
	plan := Plan(PlanRequest{Files: files})
	want := []struct {
		method         string
		count, timeout int
	}{
		{"replyWithMediaGroup", 10, 20000}, {"replyWithVideo", 1, 15000}, {"replyWithAudio", 1, 15000}, {"replyWithMediaGroup", 2, 20000}, {"replyWithAudio", 1, 15000}, {"replyWithDocument", 1, 15000}}
	if len(plan.Operations) != len(want) || len(plan.Fallback) != 1 || plan.Fallback[0].Text != "Выберите действие" {
		t.Fatalf("bad batches %+v", plan)
	}
	for i, w := range want {
		op := plan.Operations[i]
		if op.Method != w.method || len(op.Media) != w.count || op.TimeoutMS != w.timeout || op.Options.ReplyMarkup != nil {
			t.Fatalf("batch %d: %+v", i, op)
		}
	}
	if plan.Operations[0].Media[0].Type != "photo" || plan.Operations[0].Media[1].Type != "video" {
		t.Fatal("lost order")
	}
}

func TestPlanInvalidPathsAndLongMessage(t *testing.T) {
	request := PlanRequest{HTML: "<b>" + strings.Repeat("x", 4095) + "🎁&amp;</b>", RemoveReply: true}
	for _, name := range []string{"", ".", "..", "../x", "..\\x", "/x", "C:x", "a\x00b"} {
		request.Files = append(request.Files, File{name, "image/png"})
	}
	plan := Plan(request)
	if len(plan.Fallback) != 0 || len(plan.Operations) != 2 {
		t.Fatal("invalid files must not be used")
	}
	first, last := plan.Operations[0], plan.Operations[1]
	if first.Method != "reply" || first.TimeoutMS != 10000 || first.Options.ReplyMarkup != nil || last.Text != "<b>🎁&amp;</b>" || last.Options.ReplyMarkup["remove_keyboard"] != true {
		t.Fatal("markup must attach only to last split")
	}
}

func TestPlanForceAndRemove(t *testing.T) {
	request := PlanRequest{RemoveReply: true, Result: keyboard.Result{ReplyOptions: keyboard.Payload{"force_reply": true, "selective": false, "input_field_placeholder": " "}}}
	plan := Plan(request)
	if len(plan.Operations) != 2 || plan.Operations[0].Text != "Клавиатура" || plan.Operations[1].Text != "Напишите ответ" || len(plan.Operations[1].Options.ReplyMarkup) != 1 {
		t.Fatalf("bad force plan %+v", plan)
	}
	request.Result = keyboard.Result{Keyboard: [][]keyboard.Payload{{{"text": "x"}}}}
	plan = Plan(request)
	if len(plan.Operations) != 1 || plan.Operations[0].Options.ReplyMarkup["resize_keyboard"] != true {
		t.Fatalf("bad reply defaults %+v", plan)
	}
}
