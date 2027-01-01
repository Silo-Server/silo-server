package session

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/hub"
)

// tune is a start on its way.
type tune struct {
	id string
	// done is closed once the start came to something, for a repeat of its
	// attempt to wait on.
	done chan struct{}
	// cancel gives the start up. Its session's end is recorded first
	// (Service.giveUp), so what the start then fails with is no refusal.
	cancel context.CancelFunc
	// waiting are the reads of the session that wait for it (Service.Settled).
	waiting atomic.Int32
}

// AbandonedExpiry is how long a session lives after its start completed for
// a request that had given up, unless its player comes back for it (a repeat
// of the attempt, a heartbeat or a fetch).
const AbandonedExpiry = 10 * time.Second

// begin records a start on its way. The account's lock is held, so a repeat
// of its attempt, which reserves under the same lock, finds it.
func (s *Service) begin(id string, cancel context.CancelFunc) *tune {
	t := &tune{id: id, done: make(chan struct{}), cancel: cancel}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.starting == nil {
		s.starting = map[string]*tune{}
	}
	s.starting[id] = t
	return t
}

func (s *Service) finish(t *tune) {
	s.mu.Lock()
	delete(s.starting, t.id)
	s.mu.Unlock()
	close(t.done)
}

// onItsWay is the start of a session that has not come to anything yet.
func (s *Service) onItsWay(id string) *tune {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.starting[id]
}

// Start starts a session as livetv.Sessions documents. It answers within
// StartAnswer: what the start came to, or the session as it is, starting.
func (s *Service) Start(ctx context.Context, req livetv.StartRequest) (livetv.Session, error) {
	// A start outlives its request. Stop admission and drain the starts
	// before shutdown closes the history writer.
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return livetv.Session{}, livetv.ErrServerStopping
	}
	s.tunes.Add(1)
	s.mu.Unlock()

	waiting, answered := context.WithTimeout(ctx, s.cfg.StartAnswer)
	defer answered()
	reserved, outcome := make(chan string, 1), make(chan startOutcome, 1)
	go func() {
		defer s.tunes.Done()
		session, err := s.start(waiting, req, reserved)
		outcome <- startOutcome{session, err}
	}()
	var came startOutcome
	select {
	case came = <-outcome:
	case <-waiting.Done():
		// Both can be ready: what the start came to says more.
		select {
		case came = <-outcome:
		default:
			came.err = waiting.Err()
		}
	}
	if !errors.Is(came.err, context.DeadlineExceeded) && !errors.Is(came.err, context.Canceled) {
		return came.session, came.err
	}
	if err := ctx.Err(); err != nil {
		return livetv.Session{}, err
	}
	select {
	case id := <-reserved:
		return s.asItIs(ctx, id)
	default:
		// The access check or the account's lock took all the time, and
		// nothing is reserved: the player asks again.
		return livetv.Session{}, livetv.ErrCoordination
	}
}

type startOutcome struct {
	session livetv.Session
	err     error
}

