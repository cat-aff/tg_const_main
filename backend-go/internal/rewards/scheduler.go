package rewards

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"time"

	"brandbot/internal/periods"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Only successful checks are deferred. User projections still detect changes
// to the subscription clock or flags between full allocation reconciliations.
const reconcileAfter = 6 * time.Hour

type SweepProgress struct {
	Status      string `json:"status"`
	Checked     int64  `json:"checked"`
	Total       int64  `json:"total"`
	Errors      int    `json:"errors"`
	Error       string `json:"error,omitempty"`
	CurrentUser int64  `json:"currentUser,omitempty"`
	Deferred    int64  `json:"deferred"`
}

type Scheduler struct {
	store  *Store
	member Membership
	bots   sync.Map // string -> *botSchedule
}

func NewScheduler(store *Store, member Membership) *Scheduler {
	return &Scheduler{store: store, member: member}
}

type botSchedule struct {
	mu            sync.Mutex
	config        Config
	cursor, upper bson.ObjectID
	progress      SweepProgress
	pending       map[bson.ObjectID]deadline
	cycle         uint64
}

type deadline struct {
	userID, started, paused, next int64
	cycle                         uint64
}

func (d deadline) valid(req Check, now time.Time, due []string) bool {
	u := req.User
	if !u.Subscribed || u.Started == nil || u.ID != d.userID || u.Started.UnixMilli() != d.started || u.Paused != d.paused || now.UnixMilli() >= d.next {
		return false
	}
	// A previously issued flag disappearing is actionable immediately.
	for _, id := range due {
		flags := u.BuiltIn
		if periods.Custom.MatchString(id) {
			flags = u.Custom
		}
		if !flags[id] {
			return false
		}
	}
	return true
}

func (b *botSchedule) remember(id bson.ObjectID, u User, now time.Time, next int64, res Result) {
	delete(b.pending, id)
	if res.Status != "processed" && res.Status != "not_due" || res.Errors != 0 || res.NoStock != 0 {
		return
	}
	limit := now.Add(reconcileAfter).UnixMilli()
	if next == 0 || next > limit {
		next = limit
	}
	b.pending[id] = deadline{userID: u.ID, started: u.Started.UnixMilli(), paused: u.Paused, next: next, cycle: b.cycle}
}

func (b *botSchedule) reset(config Config) {
	b.cursor = bson.NilObjectID
	b.config = config
	b.pending = make(map[bson.ObjectID]deadline)
	b.progress = SweepProgress{Status: "disabled"}
}

type sweepUser struct {
	ID   bson.ObjectID `bson:"_id"`
	User `bson:",inline"`
}

func (b *botSchedule) page(ctx context.Context, users *mongo.Collection, bot string, size int) ([]sweepUser, error) {
	filter := bson.M{"botId": bot, "isSubscribed": true, "loyaltyStartedAt": bson.M{"$ne": nil}}
	first := b.cursor.IsZero()
	limit := size
	if first {
		// A small cohort can be counted and read in the same indexed query.
		limit++
	} else {
		filter["_id"] = bson.M{"$gt": b.cursor, "$lte": b.upper}
	}
	projection := bson.M{"userId": 1, "isSubscribed": 1, "loyaltyStartedAt": 1, "pausedTime": 1, "loyaltyRewards": 1, "customLoyaltyRewards": 1}
	cursor, err := users.Find(ctx, filter, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}).SetLimit(int64(limit)).SetProjection(projection))
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	page := make([]sweepUser, 0, limit)
	for cursor.Next(ctx) {
		var u sweepUser
		if err := cursor.Decode(&u); err != nil {
			// A malformed legacy user must not block later users forever.
			id, ok := cursor.Current.Lookup("_id").ObjectIDOK()
			if !ok {
				return nil, err
			}
			u = sweepUser{ID: id}
		}
		page = append(page, u)
	}
	if err := cursor.Err(); err != nil || !first {
		return page, err
	}
	total := int64(len(page))
	if len(page) > size {
		// Freeze the upper bound so new arrivals cannot extend this pass forever.
		var last struct {
			ID bson.ObjectID `bson:"_id"`
		}
		err = users.FindOne(ctx, filter, options.FindOne().SetProjection(bson.M{"_id": 1}).SetSort(bson.D{{Key: "_id", Value: -1}})).Decode(&last)
		if errors.Is(err, mongo.ErrNoDocuments) {
			b.reset(b.config)
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		b.upper = last.ID
		filter["_id"] = bson.M{"$lte": b.upper}
		total, err = users.CountDocuments(ctx, filter)
		if err != nil {
			return nil, err
		}
		page = page[:size]
	} else if len(page) > 0 {
		b.upper = page[len(page)-1].ID
	}
	b.cycle++
	b.progress = SweepProgress{Status: "running", Total: total}
	return page, nil
}

