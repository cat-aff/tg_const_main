package scenario

import "brandbot/internal/keyboard"

type action = keyboard.Callback

func (b Block) inline(btn Button) bool {
	if btn.Placement != "" {
		return btn.Placement == "inline"
	}
	return b.KeyboardMode == "inline"
}

func (btn Button) transition() bool {
	return btn.Action == "transition" || btn.Action == "" && btn.Target != "url"
}

// Only matching, currently available callbacks can affect state. URLs,
// Mini Apps and copy buttons produce no transition callback.
func (m *machine) actions() map[string]action {
	b := m.blocks[m.current]
	out := map[string]action{}
	register := func(a action) { out[a.Key(m.revision)] = a }
	for _, button := range b.Buttons {
		if b.inline(button) && button.transition() {
			register(action{Type: "transition", BlockID: b.ID, ButtonID: button.ID, Target: &button.Target})
		}
	}
	mode := b.SystemKeyboardMode
	if mode == "" {
		mode = b.KeyboardMode
	}
	if mode != "inline" {
		return out
	}
	system := func(kind string) { register(action{Type: kind, BlockID: b.ID}) }
	if m.asking {
		q := m.question
		for i := range b.Questions[q].Options {
			register(action{Type: "answer", BlockID: b.ID, Question: &q, Index: &i})
		}
	}
	if b.ID != "start" && (b.Type != "quiz" || m.finished || len(m.history) > 0) {
		system("back")
	}
	if b.ID == "start" && m.loyalty {
		system("loyalty")
	}
	if m.finished && m.passed && b.SuccessTarget != "" {
		system("continue")
	}
	if m.finished && b.ReturnToStart {
		system("start")
	}
	return out
}
