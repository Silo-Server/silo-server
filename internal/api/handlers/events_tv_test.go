package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/auth"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// TestTVChannelsAreForProfilesAndAdministrators pins who may subscribe to
// the two TV channels. Any signed-in account is offered tv, and gets it only
// on a connection bound to a profile, because every event on it is decided
// against one profile's lineup. tv_admin is offered to an administrator and
// refused to everyone else as forbidden, not as unknown. A monitoring key is
// offered tv_admin alone, to know when to read the live viewers again. A
// remote-playback handoff and a user key are offered neither.
func TestTVChannelsAreForProfilesAndAdministrators(t *testing.T) {
	both := []evt.EventChannel{evt.ChannelTV, evt.ChannelTVAdmin}
	for _, channel := range both {
		if !slices.Contains(evt.ClientChannels, channel) || !slices.Contains(evt.AllChannels, channel) {
			t.Errorf("%s is not a client channel", channel)
		}
	}
	for name, c := range map[string]struct {
		claims            *auth.Claims
		bound             string
		accepted          []evt.EventChannel
		tvCode, adminCode string
	}{
		"a user's profile":            {&auth.Claims{UserID: 7, Role: models.RoleUser}, "p", []evt.EventChannel{evt.ChannelTV}, "", "forbidden"},
		"a user with no profile":      {&auth.Claims{UserID: 7, Role: models.RoleUser}, "", nil, "profile_required", "forbidden"},
		"an administrator's profile":  {&auth.Claims{UserID: 7, Role: models.RoleAdmin}, "p", both, "", ""},
		"an administrator, unbound":   {&auth.Claims{UserID: 7, Role: models.RoleAdmin}, "", []evt.EventChannel{evt.ChannelTVAdmin}, "profile_required", ""},
		"a remote-playback handoff":   {&auth.Claims{UserID: 7, Role: models.RoleUser, ProfileID: "p", SessionPurpose: models.SessionPurposeRemotePlayback}, "p", nil, "forbidden", "forbidden"},
		"an admin monitoring key":     {&auth.Claims{UserID: 7, Role: models.RoleAdmin, APIKeyScopes: []string{auth.ScopeAdminMonitorRead}}, "", []evt.EventChannel{evt.ChannelTVAdmin}, "forbidden", ""},
		"a user key with every scope": {&auth.Claims{UserID: 7, Role: models.RoleUser, APIKeyScopes: []string{auth.ScopeCatalogRead, auth.ScopeWatchRead, auth.ScopeNotifications}}, "p", nil, "forbidden", "forbidden"},
	} {
		_, accepted, rejected := resolveChannelSelection(both, allowedChannelsForClaims(c.claims), c.bound)
		codes := map[evt.EventChannel]string{}
		for _, r := range rejected {
			codes[r.Channel] = r.Code
		}
		if !slices.Equal(accepted, c.accepted) || codes[evt.ChannelTV] != c.tvCode || codes[evt.ChannelTVAdmin] != c.adminCode {
			t.Errorf("%s: accepted %v, refused %v; want %v, tv %q, tv_admin %q", name, accepted, codes, c.accepted, c.tvCode, c.adminCode)
		}
	}
}

// TestTVCuesReachOnlyTheConnectionsTheyAreFor pins which connections a TV
// cue is considered for at all. A cue about the lineup is considered for
// every profile-bound connection. A cue about one profile's own state (a
// favorite, a hidden collection, a grant) is considered only for that
// profile's connections: not a sibling profile, not another account, and not
// an administrator's connection either. Anything on tv_admin is for an
// administrator whatever the envelope says of itself.
func TestTVCuesReachOnlyTheConnectionsTheyAreFor(t *testing.T) {
	for _, role := range []string{models.RoleUser, models.RoleAdmin} {
		claims := &auth.Claims{UserID: 7, Role: role}
		for name, c := range map[string]struct {
			bound string
			env   evt.Envelope
			want  bool
		}{
			"a lineup cue, bound":                 {"a", evt.Envelope{Channel: evt.ChannelTV}, true},
			"a lineup cue, unbound":               {"", evt.Envelope{Channel: evt.ChannelTV}, false},
			"its own profile's cue":               {"a", evt.Envelope{Channel: evt.ChannelTV, UserID: 7, ProfileID: "a"}, true},
			"a sibling profile's cue":             {"a", evt.Envelope{Channel: evt.ChannelTV, UserID: 7, ProfileID: "b"}, false},
			"another account's cue":               {"a", evt.Envelope{Channel: evt.ChannelTV, UserID: 8, ProfileID: "a"}, false},
			"a cue naming a profile, no account":  {"a", evt.Envelope{Channel: evt.ChannelTV, ProfileID: "a"}, false},
			"a cue naming an account, no profile": {"a", evt.Envelope{Channel: evt.ChannelTV, UserID: 7}, false},
			"a cue naming a negative account":     {"a", evt.Envelope{Channel: evt.ChannelTV, UserID: -7, ProfileID: "a"}, false},
			"its own profile's cue, unbound":      {"", evt.Envelope{Channel: evt.ChannelTV, UserID: 7, ProfileID: "a"}, false},
		} {
			if got := allowsEventForClaims(claims, c.bound, c.env); got != c.want {
				t.Errorf("%s/%s: considered = %v, want %v", role, name, got, c.want)
			}
		}
		for name, env := range map[string]evt.Envelope{
			"marked admin-only": {Channel: evt.ChannelTVAdmin, AdminOnly: true},
			"not marked":        {Channel: evt.ChannelTVAdmin},
		} {
			if got := allowsEventForClaims(claims, "a", env); got != (role == models.RoleAdmin) {
				t.Errorf("%s: tv_admin event %s delivered = %v", role, name, got)
			}
		}
	}
}