// start takes a start through livetv.Sessions' steps. waiting ends when its
// caller stops waiting for it; the steps before the reservation end with
// it, and the rest goes on. reserved is told the session's id.
func (s *Service) start(waiting context.Context, req livetv.StartRequest, reserved chan<- string) (livetv.Session, error) {
	if err := checkStart(req); err != nil {
		return livetv.Session{}, err
	}
	hub, grants, allowed, err := s.neighbors()
	if err != nil {
		return livetv.Session{}, err
	}
	// 1. The installation.
	if err := s.checkInstallation(req.InstallationID); err != nil {
		return livetv.Session{}, err
	}
	// 2. Access.
	now := s.cfg.Now()
	admitted, err := allowed.LiveAccess(waiting, req.Viewer.Scope, req.ChannelID, now)
	if err != nil {
		return livetv.Session{}, err
	}
	// The reservation, the count of the account's sessions and the stream
	// admission, refusal included, are one step for the account: a
	// concurrent start of the same account counts this one, and does not
	// count it once it is refused.
	remote, unlock, err := s.lockAccount(waiting, req.Viewer.Scope.UserID)
	if err != nil {
		return livetv.Session{}, err
	}
	if waiting.Err() != nil {
		// Nobody would learn of what is reserved from here on.
		unlock()
		return livetv.Session{}, livetv.ErrCoordination
	}
	// The account's players are ordered by when they were admitted here, not by
	// when their requests came in: the access check can hold one up.
	now = s.cfg.Now()
	// 3. Reserve.
	stored, created, err := s.reserve(waiting, req, grants, admitted, now)
	if err != nil {
		unlock()
		return livetv.Session{}, err
	}
	if !created {
		first := s.onItsWay(stored.ID)
		unlock()
		if stored.ChannelID != req.ChannelID || stored.ReplacedSessionID != req.ReplaceSessionID {
			return livetv.Session{}, livetv.ErrAttemptReused
		}
		reserved <- stored.ID
		return s.repeat(waiting, stored.ID, first)
	}
	reserved <- stored.ID
	// From here the attempt is spent: what it took is given back on a
	// failure, and it goes on if the request that made it gives up or is
	// answered, so that the player or a retry finds what it came for.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(waiting), s.cfg.StartTimeout)
	defer cancel()
	t := s.begin(stored.ID, cancel)
	defer s.finish(t)
	session, err := s.admitted(ctx, hub, req, stored, remote, unlock)
	switch {
	case err != nil:
		return s.failed(ctx, stored.ID, waiting.Err() != nil, err)
	case waiting.Err() != nil:
		session = s.abandoned(ctx, session)
	default:
		s.TakeOver(ctx, session)
	}
	// With the window and the start position the player is about to use.
	return s.current(ctx, session), nil
}

// admitted takes a reserved start through what its player left behind, the
// playability mark and the account's stream, under the account's lock, which
// it lets go, and then through attach.
func (s *Service) admitted(ctx context.Context, hub livetv.Hub, req livetv.StartRequest, reserved livetv.Session, remote livetv.AccountCounts, unlock func()) (livetv.Session, error) {
	var place place
	refuse := func(err error) (livetv.Session, error) {
		s.refuse(ctx, reserved.ID, err)
		unlock()
		s.publishAside(ctx, place.ended)
		return livetv.Session{}, err
	}
	others, err := s.cfg.Store.List(ctx, livetv.SessionFilter{UserID: req.Viewer.Scope.UserID})
	if err != nil {
		return refuse(err)
	}
	place = s.takePlace(ctx, hub, req, reserved.ID, others)
	place.since = watchingSince(req.Viewer, others, reserved.CreatedAt)
	// A session that ended meanwhile says why once it is attached.
	_, _ = s.cfg.Store.Touch(ctx, reserved.ID, time.Time{}, func(session *livetv.Session) { session.WatchingSince = place.since })
	defer place.letGo()
	// A stored attempt takes precedence over a newer playability mark.
	// A new marked attempt uses the same refusal and history path as a
	// mark first discovered by the planner.
	if p := s.cfg.Parts.Playability; p != nil {
		if _, marked, err := p.Unplayable(ctx, req.ChannelID, reserved.CreatedAt); err != nil || marked {
			return refuse(cmp.Or(err, livetv.ErrUnsupportedSource))
		}
	}
	// 4. The account's stream.
	if err := s.cfg.Limits.AdmitStream(ctx, req.Viewer.Scope.UserID, place.live, remote); err != nil {
		return refuse(err)
	}
	unlock()
	s.publishAside(ctx, place.ended)
	return s.attach(ctx, hub, req, reserved, place)
}

// publishAside publishes what a start ended while the start goes on: an
// event service that is slow does not keep its viewer waiting.
func (s *Service) publishAside(ctx context.Context, ended []endEvent) {
	if len(ended) > 0 {
		s.tunes.Go(func() { s.publish(context.WithoutCancel(ctx), ended...) })
	}
}