func (s *Scheduler) check(ctx context.Context, b *botSchedule, bot string, u sweepUser) {
	if u.User.ID <= 0 || u.User.ID >= 1<<53 || u.Started == nil {
		b.progress.Errors++
		b.progress.Error = "Ошибка проверки/выдачи (USER)"
		return
	}
	now := time.Now()
	req := Check{BotID: bot, User: u.User, Config: b.config}
	due, status, next, err := req.plan(now)
	if cached, ok := b.pending[u.ID]; ok && cached.valid(req, now, due) {
		cached.cycle = b.cycle
		b.pending[u.ID] = cached
		b.progress.Deferred++
		return
	}
	var res Result
	if err == nil {
		res, err = s.store.checkDue(ctx, req, s.member, due, status)
	}
	if err != nil {
		delete(b.pending, u.ID)
		b.progress.Errors++
		b.progress.Error = "Ошибка проверки/выдачи (REWARDS)"
		return
	}
	b.remember(u.ID, u.User, now, next, res)
	b.progress.Errors += res.Errors
	if res.Error != "" {
		b.progress.Error = res.Error
	}
}

// RunBatch is driven by the existing bot timer. It starts no polling loops
// and keeps no subscription data or delivery state outside the current process.
func (s *Scheduler) RunBatch(ctx context.Context, bot string, size int) (SweepProgress, error) {
	if bot == "" || size < 1 || size > 50 {
		return SweepProgress{}, errors.New("invalid batch")
	}
	state, _ := s.bots.LoadOrStore(bot, &botSchedule{})
	b := state.(*botSchedule)
	if !b.mu.TryLock() {
		return SweepProgress{}, errors.New("sweep already running")
	}
	defer b.mu.Unlock()

	var config struct {
		Config `bson:",inline"`
		Auto   *bool `bson:"autoCheck"`
	}
	db := s.store.db
	// A queued timer from a stopped bot must not start a new award batch.
	err := db.Collection("bots").FindOne(ctx, bson.M{"id": bot, "isActive": true}, options.FindOne().SetProjection(bson.M{"_id": 1})).Err()
	if errors.Is(err, mongo.ErrNoDocuments) {
		b.reset(Config{})
		return b.progress, nil
	}
	if err != nil {
		return SweepProgress{}, err
	}
	err = db.Collection("loyaltyconfigs").FindOne(ctx, bson.M{"botId": bot}).Decode(&config)
	if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return SweepProgress{}, err
	}
	if !config.Enabled || config.Auto != nil && !*config.Auto {
		b.reset(Config{})
		return b.progress, nil
	}
	if !reflect.DeepEqual(b.config, config.Config) {
		b.reset(config.Config)
	}
	page, err := b.page(ctx, db.Collection("users"), bot, size)
	if err != nil {
		return SweepProgress{}, err
	}
	for _, u := range page {
		// Leave enough time for a complete Telegram timeout and a Mongo write.
		// Resume from the last processed ID if slow responses split this page.
		if until, ok := ctx.Deadline(); ok && time.Until(until) < 12*time.Second {
			return b.progress, nil
		}
		if err := ctx.Err(); err != nil {
			return SweepProgress{}, err
		}
		s.check(ctx, b, bot, u)
		b.cursor = u.ID
		b.progress.CurrentUser = u.User.ID
		b.progress.Checked++
	}
	if len(page) < size || b.cursor == b.upper {
		b.cursor = bson.NilObjectID
		b.progress.Status = "completed"
		for id, d := range b.pending {
			if d.cycle != b.cycle {
				delete(b.pending, id)
			}
		}
	}
	return b.progress, nil
}
