package playback

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

type registrationTestConn struct{}

func (registrationTestConn) WriteJSON(any) error { return nil }

// relayTestBus is an in-process stand-in for the event bus: every published
// payload reaches every subscriber on its own goroutine, like a Redis reader.
type relayTestBus struct {
	mu        sync.Mutex
	handlers  []func(string)
	published atomic.Int64
	down      atomic.Bool
}

func (b *relayTestBus) publish(_ context.Context, payload string) error {
	if b.down.Load() {
		return errors.New("bus down")
	}
	b.published.Add(1)
	b.mu.Lock()
	handlers := append([]func(string){}, b.handlers...)
	b.mu.Unlock()
	for _, handler := range handlers {
		go handler(payload)
	}
	return nil
}

func (b *relayTestBus) subscribe(_ context.Context, handler func(string)) error {
	b.mu.Lock()
	b.handlers = append(b.handlers, handler)
	b.mu.Unlock()
	return nil
}

// relayTestOwners is the ownership store in memory, with the Redis scripts'
// semantics.
type relayTestOwners struct {
	mu     sync.Mutex
	owners map[string]relayTestClaim
}

type relayTestClaim struct {
	owner       string
	connectedAt time.Time
	ready       bool
}

func newRelayTestOwners() *relayTestOwners {
	return &relayTestOwners{owners: map[string]relayTestClaim{}}
}

func (o *relayTestOwners) Claim(_ context.Context, sessionID, owner string, connectedAt time.Time, ready bool) (bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if current, ok := o.owners[sessionID]; ok && current.owner != owner &&
		(current.connectedAt.After(connectedAt) || (current.connectedAt.Equal(connectedAt) && current.owner > owner)) {
		return false, nil
	}
	changed := o.owners[sessionID].ready != ready
	o.owners[sessionID] = relayTestClaim{owner: owner, connectedAt: connectedAt, ready: ready}
	return changed, nil
}

func (o *relayTestOwners) Release(_ context.Context, sessionID, owner string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.owners[sessionID].owner == owner {
		delete(o.owners, sessionID)
	}
	return nil
}

func (o *relayTestOwners) Owner(_ context.Context, sessionID string) (string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.owners[sessionID].owner, nil
}

func (o *relayTestOwners) Ready(_ context.Context, sessionIDs []string) (map[string]bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	ready := map[string]bool{}
	for _, id := range sessionIDs {
		if claim, ok := o.owners[id]; ok {
			ready[id] = claim.ready
		}
	}
	return ready, nil
}

func (o *relayTestOwners) get(sessionID string) string {
	owner, _ := o.Owner(context.Background(), sessionID)
	return owner
}

type relayTestReplica struct {
	hub   *RealtimeHub
	relay *ControlRelay
	calls atomic.Int64
}

func startRelayTestReplica(t *testing.T, bus *relayTestBus, owners ControlRelayOwners) *relayTestReplica {
	t.Helper()
	replica := &relayTestReplica{hub: NewRealtimeHub()}
	replica.relay = NewControlRelayWithOwners(replica.hub, owners)
	replica.relay.replyTimeout = 2 * time.Second
	replica.relay.Handle(func(_ context.Context, sessionID, op string, body json.RawMessage) json.RawMessage {
		replica.calls.Add(1)
		reply, _ := json.Marshal(map[string]string{"session": sessionID, "op": op, "echo": string(body), "by": replica.relay.id})
		return reply
	})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := replica.relay.Start(ctx, bus.publish, bus.subscribe); err != nil {
		t.Fatalf("Start: %v", err)
	}
	return replica
}

func waitForRelayOwner(t *testing.T, owners *relayTestOwners, sessionID, want string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for owners.get(sessionID) != want {
		if time.Now().After(deadline) {
			t.Fatalf("owner of %s = %q, want %q", sessionID, owners.get(sessionID), want)
		}
		//nolint:forbidigo // Polls observable state: the relay claims lanes on its own goroutine.
		time.Sleep(5 * time.Millisecond)
	}
}

