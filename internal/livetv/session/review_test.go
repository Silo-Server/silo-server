package session

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/livetvfake"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/policy"
	"github.com/Silo-Server/silo-server/internal/tv"
)

func livetvfakeProfile(v livetv.Viewer) livetvfake.Profile {
	return livetvfake.Profile{UserID: v.Scope.UserID, ProfileID: v.Scope.ProfileID}
}

func (f *fixture) eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within 5 s", what)
		}
		time.Sleep(time.Millisecond) //nolint:forbidigo // the poll interval of a wait on observable state.
	}
}

// reserved reports that n of the account's starts hold a reservation.
func (f *fixture) reserved(t *testing.T, userID, n int) func() bool {
	return func() bool { return f.held(t, userID) == n }
}

// held is how many sessions an account has that have not ended, however many
// players have them.
func (f *fixture) held(t *testing.T, userID int) int {
	t.Helper()
	sessions, _ := f.store.List(t.Context(), livetv.SessionFilter{UserID: userID})
	return len(sessions)
}

type result struct {
	session livetv.Session
	err     error
}

func (f *fixture) startAsync(viewer livetv.Viewer, channel, attempt, replace string) <-chan result {
	out := make(chan result, 1)
	go func() {
		session, err := f.svc.Start(context.Background(), livetv.StartRequest{Viewer: viewer, ChannelID: channel, AttemptID: attempt,
			ReplaceSessionID: replace, InstallationID: installation})
		out <- result{session, err}
	}()
	return out
}

// abandonStart starts a channel, gives the request up once the start is
// reserved, and answers the session's id.
func (f *fixture) abandonStart(t *testing.T, viewer livetv.Viewer, channel, attempt string) string {
	t.Helper()
	ctx, giveUp := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := f.svc.Start(ctx, livetv.StartRequest{Viewer: viewer, ChannelID: channel, AttemptID: attempt, InstallationID: installation})
		done <- err
	}()
	var id string
	f.eventually(t, "the reservation", func() bool {
		held, _ := f.store.List(t.Context(), livetv.SessionFilter{PlayerInstanceID: viewer.PlayerInstanceID, UserID: viewer.Scope.UserID, ChannelID: channel})
		if len(held) == 1 {
			id = held[0].ID
		}
		return id != ""
	})
	giveUp()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("a request that was given up: %v", err)
	}
	return id
}

// TestARepeatWaitsForTheAttemptInFlight: a retry that arrives while the
// first request of its attempt is still starting is answered what the first
// one is answered, a refusal as well as a session.
func TestARepeatWaitsForTheAttemptInFlight(t *testing.T) {
	for _, refused := range []bool{true, false} {
		f := newFixture(t)
		f.feeder.gate = make(chan struct{})
		if refused {
			f.feeder.startErr = livetv.ErrUpstreamDenied
		}
		captured := make(chan livetv.Session)
		f.svc.cfg.Store = &staleCreate{Store: f.store, captured: captured}
		first := f.startAsync(alice, "c3", "a-1", "")
		f.eventually(t, "the first reservation", f.reserved(t, 1, 1))
		again := f.startAsync(alice, "c3", "a-1", "")
		if held := <-captured; held.State != livetv.SessionStarting {
			t.Fatalf("repeat captured %q", held.State)
		}
		close(f.feeder.gate)
		one, two := <-first, <-again
		if refused && (!errors.Is(one.err, livetv.ErrUpstreamDenied) || !errors.Is(two.err, livetv.ErrUpstreamDenied)) {
			t.Fatalf("a refused attempt: %v, then the repeat %v (%+v)", one.err, two.err, two.session)
		}
		if !refused && (one.err != nil || two.err != nil || two.session.ID != one.session.ID || two.session.State != livetv.SessionReady) {
			t.Fatalf("a started attempt: %+v %v, then the repeat %+v %v", one.session, one.err, two.session, two.err)
		}
	}
}

