package delivery

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// LoginSessions reports whether a login session of an account is still
// signed in: not revoked, not expired. An error is a read that failed, not
// an answer.
type LoginSessions func(ctx context.Context, loginSessionID string, userID int) (active bool, err error)

// checkTimeout bounds the reads of one fetch's check.
const checkTimeout = 5 * time.Second

var _ livetv.FetchGuard = (*Guard)(nil)

// Guard is livetv.FetchGuard. On every fetch, in this order:
//
//  1. The session record (Parts.SessionStore): gone, ended, refused or past
//     its expiry is livetv.ErrSessionEnded.
//  2. What it was started with (each answer kept LoginFresh, one read at a
//     time): its login session (LoginSessions), or the API key of a session
//     started with one (Parts.Credentials). One signed out, or a key gone,
//     ends the session as signed_out. A sign-out on this server ends it at
//     once through the sign-out hook; this covers a login session that only
//     expired or was revoked on another server, and a deleted key. A
//     session with neither is ended the same way: it has nothing a fetch
//     can check, so it would never end with its credential.
//  3. Access (Parts.Access), with the session's own profile and channel:
//     livetv.ErrNotFound alone ends the session as access_changed. Access
//     re-reads the profile's limits and the lineup at most every 4 seconds,
//     so a tightened rating, a revoked grant, a deleted profile, a disabled
//     channel or live channels turned off end the session at the first
//     fetch after that.
//  4. The touch: the session's expiry moves to now plus SessionExpiry, as a
//     heartbeat moves it; the access revision and program are recorded, and
//     the session's timeshift window is cut to what Access allows now.
//
// Any other error at any step is livetv.ErrCheckUnavailable: the fetch is
// answered 503 with Retry-After, and the session is neither ended nor
// extended. Every step runs apart from the fetch's context,
// so a player that cancels a segment request fails nothing and ends
// nothing.
type Guard struct {
	// Parts is read on each call: SessionStore, Access, Sessions.
	Parts *livetv.Parts
	// LoginSessions checks the login session a session was started under. With
	// nil, a fetch of such a session is livetv.ErrCheckUnavailable.
	LoginSessions LoginSessions
	// Now is the clock; time.Now when nil.
	Now func() time.Time

	credentials credentialCache
}

// LoginFresh is how long the answer about a session's login session or API
// key is reused: the same as Access's answers, so a fetch costs at most one
// read of each every 4 seconds per viewer.
const LoginFresh = 4 * time.Second

func (g *Guard) now() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

// Authorize is livetv.FetchGuard.
func (g *Guard) Authorize(ctx context.Context, sessionID string) (livetv.Session, error) {
	return g.check(ctx, sessionID, true)
}

// Recheck is livetv.FetchGuard.
func (g *Guard) Recheck(ctx context.Context, sessionID string) (livetv.Session, error) {
	return g.check(ctx, sessionID, false)
}

func (g *Guard) check(ctx context.Context, sessionID string, fetched bool) (livetv.Session, error) {
	p := g.Parts
	if p == nil || p.SessionStore == nil || p.Access == nil {
		return livetv.Session{}, fmt.Errorf("%w: %w", livetv.ErrCheckUnavailable, livetv.ErrNotAvailable)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), checkTimeout)
	defer cancel()
	session, err := p.SessionStore.Get(ctx, sessionID)
	switch {
	case errors.Is(err, livetv.ErrNotFound), errors.Is(err, livetv.ErrSessionEnded):
		return livetv.Session{}, livetv.ErrSessionEnded
	case err != nil:
		return livetv.Session{}, fmt.Errorf("%w: %w", livetv.ErrCheckUnavailable, err)
	}
	now := g.now()
	if session.State == livetv.SessionEnded || (!session.ExpiresAt.IsZero() && !now.Before(session.ExpiresAt)) {
		// An expired record is the reaper's to end.
		return livetv.Session{}, livetv.ErrSessionEnded
	}

	if ended, err := g.credential(ctx, p, session, now); err != nil || ended {
		if ended {
			g.end(ctx, session, livetv.EndSignedOut)
			return livetv.Session{}, livetv.ErrSessionEnded
		}
		return livetv.Session{}, fmt.Errorf("%w: %w", livetv.ErrCheckUnavailable, err)
	}

	admitted, err := p.Access.LiveAccess(ctx, session.Viewer.Scope, session.ChannelID, now)
	switch {
	case errors.Is(err, livetv.ErrNotFound), err == nil && admitted.NoStreams:
		g.end(ctx, session, livetv.EndAccessChanged)
		return livetv.Session{}, livetv.ErrSessionEnded
	case err != nil:
		return livetv.Session{}, fmt.Errorf("%w: %w", livetv.ErrCheckUnavailable, err)
	}

	var expires time.Time // unchanged
	if fetched {
		expires = now.Add(livetv.SessionExpiry)
	}
	touched, err := p.SessionStore.Touch(ctx, sessionID, expires, func(held *livetv.Session) {
		// Access admitted the profile again: the session continues under
		// what it may watch now. Its window shrinks to what the profile is
		// allowed now (a limit or a child profile allows none) and never
		// widens while it runs; this fetch is served under it.
		held.Watch.Activity(admitted.ProgramID, now)
		held.Seen = held.Seen || fetched && !held.ReadyAt.IsZero()
		held.AccessRevision, held.ProgramID = admitted.AccessRevision, admitted.ProgramID
		held.Timeshift = min(held.Timeshift, admitted.Timeshift)
	})
	switch {
	case errors.Is(err, livetv.ErrNotFound), errors.Is(err, livetv.ErrSessionEnded):
		return livetv.Session{}, livetv.ErrSessionEnded
	case err != nil:
		return livetv.Session{}, fmt.Errorf("%w: %w", livetv.ErrCheckUnavailable, err)
	}
	if fetched && touched.Replaces != "" && !session.Seen && p.Sessions != nil {
		// Its player came for it: the channel it showed before is left now.
		p.Sessions.TakeOver(ctx, touched)
	}
	return touched, nil
}