func TestControlRelayForwardsToTheLaneOwner(t *testing.T) {
	bus, owners := &relayTestBus{}, newRelayTestOwners()
	a := startRelayTestReplica(t, bus, owners)
	b := startRelayTestReplica(t, bus, owners)

	reg := a.hub.Register("s1", registrationTestConn{})
	t.Cleanup(func() { a.hub.Unregister(reg) })
	waitForRelayOwner(t, owners, "s1", a.relay.id)

	reply, outcome := b.relay.Forward(context.Background(), "s1", "pause", map[string]int{"sequence": 7})
	if outcome != ControlRelayHandled {
		t.Fatalf("Forward from the replica without the lane = %v, want handled", outcome)
	}
	var decoded map[string]string
	if err := json.Unmarshal(reply, &decoded); err != nil {
		t.Fatalf("reply: %v", err)
	}
	if decoded["by"] != a.relay.id || decoded["op"] != "pause" || decoded["session"] != "s1" || decoded["echo"] != `{"sequence":7}` {
		t.Fatalf("reply = %v", decoded)
	}
	if a.calls.Load() != 1 || b.calls.Load() != 0 {
		t.Fatalf("handler calls: owner %d, caller %d", a.calls.Load(), b.calls.Load())
	}

	// The owner itself serves locally without touching the bus.
	before := bus.published.Load()
	if _, outcome := a.relay.Forward(context.Background(), "s1", "pause", nil); outcome != ControlRelayServeLocally {
		t.Fatalf("the lane owner's own request = %v, want served locally", outcome)
	}
	if bus.published.Load() != before {
		t.Fatal("the lane owner published a request")
	}
}

func TestControlRelayServesLocallyWithoutAReachableOwner(t *testing.T) {
	bus, owners := &relayTestBus{}, newRelayTestOwners()
	a := startRelayTestReplica(t, bus, owners)
	b := startRelayTestReplica(t, bus, owners)

	// No replica claims the session.
	if _, outcome := b.relay.Forward(context.Background(), "unknown", "pause", nil); outcome != ControlRelayServeLocally {
		t.Fatalf("a session nobody claims = %v, want served locally", outcome)
	}

	// A claim that outlived its lane is refused by its holder at once.
	_, _ = owners.Claim(context.Background(), "stale", a.relay.id, time.Now(), false)
	started := time.Now()
	if _, outcome := b.relay.Forward(context.Background(), "stale", "pause", nil); outcome != ControlRelayServeLocally {
		t.Fatalf("a claim without a lane = %v, want served locally", outcome)
	}
	if elapsed := time.Since(started); elapsed >= b.relay.replyTimeout {
		t.Fatalf("stale claim waited %s, the full reply timeout", elapsed)
	}
	if a.calls.Load() != 0 {
		t.Fatal("a replica without the lane executed the request")
	}

	// A failed publish may still have reached the owner, so it is not served
	// here as if the request never left this replica.
	reg := a.hub.Register("live", registrationTestConn{})
	t.Cleanup(func() { a.hub.Unregister(reg) })
	waitForRelayOwner(t, owners, "live", a.relay.id)
	bus.down.Store(true)
	if _, outcome := b.relay.Forward(context.Background(), "live", "pause", nil); outcome != ControlRelayNoReply {
		t.Fatalf("a failed publish = %v, want no reply", outcome)
	}
}

// TestControlRelayReportsNoReplyOnceRequestWasPublished: an owner that does
// not answer may still run the request, so the caller is not told to serve
// it locally.
func TestControlRelayReportsNoReplyOnceRequestWasPublished(t *testing.T) {
	bus, owners := &relayTestBus{}, newRelayTestOwners()
	b := startRelayTestReplica(t, bus, owners)
	b.relay.replyTimeout = 50 * time.Millisecond
	_, _ = owners.Claim(context.Background(), "orphan", "dead-replica", time.Now(), false)
	if _, outcome := b.relay.Forward(context.Background(), "orphan", "pause", nil); outcome != ControlRelayNoReply {
		t.Fatalf("an owner that never answered = %v, want no reply", outcome)
	}
}

