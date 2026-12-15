package giveaways

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"brandbot/internal/botcopy"
	"brandbot/internal/telegram"
	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

var channelName = regexp.MustCompile("(?i)^(@[a-z0-9_]+|-[0-9]+)$")

func destinations(v any) ([]string, error) {
	var targets []string
	seen := map[string]bool{}
	for _, value := range web.List(v) {
		channel, ok := value.(string)
		if !ok || !channelName.MatchString(channel) {
			return nil, problem{400, "Укажите @имена или ID каналов через запятую."}
		}
		if !seen[channel] {
			targets = append(targets, channel)
			seen[channel] = true
		}
	}
	if len(targets) == 0 {
		return nil, problem{400, "Укажите @имена или ID каналов через запятую."}
	}
	return targets, nil
}
func (g *giveaway) message(users map[int64]Person) string {
	var text strings.Builder
	if g.Description != "" {
		text.WriteString(telegram.Format(telegram.FormatRequest{Text: g.Description, Formatted: true}).HTML)
		text.WriteString("\n\n")
	}
	text.WriteString("🎉 <b>РЕЗУЛЬТАТЫ РОЗЫГРЫША</b> 🎉\n\n")
	prizes := append([]prize(nil), g.Prizes...)
	sort.SliceStable(prizes, func(i, j int) bool { return prizes[i].Start < prizes[j].Start })
	for _, p := range prizes {
		group := p.Start != p.End
		fmt.Fprintf(&text, "🏆 <b>%s</b> (", telegram.EscapeHTML(p.Name))
		if group {
			fmt.Fprintf(&text, "%d-%d место, %d победителей):\n", p.Start, p.End, len(p.Winners))
		} else {
			fmt.Fprintf(&text, "%d место):\n", p.Start)
		}
		for i, w := range p.selected() {
			w.complete(users[w.User])
			w = w.display()
			text.WriteString("👤 ")
			if group {
				fmt.Fprintf(&text, "%d место: ", p.Start+i)
			}
			name := w.name()
			text.WriteString(telegram.EscapeHTML(name))
			if w.Username != "" && name != "@"+w.Username {
				fmt.Fprintf(&text, " (@%s)", telegram.EscapeHTML(w.Username))
			}
			if w.Project != "" {
				fmt.Fprintf(&text, "\n📁 Проект: %s", telegram.EscapeHTML(w.Project))
			}
			text.WriteString("\n")
		}
		text.WriteString("\n")
	}
	return text.String()
}

func (s *service) publish(r *http.Request, g *giveaway) (doc, error) {
	if g.Status == "completed" {
		return nil, problem{409, "Розыгрыш уже опубликован."}
	}
	data, err := web.Read(r)
	if err != nil {
		return nil, invalid
	}
	targets, err := destinations(data["selectedChannels"])
	if err != nil {
		return nil, err
	}
	if len(g.Participants) == 0 {
		return nil, problem{400, "Необходимо загрузить участников перед публикацией"}
	}
	if !g.delivered() {
		g.Description = web.String(data["description"])
	}
	if botcopy.Ukrainian(g.Description) {
		return nil, problem{422, botcopy.Validation()}
	}
	for _, prize := range g.Prizes {
		if botcopy.Ukrainian(prize.Name) {
			return nil, problem{422, botcopy.Validation()}
		}
	}
	if err = g.fillWinners(); err != nil {
		return nil, invalidWinners
	}
	var bot struct{ Token string }
	err = s.db.Collection("bots").FindOne(r.Context(), doc{"id": g.BotID}, options.FindOne().SetProjection(doc{"token": 1})).Decode(&bot)
	if err != nil || bot.Token == "" {
		return nil, problem{404, "Бот не найден или не указан токен."}
	}
	if s.gateway == nil || !s.gateway.Enabled {
		return nil, problem{503, "Публикация в Telegram отключена."}
	}
	g.Channels = targets
	var ids []int64
	for _, p := range g.Prizes {
		for _, w := range p.selected() {
			ids = append(ids, w.User)
		}
	}
	profiles, err := s.users(r.Context(), g.BotID, ids)
	if err != nil {
		return nil, err
	}
	users := map[int64]Person{}
	for _, u := range profiles {
		users[u.User] = u
	}
	message := g.message(users)
	index := map[string]int{}
	for i, result := range g.Results {
		index[result.Channel] = i
	}
	pending := []string{}
	for _, channel := range targets {
		if i, ok := index[channel]; !ok || !g.Results[i].Success {
			pending = append(pending, channel)
		}
	}

	// Commit the draw before any external side effect. A retry reuses it and
	// sends only to channels without a confirmed successful publication.
	if _, err := s.save(r.Context(), g); err != nil {
		return nil, err
	}
	var video string
	if len(pending) > 0 {
		ctx, cancel := context.WithTimeout(r.Context(), 225*time.Second)
		video, err = s.render(ctx, s.uploads, g)
		cancel()
		if err != nil {
			video = ""
		}
		if video != "" {
			defer os.Remove(filepath.Join(s.uploads, video))
		}
	}
	failed := 0
	for _, channel := range pending {
		if err := r.Context().Err(); err != nil {
			return nil, err
		}
		result := delivery{Channel: channel}
		withVideo := video != ""
		if withVideo {
			err = s.gateway.Upload(r.Context(), bot.Token, "sendVideo", map[string]any{"chat_id": channel, "parse_mode": "HTML", "caption": message}, map[string]string{"video": video})
		} else {
			err = s.gateway.Call(r.Context(), bot.Token, "sendMessage", map[string]any{"chat_id": channel, "parse_mode": "HTML", "text": message}, nil)
		}
		result.When = time.Now().UTC()
		if err == nil {
			result.Success = true
			result.WithVideo = &withVideo
		} else {
			failed++
		}
		if i, ok := index[channel]; ok {
			g.Results[i] = result
		} else {
			g.Results = append(g.Results, result)
		}
		// Persist acknowledgements even if the HTTP caller just disconnected.
		if err := s.checkpoint(g); err != nil {
			return nil, err
		}
	}
	if failed == 0 {
		g.Status = "completed"
	}
	if err := s.checkpoint(g); err != nil {
		return nil, err
	}
	return doc{"results": g.Results, "sent": len(targets) - failed, "failed": failed, "videoGenerated": video != ""}, nil
}

func (s *service) checkpoint(g *giveaway) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	filter := g.filter()
	filter["updatedAt"] = g.UpdatedAt
	g.UpdatedAt = time.Now().UTC().Truncate(time.Millisecond)
	result, err := s.db.Collection("giveaways").UpdateOne(ctx, filter, doc{"$set": doc{"publicationResults": g.Results, "status": g.Status, "updatedAt": g.UpdatedAt}})
	if err != nil {
		return err
	}
	if result.MatchedCount != 1 {
		return busy
	}
	return nil
}
