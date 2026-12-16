package polling

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"brandbot/internal/keyboard"
	"brandbot/internal/rewards"
	"brandbot/internal/scenario"
	"brandbot/internal/telegram"
	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type person struct {
	ID       int64
	IsBot    bool `json:"is_bot"`
	Username string
	First    string `json:"first_name"`
	Last     string `json:"last_name"`
}
type message struct {
	From, Chat person
	Text       string
	Date       int64
}
type update struct {
	ID       int64 `json:"update_id"`
	Message  message
	Callback struct {
		ID, Data string
		From     person
		Message  message
	} `json:"callback_query"`
	Member struct {
		Chat, From person
		Date       int64
		New        struct{ Status string } `json:"new_chat_member"`
	} `json:"my_chat_member"`
}

// Only set during the handoff from Node. Normal restarts must retain pending
// updates. Never calculate a moving cutoff from the worker's startup time.
func telegramCutover() (int64, error) {
	raw := strings.TrimSpace(os.Getenv("BRANDBOT_TELEGRAM_CUTOVER_UNIX"))
	if raw == "" {
		return 0, nil
	}
	stamp, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || stamp <= 0 || stamp > time.Now().Unix() {
		return 0, errors.New("invalid cutover timestamp")
	}
	return stamp, nil
}

func (u update) accept(cutover int64, username string) bool {
	if p := u.sender(); p.ID <= 0 || p.ID >= 1<<53 || p.IsBot {
		return false
	}
	if u.Callback.ID != "" {
		// callback.message.date is the original post, not the click.
		return true
	}
	date := u.Message.Date
	if u.Member.Chat.ID != 0 {
		date = u.Member.Date
	}
	if date > 0 && date < cutover {
		return false
	}
	if strings.HasPrefix(u.Message.Text, "/") {
		cmd, _, _ := strings.Cut(u.Message.Text, " ")
		if _, target, ok := strings.Cut(cmd, "@"); ok {
			return target != "" && strings.EqualFold(target, username)
		}
	}
	return true
}

func (u update) sender() person {
	if u.Callback.ID != "" {
		return u.Callback.From
	}
	if u.Member.Chat.ID != 0 {
		return u.Member.From
	}
	return u.Message.From
}
func (w *worker) handle(ctx context.Context, u update) error {
	p := u.sender()
	if u.Member.Chat.ID != 0 {
		if u.Member.Chat.ID != p.ID {
			return nil
		}
		if u.Member.New.Status == "kicked" || u.Member.New.Status == "left" {
			return w.unsubscribe(ctx, p.ID, u.ID)
		}
		return w.user(ctx, p, u.ID, "", "message")
	}
	if handled, err := w.preference(ctx, u); handled {
		return err
	}
	chat := u.Message.Chat.ID
	input := scenario.Update{Text: u.Message.Text}
	action := "message"
	if strings.HasPrefix(input.Text, "/") {
		action = "command"
	}
	if u.Callback.ID != "" {
		chat = u.Callback.Message.Chat.ID
		action = "callback"
		ackCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_ = w.tg.Call(ackCtx, w.token, "answerCallbackQuery", doc{"callback_query_id": u.Callback.ID}, nil)
		cancel()
		if !strings.HasPrefix(u.Callback.Data, "bb:") {
			return nil
		}
		input = scenario.Update{CallbackData: u.Callback.Data}
	}
	if chat == 0 || chat <= -(1<<53) || chat >= 1<<53 || input.Text == "" && input.CallbackData == "" {
		return nil
	}
	loyalty := w.db.Collection("loyaltyconfigs").FindOne(ctx, doc{"botId": w.id, "isEnabled": true}, options.FindOne().SetProjection(doc{"_id": 1})).Err()
	if loyalty != nil && !errors.Is(loyalty, mongo.ErrNoDocuments) {
		return loyalty
	}
	event := scenario.Event{BotID: w.id, UserID: p.ID, ChatID: chat, UpdateID: &u.ID, Update: input, LoyaltyEnabled: loyalty == nil}
	_, err := w.sessions.Process(ctx, event, w.version, func(d *scenario.Delivery) error {
		if d.Step.Kind == "ignored" && (action == "callback" || action == "command") {
			return nil
		}
		if err := w.user(ctx, p, u.ID, input.Text, action); err != nil {
			return err
		}
		if err := w.activity(ctx, event, d); err != nil {
			return err
		}
		err := w.respond(ctx, event, d)
		if telegram.Status(err) == 400 || telegram.Status(err) == 413 {
			w.failure(err)
		}
		switch status := telegram.Status(err); {
		case status == 403:
			if chat == p.ID {
				return w.unsubscribe(ctx, p.ID, u.ID)
			}
			return nil
		case status == 400 || status == 413 || errors.Is(err, keyboard.ErrInvalid):
			// A bad published message should not block all subsequent updates.
			log.Printf("bot %s: invalid content for update %d (%T, Telegram status %d)", w.id, u.ID, err, status)
			_ = w.tg.Call(ctx, w.token, "sendMessage", doc{"chat_id": chat, "text": "Этот блок недоступен. Попробуйте /start."}, nil)
			return nil
		}
		return err
	})
	return err
}
func (w *worker) unsubscribe(ctx context.Context, id, updateID int64) error {
	users := w.db.Collection("users")
	filter := doc{"botId": w.id, "userId": id, "isSubscribed": true}
	var row struct {
		SubscriptionUpdate `bson:",inline"`
		Since              time.Time `bson:"lastSubscribedAt"`
		History            []doc     `bson:"subscriptionHistory"`
	}
	err := users.FindOne(ctx, filter).Decode(&row)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil
	}
	if err != nil {
		return err
	}
	if row.ID > updateID && row.recent() {
		return nil
	}
	now := time.Now()
	set := doc{"isSubscribed": false, "lastUnsubscribedAt": now, "goSubscriptionUpdate": updateID, "goSubscriptionAt": now}
	if n := len(row.History); n > 0 {
		set[fmt.Sprintf("subscriptionHistory.%d.unsubscribedAt", n-1)] = now
	}
	update := doc{"$set": set}
	if !row.Since.IsZero() {
		update["$inc"] = doc{"totalSubscribedTime": max(0, now.Sub(row.Since).Milliseconds())}
	}
	_, err = users.UpdateOne(ctx, filter, update)
	return err
}
func startCommand(text string) (string, bool) {
	cmd, param, _ := strings.Cut(text, " ")
	cmd, _, _ = strings.Cut(cmd, "@")
	return strings.TrimSpace(param), cmd == "/start"
}

