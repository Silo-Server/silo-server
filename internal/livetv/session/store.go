// Package session is the viewer's side of live TV channels on one server:
// the session service (livetv.Sessions) with its reaper, the in-memory
// session store, the account limits over playback's, and the access check
// the lineup answers.
package session

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

var _ livetv.SessionStore = (*Store)(nil)

// The server gives the store its history by this method.
var _ interface{ SetHistory(livetv.LiveHistory) } = (*Store)(nil)

// Store keeps session records in the lease holder's memory. A record
// expires by itself at its ExpiresAt. An ended or
// refused one is kept for livetv.SessionExpiry so its player can read why.
// A live session that expires (its player sent no heartbeat and fetched
// nothing for livetv.SessionExpiry) is one that ended: it reads as ended
// with livetv.EndExpired for a further livetv.SessionExpiry, and is gone
// after that.
//
// Every method holds one mutex for a short, bounded time. The change given to
// Touch runs under it and may ask the hub (settleCharge). So the locks are taken
// in this order: playback's, the store's, the hub's. CountAccount is safe to call
// under playback's own lock, and nothing that holds the hub's may call the store.
type Store struct {
	now func() time.Time

	mu       sync.Mutex
	byID     map[string]livetv.Session
	attempts map[attemptKey]string
	byUser   map[int]map[string]struct{}
	swept    time.Time
	// A read can settle an expiry before the reaper sees it. Queue just
	// enough for the next pass to notify the profile outside the lock.
	expired []livetv.Session
	// history is told of each record once, when it ends (SetHistory).
	history livetv.LiveHistory
}

// SetHistory tells history of every session as it ends: stopped, ended,
// refused or expired, once each. Set it before the store is used.
func (s *Store) SetHistory(history livetv.LiveHistory) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.history = history
}

// endedLocked records that a session just ended at now.
func (s *Store) endedLocked(session *livetv.Session, now time.Time) {
	session.EndedAt = now
	if s.history != nil {
		s.history.Record(*session)
	}
}

// playerKey names a player of a profile. It shows one picture, and is one
// stream of its account, also while it holds two sessions to change channel.
type playerKey struct {
	userID            int
	profileID, player string
}

func playerOf(v livetv.Viewer) playerKey {
	return playerKey{v.Scope.UserID, v.Scope.ProfileID, v.PlayerInstanceID}
}

// attemptKey is what makes two start requests one: the player and the
// attempt.
type attemptKey struct {
	playerKey
	attemptID string
}

func keyOf(s livetv.Session) attemptKey { return attemptKey{playerOf(s.Viewer), s.AttemptID} }

// NewStore makes an empty store on clock now (time.Now when nil).
func NewStore(now func() time.Time) *Store {
	if now == nil {
		now = time.Now
	}
	return &Store{now: now, byID: map[string]livetv.Session{}, attempts: map[attemptKey]string{}, byUser: map[int]map[string]struct{}{}}
}

// sweepEvery bounds how long an expired record stays in memory when nobody
// reads it.
const sweepEvery = livetv.ReapInterval

// getLocked is the record of id while it is kept: a live session past its
// expiry is answered ended (settledLocked).
func (s *Store) getLocked(id string, now time.Time) (livetv.Session, bool) {
	session, ok := s.byID[id]
	if !ok {
		return livetv.Session{}, false
	}
	return s.settledLocked(session, now)
}

// settledLocked is a record as it stands at now: a live session past its
// expiry ends as expired and is kept a further livetv.SessionExpiry, and a
// record past the time it is kept is dropped.
func (s *Store) settledLocked(session livetv.Session, now time.Time) (livetv.Session, bool) {
	if session.ExpiresAt.After(now) {
		return session, true
	}
	if session.State != livetv.SessionEnded {
		session.State, session.EndReason = livetv.SessionEnded, livetv.EndExpired
		// It ended when it expired, whenever that is noticed.
		s.endedLocked(&session, session.ExpiresAt)
		s.expired = append(s.expired, session)
		session.ExpiresAt = session.ExpiresAt.Add(livetv.SessionExpiry)
		if session.ExpiresAt.After(now) {
			s.byID[session.ID] = session
			return session, true
		}
	}
	s.dropLocked(session)
	return livetv.Session{}, false
}