// place is what a start takes over from its player's other sessions.
type place struct {
	// replace is the session whose picture the player still shows, "" for
	// none. It ends once the new one has taken over (Service.TakeOver).
	replace string
	// live is what the account's other players have running, each one stream
	// beside this start.
	live livetv.AccountCounts
	// ended are the sessions ended already. Publishing can wait on another
	// service, so it waits for the account's lock to be let go.
	ended []endEvent
	// same are the player's other sessions of the same channel, and letGo
	// ends them, once.
	same  []string
	letGo func()
	// since is when the player began to watch live, before this start when it
	// changes channel.
	since time.Time
}

// takePlace ends every other session of the player but the one it shows: a
// player shows one picture and has one start on its way, whether or not it
// still knows of the rest. Their streams are free for this start, and are
// gone too should it be refused. One that is on the ingest of the same
// channel is let go once this session is on it too, so that a second try
// goes on with the connection the first one opened.
//
// others was read under the account's lock with this start's reservation in
// it, so whatever it holds of the player is older than this start.
func (s *Service) takePlace(ctx context.Context, hub livetv.Hub, req livetv.StartRequest, id string, others []livetv.Session) place {
	out := place{replace: shown(req, id, others), live: otherPlayers(req.Viewer, others)}
	for _, old := range others {
		switch {
		case old.ID == id || old.ID == out.replace || !samePlayer(old.Viewer, req.Viewer):
		case old.ChannelID == req.ChannelID && hub.IsAttached(old.ID):
			out.same = append(out.same, old.ID)
		default:
			if event, ended := s.giveUp(ctx, old.ID, livetv.EndReplaced); ended {
				out.ended = append(out.ended, event)
			}
		}
	}
	out.letGo = sync.OnceFunc(func() {
		for _, id := range out.same {
			s.drop(context.WithoutCancel(ctx), id, livetv.EndReplaced)
		}
	})
	return out
}

// watchingSince is when a player began to watch live: the earliest of what its
// sessions carry on, or at, its first start.
func watchingSince(player livetv.Viewer, sessions []livetv.Session, at time.Time) time.Time {
	for _, session := range sessions {
		if samePlayer(session.Viewer, player) && !session.WatchingSince.IsZero() && session.WatchingSince.Before(at) {
			at = session.WatchingSince
		}
	}
	return at
}

// otherPlayers counts the players that hold an account's sessions, and the
// transcodes they are charged for, as Store.CountAccount does, without the
// player that but is.
func otherPlayers(but livetv.Viewer, sessions []livetv.Session) livetv.AccountCounts {
	players, charged := map[playerKey]struct{}{}, map[string]struct{}{}
	for _, session := range sessions {
		if samePlayer(session.Viewer, but) {
			continue
		}
		players[playerOf(session.Viewer)] = struct{}{}
		if session.ChargedTranscode {
			charged[cmp.Or(session.IngestID, session.ID)] = struct{}{}
		}
	}
	return livetv.AccountCounts{Streams: len(players), Transcodes: len(charged)}
}

// paidFor reports whether one of the sessions a start takes over from is
// charged for the transcode of the ingest it joined, ended by now or not.
func (s *Service) paidFor(ctx context.Context, place place, ingestID string) bool {
	return slices.ContainsFunc(append(place.same, place.replace), func(id string) bool {
		old, err := s.cfg.Store.Get(ctx, id)
		return err == nil && old.ChargedTranscode && old.IngestID == ingestID
	})
}

