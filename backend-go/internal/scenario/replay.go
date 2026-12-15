package scenario

import (
	"math"
	"strconv"
	"strings"
	"time"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"
	"golang.org/x/text/unicode/norm"
)

type machine struct {
	blocks                   map[ID]Block
	commands                 map[string]ID
	revision                 int64
	studio, loyalty          bool
	current                  ID
	history                  []ID
	completed                map[ID]bool
	asking, finished, passed bool
	question, correct        int
	callbacks                map[string]action
	started                  time.Time
	answers                  []Answer
	clicked                  *Button
	completedType            string
}

func newMachine(r Request) (*machine, error) {
	blocks, commands, err := r.EditorState.compile()
	if err != nil {
		return nil, err
	}
	m := &machine{blocks: blocks, commands: commands, studio: len(r.EditorState.Studio.Blocks) > 0,
		revision: r.EditorState.Studio.Revision, loyalty: r.LoyaltyEnabled, completed: map[ID]bool{}}
	for _, id := range r.CompletedQuizzes {
		if blocks[ID(id)].Type == "quiz" {
			m.completed[ID(id)] = true
		}
	}
	for _, id := range r.CompletedTrivia {
		if blocks[ID(id)].Type == "trivia" {
			m.completed[ID(id)] = true
		}
	}
	return m, nil
}

func (u Update) valid() bool {
	return (u.Text == "") != (u.CallbackData == "")
}

func (m *machine) advance(u Update) (Step, error) {
	if !u.valid() {
		return Step{}, ErrInvalid
	}
	m.clicked, m.completedType = nil, ""
	step := m.apply(u)
	step.BlockID = string(m.current)
	return step, nil
}

// Replay accepts one published editorState and one user's ordered updates.
// A successful quiz or trivia step is a reward intent only.
func Replay(r Request) (Result, error) {
	if len(r.Updates) == 0 || len(r.Updates) > 1000 {
		return Result{}, ErrInvalid
	}
	m, err := newMachine(r)
	if err != nil {
		return Result{}, err
	}
	result := Result{Steps: make([]Step, 0, len(r.Updates))}
	for _, u := range r.Updates {
		step, err := m.advance(u)
		if err != nil {
			return Result{}, err
		}
		result.Steps = append(result.Steps, step)
	}
	return result, nil
}

func (m *machine) enter(id ID, remember bool) Step {
	b, ok := m.blocks[id]
	if !ok {
		return Step{Kind: "unavailable"}
	}
	if m.completed[id] {
		m.completedType = b.Type
		return Step{Kind: "already_completed"}
	}
	if remember && m.current != "" && (m.studio && m.current != id || !m.studio && b.Type != "quiz") {
		m.history = append(m.history, m.current)
	}
	m.current = id
	m.started = time.Time{}
	m.answers = nil
	m.finished, m.passed, m.asking = false, false, false
	m.question, m.correct = 0, 0
	m.callbacks = nil
	if b.Type == "quiz" {
		if len(b.Questions) == 0 {
			return Step{Kind: "unavailable"}
		}
		m.asking = true
		m.started = time.Now()
		return m.prompt()
	}
	return Step{Kind: "block"}
}

func (m *machine) prompt() Step {
	index := m.question
	return Step{Kind: "question", QuestionIndex: &index}
}

func (m *machine) command(text string) Step {
	cmd, param, _ := strings.Cut(strings.TrimPrefix(text, "/"), " ")
	cmd, _, _ = strings.Cut(cmd, "@")
	var id ID
	switch {
	case cmd == "help":
		return Step{Kind: "help"}
	case cmd == "loyalty" && m.studio:
		id = "loyalty"
	case cmd == "start":
		param = strings.TrimSpace(param)
		if strings.HasSuffix(param, ":loyalty") {
			param = "loyalty"
		} else if _, target, ok := strings.Cut(param, ":"); ok {
			target, _, _ = strings.Cut(target, ":")
			param = strings.TrimSpace(target)
		} else if !m.studio && param != "loyalty" {
			// A standalone non-numeric legacy /start parameter identifies a source.
			if _, err := strconv.ParseUint(param, 10, 64); err != nil {
				param = ""
			}
		}
		id = ID(param)
		if _, ok := m.blocks[id]; !ok && id != "loyalty" {
			id = "start"
		}
	default:
		id = m.commands[cmd]
		if id == "" {
			return Step{Kind: "ignored"}
		}
	}
	m.history = nil
	if id == "loyalty" {
		m.enter("start", false)
		return Step{Kind: "loyalty"}
	}
	return m.enter(id, false)
}

