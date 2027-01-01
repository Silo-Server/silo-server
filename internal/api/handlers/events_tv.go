package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"time"

	"github.com/gorilla/websocket"
	"github.com/oklog/ulid/v2"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/auth"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// tvLineupReadTimeout bounds one read of a profile's lineup for the socket.
const tvLineupReadTimeout = 5 * time.Second

// tvSocketTiming is when a connection reads its profile's lineup. Every wait
// is drawn afresh between its two bounds, so the connections of one server
// do not read at the same instant and a frame's time says little about the
// time of what caused it.
type tvSocketTiming struct {
	// coalesce is how long a connection folds cues after the first before
	// it reads once for all of them. It bounds the reads a connection makes
	// to one per wait however many changes are published, and delays every
	// event by as much.
	coalesce [2]time.Duration
	// lagged is how long after the hub dropped a cue for the connection it
	// reads again, to announce what the dropped cue may have been for.
	lagged [2]time.Duration
	// periodic is how often a connection checks its profile's revision with
	// no cue at all. It covers a cue lost where nothing reports the loss:
	// between servers, or published by a build that did not publish it. Its
	// cost is one lineup read per subscribed connection per wait, ten minutes
	// on average: a thousand connections make under two reads a second.
	periodic [2]time.Duration
	// retry is the first wait after a lineup read failed; each further
	// failure doubles it, up to retryMax.
	retry    [2]time.Duration
	retryMax time.Duration
}

var defaultTVSocketTiming = tvSocketTiming{
	coalesce: [2]time.Duration{500 * time.Millisecond, 1500 * time.Millisecond},
	lagged:   [2]time.Duration{2 * time.Second, 10 * time.Second},
	periodic: [2]time.Duration{5 * time.Minute, 15 * time.Minute},
	retry:    [2]time.Duration{time.Second, 3 * time.Second},
	retryMax: time.Minute,
}

func tvJitter(bounds [2]time.Duration) time.Duration {
	if bounds[1] <= bounds[0] {
		return bounds[0]
	}
	return bounds[0] + rand.N(bounds[1]-bounds[0]) //nolint:gosec // spreads load; not a secret
}

// errTVNoProfile means the connection has no profile of its own account to
// read a lineup for. It is sent nothing on the tv channel.
var errTVNoProfile = errors.New("tv: connection has no profile to read for")

// TVLineupSource reads what a connection keeps of its profile's lineup.
// *tv.Projector is one.
type TVLineupSource interface {
	LineupMark(ctx context.Context, scope access.Scope) (tv.LineupMark, error)
}

// SetTVLineups installs the projection the tv channel answers from. Without
// one the channel can be subscribed to and carries nothing.
func (h *EventsHandler) SetTVLineups(source TVLineupSource) {
	if h != nil {
		h.tvLineups = source
	}
}

// tvSocketEvent is the body of every event on the tv channel, and of its
// subscribe snapshot: the profile's lineup revision and nothing else.
type tvSocketEvent struct {
	LineupRevision string `json:"lineup_revision"`
}

// tvSocketTimer is a timer the connection's loop selects on while it is
// armed.
type tvSocketTimer struct {
	timer *time.Timer
	at    time.Time
}

// C is nil, and so never ready, while the timer is not armed.
func (t *tvSocketTimer) C() <-chan time.Time {
	if t.at.IsZero() {
		return nil
	}
	return t.timer.C
}

func (t *tvSocketTimer) arm(wait time.Duration) {
	t.at = time.Now().Add(wait)
	if t.timer == nil {
		t.timer = time.NewTimer(wait)
		return
	}
	t.timer.Reset(wait)
}

// armSooner arms the timer for wait from now unless it is due before that.
func (t *tvSocketTimer) armSooner(wait time.Duration) {
	if t.at.IsZero() || time.Now().Add(wait).Before(t.at) {
		t.arm(wait)
	}
}

func (t *tvSocketTimer) stop() {
	t.at = time.Time{}
	if t.timer != nil {
		t.timer.Stop()
	}
}

// tvSocketState is what one connection keeps for the tv channel. Only the
// connection's own loop reads and writes it.
type tvSocketState struct {
	// mark is the profile's lineup as of the last revision the client was
	// told; known is false while the client was told none.
	mark  tv.LineupMark
	known bool
	// fold is the cues handed to the connection and not acted on yet; flush
	// is armed while there are any.
	fold  tv.CueFold
	flush tvSocketTimer
	// heal is when the connection next reads its lineup without a cue.
	heal tvSocketTimer
	// failures counts the lineup reads that failed in a row.
	failures int
	// owed is set while the connection counts in EventsHandler.tvOwed.
	owed bool
}

type tvSocketStateKey struct{}

// withTVSocketState gives a connection's request the state the tv channel's
// snapshot and events share.
func withTVSocketState(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), tvSocketStateKey{}, &tvSocketState{}))
}

func tvSocketStateOf(r *http.Request) *tvSocketState {
	state, _ := r.Context().Value(tvSocketStateKey{}).(*tvSocketState)
	return state
}

