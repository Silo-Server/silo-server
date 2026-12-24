package playback

import (
	"context"
	"log/slog"
	"time"
)

// SessionActivityReader reads persisted activity for the supplied native
// sessions, validating their account/profile ownership. Missing entries carry
// no additional activity. A failed lookup must not authorize session expiry.
type SessionActivityReader func(context.Context, []Session) (map[string]time.Time, error)

func (m *SessionManager) SetCompatActivityReader(reader SessionActivityReader) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.compatActivityReader = reader
}

// NodeDelivery is when nodes last served a session's client: anything for its
// playback, and media that is playback progress. Media can be zero.
type NodeDelivery struct {
	Contact time.Time
	Media   time.Time
}

// DeliveryActivityReader reads what nodes served for the supplied sessions.
// Missing entries mean nothing recent.
type DeliveryActivityReader func(context.Context, []Session) (map[string]NodeDelivery, error)

// SetDeliveryActivityReader installs the reader for media that another node
// served for a remote-transport session. A remote session otherwise stays alive
// only on its client's progress reports, so a client that pulls media without
// reporting (a Cast receiver whose sender phone went to sleep) would be reaped
// mid-playback.
//
// Unlike compatibility activity, a failed lookup does not keep a session whose
// contact stopped: the sweep falls back to progress reports alone, as it did
// before this signal existed, rather than holding every remote session open
// during an outage. It does keep one that is only stalled (see expireStalled).
func (m *SessionManager) SetDeliveryActivityReader(reader DeliveryActivityReader) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deliveryActivityReader = reader
}

// refreshDeliveryActivity merges node delivery into every remote-transport
// session, not only the ones about to expire. Their activity then stays as fresh
// as the media they receive, so they keep counting toward stream limits between
// sweeps, a session that goes idle during the lookup was still checked, and the
// paused grace runs from the last delivery however long it is. It also covers
// any session without progress for a minute, before that can release its slot:
// nodes serve Jellyfin sessions too, and another server may have moved a native
// one to a node. It returns the sessions whose lookup failed.
func (m *SessionManager) refreshDeliveryActivity(activeIdle, pausedIdle, startupIdle time.Duration) map[*Session]bool {
	m.mu.RLock()
	reader := m.deliveryActivityReader
	m.mu.RUnlock()
	now := time.Now()
	return m.refreshExternalActivity("node_delivery", reader, activeIdle, pausedIdle, startupIdle, func(s *Session, _ bool) bool {
		return s.remoteTransport || playbackStalled(s, now, time.Minute)
	})
}

// refreshCompatActivity merges shared Jellyfin contact into inactive Jellyfin
// sessions. A failed lookup must not authorize their expiry, so the sessions it
// returns are kept in this sweep.
func (m *SessionManager) refreshCompatActivity(activeIdle, pausedIdle, startupIdle time.Duration) map[*Session]bool {
	m.mu.RLock()
	reader := m.compatActivityReader
	m.mu.RUnlock()
	if reader == nil {
		return nil
	}
	contact := func(ctx context.Context, sessions []Session) (map[string]NodeDelivery, error) {
		stamps, err := reader(ctx, sessions)
		activity := make(map[string]NodeDelivery, len(stamps))
		for id, stamp := range stamps {
			activity[id] = NodeDelivery{Contact: stamp}
		}
		return activity, err
	}
	return m.refreshExternalActivity("compat", contact, activeIdle, pausedIdle, startupIdle, func(s *Session, inactive bool) bool {
		return s.IsJellyfinCompat && inactive && s.activeTransportCount == 0
	})
}

// refreshExternalActivity merges activity recorded outside this replica into
// the sessions that include selects; include is told whether the session is
// already inactive. It returns the sessions whose lookup failed.
func (m *SessionManager) refreshExternalActivity(source string, reader DeliveryActivityReader, activeIdle, pausedIdle, startupIdle time.Duration, include func(s *Session, inactive bool) bool) map[*Session]bool {
	if reader == nil {
		return nil
	}
	m.mu.RLock()
	now := time.Now()
	var candidates []Session
	originals := make(map[string]*Session)
	for id, s := range m.copiesLocked() {
		active, paused := remoteTransportGrace(s, activeIdle, pausedIdle)
		if include(s, m.sessionIsInactiveLocked(s, now, active, paused, startupIdle)) {
			candidates = append(candidates, *s)
			originals[id] = s
		}
	}
	m.mu.RUnlock()
	if len(candidates) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	failed := make(map[*Session]bool)
	for offset := 0; offset < len(candidates); offset += 256 {
		batch := candidates[offset:min(offset+256, len(candidates))]
		activity, err := reader(ctx, batch)
		if err != nil {
			slog.Warn("could not refresh external playback activity", "source", source, "error", err, "sessions", len(batch))
		}
		m.mu.Lock()
		for _, candidate := range batch {
			current := m.copyLocked(candidate.ID)
			if current == nil || current != originals[candidate.ID] {
				continue
			}
			if err != nil {
				failed[current] = true
				continue
			}
			stamp := activity[candidate.ID]
			if stamp.Contact.After(current.LastActivityAt) {
				current.LastActivityAt = stamp.Contact
				if stamp.Contact.After(current.UpdatedAt) {
					current.UpdatedAt = stamp.Contact
				}
			}
			if stamp.Media.After(current.LastPlaybackAt) {
				current.progressLocked(stamp.Media)
			}
		}
		m.mu.Unlock()
	}
	return failed
}