func TestControlRelayRetriesAChangedOwnerAfterDecline(t *testing.T) {
	for _, movesAgain := range []bool{false, true} {
		t.Run(fmt.Sprintf("moves_again=%t", movesAgain), func(t *testing.T) {
			bus, owners := &relayTestBus{}, newRelayTestOwners()
			a := startRelayTestReplica(t, bus, owners)
			b := startRelayTestReplica(t, bus, owners)
			a.hub.Register("s1", registrationTestConn{})
			waitForRelayOwner(t, owners, "s1", a.relay.id)

			caller := NewControlRelayWithOwners(NewRealtimeHub(), owners)
			var requests int
			publish := func(ctx context.Context, payload string) error {
				requests++
				// Move the lane after the caller's lookup, before the old
				// owner's receive. Both replicas retain their old sockets.
				if requests == 1 {
					b.hub.Register("s1", registrationTestConn{})
					waitForRelayOwner(t, owners, "s1", b.relay.id)
				} else if movesAgain {
					a.hub.Register("s1", registrationTestConn{})
					waitForRelayOwner(t, owners, "s1", a.relay.id)
				}
				return bus.publish(ctx, payload)
			}
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			if err := caller.Start(ctx, publish, bus.subscribe); err != nil {
				t.Fatal(err)
			}
			_, outcome := caller.Forward(ctx, "s1", "pause", map[string]int{"sequence": 7})
			wantOutcome, wantCalls := ControlRelayHandled, int64(1)
			if movesAgain {
				wantOutcome, wantCalls = ControlRelayServeLocally, 0
			}
			if outcome != wantOutcome || b.calls.Load() != wantCalls || a.calls.Load() != 0 || requests != 2 {
				t.Fatalf("outcome=%v, new owner calls=%d, old owner calls=%d, requests=%d; want %v, %d, 0, 2",
					outcome, b.calls.Load(), a.calls.Load(), requests, wantOutcome, wantCalls)
			}
		})
	}
}

func TestControlRelayLaneOwnershipFollowsTheNewestConnection(t *testing.T) {
	bus, owners := &relayTestBus{}, newRelayTestOwners()
	a := startRelayTestReplica(t, bus, owners)
	b := startRelayTestReplica(t, bus, owners)

	regA := a.hub.Register("s1", registrationTestConn{})
	waitForRelayOwner(t, owners, "s1", a.relay.id)

	// The player reconnects to B before A notices its old socket died.
	regB := b.hub.Register("s1", registrationTestConn{})
	waitForRelayOwner(t, owners, "s1", b.relay.id)

	// A request addressed before the takeover can arrive while A's old
	// socket is still open. It must not execute on that obsolete lane.
	a.relay.serve(controlRelayMessage{
		Kind: controlRelayKindRequest, RequestID: "before-takeover",
		From: b.relay.id, To: a.relay.id, SessionID: "s1", Op: "pause",
	})
	if a.calls.Load() != 0 {
		t.Fatal("a delayed request executed on the previous lane owner")
	}

	// A's refresh, or its open notification arriving late, must not take
	// the session back, and A closing its stale lane must not delete B's
	// claim.
	a.relay.refresh(context.Background())
	if got := owners.get("s1"); got != b.relay.id {
		t.Fatalf("refresh stole the claim: owner %q", got)
	}
	a.relay.applyLaneEvent(context.Background(), "s1")
	if got := owners.get("s1"); got != b.relay.id {
		t.Fatalf("a delayed open notification stole the claim: owner %q", got)
	}

	// While A still holds its old lane, a request on A goes to B, which holds
	// the player's current connection.
	if _, outcome := a.relay.Forward(context.Background(), "s1", "pause", nil); outcome != ControlRelayHandled || b.calls.Load() != 1 || a.calls.Load() != 0 {
		t.Fatalf("request on the stale lane's replica = %v (owner calls %d, stale calls %d), want relayed to the newest lane", outcome, b.calls.Load(), a.calls.Load())
	}
	a.hub.Unregister(regA)
	a.relay.applyLaneEvent(context.Background(), "s1")
	if got := owners.get("s1"); got != b.relay.id {
		t.Fatalf("stale close released the new claim: owner %q", got)
	}

	// B's lane closing releases the claim.
	b.hub.Unregister(regB)
	waitForRelayOwner(t, owners, "s1", "")
}