func (s *Store) dropLocked(session livetv.Session) {
	delete(s.byID, session.ID)
	if key := keyOf(session); s.attempts[key] == session.ID {
		delete(s.attempts, key)
	}
	if ids := s.byUser[session.Viewer.Scope.UserID]; ids != nil {
		delete(ids, session.ID)
		if len(ids) == 0 {
			delete(s.byUser, session.Viewer.Scope.UserID)
		}
	}
}

// sweepLocked drops the expired records, at most every sweepEvery.
func (s *Store) sweepLocked(now time.Time) {
	if now.Sub(s.swept) < sweepEvery {
		return
	}
	s.swept = now
	for _, session := range s.byID {
		s.settledLocked(session, now)
	}
}

// Settle ends every live record past its expiry now, so that its end is
// recorded without waiting for someone to read it. Return the expiries
// since the previous pass, including those settled by a read or sweep.
func (s *Store) Settle() []livetv.Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.swept = now
	for _, session := range s.byID {
		s.settledLocked(session, now)
	}
	expired := s.expired
	s.expired = nil
	return expired
}

// Create stores session unless a record of the same profile, player and
// attempt has not expired, which it answers instead with created false.
func (s *Store) Create(_ context.Context, session livetv.Session) (livetv.Session, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.sweepLocked(now)
	key := keyOf(session)
	if id, ok := s.attempts[key]; ok {
		if held, live := s.getLocked(id, now); live {
			return held, false, nil
		}
	}
	if _, taken := s.byID[session.ID]; taken || session.ID == "" {
		return livetv.Session{}, false, livetv.ErrInvalid
	}
	s.byID[session.ID] = session
	s.attempts[key] = session.ID
	user := s.byUser[session.Viewer.Scope.UserID]
	if user == nil {
		user = map[string]struct{}{}
		s.byUser[session.Viewer.Scope.UserID] = user
	}
	user[session.ID] = struct{}{}
	return session, true, nil
}

// Get answers a record that has not expired, ended ones included.
func (s *Store) Get(_ context.Context, id string) (livetv.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	session, ok := s.getLocked(id, s.now())
	if !ok {
		return livetv.Session{}, livetv.ErrNotFound
	}
	return session, nil
}

// Touch extends a live session to expiresAt and applies change; a zero
// expiresAt keeps the expiry the record holds, for a change that is no sign
// of the player, or takes an earlier one that change sets. An ended session
// is answered as it is, with livetv.ErrSessionEnded.
func (s *Store) Touch(_ context.Context, id string, expiresAt time.Time, change func(*livetv.Session)) (livetv.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	session, ok := s.getLocked(id, s.now())
	switch {
	case !ok:
		return livetv.Session{}, livetv.ErrNotFound
	case session.State == livetv.SessionEnded:
		return session, livetv.ErrSessionEnded
	}
	if change != nil {
		change(&session)
	}
	// What change may not do: move the record off its identity, or end it
	// without End. The scope's limits may change (a heartbeat brings the
	// profile's as they are now); its account and profile may not.
	held := s.byID[id]
	scope := session.Viewer.Scope
	session.ID, session.Viewer, session.AttemptID, session.CreatedAt = held.ID, held.Viewer, held.AttemptID, held.CreatedAt
	if scope.UserID == held.Viewer.Scope.UserID && scope.ProfileID == held.Viewer.Scope.ProfileID {
		session.Viewer.Scope = scope
	}
	if session.State == livetv.SessionEnded {
		session.State = held.State
	}
	switch {
	case !expiresAt.IsZero():
		session.ExpiresAt = expiresAt
	case session.ExpiresAt.After(held.ExpiresAt):
		session.ExpiresAt = held.ExpiresAt
	}
	s.byID[id] = session
	return session, nil
}