// scriptedTVLineups answers the lineup mark it holds and counts the reads.
// hold, when set, is closed by the next read, which then waits for release.
type scriptedTVLineups struct {
	mu    sync.Mutex
	mark  tv.LineupMark
	err   error
	reads int
	// scopes are the scopes it was read for.
	scopes        []access.Scope
	hold, release chan struct{}
}

func (s *scriptedTVLineups) LineupMark(_ context.Context, scope access.Scope) (tv.LineupMark, error) {
	s.mu.Lock()
	s.reads++
	s.scopes = append(s.scopes, scope)
	mark, err, hold, release := s.mark, s.err, s.hold, s.release
	s.hold, s.release = nil, nil
	s.mu.Unlock()
	if hold != nil {
		close(hold)
		<-release
	}
	return mark, err
}

func (s *scriptedTVLineups) set(mark tv.LineupMark, err error) {
	s.mu.Lock()
	s.mark, s.err = mark, err
	s.mu.Unlock()
}

func (s *scriptedTVLineups) readCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reads
}

func tvMark(revision string, channelIDs ...string) tv.LineupMark {
	return tv.LineupMark{Revision: revision, HasChannel: func(id string) bool { return slices.Contains(channelIDs, id) },
		Collections: map[string]struct{}{"shown": {}}}
}

// tvCue is an envelope as a server publishes it on the tv channel.
func tvCue(event string, cue tv.Cue) evt.Envelope {
	data, _ := json.Marshal(cue)
	return evt.Envelope{Channel: evt.ChannelTV, Event: event, EventID: "event-1", Data: data}
}

// tvConnection is one connection's tv channel without a socket: the test
// hands it cues and fires its timers itself.
type tvConnection struct {
	t       *testing.T
	h       *EventsHandler
	r       *http.Request
	claims  *auth.Claims
	lineups *scriptedTVLineups
}

func newTVConnection(t *testing.T, lineups *scriptedTVLineups) *tvConnection {
	h := &EventsHandler{}
	h.SetTVLineups(lineups)
	r := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(access.SetScope(t.Context(), access.Scope{UserID: 7, ProfileID: "p"}))
	return &tvConnection{t: t, h: h, r: withTVSocketState(r), claims: &auth.Claims{UserID: 7, Role: models.RoleUser}, lineups: lineups}
}

func (c *tvConnection) state() *tvSocketState { return tvSocketStateOf(c.r) }

// frame is what a decision sent: "event body", or "" for no frame. A frame
// must be on the tv channel, carry an id and a time of its own, and name
// nothing a cue named.
func (c *tvConnection) frame(env evt.Envelope, ok bool) string {
	c.t.Helper()
	if !ok {
		return ""
	}
	if env.Channel != evt.ChannelTV || env.EventID == "" || env.EventID == "event-1" || env.Timestamp.IsZero() {
		c.t.Errorf("frame %+v: want the tv channel, and an id and a time of its own", env)
	}
	if body := string(env.Data); strings.Contains(body, "seen") || strings.Contains(body, "channel") || strings.Contains(body, "shown") {
		c.t.Errorf("the frame %q names what a cue named", body)
	}
	return env.Event + " " + string(env.Data)
}

func (c *tvConnection) snapshot() string { return string(c.h.tvSnapshot(c.r, c.claims, "p")) }

// flush hands the connection cues and then fires its fold timer.
func (c *tvConnection) flush(cues ...evt.Envelope) string {
	c.t.Helper()
	for _, cue := range cues {
		c.h.tvCue(c.r, cue)
	}
	if c.state().flush.C() == nil {
		return "not armed"
	}
	return c.fire(c.h.tvFlush)
}

// fire runs one of the connection's two timers as its loop does.
func (c *tvConnection) fire(decide func(*http.Request, *auth.Claims, string) (evt.Envelope, bool)) string {
	c.t.Helper()
	defer c.h.tvSettle(c.state())
	return c.frame(decide(c.r, c.claims, "p"))
}

func (c *tvConnection) heal() string {
	c.t.Helper()
	return c.fire(c.h.tvHeal)
}

