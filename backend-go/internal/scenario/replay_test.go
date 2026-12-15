package scenario

import (
	"encoding/json"
	"testing"
)

// Captured from the actual JS createStudioRuntime.keyboard at revision 4.
// Recomputing these strings in the tests would conceal wire incompatibilities.
const (
	play    = "bb:_BvJAo6rovlzhx5mTfZ2LEibgUsh4MWFWs8M27EPnEo"
	firstA  = "bb:-92GfmIE5cN6RGg7A1SqR5_L_84V5UjOtP_gzZmVbhk"
	secondB = "bb:wKWmgn1O9nvwkQdZBtMd83hMOH93fNwl1-Nvx6OVsGY"
	next    = "bb:UQPO6mmwDIJHuXRp4e_eeNqHLNAm8B3uCU0snK0oT_k"
	restart = "bb:WpsfR2dVf7sNYbGxsMNTUFinZ90ykffxkTzJP5QCq2k"
)

func studioRequest() Request {
	var r Request
	r.EditorState.Studio.Revision = 4
	r.EditorState.Studio.Blocks = []Block{
		{ID: "start", Type: "start", Buttons: []Button{
			{ID: "go", Label: "Play", Target: "q", Placement: "inline"},
			{ID: "guess", Label: "Answer", Target: "t"},
			{ID: "bonus", Label: "Rewards", Target: "loyalty"},
		}},
		{ID: "q", Type: "quiz", Questions: []Question{{Options: []string{"A", "B"}, Correct: 0}, {Options: []string{"A", "B"}, Correct: 1}}, SystemKeyboardMode: "inline", SuccessTarget: "end", ReturnToStart: true},
		{ID: "t", Type: "trivia", Answer: "Test,  ЙОД   МІСТО, Café", SuccessTarget: "end"},
		{ID: "end", Type: "message", Command: "/finish"},
	}
	return r
}

func run(t *testing.T, req Request, expected ...string) []Step {
	t.Helper()
	res, err := Replay(req)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Steps) != len(expected) {
		t.Fatal(res.Steps)
	}
	for i, s := range res.Steps {
		if got := s.Kind + ":" + s.BlockID; got != expected[i] {
			t.Fatalf("step %d: got %s, expected %s", i, got, expected[i])
		}
	}
	return res.Steps
}

func TestStudioCallbacks(t *testing.T) {
	r := studioRequest()
	r.Updates = []Update{{Text: "/start"}, {CallbackData: play}, {CallbackData: play}, {CallbackData: secondB}, {CallbackData: firstA}, {CallbackData: firstA}, {CallbackData: secondB}, {CallbackData: next}, {CallbackData: next}, {Text: "/start"}, {CallbackData: play}}
	s := run(t, r, "block:start", "question:q", "ignored:q", "ignored:q", "question:q", "ignored:q", "quiz:q", "block:end", "ignored:end", "block:start", "already_completed:start")
	if *s[1].QuestionIndex != 0 || *s[4].QuestionIndex != 1 || !*s[6].Success || s[6].Percentage != 100 || s[6].CorrectAnswers != 2 {
		t.Fatal(s)
	}
	r.EditorState.Studio.Revision++
	r.Updates = r.Updates[:2]
	run(t, r, "block:start", "ignored:start")
}

func TestFailedQuiz(t *testing.T) {
	r := studioRequest()
	r.Updates = []Update{{Text: "/start campaign:q"}, {Text: "invalid"}, {Text: "A"}, {Text: "A"}, {CallbackData: next}, {CallbackData: restart}}
	s := run(t, r, "question:q", "invalid_answer:q", "question:q", "quiz:q", "ignored:q", "block:start")
	if *s[3].Success || s[3].Percentage != 50 || s[3].TotalQuestions != 2 {
		t.Fatal(s)
	}
}

func TestStudioTrivia(t *testing.T) {
	for _, answer := range []string{" йод\t Місто ", "cafe\u0301", "TEST"} {
		r := studioRequest()
		r.Updates = []Update{{Text: "/start"}, {Text: "Answer"}, {Text: "no"}, {Text: answer}, {Text: "Продовжити"}, {Text: "Продолжить"}, {Text: "/start t"}}
		s := run(t, r, "block:start", "block:t", "trivia:t", "trivia:t", "ignored:t", "block:end", "already_completed:end")
		if *s[2].Success || !*s[3].Success {
			t.Fatal(s)
		}
	}
}

func TestSystemButtonsOnlyMatchRussian(t *testing.T) {
	r := studioRequest()
	r.Updates = []Update{{Text: "/start"}, {Text: "🎁 СИСТЕМА ЛОЯЛЬНОСТІ"}, {Text: "🎁 СИСТЕМА ЛОЯЛЬНОСТИ"}}
	run(t, r, "block:start", "ignored:start", "loyalty:start")
}

func TestNavigation(t *testing.T) {
	r := studioRequest()
	r.CompletedQuizzes = []string{"q"}
	r.CompletedTrivia = []string{"t"}
	r.Updates = []Update{{Text: "first message"}, {Text: "Answer"}, {Text: "Rewards"}, {CallbackData: play}, {Text: "/finish"}, {Text: "⬅️ Назад"}, {Text: "/help"}, {Text: "/loyalty"}, {Text: "/start source:loyalty"}}
	run(t, r, "block:start", "already_completed:start", "loyalty:start", "already_completed:start", "block:end", "block:start", "help:start", "loyalty:start", "loyalty:start")
}

func TestLegacyIDsAndAnswers(t *testing.T) {
	var req Request
	if err := json.Unmarshal([]byte(`{"editorState":{"blocks":[
 {"id":"start","buttons":[{"id":7,"text":"Play"},{"id":"link","text":"Website","url":"https://example.test"}]},
 {"id":22,"type":"quiz","returnToStartOnComplete":true,"questions":[{"buttons":[{"text":"Так","isCorrect":true}]}]}],
 "connections":[{"from":{"blockId":"start","buttonId":"7"},"to":22}]},
 "updates":[{"text":"/start"},{"text":"Website"},{"text":"Play"},{"text":"Так"},{"text":"Play"}]}`), &req); err != nil {
		t.Fatal(err)
	}
	steps := run(t, req, "block:start", "link:start", "question:22", "quiz:start", "already_completed:start")
	if !*steps[3].Success {
		t.Fatal(steps)
	}
}
func TestInvalidReplay(t *testing.T) {
	r := studioRequest()
	for _, events := range [][]Update{nil, {{}}, {{Text: "a", CallbackData: play}}, make([]Update, 1001)} {
		r.Updates = events
		if _, err := Replay(r); err != ErrInvalid {
			t.Fatal(err)
		}
	}
	r.Updates = []Update{{Text: "/start"}}
	r.EditorState.Studio.Blocks = append(r.EditorState.Studio.Blocks, r.EditorState.Studio.Blocks[0])
	if _, err := Replay(r); err != ErrInvalid {
		t.Fatal(err)
	}
}