// A connection that takes the lane from a ready one is not ready itself, and the
// ready one can get the lane back. The observer learns of both.
func TestControlRelayReportsEveryReadinessChange(t *testing.T) {
	client := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = client.Close() })
	a, b := NewControlRelay(NewRealtimeHub(), client), NewControlRelay(NewRealtimeHub(), client)
	var told []bool
	a.ObserveReady(func(_ string, ready bool) { told = append(told, ready) })
	b.ObserveReady(func(_ string, ready bool) { told = append(told, ready) })

	a.hub.MarkReady(a.hub.Register("s", registrationTestConn{}))
	a.applyLaneEvent(t.Context(), "s")
	unready := b.hub.Register("s", registrationTestConn{})
	b.applyLaneEvent(t.Context(), "s")
	b.refresh(t.Context())
	if ready, recorded := a.ConnectedPlayers(t.Context(), []string{"s"})["s"]; ready || !recorded {
		t.Fatalf("ready %v, recorded %v, want a record of a connection that is not ready", ready, recorded)
	}
	// A server too old to record readiness takes the lane; the live row decides.
	lane := client.Get(t.Context(), "silo:playback:lane:s").Val()
	client.Set(t.Context(), "silo:playback:lane:s", "9999999999999999 older-server", 0)
	if _, recorded := a.ConnectedPlayers(t.Context(), []string{"s"})["s"]; recorded {
		t.Fatal("the record of a replaced connection still counts")
	}
	client.Set(t.Context(), "silo:playback:lane:s", lane, 0)
	b.hub.Unregister(unready)
	b.applyLaneEvent(t.Context(), "s")
	if _, recorded := a.ConnectedPlayers(t.Context(), []string{"s"})["s"]; recorded {
		t.Fatal("a closed connection is still recorded")
	}
	a.refresh(t.Context())
	a.refresh(t.Context())
	if !a.ConnectedPlayers(t.Context(), []string{"s"})["s"] {
		t.Fatal("not shown as ready again")
	}
	if !slices.Equal(told, []bool{true, false, true}) {
		t.Fatalf("told %v, want connected, gone and connected, once each", told)
	}
}

// The claim of a closed connection hides a player connected to another server. A
// release that failed is retried, also when its player never said hello, by the
// next refresh or by a shutdown that comes first.
func TestControlRelayRetriesAFailedRelease(t *testing.T) {
	for name, retry := range map[string]func(*ControlRelay){
		"refresh":  func(r *ControlRelay) { r.refresh(t.Context()) },
		"shutdown": (*ControlRelay).releaseAll,
	} {
		t.Run(name, func(t *testing.T) {
			server := miniredis.RunT(t)
			client := redis.NewClient(&redis.Options{Addr: server.Addr(), MaxRetries: -1})
			t.Cleanup(func() { _ = client.Close() })
			relay := NewControlRelay(NewRealtimeHub(), client)
			registration := relay.hub.Register("s", registrationTestConn{})
			relay.applyLaneEvent(t.Context(), "s")
			relay.hub.Unregister(registration)
			server.SetError("unavailable")
			relay.applyLaneEvent(t.Context(), "s")
			server.SetError("")
			if len(server.Keys()) == 0 {
				t.Fatal("the release did not fail")
			}
			retry(relay)
			if keys := server.Keys(); len(keys) != 0 {
				t.Fatalf("still recorded: %v", keys)
			}
		})
	}
}

// A hello that was read before the connection was replaced says nothing about
// the connection that replaced it.
func TestRealtimeHubIgnoresTheHelloOfAReplacedConnection(t *testing.T) {
	hub := NewRealtimeHub()
	old := hub.Register("s", registrationTestConn{})
	current := hub.Register("s", registrationTestConn{})
	hub.MarkReady(old)
	if hub.Ready("s") || !errors.Is(hub.SendReady("s", "pause", func() { t.Error("a refused command ran its write hook") }), ErrRealtimeConnectionNotReady) {
		t.Fatal("the replaced connection's hello made the new one ready")
	}
	hub.MarkReady(current)
	if err := hub.SendReady("s", "pause", func() {}); err != nil {
		t.Fatal(err)
	}
}