// refusingFirst refuses an account's first stream, as a playback session
// that then ends would, and admits a stream while no live one runs.
type refusingFirst struct {
	mu    sync.Mutex
	calls int
}

func (r *refusingFirst) AdmitStream(_ context.Context, _ int, live, _ livetv.AccountCounts) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	if r.calls == 1 || live.Streams > 0 {
		return &livetv.LimitError{Scope: livetv.LimitAccount}
	}
	return nil
}

func (r *refusingFirst) AdmitTranscode(context.Context, int, livetv.AccountCounts, livetv.AccountCounts) error {
	return nil
}

// slowRefuse lets another start run while a refusal is being recorded.
type slowRefuse struct {
	*Store
	during func()
	once   sync.Once
}

func (s *slowRefuse) Refuse(ctx context.Context, id string, refusal livetv.Refusal, retry livetv.Retry) error {
	s.once.Do(s.during)
	return s.Store.Refuse(ctx, id, refusal, retry)
}

// TestARefusalIsRecordedBeforeTheNextStartCounts: a start of the same
// account does not count a reservation that is being refused.
func TestARefusalIsRecordedBeforeTheNextStartCounts(t *testing.T) {
	f := newFixture(t)
	f.svc.cfg.Limits = &refusingFirst{}
	var second <-chan result
	f.svc.cfg.Store = &slowRefuse{Store: f.store, during: func() {
		second = f.startAsync(alice2, "c3", "phone-1", "")
		// Gives the second start the time to count while the first is being
		// refused, if the account lets it.
		time.Sleep(200 * time.Millisecond) //nolint:forbidigo // the window in which the second start must wait
	}}
	if _, err := f.start(t, alice, "c3", "a-1", ""); scopeOf(err) != livetv.LimitAccount {
		t.Fatalf("the first start: %v", err)
	}
	if r := <-second; r.err != nil {
		t.Fatalf("a start of the same account counted a refused reservation: %v", r.err)
	}
}

// TestConcurrentTranscodeStartsKeepTheAccountLimit: transcoding starts of
// one account that join together are charged one at a time: no more pass
// than its transcode limit.
func TestConcurrentTranscodeStartsKeepTheAccountLimit(t *testing.T) {
	f := newFixture(t)
	f.limits.MaxTranscodes = 1
	f.feeder.gate = make(chan struct{})
	one, two := f.startAsync(alice, "t1", "a-1", ""), f.startAsync(alice2, "t2", "phone-1", "")
	f.eventually(t, "both reservations", f.reserved(t, 1, 2))
	close(f.feeder.gate)
	admitted := 0
	for _, r := range []result{<-one, <-two} {
		switch {
		case r.err == nil:
			admitted++
		case scopeOf(r.err) != livetv.LimitConversions:
			t.Fatalf("start: %v", r.err)
		}
	}
	if _, transcodes, _ := f.store.CountAccount(t.Context(), 1); admitted != 1 || transcodes != 1 {
		t.Fatalf("%d admitted, %d charged, under a transcode limit of one", admitted, transcodes)
	}
}

// playbackRace admits a live transcode as Limits does, then lets a library
// transcode of the account start in the gap before the live one would be
// charged.
type playbackRace struct {
	Limits
	sessions *playback.SessionManager
	started  error
}

func (p *playbackRace) AdmitTranscode(ctx context.Context, userID int, live, remote livetv.AccountCounts) error {
	if err := p.Limits.AdmitTranscode(ctx, userID, live, remote); err != nil {
		return err
	}
	_, p.started = p.sessions.StartSession(userID, "alice", 1, playback.PlayTranscode, false)
	return nil
}

type oneTranscode struct{ *playback.SessionManager }

func (oneTranscode) LimitsForUser(context.Context, int) (playback.SessionLimits, error) {
	return playback.SessionLimits{MaxTranscodes: 1, ConditionalLiveStreams: models.UnlimitedLiveStreams}, nil
}

