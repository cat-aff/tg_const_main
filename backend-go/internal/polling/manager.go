// Package polling owns one long-polling worker per Telegram token. Workers
// run in the standalone server only. They are never started by cmd/rewards.
package polling

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"brandbot/internal/botcopy"
	"brandbot/internal/keyboard"
	"brandbot/internal/promo"
	"brandbot/internal/rewards"
	"brandbot/internal/scenario"
	"brandbot/internal/telegram"
	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type doc = bson.M

// PromoStatus is based on the running worker, not a potentially newer draft.
func (m *Manager) PromoStatus(id string) map[string]any {
	m.mu.Lock()
	w := m.bots[id]
	m.mu.Unlock()
	if w == nil {
		return map[string]any{"state": "stopped"}
	}
	select {
	case <-w.done:
		return map[string]any{"state": "stopped"}
	default:
	}
	blocks := []string{}
	for key, b := range w.blocks {
		if w.promoPage(key, b) {
			blocks = append(blocks, key)
		}
	}
	return map[string]any{"revision": w.revision, "blocks": blocks, "state": w.promos.PageStatus()}
}

type Manager struct {
	PromoReview promo.Review
	ctx         context.Context
	db          *mongo.Database
	tg          *telegram.Gateway
	store       *rewards.Store
	Loyalty     func(context.Context, string, int64) (string, error)
	Sweep       func(context.Context, string)
	mu          sync.Mutex
	lifecycle   sync.Map // bot ID -> *sync.Mutex, independent of health reads
	bots        map[string]*worker
}
type worker struct {
	promos *promo.Client
	*Manager
	sessions           *scenario.Sessions
	id, token, version string
	revision           int64
	studio             bool
	blocks             map[string]*block
	commands           []map[string]string
	cancel             context.CancelFunc
	done               chan struct{}
	last               atomic.Int64
	event              atomic.Int64
	failures           atomic.Int64
	lastStatus         atomic.Int64
	failedAt           atomic.Int64
}
type block struct {
	DailyPromo  bool
	PromoManual bool
	PromoChatID string
	keyboard.Block
	Type, Command, Title, Name, Description                                                                   string
	Text, Message, Success, Failure, SuccessMessage, FailureMessage, FinalSuccessMessage, FinalFailureMessage string
	Assets                                                                                                    []asset
	MediaFiles                                                                                                []telegram.File
	TextFormatted, SuccessFormatted, FailureFormatted                                                         bool
	Questions                                                                                                 []question     `json:"questions"`
	LegacyButtons                                                                                             []legacyButton `json:"-"`
}
type legacyButton struct{ Text, URL string }
type asset struct{ Filename, Type string }
type question struct {
	Text, Message string
	Formatted     bool
	Options       []string
	Buttons       []legacyButton
	MediaFiles    []telegram.File
	Assets        []asset
}

func New(ctx context.Context, db *mongo.Database, tg *telegram.Gateway, store *rewards.Store) *Manager {
	return &Manager{ctx: ctx, db: db, tg: tg, store: store, bots: map[string]*worker{}}
}
func (m *Manager) Validate(ctx context.Context, token string) error {
	_, err := m.identity(ctx, token)
	return err
}
func (m *Manager) identity(ctx context.Context, token string) (person, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var me person
	err := m.tg.Call(ctx, token, "getMe", map[string]any{}, &me)
	return me, err
}

var command = regexp.MustCompile("^[a-z0-9_]{1,32}$")

func (w *worker) promoPage(id string, b *block) bool {
	return !b.PromoManual && w.promos.Matches(id, b.Type, b.DailyPromo)
}

