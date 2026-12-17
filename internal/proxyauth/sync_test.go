package proxyauth_test

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/proxyauth"
	"github.com/Silo-Server/silo-server/internal/proxyauth/proxyauthtest"
)

// liveLogins answers LiveSessions from the logins it holds, as the SQL does:
// a session is live when its id and account match a held row. calls records
// each call's ids.
type liveLogins struct {
	live  map[nodecontrol.ProxyLogin]bool
	err   error
	calls [][]string
}

func (l *liveLogins) LiveSessions(_ context.Context, ids []string, users []int) (map[string]bool, error) {
	l.calls = append(l.calls, slices.Clone(ids))
	if l.err != nil {
		return nil, l.err
	}
	answer := map[string]bool{}
	for i, id := range ids {
		if l.live[nodecontrol.ProxyLogin{UserID: users[i], LoginSessionID: id}] {
			answer[id] = true
		}
	}
	return answer, nil
}

func denyStore(t *testing.T, denied ...string) (*playback.StreamDeny, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1})
	t.Cleanup(func() { _ = rdb.Close() })
	for _, id := range denied {
		if err := mr.Set(playback.StreamDenyKey(id), "1"); err != nil {
			t.Fatal(err)
		}
	}
	return playback.NewStreamDeny(rdb), mr
}

func digestOf(t *testing.T, card playback.RecipeCard) string {
	t.Helper()
	digest, err := proxyauth.GrantDigest(&card)
	if err != nil {
		t.Fatal(err)
	}
	return digest
}