// A batch may be replayed after another chat's delivery failed. Replaying a
// previous member event must not undo the newer /start (already deduplicated
// by Sessions). Telegram can reset update IDs after a week of inactivity.
type SubscriptionUpdate struct {
	ID int64     `bson:"goSubscriptionUpdate"`
	At time.Time `bson:"goSubscriptionAt"`
}

func (s SubscriptionUpdate) recent() bool {
	return time.Since(s.At) < 7*24*time.Hour
}

func (w *worker) user(ctx context.Context, p person, updateID int64, text, action string) error {
	users := w.db.Collection("users")
	filter := doc{"botId": w.id, "userId": p.ID}
	var prev struct {
		rewards.User       `bson:",inline"`
		SubscriptionUpdate `bson:",inline"`
		First              time.Time `bson:"firstSubscribedAt"`
		Source             string    `bson:"firstSource"`
		Last               time.Time `bson:"lastActivityTime"`
	}
	err := users.FindOne(ctx, filter).Decode(&prev)
	create := errors.Is(err, mongo.ErrNoDocuments)
	if err != nil && !create {
		return err
	}
	if prev.SubscriptionUpdate.ID >= updateID && prev.recent() {
		return nil
	}
	now := time.Now().UTC()
	set := doc{"isSubscribed": true, "username": p.Username, "firstName": p.First, "lastName": p.Last, "lastActivityTime": now, "lastActivityAction": action}
	set["goSubscriptionUpdate"], set["goSubscriptionAt"] = updateID, now
	inc := doc{}
	update := doc{"$set": set, "$inc": inc, "$setOnInsert": doc{"firstSubscribedAt": now}}
	if prev.Started == nil {
		set["loyaltyStartedAt"] = now
		if !prev.First.IsZero() {
			set["loyaltyStartedAt"] = prev.First
		}
	}
	if !prev.Subscribed {
		set["lastSubscribedAt"] = now
		set["lastUnsubscribedAt"] = nil
		update["$push"] = doc{"subscriptionHistory": doc{"subscribedAt": now}}
		if prev.Left != nil {
			inc["pausedTime"] = max(0, now.Sub(*prev.Left).Milliseconds())
		}
	}
	if prev.Last.IsZero() || now.Sub(prev.Last) > 5*time.Minute {
		inc["totalSessions"] = 1
		set["sessionStartTime"] = now
	} else {
		inc["sourceActiveTime"] = max(0, now.Sub(prev.Last).Milliseconds())
	}
	if param, start := startCommand(text); create || prev.Source == "" || prev.Source == "direct" && start {
		source := "direct"
		details := doc{"type": "direct", "medium": nil, "campaign": nil, "content": nil}
		if start && param != "" {
			name, _, hasBlock := strings.Cut(param, ":")
			name = strings.TrimSpace(name)
			_, numericErr := strconv.ParseFloat(name, 64)
			if w.studio && w.blocks[param] != nil {
				details["medium"] = "direct"
			} else if name != "" && (hasBlock || numericErr != nil) {
				source = name
				medium, campaign, hasCampaign := strings.Cut(name, "_")
				details["medium"] = medium
				if hasCampaign {
					details["campaign"] = campaign
				}
			}
			details["type"] = "deep_link"
		}
		set["firstSource"] = source
		set["firstSourceDate"] = now
		set["sourceDetails"] = details
	}
	_, err = users.UpdateOne(ctx, filter, update, options.UpdateOne().SetUpsert(true))
	return err
}