// TestTVCuesBecomeAnEventOnlyForWhatTheProfileSees follows one connection
// through the cues a server publishes. What reaches the client is decided
// against the profile's own lineup once per fold: an event when a cue named
// something the profile sees and its lineup revision moved, or a channel it
// sees was rescheduled, and nothing at all otherwise. The event's body is
// the profile's lineup revision and nothing more.
//
// The case the fold exists for: when the profile's revision has moved for a
// reason the connection never heard (it missed that cue), an edit of a
// channel the profile does not see sends nothing, however often it comes;
// the overdue news goes out on the connection's own timer, as
// tv.guide_changed. So no edit a profile may not know of decides when that
// profile hears of anything.
func TestTVCuesBecomeAnEventOnlyForWhatTheProfileSees(t *testing.T) {
	lineups := &scriptedTVLineups{mark: tvMark("r1", "seen")}
	c := newTVConnection(t, lineups)
	guide, lists := tv.EventGuideChanged, tv.EventCollectionsChanged
	own := tvCue(lists, tv.Cue{})
	own.UserID, own.ProfileID = 7, "p"

	if got := c.flush(tvCue(guide, tv.Cue{Channels: []string{"seen"}})); got != "not armed" || lineups.reads != 0 {
		t.Fatalf("a cue before the subscription: %q, %d reads; want it ignored", got, lineups.reads)
	}
	type step struct {
		name string
		// before changes what the lineup source answers.
		before func()
		// act is the cues handed over and the timer fired.
		act func() string
		// want is the frame; "" for none.
		want string
		// reads is how many lineup reads the step may cost.
		reads int
	}
	cues := func(envs ...evt.Envelope) func() string { return func() string { return c.flush(envs...) } }
	burst := make([]evt.Envelope, 0, 200)
	for i := range 200 {
		burst = append(burst, tvCue(guide, tv.Cue{Channels: []string{fmt.Sprintf("unseen-%d", i)}}))
	}
	burst[137] = tvCue(guide, tv.Cue{Channels: []string{"seen"}})
	for _, s := range []step{
		{"the subscribe snapshot", nil, c.snapshot, `{"lineup_revision":"r1"}`, 1},
		{"a schedule change on a channel it does not see", nil, cues(tvCue(guide, tv.Cue{ChannelIDs: []string{"unseen"}})), "", 0},
		{"a schedule change on a channel it sees", nil, cues(tvCue(guide, tv.Cue{ChannelIDs: []string{"unseen", "seen"}})), guide + ` {"lineup_revision":"r1"}`, 1},
		{"an edit of a channel it does not see", nil, cues(tvCue(guide, tv.Cue{Channels: []string{"unseen"}})), "", 1},
		{"an edit of a collection it is offered", func() { lineups.mark = tvMark("r2", "seen") }, cues(tvCue(lists, tv.Cue{Collections: []string{"shown"}})), lists + ` {"lineup_revision":"r2"}`, 1},
		{"the same cue again", nil, cues(tvCue(lists, tv.Cue{Collections: []string{"shown"}})), "", 1},
		{"an edit that shows it a channel", func() { lineups.mark = tvMark("r3", "seen", "new") }, cues(tvCue(guide, tv.Cue{Channels: []string{"new"}})), guide + ` {"lineup_revision":"r3"}`, 1},
		{"a schedule change on the channel it gained", nil, cues(tvCue(guide, tv.Cue{ChannelIDs: []string{"new"}})), guide + ` {"lineup_revision":"r3"}`, 1},
		{"a cue that is not one", nil, cues(evt.Envelope{Channel: evt.ChannelTV, Event: guide, Data: json.RawMessage(`"unseen"`)}), "not armed", 0},
		// The profile's revision moves and the connection never hears why.
		{"an unseen edit after a change it missed", func() { lineups.mark = tvMark("r4", "seen", "new") }, cues(tvCue(guide, tv.Cue{Channels: []string{"unseen"}})), "", 1},
		{"an unseen collection's edit after it", nil, cues(tvCue(lists, tv.Cue{Collections: []string{"other"}})), "", 1},
		{"an unseen channel rescheduled after it", nil, cues(tvCue(guide, tv.Cue{ChannelIDs: []string{"unseen"}})), "", 0},
		{"the connection's own timer", nil, c.heal, guide + ` {"lineup_revision":"r4"}`, 1},
		{"its timer again", nil, c.heal, "", 1},
		{"its own write", func() { lineups.mark = tvMark("r5", "seen", "new") }, cues(own), lists + ` {"lineup_revision":"r5"}`, 1},
		{"its own write that changed nothing", nil, cues(own), "", 1},
		{"200 edits in one wait, one of a channel it sees", func() { lineups.mark = tvMark("r6", "seen", "new") }, cues(burst...), guide + ` {"lineup_revision":"r6"}`, 1},
		{"a cue that came after that read", func() { lineups.mark = tvMark("r7", "seen", "new") }, cues(tvCue(guide, tv.Cue{Channels: []string{"new"}})), guide + ` {"lineup_revision":"r7"}`, 1},
		{"unseen edit after a missed personal schedule change", func() { lineups.mark.ScheduleRevision = "s1" }, cues(tvCue(guide, tv.Cue{Channels: []string{"unseen"}})), "", 1},
		{"the timer still reports the personal schedule change", nil, c.heal, guide + ` {"lineup_revision":"r7"}`, 1},
		{"the next timer has nothing new", nil, c.heal, "", 1},
		{"a visible collection edit and a missed personal schedule change", func() {
			lineups.mark.Revision, lineups.mark.ScheduleRevision = "r8", "s2"
		}, cues(tvCue(lists, tv.Cue{Collections: []string{"shown"}})), guide + ` {"lineup_revision":"r8"}`, 1},
		{"TV channels turned off", nil, cues(tvCue(guide, tv.Cue{Everyone: true})), guide + ` {"lineup_revision":"r8"}`, 1},
	} {
		if s.before != nil {
			s.before()
		}
		reads := lineups.reads
		if got := s.act(); got != s.want {
			t.Errorf("%s: sent %q, want %q", s.name, got, s.want)
		}
		if cost := lineups.reads - reads; cost != s.reads {
			t.Errorf("%s: read the lineup %d times, want %d", s.name, cost, s.reads)
		}
		if c.state().flush.C() != nil || c.state().owed || c.h.tvOwed.Load() != 0 {
			t.Errorf("%s: the connection still owes a read", s.name)
		}
		if c.state().heal.C() == nil {
			t.Errorf("%s: the connection's own timer is not armed", s.name)
		}
	}
	for _, read := range lineups.scopes {
		if read.UserID != 7 || read.ProfileID != "p" {
			t.Errorf("the lineup was read for %+v; want only the connection's own scope", read)
		}
	}
}