// credential checks what the session was started with: its login session,
// or the API key of a session started with one (Parts.Credentials). It
// reports ended for a login session signed out, a key gone, and a session
// with neither, which has nothing a fetch can check and so would never end
// with its credential. An error is a read that failed, or a check this
// build cannot make.
func (g *Guard) credential(ctx context.Context, p *livetv.Parts, session livetv.Session, now time.Time) (ended bool, err error) {
	viewer := session.Viewer
	var active bool
	switch {
	case viewer.LoginSessionID != "":
		if g.LoginSessions == nil {
			return false, errors.New("no login session check")
		}
		active, err = g.credentials.active(ctx, credentialKey{login: viewer.LoginSessionID, userID: viewer.Scope.UserID}, now,
			func(ctx context.Context) (bool, error) {
				return g.LoginSessions(ctx, viewer.LoginSessionID, viewer.Scope.UserID)
			})
	case viewer.APIKeyID != 0:
		if p.Credentials == nil {
			return false, errors.New("no API key check")
		}
		active, err = g.credentials.active(ctx, credentialKey{apiKey: viewer.APIKeyID, userID: viewer.Scope.UserID}, now,
			func(ctx context.Context) (bool, error) {
				return p.Credentials.APIKeyActive(ctx, viewer.Scope.UserID, viewer.APIKeyID)
			})
	default:
		return true, nil
	}
	return err == nil && !active, err
}

// end ends the session through the session service, so that its hub slot
// is left and its profile is told, as any other end is.
func (g *Guard) end(ctx context.Context, session livetv.Session, reason livetv.EndReason) {
	sessions := g.Parts.Sessions
	if sessions == nil {
		return
	}
	_, _ = sessions.EndFor(ctx, livetv.SessionFilter{ID: session.ID}, reason)
}

// credentialCache keeps each login session's or API key's answer for
// LoginFresh, and makes one read at a time for each: fetches that find a
// read in flight wait for it. A failed read is not kept.
type credentialCache struct {
	mu      sync.Mutex
	entries map[credentialKey]credentialEntry
	reading map[credentialKey]*credentialRead
}

// credentialKey is a login session or an API key, of an account.
type credentialKey struct {
	login  string
	apiKey int64
	userID int
}

type credentialEntry struct {
	active  bool
	expires time.Time
}

type credentialRead struct {
	done   chan struct{}
	active bool
	err    error
}

// credentialCacheMax bounds the credentials kept; past it the cache starts
// again, which costs one read each.
const credentialCacheMax = 4096

func (c *credentialCache) active(ctx context.Context, key credentialKey, now time.Time, read func(context.Context) (bool, error)) (bool, error) {
	c.mu.Lock()
	if entry, ok := c.entries[key]; ok && now.Before(entry.expires) {
		c.mu.Unlock()
		return entry.active, nil
	}
	if flight := c.reading[key]; flight != nil {
		c.mu.Unlock()
		select {
		case <-flight.done:
			return flight.active, flight.err
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	flight := &credentialRead{done: make(chan struct{})}
	if c.reading == nil {
		c.reading = map[credentialKey]*credentialRead{}
	}
	c.reading[key] = flight
	c.mu.Unlock()

	flight.active, flight.err = read(ctx)
	c.mu.Lock()
	delete(c.reading, key)
	if flight.err == nil {
		if c.entries == nil || len(c.entries) >= credentialCacheMax {
			c.entries = map[credentialKey]credentialEntry{}
		}
		c.entries[key] = credentialEntry{active: flight.active, expires: now.Add(LoginFresh)}
	}
	c.mu.Unlock()
	close(flight.done)
	return flight.active, flight.err
}
