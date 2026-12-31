package session

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/hub"
	"github.com/Silo-Server/silo-server/internal/livetv/livetvfake"
	"github.com/Silo-Server/silo-server/internal/tv"
)

const installation = "install-1"

type clock struct{ at atomic.Int64 }

func newClock() *clock {
	c := &clock{}
	c.at.Store(time.Date(2026, 12, 7, 20, 0, 0, 0, time.UTC).UnixNano())
	return c
}
func (c *clock) Now() time.Time          { return time.Unix(0, c.at.Load()).UTC() }
func (c *clock) Advance(d time.Duration) { c.at.Add(int64(d)) }

// events records what the profiles were told.
type events struct {
	mu   sync.Mutex
	told []string // "session reason"
}

func (e *events) SessionEnded(_ context.Context, _ int, _, sessionID, reason string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.told = append(e.told, sessionID+" "+reason)
}

func (e *events) all() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.told)
}

// controlledFeeder fails a running feed when fail is sent to. A channel
// whose id starts with t carries a stream that must be transcoded.
//
// A test may also hold every start at gate until it is closed, and then fail
// it with startErr.
//
// gateOf holds the starts of one channel, and delay every start for a
// while. change is what a running feed's stream becomes. feeds counts the feeds begun, and open those that have not ended.
type controlledFeeder struct {
	fail     chan error
	gate     chan struct{}
	startErr error
	gateOf   map[string]chan struct{}
	delay    time.Duration
	change   chan livetv.StreamInfo

	feeds, open atomic.Int64
}

func (f *controlledFeeder) Feed(ctx context.Context, target livetv.FeedTarget, w livetv.BlockWriter, notify func(livetv.FeedState, livetv.StreamInfo)) error {
	f.feeds.Add(1)
	f.open.Add(1)
	defer f.open.Add(-1)
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return nil
		}
	}
	if own := f.gateOf[target.ChannelID]; own != nil {
		select {
		case <-own:
		case <-ctx.Done():
			return nil
		}
	}
	if f.gate != nil {
		select {
		case <-f.gate:
		case <-ctx.Done():
			return nil
		}
		if f.startErr != nil {
			return f.startErr
		}
	}
	if err := w.WriteBlocks(livetvfake.Packets(1, 1)); err != nil {
		return err
	}
	info := livetv.StreamInfo{VideoCodec: "h264", BitDepth: 8, Chroma: livetv.Chroma420, AudioCodec: "aac", AudioType: 0x0f, AudioProfile: livetv.AudioProfileLC, AudioChannels: 2}
	switch target.ChannelID[0] {
	case 't':
		info.VideoCodec, info.Width, info.Height = "mpeg2video", 720, 480
	case 'h':
		info.VideoCodec = livetv.VideoHEVC
	}
	if target.ChannelID == "h2" {
		info.DynamicRange = livetv.DynamicRangeHDR10
	}
	for {
		notify(livetv.FeedReady, info)
		select {
		case <-ctx.Done():
			return nil
		case err := <-f.fail:
			return err
		case info = <-f.change:
		}
	}
}

type fixture struct {
	clock   *clock
	store   *Store
	hub     *hub.Hub
	owners  *hub.Owners
	feeder  *controlledFeeder
	sources *livetvfake.SourceStore
	access  livetvfake.Access
	events  *events
	svc     *Service
	parts   *livetv.Parts
	limits  *livetvfake.AccountLimits
}

var (
	alice  = livetv.Viewer{Scope: access.Scope{UserID: 1, ProfileID: "alice"}, LoginSessionID: "login-a", PlayerInstanceID: "tv"}
	alice2 = livetv.Viewer{Scope: access.Scope{UserID: 1, ProfileID: "alice"}, LoginSessionID: "login-a", PlayerInstanceID: "phone"}
	bob    = livetv.Viewer{Scope: access.Scope{UserID: 2, ProfileID: "bob"}, LoginSessionID: "login-b", PlayerInstanceID: "tv"}
)