// TestTVConnectionWaitsOnceForABurstOfCues pins how cues are folded in time:
// the first cue starts one wait, no later cue extends or restarts it, and
// the connection counts as owing a read until that wait is acted on. A cue
// that arrives after the read starts a new wait, so the last change is
// always decided on. A fold that names more than a connection holds is acted
// on at once.
func TestTVConnectionWaitsOnceForABurstOfCues(t *testing.T) {
	c := newTVConnection(t, &scriptedTVLineups{mark: tvMark("r1", "seen")})
	c.h.tvTiming = &tvSocketTiming{coalesce: [2]time.Duration{time.Hour, time.Hour}, periodic: [2]time.Duration{time.Hour, time.Hour}}
	c.snapshot()
	state := c.state()
	c.h.tvCue(c.r, tvCue(tv.EventGuideChanged, tv.Cue{Channels: []string{"seen"}}))
	due := state.flush.at
	if state.flush.C() == nil || !state.owed || c.h.tvOwed.Load() != 1 || time.Until(due) < 59*time.Minute {
		t.Fatalf("after the first cue: armed %v, owed %v, due in %s; want one wait of the fold's length", state.flush.C() != nil, state.owed, time.Until(due))
	}
	for i := range 199 {
		c.h.tvCue(c.r, tvCue(tv.EventGuideChanged, tv.Cue{Channels: []string{fmt.Sprintf("c-%d", i)}}))
	}
	if !state.flush.at.Equal(due) || c.h.tvOwed.Load() != 1 {
		t.Fatalf("199 more cues moved the wait from %s to %s (owed %d); want it left alone", due, state.flush.at, c.h.tvOwed.Load())
	}
	c.lineups.set(tvMark("r2", "seen"), nil)
	if got := c.fire(c.h.tvFlush); got != tv.EventGuideChanged+` {"lineup_revision":"r2"}` || c.lineups.reads != 2 {
		t.Fatalf("the burst sent %q after %d reads; want one event from one read after the snapshot's", got, c.lineups.reads)
	}
	if state.owed || c.h.tvOwed.Load() != 0 {
		t.Fatal("the connection still owes a read after acting on the burst")
	}
	c.h.tvCue(c.r, tvCue(tv.EventGuideChanged, tv.Cue{Channels: []string{"seen"}}))
	if state.flush.C() == nil || c.h.tvOwed.Load() != 1 {
		t.Fatal("a cue after the read did not start a new wait")
	}
	// A fold that is full is not held for the rest of an hour.
	for i := 0; i < 5000 && time.Until(state.flush.at) > time.Minute; i++ {
		c.h.tvCue(c.r, tvCue(tv.EventGuideChanged, tv.Cue{Channels: []string{fmt.Sprintf("many-%d", i)}}))
	}
	if time.Until(state.flush.at) > time.Minute {
		t.Error("a full fold still waits")
	}
	c.h.tvReset(state)
	if state.flush.C() != nil || state.heal.C() != nil || c.h.tvOwed.Load() != 0 {
		t.Error("a connection that left the channel still has timers armed or still owes a read")
	}
}

