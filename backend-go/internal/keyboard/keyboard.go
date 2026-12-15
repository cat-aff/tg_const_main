// Package keyboard generates Telegram button layouts for published Studio blocks.
package keyboard

import (
	"errors"
	"regexp"
	"strings"
)

var ErrInvalid = errors.New("invalid keyboard")
var emojiID = regexp.MustCompile("^[0-9]+$")

type Request struct {
	Block    Block   `json:"block"`
	Revision int64   `json:"revision"`
	Options  Options `json:"options"`
}

type Options struct {
	Back          bool `json:"back"`
	Loyalty       bool `json:"loyalty"`
	QuestionIndex *int `json:"questionIndex"`
	OnComplete    bool `json:"onComplete"`
	Succeeded     bool `json:"succeeded"`
}

type Block struct {
	ID                 ID             `json:"id"`
	Buttons            []Button       `json:"buttons"`
	Questions          []Question     `json:"questions"`
	KeyboardMode       string         `json:"keyboardMode"`
	SystemKeyboardMode string         `json:"systemKeyboardMode"`
	KeyboardColumns    int            `json:"keyboardColumns"`
	ReplyColumns       *int           `json:"replyColumns"`
	InlineColumns      *int           `json:"inlineColumns"`
	ReplyKeyboard      map[string]any `json:"replyKeyboard"`
	SuccessTarget      ID             `json:"successTarget"`
	ReturnToStart      bool           `json:"returnToStart"`
}

type Question struct {
	Options []string `json:"options"`
}

type Button struct {
	ID                 ID              `json:"id"`
	Label              string          `json:"label"`
	Placement          string          `json:"placement"`
	Action             string          `json:"action"`
	Target             ID              `json:"target"`
	URL                string          `json:"url"`
	Style              string          `json:"style"`
	EmojiID            string          `json:"icon_custom_emoji_id"`
	Value              string          `json:"value"`
	LoginBot           string          `json:"loginBot"`
	ForwardText        string          `json:"forwardText"`
	RequestWriteAccess bool            `json:"requestWriteAccess"`
	Query              string          `json:"query"`
	ChatTypes          map[string]bool `json:"chatTypes"`
	Referral           *Referral       `json:"referral"`
}

type Payload = map[string]any

type Result struct {
	Keyboard       [][]Payload         `json:"keyboard"`
	InlineKeyboard [][]Payload         `json:"inlineKeyboard"`
	ReplyOptions   map[string]any      `json:"replyOptions"`
	Callbacks      map[string]Callback `json:"callbacks,omitempty"`
}

func rows(buttons []Payload, specific *int, width int) [][]Payload {
	if specific != nil {
		width = *specific
	}
	if width < 1 || width > 8 {
		width = 2
	}
	result := make([][]Payload, 0, (len(buttons)+width-1)/width)
	for len(buttons) > 0 {
		n := min(len(buttons), width)
		result = append(result, buttons[:n:n])
		buttons = buttons[n:]
	}
	return result
}

func (b Button) action() string {
	if b.Action != "" {
		return b.Action
	}
	if b.Target == "url" {
		return "url"
	}
	return "transition"
}

func (b Button) payload(block Block, register func(Callback) string) (Payload, bool, error) {
	data := Payload{"text": b.Label}
	switch b.Style {
	case "primary", "success", "danger":
		data["style"] = b.Style
	}
	if emojiID.MatchString(b.EmojiID) {
		data["icon_custom_emoji_id"] = b.EmojiID
	}
	action := b.action()
	inline := b.Placement == "inline" || b.Placement == "" && block.KeyboardMode == "inline" || action != "transition" && action != "web_app"
	switch action {
	case "transition":
		if inline {
			data["callback_data"] = register(Callback{Type: action, BlockID: block.ID, ButtonID: b.ID, Target: &b.Target})
		}
	case "disabled":
		data["callback_data"] = register(Callback{Type: action})
	case "url":
		if b.Referral != nil {
			data["url"] = b.Referral.link(b.URL)
		} else {
			data["url"] = address(b.URL, true)
		}
	case "web_app":
		data[action] = Payload{"url": httpsURL(b.URL)}
	case "copy_text":
		data[action] = Payload{"text": b.Value}
	case "login_url":
		login := Payload{"url": httpsURL(b.URL)}
		if b.LoginBot != "" {
			login["bot_username"] = strings.TrimPrefix(b.LoginBot, "@")
		}
		if b.ForwardText != "" {
			login["forward_text"] = b.ForwardText
		}
		if b.RequestWriteAccess {
			login["request_write_access"] = true
		}
		data[action] = login
	case "switch_inline_query_chosen_chat":
		selection := Payload{"query": b.Query}
		for _, k := range []string{"allow_user_chats", "allow_bot_chats", "allow_group_chats", "allow_channel_chats"} {
			if b.ChatTypes[k] {
				selection[k] = true
			}
		}
		data[action] = selection
	case "switch_inline_query", "switch_inline_query_current_chat":
		data[action] = b.Query
	default:
		return nil, false, ErrInvalid
	}
	return data, inline, nil
}

func Build(input Request) (Result, error) {
	block, opts := input.Block, input.Options
	if block.ID == "" {
		return Result{}, ErrInvalid
	}
	var result Result
	register := func(action Callback) string {
		if result.Callbacks == nil {
			result.Callbacks = make(map[string]Callback)
		}
		key := action.Key(input.Revision)
		result.Callbacks[key] = action
		return key
	}
	var reply, inline []Payload
	systemInline := block.SystemKeyboardMode == "inline" || block.SystemKeyboardMode == "" && block.KeyboardMode == "inline"
	system := func(label, kind string, index *int) {
		data := Payload{"text": label}
		if systemInline {
			action := Callback{Type: kind, BlockID: block.ID}
			if index != nil {
				action.Question = opts.QuestionIndex
				action.Index = index
			}
			data["callback_data"] = register(action)
			inline = append(inline, data)
		} else {
			reply = append(reply, data)
		}
	}
	if q := opts.QuestionIndex; q != nil {
		if *q < 0 || *q >= len(block.Questions) {
			return Result{}, ErrInvalid
		}
		for i, label := range block.Questions[*q].Options {
			system(label, "answer", &i)
		}
	}
	for _, b := range block.Buttons {
		data, isInline, err := b.payload(block, register)
		if err != nil {
			return Result{}, err
		}
		if isInline {
			inline = append(inline, data)
		} else {
			reply = append(reply, data)
		}
	}
	if opts.Back {
		system("⬅️ Назад", "back", nil)
	}
	if opts.Loyalty {
		system("🎁 СИСТЕМА ЛОЯЛЬНОСТИ", "loyalty", nil)
	}
	if opts.OnComplete && opts.Succeeded && block.SuccessTarget != "" {
		system("Продолжить", "continue", nil)
	}
	if opts.OnComplete && block.ReturnToStart {
		system("На старт", "start", nil)
	}
	prefs := block.ReplyKeyboard
	if prefs == nil {
		prefs = map[string]any{}
	}
	result.Keyboard = rows(reply, block.ReplyColumns, block.KeyboardColumns)
	result.InlineKeyboard = rows(inline, block.InlineColumns, block.KeyboardColumns)
	result.ReplyOptions = prefs
	return result, nil
}
