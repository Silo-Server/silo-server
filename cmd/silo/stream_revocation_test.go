package main

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// revocationTestNode is one process's share of the revocation wiring: its own
// Redis client and event bus on the Redis all the nodes share.
type revocationTestNode struct {
	bus     cache.EventBus
	deny    *playback.StreamDeny
	streams *playback.OpenStreams
}

func newRevocationTestNode(t *testing.T, redisAddr string, writer bool) revocationTestNode {
	t.Helper()
	client := redis.NewClient(&redis.Options{Addr: redisAddr})
	t.Cleanup(func() { _ = client.Close() })
	bus := cache.NewEventBus(config.RedisConfig{URL: "redis://" + redisAddr})
	t.Cleanup(func() { _ = bus.Close() })
	deny, streams := newStreamRevocation(t.Context(), client, bus, writer)
	return revocationTestNode{bus: bus, deny: deny, streams: streams}
}

// waitRevoked fails the test unless cut closes within ten seconds.
func waitRevoked(t *testing.T, cut <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-cut:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s was still open 10s later", what)
	}
}

// waitFed fails the test unless the node's store trusts the deny notices
// within ten seconds.
func waitFed(t *testing.T, node revocationTestNode, what string) {
	t.Helper()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	deadline := time.After(10 * time.Second)
	for !node.deny.Fed() {
		select {
		case <-tick.C:
		case <-deadline:
			t.Fatalf("%s was not fed 10s after it started", what)
		}
	}
}

// The wiring is what carries a revocation between processes: a deny one
// server writes reaches the responses another is writing over the event
// bus's revocation channel, and the announcement that a login session ended
// makes another server check its open responses' login sessions again. It is
// also what makes a store fed: its heartbeat comes back over the bus, and
// the API server's heartbeat names it as the writer.
//
// The test waits for the stores' first heartbeat, half a second after they
// start.
func TestStreamRevocationReachesAnotherNodeOverTheEventBus(t *testing.T) {
	redisAddr := miniredis.RunT(t).Addr()
	api := newRevocationTestNode(t, redisAddr, true)
	proxy := newRevocationTestNode(t, redisAddr, false)
	waitFed(t, api, "the API server's store")
	waitFed(t, proxy, "the proxy's store")

	denied, release := proxy.streams.Watch(playback.OpenStream{SessionID: "play-denied"})
	defer release()
	api.deny.Deny(t.Context(), "play-denied")
	waitRevoked(t, denied, "a response of a session another server denied")

	recheck := recheckLoginStreams(t.Context(), proxy.streams, func(_ context.Context, loginSessionID string, _ int) (bool, error) {
		return loginSessionID != "login-ended", nil
	})
	if err := followLoginSessionEvents(t.Context(), proxy.bus, recheck, cache.EventUserSessionsRevoked, cache.EventLoginSessionsEnded); err != nil {
		t.Fatal(err)
	}
	signedOut, release := proxy.streams.Watch(playback.OpenStream{SessionID: "play-1", UserID: 7, LoginSessionID: "login-ended"})
	defer release()
	kept, release := proxy.streams.Watch(playback.OpenStream{SessionID: "play-2", UserID: 7, LoginSessionID: "login-kept"})
	defer release()
	loginSessionEnded(api.bus, func(int) {})(t.Context(), 7)
	waitRevoked(t, signedOut, "a response of a login session that signed out on another server")
	select {
	case <-kept:
		t.Fatal("a response of a login session that stays signed in was ended")
	default:
	}
}
