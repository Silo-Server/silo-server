package session

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/hub"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// withAllowances has the fixture's accounts held to limits, and ranked by them
// when a source is full.
func withAllowances(t *testing.T, limits map[int]playback.SessionLimits) *fixture {
	t.Helper()
	f := newFixture(t)
	manager := playback.NewSessionManager(0, 0)
	manager.SetLimitProvider(func(_ context.Context, userID int) (playback.SessionLimits, error) { return limits[userID], nil })
	account := Limits{Playback: manager}
	f.svc.cfg.Limits = account
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := f.hub.Close(ctx); err != nil {
		t.Fatal(err)
	}
	f.hub = hub.New(hub.Config{Parts: f.parts, Owners: f.owners, Grace: time.Hour, Allowance: account.Allowance,
		Settings: func(context.Context) (tv.Settings, error) { return tv.DefaultSettings(), nil }})
	f.parts.Hub = f.hub
	f.hub.SetSessionEnder(f.svc.HubEnded)
	return f
}

// TestAStoppedViewerIsToldWhy: a reserved stream takes the one connection of a
// source from a conditional one. The session ends as outranked, its player is
// told once, and its next start is refused for the source without ending the
// stream that took its place.
func TestAStoppedViewerIsToldWhy(t *testing.T) {
	f := withAllowances(t, map[int]playback.SessionLimits{
		alice.Scope.UserID: {ConditionalLiveStreams: 1, LiveStreamPriority: 100},
		bob.Scope.UserID:   {ReservedLiveStreams: 1},
	})
	watched := f.mustStart(t, alice, "c1", "a-1", "")
	taken := f.mustStart(t, bob, "c2", "b-1", "")
	ended, err := f.svc.Get(t.Context(), alice, watched.ID)
	if err != nil || ended.State != livetv.SessionEnded || ended.EndReason != livetv.EndOutranked {
		t.Fatalf("the stopped session is %+v, %v", ended, err)
	}
	f.eventually(t, "one event", func() bool { return slices.Equal(f.events.all(), []string{watched.ID + " outranked"}) })
	if _, err := f.start(t, alice, "c1", "a-2", ""); scopeOf(err) != livetv.LimitSource {
		t.Fatalf("trying again: %v, want the source full", err)
	}
	if !f.hub.IsAttached(taken.ID) {
		t.Fatal("the stream that took the connection ended")
	}
}

// TestChangingChannelKeepsTheReservedPlace: an account's first player stays its
// reserved one when it changes channel after a second player began.
func TestChangingChannelKeepsTheReservedPlace(t *testing.T) {
	f := withAllowances(t, map[int]playback.SessionLimits{alice.Scope.UserID: {ReservedLiveStreams: 1, ConditionalLiveStreams: 1}})
	first := f.mustStart(t, alice, "c3", "tv-1", "")
	f.clock.Advance(time.Minute)
	phone := f.mustStart(t, alice2, "t1", "phone-1", "")
	f.clock.Advance(time.Minute)
	switched := f.mustStart(t, alice, "c1", "tv-2", first.ID)
	got := f.hub.Standings(t.Context()).Sessions
	if !got[switched.ID].Reserved || got[phone.ID].Reserved {
		t.Fatalf("standings %+v, want the player that began first reserved", got)
	}
}

// TestReservedAndConditionalStreamsLimitAnAccount: together they are how many
// live streams it may have, an unlimited conditional count lifts that, and none
// at all is none.
func TestReservedAndConditionalStreamsLimitAnAccount(t *testing.T) {
	for name, test := range map[string]struct {
		limits playback.SessionLimits
		most   int
	}{
		"both together":         {playback.SessionLimits{ReservedLiveStreams: 1, ConditionalLiveStreams: 1}, 2},
		"none":                  {playback.SessionLimits{}, 0},
		"unlimited conditional": {playback.SessionLimits{ReservedLiveStreams: 1, ConditionalLiveStreams: -1}, 3},
		"within the total":      {playback.SessionLimits{MaxStreams: 1, ReservedLiveStreams: 2}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			f := withAllowances(t, map[int]playback.SessionLimits{alice.Scope.UserID: test.limits})
			started := 0
			for _, player := range []string{"tv", "phone", "tablet"} {
				viewer := alice
				viewer.PlayerInstanceID = player
				if _, err := f.start(t, viewer, "c3", player, ""); err == nil {
					started++
				} else if scopeOf(err) != livetv.LimitAccount {
					t.Fatal(err)
				}
			}
			if started != test.most {
				t.Fatalf("%d streams started, want %d", started, test.most)
			}
		})
	}
}

