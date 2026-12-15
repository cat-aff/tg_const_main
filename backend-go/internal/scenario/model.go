// Package scenario replays one user's Telegram events without opening a
// Telegram session, writing statistics or reserving any vouchers.
package scenario

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"
)

type Request struct {
	EditorState      EditorState `json:"editorState"`
	Updates          []Update    `json:"updates"`
	CompletedQuizzes []string    `json:"completedQuizzes"`
	CompletedTrivia  []string    `json:"completedTrivia"`
	LoyaltyEnabled   bool        `json:"loyaltyEnabled"`
}

type Update struct {
	Text         string `json:"text"`
	CallbackData string `json:"callbackData"`
}

type Result struct {
	Steps []Step `json:"steps"`
}

type Step struct {
	BlockID       string `json:"blockId"`
	Kind          string `json:"kind"`
	QuestionIndex *int   `json:"questionIndex,omitempty"`
	Success       *bool  `json:"success,omitempty"`
	*Score
}

type Score struct {
	CorrectAnswers int `json:"correctAnswers"`
	TotalQuestions int `json:"totalQuestions"`
	Percentage     int `json:"percentage"`
}

// IDs were numbers in older snapshots. Do not lose precision by converting
// raw JSON IDs to floating point.
type ID string

func (id *ID) UnmarshalJSON(raw []byte) error {
	if len(raw) > 0 && raw[0] == '"' {
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return err
		}
		*id = ID(value)
		return nil
	}
	if string(raw) == "null" {
		*id = ""
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(raw, &n); err != nil {
		return err
	}
	*id = ID(n.String())
	return nil
}

type EditorState struct {
	Studio struct {
		Revision int64   `json:"revision"`
		Blocks   []Block `json:"blocks"`
	} `json:"studio"`
	Blocks      []Block      `json:"blocks"`
	Connections []Connection `json:"connections"`
}

type Connection struct {
	From struct {
		BlockID  ID `json:"blockId"`
		ButtonID ID `json:"buttonId"`
	} `json:"from"`
	To ID `json:"to"`
}

type Block struct {
	ID                 ID         `json:"id"`
	Type               string     `json:"type"`
	Command            string     `json:"command"`
	Buttons            []Button   `json:"buttons"`
	KeyboardMode       string     `json:"keyboardMode"`
	SystemKeyboardMode string     `json:"systemKeyboardMode"`
	Questions          []Question `json:"questions"`
	Answer             string     `json:"answer"`
	Variants           []string   `json:"correctAnswerVariants"`
	SuccessTarget      ID         `json:"successTarget"`
	ReturnToStart      bool       `json:"returnToStart"`
	LegacyReturn       bool       `json:"returnToStartOnComplete"`
}

type Button struct {
	ID        ID     `json:"id"`
	Label     string `json:"label"`
	Text      string `json:"text"`
	Target    ID     `json:"target"`
	Action    string `json:"action"`
	URL       string `json:"url"`
	Placement string `json:"placement"`
	IsCorrect bool   `json:"isCorrect"`
}

type Question struct {
	Options []string `json:"options"`
	Correct int      `json:"correct"`
	Buttons []Button `json:"buttons"`
}

var validCommand = regexp.MustCompile("^[a-z0-9_]{1,32}$")

var ErrInvalid = errors.New("invalid scenario replay")

// Convert legacy connections and answer buttons once at the snapshot boundary.
func (s EditorState) compile() (map[ID]Block, map[string]ID, error) {
	studio := len(s.Studio.Blocks) > 0
	source := s.Blocks
	if studio {
		source = s.Studio.Blocks
	}
	links := map[[2]ID]ID{}
	for _, c := range s.Connections {
		links[[2]ID{c.From.BlockID, c.From.ButtonID}] = c.To
	}
	blocks := make(map[ID]Block, len(source))
	commands := map[string]ID{}
	for _, b := range source {
		if _, duplicate := blocks[b.ID]; duplicate || b.ID == "" {
			return nil, nil, ErrInvalid
		}
		if !studio {
			b.Buttons = append([]Button(nil), b.Buttons...)
			for i, button := range b.Buttons {
				b.Buttons[i].Label = button.Text
				b.Buttons[i].Target = links[[2]ID{b.ID, button.ID}]
				if strings.TrimSpace(button.URL) != "" {
					b.Buttons[i].Action = "url"
				}
			}
			b.ReturnToStart = b.LegacyReturn
		} else if b.Type == "trivia" {
			b.Variants = nil
			for _, answer := range strings.Split(b.Answer, ",") {
				if strings.TrimSpace(answer) != "" {
					b.Variants = append(b.Variants, answer)
				}
			}
		}
		if command := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(b.Command), "/")); validCommand.MatchString(command) && commands[command] == "" {
			commands[command] = b.ID
		}
		blocks[b.ID] = b
	}
	if _, ok := blocks["start"]; !ok {
		return nil, nil, ErrInvalid
	}
	return blocks, commands, nil
}
