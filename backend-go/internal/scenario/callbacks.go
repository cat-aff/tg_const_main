package scenario

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
)

// Field order is part of the callback protocol used by telegramScenario.js.
// In particular, index 0 must be serialized, not omitted.
type action struct {
	Type     string `json:"type"`
	BlockID  ID     `json:"blockId"`
	ButtonID ID     `json:"buttonId,omitempty"`
	Target   *ID    `json:"target,omitempty"`
	Question *int   `json:"questionIndex,omitempty"`
	Index    *int   `json:"index,omitempty"`
}

func (a action) key(revision int64) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	// All fields contain only primitive JSON values.
	_ = enc.Encode([2]any{revision, a})
	digest := sha256.Sum256(bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}))
	return "bb:" + base64.RawURLEncoding.EncodeToString(digest[:])
}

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
	register := func(a action) { out[a.key(m.revision)] = a }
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