func (h *EventsHandler) tvTimes() tvSocketTiming {
	if h.tvTiming != nil {
		return *h.tvTiming
	}
	return defaultTVSocketTiming
}

// tvRetryWait is the wait before the next read after state.failures failed.
func (h *EventsHandler) tvRetryWait(state *tvSocketState) time.Duration {
	times := h.tvTimes()
	wait := tvJitter(times.retry)
	for i := 1; i < state.failures && wait < times.retryMax; i++ {
		wait *= 2
	}
	return min(wait, times.retryMax)
}

// tvLineup reads the lineup mark of the connection's profile. It answers
// errTVNoProfile, and reads nothing, for a connection that has no profile of
// its own account to read for.
func (h *EventsHandler) tvLineup(r *http.Request, claims *auth.Claims, boundProfileID string) (tv.LineupMark, error) {
	scope, scoped := access.GetScope(r.Context())
	if h == nil || h.tvLineups == nil || claims == nil || boundProfileID == "" ||
		!scoped || scope.UserID != claims.UserID || scope.ProfileID != boundProfileID {
		return tv.LineupMark{}, errTVNoProfile
	}
	ctx, cancel := context.WithTimeout(r.Context(), tvLineupReadTimeout)
	defer cancel()
	if claims.IsGrantedApp() {
		// It may not read them, so it is not told when they change.
		ctx = tv.WithoutPersonalChannels(ctx)
	}
	mark, err := h.tvLineups.LineupMark(ctx, scope)
	if err != nil {
		slog.WarnContext(r.Context(), "events: TV lineup unreadable", "component", "tv", "error", err)
		return tv.LineupMark{}, err
	}
	return mark, nil
}

// tvSnapshot is the tv channel's subscribe snapshot: the profile's lineup
// revision as the server has it now, which is also what the connection's
// later events are measured against. A client whose own copy differs reloads.
// It is null when the revision cannot be read; the client reloads then too,
// and the connection keeps trying and sends tv.guide_changed with the
// revision once it can be read.
func (h *EventsHandler) tvSnapshot(r *http.Request, claims *auth.Claims, boundProfileID string) json.RawMessage {
	mark, err := h.tvLineup(r, claims, boundProfileID)
	if state := tvSocketStateOf(r); state != nil {
		h.tvReset(state)
		switch {
		case err == nil:
			state.mark, state.known = mark, true
			state.heal.arm(tvJitter(h.tvTimes().periodic))
		case !errors.Is(err, errTVNoProfile):
			state.failures = 1
			state.heal.arm(h.tvRetryWait(state))
		}
	}
	if err != nil {
		return json.RawMessage("null")
	}
	return marshalJSON(tvSocketEvent{LineupRevision: mark.Revision})
}

// tvReset forgets everything the connection keeps for the tv channel: it is
// no longer subscribed, or is subscribing afresh.
func (h *EventsHandler) tvReset(state *tvSocketState) {
	if state == nil {
		return
	}
	state.flush.stop()
	state.heal.stop()
	h.tvSettle(state)
	*state = tvSocketState{flush: state.flush, heal: state.heal}
}

// tvSettle stops counting the connection among those that owe a read once
// it holds no cue it has not acted on.
func (h *EventsHandler) tvSettle(state *tvSocketState) {
	if state != nil && state.owed && state.flush.C() == nil {
		state.owed = false
		h.tvOwed.Add(-1)
	}
}

// tvCue takes a cue published on the tv channel. A cue says what changed on
// the server and is never forwarded, and it is never answered at once: the
// connection folds the cues that come within a short wait of the first and
// then decides once for all of them (tvFlush). However fast changes are
// published, a connection reads its lineup once per wait, and since a cue
// that arrives during a read starts the next wait, the last change is always
// decided on.
func (h *EventsHandler) tvCue(r *http.Request, env evt.Envelope) {
	state := tvSocketStateOf(r)
	var cue tv.Cue
	if state == nil || state.heal.C() == nil || json.Unmarshal(env.Data, &cue) != nil {
		// Not a connection the channel sends anything to, or not a cue.
		return
	}
	state.fold.Add(env.Event, cue, env.UserID != 0 || env.ProfileID != "")
	switch {
	case state.flush.C() == nil:
		state.flush.arm(tvJitter(h.tvTimes().coalesce))
		if !state.owed {
			state.owed = true
			h.tvOwed.Add(1)
		}
	case state.fold.Full():
		state.flush.arm(0)
	}
}

// tvSessionFrame reports that an envelope on the tv channel is the one kind
// that is forwarded as it is: tv.session_ended, addressed to one profile.
// allowsEventForClaims has already matched that profile to the connection.
// One that names no profile is not a frame and, having no cue in it, is
// then dropped as one.
func tvSessionFrame(env evt.Envelope) bool {
	return env.Event == tv.EventSessionEnded && env.UserID > 0 && env.ProfileID != ""
}

