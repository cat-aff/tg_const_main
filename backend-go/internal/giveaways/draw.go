package giveaways

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"math"
	"net/http"
	"sort"

	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func randomUnit() float64 {
	var raw [8]byte
	rand.Read(raw[:])
	return (float64(binary.BigEndian.Uint64(raw[:])>>12) + 0.5) / (1 << 52)
}

// Exponential clocks give the same weighted selection without replacement
// as repeated ticket draws, without scanning 25k entries per prize. If every
// remaining weight is zero the original draw switches to uniform selection.
func weighted(pool []participant, n int, random func() float64) []Person {
	type ticket struct {
		index int
		score float64
		zero  bool
	}
	tickets := make([]ticket, len(pool))
	for i, p := range pool {
		v := random()
		if n == len(pool) {
			tickets[i] = ticket{i, float64(i), false}
			continue
		}
		if p.Weight <= 0 {
			tickets[i] = ticket{i, v, true}
		} else {
			tickets[i] = ticket{i, -math.Log(v) / p.Weight, false}
		}
	}
	sort.SliceStable(tickets, func(i, j int) bool {
		a, b := tickets[i], tickets[j]
		if a.zero != b.zero {
			return !a.zero
		}
		return a.score < b.score
	})
	winners := make([]Person, n)
	for i, t := range tickets[:n] {
		winners[i] = pool[t.index].Person
	}
	return winners
}

func (p prize) selected() []Person {
	if p.Start != p.End {
		return p.Winners
	}
	if p.Winner == nil || p.Winner.User == 0 {
		return nil
	}
	return []Person{*p.Winner}
}
func (g *giveaway) fillWinners() error {
	if len(g.Participants) == 0 {
		return problem{400, "Участники не загружены."}
	}
	if len(g.Prizes) == 0 {
		return invalidWinners
	}
	taken := map[int64]bool{}
	needed := 0
	for _, p := range g.Prizes {
		selected := p.selected()
		spots := p.End - p.Start + 1
		if spots < 1 || spots > maxParticipants || len(selected) > spots {
			return invalidWinners
		}
		needed += spots - len(selected)
		for _, w := range selected {
			if w.User <= 0 || taken[w.User] {
				return invalidWinners
			}
			taken[w.User] = true
		}
	}
	if needed == 0 {
		return nil
	}
	var pool []participant
	for _, p := range g.Participants {
		if p.User > 0 && !taken[p.User] {
			pool = append(pool, p)
			taken[p.User] = true
		}
	}
	if needed > len(pool) {
		return problem{400, fmt.Sprintf("Недостаточно доступных участников. Нужно: %d, доступно: %d", needed, len(pool))}
	}
	winners := weighted(pool, needed, randomUnit)
	for i := range g.Prizes {
		p := &g.Prizes[i]
		count := p.End - p.Start + 1 - len(p.selected())
		if count == 0 {
			continue
		}
		if p.Start == p.End {
			winners[0].ID = bson.NilObjectID
			p.Winner = &winners[0]
		} else {
			for j := range count {
				winners[j].ID = bson.NewObjectID()
			}
			p.Winners = append(p.Winners, winners[:count]...)
		}
		winners = winners[count:]
	}
	return nil
}
func (s *service) draw(r *http.Request, g *giveaway) (doc, error) {
	if !g.draft() {
		return nil, missing
	}
	if r.ContentLength != 0 {
		data, err := web.Read(r)
		if err != nil {
			return nil, invalid
		}
		if data["prizes"] != nil {
			g.Prizes, err = parsePrizes(data["prizes"])
			if err != nil {
				return nil, err
			}
		}
	}
	if err := g.fillWinners(); err != nil {
		return nil, err
	}
	if _, err := s.save(r.Context(), g); err != nil {
		return nil, err
	}
	return doc{"prizes": g.Prizes}, nil
}
