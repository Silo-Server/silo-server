package session

import (
	"cmp"
	"context"
	"errors"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/playback"
)

var _ livetv.Sessions = (*Service)(nil)

// Events is who is told that the server ended a session: the session's
// profile (tv.Events.SessionEnded).
type Events interface {
	SessionEnded(ctx context.Context, userID int, profileID, sessionID, reason string)
}

// Config is what a Service is made of. Parts is read on each call, not when
// the service is made: Hub, Grants and Access are other parts' or come from
// the same part's wiring.
type Config struct {
	Parts  *livetv.Parts
	Store  livetv.SessionStore
	Limits livetv.AccountLimits
	Events Events
	// AcquireAccount serializes admission with other API servers. It
	// returns their playback counts only. Release the lock after the local
	// reservation or charge is visible, before waiting on a feed.
	AcquireAccount playback.AccountAcquirer
	// Fill is the most a start waits for its channel to hold what the viewer
	// begins with; livetv.MaxFill by default. Tests shorten it.
	Fill time.Duration
	// FixedDelay is the distance from live an administrator set for a channel,
	// 0 for none. Nil sets none.
	FixedDelay func(ctx context.Context, channelID string) (time.Duration, error)
	// Installation is the server's installation id, which a start request
	// must name (diagnostics.ServerInstanceID). Empty refuses every start
	// as not available.
	Installation func() string
	// Now is the clock; time.Now when nil.
	Now func() time.Time
	// StartTimeout bounds a start after its attempt is reserved; it goes on
	// when the request that made it is canceled or answered, so a retry of
	// the same attempt finds what it came to. Hub start timeout plus a
	// margin when 0.
	StartTimeout time.Duration
	// StartAnswer bounds how long Start waits before it answers a session
	// that is still starting; livetv.StartAnswer when 0.
	StartAnswer time.Duration
	// ReapInterval is how often Run reaps; livetv.ReapInterval when 0.
	ReapInterval time.Duration
	// AbandonedExpiry is how long a session whose start request was given
	// up lives unless its player comes back for it.
	AbandonedExpiry time.Duration
}

// Service is livetv.Sessions on one server.
type Service struct {
	cfg Config

	mu      sync.Mutex
	closed  bool
	tunes   sync.WaitGroup
	stopRun context.CancelFunc
	runDone chan struct{}

	// accounts holds one lock per account, taken from the count of its live
	// sessions to its stream admission, and again from the charge of a
	// transcode to its admission, so that two starts of one account see each
	// other.
	accounts map[int]chan struct{}
	// starting are the starts on their way, by session id.
	starting map[string]*tune
}

// lockAccount serializes starts and charges for one account. Wait for
// the distributed lock without holding any lock needed by a peer count
// (the store and playback manager have their own locks). remote is the
// account's library playback on the other servers.
func (s *Service) lockAccount(ctx context.Context, userID int) (remote livetv.AccountCounts, unlock func(), err error) {
	s.mu.Lock()
	if s.accounts == nil {
		s.accounts = map[int]chan struct{}{}
	}
	lock := s.accounts[userID]
	if lock == nil {
		lock = make(chan struct{}, 1)
		s.accounts[userID] = lock
	}
	s.mu.Unlock()
	select {
	case lock <- struct{}{}:
	case <-ctx.Done():
		return remote, nil, ctx.Err()
	}
	leave := func() { <-lock }
	if s.cfg.AcquireAccount == nil {
		return remote, leave, nil
	}
	// A live switch only replaces a session here on the lease holder.
	// It never excludes a library playback session on a peer.
	streams, transcodes, release, err := s.cfg.AcquireAccount(ctx, userID, "")
	if err != nil || release == nil {
		leave()
		return remote, nil, cmp.Or(err, livetv.ErrCoordination)
	}
	return livetv.AccountCounts{Streams: streams, Transcodes: transcodes}, func() {
		release()
		leave()
	}, nil
}

// New makes the session service.
func New(cfg Config) *Service {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Fill <= 0 {
		cfg.Fill = livetv.MaxFill
	}
	if cfg.StartTimeout <= 0 {
		cfg.StartTimeout = livetv.StartTimeout + 10*time.Second
	}
	if cfg.StartAnswer <= 0 {
		cfg.StartAnswer = livetv.StartAnswer
	}
	if cfg.ReapInterval <= 0 {
		cfg.ReapInterval = livetv.ReapInterval
	}
	if cfg.Limits == nil {
		cfg.Limits = Limits{}
	}
	if cfg.AbandonedExpiry <= 0 {
		cfg.AbandonedExpiry = AbandonedExpiry
	}
	return &Service{cfg: cfg}
}