// shown is the session whose picture the player of a start still shows, ""
// for none: the one it has played (each it comes for ends the last), or else
// the ready one the request names, which it has not come for yet.
func shown(req livetv.StartRequest, id string, others []livetv.Session) string {
	played, named := "", ""
	for _, old := range others {
		if old.ID == id || old.ReadyAt.IsZero() || !samePlayer(old.Viewer, req.Viewer) {
			continue
		}
		if old.ID == req.ReplaceSessionID {
			named = old.ID
		}
		if old.Seen && (played == "" || old.ID == named) {
			played = old.ID
		}
	}
	return cmp.Or(played, named)
}

// TakeOver ends the session that a ready one replaces, once its player is
// known to have the new one: it was answered ready, or it came for it since
// (a repeat of the attempt, a heartbeat or a fetch). A start that gets ready
// with nobody waiting for it may be one whose viewer went back to the old
// channel. That one plays on, and the new one ends unheard (abandoned).
//
// A newer start can overtake this one up to the last moment (takePlace), and
// keeps the old channel on screen until it is ready itself. So the record
// decides, before the hub lets go of anything.
func (s *Service) TakeOver(ctx context.Context, session livetv.Session) {
	old, p := session.Replaces, s.cfg.Parts
	if old == "" || p == nil || p.Hub == nil {
		return
	}
	s.refreshPlayback(ctx, p.Hub, old)
	if ended, err := s.cfg.Store.EndReplaced(ctx, old, session.ID); err != nil || !ended {
		return
	}
	_ = p.Hub.Leave(ctx, old)
	s.publish(ctx, eventFor(livetv.Session{ID: old, Viewer: session.Viewer}, livetv.EndReplaced))
}

// giveUp ends a session nobody watches and gives back what it holds at once,
// without a grace period. The end is recorded before a start on its way is
// canceled, so the start does not record a failure of its own. The caller
// publishes the event, when this call is the one that ended the session.
func (s *Service) giveUp(ctx context.Context, id string, reason livetv.EndReason) (event endEvent, ended bool) {
	event, ended = s.recordEnd(ctx, id, reason, time.Time{})
	if t := s.onItsWay(id); t != nil {
		t.cancel()
	}
	if p := s.cfg.Parts; p != nil && p.Hub != nil {
		_ = p.Hub.Abandon(ctx, id)
	}
	return event, ended
}

func (s *Service) drop(ctx context.Context, id string, reason livetv.EndReason) {
	if event, ended := s.giveUp(ctx, id, reason); ended {
		s.publish(ctx, event)
	}
}

// failed is what a start that failed is answered: its session as it ended,
// when that was decided elsewhere (its player moved on, stopped it or signed
// out), and otherwise the refusal. A stop by an administrator or the server,
// and a stream that ranks above it, are refusals of their own. A player that
// was told the session was starting is also sent the end, as for any end it did
// not ask for.
func (s *Service) failed(ctx context.Context, id string, told bool, err error) (livetv.Session, error) {
	ctx = context.WithoutCancel(ctx)
	held, getErr := s.cfg.Store.Get(ctx, id)
	if getErr != nil || held.State != livetv.SessionEnded {
		return livetv.Session{}, err
	}
	switch held.EndReason {
	case livetv.EndStoppedByAdmin, livetv.EndServerStopped, livetv.EndOutranked:
	case livetv.EndRefused:
		if told {
			s.publish(ctx, eventFor(held, held.Refusal.EndReason()))
		}
	default:
		return held, nil
	}
	return livetv.Session{}, err
}

// repeat answers a repeat of an attempt that was already reserved: what the
// first request came to, or the session as it is when that takes longer
// than the repeat waits.
func (s *Service) repeat(waiting context.Context, id string, first *tune) (livetv.Session, error) {
	if first != nil {
		select {
		case <-first.done:
		case <-waiting.Done():
		}
	}
	return s.asItIs(context.WithoutCancel(waiting), id)
}