// The core answers a sync from its stores: the listed ids with a deny
// marker, the logins no longer signed in as the account listed, and the
// cached grants whose session's grant is gone, replanned (another digest)
// or bound to another proxy. What still stands is not named.
func TestSyncAnswersWhatNoLongerStands(t *testing.T) {
	deny, _ := denyStore(t, "ended-session", "ended-transport")
	grants := proxyauthtest.NewGrants("/media/movie.mkv")
	current := digestOf(t, grants.Cards[proxyauthtest.SessionAllowed])
	other := digestOf(t, grants.Cards[proxyauthtest.SessionOtherProxy])
	logins := &liveLogins{live: map[nodecontrol.ProxyLogin]bool{{UserID: 7, LoginSessionID: "login-a"}: true, {UserID: 9, LoginSessionID: "login-c"}: true}}
	sync := &proxyauth.Sync{Grants: grants, Logins: logins, Deny: deny}

	answer, err := sync.SyncProxy(t.Context(), proxyauthtest.ProxyID, nodecontrol.ProxySyncRequest{
		Sessions:   []string{"live-session", "ended-session", "ended-session"},
		Transports: []string{"live-transport", "ended-transport"},
		Logins: []nodecontrol.ProxyLogin{
			{UserID: 7, LoginSessionID: "login-a"},
			{UserID: 7, LoginSessionID: "login-revoked"},
			// The same session id under another account is not live.
			{UserID: 8, LoginSessionID: "login-c"},
			{UserID: 0, LoginSessionID: "login-b"},
		},
		Grants: []nodecontrol.ProxyGrantDigest{
			{SessionID: proxyauthtest.SessionAllowed, Digest: current},
			{SessionID: proxyauthtest.SessionAllowed, Digest: "before-the-replan"},
			{SessionID: proxyauthtest.SessionMissing, Digest: "gone"},
			{SessionID: proxyauthtest.SessionOtherProxy, Digest: other},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(answer.Denied)
	if !slices.Equal(answer.Denied, []string{"ended-session", "ended-transport"}) {
		t.Errorf("denied %v", answer.Denied)
	}
	wantLogins := []nodecontrol.ProxyLogin{{UserID: 0, LoginSessionID: "login-b"}, {UserID: 7, LoginSessionID: "login-revoked"}, {UserID: 8, LoginSessionID: "login-c"}}
	slices.SortFunc(answer.RevokedLogins, func(a, b nodecontrol.ProxyLogin) int { return a.UserID - b.UserID })
	if !slices.Equal(answer.RevokedLogins, wantLogins) {
		t.Errorf("revoked logins %v, want %v", answer.RevokedLogins, wantLogins)
	}
	if len(logins.calls) != 1 {
		t.Errorf("LiveSessions called %d times (%v), want 1", len(logins.calls), logins.calls)
	}
	wantStale := []nodecontrol.ProxyGrantDigest{
		{SessionID: proxyauthtest.SessionAllowed, Digest: "before-the-replan"},
		{SessionID: proxyauthtest.SessionMissing, Digest: "gone"},
		{SessionID: proxyauthtest.SessionOtherProxy, Digest: other},
	}
	if !slices.Equal(answer.StaleGrants, wantStale) {
		t.Errorf("stale grants %v, want %v", answer.StaleGrants, wantStale)
	}
}

// A store that cannot be read fails the whole sync, so the proxy keeps
// what it has instead of reading an outage as "nothing revoked" or as
// "everything revoked".
func TestSyncFailsWhenAStoreCannotBeRead(t *testing.T) {
	deny, mr := denyStore(t)
	grants := proxyauthtest.NewGrants("/media/movie.mkv")
	logins := &liveLogins{}
	sync := &proxyauth.Sync{Grants: grants, Logins: logins, Deny: deny}

	cases := map[string]struct {
		req   nodecontrol.ProxySyncRequest
		setup func()
	}{
		"deny markers": {req: nodecontrol.ProxySyncRequest{Sessions: []string{"s"}}, setup: mr.Close},
		"login sessions": {
			req:   nodecontrol.ProxySyncRequest{Logins: []nodecontrol.ProxyLogin{{UserID: 7, LoginSessionID: "l"}}},
			setup: func() { logins.err = errors.New("connection refused") },
		},
		"grant store": {req: nodecontrol.ProxySyncRequest{Grants: []nodecontrol.ProxyGrantDigest{{SessionID: proxyauthtest.SessionStoreDown, Digest: "d"}}}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if tc.setup != nil {
				tc.setup()
			}
			if answer, err := sync.SyncProxy(t.Context(), proxyauthtest.ProxyID, tc.req); err == nil {
				t.Fatalf("answer %+v, want an error", answer)
			}
		})
	}
	if _, err := (&proxyauth.Sync{}).SyncProxy(t.Context(), 1, nodecontrol.ProxySyncRequest{}); err == nil {
		t.Fatal("a sync without stores answered")
	}
}

// countingGrants counts the grant reads of a sync.
type countingGrants struct {
	proxyauth.GrantLookup
	reads atomic.Int32
}

func (g *countingGrants) Lookup(ctx context.Context, sessionID string) (*playback.RecipeCard, bool, error) {
	g.reads.Add(1)
	return g.GrantLookup.Lookup(ctx, sessionID)
}

// One sync reads a bounded amount from each store however its request is
// shaped. A login session id listed under many accounts, which would need
// one login query per account to tell them apart, is not asked about: each
// of its listings is answered revoked, the live one included, and the other
// logins still cost one query between them. Grants are read once per
// session, and a list over its bound fails the call.
func TestSyncReadsAreBoundedPerCall(t *testing.T) {
	deny, _ := denyStore(t)
	grants := &countingGrants{GrantLookup: proxyauthtest.NewGrants("/media/movie.mkv")}
	owner := nodecontrol.ProxyLogin{UserID: 7, LoginSessionID: "shared"}
	honest := nodecontrol.ProxyLogin{UserID: 7, LoginSessionID: "login-a"}
	logins := &liveLogins{live: map[nodecontrol.ProxyLogin]bool{owner: true, honest: true}}
	sync := &proxyauth.Sync{Grants: grants, Logins: logins, Deny: deny}

	req := nodecontrol.ProxySyncRequest{Logins: []nodecontrol.ProxyLogin{honest}}
	for user := 1; len(req.Logins) < nodecontrol.MaxProxySyncEntries; user++ {
		req.Logins = append(req.Logins, nodecontrol.ProxyLogin{UserID: user, LoginSessionID: "shared"})
	}
	for len(req.Grants) < nodecontrol.MaxProxySyncEntries {
		req.Grants = append(req.Grants, nodecontrol.ProxyGrantDigest{SessionID: proxyauthtest.SessionAllowed, Digest: strconv.Itoa(len(req.Grants))})
	}
	answer, err := sync.SyncProxy(t.Context(), proxyauthtest.ProxyID, req)
	if err != nil {
		t.Fatal(err)
	}
	if len(logins.calls) != 1 || len(logins.calls[0]) != 1 {
		t.Fatalf("LiveSessions was called %d times, want once and for the one login listed under a single account", len(logins.calls))
	}
	if len(answer.RevokedLogins) != nodecontrol.MaxProxySyncEntries-1 || slices.Contains(answer.RevokedLogins, honest) || !slices.Contains(answer.RevokedLogins, owner) {
		t.Fatalf("%d logins revoked (the honest one: %v, the shared id's owner: %v), want every listing of the shared id and no other",
			len(answer.RevokedLogins), slices.Contains(answer.RevokedLogins, honest), slices.Contains(answer.RevokedLogins, owner))
	}
	if reads := grants.reads.Load(); reads != 1 {
		t.Fatalf("%d grant reads for %d digests of one session, want 1", reads, len(req.Grants))
	}

	// The call fails closed past a bound, without a read.
	logins.calls = nil
	req.Logins = append(req.Logins, nodecontrol.ProxyLogin{UserID: 7, LoginSessionID: "one-more"})
	if answer, err := sync.SyncProxy(t.Context(), proxyauthtest.ProxyID, req); err == nil || len(logins.calls) != 0 {
		t.Fatalf("a list over its bound answered %+v after %d login queries, want an error and none", answer, len(logins.calls))
	}
}