// tvFrame is the event a profile is sent: its lineup revision, or null when
// that could not be read. It names nothing of what any cue named.
func tvFrame(event string, mark *tv.LineupMark) evt.Envelope {
	env := evt.Envelope{Channel: evt.ChannelTV, Event: event, EventID: ulid.Make().String(), Timestamp: time.Now().UTC(), Data: json.RawMessage("null")}
	if mark != nil {
		env.Data = marshalJSON(tvSocketEvent{LineupRevision: mark.Revision})
	}
	return env
}

// tvFlush decides the cues the connection folded: it reads the profile's
// lineup once and sends the profile an event only for what the cues named
// and the profile sees (tv.CueFold.Decide). A change to a channel or
// collection outside the profile's projection produces no frame at all, and
// neither does a revision that moved for a reason none of the cues names:
// that is left to tvHeal, so that no cue about something the profile cannot
// see decides when the profile hears of anything.
//
// When the lineup cannot be read, the cues are kept and decided on a later
// read, except that TV channels being turned on or off is told at once, with
// no revision: every profile may know it, and it changes what every read
// answers.
func (h *EventsHandler) tvFlush(r *http.Request, claims *auth.Claims, boundProfileID string) (evt.Envelope, bool) {
	state := tvSocketStateOf(r)
	if state == nil {
		return evt.Envelope{}, false
	}
	state.flush.stop()
	if state.fold.Empty() || (state.known && !state.fold.NeedsRead(state.mark)) {
		state.fold = tv.CueFold{}
		return evt.Envelope{}, false
	}
	mark, err := h.tvLineup(r, claims, boundProfileID)
	if err != nil {
		state.failures++
		everyone := state.fold.TakeEveryone()
		switch {
		case !state.known:
			// Nothing to measure against. tvHeal is already retrying and
			// tells the profile its revision when it can be read.
			state.fold = tv.CueFold{}
		case state.fold.Full():
			// More than the connection will hold: it gives up what it knew
			// and tells the profile its revision when that can be read.
			state.fold, state.known = tv.CueFold{}, false
			state.heal.arm(h.tvRetryWait(state))
		case !state.fold.Empty():
			state.flush.arm(h.tvRetryWait(state))
		}
		if everyone {
			return tvFrame(tv.EventGuideChanged, nil), true
		}
		return evt.Envelope{}, false
	}
	state.failures = 0
	fold := state.fold
	state.fold = tv.CueFold{}
	if !state.known {
		// The client was told no revision. Only the cue every profile may
		// know is answered here; tvHeal tells the rest.
		if !fold.TakeEveryone() {
			return evt.Envelope{}, false
		}
		state.mark, state.known = mark, true
		state.heal.arm(tvJitter(h.tvTimes().periodic))
		return tvFrame(tv.EventGuideChanged, &mark), true
	}
	event, send, unexplained := fold.Decide(state.mark, mark)
	if !unexplained {
		state.mark = mark
	}
	if !send {
		return evt.Envelope{}, false
	}
	return tvFrame(event, &mark), true
}

// tvHeal reads the profile's lineup with no cue and tells the profile when
// its revision is not the one it was last told: tv.guide_changed, on which a
// client reloads everything. It is how a connection recovers from a cue it
// never got and from a lineup it could not read, and it runs only on the
// connection's own timer (see tvSocketTiming), never because some other cue
// arrived.
func (h *EventsHandler) tvHeal(r *http.Request, claims *auth.Claims, boundProfileID string) (evt.Envelope, bool) {
	state := tvSocketStateOf(r)
	if state == nil {
		return evt.Envelope{}, false
	}
	mark, err := h.tvLineup(r, claims, boundProfileID)
	if err != nil {
		state.failures++
		state.heal.arm(h.tvRetryWait(state))
		return evt.Envelope{}, false
	}
	state.failures = 0
	state.heal.arm(tvJitter(h.tvTimes().periodic))
	told := state.known && state.mark.Revision == mark.Revision && state.mark.ScheduleRevision == mark.ScheduleRevision
	state.mark, state.known = mark, true
	if told {
		return evt.Envelope{}, false
	}
	return tvFrame(tv.EventGuideChanged, &mark), true
}

// tvDropped is called when the hub dropped a cue for the connection. The
// cue may have been one for its profile, so the connection reads again
// soon.
func (h *EventsHandler) tvDropped(r *http.Request) {
	if state := tvSocketStateOf(r); state != nil && state.heal.C() != nil {
		state.heal.armSooner(tvJitter(h.tvTimes().lagged))
	}
}

// writeTVFrame runs decide, one of tvFlush and tvHeal, and writes the frame
// it answers with, if any. The connection stops counting as owing a read
// only once the frame is written.
func (h *EventsHandler) writeTVFrame(conn *websocket.Conn, r *http.Request, claims *auth.Claims, boundProfileID string,
	decide func(*http.Request, *auth.Claims, string) (evt.Envelope, bool),
) error {
	env, ok := decide(r, claims, boundProfileID)
	var err error
	if ok {
		err = h.writeEventFrame(conn, r, claims, boundProfileID, env)
	}
	h.tvSettle(tvSocketStateOf(r))
	return err
}
