package giveaways

import (
	"context"
	"encoding/csv"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"

	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

var tooMany = problem{400, "Список участников слишком большой."}

func parseCSV(text string) ([]participant, error) {
	text = strings.TrimPrefix(text, "\uFEFF")
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	line, _, _ := strings.Cut(text, "\n")
	reader := csv.NewReader(strings.NewReader(text))
	if strings.Count(line, ";") > strings.Count(line, ",") {
		reader.Comma = ';'
	}
	reader.FieldsPerRecord = -1
	reader.TrimLeadingSpace = true
	reader.LazyQuotes = true
	entries := []participant{}
	seen := map[int64]int{}
	for {
		row, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, invalid
		}
		id, err := strconv.ParseUint(strings.TrimSpace(row[0]), 10, 53)
		if err != nil || id == 0 {
			continue
		}
		weight := 1.0
		if len(row) > 2 && strings.TrimSpace(row[2]) != "" {
			weight, err = strconv.ParseFloat(strings.TrimSpace(row[2]), 64)
			if err != nil || math.IsNaN(weight) || math.IsInf(weight, 0) || weight < 0 {
				continue
			}
		}
		member := participant{Person: Person{ID: bson.NewObjectID(), User: int64(id)}, Weight: min(weight, maxSafe)}
		if len(row) > 1 {
			project := []rune(strings.TrimSpace(row[1]))
			member.Project = string(project[:min(len(project), 200)])
		}
		if i, exists := seen[member.User]; exists {
			entries[i] = member
			continue
		}
		if len(entries) >= maxParticipants {
			return nil, tooMany
		}
		seen[member.User] = len(entries)
		entries = append(entries, member)
	}
	if len(entries) == 0 {
		return nil, problem{400, "В CSV нет действительных участников."}
	}
	return entries, nil
}

func (s *service) users(ctx context.Context, bot string, ids []int64) ([]Person, error) {
	filter := doc{"botId": bot}
	if ids != nil {
		filter["userId"] = doc{"$in": ids}
	}
	opts := options.Find().SetProjection(doc{"userId": 1, "username": 1, "firstName": 1, "lastName": 1, "_id": 0}).SetLimit(maxParticipants + 1)
	cursor, err := s.db.Collection("users").Find(ctx, filter, opts)
	if err != nil {
		return nil, err
	}
	var people []Person
	err = cursor.All(ctx, &people)
	return people, err
}

func (s *service) importCSV(r *http.Request, g *giveaway) (doc, error) {
	if !g.draft() {
		return nil, missing
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		return nil, problem{400, "Файл не загружен."}
	}
	defer file.Close()
	if header.Size > 4<<20 {
		return nil, problem{400, "Файл слишком большой."}
	}
	raw, err := io.ReadAll(file)
	if err != nil {
		return nil, err
	}
	entries, err := parseCSV(string(raw))
	if err != nil {
		return nil, err
	}
	ids := make([]int64, len(entries))
	indexes := map[int64]int{}
	for i, p := range entries {
		ids[i] = p.User
		indexes[p.User] = i
	}
	profiles, err := s.users(r.Context(), g.BotID, ids)
	if err != nil {
		return nil, err
	}
	for _, u := range profiles {
		entries[indexes[u.User]].complete(u)
	}
	g.Participants = entries
	g.removeUnavailable()
	result, err := s.save(r.Context(), g)
	if err != nil {
		return nil, err
	}
	result["participantsCount"] = len(entries)
	return result, nil
}

func (s *service) addAudience(r *http.Request, g *giveaway) (doc, error) {
	if !g.draft() {
		return nil, missing
	}
	profiles, err := s.users(r.Context(), g.BotID, nil)
	if err != nil {
		return nil, err
	}
	seen := map[int64]bool{}
	for _, p := range g.Participants {
		seen[p.User] = true
	}
	for _, u := range profiles {
		if seen[u.User] {
			continue
		}
		if len(g.Participants) >= maxParticipants {
			return nil, tooMany
		}
		u.ID = bson.NewObjectID()
		g.Participants = append(g.Participants, participant{u, 1})
		seen[u.User] = true
	}
	return s.save(r.Context(), g)
}

func (s *service) editParticipant(r *http.Request, g *giveaway) (doc, error) {
	data, err := web.Read(r)
	if err != nil {
		return nil, invalid
	}
	weight, ok := data["weight"].(float64)
	remove := data["remove"] == true
	id, err := strconv.ParseUint(r.PathValue("userId"), 10, 53)
	if err != nil || id == 0 || !remove && (!ok || weight < 0 || weight > maxSafe) {
		return nil, problem{400, "Некорректные данные участника розыгрыша."}
	}
	if g.draft() {
		for i, p := range g.Participants {
			if p.User != int64(id) {
				continue
			}
			if remove {
				g.Participants = append(g.Participants[:i], g.Participants[i+1:]...)
				g.removeUnavailable()
			} else {
				g.Participants[i].Weight = weight
			}
			return s.save(r.Context(), g)
		}
	}
	return nil, problem{404, "Участник розыгрыша не найден."}
}

func (g *giveaway) removeUnavailable() {
	eligible := map[int64]bool{}
	for _, entry := range g.Participants {
		eligible[entry.User] = true
	}
	for i := range g.Prizes {
		p := &g.Prizes[i]
		if p.Winner != nil && !eligible[p.Winner.User] {
			p.Winner = nil
		}
		selected := p.Winners[:0]
		for _, w := range p.Winners {
			if eligible[w.User] {
				selected = append(selected, w)
			}
		}
		p.Winners = selected
	}
}
