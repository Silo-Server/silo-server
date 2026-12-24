package playback

import (
	"context"
	"log/slog"
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/httpstream"
)

const (
	// progressSaveInterval is how often a server saves a session's latest
	// progress to the shared store while it keeps progressing. The save runs
	// in the idle sweep, so it can be one sweep later.
	progressSaveInterval = 30 * time.Second

	// SharedProgressMargin covers progress a server has made but not saved
	// yet: shared progress ends a play only once it is this much older than
	// NoProgressSessionGrace.
	SharedProgressMargin = time.Minute

	// ResumeProgressGrace lets the web player use up to two minutes of
	// buffered HLS at 0.5x, plus the time needed to save the next delivery.
	ResumeProgressGrace = 4*time.Minute + SharedProgressMargin

	// unheldProgressWindow is how long after its last media or report a session
	// this server holds no copy of is still tracked. It outlasts the time a
	// stalled play has, so a segment repeated slowly is still a repeat.
	unheldProgressWindow = NoProgressSessionGrace + 2*SharedProgressMargin

	// stalledClaimTimeout bounds one sweep's claims. What it cuts off is kept
	// and asked again at the next sweep.
	stalledClaimTimeout = 5 * time.Second
)

// SharedProgressSQL is when lifecycle row lc's play last made playback
// progress (Session.LastPlaybackAt) on any server or node, or when the play
// started, by the database's clock. It is NULL when that is unknown: the row was
// written before progress was saved, or it is stopped and saves no more (a
// rebuilt Jellyfin play can outlive its row). Such a play must not be ended for
// lack of progress.
const SharedProgressSQL = `(CASE WHEN lc.state <> 'stopped' THEN lc.activity_at END)`

// SharedProgressStore keeps one last-progress time per play for every server,
// so no server ends a play from its own copy alone. Times cross it as ages:
// the store applies them to its own clock, and server clocks need not agree.
type SharedProgressStore interface {
	// SaveProgress records how long ago each session last made progress. It
	// never moves a play's progress back. Only returned IDs were saved.
	SaveProgress(ctx context.Context, ages map[string]time.Duration) (map[string]bool, error)
	// ExpireStalled ends a play that is not Jellyfin's under stopID if no
	// server has seen it make progress, checking and ending it in one step,
	// and reports whether the play is over: this call ended it, or it was
	// already stopped. An error, a busy attempt or unknown progress keeps it.
	// If the last accepted sample was a pause, the paused timeout decides that
	// play (see pausedLeftToTimeout).
	ExpireStalled(ctx context.Context, sessionID, stopID string) (ended bool, err error)
	// ProgressAges returns the age of the last progress on any server for
	// each requested play with known progress.
	ProgressAges(ctx context.Context, ids []string) (map[string]time.Duration, error)
}

// SetSharedProgress installs the store that decides whether a stalled play
// ends. stopID names the stop an expiry records for a session. Without a
// store, this server's own copy decides.
func (m *SessionManager) SetSharedProgress(store SharedProgressStore, stopID func(sessionID string) string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sharedProgress, m.sharedProgressStopID = store, stopID
}

// savedProgress is when this server last saw a session make progress, and the
// latest such time it saved to the shared store.
type savedProgress struct {
	at, savedAt time.Time
}

// unheldProgress is the progress this server saw for a session it holds no copy
// of: media it sent, such as a Jellyfin segment relayed from a transcode node
// while another server holds the session, or the client's reports.
type unheldProgress struct {
	savedProgress
	segments httpstream.RecentSegments
	position positionProgress
	seen     time.Time
}

// progressLocked records playback progress s made at the given time, to be
// saved to the shared store.
func (s *Session) progressLocked(at time.Time) {
	s.LastPlaybackAt = at
	if at.After(s.progress.at) {
		s.progress.at = at
	}
}

// unheldLocked returns the progress tracked for a session this server holds no
// copy of, seen now, or nil when no store shares it. Such a session has no
// local clock to move, only the shared one.
func (m *SessionManager) unheldLocked(sessionID string, now time.Time) *unheldProgress {
	if m.sharedProgress == nil {
		return nil
	}
	if m.unheld == nil {
		m.unheld = make(map[string]*unheldProgress)
	}
	u := m.unheld[sessionID]
	if u == nil {
		u = &unheldProgress{}
		m.unheld[sessionID] = u
	}
	u.seen = now
	return u
}

// saveProgress saves to the shared store the progress made since each
// session's last save, at most every progressSaveInterval per session. A
// failed save is retried at the next sweep.
func (m *SessionManager) saveProgress() {
	m.mu.Lock()
	store := m.sharedProgress
	now := time.Now()
	type pendingSave struct {
		id       string
		progress *savedProgress
		at       time.Time
	}
	var saving []pendingSave
	ages := make(map[string]time.Duration)
	collect := func(id string, p *savedProgress) {
		if !p.at.After(p.savedAt) || now.Sub(p.savedAt) < progressSaveInterval {
			return
		}
		saving = append(saving, pendingSave{id, p, p.at})
		age := max(now.Sub(p.at), 0)
		if other, ok := ages[id]; !ok || age < other {
			ages[id] = age
		}
	}
	if store != nil {
		for id, s := range m.copiesLocked() {
			collect(id, &s.progress)
		}
		for id, u := range m.unheld {
			if now.Sub(u.seen) > unheldProgressWindow {
				delete(m.unheld, id)
				continue
			}
			collect(id, &u.savedProgress)
		}
	}
	m.mu.Unlock()
	if len(ages) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), stalledClaimTimeout)
	defer cancel()
	saved, err := store.SaveProgress(ctx, ages)
	if err != nil {
		slog.Warn("could not save playback progress for other servers", "component", "playback", "error", err, "sessions", len(ages))
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, save := range saving {
		if saved[save.id] {
			save.progress.savedAt = save.at
		}
	}
}