// asItIs answers a start with what its session's record holds now. The
// record an earlier read answered may be older than what the start has come
// to since. The player is there, so a session that lives is extended.
func (s *Service) asItIs(ctx context.Context, id string) (livetv.Session, error) {
	stored, err := s.cfg.Store.Get(ctx, id)
	if err != nil {
		return livetv.Session{}, livetv.ErrSessionEnded
	}
	switch {
	case stored.EndReason == livetv.EndRefused:
		return livetv.Session{}, replayRefusal(stored, s.cfg.Now())
	case stored.State == livetv.SessionEnded:
		return stored, nil
	}
	touched, err := s.cfg.Store.Touch(ctx, stored.ID, s.cfg.Now().Add(livetv.SessionExpiry), nil)
	switch {
	case err == nil:
		stored = touched
		s.TakeOver(ctx, stored)
	case errors.Is(err, livetv.ErrSessionEnded):
		// Ended between the read and the touch.
		return touched, nil
	}
	return s.current(ctx, stored), nil
}

// abandoned shortens the life of a session whose request was not there to be
// told it is ready (it gave up, or was told the session was starting):
// unless its player comes for it (TakeOver) within AbandonedExpiry, it ends
// then, detached from the hub at once so that its channel is free for a
// claim that needs it, rather than after the usual expiry, the reaper and
// the grace period. The record outlives the timer by abandonedSlack, so the
// timer finds it; should the store have dropped it anyway, the timer ends
// the session by what it holds.
func (s *Service) abandoned(ctx context.Context, session livetv.Session) livetv.Session {
	id, expires := session.ID, s.cfg.Now().Add(s.cfg.AbandonedExpiry+abandonedSlack)
	touched, err := s.cfg.Store.Touch(ctx, id, time.Time{}, func(held *livetv.Session) {
		// Renewed since it got ready: a repeat of the attempt came for it.
		if held.ExpiresAt.Equal(session.ExpiresAt) {
			held.ExpiresAt = expires
		}
	})
	if err != nil {
		return session
	}
	session = touched
	if !session.ExpiresAt.Equal(expires) {
		return session
	}
	time.AfterFunc(s.cfg.AbandonedExpiry, func() {
		ctx := context.Background()
		event, ended := s.recordEnd(ctx, id, livetv.EndExpired, expires)
		if !ended {
			// A delayed timer can find the expiry already settled by the
			// store. The reaper owns its event. Do not detach a player
			// whose repeat, heartbeat or fetch renewed the session.
			held, err := s.cfg.Store.Get(ctx, id)
			if !errors.Is(err, livetv.ErrNotFound) && (err != nil || held.EndReason != livetv.EndExpired || !held.EndedAt.Equal(expires)) {
				return
			}
		}
		if p := s.cfg.Parts; p != nil && p.Hub != nil {
			_ = p.Hub.Abandon(ctx, id)
		}
		if ended {
			s.publish(ctx, event)
		}
	})
	return session
}

// abandonedSlack is how long an abandoned session's record outlives the
// timer that ends it.
const abandonedSlack = 5 * time.Second

func checkStart(req livetv.StartRequest) error {
	switch {
	case !validID(req.AttemptID):
		return &livetv.FieldError{Field: "attempt_id", Detail: "is required, at most 128 bytes"}
	case !validID(req.Viewer.PlayerInstanceID):
		return &livetv.FieldError{Field: "player_instance_id", Detail: "is required, at most 128 bytes"}
	case len(req.ReplaceSessionID) > livetv.MaxIDBytes:
		return &livetv.FieldError{Field: "replace_session_id", Detail: "is at most 128 bytes"}
	case req.Viewer.Scope.UserID <= 0 || req.Viewer.Scope.ProfileID == "" || req.ChannelID == "":
		return livetv.ErrNotFound
	}
	return nil
}

// checkInstallation holds a request to the server's installation, as
// playback does. Without one no session starts.
func (s *Service) checkInstallation(asked string) error {
	installation := ""
	if s.cfg.Installation != nil {
		installation = s.cfg.Installation()
	}
	switch {
	case installation == "":
		return livetv.ErrNotAvailable
	case asked != installation:
		return livetv.ErrInstallationChanged
	}
	return nil
}

