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

// Sync is the core's authority of POST self/proxy/sync
// (nodecontrol.ProxySyncAuthority): a stateless reconcile of what a key-only
// proxy serves under. The proxy lists the playback session and transport
// ids of its open responses, cached grants and recently served tokens, and
// the logins behind its header-authenticated responses and cached grants;
// Sync answers which of those no longer stand. It reads only, keeps nothing
// between calls, and any API server answers it.
//
// Every part is read from its store with the failure kept: a store that
// cannot be read fails the whole call (503), so the proxy keeps what it has
// rather than act on an answer that invents or misses revocations.
//
// One call reads a bounded amount, whatever a proxy lists: the deny markers
// of at most 4,000 ids in batched reads and the login sessions in one query.
type Sync struct {
	// Logins answers which login sessions are signed in.
	Logins LiveLogins
	// Deny reads the deny markers.
	Deny DenyBatch
}

var _ nodecontrol.ProxySyncAuthority = (*Sync)(nil)

// SyncProxy implements nodecontrol.ProxySyncAuthority.
func (s *Sync) SyncProxy(ctx context.Context, _ int, req nodecontrol.ProxySyncRequest) (*nodecontrol.ProxySyncResponse, error) {
	if s.Logins == nil || s.Deny == nil {
		return nil, errors.New("proxy sync: a store is not configured")
	}
	// The route refuses a longer list (413) before it calls; the bound is
	// held here as well, because it is what bounds the reads below.
	if len(req.Sessions) > nodecontrol.MaxProxySyncEntries || len(req.Transports) > nodecontrol.MaxProxySyncEntries ||
		len(req.Logins) > nodecontrol.MaxProxySyncEntries {
		return nil, errors.New("proxy sync: a list is over its bound")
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
// account they are listed with, read in one LiveSessions call however the
// request is shaped. A login with no account or no id is revoked as listed.
//
// A login session belongs to one account, and a proxy learns both from the
// core's own authorize answers, so a session id listed under more than one
// account is not something a proxy that works can send. LiveSessions
// answers by session id alone, so such an id could only be told apart per
// account with one call per account, 2,000 calls for one request. It is
// not asked about at all: every listing of it is answered revoked, which
// costs the proxy that sent it its own responses and nobody else anything.
func (s *Sync) revokedLogins(ctx context.Context, logins []nodecontrol.ProxyLogin) ([]nodecontrol.ProxyLogin, error) {
	var revoked []nodecontrol.ProxyLogin
	listed := make(map[nodecontrol.ProxyLogin]struct{}, len(logins))
	// accounts is how many accounts each session id is listed under.
	accounts := make(map[string]int, len(logins))
	var asked []nodecontrol.ProxyLogin
	for _, login := range logins {
		if _, dup := listed[login]; dup {
			continue
		}
		listed[login] = struct{}{}
		if login.UserID <= 0 || login.LoginSessionID == "" {
			revoked = append(revoked, login)
			continue
		}
		accounts[login.LoginSessionID]++
		asked = append(asked, login)
	}
	ids := make([]string, 0, len(asked))
	users := make([]int, 0, len(asked))
	for _, login := range asked {
		if accounts[login.LoginSessionID] > 1 {
			revoked = append(revoked, login)
			continue
		}
		ids, users = append(ids, login.LoginSessionID), append(users, login.UserID)
	}
	if len(ids) == 0 {
		return revoked, nil
	}
	live, err := s.Logins.LiveSessions(ctx, ids, users)
	if err != nil {
		return nil, fmt.Errorf("proxy sync: check login sessions: %w", err)
	}
	for i, id := range ids {
		if !live[id] {
			revoked = append(revoked, nodecontrol.ProxyLogin{UserID: users[i], LoginSessionID: id})
		}
	}
	return revoked, nil
}