// idleLocked reports whether s has no media response open and its graces,
// which are longer for a remote transport, have run out.
func (m *SessionManager) idleLocked(s *Session, now time.Time, activeIdle, pausedIdle, startupIdle time.Duration) bool {
	activeIdle, pausedIdle = remoteTransportGrace(s, activeIdle, pausedIdle)
	return s.activeTransportCount == 0 && m.sessionIsInactiveLocked(s, now, activeIdle, pausedIdle, startupIdle)
}

// expireStalled asks the shared store about each session, other than
// Jellyfin's, that this server's copy shows as stalled, and returns the ones
// whose play is over. The others are kept, even when another server sends the
// play media: that server can have no copy, so this may be the only one. The
// contact rules still drop it once its own contact stops. A Jellyfin
// play is ended by its own claim (claimCompatExpiryLocked), against the same
// shared progress.
//
// unread lists the sessions whose node delivery could not be read, which are
// not asked about: a node may be sending them media. The store calls run
// without the manager's lock. The store's decision is final either way, and
// SharedProgressMargin covers what this server sees in between. A copy that
// says paused is asked too: the store keeps a play whose last accepted sample
// is a pause, and the copy's own pause state can be stale when the play's
// reports reach another server.
func (m *SessionManager) expireStalled(activeIdle, pausedIdle, startupIdle time.Duration, unread map[*Session]bool) map[*Session]bool {
	m.mu.RLock()
	store, stopID := m.sharedProgress, m.sharedProgressStopID
	now := time.Now()
	candidates := make(map[string]*Session)
	if store != nil {
		for id, s := range m.copiesLocked() {
			if !s.IsJellyfinCompat && !unread[s] && playbackStalled(s, now, NoProgressSessionGrace) &&
				!m.idleLocked(s, now, activeIdle, pausedIdle, startupIdle) {
				candidates[id] = s
			}
		}
	}
	m.mu.RUnlock()
	if len(candidates) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), stalledClaimTimeout)
	defer cancel()
	ids := make([]string, 0, len(candidates))
	for id := range candidates {
		ids = append(ids, id)
	}
	if filter, ok := store.(interface {
		StalledCandidates(context.Context, []string) ([]string, error)
	}); ok {
		filtered, err := filter.StalledCandidates(ctx, ids)
		if err != nil {
			slog.Warn("could not select stalled playback sessions", "component", "playback", "error", err)
			return nil
		}
		ids = filtered
	}
	over := make(map[*Session]bool, len(ids))
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		ended, err := store.ExpireStalled(ctx, id, stopID(id))
		if err != nil {
			slog.Warn("could not check a stalled playback session; keeping it", "component", "playback", "error", err, "session", id, "playback_session_id", id)
			continue
		}
		over[candidates[id]] = ended
	}
	return over
}

// refreshSharedProgress keeps a held stream counted when a different API
// server is delivering its media. Start a minute before slot release, leaving
// time for the next sweep. Admission itself never waits for a database read.
func (m *SessionManager) refreshSharedProgress() {
	m.mu.RLock()
	store := m.sharedProgress
	now := time.Now()
	var ids []string
	if store != nil {
		for id, s := range m.copiesLocked() {
			if playbackStalled(s, now, NoProgressSlotGrace-SharedProgressMargin) {
				ids = append(ids, id)
			}
		}
	}
	m.mu.RUnlock()
	if len(ids) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), stalledClaimTimeout)
	defer cancel()
	// Session map keys are unique. Each play has its own clock, so separate
	// batches can read independent snapshots under the same sweep deadline.
	const batchSize = 256
	for batch := range slices.Chunk(ids, batchSize) {
		readAt := time.Now()
		ages, err := store.ProgressAges(ctx, batch)
		if err != nil {
			slog.Warn("could not refresh shared playback progress", "component", "playback", "error", err)
			return
		}
		m.mu.Lock()
		for id, age := range ages {
			// Never send the shared clock back as a fresh local observation.
			at := readAt.Add(-max(age, 0))
			if s := m.copyLocked(id); s != nil && at.After(s.LastPlaybackAt) {
				s.LastPlaybackAt = at
			}
		}
		m.mu.Unlock()
	}
}

// SharedProgressAt is when the play last made progress on any server, on this
// server's clock, or the zero time when that is unknown. A rebuilt copy starts
// from it, so rebuilding a stuck play's copy does not restart its time.
func (m *SessionManager) SharedProgressAt(ctx context.Context, sessionID string) time.Time {
	m.mu.RLock()
	store := m.sharedProgress
	m.mu.RUnlock()
	if store == nil {
		return time.Time{}
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	ages, err := store.ProgressAges(ctx, []string{sessionID})
	age, ok := ages[sessionID]
	if err != nil {
		slog.WarnContext(ctx, "could not read a rebuilt playback session's progress", "component", "playback", "error", err, "session", sessionID, "playback_session_id", sessionID)
	}
	if err != nil || !ok {
		return time.Time{}
	}
	return time.Now().Add(-max(age, 0))
}
