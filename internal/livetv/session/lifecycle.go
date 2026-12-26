package session

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// Reap detaches from the hub every attached session whose record is gone,
// expired or ended, and ends one that has been paused for too long.
func (s *Service) Reap(ctx context.Context) (int, error) {
	p := s.cfg.Parts
	if p == nil || p.Hub == nil {
		return 0, nil
	}
	var expired []endEvent
	for _, session := range s.cfg.Store.Settle() {
		expired = append(expired, eventFor(session, livetv.EndExpired))
	}
	defer s.publish(ctx, expired...)
	hub, reaped := p.Hub, 0
	// The running sessions' playback is kept fresh here too, so a session
	// whose player sends no heartbeat, or one that expires, is recorded with
	// what it played at most one pass before.
	attached := hub.Attached()
	reports := playbackReports{}
	for _, id := range attached {
		s.refreshPlaybackFrom(ctx, hub, id, reports)
	}
	for _, id := range attached {
		// Only a record that is gone or ended detaches: a store that could
		// not answer says nothing of the session.
		session, err := s.cfg.Store.Get(ctx, id)
		if err == nil && session.State != livetv.SessionEnded && session.PausedTooLong(s.cfg.Now()) {
			// Its player may go on fetching playlists while it is paused.
			s.end(ctx, id, livetv.EndExpired)
			reaped++
			continue
		}
		if (err == nil && session.State != livetv.SessionEnded) || (err != nil && !errors.Is(err, livetv.ErrNotFound)) {
			continue
		}
		// An expired player may be an abandoned start whose timer is
		// racing this pass. Either path must release an idle feed now.
		if session.EndReason == livetv.EndExpired || errors.Is(err, livetv.ErrNotFound) {
			err = hub.Abandon(ctx, id)
		} else {
			err = hub.Leave(ctx, id)
		}
		if err != nil {
			return reaped, err
		}
		reaped++
	}
	return reaped, nil
}

// Run reaps every ReapInterval until ctx ends or Close is called.
func (s *Service) Run(ctx context.Context) {
	s.mu.Lock()
	if s.closed || s.stopRun != nil {
		s.mu.Unlock()
		return
	}
	ctx, s.stopRun = context.WithCancel(ctx)
	s.runDone = make(chan struct{})
	done := s.runDone
	s.mu.Unlock()
	go func() {
		defer close(done)
		ticker := time.NewTicker(s.cfg.ReapInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if n, err := s.Reap(ctx); err != nil {
					slog.WarnContext(ctx, "live TV sessions were not reaped; the next pass tries again", "component", "tv", "error", err)
				} else if n > 0 {
					slog.DebugContext(ctx, "live TV sessions left the hub after they expired", "component", "tv", "count", n)
				}
			}
		}
	}()
}

// Close stops the reaper and waits for starts to finish recording their
// outcomes. The hub closes first so any viewer waiting on a feed wakes.
func (s *Service) Close(ctx context.Context) error {
	s.mu.Lock()
	s.closed = true
	stop, done := s.stopRun, s.runDone
	s.mu.Unlock()
	if stop != nil {
		stop()
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	drained := make(chan struct{})
	go func() { s.tunes.Wait(); close(drained) }()
	select {
	case <-drained:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
