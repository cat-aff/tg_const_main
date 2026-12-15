package scenario

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"brandbot/internal/botcopy"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Sessions checkpoints navigation after the caller has processed the step.
type Sessions struct {
	db   *mongo.Database
	live bool
	bots sync.Map // bot ID -> *publication
}

func NewSessions(db *mongo.Database) *Sessions { return &Sessions{db: db} }

// Never share checkpoints with the offline compatibility runner.
func NewLiveSessions(db *mongo.Database) *Sessions { return &Sessions{db: db, live: true} }
func (s *Sessions) collection() *mongo.Collection {
	if s.live {
		return s.db.Collection("bot_dialogs")
	}
	return s.db.Collection("go_scenario_sessions")
}

type Event struct {
	BotID          string `json:"botId"`
	ChatID         int64  `json:"chatId"`
	UserID         int64  `json:"userId"`
	UpdateID       *int64 `json:"updateId"`
	Update         Update `json:"update"`
	LoyaltyEnabled bool   `json:"loyaltyEnabled"`
}

type Answer struct {
	Index   int
	Correct bool
}

// Delivery is evaluated by the single ordered poller for this bot.
// The checkpoint is committed after effects succeed, before acknowledging Telegram.
type Delivery struct {
	Step          Step
	CompletedType string
	From          ID
	Back          bool
	Button        *Button
	Answers       []Answer
	Started       time.Time
	ReplyVisible  bool
}
type Outcome struct {
	Duplicate bool  `json:"duplicate,omitempty"`
	Step      *Step `json:"step,omitempty"`
}

type publication struct {
	mu       sync.Mutex
	key      string
	version  string
	template *machine
}

// Read only revision metadata on cache hits. A legacy publication without
// a reliable timestamp is reloaded to avoid using stale commands.
func (s *Sessions) load(ctx context.Context, botID string) (*machine, string, error) {
	bots := s.db.Collection("bots")
	filter := bson.M{"id": botID, "isActive": true}
	var doc struct {
		ID       bson.ObjectID `bson:"_id"`
		Updated  time.Time     `bson:"updatedAt"`
		Revision *int64        `bson:"revision"`
	}
	err := bots.FindOne(ctx, filter, options.FindOne().SetProjection(bson.M{"updatedAt": 1, "revision": "$editorState.studio.revision"})).Decode(&doc)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, "", ErrInvalid
	}
	if err != nil {
		return nil, "", err
	}
	entry, _ := s.bots.LoadOrStore(botID, &publication{})
	p := entry.(*publication)
	p.mu.Lock()
	defer p.mu.Unlock()
	key := doc.ID.Hex()
	if doc.Revision != nil {
		key += fmt.Sprintf("/studio/%d", *doc.Revision)
	} else if !doc.Updated.IsZero() {
		key += fmt.Sprintf("/legacy/%d", doc.Updated.UnixMilli())
	} else {
		key = ""
	}
	if key == "" || p.template == nil || p.key != key {
		var published struct {
			State bson.M `bson:"editorState"`
		}
		filter["_id"] = doc.ID
		if doc.Revision != nil {
			filter["editorState.studio.revision"] = *doc.Revision
		}
		err = bots.FindOne(ctx, filter, options.FindOne().SetProjection(bson.M{"editorState": 1})).Decode(&published)
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, "", ErrConflict
		}
		if err != nil {
			return nil, "", err
		}
		// Node stores 13-digit legacy IDs as BSON doubles. Extended JSON
		// writes these as 1757925142179.0, unlike String(id) in callbacks.
		if s.live {
			botcopy.Prepare(published.State)
		}
		raw, err := json.Marshal(published.State)
		if err != nil {
			return nil, "", err
		}
		var input Request
		if json.Unmarshal(raw, &input.EditorState) != nil {
			return nil, "", ErrInvalid
		}
		template, err := newMachine(input)
		if err != nil {
			return nil, "", err
		}
		p.key = key
		p.version = fmt.Sprintf("%x", sha256.Sum256(raw))
		p.template = template
	}
	// Published blocks and commands are immutable. Every chat owns its own
	// history, counters and callback lookup.
	m := *p.template
	m.completed = map[ID]bool{}
	return &m, p.version, nil
}

type sessionKey struct {
	Bot  string `bson:"bot"`
	Chat int64  `bson:"chat"`
	User int64  `bson:"user"`
}

type checkpoint struct {
	Started                  time.Time
	Answers                  []Answer
	ReplyVisible             bool
	ID                       sessionKey `bson:"_id"`
	Version                  string
	Updated                  time.Time
	Last                     int64
	Current                  ID
	History                  []ID
	Completed                []ID
	Asking, Finished, Passed bool
	Question, Correct        int
}

func (m *machine) restore(c checkpoint, version string) error {
	for _, id := range c.Completed {
		if b := m.blocks[id]; b.Type == "quiz" || b.Type == "trivia" {
			m.completed[id] = true
		}
	}
	if c.Version != version {
		return nil
	}
	if c.Current != "" || c.Asking {
		block, ok := m.blocks[c.Current]
		if !ok || c.Asking && (block.Type != "quiz" || c.Question < 0 || c.Question >= len(block.Questions)) {
			return ErrInvalid
		}
	}
	m.current, m.history = c.Current, c.History
	m.answers, m.started = c.Answers, c.Started
	m.asking, m.finished, m.passed = c.Asking, c.Finished, c.Passed
	m.question, m.correct = c.Question, c.Correct
	return nil
}

