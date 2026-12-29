package session

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// stoppedAtTouch is the store, whose first touch of a session finds it
// ended by an administrator's stop: what a start sees when the stop comes
// between the hub's answer and the session's record of it.
type stoppedAtTouch struct {
	*Store
	stopped bool
}

func (s *stoppedAtTouch) Touch(ctx context.Context, id string, expiresAt time.Time, change func(*livetv.Session)) (livetv.Session, error) {
	if !s.stopped {
		s.stopped = true
		_ = s.End(ctx, id, livetv.EndStoppedByAdmin)
	}
	return s.Store.Touch(ctx, id, expiresAt, change)
}

// A start whose stream an administrator stopped as it was recorded is told
// it was stopped, not that its session ended: a copy, and a transcode,
// whose charge to the account is the first record of it.
func TestAStartCaughtByAStopIsToldItWasStopped(t *testing.T) {
	for _, channel := range []string{"c1", "t1"} {
		t.Run(channel, func(t *testing.T) {
			f := newFixture(t)
			f.svc.cfg.Store = &stoppedAtTouch{Store: f.store}
			if _, err := f.start(t, alice, channel, "a-1", ""); !errors.Is(err, livetv.ErrStreamStopped) {
				t.Fatalf("the start answered %v, want the stream stopped", err)
			}
			f.eventually(t, "nothing attached", func() bool { return len(f.hub.Ingests()) == 0 })
		})
	}
}

// readsAsItLeaves is a hub that has its first session to leave read just then.
type readsAsItLeaves struct {
	livetv.Hub
	read func(sessionID string)
}

func (h *readsAsItLeaves) Leave(ctx context.Context, sessionID string) error {
	err := h.Hub.Leave(ctx, sessionID)
	if read := h.read; read != nil {
		h.read = nil
		read(sessionID)
	}
	return err
}

// A player polls while its own stop is under way. The session ends as stopped,
// and not as one whose channel failed, which counts as a failure and has the
// player start the channel again.
func TestAReadDuringAStopFindsItStopped(t *testing.T) {
	f := newFixture(t)
	watching := f.mustStart(t, alice, "c1", "a-1", "")
	var read livetv.Session
	f.parts.Hub = &readsAsItLeaves{f.hub, func(id string) { read, _ = f.svc.Get(t.Context(), alice, id) }}
	if err := f.svc.Stop(t.Context(), alice, watching.ID); err != nil {
		t.Fatal(err)
	}
	if held, _ := f.store.Get(t.Context(), watching.ID); held.EndReason != livetv.EndStopped || read.EndReason != livetv.EndStopped {
		t.Fatalf("recorded as %q, and read as %q", held.EndReason, read.EndReason)
	}
	if told := f.events.all(); len(told) != 0 {
		t.Fatalf("told %v of the player's own stop", told)
	}
}

type observingEvents struct {
	*events
	observe func()
}

func (e observingEvents) SessionEnded(ctx context.Context, userID int, profileID, sessionID, reason string) {
	e.observe()
	e.events.SessionEnded(ctx, userID, profileID, sessionID, reason)
}

// The hub detaches before calling the session service. A heartbeat in
// that gap sees the stop, and the first event sees every record finalized.
func TestAdminStopWinsAHeartbeatDuringDetach(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	a := f.mustStart(t, alice, "c1", "one", "")
	b := f.mustStart(t, bob, "c1", "two", "")
	f.svc.cfg.Events = observingEvents{f.events, func() {
		for _, id := range []string{a.ID, b.ID} {
			if session, err := f.store.Get(ctx, id); err != nil || session.EndReason != livetv.EndStoppedByAdmin {
				t.Errorf("stop event preceded final reason for %s: %q, %v", id, session.EndReason, err)
			}
		}
	}}
	f.hub.SetSessionEnder(func(ctx context.Context, ids []string, reason livetv.EndReason) {
		if _, err := f.svc.Heartbeat(ctx, bob, b.ID, livetv.Beat{}); !errors.Is(err, livetv.ErrSessionEnded) {
			t.Errorf("heartbeat after detach: %v", err)
		}
		if got, err := f.svc.Get(ctx, bob, b.ID); err != nil || got.EndReason != livetv.EndStoppedByAdmin {
			t.Errorf("reason after detach: %q, %v", got.EndReason, err)
		}
		f.svc.HubEnded(ctx, ids, reason)
	})
	if _, err := f.hub.StopIngest(ctx, a.IngestID); err != nil {
		t.Fatal(err)
	}
	if got := f.events.all(); len(got) != 2 {
		t.Fatalf("stop events: %v", got)
	}
}

// A tune can be waiting for its source when the hub closes. Keep the
// history writer alive until its reservation has a terminal outcome.
func TestCloseDrainsAnOutstandingReservation(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	history := &recorded{}
	f.store.SetHistory(history)
	gate, entered := make(chan struct{}), make(chan struct{})
	f.parts.Sources = gatedSources{SourceStore: f.sources, id: f.access[livetvfakeProfile(alice)]["c3"].SourceID,
		gate: gate, entered: entered}
	pending := f.startAsync(alice, "c3", "waiting", "")
	<-entered
	if err := f.hub.Close(ctx); err != nil {
		t.Fatal(err)
	}
	expired, cancel := context.WithCancel(ctx)
	cancel()
	err := f.svc.Close(expired)
	close(gate)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("close with a pending tune and no time left: %v", err)
	}
	if err := f.svc.Close(ctx); err != nil {
		t.Fatal(err)
	}
	rows := history.byID()
	if len(rows) != 1 {
		t.Fatalf("%d rows at shutdown", len(rows))
	}
	for _, row := range rows {
		if len(row) != 1 {
			t.Fatalf("recorded a tune %d times", len(row))
		}
		if row[0].EndReason != livetv.EndServerStopped {
			t.Fatalf("shutdown recorded as %q", row[0].EndReason)
		}
	}
	if r := <-pending; !errors.Is(r.err, livetv.ErrNotAvailable) {
		t.Fatalf("pending tune: %v", r.err)
	}
}

// The connection of a channel is kept a while for a viewer who comes back, but
// not for one who went to another channel.
func TestAReleasedChannelIsNotKeptForItsViewer(t *testing.T) {
	f := newFixture(t)
	first := f.mustStart(t, alice, "c1", "a-1", "")
	if err := f.svc.Stop(t.Context(), alice, first.ID); err != nil || len(f.hub.Ingests()) != 1 {
		t.Fatalf("a stop: %v, %d connections", err, len(f.hub.Ingests()))
	}
	again := f.mustStart(t, alice, "c1", "a-2", "")
	if err := f.svc.Release(t.Context(), bob, again.ID); err != nil || len(f.hub.Ingests()) != 1 || !f.hub.IsAttached(again.ID) {
		t.Fatalf("another account released it: %v", err)
	}
	if err := f.svc.Release(t.Context(), alice, again.ID); err != nil {
		t.Fatal(err)
	}
	f.eventually(t, "the connection closed", func() bool { return len(f.hub.Ingests()) == 0 })
	if held, err := f.svc.Get(t.Context(), alice, again.ID); err != nil || held.EndReason != livetv.EndStopped {
		t.Errorf("ended as %q, %v", held.EndReason, err)
	}
}