// TestTVConnectionRecoversWhenItsLineupCannotBeRead pins what a connection
// does while the profile's lineup cannot be read, so that no change is
// missed for good.
//
// A subscription that could not read it answers null and keeps trying on its
// own timer, waiting longer after each failure, and sends tv.guide_changed
// with the revision once it can; no cue but the one every profile may know
// is answered before that. A connection that knew its revision keeps the
// cues it could not decide and decides them on a later read. TV channels
// being turned on or off is told at once in either state, with a null body
// when the revision cannot be read.
func TestTVConnectionRecoversWhenItsLineupCannotBeRead(t *testing.T) {
	guide, lists := tv.EventGuideChanged, tv.EventCollectionsChanged
	down := errors.New("database down")

	t.Run("a subscription that could not read", func(t *testing.T) {
		lineups := &scriptedTVLineups{mark: tvMark("r1", "seen"), err: down}
		c := newTVConnection(t, lineups)
		c.h.tvTiming = &tvSocketTiming{retry: [2]time.Duration{time.Second, time.Second}, retryMax: 3 * time.Second,
			periodic: [2]time.Duration{time.Hour, time.Hour}}
		if got := c.snapshot(); got != "null" {
			t.Fatalf("snapshot = %s, want null", got)
		}
		state := c.state()
		var waits []time.Duration
		for range 4 {
			waits = append(waits, time.Until(state.heal.at).Round(time.Second))
			if got := c.heal(); got != "" {
				t.Fatalf("an unreadable lineup sent %q", got)
			}
		}
		if want := []time.Duration{time.Second, 2 * time.Second, 3 * time.Second, 3 * time.Second}; !slices.Equal(waits, want) {
			t.Errorf("waits between tries = %v, want %v", waits, want)
		}
		if got := c.flush(tvCue(guide, tv.Cue{Everyone: true})); got != guide+" null" {
			t.Errorf("TV channels turned off while unreadable sent %q; want the event with a null body", got)
		}
		lineups.set(tvMark("r1", "seen"), nil)
		if got := c.flush(tvCue(guide, tv.Cue{Channels: []string{"seen"}})); got != "" {
			t.Errorf("a cue before the connection told any revision sent %q; want it left to the connection's timer", got)
		}
		if got := c.heal(); got != guide+` {"lineup_revision":"r1"}` {
			t.Errorf("the first readable try sent %q; want the revision", got)
		}
		if got := time.Until(state.heal.at); got < 59*time.Minute {
			t.Errorf("after recovering the next check is in %s; want the periodic wait", got)
		}
		if got := c.heal(); got != "" {
			t.Errorf("a check that found the revision it told sent %q", got)
		}
	})

	t.Run("a subscription that could not read, then the switch", func(t *testing.T) {
		lineups := &scriptedTVLineups{mark: tvMark("r1"), err: down}
		c := newTVConnection(t, lineups)
		c.snapshot()
		lineups.set(tvMark("r1"), nil)
		if got := c.flush(tvCue(guide, tv.Cue{Everyone: true})); got != guide+` {"lineup_revision":"r1"}` {
			t.Errorf("TV channels turned on sent %q; want the event with the revision", got)
		}
		if got := c.heal(); got != "" {
			t.Errorf("the timer after that sent %q; the client already holds the revision", got)
		}
	})

	t.Run("a cue that could not be decided", func(t *testing.T) {
		lineups := &scriptedTVLineups{mark: tvMark("r1", "seen")}
		c := newTVConnection(t, lineups)
		c.snapshot()
		lineups.set(tvMark("r2", "seen"), down)
		if got := c.flush(tvCue(lists, tv.Cue{Collections: []string{"shown"}}), tvCue(guide, tv.Cue{Everyone: true})); got != guide+" null" {
			t.Errorf("the switch with an unreadable lineup sent %q; want the event with a null body", got)
		}
		state := c.state()
		if state.flush.C() == nil || !state.owed {
			t.Fatal("the cue that could not be decided was dropped")
		}
		if got := c.fire(c.h.tvFlush); got != "" || state.flush.C() == nil {
			t.Fatalf("a second failed read sent %q, armed %v; want the cue kept", got, state.flush.C() != nil)
		}
		lineups.set(tvMark("r2", "seen"), nil)
		if got := c.fire(c.h.tvFlush); got != lists+` {"lineup_revision":"r2"}` {
			t.Errorf("the readable try sent %q; want the kept cue decided", got)
		}
	})
}

// TestTVChannelSendsNothingWithoutTheProfilesOwnScope pins the connections
// the tv channel sends nothing to, snapshot or event, and reads no lineup
// for: one whose request carries no resolved scope, a scope of another
// account or another profile than the connection is bound to, one bound to
// no profile, and a server with no projection installed. No cue, not even
// the one every profile may know, and no dropped envelope arms a timer for
// them.
func TestTVChannelSendsNothingWithoutTheProfilesOwnScope(t *testing.T) {
	claims := &auth.Claims{UserID: 7, Role: models.RoleAdmin}
	own := access.Scope{UserID: 7, ProfileID: "p"}
	for name, c := range map[string]struct {
		scope     *access.Scope
		bound     string
		installed bool
	}{
		"no resolved scope":          {nil, "p", true},
		"another account's scope":    {&access.Scope{UserID: 8, ProfileID: "p"}, "p", true},
		"another profile's scope":    {&access.Scope{UserID: 7, ProfileID: "q"}, "p", true},
		"a connection of no profile": {&access.Scope{UserID: 7}, "", true},
		"no projection installed":    {&own, "p", false},
	} {
		lineups := &scriptedTVLineups{mark: tvMark("r1", "seen")}
		h := &EventsHandler{}
		if c.installed {
			h.SetTVLineups(lineups)
		}
		ctx := t.Context()
		if c.scope != nil {
			ctx = access.SetScope(ctx, *c.scope)
		}
		r := withTVSocketState(httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx))
		if got := string(h.tvSnapshot(r, claims, c.bound)); got != "null" {
			t.Errorf("%s: snapshot = %s, want null", name, got)
		}
		for _, cue := range []tv.Cue{{}, {ChannelIDs: []string{"seen"}}, {Channels: []string{"seen"}}, {Everyone: true}} {
			h.tvCue(r, tvCue(tv.EventGuideChanged, cue))
		}
		h.tvDropped(r)
		if state := tvSocketStateOf(r); state.flush.C() != nil || state.heal.C() != nil || h.tvOwed.Load() != 0 {
			t.Errorf("%s: a timer is armed", name)
		}
		for _, decide := range []func(*http.Request, *auth.Claims, string) (evt.Envelope, bool){h.tvFlush, h.tvHeal} {
			if frame, ok := decide(r, claims, c.bound); ok {
				t.Errorf("%s: sent %s", name, frame.Data)
			}
		}
		if lineups.reads != 0 {
			t.Errorf("%s: read a lineup %d times", name, lineups.reads)
		}
	}
	// A request that never became a connection has no state to keep.
	h := &EventsHandler{}
	h.SetTVLineups(&scriptedTVLineups{mark: tvMark("r1")})
	bare := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(access.SetScope(t.Context(), own))
	h.tvCue(bare, tvCue(tv.EventGuideChanged, tv.Cue{Everyone: true}))
	h.tvDropped(bare)
	if _, ok := h.tvFlush(bare, claims, "p"); ok {
		t.Error("a request with no connection state was sent an event")
	}
	if _, ok := h.tvHeal(bare, claims, "p"); ok {
		t.Error("a request with no connection state was sent an event")
	}
}