// neighbors are the parts a session needs from its neighbors.
func (s *Service) neighbors() (livetv.Hub, livetv.Grants, livetv.Access, error) {
	p := s.cfg.Parts
	if p == nil || p.Hub == nil || p.Grants == nil || p.Access == nil {
		return nil, nil, nil, livetv.ErrNotAvailable
	}
	return p.Hub, p.Grants, p.Access, nil
}

func validID(id string) bool { return id != "" && len(id) <= livetv.MaxIDBytes }

// chargeTranscode charges the account the transcode its join started, and
// admits it, as one step for the account. The charge is written first, so a
// library transcode admitted from then on counts it; then the account's
// charged sessions but this one are counted and admitted; a refusal is
// recorded before the account's lock is let go. notGiven is the session's
// NotGivenHEVC, which a refusal keeps.
func (s *Service) chargeTranscode(ctx context.Context, id string, userID int, replace, notGiven string) error {
	remote, unlock, err := s.lockToCharge(ctx, id, userID)
	if err != nil {
		s.refuse(ctx, id, err)
		return err
	}
	defer unlock()
	if session, err := s.cfg.Store.Touch(ctx, id, s.cfg.Now().Add(livetv.SessionExpiry), func(session *livetv.Session) {
		session.ChargedTranscode, session.NotGivenHEVC = true, notGiven
	}); err != nil {
		return endedWhileStarting(session, err)
	}
	err = s.admitChargedTranscode(ctx, userID, remote, replace)
	if err != nil {
		s.refuse(ctx, id, err)
	}
	return err
}

// lockRetry is the wait between two tries of lockToCharge.
const lockRetry = 250 * time.Millisecond

// lockToCharge locks the account of a session that is to be charged for a
// channel's transcode. The channel runs by now and others may watch it, so a
// lock that fails for a moment, a slow database say, is asked for again for
// as long as ctx and the session last, rather than end the channel for them.
func (s *Service) lockToCharge(ctx context.Context, id string, userID int) (remote livetv.AccountCounts, unlock func(), err error) {
	for {
		remote, unlock, err = s.lockAccount(ctx, userID)
		if !errors.Is(err, livetv.ErrCoordination) {
			return remote, unlock, err
		}
		select {
		case <-ctx.Done():
			return remote, nil, err
		case <-time.After(lockRetry):
		}
		if held, gone := s.cfg.Store.Get(ctx, id); gone != nil || held.State == livetv.SessionEnded {
			return remote, nil, err
		}
	}
}

// mayTranscode asks whether the account may start one more transcode, and
// charges nothing: a start whose channel is known to need one is refused
// here, before its switch gives the old channel up. The charge itself is
// admitted again once the transcode runs.
func (s *Service) mayTranscode(ctx context.Context, userID int, replace string) error {
	remote, unlock, err := s.lockAccount(ctx, userID)
	if err != nil {
		return err
	}
	defer unlock()
	return s.admitTranscode(ctx, userID, remote, 0, replace)
}

// The caller holds the account lock and has already recorded this charge.
func (s *Service) admitChargedTranscode(ctx context.Context, userID int, remote livetv.AccountCounts, replace string) error {
	return s.admitTranscode(ctx, userID, remote, 1, replace)
}

// admitTranscode admits one transcode beside those the account is charged
// for that will remain active. own is how many of its charges are this one.
func (s *Service) admitTranscode(ctx context.Context, userID int, remote livetv.AccountCounts, own int, replace string) error {
	players, charged, err := s.cfg.Store.CountAccount(ctx, userID)
	if err != nil {
		return err
	}
	if replace != "" {
		// The old session stays attached until admission succeeds. A
		// switch retires its charge as part of this admission.
		if old, err := s.cfg.Store.Get(ctx, replace); err == nil && old.State != livetv.SessionEnded && old.ChargedTranscode {
			charged--
		}
	}
	// The player this transcode is for is one of them.
	others := livetv.AccountCounts{Streams: max(players-1, 0), Transcodes: max(charged-own, 0)}
	return s.cfg.Limits.AdmitTranscode(ctx, userID, others, remote)
}

