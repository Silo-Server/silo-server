package proxyauth_test

import (
	"context"
	"errors"
	"slices"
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

// The core answers a sync from its stores: the listed ids with a deny
// marker, and the logins no longer signed in as the account listed. What
// still stands is not named.
func TestSyncAnswersWhatNoLongerStands(t *testing.T) {
	deny, _ := denyStore(t, "ended-session", "ended-transport")
	logins := &liveLogins{live: map[nodecontrol.ProxyLogin]bool{{UserID: 7, LoginSessionID: "login-a"}: true, {UserID: 9, LoginSessionID: "login-c"}: true}}
	sync := &proxyauth.Sync{Logins: logins, Deny: deny}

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
}

// A store that cannot be read fails the whole sync, so the proxy keeps
// what it has instead of reading an outage as "nothing revoked" or as
// "everything revoked".
func TestSyncFailsWhenAStoreCannotBeRead(t *testing.T) {
	deny, mr := denyStore(t)
	logins := &liveLogins{}
	sync := &proxyauth.Sync{Logins: logins, Deny: deny}

	cases := map[string]struct {
		req   nodecontrol.ProxySyncRequest
		setup func()
	}{
		"deny markers": {req: nodecontrol.ProxySyncRequest{Sessions: []string{"s"}}, setup: mr.Close},
		"login sessions": {
			req:   nodecontrol.ProxySyncRequest{Logins: []nodecontrol.ProxyLogin{{UserID: 7, LoginSessionID: "l"}}},
			setup: func() { logins.err = errors.New("connection refused") },
		},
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
