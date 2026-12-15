package giveaways

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"brandbot/internal/botcopy"
	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
)

const maxParticipants = 25000
const maxSafe = 1<<53 - 1

type giveaway struct {
	ID           bson.ObjectID     `json:"_id" bson:"_id"`
	BotID        string            `json:"botId" bson:"botId"`
	Name         string            `json:"name" bson:"name"`
	Status       string            `json:"status" bson:"status"`
	Description  string            `json:"description" bson:"description"`
	Channels     []string          `json:"selectedChannels" bson:"selectedChannels"`
	Participants []participant     `json:"participants" bson:"participants"`
	Prizes       []prize           `json:"prizes" bson:"prizes"`
	Results      []delivery        `json:"publicationResults" bson:"publicationResults"`
	Background   *string           `json:"backgroundImage" bson:"backgroundImage"`
	Palette      map[string]string `json:"colorPalette" bson:"colorPalette"`
	CreatedAt    time.Time         `json:"createdAt" bson:"createdAt"`
	UpdatedAt    time.Time         `json:"updatedAt" bson:"updatedAt"`
}
type delivery struct {
	Channel   string    `json:"channelId" bson:"channelId"`
	Success   bool      `json:"success" bson:"success"`
	WithVideo *bool     `json:"withVideo,omitempty" bson:"withVideo,omitempty"`
	When      time.Time `json:"when" bson:"when"`
}
type Person struct {
	ID       bson.ObjectID `json:"_id,omitzero" bson:"_id,omitempty"`
	User     int64         `json:"userId" bson:"userId"`
	Username string        `json:"username" bson:"username"`
	First    string        `json:"firstName" bson:"firstName"`
	Last     string        `json:"lastName" bson:"lastName"`
	Project  string        `json:"project" bson:"project"`
}
type participant struct {
	Person `bson:",inline"`
	Weight float64 `json:"weight" bson:"weight"`
}
type prize struct {
	ID      bson.ObjectID `json:"_id" bson:"_id"`
	Start   int           `json:"placeStart" bson:"placeStart"`
	End     int           `json:"placeEnd" bson:"placeEnd"`
	Legacy  int           `json:"place,omitempty" bson:"place,omitempty"`
	Name    string        `json:"name" bson:"name"`
	Image   *string       `json:"prizeImage" bson:"prizeImage"`
	Winner  *Person       `json:"winner" bson:"winner"`
	Winners []Person      `json:"winners" bson:"winners"`
}

var colors = regexp.MustCompile("^#[a-fA-F0-9]{6}$")
var defaults = map[string]string{"backgroundColor": "#1a1a2e", "winnerColor": "#ffd700", "winnerTextColor": "#000000", "participantColor": "#ffffff", "cardColor": "#667eea"}

func (g *giveaway) filter() doc { return doc{"_id": g.ID, "botId": g.BotID} }
func (g *giveaway) delivered() bool {
	for _, r := range g.Results {
		if r.Success {
			return true
		}
	}
	return false
}
func (g *giveaway) draft() bool { return g.Status == "draft" && !g.delivered() }

func (g *giveaway) normalize() {
	if g.Participants == nil {
		g.Participants = []participant{}
	}
	if g.Channels == nil {
		g.Channels = []string{}
	}
	if g.Results == nil {
		g.Results = []delivery{}
	}
	if g.Prizes == nil {
		g.Prizes = []prize{}
	}
	for i := range g.Prizes {
		p := &g.Prizes[i]
		if p.Start == 0 {
			p.Start = max(1, p.Legacy)
		}
		if p.End == 0 {
			p.End = p.Start
		}
		if p.Winners == nil {
			p.Winners = []Person{}
		}
	}
	if g.Palette == nil {
		g.Palette = map[string]string{}
	}
	for key, fallback := range defaults {
		if !colors.MatchString(g.Palette[key]) {
			g.Palette[key] = fallback
		}
	}
}