// AdmitReplan admits the transcode a running ingest is planned again as
// (hub.TranscodeAdmitter). One of its attached sessions may be charged already,
// for a conversion the ingest had before, and pays for this one. Otherwise the
// first, in order, whose account may transcode now is charged for it, as the
// join that starts a transcode is (chargeTranscode). When none may, or none is
// still live, the last refusal is answered and nothing is charged.
func (s *Service) AdmitReplan(ctx context.Context, sessionIDs []string) error {
	var live []livetv.Session
	for _, id := range sessionIDs {
		session, err := s.cfg.Store.Get(ctx, id)
		if err != nil || session.State == livetv.SessionEnded {
			continue
		}
		if session.ChargedTranscode {
			return nil
		}
		live = append(live, session)
	}
	refused := livetv.ErrSessionEnded
	for _, session := range live {
		err := s.chargeReplan(ctx, session.ID, session.Viewer.Scope.UserID)
		if err == nil || errors.Is(err, livetv.ErrCoordination) || ctx.Err() != nil {
			return err
		}
		refused = err
	}
	return refused
}

// chargeReplan charges one session for a transcode its ingest became, and
// admits it, as one step for the account; a refusal takes the charge back.
func (s *Service) chargeReplan(ctx context.Context, id string, userID int) error {
	remote, unlock, err := s.lockToCharge(ctx, id, userID)
	if err != nil {
		return err
	}
	defer unlock()
	charge := func(charged bool) error {
		_, err := s.cfg.Store.Touch(ctx, id, time.Time{}, func(session *livetv.Session) {
			session.ChargedTranscode = charged
		})
		return err
	}
	// Written first, so a library transcode admitted from then on counts it.
	if err := charge(true); err != nil {
		return err
	}
	err = s.admitChargedTranscode(ctx, userID, remote, "")
	if err != nil {
		_ = charge(false)
	}
	return err
}

func sameViewer(a, b livetv.Viewer) bool {
	return a.Scope.UserID == b.Scope.UserID && a.Scope.ProfileID == b.Scope.ProfileID
}

func samePlayer(a, b livetv.Viewer) bool { return playerOf(a) == playerOf(b) }

// sessionState is a session's state for its ingest's.
func sessionState(state livetv.IngestState) livetv.SessionState {
	switch state {
	case livetv.IngestReady, livetv.IngestGrace:
		return livetv.SessionReady
	case livetv.IngestReconnecting:
		return livetv.SessionReconnecting
	case livetv.IngestEnded:
		return livetv.SessionEnded
	}
	return livetv.SessionStarting
}

// settleCharge takes the charge off a session that plays the H.265 as it came:
// it pays only while it has a conversion. It runs inside the store's Touch. The
// hub moves a session to the conversion before it asks who pays, so a charge
// made since is not undone.
func settleCharge(hub livetv.Hub, held *livetv.Session) {
	if output, _ := hub.SessionOutput(held.ID); output == livetv.OutputHEVC {
		held.ChargedTranscode = false
	}
}

// current refreshes a live session's state, window and inventory from what it
// plays, and ends it when its ingest is gone. It writes nothing for a
// session that has not changed.
func (s *Service) current(ctx context.Context, session livetv.Session) livetv.Session {
	if session.State == livetv.SessionEnded || session.IngestID == "" {
		return session
	}
	hub, _, _, err := s.neighbors()
	if err != nil {
		return session
	}
	var rendition livetv.Rendition
	if session.Direct {
		ingest, known := hub.SessionState(session.ID)
		if known {
			session.State = sessionState(ingest)
			if report, reported := hub.SessionReport(session.ID); reported {
				session.Playback = &report
			}
			return session
		}
		err = livetv.ErrIngestEnded
	} else {
		rendition, err = hub.SessionRendition(session.ID)
	}
	if errors.Is(err, livetv.ErrOutputStarting) {
		session.State = livetv.SessionStarting
		return session
	}
	if err != nil {
		// The hub decides the reason before it detaches a batch. Let
		// HubEnded finalize all records before any event is published.
		if reason := hub.EndReason(session.ID); reason != "" {
			session.State, session.EndReason = livetv.SessionEnded, reason
			return session
		}
		s.end(ctx, session.ID, livetv.EndIngestEnded)
		if ended, err := s.cfg.Store.Get(ctx, session.ID); err == nil {
			return ended
		}
		return session
	}
	state := livetv.SessionReady
	select {
	case <-session.BeginsOn(rendition):
	default:
		state = livetv.SessionStarting
	}
	if ingest, known := hub.SessionState(session.ID); known && state == livetv.SessionReady {
		state = sessionState(ingest)
	}
	// The viewer can be on another output than they began on.
	session.InParts = session.Quick && livetv.InParts(rendition)
	session.State, session.Inventory = state, rendition.Inventory()
	if report, known := hub.SessionReport(session.ID); known {
		session.Playback = &report
	}
	_, session.NotGivenHEVC = hub.SessionOutput(session.ID)
	if state != livetv.SessionStarting {
		if playlist, err := session.Playlist(ctx, rendition, rendition.Epoch(), livetv.Await{}); err == nil {
			session.WindowStart, session.LiveEdge = playlist.WindowStart, playlist.LiveEdge
			session.StartOffset = playlist.StartOffset
		}
	}
	return session
}