// newFixture serves channels c1 and c2 of a one-stream source, and c3, t1
// and t2 of a three-stream source, t1 and t2 being channels that must be
// transcoded, to alice and bob; and h1 of that source, whose H.265 is copied
// for players that take it and transcoded for the others, and h2, the same in
// HDR.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{clock: newClock(), owners: hub.NewOwners(), sources: livetvfake.NewSourceStore(), events: &events{},
		feeder: &controlledFeeder{fail: make(chan error)},
		limits: &livetvfake.AccountLimits{}}
	f.store = NewStore(f.clock.Now)
	one, three := 1, 3
	single, _ := f.sources.CreateSource(t.Context(), tv.SourceKindPlaylist, livetv.SourceEdit{StreamLimit: &one})
	double, _ := f.sources.CreateSource(t.Context(), tv.SourceKindPlaylist, livetv.SourceEdit{StreamLimit: &three})
	channels := map[string]livetv.LiveAccess{
		"c1": {SourceID: single.ID, AccessRevision: "r1", Timeshift: time.Hour},
		"c2": {SourceID: single.ID, AccessRevision: "r1", Timeshift: time.Hour},
		"c3": {SourceID: double.ID, AccessRevision: "r1"},
		"t1": {SourceID: double.ID, AccessRevision: "r1"},
		"t2": {SourceID: double.ID, AccessRevision: "r1"},
		"h1": {SourceID: double.ID, AccessRevision: "r1"},
		"h2": {SourceID: double.ID, AccessRevision: "r1"},
	}
	f.access = livetvfake.Access{{UserID: 1, ProfileID: "alice"}: channels, {UserID: 2, ProfileID: "bob"}: channels}
	f.parts = &livetv.Parts{Sources: f.sources, Feeder: f.feeder, Planner: livetvfake.Planner{}, Packager: &livetvfake.Packager{},
		Grants: livetvfake.Grants{}, Access: f.access}
	settings := tv.DefaultSettings()
	f.hub = hub.New(hub.Config{Parts: f.parts, Owners: f.owners, Grace: time.Hour,
		Settings: func(context.Context) (tv.Settings, error) { return settings, nil }})
	f.parts.Hub = f.hub
	f.svc = New(Config{Parts: f.parts, Store: f.store, Limits: limitsOf{f.limits}, Events: f.events,
		Installation: func() string { return installation }, Now: f.clock.Now})
	f.hub.SetSessionEnder(f.svc.HubEnded)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = f.hub.Close(ctx)
		_ = f.svc.Close(ctx)
	})
	return f
}

// conversions is how many channels are converted now.
func (f *fixture) conversions() (n int) {
	for _, in := range f.hub.Ingests() {
		if in.Transcoding {
			n++
		}
	}
	return n
}

// limitsOf reads the fixture's limits when asked, so a test may change them.
type limitsOf struct{ l *livetvfake.AccountLimits }

func (l limitsOf) AdmitStream(ctx context.Context, userID int, live, remote livetv.AccountCounts) error {
	return l.l.AdmitStream(ctx, userID, live, remote)
}
func (l limitsOf) AdmitTranscode(ctx context.Context, userID int, live, remote livetv.AccountCounts) error {
	return l.l.AdmitTranscode(ctx, userID, live, remote)
}

func (f *fixture) start(t *testing.T, viewer livetv.Viewer, channel, attempt, replace string) (livetv.Session, error) {
	t.Helper()
	return f.svc.Start(t.Context(), livetv.StartRequest{Viewer: viewer, ChannelID: channel, AttemptID: attempt,
		ReplaceSessionID: replace, InstallationID: installation})
}

func (f *fixture) mustStart(t *testing.T, viewer livetv.Viewer, channel, attempt, replace string) livetv.Session {
	t.Helper()
	session, err := f.start(t, viewer, channel, attempt, replace)
	for range 100 {
		if !errors.Is(err, livetv.ErrCoordination) {
			break
		}
		// A busy host reserved nothing within StartAnswer, which tests make
		// short: the player asks again.
		session, err = f.start(t, viewer, channel, attempt, replace)
	}
	if err != nil {
		t.Fatalf("start %s on %s: %v", attempt, channel, err)
	}
	return session
}