func (w *worker) compile(state doc) error {
	var err error
	botcopy.Prepare(state)
	w.version, err = scenario.Version(state)
	if err != nil {
		return err
	}
	studio := web.Map(state["studio"])
	blocks := web.List(studio["blocks"])
	w.studio = len(blocks) > 0
	if w.studio {
		w.revision = web.Int(studio["revision"])
	} else {
		blocks = web.List(state["blocks"])
	}
	w.blocks = map[string]*block{}
	menu := map[string]string{}
	for _, raw := range blocks {
		data, err := json.Marshal(raw)
		if err != nil {
			return err
		}
		var b block
		if err = json.Unmarshal(data, &b); err != nil {
			return err
		}
		for _, q := range b.Questions {
			b.Block.Questions = append(b.Block.Questions, keyboard.Question{Options: q.Options})
		}
		if !w.studio {
			for _, v := range web.List(web.Map(raw)["buttons"]) {
				item := web.Map(v)
				b.LegacyButtons = append(b.LegacyButtons, legacyButton{web.String(item["text"]), web.String(item["url"])})
			}
		}
		w.blocks[string(b.ID)] = &b
		cmd := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(b.Command), "/"))
		if !command.MatchString(cmd) || menu[cmd] != "" {
			continue
		}
		label := []rune(first(b.Description, b.Name, b.Title, cmd))
		menu[cmd] = string(label[:min(50, len(label))])
	}
	if w.blocks["start"] == nil {
		return scenario.ErrInvalid
	}
	ids := []string{}
	for k := range menu {
		ids = append(ids, k)
	}
	slices.Sort(ids)
	w.commands = []map[string]string{}
	for _, k := range ids[:min(100, len(ids))] {
		w.commands = append(w.commands, map[string]string{"command": k, "description": menu[k]})
	}
	return nil
}
func first(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
func (m *Manager) lock(id string) func() {
	v, _ := m.lifecycle.LoadOrStore(id, &sync.Mutex{})
	lock := v.(*sync.Mutex)
	lock.Lock()
	return lock.Unlock
}
func (m *Manager) Start(ctx context.Context, id string) error {
	defer m.lock(id)()
	return m.start(ctx, id)
}
func (m *Manager) start(ctx context.Context, id string) error {
	if !m.tg.Enabled {
		return telegram.ErrUnavailable
	}
	if err := m.ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	if w := m.bots[id]; w != nil {
		select {
		case <-w.done:
			delete(m.bots, id)
		default:
			m.mu.Unlock()
			return nil
		}
	}
	m.mu.Unlock()
	var bot struct {
		Token string
		State doc `bson:"editorState"`
	}
	if err := m.db.Collection("bots").FindOne(ctx, doc{"id": id, "isActive": true}, options.FindOne().SetProjection(doc{"token": 1, "editorState": 1})).Decode(&bot); err != nil {
		return err
	}
	w := &worker{Manager: m, sessions: scenario.NewLiveSessions(m.db), id: id, token: bot.Token, done: make(chan struct{})}
	if err := w.compile(bot.State); err != nil {
		return err
	}
	if m.PromoReview != nil {
		var chat, block string
		for key, b := range w.blocks {
			if b.Type == "message" && !b.PromoManual && b.DailyPromo && b.PromoChatID != "" {
				if chat != "" {
					chat, block = "", ""
					break
				}
				chat, block = b.PromoChatID, key
			}
		}
		w.promos = promo.NewBound(id, m.PromoReview, chat, block)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.ctx.Err(); err != nil {
		return err
	}
	for _, active := range m.bots {
		if active.token == bot.Token {
			return errors.New("bot already polling")
		}
	}
	run, cancel := context.WithCancel(m.ctx)
	w.cancel = cancel
	m.bots[id] = w
	go func() {
		defer close(w.done)
		defer cancel()
		defer w.last.Store(0)
		w.poll(run)
		if run.Err() == nil {
			log.Printf("polling stopped for bot %s, will reconcile on next check", w.id)
		}
	}()
	return nil
}
func (m *Manager) Stop(id string) {
	defer m.lock(id)()
	m.stop(id)
}
func (m *Manager) stop(id string) {
	m.mu.Lock()
	w := m.bots[id]
	m.mu.Unlock()
	if w != nil {
		w.cancel()
		<-w.done
		m.mu.Lock()
		delete(m.bots, id)
		m.mu.Unlock()
	}
}
func (m *Manager) Reload(id string) {
	defer m.lock(id)()
	m.stop(id)
	_ = m.start(m.ctx, id)
}
func (w *worker) failure(err error) {
	w.failedAt.Store(time.Now().Unix())
	w.failures.Add(1)
	w.lastStatus.Store(int64(telegram.Status(err)))
}
func (m *Manager) Snapshot() map[string]doc {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]doc{}
	for id, w := range m.bots {
		out[id] = doc{"poll": w.last.Load(), "event": w.event.Load(), "failures": w.failures.Load(), "status": w.lastStatus.Load(), "failedAt": w.failedAt.Load()}
	}
	return out
}
func (m *Manager) Active() map[string]bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	active := map[string]bool{}
	for id, w := range m.bots {
		active[id] = time.Since(time.Unix(w.last.Load(), 0)) < 150*time.Second
	}
	return active
}
func (m *Manager) Run() {
	if !m.tg.Enabled {
		return
	}
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	defer func() {
		for id := range m.Active() {
			m.Stop(id)
		}
	}()
	for m.ctx.Err() == nil {
		m.reconcile()
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
func (m *Manager) reconcile() {
	// Capture identities before the read. A concurrent reload may replace
	// a worker while the database is returning an older activation state.
	m.mu.Lock()
	previous := make(map[string]*worker, len(m.bots))
	for id, w := range m.bots {
		previous[id] = w
	}
	m.mu.Unlock()
	cur, err := m.db.Collection("bots").Find(m.ctx, doc{"isActive": true}, options.Find().SetProjection(doc{"id": 1}))
	var bots []struct{ ID string }
	if err != nil || cur.All(m.ctx, &bots) != nil {
		return
	}
	for _, b := range bots {
		delete(previous, b.ID)
		if err := m.Start(m.ctx, b.ID); err != nil && m.ctx.Err() == nil && !errors.Is(err, mongo.ErrNoDocuments) {
			log.Printf("cannot start bot %s (%T)", b.ID, err)
		}
	}
	for id, w := range previous {
		unlock := m.lock(id)
		m.mu.Lock()
		same := m.bots[id] == w
		m.mu.Unlock()
		if same {
			m.stop(id)
		}
		unlock()
	}
}
func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
func (w *worker) poll(ctx context.Context) {
	cutover, err := telegramCutover()
	if err != nil {
		log.Printf("bot %s: invalid BRANDBOT_TELEGRAM_CUTOVER_UNIX", w.id)
		return
	}
	me, err := w.identity(ctx, w.token)
	if err != nil {
		return
	}
	if err := w.tg.Call(ctx, w.token, "deleteWebhook", doc{"drop_pending_updates": false}, nil); err != nil {
		return
	}
	_ = w.tg.Call(ctx, w.token, "setMyCommands", doc{"commands": w.commands}, nil)
	// Confirm initial readiness immediately, then switch to long polling.
	timeout := 0
	offset := int64(0)
	for ctx.Err() == nil {
		var events []json.RawMessage
		err := w.tg.Call(ctx, w.token, "getUpdates", doc{"offset": offset, "timeout": timeout, "allowed_updates": []string{"message", "callback_query", "my_chat_member"}}, &events)
		if err != nil {
			if ctx.Err() == nil {
				w.failure(err)
			}
			if telegram.Status(err) == 401 || telegram.Status(err) == 409 {
				return
			}
			delay := 3 * time.Second
			var failure *telegram.Failure
			if errors.As(err, &failure) && failure.RetryAfter > 0 {
				delay = time.Duration(failure.RetryAfter) * time.Second
			}
			if !sleep(ctx, delay) {
				return
			}
			continue
		}
		// Do not schedule work until Telegram accepts this poller.
		if timeout == 0 && w.promos != nil {
			found := false
			for id, b := range w.blocks {
				if w.promoPage(id, b) {
					found = true
					break
				}
			}
			loop, cancel := context.WithCancel(ctx)
			done := make(chan struct{})
			go func() { defer close(done); w.promos.Run(loop, found) }()
			defer func() { cancel(); <-done }()
		}
		if timeout == 0 && w.Sweep != nil {
			loop, cancel := context.WithCancel(ctx)
			done := make(chan struct{})
			go func() { defer close(done); w.Sweep(loop, w.id) }()
			defer func() { cancel(); <-done }()
		}
		timeout = 25
		w.last.Store(time.Now().Unix())
		// Independent users can run concurrently. A batch is acknowledged only
		// after every ordered user queue is durable.
		var groups [16][]update
		next := offset
		for _, raw := range events {
			// encoding/json keeps decoding other fields after a type error.
			// Retain the ID to acknowledge a malformed payload without
			// dispatching it or poisoning the rest of the batch.
			event := update{ID: -1}
			decodeErr := json.Unmarshal(raw, &event)
			if event.ID < 0 || event.ID >= 1<<53 {
				log.Printf("bot %s: invalid Telegram update ID", w.id)
				continue
			}
			next = max(next, event.ID+1)
			if decodeErr != nil {
				log.Printf("bot %s: invalid Telegram update %d", w.id, event.ID)
				continue
			}
			if !event.accept(cutover, me.Username) {
				continue
			}
			w.event.Store(time.Now().Unix())
			index := uint64(event.sender().ID) % uint64(len(groups))
			groups[index] = append(groups[index], event)
		}
		var wg sync.WaitGroup
		var failed atomic.Bool
		for _, group := range groups {
			if len(group) == 0 {
				continue
			}
			wg.Go(func() {
				for _, event := range group {
					eventCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
					err := w.handle(eventCtx, event)
					cancel()
					if err != nil {
						if ctx.Err() == nil {
							w.failure(err)
							log.Printf("bot %s: retry required for update %d (%T, Telegram status %d)", w.id, event.ID, err, telegram.Status(err))
						}
						failed.Store(true)
						return
					}
					w.last.Store(time.Now().Unix())
				}
			})
		}
		wg.Wait()
		if failed.Load() {
			return
		}
		if len(events) > 0 && next == offset {
			return // no safe offset, avoid a busy loop on malformed responses
		}
		offset = next
	}
}