// owned is a session of the viewer's profile, or not found.
func (s *Service) owned(ctx context.Context, viewer livetv.Viewer, id string) (livetv.Session, error) {
	if !validID(id) {
		return livetv.Session{}, livetv.ErrNotFound
	}
	session, err := s.cfg.Store.Get(ctx, id)
	if err != nil || !sameViewer(session.Viewer, viewer) {
		return livetv.Session{}, livetv.ErrNotFound
	}
	return session, nil
}

// Get answers the viewer's session, ended or not, as it is now.
func (s *Service) Get(ctx context.Context, viewer livetv.Viewer, id string) (livetv.Session, error) {
	session, err := s.owned(ctx, viewer, id)
	if err != nil {
		return livetv.Session{}, err
	}
	return s.current(ctx, session), nil
}

// maxWaiting is how many reads of a session wait for its start at once: a player has
// one, and another when it asks anew. One more is answered as it is.
const maxWaiting = 4

// Settled is livetv.Sessions.Settled.
func (s *Service) Settled(ctx context.Context, viewer livetv.Viewer, id string, wait time.Duration) (livetv.Session, error) {
	session, err := s.Get(ctx, viewer, id)
	if err != nil || session.State != livetv.SessionStarting {
		return session, err
	}
	t := s.onItsWay(id)
	if t == nil {
		// It has come to something since, or it starts on another server.
		return s.Get(ctx, viewer, id)
	}
	defer t.waiting.Add(-1)
	if t.waiting.Add(1) > maxWaiting {
		return session, nil
	}
	enough := time.NewTimer(min(wait, livetv.MaxSettleWait))
	defer enough.Stop()
	select {
	case <-t.done:
	case <-enough.C:
	case <-ctx.Done():
		return livetv.Session{}, ctx.Err()
	}
	return s.Get(ctx, viewer, id)
}