func scopeOf(err error) livetv.LimitScope {
	if limit, ok := errors.AsType[*livetv.LimitError](err); ok {
		return limit.Scope
	}
	return ""
}

// TestRetriedStartTakesOneAttachment: requests that repeat one attempt, at
// once and later, answer one session and attach one viewer.
func TestRetriedStartTakesOneAttachment(t *testing.T) {
	f := newFixture(t)
	var wg sync.WaitGroup
	ids := make([]string, 8)
	for i := range ids {
		wg.Go(func() {
			session, err := f.start(t, alice, "c3", "attempt-1", "")
			if err != nil {
				t.Errorf("start: %v", err)
				return
			}
			ids[i] = session.ID
		})
	}
	wg.Wait()
	if unique := slices.Compact(slices.Sorted(slices.Values(ids))); len(unique) != 1 {
		t.Fatalf("one attempt made sessions %v", ids)
	}
	again := f.mustStart(t, alice, "c3", "attempt-1", "")
	if again.ID != ids[0] || again.State != livetv.SessionReady || len(f.hub.Attached()) != 1 {
		t.Fatalf("the repeat answered %+v with %v attached", again, f.hub.Attached())
	}
	if live := f.held(t, 1); live != 1 {
		t.Fatalf("the account counts %d sessions", live)
	}
}

