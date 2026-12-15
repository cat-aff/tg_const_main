package keyboard

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
)

func compareJSON(t *testing.T, input, expected string) {
	t.Helper()
	var req Request
	if err := json.Unmarshal([]byte(input), &req); err != nil {
		t.Fatal(err)
	}
	result, err := Build(req)
	if err != nil {
		t.Fatal(err)
	}
	var want Result
	if err := json.Unmarshal([]byte(expected), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(result, want) {
		got, _ := json.Marshal(result)
		t.Errorf("got %s, want %s", got, expected)
	}
}

// Captured from createStudioRuntime.keyboard in backend/telegramScenario.js.
// The hashes must match exactly for previously sent Telegram messages.
func TestNodeCallbacks(t *testing.T) {
	compareJSON(t, `{
   "revision":4,
   "block":{"id":"q","replyColumns":1,"inlineColumns":3,"systemKeyboardMode":"inline",
     "questions":[{"options":["A","B"]}],
     "buttons":[{"id":"go","label":"Play","target":"q","placement":"inline"},{"id":"button","label":"Stop","action":"disabled"}],
     "successTarget":"end","returnToStart":true},
   "options":{"back":true,"loyalty":true,"questionIndex":0,"onComplete":true,"succeeded":true}
 }`, `{
   "keyboard":[], "replyOptions":{},
 "callbacks":{
   "bb:-92GfmIE5cN6RGg7A1SqR5_L_84V5UjOtP_gzZmVbhk":{"type":"answer","blockId":"q","questionIndex":0,"index":0},
   "bb:Ex82saKW0T7nNmM5t9l8zci7weypmd9lk_BmgOrS4eI":{"type":"answer","blockId":"q","questionIndex":0,"index":1},
   "bb:w6XzvpTgNj700lS9elpiiefHwGLvo20kWw76Cfl96Mc":{"type":"transition","blockId":"q","buttonId":"go","target":"q"},
   "bb:ijoYIE85_7toDUyoZJGj0tSIOFqDk5b5QILGgLbJiXo":{"type":"disabled"},
   "bb:u9RJ8KWi8ys3xD1wNVV_oSqCbZW2t5g6yOrRCP4gcLE":{"type":"back","blockId":"q"},
   "bb:vXb_XXB9OdaZbBdbVw2UkCcCsSy6xR_paxZwosuNLo8":{"type":"loyalty","blockId":"q"},
   "bb:UQPO6mmwDIJHuXRp4e_eeNqHLNAm8B3uCU0snK0oT_k":{"type":"continue","blockId":"q"},
   "bb:WpsfR2dVf7sNYbGxsMNTUFinZ90ykffxkTzJP5QCq2k":{"type":"start","blockId":"q"}
 },
   "inlineKeyboard":[
    [{"text":"A","callback_data":"bb:-92GfmIE5cN6RGg7A1SqR5_L_84V5UjOtP_gzZmVbhk"},
     {"text":"B","callback_data":"bb:Ex82saKW0T7nNmM5t9l8zci7weypmd9lk_BmgOrS4eI"},
     {"text":"Play","callback_data":"bb:w6XzvpTgNj700lS9elpiiefHwGLvo20kWw76Cfl96Mc"}],
    [{"text":"Stop","callback_data":"bb:ijoYIE85_7toDUyoZJGj0tSIOFqDk5b5QILGgLbJiXo"},
     {"text":"⬅️ Назад","callback_data":"bb:u9RJ8KWi8ys3xD1wNVV_oSqCbZW2t5g6yOrRCP4gcLE"},
     {"text":"🎁 СИСТЕМА ЛОЯЛЬНОСТИ","callback_data":"bb:vXb_XXB9OdaZbBdbVw2UkCcCsSy6xR_paxZwosuNLo8"}],
    [{"text":"Продолжить","callback_data":"bb:UQPO6mmwDIJHuXRp4e_eeNqHLNAm8B3uCU0snK0oT_k"},
     {"text":"На старт","callback_data":"bb:WpsfR2dVf7sNYbGxsMNTUFinZ90ykffxkTzJP5QCq2k"}]
   ]
 }`)
}

func TestMixedKeyboard(t *testing.T) {
	compareJSON(t, `{
   "block":{"id":123,"keyboardMode":"inline","systemKeyboardMode":"reply",
     "replyKeyboard":{"one_time_keyboard":true,"resize_keyboard":false},"replyColumns":1,
     "questions":[{"options":["А"]}],
     "buttons":[
       {"id":5,"label":"Перейти","placement":"reply","target":6,"style":"success","icon_custom_emoji_id":"001"},
       {"label":"Играть","action":"web_app","placement":"reply","url":"https://EXAMPLE.test:443"},
       {"label":"Сайт","target":"url","placement":"reply","url":"http://example.test","icon_custom_emoji_id":"-1","style":"invalid"},
       {"label":"Открыть","action":"web_app","url":"https://example.test/app","style":"primary"},
       {"label":"Чат","action":"url","url":"tg://user?id=42"}
     ],"successTarget":"win","returnToStart":true},
   "options":{"onComplete":true,"questionIndex":0}
 }`, `{
   "keyboard":[[{"text":"А"}],[{"text":"Перейти","style":"success","icon_custom_emoji_id":"001"}],
              [{"text":"Играть","web_app":{"url":"https://example.test/"}}],[{"text":"На старт"}]],
   "inlineKeyboard":[[{"text":"Сайт","url":"http://example.test/"},{"text":"Открыть","web_app":{"url":"https://example.test/app"},"style":"primary"}],
                     [{"text":"Чат","url":"tg://user?id=42"}]],
   "replyOptions":{"one_time_keyboard":true,"resize_keyboard":false}
 }`)
}

func TestInlineActions(t *testing.T) {
	compareJSON(t, `{
  "block":{"id":"start","keyboardColumns":3,"buttons":[
    {"label":"Copy","action":"copy_text","value":"Вітаю!","style":"danger"},
    {"label":"Login","action":"login_url","url":"https://login.test","loginBot":"@bot","forwardText":"Login now","requestWriteAccess":true},
    {"label":"Switch","action":"switch_inline_query","query":"abc"},
    {"label":"Here","action":"switch_inline_query_current_chat"},
    {"label":"Choose","action":"switch_inline_query_chosen_chat","query":"hello",
      "chatTypes":{"allow_group_chats":true,"allow_bot_chats":false,"invalid":true}}
  ]}
 }`, `{
   "keyboard":[], "replyOptions":{},
   "inlineKeyboard":[
     [{"text":"Copy","copy_text":{"text":"Вітаю!"},"style":"danger"},
      {"text":"Login","login_url":{"url":"https://login.test/","bot_username":"bot","forward_text":"Login now","request_write_access":true}},
      {"text":"Switch","switch_inline_query":"abc"}],
     [{"text":"Here","switch_inline_query_current_chat":""},
      {"text":"Choose","switch_inline_query_chosen_chat":{"query":"hello","allow_group_chats":true}}]
   ]
 }`)
}

func TestEmptyAndInvalid(t *testing.T) {
	compareJSON(t, `{"block":{"id":"abc"}}`, `{"keyboard":[],"inlineKeyboard":[],"replyOptions":{}}`)
	compareJSON(t, `{"block":{"id":"abc","replyColumns":9,"keyboardColumns":1},"options":{"back":true,"loyalty":true}}`,
		`{"keyboard":[[{"text":"⬅️ Назад"},{"text":"🎁 СИСТЕМА ЛОЯЛЬНОСТИ"}]],"inlineKeyboard":[],"replyOptions":{}}`)
	for _, input := range []string{
		`{}`,
		`{"block":{"id":"a","buttons":[{"action":"bad"}]}}`,
		`{"block":{"id":"a"},"options":{"questionIndex":0}}`,
		`{"block":{"id":"a","questions":[{}]},"options":{"questionIndex":-1}}`,
	} {
		var req Request
		if err := json.Unmarshal([]byte(input), &req); err != nil {
			t.Fatal(err)
		}
		if _, err := Build(req); !errors.Is(err, ErrInvalid) {
			t.Errorf("Build(%s) got %v", input, err)
		}
	}
}

func TestCallbackEncoding(t *testing.T) {
	compareJSON(t, `{
  "block":{"id":12,"keyboardMode":"inline","buttons":[{"id":"<>&\u2028\\u2029","target":null,"label":"X"}]},
  "revision":10
 }`, `{
   "keyboard":[], "replyOptions":{},
   "inlineKeyboard":[[{"text":"X","callback_data":"bb:7KvSvbdUyhAEPSPR1b0KRLhHZCIwVffOjT-86xnyQkM"}]],
   "callbacks":{"bb:7KvSvbdUyhAEPSPR1b0KRLhHZCIwVffOjT-86xnyQkM":{"type":"transition","blockId":"12","buttonId":"<>&\u2028\\u2029","target":""}}
 }`)
	var req Request
	if err := json.Unmarshal([]byte(`{"block":{"id":true}}`), &req); err == nil {
		t.Error("accepted boolean ID")
	}
}