func (m *machine) save(key sessionKey, version string, id int64) checkpoint {
	const historyLimit = 256
	c := checkpoint{Started: m.started, Answers: m.answers, ID: key, Version: version, Last: id, Updated: time.Now(), Current: m.current,
		History: m.history[max(0, len(m.history)-historyLimit):], Asking: m.asking, Finished: m.finished, Passed: m.passed,
		Question: m.question, Correct: m.correct}
	for id := range m.completed {
		c.Completed = append(c.Completed, id)
	}
	return c
}

// Query completion history for this player only, once per publication.
func (s *Sessions) history(ctx context.Context, key sessionKey, m *machine) error {
	for _, kind := range []string{"quiz", "trivia"} {
		var ids []ID
		for id, block := range m.blocks {
			if block.Type == kind {
				ids = append(ids, id)
			}
		}
		if len(ids) == 0 {
			continue
		}
		filter := bson.M{"botId": key.Bot, "userId": key.User, "blockId": bson.M{"$in": ids}}
		if kind == "trivia" {
			filter["success"] = true
		}
		cursor, err := s.db.Collection(kind+"stats").Find(ctx, filter, options.Find().SetProjection(bson.M{"blockId": 1, "_id": 0}))
		if err != nil {
			return err
		}
		var rows []struct {
			BlockID ID `bson:"blockId"`
		}
		if err = cursor.All(ctx, &rows); err != nil {
			return err
		}
		for _, row := range rows {
			m.completed[row.BlockID] = true
		}
	}
	return nil
}

var ErrConflict = errors.New("concurrent update")

// Identical requests racing across workers are acknowledged as duplicates.
// A different concurrent event requires an ordered retry by the caller.
func (s *Sessions) conflict(ctx context.Context, key sessionKey, id int64) (Outcome, error) {
	err := s.collection().FindOne(ctx, bson.M{"_id": key, "last": id}, options.FindOne().SetProjection(bson.M{"_id": 1})).Err()
	if errors.Is(err, mongo.ErrNoDocuments) {
		return Outcome{}, ErrConflict
	}
	if err != nil {
		return Outcome{}, err
	}
	return Outcome{Duplicate: true}, nil
}

func (s *Sessions) Advance(ctx context.Context, event Event) (Outcome, error) {
	return s.Process(ctx, event, "", nil)
}

func Version(state bson.M) (string, error) {
	raw, err := json.Marshal(state)
	return fmt.Sprintf("%x", sha256.Sum256(raw)), err
}

func (s *Sessions) Process(ctx context.Context, event Event, expectedVersion string, deliver func(*Delivery) error) (Outcome, error) {
	if event.BotID == "" || !event.Update.valid() ||
		event.UserID <= 0 || event.UserID >= 1<<53 ||
		event.ChatID == 0 || event.ChatID <= -(1<<53) || event.ChatID >= 1<<53 ||
		event.UpdateID == nil || *event.UpdateID < 0 || *event.UpdateID >= 1<<53 {
		return Outcome{}, ErrInvalid
	}
	m, version, err := s.load(ctx, event.BotID)
	if err != nil {
		return Outcome{}, err
	}
	if expectedVersion != "" && expectedVersion != version {
		return Outcome{}, ErrConflict
	}
	key := sessionKey{event.BotID, event.ChatID, event.UserID}
	sessions := s.collection()
	var previous checkpoint
	err = sessions.FindOne(ctx, bson.M{"_id": key}).Decode(&previous)
	exists := err == nil
	if !exists && !errors.Is(err, mongo.ErrNoDocuments) {
		return Outcome{}, err
	}
	// Telegram may choose a new update_id sequence after a week of inactivity.
	if exists && previous.Last >= *event.UpdateID && time.Since(previous.Updated) < 7*24*time.Hour {
		return Outcome{Duplicate: true}, nil
	}
	m.loyalty = event.LoyaltyEnabled
	if err := m.restore(previous, version); err != nil {
		return Outcome{}, err
	}
	if previous.Version != version {
		if err := s.history(ctx, key, m); err != nil {
			return Outcome{}, err
		}
	}
	from := m.current
	step, err := m.advance(event.Update)
	if err != nil {
		return Outcome{}, err
	}
	next := m.save(key, version, *event.UpdateID)
	if deliver != nil {
		d := Delivery{Step: step, CompletedType: m.completedType, From: from, Back: len(m.history) > 0, Button: m.clicked, Answers: m.answers, Started: m.started, ReplyVisible: previous.ReplyVisible}
		if err := deliver(&d); err != nil {
			return Outcome{}, err
		}
		next.ReplyVisible = d.ReplyVisible
		// Once Telegram accepts a reply, finish the checkpoint even when
		// a reload or shutdown cancels polling at exactly this point.
		if s.live {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
		}
	}
	if exists {
		result, err := sessions.ReplaceOne(ctx, bson.M{"_id": key, "last": previous.Last, "updated": previous.Updated}, next)
		if err != nil {
			return Outcome{}, err
		}
		if result.MatchedCount == 0 {
			return s.conflict(ctx, key, *event.UpdateID)
		}
	} else {
		if _, err := sessions.InsertOne(ctx, next); err != nil {
			if mongo.IsDuplicateKeyError(err) {
				return s.conflict(ctx, key, *event.UpdateID)
			}
			return Outcome{}, err
		}
	}
	return Outcome{Step: &step}, nil
}