// slowAccess holds the access check of one attempt's channel until it is let go.
type slowAccess struct {
	livetv.Access
	channel       string
	entered, gate chan struct{}
}

func (a slowAccess) LiveAccess(ctx context.Context, scope access.Scope, channelID string, now time.Time) (livetv.LiveAccess, error) {
	if channelID == a.channel {
		close(a.entered)
		<-a.gate
	}
	return a.Access.LiveAccess(ctx, scope, channelID, now)
}

// TestAStartThatWasHeldUpDoesNotTakeAReservedPlace: the player the account
// admitted first keeps its reserved stream, however long before that another
// player's request came in. Otherwise both could end a channel as the account's
// one reserved stream.
func TestAStartThatWasHeldUpDoesNotTakeAReservedPlace(t *testing.T) {
	f := withAllowances(t, map[int]playback.SessionLimits{alice.Scope.UserID: {ReservedLiveStreams: 1, ConditionalLiveStreams: 1}})
	slow := slowAccess{f.parts.Access, "c3", make(chan struct{}), make(chan struct{})}
	f.parts.Access = slow
	pending := f.startAsync(alice, "c3", "slow", "")
	<-slow.entered
	f.clock.Advance(time.Second)
	first := f.mustStart(t, alice2, "t1", "quick", "")
	close(slow.gate)
	second := <-pending
	if second.err != nil {
		t.Fatal(second.err)
	}
	got := f.hub.Standings(t.Context()).Sessions
	if !got[first.ID].Reserved || got[second.session.ID].Reserved {
		t.Fatalf("standings %+v, want the player admitted first reserved", got)
	}
}

// TestASlowEventServiceDoesNotHoldUpTheStart: the start that ended a channel
// claims its connection without waiting until every viewer was told.
func TestASlowEventServiceDoesNotHoldUpTheStart(t *testing.T) {
	f := withAllowances(t, map[int]playback.SessionLimits{
		alice.Scope.UserID: {ConditionalLiveStreams: 1},
		bob.Scope.UserID:   {ReservedLiveStreams: 1},
	})
	watched := f.mustStart(t, alice, "c1", "a-1", "")
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	defer release()
	f.svc.cfg.Events = observingEvents{f.events, func() { <-gate }}
	pending := f.startAsync(bob, "c2", "b-1", "")
	select {
	case got := <-pending:
		if got.err != nil || got.session.State != livetv.SessionReady {
			t.Fatalf("the start answers %q, %v while the event service is slow, want it ready", got.session.State, got.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the start waits for the event service")
	}
	if ended, err := f.svc.Get(t.Context(), alice, watched.ID); err != nil || ended.EndReason != livetv.EndOutranked {
		t.Fatalf("the stopped session is %+v, %v", ended, err)
	}
	release()
	f.eventually(t, "the event", func() bool { return slices.Equal(f.events.all(), []string{watched.ID + " outranked"}) })
}

// TestAStartOutrankedWhileItFillsItsBufferIsRefused: its channel is ready, but
// its viewer sees nothing yet. The start answers that the source is full, as one
// whose channel was not ready does.
func TestAStartOutrankedWhileItFillsItsBufferIsRefused(t *testing.T) {
	f := withAllowances(t, map[int]playback.SessionLimits{
		alice.Scope.UserID: {ConditionalLiveStreams: 1},
		bob.Scope.UserID:   {ReservedLiveStreams: 1},
	})
	f.parts.Packager = &agingPackager{clock: f.clock}
	f.svc.cfg.Fill = time.Minute
	refused := make(chan error, 1)
	go func() {
		_, err := f.svc.Start(context.WithoutCancel(t.Context()), livetv.StartRequest{Viewer: alice, ChannelID: "c1", AttemptID: "a-1",
			InstallationID: installation, Buffer: livetv.MaxBuffer})
		refused <- err
	}()
	f.eventually(t, "the channel to be ready", func() bool {
		ingests := f.hub.Ingests()
		return len(ingests) == 1 && ingests[0].State == livetv.IngestReady
	})
	f.mustStart(t, bob, "c2", "b-1", "")
	if err := <-refused; scopeOf(err) != livetv.LimitSource {
		t.Fatalf("the start answers %v, want the source full", err)
	}
}