// Heartbeat extends the viewer's session and answers it as it is now. An
// ended session answers livetv.ErrSessionEnded; Get says why.
func (s *Service) Heartbeat(ctx context.Context, viewer livetv.Viewer, id string, beat livetv.Beat) (livetv.Session, error) {
	paused := beat.Paused
	session, err := s.owned(ctx, viewer, id)
	if err != nil {
		return livetv.Session{}, err
	}
	if session.State == livetv.SessionEnded {
		return livetv.Session{}, livetv.ErrSessionEnded
	}
	now := s.cfg.Now()
	// Access is asked with the profile's limits as this request resolved
	// them, not as they were when the session started: a profile that may no
	// longer watch the channel ends its session here, and one that may keeps
	// its new limits and revision for the fetches that follow (FetchGuard
	// asks with the session's scope).
	var admitted *livetv.LiveAccess
	hub, _, allowed, err := s.neighbors()
	if err == nil {
		answer, err := allowed.LiveAccess(ctx, viewer.Scope, session.ChannelID, now)
		switch {
		case errors.Is(err, livetv.ErrNotFound), err == nil && answer.NoStreams:
			s.end(ctx, id, livetv.EndAccessChanged)
			return livetv.Session{}, livetv.ErrSessionEnded
		case err == nil:
			admitted = &answer
		}
	}
	fresh := s.current(ctx, session)
	if fresh.State == livetv.SessionEnded {
		return livetv.Session{}, livetv.ErrSessionEnded
	}
	if paused && session.PausedTooLong(now) {
		s.end(ctx, id, livetv.EndExpired)
		return livetv.Session{}, livetv.ErrSessionEnded
	}
	touched, err := s.cfg.Store.Touch(ctx, id, now.Add(livetv.SessionExpiry), func(held *livetv.Session) {
		wasPaused := held.Paused
		held.Paused = paused
		if said := beat.Stalls; said != nil {
			// Totals, which only grow: beats can overtake each other.
			if before := held.Stalls; before != nil {
				said = &livetv.Stalls{Count: max(before.Count, said.Count), Time: max(before.Time, said.Time)}
			}
			held.Stalls = said
		}
		switch {
		case !paused:
			held.PausedAt = time.Time{}
		case held.PausedAt.IsZero():
			held.PausedAt = now
		}
		// By what this heartbeat is answered: one that says starting has
		// not told the player that the session got ready since.
		held.Seen = held.Seen || !session.ReadyAt.IsZero()
		held.State, held.Inventory, held.WindowStart, held.LiveEdge = fresh.State, fresh.Inventory, fresh.WindowStart, fresh.LiveEdge
		held.StartOffset = fresh.StartOffset
		if fresh.Playback != nil {
			held.Playback = fresh.Playback
		}
		held.InParts, held.NotGivenHEVC = fresh.InParts, fresh.NotGivenHEVC
		settleCharge(hub, held)
		program := held.ProgramID
		if admitted != nil {
			program = admitted.ProgramID
		}
		held.Watch.Note(program, wasPaused, now)
		if admitted != nil {
			held.ProgramID, held.AccessRevision, held.Viewer.Scope = admitted.ProgramID, admitted.AccessRevision, viewer.Scope
			// The window follows what the profile may have now and only
			// ever narrows: a limit tightened mid-session takes the seek
			// range away, and one loosened does not hand back what the
			// session never asked for.
			held.Timeshift = min(held.Timeshift, admitted.Timeshift)
		}
	})
	if errors.Is(err, livetv.ErrNotFound) {
		return livetv.Session{}, livetv.ErrSessionEnded
	}
	if err == nil && touched.Seen && !session.Seen {
		s.TakeOver(ctx, touched)
	}
	return touched, err
}

// Stop ends the viewer's session. Stopping one that is gone is not an error.
func (s *Service) Stop(ctx context.Context, viewer livetv.Viewer, id string) error {
	return s.stop(ctx, viewer, id, livetv.Hub.Leave)
}

// Release is livetv.Sessions.Release.
func (s *Service) Release(ctx context.Context, viewer livetv.Viewer, id string) error {
	return s.stop(ctx, viewer, id, livetv.Hub.Abandon)
}

func (s *Service) stop(ctx context.Context, viewer livetv.Viewer, id string, leave func(livetv.Hub, context.Context, string) error) error {
	_, err := s.owned(ctx, viewer, id)
	switch {
	case errors.Is(err, livetv.ErrNotFound):
		return nil
	case err != nil:
		return err
	}
	s.endBy(ctx, id, livetv.EndStopped, leave)
	return nil
}

// end ends the record and leaves the hub, in this order: a session that has left
// the hub while its record lives reads as one whose channel ended (current).
// Every end but the player's own stop is told to the session's profile, once.
func (s *Service) end(ctx context.Context, id string, reason livetv.EndReason) {
	s.endBy(ctx, id, reason, livetv.Hub.Leave)
}

func (s *Service) endBy(ctx context.Context, id string, reason livetv.EndReason, leave func(livetv.Hub, context.Context, string) error) {
	if s.onItsWay(id) != nil {
		s.drop(ctx, id, reason)
		return
	}
	p := s.cfg.Parts
	attached := p != nil && p.Hub != nil
	if attached {
		s.refreshPlayback(ctx, p.Hub, id)
	}
	event, ended := s.recordEnd(ctx, id, reason, time.Time{})
	if attached {
		_ = leave(p.Hub, ctx, id)
	}
	if ended {
		s.publish(ctx, event)
	}
}

// refreshPlayback stores the newest report of a live session's playback on
// its record, keeping its expiry: what the session played is recorded as it
// was at its end, a replan included, whether or not a heartbeat came since.
func (s *Service) refreshPlayback(ctx context.Context, hub livetv.Hub, id string) {
	s.refreshPlaybackFrom(ctx, hub, id, playbackReports{})
}

