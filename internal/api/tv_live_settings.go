package api

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// liveOffSettingsAge is how old the TV settings may be while live channels
// are off. It bounds how late this server learns that another one turned
// them on when no cue says so (watchLiveSwitch).
const liveOffSettingsAge = 30 * time.Second

// liveSettings reads the TV settings for the live core. While live channels
// are on, every read is of the table. While they are off, as on a server
// that never uses them, reads are answered from memory and the table is read
// every liveOffSettingsAge, or at the next read once expire has said that
// the settings may have changed.
type liveSettings struct {
	read func(context.Context) (tv.Settings, error)

	mu    sync.Mutex
	value tv.Settings
	// until is how long value may be answered; zero while live channels are
	// on.
	until time.Time
	// expired counts the calls of expire, so that a read begun before one
	// is not kept.
	expired uint64
}

func (s *liveSettings) Settings(ctx context.Context) (tv.Settings, error) {
	now := time.Now()
	s.mu.Lock()
	value, kept, expired := s.value, now.Before(s.until), s.expired
	s.mu.Unlock()
	if kept {
		return value, nil
	}
	value, err := s.read(ctx)
	if err != nil {
		return value, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.expired == expired {
		s.value, s.until = value, time.Time{}
		if !liveSwitchedOn(value) {
			s.until = now.Add(liveOffSettingsAge)
		}
	}
	return value, nil
}

// expire makes the next read one of the table.
func (s *liveSettings) expire() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.until = time.Time{}
	s.expired++
}

func liveSwitchedOn(s tv.Settings) bool { return s.Enabled && s.LiveEnabled }

// watchLiveSwitch calls changed when another server says that TV or live
// channels were turned on or off, or when a cue that may have said so was
// lost, until ctx ends.
func watchLiveSwitch(ctx context.Context, hub tv.CueHub, changed func(context.Context)) {
	envelopes, dropped, unsubscribe := hub.SubscribeNotifyDrops(evt.ChannelTV)
	self := hub.SourceID()
	go func() {
		defer unsubscribe()
		for {
			select {
			case <-ctx.Done():
				return
			case envelope, open := <-envelopes:
				if !open {
					return
				}
				var cue tv.Cue
				if envelope.Event != tv.EventGuideChanged || (self != "" && envelope.SourceID == self) ||
					json.Unmarshal(envelope.Data, &cue) != nil || !cue.Everyone {
					continue
				}
			case <-dropped:
			}
			changed(ctx)
		}
	}()
}