// reserve stores the session under its attempt, in state starting. Of two
// requests with one attempt exactly one creates; the other gets the stored
// record, for repeat to answer.
func (s *Service) reserve(ctx context.Context, req livetv.StartRequest, grants livetv.Grants, admitted livetv.LiveAccess, now time.Time) (livetv.Session, bool, error) {
	id := uuid.NewString()
	grant, err := grants.Issue(id)
	if err != nil {
		return livetv.Session{}, false, err
	}
	timeshift := admitted.Timeshift
	if req.MaxTimeshift > 0 {
		timeshift = min(timeshift, req.MaxTimeshift)
	}
	if req.LiveEdgeOnly {
		timeshift = 0
	}
	stored, created, err := s.cfg.Store.Create(ctx, livetv.Session{
		ID: id, Viewer: req.Viewer, ChannelID: req.ChannelID, SourceID: admitted.SourceID, AttemptID: req.AttemptID,
		ReplacedSessionID: req.ReplaceSessionID, State: livetv.SessionStarting, MasterPath: livetv.MasterPath(grant),
		Timeshift: timeshift, Delay: s.delayOf(ctx, req), ProgramID: admitted.ProgramID, AccessRevision: admitted.AccessRevision,
		CreatedAt: now, ExpiresAt: now.Add(livetv.SessionExpiry), Watch: startWatch(admitted.ProgramID, now),
	})
	if err != nil {
		return livetv.Session{}, false, err
	}
	return stored, created, nil
}

// startWatch is a new session's watch log: the program on air when it began.
func startWatch(programID string, now time.Time) livetv.WatchLog {
	var w livetv.WatchLog
	w.Note(programID, false, now)
	return w
}

// refuse stores just the refusal code, retry timing and why a conversion was
// needed. No upstream error text or address is kept.
func (s *Service) refuse(ctx context.Context, id string, err error) {
	if errors.Is(err, livetv.ErrServerStopping) {
		_ = s.cfg.Store.End(ctx, id, livetv.EndServerStopped)
		return
	}
	var retry livetv.Retry
	if rest, ok := errors.AsType[*hub.CooldownError](err); ok {
		retry.At, retry.Rest = rest.Until, rest.Reason
	} else if delayed, ok := errors.AsType[interface {
		error
		RetryAfter() time.Duration
	}](err); ok {
		retry.At = s.cfg.Now().Add(delayed.RetryAfter())
	}
	if converted, ok := errors.AsType[*livetv.NotGivenHEVCError](err); ok {
		_, _ = s.cfg.Store.Touch(ctx, id, time.Time{}, func(session *livetv.Session) { session.NotGivenHEVC = converted.Why })
	}
	_ = s.cfg.Store.Refuse(ctx, id, livetv.RefusalOf(err), retry)
}

type delayedRefusalError struct {
	error
	wait time.Duration
}

func (e delayedRefusalError) Unwrap() error             { return e.error }
func (e delayedRefusalError) RetryAfter() time.Duration { return e.wait }

func replayRefusal(stored livetv.Session, now time.Time) error {
	err := stored.Refusal.Err()
	if stored.Retry.At.IsZero() {
		return err
	}
	wait := max(time.Second, stored.Retry.At.Sub(now))
	if stored.Retry.Rest != "" {
		return &hub.CooldownError{Until: stored.Retry.At, After: wait, Reason: stored.Retry.Rest}
	}
	return delayedRefusalError{err, wait}
}

