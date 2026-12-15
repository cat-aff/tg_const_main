package loyalty

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"brandbot/internal/botcopy"
	"brandbot/internal/periods"
	"brandbot/internal/telegram"
	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func orderedPeriods(all bson.M) []string {
	ids := make([]string, 0, len(all))
	for id := range all {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		first, second := ids[i], ids[j]
		a, b := web.Int(web.Map(all[first])["threshold"]), web.Int(web.Map(all[second])["threshold"])
		if a != b {
			return a < b
		}
		if (periods.BuiltIn[first] == nil) != (periods.BuiltIn[second] == nil) {
			return periods.BuiltIn[first] != nil
		}
		return first < second
	})
	return ids
}

var plural = map[string][3]string{
	"minute": {"минута", "минуты", "минут"},
	"hour":   {"час", "часа", "часов"},
	"day":    {"день", "дня", "дней"},
}

func russianUnit(n int64, unit string) string {
	index := 2
	if n%100 < 11 || n%100 > 14 {
		switch n % 10 {
		case 1:
			index = 0
		case 2, 3, 4:
			index = 1
		}
	}
	number := strconv.FormatInt(n, 10)
	for i := len(number) - 3; i > 0; i -= 3 {
		number = number[:i] + "\u00a0" + number[i:]
	}
	return number + " " + plural[unit][index]
}

func durationText(minutes int64) string {
	parts := []string{}
	for _, part := range []struct {
		unit   string
		amount int64
	}{{"day", minutes / 1440}, {"hour", minutes % 1440 / 60}, {"minute", minutes % 60}} {
		if part.amount > 0 {
			parts = append(parts, russianUnit(part.amount, part.unit))
		}
	}
	if len(parts) == 0 {
		return russianUnit(0, "minute")
	}
	return strings.Join(parts, ", ")
}

func periodLabel(id string, all bson.M) string {
	p := web.Map(all[id])
	if name := web.String(p["name"]); name != "" && !botcopy.Ukrainian(name) {
		return name
	}
	d := web.Map(p["duration"])
	if d == nil {
		return botcopy.Safe(id, "Бонус")
	}
	return russianUnit(web.Int(d["amount"]), web.String(d["unit"]))
}

var outerQuote = regexp.MustCompile(`^"\s*\r?\n|\r?\n\s*"$`)

func rewardHTML(value string) string {
	text := strings.TrimSpace(botcopy.Safe(value, ""))
	if strings.Contains(text, "\n") && strings.HasPrefix(text, "\"") && strings.HasSuffix(text, "\"") {
		text = text[1 : len(text)-1]
	} else {
		text = outerQuote.ReplaceAllString(text, "")
	}
	return telegram.Format(telegram.FormatRequest{Text: strings.TrimSpace(text), Legacy: true}).HTML
}

func loyaltyDate(value any) time.Time {
	switch x := value.(type) {
	case bson.DateTime:
		return x.Time()
	case time.Time:
		return x
	case string:
		parsed, _ := time.Parse(time.RFC3339Nano, x)
		return parsed
	case int64, int32, int, float64:
		return time.UnixMilli(web.Int(x))
	}
	return time.Time{}
}

// FormatMessage receives the effective subscription duration in milliseconds.
// Preserve the caller's voucher order, including disabled and historical periods.
func FormatMessage(elapsed int64, subscribed bool, config bson.M, vouchers []bson.M) string {
	status := "🔴 Отписан (время на паузе)"
	if subscribed {
		status = "🟢 Подписан"
	}
	sections := []string{"<b>🎁 Система лояльности</b>", "📅 Вы с нами: <b>" + durationText(elapsed/60000) + "</b>\nСтатус: " + status}
	awarded := map[string]bool{}
	for _, v := range vouchers {
		awarded[web.String(v["period"])] = true
	}
	all := periods.All(config)
	next := "❌ Программа лояльности не настроена"
	for _, id := range orderedPeriods(all) {
		p := web.Map(all[id])
		if p["enabled"] != true {
			continue
		}
		if awarded[id] {
			next = "🎉 Вы получили все доступные награды!"
			continue
		}
		next = "⏳ <b>Следующий бонус · " + telegram.EscapeHTML(periodLabel(id, all)) + "</b>\n"
		if remaining := web.Int(p["threshold"]) - elapsed; remaining > 0 {
			next += "Осталось: " + durationText((remaining+59999)/60000)
		} else {
			next += "Бонус уже доступен!"
		}
		break
	}
	sections = append(sections, next)
	if len(vouchers) == 0 {
		sections = append(sections, "📭 Пока у вас нет полученных промокодов")
	} else {
		sections = append(sections, "<b>🎫 Полученные промокоды</b>")
		for _, v := range vouchers {
			id := web.String(v["period"])
			line := "<b>" + telegram.EscapeHTML(periodLabel(id, all)) + "</b>"
			if stamp := loyaltyDate(v["activatedAt"]); !stamp.IsZero() {
				line += " · " + stamp.Local().Format("02.01.2006")
			}
			if text := rewardHTML(web.String(web.Map(all[id])["message"])); text != "" {
				line += "\n" + text
			}
			line += "\n🎫 Промокод: <code>" + telegram.EscapeHTML(web.String(v["code"])) + "</code>"
			sections = append(sections, line)
		}
	}
	return strings.Join(sections, "\n\n")
}