func (m *machine) apply(update Update) Step {
	text := update.Text
	var a action
	if update.CallbackData != "" {
		if !m.studio || m.current == "" {
			return Step{Kind: "ignored"}
		}
		if m.callbacks == nil {
			m.callbacks = m.actions()
		}
		var ok bool
		a, ok = m.callbacks[update.CallbackData]
		if !ok {
			return Step{Kind: "ignored"}
		}
	} else if strings.HasPrefix(text, "/") {
		return m.command(text)
	}
	if m.current == "" {
		return m.enter("start", false)
	}
	b := m.blocks[m.current]
	if m.asking {
		if a.Type == "answer" {
			return m.answer(b, *a.Index)
		}
		if a.Type == "" {
			q := b.Questions[m.question]
			if m.studio {
				for i, label := range q.Options {
					if label == text {
						return m.answer(b, i)
					}
				}
			} else if text != "⬅️ Назад" {
				for i, button := range q.Buttons {
					if button.Text == text {
						return m.answer(b, i)
					}
				}
			}
		}
	}
	if a.Type == "back" || text == "⬅️ Назад" && b.ID != "start" {
		prev := ID("start")
		if n := len(m.history); n > 0 {
			if !m.studio {
				m.clicked = &Button{ID: "back", Label: "⬅️ Назад"}
			}
			prev = m.history[n-1]
			m.history = m.history[:n-1]
		}
		return m.enter(prev, false)
	}
	if a.Type == "loyalty" || b.ID == "start" && (text == "🎁 СИСТЕМА ЛОЯЛЬНОСТИ" || text == "🎁 СИСТЕМА ЛОЯЛЬНОСТІ") {
		return Step{Kind: "loyalty"}
	}
	if m.finished && m.studio {
		if b.ReturnToStart && (a.Type == "start" || text == "На старт") {
			m.history = nil
			return m.enter("start", false)
		}
		if m.passed && b.SuccessTarget != "" && (a.Type == "continue" || text == "Продолжить" || text == "Продовжити") {
			m.clicked = &Button{ID: ID(b.Type + "_success"), Label: "Продолжить", Target: b.SuccessTarget}
			return m.follow(b.SuccessTarget)
		}
	}
	if m.studio || (!m.asking && b.Type != "trivia") {
		for _, button := range b.Buttons {
			if a.Type == "transition" && button.ID == a.ButtonID {
				m.clicked = &button
				return m.follow(button.Target)
			}
			if a.Type != "" || button.Label != text || m.studio && b.inline(button) {
				continue
			}
			m.clicked = &button
			if button.transition() {
				return m.follow(button.Target)
			}
			if !m.studio && button.Action == "url" {
				return Step{Kind: "link"}
			}
		}
	}
	if m.finished {
		return Step{Kind: "ignored"}
	}
	if b.Type == "trivia" {
		return m.trivia(b, text)
	}
	if m.asking {
		return Step{Kind: "invalid_answer"}
	}
	return Step{Kind: "ignored"}
}

func (m *machine) follow(target ID) Step {
	if target == "loyalty" {
		return Step{Kind: "loyalty"}
	}
	return m.enter(target, true)
}

func (m *machine) answer(b Block, index int) Step {
	q := b.Questions[m.question]
	correct := q.Correct == index
	if !m.studio {
		correct = q.Buttons[index].IsCorrect
	}
	m.answers = append(m.answers, Answer{Index: index, Correct: correct})
	if correct {
		m.correct++
	}
	m.question++
	m.callbacks = nil
	if m.question < len(b.Questions) {
		return m.prompt()
	}
	m.asking, m.finished, m.completed[b.ID] = false, true, true
	passed := m.correct == len(b.Questions)
	m.passed = passed
	step := Step{Kind: "quiz", Success: &passed, Score: &Score{CorrectAnswers: m.correct, TotalQuestions: len(b.Questions),
		Percentage: int(math.Round(float64(m.correct) / float64(len(b.Questions)) * 100))}}
	if !m.studio && b.ReturnToStart {
		answers, started := m.answers, m.started
		m.history = nil
		m.enter("start", false)
		m.answers, m.started = answers, started
	}
	return step
}

func normalized(text string) string {
	lower := cases.Lower(language.Und).String(norm.NFC.String(text))
	return strings.Join(strings.Fields(lower), " ")
}

func (m *machine) trivia(b Block, text string) Step {
	answer := normalized(text)
	passed := false
	for _, variant := range b.Variants {
		if answer != "" && answer == normalized(variant) {
			passed = true
			break
		}
	}
	if passed {
		m.completed[b.ID] = true
		m.finished, m.passed = true, true
		m.callbacks = nil
		if !m.studio {
			m.enter("start", false)
		}
	}
	return Step{Kind: "trivia", Success: &passed}
}