// TestALiveAndALibraryTranscodeDoNotBothPass: a library transcode that
// starts while a live transcode is being admitted sees it.
func TestALiveAndALibraryTranscodeDoNotBothPass(t *testing.T) {
	f := newFixture(t)
	library := playback.NewSessionManager(0, 1)
	library.SetOtherStreams(f.store.CountAccount)
	race := &playbackRace{Limits: Limits{Playback: oneTranscode{library}}, sessions: library}
	f.svc.cfg.Limits = race
	live := f.mustStart(t, alice, "t1", "a-1", "")
	if !live.ChargedTranscode || !errors.Is(race.started, playback.ErrTooManyTranscodes) {
		t.Fatalf("live transcode charged %t, library start returned %v", live.ChargedTranscode, race.started)
	}
}

// Another server can be playing a library item on this same account.
// Count that stream at tune and its transcode at both start and replan.
// A denied switch keeps the old copy and none of the failed charges.
func TestAdmissionCountsAnotherServersLibraryPlayback(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	remote := playback.NewSessionManager(0, 0)
	library, err := remote.StartSession(alice.Scope.UserID, "alice", 1, playback.PlayTranscode, false)
	if err != nil {
		t.Fatal(err)
	}
	var lock sync.Mutex
	f.svc.cfg.AcquireAccount = func(_ context.Context, userID int, _ string) (int, int, func(), error) {
		if !lock.TryLock() {
			t.Fatal("an earlier admission did not release the account")
		}
		streams, transcodes := remote.PlaybackCounts(userID)
		return streams, transcodes, lock.Unlock, nil
	}
	f.limits.MaxStreams, f.limits.MaxTranscodes = 1, 1
	if _, err := f.start(t, alice, "c1", "full", ""); scopeOf(err) != livetv.LimitAccount {
		t.Fatalf("stream beside remote library playback: %v", err)
	}
	f.limits.MaxStreams = 2
	copying := f.mustStart(t, alice, "c1", "copy", "")
	if _, err := f.start(t, alice, "t2", "switch", copying.ID); scopeOf(err) != livetv.LimitConversions {
		t.Fatalf("transcoding switch beside remote library playback: %v", err)
	}
	if err := f.svc.AdmitReplan(ctx, []string{copying.ID}); scopeOf(err) != livetv.LimitConversions {
		t.Fatalf("replan beside remote library playback: %v", err)
	}
	if err := remote.StopSession(library.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.AdmitReplan(ctx, []string{copying.ID}); err != nil {
		t.Fatalf("replan after remote playback stopped: %v", err)
	}
}

// gatedSources holds GetPlaybackSource of one source until gate is closed.
type gatedSources struct {
	livetv.SourceStore
	id      string
	gate    chan struct{}
	entered chan struct{}
}

func (g gatedSources) GetPlaybackSource(ctx context.Context, id string) (livetv.Source, error) {
	if id == g.id {
		if g.entered != nil {
			close(g.entered)
		}
		<-g.gate
	}
	return g.SourceStore.GetPlaybackSource(ctx, id)
}

// TestARefusedSwitchKeepsTheSessionItWouldReplace: a switch refused before
// anything was given up leaves the channel the player shows as it was, also
// when the refused start took the place of another unfinished one.
func TestARefusedSwitchKeepsTheSessionItWouldReplace(t *testing.T) {
	f := newFixture(t)
	f.mustStart(t, bob, "c1", "b-1", "")
	playing := f.mustPlay(t, alice, "c3", "a-1", "")
	// Another viewer of it keeps a switch within the source from closing it.
	f.mustPlay(t, alice2, "c3", "p-1", "")
	f.feeder.gate = make(chan struct{})
	unfinished := f.startAsync(alice, "t1", "a-2", playing.ID)
	f.eventually(t, "the switch on its way", f.reserved(t, 1, 3))
	if _, err := f.start(t, alice, "c2", "a-3", playing.ID); scopeOf(err) != livetv.LimitSource {
		t.Fatalf("a switch to a full source: %v", err)
	}
	if r := <-unfinished; r.err != nil || r.session.EndReason != livetv.EndReplaced {
		t.Fatalf("the unfinished switch: %+v, %v", r.session, r.err)
	}
	if _, err := f.svc.Heartbeat(t.Context(), alice, playing.ID, livetv.Beat{}); err != nil || !f.hub.IsAttached(playing.ID) {
		t.Fatalf("the channel the player shows was lost to a refused switch: %v", err)
	}
}

// A switch may have a free source and server slot but still need
// account admission. The old channel stays playable on refusal. When
// switching from a charged transcode, its own charge can be reused.
func TestSwitchPaysOnlyForTheTranscodeItKeeps(t *testing.T) {
	f := newFixture(t)
	f.limits.MaxTranscodes = 1
	charged := f.mustStart(t, alice2, "t1", "phone", "")
	copying := f.mustStart(t, alice, "c1", "tv", "")
	if _, err := f.start(t, alice, "t2", "blocked", copying.ID); scopeOf(err) != livetv.LimitConversions {
		t.Fatalf("switch past the transcode limit: %v", err)
	}
	if _, err := f.svc.Heartbeat(t.Context(), alice, copying.ID, livetv.Beat{}); err != nil || !f.hub.IsAttached(copying.ID) {
		t.Fatalf("the original channel was lost after a refusal: %v", err)
	}
	// A second viewer keeps the old ingest open while the phone switches.
	f.mustStart(t, bob, "t1", "shared", "")
	next := f.mustStart(t, alice2, "t2", "switch", charged.ID)
	if next.ReleasedFirst || !next.ChargedTranscode || f.hub.IsAttached(charged.ID) {
		t.Fatalf("charged switch kept the wrong stream: %+v", next)
	}
}

// A tune waiting on a source read cannot cross a loss and reacquisition
// of the playback lease.
func TestSuspensionFencesPendingTunes(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	running := f.mustStart(t, alice, "c1", "running", "")
	gate, entered := make(chan struct{}), make(chan struct{})
	f.parts.Sources = gatedSources{SourceStore: f.sources, id: f.access[livetvfakeProfile(alice)]["c3"].SourceID,
		gate: gate, entered: entered}
	pending := f.startAsync(bob, "c3", "waiting", "")
	<-entered
	if err := f.hub.Suspend(ctx); err != nil {
		t.Fatal(err)
	}
	if ended, _ := f.svc.Get(ctx, alice, running.ID); ended.EndReason != livetv.EndServerStopped || f.owners.Usage().Claims != 0 {
		t.Fatalf("after lease loss: reason %q, claims %d", ended.EndReason, f.owners.Usage().Claims)
	}
	if _, err := f.start(t, alice, "c1", "suspended", ""); !errors.Is(err, livetv.ErrCoordination) {
		t.Fatalf("tune during suspension: %v", err)
	}
	f.hub.Resume()
	close(gate)
	if r := <-pending; !errors.Is(r.err, livetv.ErrCoordination) {
		t.Fatalf("tune from a previous lease: %v", r.err)
	}
	f.mustStart(t, alice, "c1", "fresh", "")
}

// TestARefusedTranscodeStarterLeavesNothingToShare: a session refused at
// the account's transcode limit after it started a transcode leaves no
// rendition that a later start of the account could share uncharged.
func TestARefusedTranscodeStarterLeavesNothingToShare(t *testing.T) {
	f := newFixture(t)
	f.limits.MaxTranscodes = 1
	f.mustStart(t, alice, "t1", "a-1", "")
	for _, attempt := range []string{"phone-1", "phone-2"} {
		if _, err := f.start(t, alice2, "t2", attempt, ""); scopeOf(err) != livetv.LimitConversions {
			t.Fatalf("%s past the transcode limit: %v", attempt, err)
		}
	}
}

// TestAnAbandonedStartEndsSoon: a start whose request was given up ends
// soon after it completes unless its player comes back for it; a repeat of
// the attempt is the player coming back.
func TestAnAbandonedStartEndsSoon(t *testing.T) {
	for _, back := range []bool{false, true} {
		f := newFixture(t)
		f.svc.cfg.AbandonedExpiry = 50 * time.Millisecond
		f.feeder.gate = make(chan struct{})
		id := f.abandonStart(t, alice, "c3", "a-1")
		close(f.feeder.gate)
		f.eventually(t, "the start to go on without its request", func() bool {
			held, err := f.store.Get(t.Context(), id)
			return err == nil && !held.ReadyAt.IsZero()
		})
		if back {
			f.clock.Advance(time.Second)
			f.mustStart(t, alice, "c3", "a-1", "")
			time.Sleep(150 * time.Millisecond) //nolint:forbidigo // longer than the abandoned expiry, which must not apply now.
			if !f.hub.IsAttached(id) {
				t.Fatal("a session its player came back for ended as abandoned")
			}
			continue
		}
		f.eventually(t, "the abandoned session's end", func() bool { return !f.hub.IsAttached(id) })
		f.eventually(t, "its reason", func() bool {
			session, _ := f.svc.Get(t.Context(), alice, id)
			return session.EndReason == livetv.EndExpired
		})
	}
}

// ratedAccess denies a profile whose ceiling is G.
type ratedAccess struct{ livetv.Access }

func (r ratedAccess) LiveAccess(ctx context.Context, scope access.Scope, channelID string, at time.Time) (livetv.LiveAccess, error) {
	if scope.MaxContentRating == "G" {
		return livetv.LiveAccess{}, livetv.ErrNotFound
	}
	return r.Access.LiveAccess(ctx, scope, channelID, at)
}

// TestHeartbeatHoldsTheSessionToTheProfileNow: a heartbeat asks access with
// the profile's limits as the request resolves them now; one the profile
// may no longer watch ends with access_changed, and one it may keeps the
// new limits for the fetches that follow.
func TestHeartbeatHoldsTheSessionToTheProfileNow(t *testing.T) {
	f := newFixture(t)
	f.parts.Access = ratedAccess{f.access}
	session := f.mustStart(t, alice, "c3", "a-1", "")
	now := alice
	now.Scope.MaxContentRating = "PG"
	if _, err := f.svc.Heartbeat(t.Context(), now, session.ID, livetv.Beat{}); err != nil {
		t.Fatal(err)
	}
	if stored, _ := f.store.Get(t.Context(), session.ID); stored.Viewer.Scope.MaxContentRating != "PG" {
		t.Fatalf("the session kept the limits it started with: %+v", stored.Viewer.Scope)
	}
	now.Scope.MaxContentRating = "G"
	if _, err := f.svc.Heartbeat(t.Context(), now, session.ID, livetv.Beat{}); !errors.Is(err, livetv.ErrSessionEnded) {
		t.Fatalf("a heartbeat the profile may no longer watch: %v", err)
	}
	if ended, _ := f.svc.Get(t.Context(), alice, session.ID); ended.EndReason != livetv.EndAccessChanged || f.hub.IsAttached(session.ID) {
		t.Fatalf("after access changed: %+v", ended)
	}
	if told := f.events.all(); !slices.Contains(told, session.ID+" access_changed") {
		t.Fatalf("told %v", told)
	}
}

// noStreamsAccess answers that the account may have no live stream.
type noStreamsAccess struct{ livetv.Access }

func (n noStreamsAccess) LiveAccess(ctx context.Context, scope access.Scope, channelID string, at time.Time) (livetv.LiveAccess, error) {
	answer, err := n.Access.LiveAccess(ctx, scope, channelID, at)
	answer.NoStreams = true
	return answer, err
}

// TestALimitSetToZeroEndsTheSession: the profile still sees the channel, and a
// session of an account that may have no live stream any longer ends.
func TestALimitSetToZeroEndsTheSession(t *testing.T) {
	f := newFixture(t)
	session := f.mustStart(t, alice, "c3", "a-1", "")
	f.parts.Access = noStreamsAccess{f.access}
	if _, err := f.svc.Heartbeat(t.Context(), alice, session.ID, livetv.Beat{}); !errors.Is(err, livetv.ErrSessionEnded) {
		t.Fatalf("a heartbeat once the limit is 0: %v", err)
	}
	if ended, _ := f.svc.Get(t.Context(), alice, session.ID); ended.EndReason != livetv.EndAccessChanged || f.hub.IsAttached(session.ID) {
		t.Fatalf("after the limit was set to 0: %+v", ended)
	}
}

// failingGets is a store that cannot read records for a moment.
type failingGets struct{ *Store }

func (failingGets) Get(context.Context, string) (livetv.Session, error) {
	return livetv.Session{}, errors.New("store unreachable")
}

// TestReapLeavesSessionsItCannotRead: only a record that is gone or ended
// takes a session off the hub, not a store that failed to answer.
func TestReapLeavesSessionsItCannotRead(t *testing.T) {
	f := newFixture(t)
	session := f.mustStart(t, alice, "c3", "a-1", "")
	f.svc.cfg.Store = failingGets{f.store}
	if n, _ := f.svc.Reap(t.Context()); n != 0 || !f.hub.IsAttached(session.ID) {
		t.Fatalf("reaped %d on a store error", n)
	}
}

// TestSettingsReadsAreBounded: a settings read that hangs is given up, so
// the next one can start.
func TestSettingsReadsAreBounded(t *testing.T) {
	gaveUp := make(chan struct{})
	settings := NewSettings(func(ctx context.Context) (tv.Settings, error) {
		<-ctx.Done()
		close(gaveUp)
		return tv.Settings{}, ctx.Err()
	}, time.Millisecond)
	settings.timeout = 20 * time.Millisecond
	go func() { _, _ = settings.Refresh(t.Context()) }()
	select {
	case <-gaveUp:
	case <-time.After(2 * time.Second):
		t.Fatal("a hanging settings read was never given up")
	}
}

// windowedAccess admits everyone and answers a window that depends on the
// profile's rating limit, as the lineup does: any limit means no window.
type windowedAccess struct {
	livetv.Access
	window time.Duration
}

func (w windowedAccess) LiveAccess(ctx context.Context, scope access.Scope, channelID string, at time.Time) (livetv.LiveAccess, error) {
	answer, err := w.Access.LiveAccess(ctx, scope, channelID, at)
	if answer.Timeshift = w.window; scope.MaxContentRating != "" {
		answer.Timeshift = 0
	}
	return answer, err
}

// TestHeartbeatNarrowsTheWindowAndNeverWidensIt: a session's timeshift
// window follows what the profile may have now. A limit set mid-session
// takes the window away at the next heartbeat, so a program the profile may
// not watch cannot be reached by seeking back; a limit lifted again, or a
// larger window than the session asked for, gives nothing back.
func TestHeartbeatNarrowsTheWindowAndNeverWidensIt(t *testing.T) {
	f := newFixture(t)
	f.parts.Access = windowedAccess{f.access, 20 * time.Minute}
	session, err := f.svc.Start(t.Context(), livetv.StartRequest{Viewer: alice, ChannelID: "c3", AttemptID: "w-1", MaxTimeshift: 5 * time.Minute, InstallationID: installation})
	if err != nil || session.Timeshift != 5*time.Minute {
		t.Fatalf("start: window %s, %v; want the five minutes asked for", session.Timeshift, err)
	}
	beat := func(v livetv.Viewer) time.Duration {
		t.Helper()
		held, err := f.svc.Heartbeat(t.Context(), v, session.ID, livetv.Beat{})
		if err != nil {
			t.Fatal(err)
		}
		return held.Timeshift
	}
	if got := beat(alice); got != 5*time.Minute {
		t.Fatalf("a heartbeat with nothing changed: window %s; want it kept, not widened to what the profile is allowed", got)
	}
	limited := alice
	limited.Scope.MaxContentRating = "PG"
	if got := beat(limited); got != 0 {
		t.Fatalf("after a rating limit was set: window %s, want none", got)
	}
	if stored, _ := f.store.Get(t.Context(), session.ID); stored.Timeshift != 0 {
		t.Fatalf("the stored session keeps a window of %s", stored.Timeshift)
	}
	if got := beat(alice); got != 0 {
		t.Fatalf("after the limit was lifted: window %s; a window is never widened", got)
	}
}

func TestLiveStreamLimitCountsViewersSeparatelyFromLibraryPlayback(t *testing.T) {
	f := newFixture(t)
	manager := playback.NewSessionManager(0, 0)
	manager.SetLimitProvider(func(context.Context, int) (playback.SessionLimits, error) {
		return playback.SessionLimits{MaxStreams: 4, ReservedLiveStreams: 1}, nil
	})
	f.svc.cfg.Limits = Limits{Playback: manager}
	f.svc.cfg.AcquireAccount = func(context.Context, int, string) (int, int, func(), error) { return 1, 0, func() {}, nil }
	if _, err := manager.StartSession(alice.Scope.UserID, "alice", 1, playback.PlayDirect, false); err != nil {
		t.Fatal(err)
	}
	first := f.mustStart(t, alice, "c1", "first", "")
	f.mustStart(t, bob, "c1", "shared", "")
	if _, err := f.start(t, alice2, "c1", "second", ""); scopeOf(err) != livetv.LimitAccount {
		t.Fatalf("second device on same feed: %v", err)
	}
	f.mustStart(t, alice, "c3", "switch", first.ID)
}

// policyLibrary is the playback manager behind an account's limits, with a
// policy that refuses what deny says and records what it is asked. The
// account also plays a transcode on another server.
func policyLibrary(f *fixture, deny func(playback.AdmissionRequest) (bool, error)) (library *playback.SessionManager, asked func() []playback.AdmissionRequest) {
	library = playback.NewSessionManager(5, 5)
	library.SetOtherStreams(f.store.CountAccount)
	elsewhere := func(context.Context, int, string) (int, int, func(), error) { return 1, 1, func() {}, nil }
	library.SetAcquireAccount(elsewhere)
	f.svc.cfg.Limits, f.svc.cfg.AcquireAccount = Limits{Playback: library}, elsewhere
	var mu sync.Mutex
	var requests []playback.AdmissionRequest
	library.SetAdmissionDecider(func(_ context.Context, req playback.AdmissionRequest) (playback.AdmissionDecision, error) {
		mu.Lock()
		defer mu.Unlock()
		requests = append(requests, req)
		denied, err := deny(req)
		return playback.AdmissionDecision{Allowed: !denied, ReasonCode: "custom_denial"}, err
	})
	return library, func() []playback.AdmissionRequest {
		mu.Lock()
		defer mu.Unlock()
		taken := requests
		requests = nil
		return taken
	}
}

// An account the playback policy denies, or that it cannot decide about,
// starts no channel, as it starts no library title. The refusal is final for
// the attempt, and nothing of the start is left running.
func TestThePlaybackPolicyRefusesALiveStart(t *testing.T) {
	everything := func(playback.AdmissionRequest) (bool, error) { return true, nil }
	failing := func(playback.AdmissionRequest) (bool, error) { return false, errors.New("engine unavailable") }
	conversions := func(req playback.AdmissionRequest) (bool, error) { return req.RequiresVideoTranscode, nil }
	for _, c := range []struct {
		name    string
		deny    func(playback.AdmissionRequest) (bool, error)
		channel string
		method  playback.PlayMethod
	}{
		{"a denial", everything, "c1", playback.PlayDirect},
		{"a policy that fails", failing, "c1", playback.PlayDirect},
		{"a denied conversion", conversions, "t1", playback.PlayTranscode},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			library, _ := policyLibrary(f, c.deny)
			if _, err := library.StartSession(alice.Scope.UserID, "alice", 1, c.method, false); !errors.Is(err, playback.ErrPlaybackNotAllowed) {
				t.Fatalf("a library start: %v", err)
			}
			for _, attempt := range []string{"first", "first", "second"} {
				if _, err := f.start(t, alice, c.channel, attempt, ""); !errors.Is(err, livetv.ErrNotAllowed) {
					t.Fatalf("attempt %s: %v, want the policy's refusal", attempt, err)
				}
			}
			f.eventually(t, "nothing left running", func() bool { return len(f.hub.Attached()) == 0 })
			f.wantLive(t, "after the refusals")
		})
	}
}