// tvSocketServer is the real events socket endpoint over a hub. Its
// validator stands in for the login session only: it resolves the ticket's
// account and profile to that profile's scope.
type tvSocketServer struct {
	t       *testing.T
	hub     *evt.Hub
	handler *EventsHandler
	socket  *EventsSocketV2
	server  *httptest.Server
	fences  int
}

// newTVSocketServer serves sockets that subscribe on hub and read lineups
// with timing.
func newTVSocketServer(t *testing.T, hub *evt.Hub, lineups TVLineupSource, timing tvSocketTiming) *tvSocketServer {
	t.Helper()
	handler := NewEventsHandler(hub, nil, nil, nil, nil, nil)
	handler.SetTVLineups(lineups)
	handler.tvTiming = &timing
	s := &tvSocketServer{t: t, hub: hub, handler: handler}
	s.socket = &EventsSocketV2{Events: handler, Tickets: evt.NewSocketTicketStore(nil, evt.SocketAudienceEvents), checkInterval: time.Minute}
	s.socket.Validate = func(ctx context.Context, proof evt.SocketIdentity) (context.Context, *auth.Claims, error) {
		ctx = access.SetScope(ctx, access.Scope{UserID: proof.UserID, ProfileID: proof.ProfileID})
		return ctx, &auth.Claims{UserID: proof.UserID, Role: proof.Role, SessionID: proof.SessionID}, nil
	}
	s.server = httptest.NewServer(s.socket)
	t.Cleanup(s.server.Close)
	return s
}

// tvEventSocket is one device's connection, subscribed to tv and catalog.
type tvEventSocket struct {
	name  string
	scope access.Scope
	conn  *websocket.Conn
	// snapshot is the body of the tv snapshot the subscription answered.
	snapshot string
}

func (c *tvEventSocket) read(t *testing.T) (frame evt.EventsEventMessage, raw string) {
	t.Helper()
	if err := c.conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	_, data, err := c.conn.ReadMessage()
	if err != nil {
		t.Fatalf("%s: read: %v", c.name, err)
	}
	if err := json.Unmarshal(data, &frame); err != nil {
		t.Fatalf("%s: frame %s: %v", c.name, data, err)
	}
	return frame, string(data)
}

// until reads tv events until one carries body and returns the events read,
// the last being that one. It fails when the connection is sent none in ten
// seconds.
func (c *tvEventSocket) until(t *testing.T, body string) (events []string) {
	t.Helper()
	for {
		frame, raw := c.read(t)
		if frame.Type != "event" || frame.Channel != evt.ChannelTV {
			continue
		}
		events = append(events, frame.Event)
		if string(frame.Data) == body {
			return events
		}
		t.Logf("%s: %s", c.name, raw)
	}
}

// dial connects a device of scope's profile and returns it once it holds
// its tv and catalog snapshots.
func (s *tvSocketServer) dial(name, role string, scope access.Scope) *tvEventSocket {
	s.t.Helper()
	ticket, err := s.socket.Tickets.Mint(s.t.Context(), evt.SocketIdentity{
		UserID: scope.UserID, Role: role, SessionID: "session-" + name, ProfileID: scope.ProfileID,
		AccessExpiresAt: time.Now().Add(time.Minute), AccessFingerprint: "scope",
	})
	if err != nil {
		s.t.Fatal(err)
	}
	dialer := websocket.Dialer{Subprotocols: []string{EventsSocketProtocol, eventsTicketProtocolPrefix + ticket}}
	conn, resp, err := dialer.DialContext(s.t.Context(), "ws"+strings.TrimPrefix(s.server.URL, "http")+"?channels=tv,catalog", nil)
	if resp != nil {
		s.t.Cleanup(func() { _ = resp.Body.Close() })
	}
	if err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(func() { _ = conn.Close() })
	c := &tvEventSocket{name: name, scope: scope, conn: conn}
	for snapshots := 0; snapshots < 2; {
		frame, _ := c.read(s.t)
		if frame.Type != "snapshot" {
			continue
		}
		snapshots++
		if frame.Channel == evt.ChannelTV {
			c.snapshot = string(frame.Data)
		}
	}
	return c
}

