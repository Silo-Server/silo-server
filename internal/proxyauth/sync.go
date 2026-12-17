package proxyauth

import (
	"context"
	"errors"
	"fmt"

	"golang.org/x/sync/errgroup"

	"github.com/Silo-Server/silo-server/internal/nodecontrol"
)

// LiveLogins reports which login sessions are still signed in: ids[i] is a
// session of account userIDs[i], and the answer is keyed by session id.
// *auth.SessionRepository implements it.
type LiveLogins interface {
	LiveSessions(ctx context.Context, ids []string, userIDs []int) (map[string]bool, error)
}

// DenyBatch reads the deny markers of many playback session or transport
// ids, uncached, and keeps the read failure: an error is never "not
// denied". *playback.StreamDeny implements it.
type DenyBatch interface {
	LookupMany(ctx context.Context, ids []string) ([]string, error)
}

// syncGrantReaders bounds the grant store reads one sync runs at once.
const syncGrantReaders = 16

// Sync is the core's authority of POST self/proxy/sync
// (nodecontrol.ProxySyncAuthority): a stateless reconcile of what a key-only
// proxy serves under. The proxy lists the playback session and transport
// ids of its open responses and recently admitted tokens, the logins behind
// its header-authenticated responses and cached grants, and each cached
// grant's digest; Sync answers which of those no longer stand. It reads
// only, keeps nothing between calls, and any API server answers it.
//
// Every part is read from its store with the failure kept: a store that
// cannot be read fails the whole call (503), so the proxy keeps what it has
// rather than act on an answer that invents or misses revocations.
type Sync struct {
	// Grants is the proxy grant store the authorize route reads.
	Grants GrantLookup
	// Logins answers which login sessions are signed in.
	Logins LiveLogins
	// Deny reads the deny markers.
	Deny DenyBatch
}

var _ nodecontrol.ProxySyncAuthority = (*Sync)(nil)

// SyncProxy implements nodecontrol.ProxySyncAuthority.
func (s *Sync) SyncProxy(ctx context.Context, proxyID int, req nodecontrol.ProxySyncRequest) (*nodecontrol.ProxySyncResponse, error) {
	if s.Grants == nil || s.Logins == nil || s.Deny == nil {
		return nil, errors.New("proxy sync: a store is not configured")
	}
	var answer nodecontrol.ProxySyncResponse
	group, groupCtx := errgroup.WithContext(ctx)
	group.Go(func() error {
		denied, err := s.denied(groupCtx, req.Sessions, req.Transports)
		answer.Denied = denied
		return err
	})
	group.Go(func() error {
		revoked, err := s.revokedLogins(groupCtx, req.Logins)
		answer.RevokedLogins = revoked
		return err
	})
	group.Go(func() error {
		stale, err := s.staleGrants(groupCtx, proxyID, req.Grants)
		answer.StaleGrants = stale
		return err
	})
	if err := group.Wait(); err != nil {
		return nil, err
	}
	return &answer, nil
}

// denied is the listed session and transport ids that carry a deny marker.
// Both lists are ids a marker can name, so they are read alike.
func (s *Sync) denied(ctx context.Context, sessions, transports []string) ([]string, error) {
	ids := make([]string, 0, len(sessions)+len(transports))
	seen := make(map[string]struct{}, cap(ids))
	for _, list := range [...][]string{sessions, transports} {
		for _, id := range list {
			if _, dup := seen[id]; id == "" || dup {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	denied, err := s.Deny.LookupMany(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("proxy sync: read deny markers: %w", err)
	}
	return denied, nil
}

// revokedLogins is the listed logins that are no longer signed in as the
// account they are listed with. LiveSessions answers by session id alone,
// so a session id the proxy lists under two accounts is asked about once
// per account, in separate calls: a proxy cannot keep one account's
// session alive by also listing it under the account that owns it. A login
// with no account or no id is revoked as listed.
func (s *Sync) revokedLogins(ctx context.Context, logins []nodecontrol.ProxyLogin) ([]nodecontrol.ProxyLogin, error) {
	var revoked []nodecontrol.ProxyLogin
	// rounds[k] holds the k-th distinct account each session id is listed
	// with; an honest proxy needs one round.
	var rounds [][]nodecontrol.ProxyLogin
	listed := make(map[nodecontrol.ProxyLogin]struct{}, len(logins))
	accounts := make(map[string]int, len(logins))
	for _, login := range logins {
		if _, dup := listed[login]; dup {
			continue
		}
		listed[login] = struct{}{}
		if login.UserID <= 0 || login.LoginSessionID == "" {
			revoked = append(revoked, login)
			continue
		}
		round := accounts[login.LoginSessionID]
		accounts[login.LoginSessionID] = round + 1
		if round == len(rounds) {
			rounds = append(rounds, nil)
		}
		rounds[round] = append(rounds[round], login)
	}
	for _, round := range rounds {
		ids := make([]string, len(round))
		users := make([]int, len(round))
		for i, login := range round {
			ids[i], users[i] = login.LoginSessionID, login.UserID
		}
		live, err := s.Logins.LiveSessions(ctx, ids, users)
		if err != nil {
			return nil, fmt.Errorf("proxy sync: check login sessions: %w", err)
		}
		for _, login := range round {
			if !live[login.LoginSessionID] {
				revoked = append(revoked, login)
			}
		}
	}
	return revoked, nil
}

// staleGrants is the listed grants the core no longer stands behind: the
// session's grant is gone, is no longer bound to the calling proxy, or has
// another digest (GrantDigest) because the session was replanned. A stale
// grant is not a revoked session: the proxy drops that cached entry only,
// and its next request asks for the current grant.
func (s *Sync) staleGrants(ctx context.Context, proxyID int, grants []nodecontrol.ProxyGrantDigest) ([]nodecontrol.ProxyGrantDigest, error) {
	if len(grants) == 0 {
		return nil, nil
	}
	// One read per session, however many digests the proxy lists for it.
	bySession := make(map[string][]string, len(grants))
	listed := make(map[nodecontrol.ProxyGrantDigest]struct{}, len(grants))
	var order []string
	for _, grant := range grants {
		if _, dup := listed[grant]; dup {
			continue
		}
		listed[grant] = struct{}{}
		if _, seen := bySession[grant.SessionID]; !seen {
			order = append(order, grant.SessionID)
		}
		bySession[grant.SessionID] = append(bySession[grant.SessionID], grant.Digest)
	}
	current := make([]string, len(order)) // "" = no grant this proxy may serve
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(syncGrantReaders)
	for i, sessionID := range order {
		group.Go(func() error {
			// Each read writes its own element only.
			digest, err := s.currentDigest(groupCtx, proxyID, sessionID)
			current[i] = digest
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	var stale []nodecontrol.ProxyGrantDigest
	for i, sessionID := range order {
		for _, digest := range bySession[sessionID] {
			if digest == "" || digest != current[i] {
				stale = append(stale, nodecontrol.ProxyGrantDigest{SessionID: sessionID, Digest: digest})
			}
		}
	}
	return stale, nil
}

// currentDigest is the digest of the grant proxy proxyID may serve for
// sessionID now, or "" when there is none.
func (s *Sync) currentDigest(ctx context.Context, proxyID int, sessionID string) (string, error) {
	if sessionID == "" {
		return "", nil
	}
	card, found, err := s.Grants.Lookup(ctx, sessionID)
	if err != nil {
		return "", fmt.Errorf("proxy sync: read grant: %w", err)
	}
	if !found || card == nil || BoundToProxy(card, proxyID) != nil {
		return "", nil
	}
	return GrantDigest(card)
}