// Compute daily distinct counters from the atomic pre-image. Never recount
// all active users on each button press.
func (w *worker) activity(ctx context.Context, e scenario.Event, d *scenario.Delivery) error {
	now := time.Now().UTC()
	date := now.Truncate(24 * time.Hour)
	_, start := startCommand(e.Update.Text)
	set := doc{"lastActivityAt": now, "goUpdate": *e.UpdateID}
	if start {
		set["hasStarted"] = true
	}
	if d.Button != nil {
		set["hasClickedButton"] = true
	}
	filter := doc{"botId": w.id, "userId": e.UserID, "date": date}
	var prev doc
	err := w.db.Collection("dailyuseractivities").FindOneAndUpdate(ctx, filter, doc{"$set": set}, options.FindOneAndUpdate().SetUpsert(true)).Decode(&prev)
	if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return err
	}
	if prev["goUpdate"] != nil && web.Int(prev["goUpdate"]) == *e.UpdateID {
		return nil
	}
	inc := doc{}
	if prev == nil {
		inc["activeUsers"] = 1
	}
	if start {
		inc["totalCommands"] = 1
		if prev["hasStarted"] != true {
			inc["startCommandUsers"] = 1
		}
	}
	if d.Button != nil {
		inc["totalButtonClicks"] = 1
		if prev["hasClickedButton"] != true {
			inc["buttonClickUsers"] = 1
		}
	}
	bump := func(name string, filter, inc, fields doc) error {
		fields["updatedAt"] = now
		_, err := w.db.Collection(name).UpdateOne(ctx, filter, doc{"$inc": inc, "$set": fields, "$setOnInsert": doc{"createdAt": now}}, options.UpdateOne().SetUpsert(true))
		return err
	}
	if err = bump("dailyactivitystats", doc{"botId": w.id, "date": date}, inc, doc{}); err != nil {
		return err
	}
	if b := d.Button; b != nil {
		if err = bump("buttonstats", doc{"botId": w.id, "blockId": string(d.From), "buttonId": string(b.ID)}, doc{"clickCount": 1}, doc{"buttonText": b.Label, "lastClickedAt": now}); err != nil {
			return err
		}
	}
	step := d.Step
	if step.Kind != "block" && !(step.Kind == "question" && step.QuestionIndex != nil && *step.QuestionIndex == 0) {
		return nil
	}
	block := w.blocks[step.BlockID]
	if block == nil {
		return scenario.ErrInvalid
	}
	title := first(block.Title, block.Name, step.BlockID)
	if err = bump("blockstats", doc{"botId": w.id, "blockId": step.BlockID}, doc{"enterCount": 1}, doc{"blockName": title, "lastEnteredAt": now}); err != nil {
		return err
	}
	path := func(action, id string) doc {
		name := title
		if from := w.blocks[id]; from != nil {
			name = first(from.Title, from.Name, id)
		}
		item := doc{"botId": w.id, "userId": e.UserID, "blockId": id, "blockName": name, "action": action, "timestamp": now, "sessionId": fmt.Sprintf("%s_%d_%d", w.id, e.UserID, now.Unix()/1800)}
		if b := d.Button; b != nil {
			item["buttonId"] = string(b.ID)
			item["buttonText"] = b.Label
		}
		return item
	}
	enter := path("enter", step.BlockID)
	rows := []bson.M{enter}
	if d.Button != nil && d.From != "" && string(d.From) != step.BlockID {
		enter["previousBlockId"] = string(d.From)
		rows = []bson.M{path("exit", string(d.From)), enter}
	}
	_, err = w.db.Collection("usernavigationpaths").InsertMany(ctx, rows)
	return err
}
