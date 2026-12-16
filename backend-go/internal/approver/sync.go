package approver

import (
	"context"
	"errors"
	"time"

	"brandbot/internal/studio"
	"brandbot/internal/web"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func (s *Service) Run(ctx context.Context) {
	if !s.enabled || s.invalid {
		return
	}
	defer func() {
		s.mu.Lock()
		s.clearLocked()
		s.mu.Unlock()
		s.http.CloseIdleConnections()
	}()
	for ctx.Err() == nil {
		started := time.Now()
		c, err := s.current(ctx)
		if err == nil && c != nil {
			run, cancel := context.WithCancel(ctx)
			stop := context.AfterFunc(c.life, cancel)
			s.sync(run, c)
			stop()
			cancel()
		}
		// With no key, wait for a settings change without contacting the provider.
		// Settings may be saved by another process. Re-read MongoDB even
		// without an in-process wake signal. No MCP calls without a key.
		delay := max(time.Second, refresh-time.Since(started))
		if c == nil {
			delay = 30 * time.Second
		}
		next := time.After(delay)
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		case <-next:
		}
	}
}

func pause(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func (s *Service) sync(ctx context.Context, c *client) {
	filter := doc{"isActive": true, "editorState.studio.referralRoutes.0": doc{"$exists": true}}
	cursor, err := s.db.Collection("bots").Find(ctx, filter, options.Find().SetProjection(doc{"editorState.studio.referralRoutes": 1}))
	if err != nil {
		return
	}
	defer cursor.Close(ctx)
	visited := map[binding]bool{}
	for cursor.Next(ctx) {
		var bot doc
		if cursor.Decode(&bot) != nil {
			return
		}
		for _, entry := range publishedRoutes(bot) {
			if ctx.Err() != nil {
				return
			}
			b := ref(web.Map(entry))
			if visited[b] || !c.allows(b.Chat) {
				continue
			}
			visited[b] = true
			saved, err := s.cachedURL(ctx, b)
			if err != nil {
				return
			}
			if time.Since(saved.Checked) < refresh {
				continue
			}
			for attempt := 0; attempt < 2; attempt++ {
				if active, err := s.current(ctx); err != nil || active != c {
					return
				}
				_, err = s.fetch(ctx, c, b)
				var e *studio.Error
				if !errors.As(err, &e) || e.Status != 429 {
					break
				}
				if attempt == 1 || !pause(ctx, time.Minute) {
					return
				}
			}
			if !pause(ctx, 3*time.Second) {
				return
			}
		}
	}
}
