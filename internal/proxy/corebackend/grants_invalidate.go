package corebackend

import (
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/proxyauth"
)

// The invalidation side of Grants, for the proxy's revocation sync:
// what the cache holds (IDs, Logins), and dropping what the core no
// longer stands behind. Nothing drops the whole cache: when the core cannot
// be reached nothing is authorized or kept either, and every entry lapses on
// its own within GrantCacheFor.

// Invalidate applies a sync answer: the denied session and transport ids,
// and the revoked logins.
func (g *Grants) Invalidate(answer nodecontrol.ProxySyncResponse) {
	g.InvalidateSessions(answer.Denied...)
	for _, login := range answer.RevokedLogins {
		g.InvalidateLogin(login.UserID, login.LoginSessionID)
	}
}

// InvalidateSessions drops every grant that names one of ids as the
// playback session asked for, the grant's own session or its transport.
func (g *Grants) InvalidateSessions(ids ...string) {
	if len(ids) == 0 {
		return
	}
	set := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if id != "" {
			set[id] = struct{}{}
		}
	}
	g.dropWhere(func(entry *grantEntry) bool {
		for _, id := range [...]string{entry.key.session, entry.grant.Card.SessionID, proxyauth.TransportID(&entry.grant.Card)} {
			if _, ok := set[id]; ok && id != "" {
				return true
			}
		}
		return false
	})
}

// InvalidateLogin drops every grant authorized for the login session
// loginSessionID of user userID.
func (g *Grants) InvalidateLogin(userID int, loginSessionID string) {
	g.dropWhere(func(entry *grantEntry) bool {
		return entry.grant.UserID == userID && entry.grant.LoginSessionID == loginSessionID
	})
}

func (g *Grants) dropWhere(match func(*grantEntry) bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for entry := g.oldest; entry != nil; {
		next := entry.next
		if match(entry) {
			g.removeLocked(entry)
		}
		entry = next
	}
}

// Logins lists the login of every live cached grant, once each.
func (g *Grants) Logins() []nodecontrol.ProxyLogin {
	var out []nodecontrol.ProxyLogin
	seen := make(map[nodecontrol.ProxyLogin]struct{})
	g.each(func(entry *grantEntry) {
		login := nodecontrol.ProxyLogin{UserID: entry.grant.UserID, LoginSessionID: entry.grant.LoginSessionID}
		if _, ok := seen[login]; !ok {
			seen[login] = struct{}{}
			out = append(out, login)
		}
	})
	return out
}

// IDs lists the ids a deny marker can name for every live cached grant,
// once each: the playback session asked for and the grant's own session as
// sessions, and the grant's transport.
func (g *Grants) IDs() (sessions, transports []string) {
	seen := make(map[string]struct{})
	add := func(list *[]string, id string) {
		if _, ok := seen[id]; id != "" && !ok {
			seen[id] = struct{}{}
			*list = append(*list, id)
		}
	}
	g.each(func(entry *grantEntry) {
		add(&sessions, entry.key.session)
		add(&sessions, entry.grant.Card.SessionID)
		add(&transports, proxyauth.TransportID(&entry.grant.Card))
	})
	return sessions, transports
}

// Len is the number of grants held, expired ones not yet dropped included.
func (g *Grants) Len() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.entries)
}

// each calls fn for every live entry, dropping expired ones on the way.
func (g *Grants) each(fn func(*grantEntry)) {
	now := g.now()
	g.mu.Lock()
	defer g.mu.Unlock()
	for entry := g.oldest; entry != nil; {
		next := entry.next
		if now.Before(entry.deadline) {
			fn(entry)
		} else {
			g.removeLocked(entry)
		}
		entry = next
	}
}
