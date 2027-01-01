package session

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/delivery"
	"github.com/Silo-Server/silo-server/internal/livetv/hub"
	"github.com/Silo-Server/silo-server/internal/livetv/livehistory"
)

// recorded keeps what the history was told.
type recorded struct {
	mu       sync.Mutex
	sessions []livetv.Session
}

func (r *recorded) Record(s livetv.Session) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sessions = append(r.sessions, s)
}

func (r *recorded) byID() map[string][]livetv.Session {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string][]livetv.Session{}
	for _, s := range r.sessions {
		out[s.ID] = append(out[s.ID], s)
	}
	return out
}

// TestEverySessionEndIsRecordedOnce: the history hears of a session once
// whichever way it ends (stopped, expired with nobody reading it, refused at
// a limit, refused by a playability mark), with when it ended, the
// time it spent paused and the program it watched.
func TestEverySessionEndIsRecordedOnce(t *testing.T) {
	f := newFixture(t)
	history := &recorded{}
	f.store.SetHistory(history)
	f.parts.History = history
	blocked := marks{"t2": true}
	f.parts.Playability = blocked
	web := alice
	web.Client = livetv.ClientInfo{Name: "Silo Web"}

	stopped := f.mustStart(t, web, "c1", "a-1", "")
	f.clock.Advance(10 * time.Second)
	if _, err := f.svc.Heartbeat(t.Context(), alice, stopped.ID, livetv.Beat{Paused: true}); err != nil {
		t.Fatal(err)
	}
	f.clock.Advance(20 * time.Second)
	if _, err := f.svc.Heartbeat(t.Context(), alice, stopped.ID, livetv.Beat{}); err != nil {
		t.Fatal(err)
	}
	stopAt := f.clock.Now()
	if err := f.svc.Stop(t.Context(), alice, stopped.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.Stop(t.Context(), alice, stopped.ID); err != nil {
		t.Fatal(err)
	}

	expired := f.mustStart(t, bob, "c3", "b-1", "")
	expiresAt := expired.ExpiresAt
	// The one-stream source is taken by nobody now; bob's second player on
	// the same source fills it, and a third start is refused at the limit.
	bobsPhone := bob
	bobsPhone.PlayerInstanceID = "phone"
	held := f.mustStart(t, bobsPhone, "c1", "b-2", "")
	_, err := f.start(t, alice2, "c2", "a-2", "")
	if scopeOf(err) != livetv.LimitSource {
		t.Fatalf("start on a full source: %v", err)
	}
	if _, err := f.start(t, alice, "t2", "a-3", ""); !errors.Is(err, livetv.ErrUnsupportedSource) {
		t.Fatalf("start on a channel marked unplayable: %v", err)
	}
	// A mark discovered after this attempt cannot replace its refusal.
	blocked["c2"] = true
	if _, err := f.start(t, alice2, "c2", "a-2", ""); scopeOf(err) != livetv.LimitSource {
		t.Fatalf("repeat after a mark: %v", err)
	}
	_, _ = f.start(t, alice, "t2", "a-3", "")

	f.clock.Advance(livetv.SessionExpiry + time.Second)
	if _, err := f.svc.Heartbeat(t.Context(), bob, held.ID, livetv.Beat{}); !errors.Is(err, livetv.ErrSessionEnded) {
		t.Fatalf("held session after its expiry: %v", err)
	}
	if _, err := f.svc.Reap(t.Context()); err != nil {
		t.Fatal(err)
	}

	got := history.byID()
	for id, sessions := range got {
		if len(sessions) != 1 {
			t.Errorf("session %s recorded %d times", id, len(sessions))
		}
	}
	s := got[stopped.ID]
	if len(s) != 1 || s[0].EndReason != livetv.EndStopped || !s[0].EndedAt.Equal(stopAt) || s[0].Watch.Paused != 20*time.Second ||
		s[0].Viewer.Client.Name != "Silo Web" {
		t.Errorf("stopped session recorded as %+v", s)
	}
	if e := got[expired.ID]; len(e) != 1 || e[0].EndReason != livetv.EndExpired || !e[0].EndedAt.Equal(expiresAt) {
		t.Errorf("expired session recorded as %+v; want expired at %v", e, expiresAt)
	}
	var refusals []livetv.Refusal
	for _, sessions := range got {
		if sessions[0].EndReason == livetv.EndRefused {
			refusals = append(refusals, sessions[0].Refusal)
		}
	}
	if len(refusals) != 2 {
		t.Errorf("refusals recorded %v; want the limit and the unplayable channel once each", refusals)
	}
}

// Fetches alone extend playback and cross program boundaries. They
// cannot resume a paused player. Expiry uses one estimate for the last
// program and for watch time before subtracting pauses.
func TestMediaFetchesKeepHistoryCurrent(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	f.parts.SessionStore = f.store
	guard := delivery.Guard{Parts: f.parts, Now: f.clock.Now,
		LoginSessions: func(context.Context, string, int) (bool, error) { return true, nil }}
	channels := f.access[livetvfakeProfile(alice)]
	setProgram := func(id string) {
		channel := channels["c1"]
		channel.ProgramID = id
		channels["c1"] = channel
	}
	setProgram("news")
	session := f.mustStart(t, alice, "c1", "tv", "")
	for i := range 10 {
		f.clock.Advance(30 * time.Second)
		if i == 4 {
			setProgram("weather")
		}
		if i == 1 || i == 3 {
			if _, err := f.svc.Heartbeat(ctx, alice, session.ID, livetv.Beat{Paused: i == 1}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := guard.Authorize(ctx, session.ID); err != nil {
			t.Fatal(err)
		}
	}
	f.clock.Advance(livetv.SessionExpiry)
	held, err := f.store.Get(ctx, session.ID)
	if err != nil || held.EndReason != livetv.EndExpired {
		t.Fatalf("expiry: %v, %s", err, held.EndReason)
	}
	row := livehistory.RowOf(held)
	if row.WatchedSeconds != 255 || len(row.Programs) != 2 || row.Programs[0].Seconds != 150 ||
		row.Programs[1].ProgramID != "weather" || row.Programs[1].Seconds != 165 {
		t.Fatalf("watched %.0fs, programs %+v", row.WatchedSeconds, row.Programs)
	}
}

// TestASessionCarriesItsPlaybackFromStartToEnd: the start answers what the
// server does with the channel (the join waited for the rendition), and a
// session that ends before any heartbeat (stopped, replaced on a switch, or
// ended by the hub) still hands the history its playback.
func TestASessionCarriesItsPlaybackFromStartToEnd(t *testing.T) {
	withHistory := func(t *testing.T) (*fixture, *recorded) {
		f := newFixture(t)
		history := &recorded{}
		f.store.SetHistory(history)
		f.parts.History = history
		return f, history
	}
	recordedWithPlayback := func(t *testing.T, history *recorded, name, id string) {
		t.Helper()
		if s := history.byID()[id]; len(s) != 1 || s[0].Playback == nil || s[0].Playback.Decision.Plan.VideoCodec == "" {
			t.Errorf("%s session recorded %+v; want its playback", name, s)
		}
	}

	f, history := withHistory(t)
	stopped := f.mustStart(t, alice, "c1", "a-1", "")
	if stopped.Playback == nil || stopped.Playback.RenditionID == "" {
		t.Fatalf("start answered playback %+v", stopped.Playback)
	}
	if err := f.svc.Stop(t.Context(), alice, stopped.ID); err != nil {
		t.Fatal(err)
	}
	replaced := f.mustStart(t, alice, "c3", "a-2", "")
	f.mustStart(t, alice, "t1", "a-3", replaced.ID)
	recordedWithPlayback(t, history, "stopped", stopped.ID)
	recordedWithPlayback(t, history, "replaced", replaced.ID)

	f, history = withHistory(t)
	hubEnded := f.mustStart(t, bob, "c2", "b-1", "")
	f.feeder.fail <- livetv.ErrUpstreamUnavailable
	deadline := time.Now().Add(5 * time.Second)
	for !slices.Contains(f.events.all(), hubEnded.ID+" upstream_lost") {
		if time.Now().After(deadline) {
			t.Fatalf("told %v", f.events.all())
		}
		time.Sleep(time.Millisecond) //nolint:forbidigo // the poll interval of a wait on observable state: the hub tells of the end from its ingest's goroutine.
	}
	recordedWithPlayback(t, history, "ended by the hub", hubEnded.ID)
}

// changingHub is the real hub whose reports count up: each read is newer
// than the one before, as a stream that replans or redials is.
type changingHub struct {
	*hub.Hub
	reads atomic.Int32
}

func (h *changingHub) SessionReport(sessionID string) (livetv.PlaybackReport, bool) {
	report, ok := h.Hub.SessionReport(sessionID)
	report.Health.Redials = int(h.reads.Add(1))
	return report, ok
}

// partsHub gives sessions a rendition that lists parts, but while it is a copy of
// H.265.
type partsHub struct {
	*hub.Hub
	hevc atomic.Bool
}

func (h *partsHub) SessionRendition(sessionID string) (livetv.Rendition, error) {
	r, err := h.Hub.SessionRendition(sessionID)
	return partsRendition{r, h}, err
}

type partsRendition struct {
	livetv.Rendition
	hub *partsHub
}

func (r partsRendition) Plan() livetv.RenditionPlan {
	if r.hub.hevc.Load() {
		return livetv.RenditionPlan{VideoCodec: livetv.VideoHEVC, VideoCopy: true}
	}
	return r.Rendition.Plan()
}
func (r partsRendition) Opened() <-chan struct{}                       { return r.Ready() }
func (r partsRendition) QuickMaster() []byte                           { return r.Master() }
func (r partsRendition) AwaitPart(context.Context, int64, string) bool { return false }
func (r partsRendition) QuickPlaylist(ctx context.Context, epoch int64, window time.Duration, _ livetv.Await) (livetv.Playlist, error) {
	return r.Playlist(ctx, epoch, window)
}

// A channel that changes what it sends can move a viewer to another output, and
// their session says of the one they are on whether it has parts.
func TestASessionSaysWhetherItsOutputHasPartsNow(t *testing.T) {
	f := newFixture(t)
	parts := &partsHub{Hub: f.hub}
	f.parts.Hub = parts
	for _, quick := range []bool{true, false} {
		session, err := f.svc.Start(t.Context(), livetv.StartRequest{Viewer: alice, ChannelID: "c1", AttemptID: fmt.Sprint("a-", quick),
			InstallationID: installation, Capabilities: livetv.ClientCapabilities{QuickStart: quick}})
		if err != nil {
			t.Fatal(err)
		}
		for _, hevc := range []bool{true, false} {
			parts.hevc.Store(hevc)
			// The heartbeat first: it answers from the record.
			beat, err := f.svc.Heartbeat(t.Context(), alice, session.ID, livetv.Beat{})
			if err != nil || beat.InParts != (quick && !hevc) {
				t.Errorf("takes parts %v, H.265 %v: a heartbeat says %v, %v", quick, hevc, beat.InParts, err)
			}
			if got, err := f.svc.Get(t.Context(), alice, session.ID); err != nil || got.InParts != (quick && !hevc) {
				t.Errorf("takes parts %v, H.265 %v: the session says %v, %v", quick, hevc, got.InParts, err)
			}
		}
	}
}

// TestASessionIsRecordedWithItsNewestPlayback: what a session played is
// read again as it ends, by the player's stop and by the hub's end alike, so
// a replan or a redial since the last heartbeat is in its history row.
func TestASessionIsRecordedWithItsNewestPlayback(t *testing.T) {
	f := newFixture(t)
	history := &recorded{}
	f.store.SetHistory(history)
	f.parts.History = history
	changing := &changingHub{Hub: f.hub}
	f.parts.Hub = changing

	stopped := f.mustStart(t, alice, "c1", "a-1", "")
	hubEnded := f.mustStart(t, bob, "c3", "b-1", "")
	if err := f.svc.Stop(t.Context(), alice, stopped.ID); err != nil {
		t.Fatal(err)
	}
	f.svc.HubEnded(t.Context(), []string{hubEnded.ID}, livetv.EndUpstreamLost)
	got := history.byID()
	for name, s := range map[string]livetv.Session{"stopped": stopped, "ended by the hub": hubEnded} {
		rec := got[s.ID]
		if len(rec) != 1 || rec[0].Playback == nil || rec[0].Playback.Health.Redials <= s.Playback.Health.Redials {
			t.Errorf("%s session recorded %+v, started with %+v; want a newer report", name, rec, s.Playback)
		}
	}
}

// staleReads is the store, whose reads answer an expiry from before the
// latest heartbeat: what a read just before a concurrent heartbeat sees.
type staleReads struct {
	*Store
	back time.Duration
}

func (s staleReads) Get(ctx context.Context, id string) (livetv.Session, error) {
	session, err := s.Store.Get(ctx, id)
	session.ExpiresAt = session.ExpiresAt.Add(-s.back)
	return session, err
}

// TestRefreshingPlaybackNeverShortensASession: the reaper's playback
// refresh keeps the expiry the record holds, so a heartbeat or fetch that
// extended it meanwhile is not undone.
func TestRefreshingPlaybackNeverShortensASession(t *testing.T) {
	f := newFixture(t)
	s := f.mustStart(t, alice, "c1", "a-1", "")
	f.clock.Advance(10 * time.Second)
	beat, err := f.svc.Heartbeat(t.Context(), alice, s.ID, livetv.Beat{})
	if err != nil {
		t.Fatal(err)
	}
	f.svc.cfg.Store = staleReads{Store: f.store, back: 10 * time.Second}
	f.svc.refreshPlayback(t.Context(), f.hub, s.ID)
	held, err := f.store.Get(t.Context(), s.ID)
	if err != nil || !held.ExpiresAt.Equal(beat.ExpiresAt) {
		t.Fatalf("expiry %v after the refresh, want the heartbeat's %v (%v)", held.ExpiresAt, beat.ExpiresAt, err)
	}
}

// TestTheHubNamesTheChannelOfWhatItPlans: what the hub plans carries its
// channel, so the planner's memory of an unsafe copy is the channel's own.
func TestTheHubNamesTheChannelOfWhatItPlans(t *testing.T) {
	f := newFixture(t)
	s := f.mustStart(t, alice, "c1", "a-1", "")
	if s.Playback == nil || s.Playback.Decision.Source.ChannelID != "c1" {
		t.Fatalf("planned %+v", s.Playback)
	}
}

// TestTheReaperReadsEachIngestsReportOnce: viewers of one channel share its
// ingest, so a reaper pass reads its report once for all of them.
func TestTheReaperReadsEachIngestsReportOnce(t *testing.T) {
	f := newFixture(t)
	changing := &changingHub{Hub: f.hub}
	f.parts.Hub = changing
	f.mustStart(t, alice, "c3", "a-1", "")
	f.mustStart(t, alice2, "c3", "a-2", "")
	f.mustStart(t, bob, "c3", "b-1", "")
	before := changing.reads.Load()
	if _, err := f.svc.Reap(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := changing.reads.Load() - before; n != 1 {
		t.Fatalf("%d reports read for three viewers of one ingest, want 1", n)
	}
}

// Watched time counts from when the channel was ready, and so do the pauses
// taken off it: a player can say that it is paused while the channel opens.
func TestAPauseBeforeTheChannelIsReadyTakesNothingOff(t *testing.T) {
	for name, c := range map[string]struct {
		resumed int // seconds after the start; the channel is ready after 10
		watched float64
	}{
		"over before it is ready": {5, 10},
		"over after it was ready": {12, 8},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			session, ready := f.lateStart(t, alice, "c1", "a-1", "")
			began := f.clock.Now()
			at := func(second int) { f.clock.Advance(began.Add(time.Duration(second) * time.Second).Sub(f.clock.Now())) }
			beat := func(second int, paused bool) {
				at(second)
				if _, err := f.svc.Heartbeat(t.Context(), alice, session.ID, livetv.Beat{Paused: paused}); err != nil {
					t.Fatal(err)
				}
			}
			beat(2, true)
			if c.resumed < 10 {
				beat(c.resumed, false)
			}
			at(10)
			ready()
			beat(max(c.resumed, 11), false)
			at(20)
			if err := f.svc.Stop(t.Context(), alice, session.ID); err != nil {
				t.Fatal(err)
			}
			if row := livehistory.RowOf(f.read(t, alice, session.ID)); row.WatchedSeconds != c.watched {
				t.Fatalf("watched %.0f s of the 10 after it was ready, want %.0f", row.WatchedSeconds, c.watched)
			}
		})
	}
}
