package main

import (
	"context"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alicebob/miniredis/v2"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// revocationTestNode is one API server's share of the revocation wiring: its
// own Redis client and event bus on the Redis all the servers share.
type revocationTestNode struct {
	bus     cache.EventBus
	deny    *playback.StreamDeny
	streams *playback.OpenStreams
}

func newRevocationTestNode(t *testing.T, redisAddr string) revocationTestNode {
	t.Helper()
	cfg := config.RedisConfig{URL: "redis://" + redisAddr}
	bus := cache.NewEventBus(cfg)
	t.Cleanup(func() { _ = bus.Close() })
	deny, streams, closeRedis := newStreamRevocation(t.Context(), cfg)
	t.Cleanup(closeRedis)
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

// The wiring is what carries a revocation between API servers: a deny one
// server writes reaches the responses another is writing at that server's
// next recheck of the markers, and the announcement that a login session
// ended makes another server check its open responses' login sessions again.
func TestStreamRevocationReachesAnotherServer(t *testing.T) {
	redisAddr := miniredis.RunT(t).Addr()
	api := newRevocationTestNode(t, redisAddr)
	other := newRevocationTestNode(t, redisAddr)

	denied, release := other.streams.Watch(playback.OpenStream{SessionID: "play-denied"})
	defer release()
	api.deny.Deny(t.Context(), "play-denied")
	waitRevoked(t, denied, "a response of a session another server denied")

	recheck := recheckLoginStreams(t.Context(), other.streams, func(_ context.Context, loginSessionID string, _ int) (bool, error) {
		return loginSessionID != "login-ended", nil
	})
	if err := followLoginSessionEvents(t.Context(), other.bus, recheck, cache.EventUserSessionsRevoked, cache.EventLoginSessionsEnded); err != nil {
		t.Fatal(err)
	}
	signedOut, release := other.streams.Watch(playback.OpenStream{SessionID: "play-1", UserID: 7, LoginSessionID: "login-ended"})
	defer release()
	kept, release := other.streams.Watch(playback.OpenStream{SessionID: "play-2", UserID: 7, LoginSessionID: "login-kept"})
	defer release()
	loginSessionEnded(api.bus, func(int) {})(t.Context(), 7)
	waitRevoked(t, signedOut, "a response of a login session that signed out on another server")
	select {
	case <-kept:
		t.Fatal("a response of a login session that stays signed in was ended")
	default:
	}
}

// A Redis that keeps its connections open and stops answering delays a read of
// the deny markers by the read's own limit, not by the URL's read timeout. It
// goes through Lookup, which waits on the socket; Denied stops waiting sooner.
func TestStreamRevocationLookupEndsBeforeTheSocketTimeout(t *testing.T) {
	deny, _, closeRedis := newStreamRevocation(t.Context(), config.RedisConfig{URL: "redis://" + silentRedisAddr(t) + "/0?read_timeout=1m"})
	t.Cleanup(closeRedis)

	done := make(chan error, 1)
	go func() {
		_, err := deny.Lookup(t.Context(), "play-1")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a lookup Redis never answered reported an answer")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a lookup past its time limit still waits on the socket")
	}
}

// A stop returns before a stalled Redis takes its marker. A server that shuts
// down then still delivers it, or the other servers would keep serving.
func TestStreamRevocationShutdownDeliversAPendingMarker(t *testing.T) {
	mr := miniredis.RunT(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	answer := make(chan struct{})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				<-answer
				up, err := net.Dial("tcp", mr.Addr())
				if err != nil {
					return
				}
				defer func() { _ = up.Close() }()
				go func() { _, _ = io.Copy(conn, up) }()
				_, _ = io.Copy(up, conn)
			}()
		}
	}()

	deny, _, closeRedis := newStreamRevocation(t.Context(), config.RedisConfig{URL: "redis://" + ln.Addr().String()})
	deny.Deny(t.Context(), "play-1")
	if mr.Exists(playback.StreamDenyKey("play-1")) {
		t.Fatal("the marker landed before Redis answered; the test would prove nothing")
	}
	time.AfterFunc(500*time.Millisecond, func() { close(answer) })
	closeRedis()
	if !mr.Exists(playback.StreamDenyKey("play-1")) {
		t.Fatal("shutdown dropped the marker of a stop that had already returned")
	}
}

// An announcement that never arrives, or a login session that only expires,
// leaves nothing to end the response it is being sent. The loop asks about
// every login behind an open response each round, in one question, and asks
// nothing while there is none.
func TestKeepLoginStreamsCheckedEndsAResponseWithoutAnAnnouncement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		streams := playback.NewOpenStreams()
		var asked atomic.Int32
		var expired atomic.Bool
		keepLoginStreamsChecked(ctx, streams, func(_ context.Context, loginSessionIDs []string, _ []int) (map[string]bool, error) {
			asked.Add(1)
			signedIn := make(map[string]bool, len(loginSessionIDs))
			for _, id := range loginSessionIDs {
				signedIn[id] = !expired.Load()
			}
			return signedIn, nil
		})

		time.Sleep(loginStreamRecheckEvery) //nolint:forbidigo // synctest's fake clock: one round of the loop
		synctest.Wait()
		if asked.Load() != 0 {
			t.Fatalf("asked %d times with no login behind an open response", asked.Load())
		}

		open, release := streams.Watch(playback.OpenStream{SessionID: "play-1", UserID: 7, LoginSessionID: "login-1"})
		defer release()
		time.Sleep(loginStreamRecheckEvery) //nolint:forbidigo // synctest's fake clock: one round of the loop
		synctest.Wait()
		select {
		case <-open:
			t.Fatal("a response of a login session that is signed in was ended")
		default:
		}

		expired.Store(true)
		time.Sleep(loginStreamRecheckEvery) //nolint:forbidigo // synctest's fake clock: one round of the loop
		synctest.Wait()
		select {
		case <-open:
		default:
			t.Fatal("a response of an expired login session was still open a round later")
		}
		if asked.Load() != 2 {
			t.Fatalf("asked %d times over two rounds with a login to check, want one question a round", asked.Load())
		}
	})
}