// playbackReports are the reports read in one pass over many sessions, one an
// output. A nil report is one the hub did not have.
type playbackReports map[playedOutput]*livetv.PlaybackReport

type playedOutput struct {
	ingestID string
	output   livetv.Output
	// direct is the session that is given the stream as it came: what is told of its
	// buffer is its own.
	direct string
}

func (r playbackReports) of(hub livetv.Hub, session livetv.Session) *livetv.PlaybackReport {
	played := playedOutput{ingestID: session.IngestID}
	if session.Direct {
		played.direct = session.ID
	}
	played.output, _ = hub.SessionOutput(session.ID)
	report, read := r[played]
	if !read {
		if found, ok := hub.SessionReport(session.ID); ok {
			report = &found
		}
		r[played] = report
	}
	return report
}

// refreshPlaybackFrom is refreshPlayback reading each output's report once
// into reports.
func (s *Service) refreshPlaybackFrom(ctx context.Context, hub livetv.Hub, id string, reports playbackReports) {
	session, err := s.cfg.Store.Get(ctx, id)
	if err != nil || session.State == livetv.SessionEnded || session.IngestID == "" {
		return
	}
	report := reports.of(hub, session)
	if report == nil {
		return
	}
	// The zero expiry keeps the record's own: a heartbeat or fetch that
	// extended it since the read above is not undone.
	_, _ = s.cfg.Store.Touch(ctx, id, time.Time{}, func(held *livetv.Session) {
		held.Playback = report
		settleCharge(hub, held)
	})
}

type endEvent struct {
	userID        int
	profileID, id string
	reason        livetv.EndReason
}

func eventFor(session livetv.Session, reason livetv.EndReason) endEvent {
	scope := session.Viewer.Scope
	return endEvent{scope.UserID, scope.ProfileID, session.ID, reason}
}

func (s *Service) publish(ctx context.Context, events ...endEvent) {
	if s.cfg.Events == nil {
		return
	}
	for _, event := range events {
		if event.reason != livetv.EndStopped {
			s.cfg.Events.SessionEnded(ctx, event.userID, event.profileID, event.id, string(event.reason))
		}
	}
}

// recordEnd ends the record and returns the event only to the caller
// that won the race to end it.
func (s *Service) recordEnd(ctx context.Context, id string, reason livetv.EndReason, expected time.Time) (endEvent, bool) {
	session, err := s.cfg.Store.Get(ctx, id)
	if err != nil || session.State == livetv.SessionEnded || (!expected.IsZero() && !session.ExpiresAt.Equal(expected)) {
		return endEvent{}, false
	}
	return eventFor(session, reason), s.cfg.Store.EndOnce(id, reason, expected)
}

// EndFor ends every live session filter matches.
func (s *Service) EndFor(ctx context.Context, filter livetv.SessionFilter, reason livetv.EndReason) (int, error) {
	sessions, err := s.cfg.Store.List(ctx, filter)
	for _, session := range sessions {
		s.end(ctx, session.ID, reason)
	}
	return len(sessions), err
}

// HubEnded ends the sessions the hub ended: their ingest's feed failed for
// good, its source changed, or the server is stopping.
func (s *Service) HubEnded(ctx context.Context, sessionIDs []string, reason livetv.EndReason) {
	reports := playbackReports{}
	events := make([]endEvent, 0, len(sessionIDs))
	for _, id := range sessionIDs {
		if p := s.cfg.Parts; p != nil && p.Hub != nil {
			s.refreshPlaybackFrom(ctx, p.Hub, id, reports)
		}
		if event, ended := s.recordEnd(ctx, id, reason, time.Time{}); ended {
			events = append(events, event)
		}
	}
	// Publication can wait on another service. Every viewer must already
	// see the terminal decision while the first event is in flight.
	if reason == livetv.EndOutranked {
		// The start that ended them waits for this to claim the connection.
		s.publishAside(ctx, events)
		return
	}
	s.publish(ctx, events...)
}

// List is the admin stream list's sessions.
func (s *Service) List(ctx context.Context) ([]livetv.Session, error) {
	return s.cfg.Store.List(ctx, livetv.SessionFilter{})
}