// SessionExpiryCandidate carries the exact inactivity threshold selected under
// the manager lock. The claimer must arbitrate retirement with durable pings.
type SessionExpiryCandidate struct {
	Session
	InactiveBefore time.Time
	// ByProgress marks a session offered because its playback stalled while
	// its contact is fresh. The claimer then compares the play's shared
	// progress (SharedProgressSQL) with NoProgressSessionGrace plus
	// SharedProgressMargin instead of its contact with InactiveBefore.
	ByProgress bool
}

type SessionExpiryClaimer func(context.Context, []SessionExpiryCandidate) (map[string]bool, error)

func (m *SessionManager) SetCompatExpiryClaimer(claimer SessionExpiryClaimer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.compatExpiryClaimer = claimer
}

// Called with m.mu held so a successful claim cannot race local activity or a
// new transport. A single batched round trip has a strict 250ms deadline.
func (m *SessionManager) claimCompatExpiryLocked(now time.Time, activeIdle, pausedIdle, startupIdle time.Duration, protected, unread map[*Session]bool) map[string]bool {
	if m.compatExpiryClaimer == nil {
		return nil
	}
	var candidates []SessionExpiryCandidate
	for _, s := range m.sessions {
		active, paused := remoteTransportGrace(s, activeIdle, pausedIdle)
		idle := m.idleLocked(s, now, activeIdle, pausedIdle, startupIdle)
		stalled := !unread[s] && playbackStalled(s, now, NoProgressSessionGrace)
		if !s.IsJellyfinCompat || protected[s] || !idle && !stalled {
			continue
		}
		if len(candidates) == 256 {
			break
		}
		grace := active
		if s.IsPaused {
			grace = paused
		}
		// A stalled copy whose contact is fresh can be one whose play another
		// replica is progressing. Judged by contact alone, it could retire that
		// play; the play's shared progress refuses it. A copy whose contact
		// stopped also checks for newer progress on another server.
		candidate := SessionExpiryCandidate{
			Session: *s, InactiveBefore: now.Add(-max(grace, 0)),
			ByProgress: !idle,
		}
		candidates = append(candidates, candidate)
	}
	claimed := make(map[string]bool)
	if len(candidates) == 0 {
		return claimed
	}
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	result, err := m.compatExpiryClaimer(ctx, candidates)
	if err != nil {
		slog.Warn("could not claim shared compatibility playback expiry", "error", err, "sessions", len(candidates))
		return claimed
	}
	return result
}

// ClaimCompatExpiry runs the shared compatibility expiry claim for sessions
// this replica may not hold: the cluster sweep ends a Jellyfin play no
// replica holds through the same claim the reaper uses. ok is false when no
// claimer is configured.
func (m *SessionManager) ClaimCompatExpiry(ctx context.Context, candidates []SessionExpiryCandidate) (map[string]bool, bool, error) {
	m.mu.RLock()
	claimer := m.compatExpiryClaimer
	m.mu.RUnlock()
	if claimer == nil {
		return nil, false, nil
	}
	claimed, err := claimer(ctx, candidates)
	return claimed, true, err
}

// CompatAdminEnd ends the Jellyfin play attached to a native session an
// administrator stopped or terminated, and reports whether it ended one.
type CompatAdminEnd func(ctx context.Context, sessionID string) bool

func (m *SessionManager) SetCompatAdminEnd(end CompatAdminEnd) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.compatAdminEnd = end
}

// EndCompatPlayAsAdmin tells the Jellyfin surface that an administrator ended
// sessionID, whether or not this replica holds the session. A Jellyfin play
// keeps its own routing row and transcode, which stopping the native session
// does not reach: the client's next request would rebuild the session from
// that row. It reports whether a play was ended.
func (m *SessionManager) EndCompatPlayAsAdmin(ctx context.Context, sessionID string) bool {
	m.mu.RLock()
	end := m.compatAdminEnd
	m.mu.RUnlock()
	return end != nil && end(ctx, sessionID)
}

// DeliveryActivity reads when nodes last served each session's client,
// for sessions this replica may not hold.
func (m *SessionManager) DeliveryActivity(ctx context.Context, sessions []Session) (map[string]NodeDelivery, error) {
	m.mu.RLock()
	reader := m.deliveryActivityReader
	m.mu.RUnlock()
	if reader == nil {
		return nil, nil
	}
	return reader(ctx, sessions)
}
