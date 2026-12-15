package scenario

import (
	"errors"
	"testing"
)

func TestCheckpointEveryStep(t *testing.T) {
	req := studioRequest()
	req.Updates = []Update{
		{Text: "/start"}, {CallbackData: play}, {CallbackData: firstA}, {CallbackData: firstA},
		{CallbackData: secondB}, {CallbackData: next}, {Text: "/start ref:q"},
	}
	expected := run(t, req, "block:start", "question:q", "question:q", "ignored:q", "quiz:q", "block:end", "already_completed:end")
	var previous checkpoint
	for i, event := range req.Updates {
		m, err := newMachine(req)
		if err != nil {
			t.Fatal(err)
		}
		if err = m.restore(previous, "v1"); err != nil {
			t.Fatal(err)
		}
		actual, err := m.advance(event)
		if err != nil || actual.Kind != expected[i].Kind || actual.BlockID != expected[i].BlockID {
			t.Fatalf("step %d: %+v, %v", i, actual, err)
		}
		if actual.Kind == "quiz" && actual.Percentage != 100 {
			t.Fatal("score lost across checkpoints")
		}
		previous = m.save(sessionKey{}, "v1", int64(i))
	}
}

func TestCheckpointBounds(t *testing.T) {
	m, err := newMachine(studioRequest())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []checkpoint{
		{Current: "missing"}, {Current: "q", Asking: true, Question: -1},
		{Current: "q", Asking: true, Question: 2}, {Asking: true},
	} {
		if !errors.Is(m.restore(c, ""), ErrInvalid) {
			t.Errorf("restored invalid checkpoint: %+v", c)
		}
	}
	for range 500 {
		m.history = append(m.history, "start")
	}
	m.history = append(m.history, "end")
	saved := m.save(sessionKey{}, "v1", 1)
	if len(saved.History) != 256 || saved.History[255] != "end" {
		t.Fatal("wrong history window")
	}
}
