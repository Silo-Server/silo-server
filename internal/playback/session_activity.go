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

// SetDeliveryActivityReader installs the reader for media that another node
// served for a remote-transport session. A remote session otherwise stays alive
// only on its client's progress reports, so a client that pulls media without
// reporting (a Cast receiver whose sender phone went to sleep) would be reaped
// mid-playback.
//
// Unlike compatibility activity, a failed lookup does not protect sessions: the
// sweep falls back to progress reports alone, as it did before this signal
// existed, rather than holding every remote session open during an outage.
func (m *SessionManager) SetDeliveryActivityReader(reader SessionActivityReader) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deliveryActivityReader = reader
}

// refreshDeliveryActivity merges node delivery into every remote-transport
// session, not only the ones about to expire. Their activity then stays as fresh
// as the media they receive, so they keep counting toward stream limits between
// sweeps, a session that goes idle during the lookup was still checked, and the
// paused grace runs from the last delivery however long it is. Delivery is
// media bytes, so it is playback progress too. A node records any playback
// response it serves, playlists included, and the record cannot tell them
// apart.
func (m *SessionManager) refreshDeliveryActivity(activeIdle, pausedIdle, startupIdle time.Duration) {
	m.mu.RLock()
	reader := m.deliveryActivityReader
	m.mu.RUnlock()
	m.refreshExternalActivity("node_delivery", reader, activeIdle, pausedIdle, startupIdle, false, true, func(s *Session, _ bool) bool {
		return s.remoteTransport
	})
}

func (m *SessionManager) refreshCompatActivity(activeIdle, pausedIdle, startupIdle time.Duration) map[*Session]bool {
	m.mu.RLock()
	reader := m.compatActivityReader
	m.mu.RUnlock()
	return m.refreshExternalActivity("compat", reader, activeIdle, pausedIdle, startupIdle, true, false, func(s *Session, inactive bool) bool {
		return s.IsJellyfinCompat && inactive
	})
}

// refreshExternalActivity merges activity recorded outside this replica into
// the sessions that include selects among those with no local transport;
// include is told whether the session is already inactive. When protectOnError
// is set, a failed lookup keeps that batch from expiring in this sweep; the
// returned map lists those sessions. When isPlayback is set the activity is
// media delivery and also moves the sessions' LastPlaybackAt.
func (m *SessionManager) refreshExternalActivity(source string, reader SessionActivityReader, activeIdle, pausedIdle, startupIdle time.Duration, protectOnError, isPlayback bool, include func(s *Session, inactive bool) bool) map[*Session]bool {
	if reader == nil {
		return nil
	}
	m.mu.RLock()
	now := time.Now()
	var candidates []Session
	originals := make(map[string]*Session)
	for id, s := range m.sessions {
		active, paused := remoteTransportGrace(s, activeIdle, pausedIdle)
		if s.activeTransportCount == 0 && include(s, m.sessionIsInactiveLocked(s, now, active, paused, startupIdle)) {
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
	protected := make(map[*Session]bool)
	for offset := 0; offset < len(candidates); offset += 256 {
		batch := candidates[offset:min(offset+256, len(candidates))]
		activity, err := reader(ctx, batch)
		if err != nil {
			slog.Warn("could not refresh external playback activity", "source", source, "error", err, "sessions", len(batch), "protecting", protectOnError)
		}
		m.mu.Lock()
		for _, candidate := range batch {
			current := m.sessions[candidate.ID]
			if current == nil || current != originals[candidate.ID] {
				continue
			}
			if err != nil {
				if protectOnError {
					protected[current] = true
				}
				continue
			}
			stamp := activity[candidate.ID]
			if stamp.After(current.LastActivityAt) {
				current.LastActivityAt = stamp
				if stamp.After(current.UpdatedAt) {
					current.UpdatedAt = stamp
				}
			}
			if isPlayback && stamp.After(current.LastPlaybackAt) {
				current.LastPlaybackAt = stamp
			}
		}
		m.mu.Unlock()
	}
	return protected
}

// SessionExpiryCandidate carries the exact inactivity threshold selected under
// the manager lock. The claimer must arbitrate retirement with durable pings.
type SessionExpiryCandidate struct {
	Session
	InactiveBefore time.Time
	// ByProgress marks a session offered because it went
	// NoProgressSessionGrace without playback progress while its contact is
	// fresh. InactiveBefore is then now minus that grace, and the claimer
	// compares it with the play's durable progress stamp, not its contact.
	ByProgress bool
}

// SupersededBy reports whether the attempt row's latest accepted sample shows
// that another replica holds the play of s, a copy reaped with ExpiredStalled.
//
// Such a copy still had fresh contact, so times cannot tell its own reports
// from another replica's: the row's time is the database's and the copy's is
// this server's, and a report reaches the row before the copy. It yields only
// to a sample its position does not already reflect or supersede that pauses
// the play or moves it. An unseen one repeating its position unpaused is the
// stalled player's own.
func (s *Session) SupersededBy(sample ProgressSampleV3) bool {
	return sample.Sequence > s.positionSequence && (sample.IsPaused || sample.Position != s.Position)
}

type SessionExpiryClaimer func(context.Context, []SessionExpiryCandidate) (map[string]bool, error)

func (m *SessionManager) SetCompatExpiryClaimer(claimer SessionExpiryClaimer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.compatExpiryClaimer = claimer
}

// Called with m.mu held so a successful claim cannot race local activity or a
// new transport. A single batched round trip has a strict 250ms deadline.
func (m *SessionManager) claimCompatExpiryLocked(now time.Time, activeIdle, pausedIdle, startupIdle time.Duration, protected map[*Session]bool) map[string]bool {
	if m.compatExpiryClaimer == nil {
		return nil
	}
	var candidates []SessionExpiryCandidate
	for _, s := range m.sessions {
		active, paused := remoteTransportGrace(s, activeIdle, pausedIdle)
		if !s.IsJellyfinCompat || protected[s] || s.activeTransportCount > 0 || !m.sessionIsInactiveLocked(s, now, active, paused, startupIdle) {
			continue
		}
		if len(candidates) == 256 {
			break
		}
		grace := active
		if s.IsPaused {
			grace = paused
		}
		candidate := SessionExpiryCandidate{Session: *s, InactiveBefore: now.Add(-max(grace, 0))}
		// Inactive with fresh contact means stalled playback. Another replica
		// progressing the play (counting its segments, starting progressive
		// responses, or taking reports that move its position or resume it)
		// keeps the play's progress stamp fresh, so the claim refuses this
		// stale copy. The shorter contact cutoff alone would let this copy
		// retire that play. A copy whose contact stopped still uses it.
		if s.LastActivityAt.After(candidate.InactiveBefore) {
			candidate.InactiveBefore, candidate.ByProgress = now.Add(-NoProgressSessionGrace), true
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

// DeliveryActivity reads when a node last delivered media for each session,
// for sessions this replica may not hold.
func (m *SessionManager) DeliveryActivity(ctx context.Context, sessions []Session) (map[string]time.Time, error) {
	m.mu.RLock()
	reader := m.deliveryActivityReader
	m.mu.RUnlock()
	if reader == nil {
		return nil, nil
	}
	return reader(ctx, sessions)
}