func (g *giveaway) apply(data doc) error {
	if v, ok := data["name"]; ok {
		g.Name = web.String(v)
	}
	if v, ok := data["description"]; ok {
		g.Description = web.String(v)
	}
	if v, ok := data["selectedChannels"]; ok {
		g.Channels = []string{}
		for _, channel := range web.List(v) {
			g.Channels = append(g.Channels, web.String(channel))
		}
	}
	if data["clearBackground"] == true {
		g.Background = nil
	}
	if v, ok := data["colorPalette"]; ok {
		g.Palette = map[string]string{}
		for key := range defaults {
			g.Palette[key] = web.String(web.Map(v)[key])
		}
	}
	if list, ok := data["prizes"]; ok {
		prizes, err := parsePrizes(list)
		if err != nil {
			return err
		}
		g.Prizes = prizes
	}
	g.normalize()
	return nil
}

func parsePerson(v any) (Person, error) {
	row := web.Map(v)
	id, err := strconv.ParseInt(web.String(row["userId"]), 10, 64)
	if err != nil || id < 1 || id > maxSafe {
		return Person{}, invalidWinners
	}
	return Person{User: id, First: web.String(row["firstName"]), Last: web.String(row["lastName"]), Username: web.String(row["username"]), Project: web.String(row["project"])}, nil
}

func parsePrizes(list any) ([]prize, error) {
	rows := web.List(list)
	if rows == nil && list != nil {
		return nil, invalid
	}
	prizes := make([]prize, 0, len(rows))
	for _, item := range rows {
		row := web.Map(item)
		if row == nil {
			return nil, invalid
		}
		p := prize{ID: bson.NewObjectID(), Name: web.String(row["name"]), Start: int(web.Int(row["placeStart"])), End: int(web.Int(row["placeEnd"])), Winners: []Person{}}
		if id, err := bson.ObjectIDFromHex(web.String(row["_id"])); err == nil {
			p.ID = id
		}
		if p.Start == 0 {
			p.Start = max(1, int(web.Int(row["place"])))
		}
		if p.End == 0 {
			p.End = p.Start
		}
		if p.Start < 1 || p.End < p.Start || p.End > maxParticipants {
			return nil, invalid
		}
		if p.Name == "" {
			p.Name = "Приз"
			if row["place"] != nil {
				p.Name = fmt.Sprintf("Приз %d", p.Start)
			}
		}
		if path := web.String(row["prizeImage"]); path != "" {
			if imagePath(path, "prize_images") == "" {
				return nil, invalid
			}
			p.Image = &path
		}
		if p.Start == p.End {
			if web.Map(row["winner"])["userId"] != nil {
				winner, err := parsePerson(row["winner"])
				if err != nil {
					return nil, err
				}
				p.Winner = &winner
			}
		} else {
			for _, w := range web.List(row["winners"]) {
				winner, err := parsePerson(w)
				if err != nil {
					return nil, err
				}
				winner.ID = bson.NewObjectID()
				p.Winners = append(p.Winners, winner)
			}
		}
		prizes = append(prizes, p)
	}
	return prizes, nil
}

// Keep the stored identity intact. Fall back to the handle or ID in public results.
func (p Person) display() Person {
	if botcopy.Ukrainian(p.First + " " + p.Last) {
		p.First, p.Last = "", ""
	}
	p.Project = botcopy.Safe(p.Project, "")
	p.Username = botcopy.Safe(p.Username, "")
	return p
}

func (p Person) name() string {
	if name := strings.TrimSpace(p.First + " " + p.Last); name != "" {
		return name
	}
	if p.Username != "" {
		return "@" + p.Username
	}
	return fmt.Sprintf("ID: %d", p.User)
}
func (p *Person) complete(user Person) {
	if strings.TrimSpace(p.Username) == "" {
		p.Username = strings.TrimSpace(user.Username)
	}
	if strings.TrimSpace(p.First) == "" {
		p.First = strings.TrimSpace(user.First)
	}
	if strings.TrimSpace(p.Last) == "" {
		p.Last = strings.TrimSpace(user.Last)
	}
}