// leaveTranscode gives up the transcode of a starter that was not admitted.
// One its account's limits refused ends it for whoever joined while it
// started: it is not left running charged to nobody. They are told
// ingest_ended, and the next start of the channel is charged.
func leaveTranscode(ctx context.Context, hub livetv.Hub, id, ingestID string, err error) {
	// A stop ended the transcode already, or the player left.
	gone := errors.Is(err, livetv.ErrStreamStopped) || errors.Is(err, livetv.ErrSessionEnded)
	if !gone {
		_ = hub.EndIngestOf(ctx, id, livetv.EndIngestEnded)
	} else {
		_ = hub.Abandon(ctx, id)
	}
	// A player that left before its account was admitted leaves a transcode
	// nobody pays for to those who joined it. The start may be over because its
	// player gave it up.
	hub.PassCharge(context.WithoutCancel(ctx), ingestID)
}

// sweep is JoinRequest.Sweep. A source may be full only because of sessions that
// expired since the reaper's last pass, of a closed app say: they are let go of
// before a start is refused, or a watched channel ended for it. An account has
// no such wait, since its counts leave out a session from the moment it expires.
func (s *Service) sweep(ctx context.Context) { _, _ = s.Reap(ctx) }

// attach takes the admitted session through steps 5 to 7: the hub, the
// account's transcode, and the touch. A failure gives back what was taken
// and records the refusal on the reservation.
func (s *Service) attach(ctx context.Context, hub livetv.Hub, req livetv.StartRequest, reserved livetv.Session, place place) (livetv.Session, error) {
	id, userID, replace := reserved.ID, req.Viewer.Scope.UserID, place.replace
	leave := func() { _ = hub.Abandon(ctx, id) }
	refuse := func(err error) (livetv.Session, error) {
		leave()
		s.refuse(ctx, id, err)
		return livetv.Session{}, err
	}
	// 5. The hub.
	wasAttached := replace != "" && hub.IsAttached(replace)
	capabilities := req.Capabilities
	// Who wants more in hand, or is to have it, does not begin on less.
	capabilities.QuickStart = capabilities.QuickStart && reserved.Delay == livetv.StartDelay{}
	attached, err := hub.Join(ctx, livetv.JoinRequest{SessionID: id, ChannelID: req.ChannelID, SourceID: reserved.SourceID,
		Capabilities: capabilities, UserID: userID, ReplaceSessionID: replace, Attached: place.letGo,
		Player: req.Viewer.Scope.ProfileID + "/" + req.Viewer.PlayerInstanceID, Since: place.since, Sweep: s.sweep,
		MayTranscode: func(ctx context.Context) error { return s.mayTranscode(ctx, userID, replace) }})
	if err != nil {
		if wasAttached && !hub.IsAttached(replace) {
			s.end(ctx, replace, livetv.EndReplaced)
		}
		return refuse(err)
	}
	output, notGiven := hub.SessionOutput(id)
	// 6. The account's transcode, charged to the account that started it.
	if attached.StartedTranscode {
		if err := s.chargeTranscode(ctx, id, userID, replace, notGiven); err != nil {
			leaveTranscode(ctx, hub, id, attached.IngestID, err)
			return livetv.Session{}, err
		}
	}
	// 7. The session is what the hub attached.
	var inventory livetv.Inventory
	if attached.Direct {
		// It begins some seconds back by itself (delivery.Handler).
	} else if rendition, err := hub.SessionRendition(id); err == nil {
		inventory = rendition.Inventory()
		s.fillBuffer(ctx, rendition, reserved)
	}
	// The join waited for the rendition, so what it does is known now.
	var playback *livetv.PlaybackReport
	if report, ok := hub.SessionReport(id); ok {
		playback = &report
	}
	// Who takes over from a session that pays for this transcode pays on,
	// unless they are now given the channel as it came.
	charged := attached.StartedTranscode || (!attached.Direct && output == livetv.OutputCommon && s.paidFor(ctx, place, attached.IngestID))
	session, err := s.cfg.Store.Touch(ctx, id, s.cfg.Now().Add(livetv.SessionExpiry), func(session *livetv.Session) {
		session.State, session.ReadyAt = sessionState(attached.State), s.cfg.Now()
		session.Watch.Ready(session.ReadyAt)
		session.IngestID, session.Direct = attached.IngestID, attached.Direct
		// A direct player has the source's own stream, and no parts of anything.
		session.Quick, session.InParts = capabilities.QuickStart && !attached.Direct, attached.InParts
		session.ReleasedFirst, session.Replaces = attached.ReleasedFirst, replace
		// Or already, when the one who was to pay left meanwhile.
		session.ChargedTranscode = session.ChargedTranscode || charged
		session.Inventory = inventory
		session.Playback, session.NotGivenHEVC = playback, notGiven
		if playback != nil {
			session.Watch.JoinEpochs, session.Watch.JoinRedials = playback.Health.Epochs, playback.Health.Redials
			session.Watch.JoinOutageSeconds = playback.Health.OutageSeconds
		}
	})
	if err != nil {
		// Ended while it started: a sign-out, its channel's source changed,
		// or an administrator stopped the stream, which says so. Nothing of
		// it stays attached.
		leave()
		return livetv.Session{}, endedWhileStarting(session, err)
	}
	return session, nil
}

