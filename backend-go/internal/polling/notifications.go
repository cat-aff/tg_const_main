package polling

import (
	"context"
	"strings"
	"time"

	"brandbot/internal/telegram"
)

// Broadcast preferences are independent of the loyalty subscription clock.
// Only a private message from the owner can change the setting.
func (w *worker) preference(ctx context.Context, u update) (bool, error) {
	msg := u.Message
	if msg.From.ID <= 0 || msg.From.ID != msg.Chat.ID {
		return false, nil
	}
	cmd, _, _ := strings.Cut(msg.Text, " ")
	cmd, _, _ = strings.Cut(cmd, "@")
	if cmd != "/unsubscribe" && cmd != "/subscribe" {
		return false, nil
	}
	off := cmd == "/unsubscribe"
	now := time.Now()
	filter := doc{"botId": w.id, "userId": msg.From.ID, "$or": []doc{
		{"notificationsUpdate": doc{"$exists": false}}, {"notificationsUpdate": doc{"$lt": u.ID}}, {"notificationsAt": doc{"$lt": now.Add(-7 * 24 * time.Hour)}}}}
	res, err := w.db.Collection("users").UpdateOne(ctx, filter, doc{"$set": doc{"notificationsDisabled": off, "notificationsUpdate": u.ID, "notificationsAt": now}})
	if err != nil || res.MatchedCount == 0 {
		return true, err
	}
	text := "Рассылки включены. Отключить их можно командой /unsubscribe."
	if off {
		text = "Рассылки отключены. Включить их можно командой /subscribe."
	}
	err = w.tg.Call(ctx, w.token, "sendMessage", doc{"chat_id": msg.From.ID, "text": text}, nil)
	if telegram.Status(err) == 403 || telegram.Status(err) == 400 {
		return true, nil
	}
	return true, err
}