// fence publishes a catalog event on publisher and reads each connection up
// to it, handing every tv event on the way to got.
func (s *tvSocketServer) fence(publisher *evt.Hub, got func(c *tvEventSocket, frame evt.EventsEventMessage, raw string), conns ...*tvEventSocket) {
	s.t.Helper()
	s.fences++
	fence := fmt.Sprintf("fence-%d", s.fences)
	if err := publisher.Publish(s.t.Context(), evt.Envelope{Channel: evt.ChannelCatalog, Event: fence}); err != nil {
		s.t.Fatal(err)
	}
	for _, c := range conns {
		for {
			frame, raw := c.read(s.t)
			if frame.Type != "event" {
				s.t.Fatalf("%s: unexpected frame %s", c.name, raw)
			}
			if frame.Event == fence {
				break
			}
			if frame.Channel != evt.ChannelTV {
				s.t.Fatalf("%s: unexpected event %s", c.name, raw)
			}
			got(c, frame, raw)
		}
	}
}

// settled returns every tv event the connections were sent for what was
// published on publisher before the call. "Nothing was sent" is read off the
// socket, not off a timeout: a first catalog event, ordered after the cues,
// shows every connection has taken them; the server then reports when no
// connection owes a read any more, each having written its frame first; and
// a second catalog event closes the stream read for them.
func (s *tvSocketServer) settled(publisher *evt.Hub, got func(c *tvEventSocket, frame evt.EventsEventMessage, raw string), conns ...*tvEventSocket) {
	s.t.Helper()
	s.fence(publisher, got, conns...)
	waitForCondition(s.t, func() bool { return s.handler.tvOwed.Load() == 0 }, "connections still owe a lineup read")
	s.fence(publisher, got, conns...)
}

// events are the names of the tv events one connection was sent for what
// was published before the call.
func (s *tvSocketServer) events(c *tvEventSocket) (events []string) {
	s.t.Helper()
	s.settled(s.hub, func(_ *tvEventSocket, frame evt.EventsEventMessage, _ string) { events = append(events, frame.Event) }, c)
	return events
}

func (s *tvSocketServer) publish(event string, cue tv.Cue, userID int, profileID string) {
	s.t.Helper()
	env := tvCue(event, cue)
	env.EventID, env.UserID, env.ProfileID = "", userID, profileID
	if err := s.hub.Publish(s.t.Context(), env); err != nil {
		s.t.Fatal(err)
	}
}

// TestTVSocketTellsTheLastOfABurstAfterFewReads pins coalescing on a real
// socket. Two hundred single edits published one after the other, each
// moving the profile's revision, cost the connection a handful of lineup
// reads, not two hundred, and the connection is always told the revision
// the last edit left.
func TestTVSocketTellsTheLastOfABurstAfterFewReads(t *testing.T) {
	lineups := &scriptedTVLineups{mark: tvMark("r0", "seen")}
	// The burst can overrun the hub's buffer, and each cue lost makes the
	// connection read again after lagged: a wait like the others, not none.
	s := newTVSocketServer(t, evt.NewHub("server", nil), lineups, tvSocketTiming{
		coalesce: [2]time.Duration{100 * time.Millisecond, 150 * time.Millisecond}, lagged: [2]time.Duration{100 * time.Millisecond, 150 * time.Millisecond},
		periodic: [2]time.Duration{time.Hour, 2 * time.Hour}})
	c := s.dial("device", models.RoleUser, access.Scope{UserID: 7, ProfileID: "p"})
	for i := 1; i <= 200; i++ {
		lineups.set(tvMark(fmt.Sprintf("r%d", i), "seen"), nil)
		s.publish(tv.EventGuideChanged, tv.Cue{Channels: []string{"seen"}}, 0, "")
	}
	events := c.until(t, `{"lineup_revision":"r200"}`)
	if more := s.events(c); len(more) != 0 {
		t.Errorf("after the last revision the connection was sent %v", more)
	}
	// One read for the snapshot, then one per wait the burst spanned.
	if reads := lineups.readCount(); len(events) > 10 || reads > 11 {
		t.Errorf("200 edits cost %d events and %d lineup reads; want a handful", len(events), reads)
	}
}

