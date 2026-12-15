package metrics

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"brandbot/internal/web"
)

type csvBlock struct {
	id, title     string
	questions     int
	stats, promos doc
}

func percent(ok, total int64) string {
	if total <= 0 {
		return "0"
	}
	return fmt.Sprintf("%.1f", float64(ok)*100/float64(total))
}
func clip(value any, limit int) string {
	data := []rune(web.String(value))
	return string(data[:min(limit, len(data))])
}
func dateText(v any) string {
	const layout = localDate + ", 15:04:05"
	if millis := web.Int(v); millis != 0 {
		return time.UnixMilli(millis).UTC().Format(layout)
	}
	if stamp, err := parseDate(web.String(v), time.Time{}); err == nil && !stamp.IsZero() {
		return stamp.Format(layout)
	}
	return ""
}
func (b csvBlock) summary(trivia bool) []any {
	attempts, ok, failed := web.Int(b.stats["totalAttempts"]), web.Int(b.stats["successfulCompletions"]), web.Int(b.stats["failedAttempts"])
	if trivia {
		return []any{b.id, b.title, attempts, ok, failed, percent(ok, attempts)}
	}
	return []any{b.id, b.title, b.questions, attempts, ok, failed, percent(ok, attempts), web.Int(b.promos["totalPromoCodes"]), web.Int(b.promos["availablePromoCodes"]), web.Int(b.promos["usedPromoCodes"])}
}
func (b csvBlock) attempt(a doc, trivia bool) []any {
	handle := ""
	if username := web.String(a["username"]); username != "" {
		handle = "@" + username
	}
	if trivia {
		state := "Неверно"
		if a["success"] == true {
			state = "Верно"
		}
		return []any{b.id, b.title, a["userId"], a["userName"], a["userLastName"], handle, a["userAnswer"], state, a["promoCode"], dateText(a["timestamp"])}
	}
	state := "Неудачно"
	if a["success"] == true {
		state = "Успешно"
	}
	name := first(a["userName"], "Пользователь "+web.String(a["userId"]))
	score, rate, duration := "", "", ""
	if a["score"] != nil {
		score = fmt.Sprintf("%s/%d", web.String(a["score"]), b.questions)
	}
	if v := number(a["successRate"]); v != 0 {
		rate = fmt.Sprintf("%.1f%%", v)
	}
	if n := number(a["duration"]); n != 0 {
		duration = web.String(math.Round(n / 1000))
	}
	var answers []string
	for i, v := range web.List(a["answers"]) {
		if i == 20 {
			break
		}
		answer := web.Map(v)
		verdict := "Неправильно"
		if answer["isCorrect"] == true {
			verdict = "Правильно"
		}
		answers = append(answers, fmt.Sprintf("Вопрос %d: %s (%s)", i+1, clip(answer["selectedAnswer"], 100), verdict))
	}
	return []any{b.id, b.title, a["userId"], clip(name, 100), clip(a["userLastName"], 100), handle, dateText(a["timestamp"]), state, score, rate, duration, a["promoCode"], clip(strings.Join(answers, "; "), 1000)}
}

func exportCSV(r *http.Request) (any, error) {
	data, err := web.Read(r)
	if err != nil {
		return nil, badFilter
	}
	trivia := strings.Contains(r.Pattern, "trivia-stats")
	now := time.Now().UTC()
	var buf bytes.Buffer
	writer := csv.NewWriter(&buf)
	writer.UseCRLF = true
	row := func(values ...any) {
		cells := make([]string, len(values))
		for i, v := range values {
			cells[i] = web.String(v)
			if strings.ContainsAny(cells[i][:min(1, len(cells[i]))], "=+-\t\r") {
				cells[i] = "'" + cells[i]
			}
		}
		_ = writer.Write(cells)
	}
	stats, promos := web.Map(data["stats"]), web.Map(data["promoCodesStats"])
	var total, ok, failed int64
	for _, entry := range stats {
		stat := web.Map(entry)
		total += web.Int(stat["totalAttempts"])
		ok += web.Int(stat["successfulCompletions"])
		failed += web.Int(stat["failedAttempts"])
	}
	prefix, title, kind, count := "quiz", "Общая статистика", "Квиз ", "Количество квизов"
	if trivia {
		prefix, title, kind, count = "trivia", "Общая статистика викторин", "Викторина ", "Количество викторин"
	}
	var blocks []csvBlock
	for _, v := range web.List(data["blocks"]) {
		block := web.Map(v)
		id := web.String(block["id"])
		blocks = append(blocks, csvBlock{id, first(block["message"], kind+id), len(web.List(block["questions"])), web.Map(stats[id]), web.Map(promos[id])})
	}
	row(title)
	row("Дата экспорта", count, "Всего попыток", "Успешных попыток", "Неудачных попыток", "Общая успешность (%)")
	row(dateText(now.UnixMilli()), len(blocks), total, ok, failed, percent(ok, total))
	row()
	if trivia {
		row("Статистика по викторинам")
		row("ID викторины", "Название", "Всего попыток", "Успешных", "Неудачных", "Успешность (%)")
	} else {
		row("Статистика по квизам")
		row("ID квиза", "Название квиза", "Количество вопросов", "Всего попыток", "Успешных попыток", "Неудачных попыток", "Успешность (%)", "Всего промокодов", "Доступных промокодов", "Выданных промокодов")
	}
	for _, block := range blocks {
		row(block.summary(trivia)...)
	}
	row()
	row("Попытки пользователей")
	if trivia {
		row("ID викторины", "Название", "ID пользователя", "Имя", "Фамилия", "Логин Telegram", "Ответ", "Результат", "Ваучер", "Дата попытки")
	} else {
		row("ID квиза", "Название квиза", "ID пользователя", "Имя пользователя", "Фамилия пользователя", "Логин Telegram", "Дата попытки", "Результат", "Баллы", "Процент успешности", "Время прохождения (сек)", "Полученный промокод", "Ответы пользователя")
	}
	for _, block := range blocks {
		for _, attempt := range web.List(block.stats["userAttempts"]) {
			row(block.attempt(web.Map(attempt), trivia)...)
		}
	}
	if !trivia {
		row()
		row("Промокоды")
		row("ID квиза", "Название квиза", "Промокод", "Статус", "Выдан пользователю", "Дата выдачи")
		for _, block := range blocks {
			for _, v := range web.List(block.promos["promoCodesList"]) {
				p := web.Map(v)
				status := "Доступен"
				if p["activated"] == true {
					status = "Использован"
				} else if p["protected"] == true {
					status = "С историей выдачи"
				}
				row(block.id, block.title, p["code"], status, p["activatedBy"], dateText(p["activatedAt"]))
			}
		}
	}
	writer.Flush()
	if err := writer.Error(); err != nil {
		return nil, err
	}
	return file{prefix + "-stats-" + now.Format(time.DateOnly) + ".csv", "text/csv; charset=utf-8", buf.Bytes()}, nil
}
