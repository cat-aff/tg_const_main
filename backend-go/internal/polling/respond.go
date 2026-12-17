package polling

import (
	"context"
	"fmt"
	"time"

	"brandbot/internal/keyboard"
	"brandbot/internal/scenario"
	"brandbot/internal/studio"
	"brandbot/internal/telegram"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const help = "🤖 Помощь по использованию бота:\n\n📱 Как использовать:\n• Используйте кнопки для навигации\n• Нажимайте на кнопки вместо ввода текста\n• Кнопка \"Назад\" вернет вас к предыдущему блоку\n\n🔗 Кнопки со ссылками:\n• Если кнопка содержит ссылку, она откроется в браузере\n\n📊 Квизы:\n• Отвечайте на вопросы, выбирая правильные варианты\n• За правильные ответы вы можете получить промокоды\n\n💡 Советы:\n• Не вводите текст вручную - используйте кнопки\n• Если заблудились, нажмите /start для возврата в начало"

func (w *worker) format(text string, formatted bool) string {
	return telegram.Format(telegram.FormatRequest{Text: text, Formatted: formatted, Legacy: !w.studio}).HTML
}
func (w *worker) files(assets []asset, legacy []telegram.File) []telegram.File {
	if !w.studio {
		return w.tg.Available(legacy)
	}
	files := make([]telegram.File, 0, len(assets))
	for _, a := range assets {
		files = append(files, telegram.File{Filename: a.Filename, Mimetype: a.Type})
	}
	return w.tg.Available(files)
}
func (w *worker) navigation(b *block, opts keyboard.Options) (keyboard.Result, error) {
	if w.studio {
		return keyboard.Build(keyboard.Request{Revision: w.revision, Block: b.Block, Options: opts})
	}
	var result keyboard.Result
	buttons := b.LegacyButtons
	if q := opts.QuestionIndex; q != nil {
		buttons = b.Questions[*q].Buttons
	}
	for i, button := range buttons {
		if i%2 == 0 {
			result.Keyboard = append(result.Keyboard, []keyboard.Payload{})
		}
		result.Keyboard[i/2] = append(result.Keyboard[i/2], keyboard.Payload{"text": button.Text})
	}
	if b.Type != "quiz" && b.ID != "start" {
		result.Keyboard = append(result.Keyboard, []keyboard.Payload{{"text": "⬅️ Назад"}})
	}
	if opts.Loyalty {
		result.Keyboard = append(result.Keyboard, []keyboard.Payload{{"text": "🎁 СИСТЕМА ЛОЯЛЬНОСТИ"}})
	}
	return result, nil
}
func (w *worker) respond(ctx context.Context, e scenario.Event, d *scenario.Delivery) error {
	step := d.Step
	var promoKind, promoID string
	var upload *telegram.Attachment
	b := w.blocks[step.BlockID]
	send := func(html string, files []telegram.File, layout keyboard.Result, manage bool) error {
		remove := manage && d.ReplyVisible && len(layout.Keyboard) == 0
		req := telegram.PlanRequest{Result: layout, HTML: html, Files: files, RemoveReply: remove}
		plan := telegram.PlanFileID(req, promoKind, promoID)
		if upload != nil {
			plan = telegram.PlanAttachment(req, promoKind, upload)
		}
		if err := w.tg.Send(ctx, w.token, e.ChatID, plan); err != nil {
			return err
		}
		if manage {
			d.ReplyVisible = len(layout.Keyboard) > 0
		}
		return nil
	}
	plain := func(text string) error { return send(text, nil, keyboard.Result{}, false) }
	switch step.Kind {
	case "ignored":
		if e.Update.CallbackData != "" {
			return nil
		}
		return plain("Выберите действие на клавиатуре или отправьте /start.")
	case "invalid_answer":
		return plain("Пожалуйста, выберите один из предложенных вариантов ответа")
	case "help":
		if b != nil && !w.studio {
			n, _ := w.navigation(b, keyboard.Options{Loyalty: b.ID == "start" && e.LoyaltyEnabled})
			return send(help, nil, n, false)
		}
		return plain(help)
	case "already_completed":
		if d.CompletedType == "trivia" {
			return plain("Вы уже прошли эту викторину.")
		}
		return plain("Вы уже прошли этот квиз.")
	case "unavailable":
		return plain("Этот блок недоступен. Попробуйте /start.")
	case "link":
		if d.Button == nil {
			return nil
		}
		return send("🔗 "+telegram.EscapeHTML(d.Button.Label), nil, keyboard.Result{InlineKeyboard: [][]keyboard.Payload{{{"text": d.Button.Label, "url": d.Button.URL}}}}, false)
	}
	if b == nil {
		return scenario.ErrInvalid
	}
	opts := keyboard.Options{Back: b.ID != "start" && (b.Type != "quiz" || d.Back), Loyalty: b.ID == "start" && e.LoyaltyEnabled, QuestionIndex: step.QuestionIndex}
	html := w.format(b.Text, b.TextFormatted)
	if !w.studio {
		html = w.format(b.Message, false)
	}
	files := w.files(b.Assets, b.MediaFiles)
	switch step.Kind {
	case "question":
		i := *step.QuestionIndex
		if i >= len(b.Questions) {
			return scenario.ErrInvalid
		}
		if i == 0 && w.studio && html != "" {
			if err := send(html, files, keyboard.Result{}, false); err != nil {
				return err
			}
		}
		q := b.Questions[i]
		if w.studio {
			html = w.format(q.Text, q.Formatted)
		} else {
			html = w.format(q.Message, false)
		}
		files = w.files(q.Assets, q.MediaFiles)
	case "quiz", "trivia":
		source := w.blocks[string(d.From)]
		if source == nil {
			return scenario.ErrInvalid
		}
		result, err := w.finish(ctx, e, d, source)
		if err != nil {
			return err
		}
		if w.studio {
			html = result
			files = nil
			opts.OnComplete = step.Kind == "quiz" || *step.Success
			opts.Back = true
			opts.Succeeded = *step.Success
		} else {
			if err = plain(result); err != nil {
				return err
			}
			if b == source {
				return nil
			}
		}
	case "loyalty":
		var err error
		html, err = w.Loyalty(ctx, w.id, e.UserID)
		if err != nil {
			return plain("❌ Ошибка при получении информации о лояльности")
		}
		layout, err := w.navigation(b, opts)
		if err != nil {
			return err
		}
		if d.ReplyVisible {
			layout.Keyboard = nil
		}
		if len(layout.Keyboard) > 0 {
			layout.InlineKeyboard = nil
		}
		layout.ReplyOptions = map[string]any{"force_reply": false}
		for k, v := range b.ReplyKeyboard {
			if k != "force_reply" {
				layout.ReplyOptions[k] = v
			}
		}
		return send(html, nil, layout, !d.ReplyVisible)
	}
	layout, err := w.navigation(b, opts)
	if err != nil {
		return err
	}
	if step.Kind == "block" && e.UserID == e.ChatID && w.promoPage(string(b.ID), b) {
		page := w.promos.Page(e.UserID, func() bool {
			return w.db.Collection("users").FindOne(ctx, doc{"botId": w.id, "userId": e.UserID, "isSubscribed": true}, options.FindOne().SetProjection(doc{"_id": 1})).Err() == nil
		})
		if page != nil {
			html = telegram.EscapeHTML(page.Page)
			promoKind, promoID, upload = page.MediaKind, page.MediaID, page.Upload
			links := [][]keyboard.Payload{}
			for _, b := range page.Buttons {
				links = append(links, []keyboard.Payload{{"text": b.Label, "url": b.URL}})
			}
			layout.InlineKeyboard = append(links, layout.InlineKeyboard...)
		}
	}
	return send(html, files, layout, w.studio)
}

func (w *worker) finish(ctx context.Context, e scenario.Event, d *scenario.Delivery, b *block) (string, error) {
	step := d.Step
	passed := *step.Success
	outcome, text, formatted := "failure", first(b.Failure, b.FinalFailureMessage, b.FailureMessage), b.FailureFormatted
	if passed {
		outcome, text, formatted = "success", first(b.Success, b.FinalSuccessMessage, b.SuccessMessage), b.SuccessFormatted
	}
	html := w.format(studio.ResultMessage(step.Kind, outcome, text), formatted)
	key := doc{"botId": w.id, "blockId": string(b.ID), "userId": e.UserID}
	now := time.Now()
	code := ""
	if step.Kind == "quiz" {
		answers := []doc{}
		for i, a := range d.Answers {
			if i >= len(b.Questions) {
				return "", scenario.ErrInvalid
			}
			q := b.Questions[i]
			var answer string
			switch {
			case w.studio && a.Index < len(q.Options):
				answer = q.Options[a.Index]
			case !w.studio && a.Index < len(q.Buttons):
				answer = q.Buttons[a.Index].Text
			default:
				return "", scenario.ErrInvalid
			}
			answers = append(answers, doc{"questionIndex": i, "answer": answer, "isCorrect": a.Correct})
		}
		seconds := max(0, int(now.Sub(d.Started).Round(time.Second).Seconds()))
		fields := doc{"answers": answers, "completedAt": now, "completionTime": seconds, "percentage": step.Percentage, "totalQuestions": step.TotalQuestions, "correctAnswers": step.CorrectAnswers, "goUpdate": *e.UpdateID}
		var stored struct {
			Update int64 `bson:"goUpdate"`
		}
		err := w.db.Collection("quizstats").FindOneAndUpdate(ctx, key, doc{"$setOnInsert": fields}, options.FindOneAndUpdate().SetUpsert(true).SetReturnDocument(options.After)).Decode(&stored)
		if err != nil {
			return "", err
		}
		if stored.Update != *e.UpdateID {
			return "Вы уже прошли этот квиз.", nil
		}
		html += fmt.Sprintf("\n\n📊 Статистика:\n✅ Правильных ответов: %d/%d\n📈 Процент: %d%%\n⏱️ Время прохождения: %d сек", step.CorrectAnswers, step.TotalQuestions, step.Percentage, seconds)
	}
	if passed {
		claim, err := w.store.Quiz(ctx, w.id, string(b.ID), e.UserID)
		if err != nil {
			return "", err
		}
		code = claim.Code
		if code != "" {
			noun := "промокод"
			if step.Kind == "trivia" {
				noun = "ваучер"
			}
			html += "\n\n🎁 Ваш " + noun + ": <code>" + telegram.EscapeHTML(code) + "</code>"
		}
	}
	if step.Kind == "trivia" {
		key["goUpdate"] = *e.UpdateID
		_, err := w.db.Collection("triviastats").UpdateOne(ctx, key, doc{"$setOnInsert": doc{"userAnswer": e.Update.Text, "success": passed, "promoCode": code, "completedAt": now}}, options.UpdateOne().SetUpsert(true))
		if err != nil {
			return "", err
		}
	}
	return html, nil
}