// TestTVSocketReadsAgainAfterTheHubDroppedItsCue pins what a connection does
// when the hub dropped a cue for it. The connection is held in a lineup
// read, as a slow socket or a loaded database holds it, while another
// profile's cues fill its buffer; the cue for its own profile's next change
// is dropped. It is told that change anyway, on its own timer and as
// tv.guide_changed, and an edit of a channel it does not see, published
// meanwhile or afterwards, sends it nothing.
func TestTVSocketReadsAgainAfterTheHubDroppedItsCue(t *testing.T) {
	lineups := &scriptedTVLineups{mark: tvMark("r1", "seen")}
	s := newTVSocketServer(t, evt.NewHub("server", nil), lineups, tvSocketTiming{
		coalesce: [2]time.Duration{5 * time.Millisecond, 10 * time.Millisecond}, lagged: [2]time.Duration{20 * time.Millisecond, 40 * time.Millisecond},
		periodic: [2]time.Duration{time.Hour, 2 * time.Hour}})
	c := s.dial("device", models.RoleUser, access.Scope{UserID: 7, ProfileID: "p"})

	hold, release := make(chan struct{}), make(chan struct{})
	lineups.mu.Lock()
	lineups.mark, lineups.hold, lineups.release = tvMark("r2", "seen"), hold, release
	lineups.mu.Unlock()
	s.publish(tv.EventCollectionsChanged, tv.Cue{}, 7, "p")
	select {
	case <-hold:
	case <-time.After(10 * time.Second):
		t.Fatal("the connection never read its lineup")
	}
	for range 70 { // a sibling profile's writes, none of which is this profile's to hear
		s.publish(tv.EventCollectionsChanged, tv.Cue{}, 7, "sibling")
	}
	if s.hub.Dropped(evt.ChannelTV) == 0 {
		t.Fatal("the hub dropped nothing; the buffer did not fill")
	}
	lineups.set(tvMark("r3", "seen"), nil)
	s.publish(tv.EventCollectionsChanged, tv.Cue{}, 7, "p")                      // dropped
	s.publish(tv.EventGuideChanged, tv.Cue{Channels: []string{"unseen"}}, 0, "") // dropped too
	close(release)

	events := c.until(t, `{"lineup_revision":"r3"}`)
	if last := events[len(events)-1]; last != tv.EventGuideChanged {
		t.Errorf("the dropped change was told as %v; want it told last, as tv.guide_changed", events)
	}
	s.publish(tv.EventGuideChanged, tv.Cue{Channels: []string{"unseen"}}, 0, "")
	if more := s.events(c); len(more) != 0 {
		t.Errorf("an edit of a channel the profile does not see sent %v", more)
	}
}

// TestTVSocketChecksItsRevisionOnItsOwnTimer pins the periodic check: a
// connection whose profile's revision moved with no cue at all (a cue lost
// between servers) is told on its own timer.
func TestTVSocketChecksItsRevisionOnItsOwnTimer(t *testing.T) {
	lineups := &scriptedTVLineups{mark: tvMark("r1", "seen")}
	s := newTVSocketServer(t, evt.NewHub("server", nil), lineups, tvSocketTiming{
		coalesce: [2]time.Duration{time.Hour, time.Hour}, periodic: [2]time.Duration{20 * time.Millisecond, 40 * time.Millisecond}})
	c := s.dial("device", models.RoleUser, access.Scope{UserID: 7, ProfileID: "p"})
	if c.snapshot != `{"lineup_revision":"r1"}` {
		t.Fatalf("snapshot = %s", c.snapshot)
	}
	lineups.set(tvMark("r2", "seen"), nil)
	if events := c.until(t, `{"lineup_revision":"r2"}`); len(events) != 1 || events[0] != tv.EventGuideChanged {
		t.Errorf("the check sent %v; want one tv.guide_changed", events)
	}
}

// TestTVSessionEndedReachesItsProfileAsItIs pins the one tv event that is
// forwarded and not decided against a lineup: tv.session_ended reaches the
// connections of the profile it names, with its body, and no other profile,
// account or administrator; one that names no profile reaches nobody.
func TestTVSessionEndedReachesItsProfileAsItIs(t *testing.T) {
	hub := evt.NewHub("server", nil)
	lineups := &scriptedTVLineups{mark: tvMark("r0", "seen")}
	s := newTVSocketServer(t, hub, lineups, tvSocketTiming{
		coalesce: [2]time.Duration{20 * time.Millisecond, 30 * time.Millisecond}, periodic: [2]time.Duration{time.Hour, 2 * time.Hour}})
	own := s.dial("own", models.RoleUser, access.Scope{UserID: 7, ProfileID: "p"})
	sibling := s.dial("sibling", models.RoleUser, access.Scope{UserID: 7, ProfileID: "q"})
	admin := s.dial("admin", models.RoleAdmin, access.Scope{UserID: 1, ProfileID: "p"})
	// TV channels are off: an end that turning them off caused is still told.
	events := tv.NewEvents(hub, tv.NewSettingsReader(&fakeServerSettingsStore{values: map[string]string{tv.SettingEnabled: "false"}}))
	// Not published: nobody to address it to.
	events.SessionEnded(t.Context(), 0, "", "s0", "expired")
	// Published by hand without a profile, as a faulty caller would.
	if err := hub.PublishJSON(t.Context(), evt.ChannelTV, tv.EventSessionEnded, tv.SessionEnded{SessionID: "s0", Reason: "expired"}, evt.PublishOptions{V2Only: true}); err != nil {
		t.Fatal(err)
	}
	events.SessionEnded(t.Context(), 7, "p", "s1", "signed_out")
	body := `{"session_id":"s1","reason":"signed_out"}`
	if got := own.until(t, body); len(got) != 1 || got[0] != tv.EventSessionEnded {
		t.Fatalf("the profile was sent %v before its session's end", got)
	}
	s.settled(hub, func(c *tvEventSocket, frame evt.EventsEventMessage, _ string) {
		t.Errorf("%s was sent %s", c.name, frame.Event)
	}, own, sibling, admin)
}