// A policy that denies conversions alone leaves the channels that need none,
// also when one that plays has to be converted after all: nobody is charged.
func TestAPolicyAgainstConversionsLeavesTheOtherChannels(t *testing.T) {
	f := newFixture(t)
	policyLibrary(f, func(req playback.AdmissionRequest) (bool, error) { return req.RequiresVideoTranscode, nil })
	copying := f.mustPlay(t, alice, "c3", "copy", "")
	if err := f.svc.AdmitReplan(t.Context(), []string{copying.ID}); !errors.Is(err, livetv.ErrNotAllowed) || f.read(t, alice, copying.ID).ChargedTranscode {
		t.Fatalf("a replan as a conversion: %v", err)
	}
}

// A channel that plays and has to be converted after all is held to the
// account's stream limit, as a library title that has to be is. Its own stream
// is not counted against it, and a limit that is full is not called a denial of
// the policy, which compares it too.
func TestAConversionIsHeldToTheStreamLimit(t *testing.T) {
	engine, err := policy.NewEngine(t.Context(), policy.WithEvalTimeout(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t)
	var most atomic.Int64
	library := playback.NewSessionManager(0, 0)
	library.SetLimitProvider(func(context.Context, int) (playback.SessionLimits, error) {
		return playback.SessionLimits{MaxStreams: int(most.Load()), ConditionalLiveStreams: models.UnlimitedLiveStreams}, nil
	})
	library.SetAdmissionDecider(policy.NewPlaybackAdmissionDecider(policy.NewPDP(engine)))
	f.svc.cfg.Limits = Limits{Playback: library}
	copying := f.mustPlay(t, alice, "c3", "copy", "")
	if _, err := library.StartSession(alice.Scope.UserID, "alice", 1, playback.PlayDirect, false); err != nil {
		t.Fatal(err)
	}
	most.Store(1) // lowered while both play
	if err := f.svc.AdmitReplan(t.Context(), []string{copying.ID}); scopeOf(err) != livetv.LimitAccount || f.read(t, alice, copying.ID).ChargedTranscode {
		t.Fatalf("a conversion past the stream limit: %v", err)
	}
	most.Store(2)
	if err := f.svc.AdmitReplan(t.Context(), []string{copying.ID}); err != nil {
		t.Fatalf("a conversion of one of the two streams allowed: %v", err)
	}
}

// The policy reads the same facts of a live start as of a library start made
// at that moment: the account's limits, and its streams and transcodes of
// both kinds on every server, without the start itself.
func TestThePlaybackPolicyReadsALiveStartAsALibraryOne(t *testing.T) {
	f := newFixture(t)
	library, asked := policyLibrary(f, func(playback.AdmissionRequest) (bool, error) { return false, nil })
	f.mustPlay(t, alice2, "t1", "phone", "")
	if _, err := library.StartSession(alice.Scope.UserID, "alice", 1, playback.PlayDirect, false); err != nil {
		t.Fatal(err)
	}
	asked()
	for _, method := range []playback.PlayMethod{playback.PlayDirect, playback.PlayTranscode} {
		started, err := library.StartSession(alice.Scope.UserID, "alice", 1, method, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := library.StopSession(started.ID); err != nil {
			t.Fatal(err)
		}
	}
	want := asked()
	if want[0].CurrentActiveStreams != 3 || want[0].CurrentActiveTranscodes != 2 {
		t.Fatalf("a library start is asked about as %+v", want[0])
	}
	f.mustStart(t, alice, "t2", "tv", "")
	if got := asked(); !slices.Equal(got, want) {
		t.Errorf("a live start is asked about as %+v; want %+v", got, want)
	}
}