func resendText(name string, rows []bson.M) string {
	var text strings.Builder
	text.WriteString("🎁 <b>ВАШИ ПРОМОКОДЫ ЗА ЛОЯЛЬНОСТЬ!</b>\n\nПривет, " + telegram.EscapeHTML(botcopy.Safe(name, "друг")) + "! 👋\n\nВы получили промокоды за участие в программе лояльности:\n\n")
	for i, v := range rows {
		label := botcopy.Safe(web.String(v["period"]), "Бонус")
		if d := periods.BuiltIn[label]; d != nil {
			label = russianUnit(web.Int(d["amount"]), web.String(d["unit"]))
		}
		fmt.Fprintf(&text, "%d. ⏰ <b>%s</b>\n   🎫 Промокод: <code>%s</code>\n\n", i+1, telegram.EscapeHTML(label), telegram.EscapeHTML(web.String(v["code"])))
	}
	text.WriteString("💡 <b>Используйте эти промокоды для получения бонусов!</b>\n\n🎉 Спасибо за участие в программе лояльности!")
	return text.String()
}

func (s *Service) resend(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	bot := r.PathValue("botId")
	filter := bson.M{"botId": bot, "activated": true, "activatedAt": bson.M{"$gte": time.Now().Add(-24 * time.Hour)}}
	opts := options.Find().SetSort(bson.M{"activatedAt": -1}).SetProjection(bson.M{"code": 1, "period": 1, "activatedAt": 1, "activatedBy": 1, "_id": 0})
	cur, err := s.db.Collection("loyaltypromocodes").Find(ctx, filter, opts)
	if err != nil {
		web.Error(w, 500, "Не удалось загрузить промокоды.")
		return
	}
	defer cur.Close(ctx)
	grouped := map[int64][]bson.M{}
	var ids []int64
	total := 0
	for cur.Next(ctx) {
		var row bson.M
		if err := cur.Decode(&row); err != nil {
			web.Error(w, 500, "Не удалось загрузить промокоды.")
			return
		}
		id := web.Int(row["activatedBy"])
		delete(row, "activatedBy")
		if len(grouped[id]) == 0 {
			ids = append(ids, id)
		}
		grouped[id] = append(grouped[id], row)
		total++
	}
	if cur.Err() != nil {
		web.Error(w, 500, "Не удалось загрузить промокоды.")
		return
	}
	sent := 0
	results := make([]bson.M, 0, len(ids))
	message := "Нет активированных промокодов за последние 24 часа"
	if total > 0 {
		var info bson.M
		if err := s.db.Collection("bots").FindOne(ctx, bson.M{"id": bot}, options.FindOne().SetProjection(bson.M{"token": 1})).Decode(&info); err != nil || web.String(info["token"]) == "" {
			web.Error(w, 400, "Бот не найден или токен не настроен")
			return
		}
		if !s.tg.Enabled {
			web.Error(w, 503, "Отправка в Telegram отключена.")
			return
		}
		names, err := s.resendNames(ctx, bot, ids)
		if err != nil {
			web.Error(w, 500, "Не удалось загрузить пользователей.")
			return
		}
		message = "Повторная отправка сообщений завершена"
		for _, id := range ids {
			if ctx.Err() != nil {
				return
			}
			rows := grouped[id]
			name := "Пользователь " + strconv.FormatInt(id, 10)
			if names[id] != "" {
				name = names[id]
			}
			out := bson.M{"userId": id, "userName": name, "promoCodesCount": len(rows)}
			err := telegram.ErrUnavailable
			if id > 0 {
				plan := telegram.Plan(telegram.PlanRequest{HTML: resendText(name, rows)})
				err = s.tg.Send(ctx, web.String(info["token"]), id, plan)
			}
			if err != nil {
				out["status"] = "error"
				out["error"] = err.Error()
			} else {
				sent++
				out["status"] = "sent"
				out["promoCodes"] = rows
				select {
				case <-ctx.Done():
					return
				case <-time.After(100 * time.Millisecond):
				}
			}
			results = append(results, out)
		}
	}
	web.JSON(w, 200, bson.M{"success": true, "message": message, "statistics": bson.M{"totalPromoCodes": total, "messagesSent": sent, "errors": len(results) - sent}, "results": results})
}

// Fetch user names in batches instead of one database read per recipient.
func (s *Service) resendNames(ctx context.Context, bot string, ids []int64) (map[int64]string, error) {
	names := map[int64]string{}
	for len(ids) > 0 {
		n := min(len(ids), 1000)
		filter := bson.M{"botId": bot, "userId": bson.M{"$in": ids[:n]}}
		cur, err := s.db.Collection("users").Find(ctx, filter, options.Find().SetProjection(bson.M{"userId": 1, "username": 1, "firstName": 1}))
		if err != nil {
			return nil, err
		}
		var users []bson.M
		if err = cur.All(ctx, &users); err != nil {
			return nil, err
		}
		for _, u := range users {
			id := web.Int(u["userId"])
			names[id] = web.String(u["username"])
			if names[id] == "" {
				names[id] = web.String(u["firstName"])
			}
		}
		ids = ids[n:]
	}
	return names, nil
}