// end marks a live session ended, with refusal when it was refused, and
// keeps it for livetv.SessionExpiry. It reports whether this call ended it.
func (s *Store) end(id string, reason livetv.EndReason, refusal livetv.Refusal, retry livetv.Retry, expected time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.endLocked(id, reason, refusal, retry, expected)
}

func (s *Store) endLocked(id string, reason livetv.EndReason, refusal livetv.Refusal, retry livetv.Retry, expected time.Time) bool {
	now := s.now()
	session, ok := s.getLocked(id, now)
	if !ok || session.State == livetv.SessionEnded || (!expected.IsZero() && !session.ExpiresAt.Equal(expected)) {
		return false
	}
	session.State, session.EndReason, session.Refusal = livetv.SessionEnded, reason, refusal
	session.Retry = retry
	session.ExpiresAt = now.Add(livetv.SessionExpiry)
	s.endedLocked(&session, now)
	s.byID[id] = session
	return true
}

// End marks a live session ended and keeps it for livetv.SessionExpiry.
func (s *Store) End(_ context.Context, id string, reason livetv.EndReason) error {
	s.EndOnce(id, reason, time.Time{})
	return nil
}

// EndOnce reports whether this call ended the session. A nonzero
// expected expiry protects a player that returned as its timer fired.
func (s *Store) EndOnce(id string, reason livetv.EndReason, expected time.Time) bool {
	return s.end(id, reason, "", livetv.Retry{}, expected)
}

// EndReplaced ends session id as replaced, unless by, which takes its place,
// has ended itself.
func (s *Store) EndReplaced(_ context.Context, id, by string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if newer, ok := s.getLocked(by, s.now()); !ok || newer.State == livetv.SessionEnded {
		return false, nil
	}
	return s.endLocked(id, livetv.EndReplaced, "", livetv.Retry{}, time.Time{}), nil
}

// Refuse ends a reserved session that never started, with why.
func (s *Store) Refuse(_ context.Context, id string, refusal livetv.Refusal, retry livetv.Retry) error {
	s.end(id, livetv.EndRefused, refusal, retry, time.Time{})
	return nil
}

func matches(session livetv.Session, f livetv.SessionFilter) bool {
	return (f.ID == "" || session.ID == f.ID) &&
		(f.UserID == 0 || session.Viewer.Scope.UserID == f.UserID) &&
		(f.ProfileID == "" || session.Viewer.Scope.ProfileID == f.ProfileID) &&
		(f.LoginSessionID == "" || session.Viewer.LoginSessionID == f.LoginSessionID) &&
		(f.PlayerInstanceID == "" || session.Viewer.PlayerInstanceID == f.PlayerInstanceID) &&
		(f.ChannelID == "" || session.ChannelID == f.ChannelID)
}

// List answers the sessions that have not ended and match filter, by id.
func (s *Store) List(_ context.Context, filter livetv.SessionFilter) ([]livetv.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	var out []livetv.Session
	consider := func(session livetv.Session) {
		if session.State != livetv.SessionEnded && session.ExpiresAt.After(now) && matches(session, filter) {
			out = append(out, session)
		}
	}
	if filter.UserID != 0 {
		for id := range s.byUser[filter.UserID] {
			consider(s.byID[id])
		}
	} else {
		for _, session := range s.byID {
			consider(session)
		}
	}
	slices.SortFunc(out, func(a, b livetv.Session) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

// CountAccount counts an account's players that have a session, and the
// transcodes it is charged for. It reads the account's own records only.
func (s *Store) CountAccount(_ context.Context, userID int) (streams, transcodes int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	// A session that takes over from another on the same ingest is charged
	// for the same transcode. One still starting has no ingest yet.
	players, charged := map[playerKey]struct{}{}, map[string]struct{}{}
	for id := range s.byUser[userID] {
		session := s.byID[id]
		if session.State == livetv.SessionEnded || !session.ExpiresAt.After(now) {
			continue
		}
		players[playerOf(session.Viewer)] = struct{}{}
		if session.ChargedTranscode {
			charged[cmp.Or(session.IngestID, session.ID)] = struct{}{}
		}
	}
	return len(players), len(charged), nil
}