// TestRepeatOfARefusedAttempt: a refused attempt is answered the same
// refusal, taking nothing, even after a stream came free; a new attempt
// then starts; a repeat of an attempt whose session ended answers that
// ended session; and an attempt used for another channel is refused.
func TestRepeatOfARefusedAttempt(t *testing.T) {
	f := newFixture(t)
	busy := f.mustStart(t, bob, "c1", "bob-1", "")
	if _, err := f.start(t, alice, "c2", "alice-1", ""); scopeOf(err) != livetv.LimitSource {
		t.Fatalf("start on a full source: %v", err)
	}
	if err := f.svc.Stop(t.Context(), bob, busy.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.start(t, alice, "c2", "alice-1", ""); scopeOf(err) != livetv.LimitSource {
		t.Fatalf("a repeat of the refused attempt: %v, want the same refusal", err)
	}
	if attached := f.hub.Attached(); len(attached) != 0 {
		t.Fatalf("the repeat took a place: %v", attached)
	}
	session := f.mustStart(t, alice, "c2", "alice-2", "")
	if err := f.svc.Stop(t.Context(), alice, session.ID); err != nil {
		t.Fatal(err)
	}
	ended := f.mustStart(t, alice, "c2", "alice-2", "")
	if ended.ID != session.ID || ended.State != livetv.SessionEnded || ended.EndReason != livetv.EndStopped {
		t.Fatalf("a repeat of an ended session's attempt: %+v", ended)
	}
	if _, err := f.start(t, alice, "c3", "alice-2", ""); !errors.Is(err, livetv.ErrAttemptReused) {
		t.Fatalf("an attempt sent again for another channel: %v", err)
	}
	if _, err := f.svc.Get(t.Context(), alice, "unknown"); !errors.Is(err, livetv.ErrNotFound) {
		t.Fatalf("get of an unknown session: %v", err)
	}
}

type upstreamPauseError struct{ error }

func (upstreamPauseError) RetryAfter() time.Duration { return 3 * time.Minute }
func (e upstreamPauseError) Unwrap() error           { return e.error }

func TestARepeatedRefusalKeepsTheRetryDeadline(t *testing.T) {
	f := newFixture(t)
	f.feeder.gate = make(chan struct{})
	close(f.feeder.gate)
	f.feeder.startErr = upstreamPauseError{livetv.ErrUpstreamUnavailable}
	for _, want := range []time.Duration{180 * time.Second, 170 * time.Second} {
		_, err := f.start(t, alice, "c3", "retry", "")
		delayed, ok := errors.AsType[interface {
			error
			RetryAfter() time.Duration
		}](err)
		if !errors.Is(err, livetv.ErrUpstreamUnavailable) || !ok || delayed.RetryAfter() != want {
			t.Fatalf("got %v, want an upstream refusal with %v remaining", err, want)
		}
		f.clock.Advance(10 * time.Second)
	}
}

// TestExpiredSessionsLeaveTheHub: a player that stops sending heartbeats
// loses its session after the expiry, and the reaper takes it off the hub.
// The session then reads as ended, expired, for a further expiry, so its
// player can say why; its heartbeat is told it ended; after that it is gone.
func TestExpiredSessionsLeaveTheHub(t *testing.T) {
	f := newFixture(t)
	quiet := f.mustStart(t, alice, "c1", "a-1", "")
	beating := f.mustStart(t, bob, "c3", "b-1", "")
	f.clock.Advance(30 * time.Second)
	if _, err := f.svc.Heartbeat(t.Context(), bob, beating.ID, livetv.Beat{}); err != nil {
		t.Fatal(err)
	}
	f.clock.Advance(20 * time.Second)
	// A read can settle an expiry before the reaper runs.
	_, _ = f.store.Get(t.Context(), quiet.ID)
	n, err := f.svc.Reap(t.Context())
	if err != nil || n != 1 || !slices.Equal(f.hub.Attached(), []string{beating.ID}) {
		t.Fatalf("reaped %d (%v), attached %v; want only the quiet session gone", n, err, f.hub.Attached())
	}
	if _, err := f.svc.Reap(t.Context()); err != nil || !slices.Equal(f.events.all(), []string{quiet.ID + " expired"}) {
		t.Fatalf("expiry events %v after two reaps: %v", f.events.all(), err)
	}
	if session, err := f.svc.Get(t.Context(), alice, quiet.ID); err != nil || session.State != livetv.SessionEnded || session.EndReason != livetv.EndExpired {
		t.Fatalf("an expired session reads %+v, %v; want ended, expired", session, err)
	}
	if _, err := f.svc.Heartbeat(t.Context(), alice, quiet.ID, livetv.Beat{}); !errors.Is(err, livetv.ErrSessionEnded) {
		t.Fatalf("a heartbeat of an expired session: %v", err)
	}
	f.clock.Advance(livetv.SessionExpiry)
	if _, err := f.svc.Get(t.Context(), alice, quiet.ID); !errors.Is(err, livetv.ErrNotFound) {
		t.Fatalf("an expired session after a further expiry: %v", err)
	}
}

// A start that finds its source full takes the stream of a session that
// expired since the reaper's last pass, without that channel's grace period.
// Until it expires the stream is its viewer's.
func TestAStartTakesAnExpiredSessionsStream(t *testing.T) {
	f := newFixture(t)
	closed := f.mustPlay(t, alice, "c1", "a-1", "")
	f.clock.Advance(livetv.SessionExpiry - time.Second)
	if _, err := f.start(t, bob, "c2", "b-1", ""); scopeOf(err) != livetv.LimitSource {
		t.Fatalf("a start before the session expired: %v", err)
	}
	f.clock.Advance(time.Second)
	playing := f.mustPlay(t, bob, "c2", "b-2", "")
	f.wantLive(t, "after the start", playing.ID)
	if held := f.read(t, alice, closed.ID); held.EndReason != livetv.EndExpired || !slices.Contains(f.events.all(), closed.ID+" expired") {
		t.Fatalf("the closed app's session ended as %q, events %v", held.EndReason, f.events.all())
	}
}

// TestChannelSwitchThroughStart: on a source of one stream a player
// switches channel; the old session ends as replaced and its profile is
// told. A session of another player is never replaced.
func TestChannelSwitchThroughStart(t *testing.T) {
	f := newFixture(t)
	old := f.mustStart(t, alice, "c1", "a-1", "")
	if _, err := f.start(t, alice2, "c2", "phone-1", old.ID); scopeOf(err) != livetv.LimitSource {
		t.Fatalf("another player's switch: %v, want the source limit", err)
	}
	if session, _ := f.svc.Get(t.Context(), alice, old.ID); session.State == livetv.SessionEnded {
		t.Fatal("another player replaced the session")
	}
	next := f.mustStart(t, alice, "c2", "a-2", old.ID)
	if !next.ReleasedFirst || next.State != livetv.SessionReady {
		t.Fatalf("the switch answered %+v", next)
	}
	replaced, err := f.svc.Get(t.Context(), alice, old.ID)
	if err != nil || replaced.EndReason != livetv.EndReplaced {
		t.Fatalf("the replaced session: %+v, %v", replaced, err)
	}
	if told := f.events.all(); !slices.Equal(told, []string{old.ID + " replaced"}) {
		t.Fatalf("told %v", told)
	}
	if live := f.held(t, 1); live != 1 {
		t.Fatalf("the account counts %d sessions after a switch", live)
	}
}

// TestAccountLimits: the account's stream limit refuses a session past it,
// and a transcode is charged to the account whose join started it only.
func TestAccountLimits(t *testing.T) {
	f := newFixture(t)
	f.limits.MaxStreams, f.limits.MaxTranscodes = 1, 1
	first := f.mustStart(t, alice, "t1", "a-1", "")
	if !first.ChargedTranscode {
		t.Fatal("the session that started the transcode is not charged")
	}
	if _, err := f.start(t, alice2, "c3", "phone-1", ""); scopeOf(err) != livetv.LimitAccount {
		t.Fatalf("a second stream past the account's limit: %v", err)
	}
	joiner := f.mustStart(t, bob, "t1", "b-1", "")
	if joiner.ChargedTranscode {
		t.Fatal("a viewer who joined a running transcode was charged for it")
	}
	f.limits.MaxStreams = 0
	if _, err := f.start(t, alice2, "t2", "phone-2", ""); scopeOf(err) != livetv.LimitConversions {
		t.Fatalf("a second transcode past the account's limit: %v", err)
	}
	if live, transcodes, _ := f.store.CountAccount(t.Context(), 1); live != 1 || transcodes != 1 {
		t.Fatalf("alice counts %d sessions, %d transcodes; want the first alone", live, transcodes)
	}
}

// TestHubEndsSessions: a feed that fails for good ends its sessions, their
// profiles are told why, a heartbeat answers that the session ended and Get
// says why; a sign-out ends the login session's sessions; a stop tells
// nobody.
func TestHubEndsSessions(t *testing.T) {
	f := newFixture(t)
	watching := f.mustStart(t, alice, "c3", "a-1", "")
	f.feeder.fail <- livetv.ErrUpstreamUnavailable
	deadline := time.Now().Add(5 * time.Second)
	for !slices.Contains(f.events.all(), watching.ID+" upstream_lost") {
		if time.Now().After(deadline) {
			t.Fatalf("told %v", f.events.all())
		}
		time.Sleep(time.Millisecond) //nolint:forbidigo // the poll interval of a wait on observable state: the hub tells of the end from its ingest's goroutine.
	}
	if _, err := f.svc.Heartbeat(t.Context(), alice, watching.ID, livetv.Beat{}); !errors.Is(err, livetv.ErrSessionEnded) {
		t.Fatalf("heartbeat of an ended session: %v", err)
	}
	if ended, _ := f.svc.Get(t.Context(), alice, watching.ID); ended.EndReason != livetv.EndUpstreamLost {
		t.Fatalf("get: %+v", ended)
	}
	if _, err := f.svc.Get(t.Context(), bob, watching.ID); !errors.Is(err, livetv.ErrNotFound) {
		t.Fatalf("another profile read the session: %v", err)
	}
	signedOut := f.mustStart(t, alice, "c1", "a-2", "")
	stopped := f.mustStart(t, bob, "c3", "b-1", "")
	if n, err := f.svc.EndFor(t.Context(), livetv.SessionFilter{UserID: 1, LoginSessionID: "login-a"}, livetv.EndSignedOut); n != 1 || err != nil {
		t.Fatalf("ended %d, %v", n, err)
	}
	if err := f.svc.Stop(t.Context(), bob, stopped.ID); err != nil {
		t.Fatal(err)
	}
	if told := f.events.all(); !slices.Equal(told, []string{watching.ID + " upstream_lost", signedOut.ID + " signed_out"}) {
		t.Fatalf("told %v", told)
	}
	if attached := f.hub.Attached(); len(attached) != 0 {
		t.Fatalf("still attached: %v", attached)
	}
}

// TestStartChecks: the installation, the ids, and a missing neighbor.
func TestStartChecks(t *testing.T) {
	f := newFixture(t)
	request := livetv.StartRequest{Viewer: alice, ChannelID: "c3", AttemptID: "a-1", InstallationID: "another"}
	if _, err := f.svc.Start(t.Context(), request); !errors.Is(err, livetv.ErrInstallationChanged) {
		t.Fatalf("another installation: %v", err)
	}
	request.InstallationID, request.AttemptID = installation, ""
	if _, err := f.svc.Start(t.Context(), request); !errors.As(err, new(*livetv.FieldError)) {
		t.Fatalf("no attempt: %v", err)
	}
	request.AttemptID, request.ChannelID = "a-1", "not-granted"
	if _, err := f.svc.Start(t.Context(), request); !errors.Is(err, livetv.ErrNotFound) {
		t.Fatalf("a channel outside the profile's access: %v", err)
	}
	f.parts.Grants = nil
	request.ChannelID = "c3"
	if _, err := f.svc.Start(t.Context(), request); !errors.Is(err, livetv.ErrNotAvailable) {
		t.Fatalf("without grants: %v", err)
	}
	// A server that is stopping comes back: ask again.
	if err := f.svc.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Start(t.Context(), request); !errors.Is(err, livetv.ErrServerStopping) {
		t.Fatalf("while the server stops: %v", err)
	}
}

// TestSessionsUnderConcurrentViewers runs players that start, switch,
// heartbeat and stop at random while the reaper runs, under -race. At the
// end every session is stopped, nothing is attached, the accounts count
// nothing, and every slot is free.
func TestSessionsUnderConcurrentViewers(t *testing.T) {
	f := newFixture(t)
	f.svc.cfg.ReapInterval = time.Millisecond
	f.svc.Run(t.Context())
	channels := []string{"c1", "c2", "c3", "t1", "t2"}
	var wg sync.WaitGroup
	var started, refused atomic.Int64
	for player := range 10 {
		wg.Go(func() {
			viewer := livetv.Viewer{Scope: access.Scope{UserID: 1 + player%2, ProfileID: []string{"alice", "bob"}[player%2]},
				LoginSessionID: "login", PlayerInstanceID: fmt.Sprint("player-", player)}
			rng := rand.New(rand.NewPCG(uint64(player), 3))
			current := ""
			for n := range 40 {
				channel := channels[rng.IntN(len(channels))]
				replace := ""
				if current != "" && rng.IntN(2) == 0 {
					replace = current
				}
				session, err := f.svc.Start(context.Background(), livetv.StartRequest{Viewer: viewer, ChannelID: channel,
					AttemptID: fmt.Sprint("a-", n), ReplaceSessionID: replace, InstallationID: installation})
				switch {
				case err == nil:
					started.Add(1)
					if current != "" && replace == "" {
						_ = f.svc.Stop(context.Background(), viewer, current)
					}
					current = session.ID
				case scopeOf(err) != "":
					refused.Add(1)
				default:
					t.Errorf("start: %v", err)
					return
				}
				if current != "" {
					_, _ = f.svc.Heartbeat(context.Background(), viewer, current, livetv.Beat{})
				}
				if rng.IntN(5) == 0 && current != "" {
					_ = f.svc.Stop(context.Background(), viewer, current)
					current = ""
				}
			}
			if current != "" {
				_ = f.svc.Stop(context.Background(), viewer, current)
			}
		})
	}
	wg.Wait()
	if attached := f.hub.Attached(); len(attached) != 0 {
		t.Fatalf("attached after every player stopped: %v", attached)
	}
	for _, user := range []int{1, 2} {
		if live, transcodes, _ := f.store.CountAccount(t.Context(), user); live != 0 || transcodes != 0 {
			t.Fatalf("account %d counts %d sessions, %d transcodes", user, live, transcodes)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := f.hub.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if usage := f.owners.Usage(); usage.Claims != 0 {
		t.Fatalf("slots held after close: %+v", usage)
	}
	if started.Load() == 0 || refused.Load() == 0 {
		t.Fatalf("started %d, refused %d: the run should reach both", started.Load(), refused.Load())
	}
}

// TestConcurrentStartsKeepTheAccountLimit: starts of one account that
// arrive together, each with its own attempt, admit no more sessions than
// its stream limit.
func TestConcurrentStartsKeepTheAccountLimit(t *testing.T) {
	f := newFixture(t)
	f.limits.MaxStreams = 2
	var wg sync.WaitGroup
	var admitted atomic.Int32
	for i := range 8 {
		wg.Go(func() {
			viewer := livetv.Viewer{Scope: alice.Scope, LoginSessionID: "login-a", PlayerInstanceID: fmt.Sprint("player-", i)}
			_, err := f.svc.Start(context.Background(), livetv.StartRequest{Viewer: viewer, ChannelID: "c3", AttemptID: "a", InstallationID: installation})
			switch {
			case err == nil:
				admitted.Add(1)
			case scopeOf(err) != livetv.LimitAccount:
				t.Errorf("start: %v", err)
			}
		})
	}
	wg.Wait()
	if n := admitted.Load(); n != 2 {
		t.Fatalf("%d sessions admitted under a limit of two", n)
	}
}

// TestAReplanToATranscodeIsChargedToAViewerWhoMay: a running copy planned
// again as a transcode is charged to the first of its viewers whose account
// may transcode, as a start would be; when none may, the refusal is the
// account's limit and nobody is charged.
func TestAReplanToATranscodeIsChargedToAViewerWhoMay(t *testing.T) {
	f := newFixture(t)
	f.limits.MaxTranscodes = 1
	f.mustStart(t, alice, "t1", "a-1", "") // alice's one transcode
	copying := f.mustStart(t, alice2, "c1", "phone-1", "")
	if err := f.svc.AdmitReplan(t.Context(), []string{copying.ID}); scopeOf(err) != livetv.LimitConversions {
		t.Fatalf("an account at its transcode limit: %v", err)
	}
	if s, _ := f.svc.Get(t.Context(), alice2, copying.ID); s.ChargedTranscode {
		t.Fatal("a refused viewer was charged")
	}
	joiner := f.mustStart(t, bob, "c1", "b-1", "")
	f.clock.Advance(livetv.SessionExpiry - time.Second)
	if err := f.svc.AdmitReplan(t.Context(), []string{copying.ID, joiner.ID}); err != nil {
		t.Fatalf("a viewer who may transcode: %v", err)
	}
	if s, _ := f.svc.Get(t.Context(), alice2, copying.ID); s.ChargedTranscode {
		t.Fatal("the refused viewer was charged")
	}
	if s, _ := f.svc.Get(t.Context(), bob, joiner.ID); !s.ChargedTranscode {
		t.Fatal("the admitted viewer was not charged")
	}
	if _, transcodes, _ := f.store.CountAccount(t.Context(), 2); transcodes != 1 {
		t.Fatalf("bob counts %d transcodes", transcodes)
	}
	// The channel was copied for a while and is converted again. Who paid for
	// it pays on, whoever comes first.
	f.limits.MaxTranscodes = 2
	if err := f.svc.AdmitReplan(t.Context(), []string{copying.ID, joiner.ID}); err != nil {
		t.Fatalf("a conversion that is paid for: %v", err)
	}
	if s, _ := f.svc.Get(t.Context(), alice2, copying.ID); s.ChargedTranscode {
		t.Fatal("a second viewer was charged for one conversion")
	}
	f.clock.Advance(time.Second)
	if n, err := f.svc.Reap(t.Context()); err != nil || n != 3 {
		t.Fatalf("replan extended unattended sessions: reaped %d, %v", n, err)
	}
}