// delayOf is where the player of a start begins: the administrator's distance
// for the channel, when there is one, and the viewer's extra. A start does
// without the first rather than fail when it cannot be read.
func (s *Service) delayOf(ctx context.Context, req livetv.StartRequest) livetv.StartDelay {
	delay := livetv.StartDelay{Extra: min(max(req.Buffer, 0), livetv.MaxBuffer)}
	if s.cfg.FixedDelay == nil {
		return delay
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	fixed, err := s.cfg.FixedDelay(ctx, req.ChannelID)
	if err != nil {
		slog.WarnContext(ctx, "a live channel starts at its measured distance from live: the one set for it could not be read",
			"component", "tv", "channel_id", req.ChannelID, "error", err)
	}
	delay.Fixed = fixed
	return delay
}

// bufferCheck is how often a start looks whether the channel holds what its
// viewer is to begin with.
const bufferCheck = 250 * time.Millisecond

// fillBuffer waits until the channel holds what the session's viewer is to
// begin with, Config.Fill at most. Until then the session is starting, and
// the channel it replaces plays on. A session that ends meanwhile ends ctx.
func (s *Service) fillBuffer(ctx context.Context, rendition livetv.Rendition, session livetv.Session) {
	if session.Delay == (livetv.StartDelay{}) {
		return
	}
	began := time.Now()
	// The reads count too: a transcode worker that does not answer must not
	// keep the start for longer.
	ctx, cancel := context.WithTimeout(ctx, s.cfg.Fill)
	defer cancel()
	enough := time.NewTimer(s.cfg.Fill)
	defer enough.Stop()
	look := time.NewTicker(bufferCheck)
	defer look.Stop()
	for first := true; ; {
		playlist, err := rendition.Playlist(ctx, rendition.Epoch(), session.Timeshift)
		if err == nil {
			now := s.cfg.Now()
			if playlist.Holds(session.Delay, session.Timeshift, now) {
				return
			}
			if first {
				first = false
				enough.Reset(playlist.FillTime(s.cfg.Fill, now) - time.Since(began))
			}
		}
		select {
		case <-look.C:
		case <-enough.C:
			return
		case <-rendition.Done():
			return
		case <-ctx.Done():
			return
		}
	}
}

// endedWhileStarting is the error of a start whose session record found it
// ended (Store.Touch): its session ended, or, when an administrator stopped
// the stream, that.
func endedWhileStarting(session livetv.Session, err error) error {
	switch {
	case errors.Is(err, livetv.ErrNotFound):
		return livetv.ErrSessionEnded
	case session.EndReason == livetv.EndStoppedByAdmin:
		return livetv.ErrStreamStopped
	case session.EndReason == livetv.EndOutranked:
		return &livetv.LimitError{Scope: livetv.LimitSource}
	}
	return err
}
