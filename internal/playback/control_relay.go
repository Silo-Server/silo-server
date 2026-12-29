package playback

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// Control relay: run a playback control request on the API replica that holds
// the session's realtime lane.
//
// A session's control lane (RealtimeHub), the tracker that enforces a
// command's deadline and the administrator command ledger live in the process
// that accepted the player's control socket. Behind a load balancer an
// administrator request can land on any replica, which finds no lane and,
// usually, no session either.
//
// The relay records lane ownership in Redis: one key per session naming the
// replica holding the lane and when its connection took the lane. A replica
// claims the key when a lane opens or a new connection takes it over, and
// re-asserts the claim on every refresh while the lane stays open. A claim
// never replaces one for a newer connection, so when a player reconnects to
// another replica before its old socket closes, the replica with the newest
// connection holds the key whatever order the replicas write in, and even
// when a lane notification was dropped. The replica deletes the key when the
// lane closes if it still names this replica. Every request, including one on
// a replica that also holds a lane, looks the owner up; when another replica
// owns the key the request is published on cache.ChannelPlaybackControl
// addressed to it. The owner checks that it still holds the lane, runs the
// request through its local handler, and publishes the reply addressed back.
// Every request for a session therefore executes in the one process that
// holds its newest lane, so the command ledger's applied-once ordering holds
// across the hop.
//
// Failure model. Forward reports ControlRelayServeLocally, and the caller
// serves the request exactly as a single replica would, when this replica
// owns the key, when no replica claims it, when the ownership read fails, or
// when the owner answers that it no longer holds the lane and one retry at a
// changed owner also declines: in each case the owner never ran the request.
// An unchanged or absent owner after a decline also uses the local path.
// Once Forward has tried to publish a request,
// Forward reports ControlRelayNoReply unless a reply arrives within
// controlRelayReplyTimeout: the owner may still have run it, so the caller
// must not assume it did not. That includes a publish that fails, because
// Redis may have delivered a PUBLISH whose answer the client never read. An
// owner that died leaves its claim until the TTL lapses or the player
// reconnects to a surviving replica, which claims the key afresh.
//
// Without Redis there is no relay (NewControlRelay returns nil) and every
// request is served locally, which is complete on a single replica.

const (
	controlRelayLaneKeyPrefix = "silo:playback:lane:"
	// controlRelayReadyKeyPrefix keys the replica whose connection holds the
	// lane, written and dropped with its claim. The value is the replica's id once
	// that connection said hello, and "-" before the id until then. It counts only
	// while the lane key names the same replica: one too old to write it can have
	// taken the lane since.
	controlRelayReadyKeyPrefix = "silo:playback:lane-ready:"

	// controlRelayLaneTTL bounds how long a dead replica's claim survives.
	controlRelayLaneTTL = 30 * time.Second
	// controlRelayRefreshInterval re-asserts the claims of open lanes well
	// inside the TTL.
	controlRelayRefreshInterval = 10 * time.Second
	// controlRelayReplyTimeout bounds the wait for the owner's reply. The
	// owner's work is one bounded lane write (5 s socket write deadline) plus,
	// for a terminate, the session stop; the margin covers the bus. A request
	// whose owner then waits for the player (ForwardWaiting) adds that wait.
	controlRelayReplyTimeout = 8 * time.Second
	// controlRelayHandlerTimeout bounds a relayed request on the owner. It is
	// longer than the reply wait because a request served there is not
	// abandoned when its caller stops waiting, as a local administrator
	// request runs until its HTTP response is written.
	controlRelayHandlerTimeout = 2 * time.Minute
	// controlRelayRedisTimeout bounds one ownership read or write.
	controlRelayRedisTimeout = time.Second
	// controlRelayRefreshBatch bounds the claims a refresh has in flight at
	// once, so a sweep over many lanes takes lanes/batch round trips rather
	// than one per lane, without taking much of the shared Redis pool.
	controlRelayRefreshBatch = 8
	// controlRelayQueueSize bounds pending lane open/close notifications; an
	// overflow is repaired by the next refresh, which claims with the same
	// connection time.
	controlRelayQueueSize = 256

	controlRelayKindRequest = "request"
	controlRelayKindReply   = "reply"
)

// ControlRelayHandler executes a relayed request on the owning replica and
// returns the reply body. It must not forward again.
type ControlRelayHandler func(ctx context.Context, sessionID, op string, body json.RawMessage) json.RawMessage

// ControlRelayOutcome says how Forward disposed of a request.
type ControlRelayOutcome int

const (
	// ControlRelayServeLocally: no other replica ran or will run the request;
	// the caller serves it.
	ControlRelayServeLocally ControlRelayOutcome = iota
	// ControlRelayHandled: the owner ran the request; the reply is its body.
	ControlRelayHandled
	// ControlRelayNoReply: the request was published but no reply arrived in
	// time. The owner may have run it, or may still run it.
	ControlRelayNoReply
)

// ControlRelayOwners records which replica holds a session's lane. The
// production store is Redis (NewControlRelay); tests supply their own.
type ControlRelayOwners interface {
	// Claim names owner, whose lane took its connection at connectedAt, and
	// extends the key's TTL, unless the key names another replica with a
	// newer connection (equal times go to the greater owner id). The newest
	// connection wins whatever order the claims arrive in. ready says whether
	// that connection's player said hello, so it takes commands. changed reports
	// that the session's player started or stopped taking commands.
	Claim(ctx context.Context, sessionID, owner string, connectedAt time.Time, ready bool) (changed bool, err error)
	// Release deletes the key, and the readiness, if it still names owner.
	Release(ctx context.Context, sessionID, owner string) error
	// Owner returns the replica holding the lane, or "" when none does.
	Owner(ctx context.Context, sessionID string) (string, error)
	// Ready says, for each of sessionIDs with a recorded connection on any
	// replica, whether that connection is ready.
	Ready(ctx context.Context, sessionIDs []string) (map[string]bool, error)
}

type controlRelayMessage struct {
	Kind      string          `json:"kind"`
	RequestID string          `json:"request_id"`
	From      string          `json:"from"`
	To        string          `json:"to"`
	SessionID string          `json:"session_id"`
	Op        string          `json:"op,omitempty"`
	Handled   bool            `json:"handled,omitempty"`
	Body      json.RawMessage `json:"body,omitempty"`
}

// ControlRelay routes playback control requests to the lane owner. A nil
// *ControlRelay never forwards.
type ControlRelay struct {
	id     string
	hub    *RealtimeHub
	owners ControlRelayOwners

	replyTimeout    time.Duration
	refreshInterval time.Duration

	mu      sync.Mutex
	handler ControlRelayHandler
	publish func(context.Context, string) error
	// ready holds the readiness this replica last recorded for each session it
	// has yet to release; readyObserver learns of its changes.
	ready         map[string]bool
	readyObserver func(sessionID string, ready bool)
	pending       map[string]chan controlRelayMessage
	events        chan string
	started       bool
}

// NewControlRelay returns a relay for hub backed by client, or nil without
// Redis.
func NewControlRelay(hub *RealtimeHub, client *redis.Client) *ControlRelay {
	if hub == nil || client == nil {
		return nil
	}
	return NewControlRelayWithOwners(hub, &redisControlRelayOwners{client: client, ttl: controlRelayLaneTTL})
}

// NewControlRelayWithOwners returns a relay for hub that records lane
// ownership in owners.
func NewControlRelayWithOwners(hub *RealtimeHub, owners ControlRelayOwners) *ControlRelay {
	if hub == nil || owners == nil {
		return nil
	}
	return &ControlRelay{
		id:              uuid.NewString(),
		hub:             hub,
		owners:          owners,
		replyTimeout:    controlRelayReplyTimeout,
		refreshInterval: controlRelayRefreshInterval,
		pending:         make(map[string]chan controlRelayMessage),
		ready:           make(map[string]bool),
		events:          make(chan string, controlRelayQueueSize),
	}
}

// Handle installs the handler that executes requests relayed to this replica.
func (r *ControlRelay) Handle(handler ControlRelayHandler) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.handler = handler
	r.mu.Unlock()
}

// Start subscribes to the control channel, starts tracking this replica's
// lanes and claims those already open. Call it once with the server lifetime
// context; publish and subscribe carry one payload on
// cache.ChannelPlaybackControl. An initial subscription error is returned, but
// startup keeps retrying until it succeeds or ctx ends. Until then commands
// use the local path. On ctx's end the replica releases its claims.
func (r *ControlRelay) Start(
	ctx context.Context,
	publish func(context.Context, string) error,
	subscribe func(context.Context, func(string)) error,
) error {
	if r == nil || publish == nil || subscribe == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	if r.started {
		r.mu.Unlock()
		return nil
	}
	// Own startup, including retries, so another Start cannot subscribe twice.
	r.started = true
	r.mu.Unlock()
	if err := subscribe(ctx, r.receive); err != nil {
		go r.retrySubscription(ctx, publish, subscribe)
		return err
	}
	r.startSubscribed(ctx, publish)
	return nil
}

func (r *ControlRelay) retrySubscription(
	ctx context.Context,
	publish func(context.Context, string) error,
	subscribe func(context.Context, func(string)) error,
) {
	for delay := time.Second; ; delay = min(delay*2, 30*time.Second) {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if ctx.Err() != nil {
			return
		}
		if err := subscribe(ctx, r.receive); err != nil {
			if ctx.Err() == nil {
				slog.WarnContext(ctx, "playback control relay subscription failed; retrying", "component", "playback", "error", err)
			}
			continue
		}
		r.startSubscribed(ctx, publish)
		return
	}
}

func (r *ControlRelay) startSubscribed(ctx context.Context, publish func(context.Context, string) error) {
	if ctx.Err() != nil {
		return
	}
	r.mu.Lock()
	r.publish = publish
	r.mu.Unlock()
	r.hub.SetLaneObserver(r.observeLane)
	go r.run(ctx)
}

// ConnectedPlayers says, for each of sessionIDs whose newest connection is
// recorded, whether its player takes commands, on this replica or another. A
// session it leaves out has no record: no connection, one on a server too old to
// record it, or a relay that has not started. Only while the ownership store does
// not answer does this replica's own state count, and then only a ready player:
// another replica can hold a newer connection.
func (r *ControlRelay) ConnectedPlayers(ctx context.Context, sessionIDs []string) map[string]bool {
	if r == nil || len(sessionIDs) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, controlRelayRedisTimeout)
	defer cancel()
	connected, err := r.owners.Ready(ctx, sessionIDs)
	if err != nil {
		slog.WarnContext(ctx, "playback control relay: connection lookup failed", "component", "playback", "error", err)
		connected = make(map[string]bool)
		for _, id := range sessionIDs {
			if r.hub.Ready(id) {
				connected[id] = true
			}
		}
	}
	return connected
}

// Forward runs op for sessionID on the replica holding the session's newest
// lane and returns its reply body (see the failure model above for the
// outcomes). An explicit decline permits one retry at a changed owner within
// the original reply deadline; a missing reply never permits a retry.
func (r *ControlRelay) Forward(ctx context.Context, sessionID, op string, body any) (json.RawMessage, ControlRelayOutcome) {
	return r.forward(ctx, sessionID, op, body, "", 0)
}

// ForwardWaiting is Forward for a request whose owner, after its own work,
// waits up to extra for the player, as an administrator's message does for
// the player's answer. Only that request's reply wait grows by extra, so a
// terminate whose owner died still falls back on the usual schedule.
func (r *ControlRelay) ForwardWaiting(ctx context.Context, sessionID, op string, body any, extra time.Duration) (json.RawMessage, ControlRelayOutcome) {
	return r.forward(ctx, sessionID, op, body, "", extra)
}

func (r *ControlRelay) forward(ctx context.Context, sessionID, op string, body any, declinedOwner string, extra time.Duration) (json.RawMessage, ControlRelayOutcome) {
	if r == nil || sessionID == "" {
		return nil, ControlRelayServeLocally
	}
	r.mu.Lock()
	publish := r.publish
	r.mu.Unlock()
	if publish == nil {
		return nil, ControlRelayServeLocally
	}

	lookupCtx, cancel := context.WithTimeout(ctx, controlRelayRedisTimeout)
	owner, err := r.owners.Owner(lookupCtx, sessionID)
	cancel()
	if err != nil {
		slog.WarnContext(ctx, "playback control relay: owner lookup failed", "component", "playback", "playback_session_id", sessionID, "error", err)
		return nil, ControlRelayServeLocally
	}
	if owner == "" || owner == r.id || owner == declinedOwner {
		return nil, ControlRelayServeLocally
	}

	encodedBody, err := json.Marshal(body)
	if err != nil {
		return nil, ControlRelayServeLocally
	}
	request := controlRelayMessage{
		Kind:      controlRelayKindRequest,
		RequestID: uuid.NewString(),
		From:      r.id,
		To:        owner,
		SessionID: sessionID,
		Op:        op,
		Body:      encodedBody,
	}
	payload, err := json.Marshal(request)
	if err != nil {
		return nil, ControlRelayServeLocally
	}

	replies := make(chan controlRelayMessage, 1)
	r.mu.Lock()
	r.pending[request.RequestID] = replies
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.pending, request.RequestID)
		r.mu.Unlock()
	}()

	waitCtx, cancelWait := context.WithTimeout(ctx, r.replyTimeout+extra)
	defer cancelWait()
	if err := publish(waitCtx, string(payload)); err != nil {
		slog.WarnContext(ctx, "playback control relay: publish failed", "component", "playback", "playback_session_id", sessionID, "op", op, "error", err)
		return nil, ControlRelayNoReply
	}
	select {
	case msg := <-replies:
		if !msg.Handled {
			if declinedOwner == "" {
				return r.forward(waitCtx, sessionID, op, body, owner, extra)
			}
			return nil, ControlRelayServeLocally
		}
		return msg.Body, ControlRelayHandled
	case <-waitCtx.Done():
		slog.WarnContext(ctx, "playback control relay: owning replica did not answer", "component", "playback", "playback_session_id", sessionID, "op", op)
		return nil, ControlRelayNoReply
	}
}

// receive runs on the bus reader: it hands replies to their waiter and
// executes requests off the reader so a slow lane cannot stall the bus.
func (r *ControlRelay) receive(payload string) {
	var msg controlRelayMessage
	if err := json.Unmarshal([]byte(payload), &msg); err != nil || msg.To != r.id || msg.RequestID == "" {
		return
	}
	switch msg.Kind {
	case controlRelayKindReply:
		r.mu.Lock()
		waiter := r.pending[msg.RequestID]
		r.mu.Unlock()
		if waiter != nil {
			select {
			case waiter <- msg:
			default:
			}
		}
	case controlRelayKindRequest:
		go r.serve(msg)
	}
}

func (r *ControlRelay) serve(request controlRelayMessage) {
	r.mu.Lock()
	handler := r.handler
	publish := r.publish
	r.mu.Unlock()
	if publish == nil {
		return
	}
	reply := controlRelayMessage{
		Kind:      controlRelayKindReply,
		RequestID: request.RequestID,
		From:      r.id,
		To:        request.From,
		SessionID: request.SessionID,
	}
	// A request may arrive after a newer lane took ownership while this
	// replica's old socket remains open. Recheck the claim before executing;
	// a declined request lets the caller look for the new owner.
	ownerCtx, cancelOwner := context.WithTimeout(context.Background(), controlRelayRedisTimeout)
	owner, ownerErr := r.owners.Owner(ownerCtx, request.SessionID)
	cancelOwner()
	if handler != nil && ownerErr == nil && owner == r.id && r.hub.HasLane(request.SessionID) {
		// The request runs to completion even when the caller stops waiting
		// for the reply: a terminate's history and stop receipt are written
		// after its transport cleanup, which can outlast the reply wait.
		handlerCtx, cancelHandler := context.WithTimeout(context.Background(), controlRelayHandlerTimeout)
		reply.Body = handler(handlerCtx, request.SessionID, request.Op, request.Body)
		cancelHandler()
		reply.Handled = true
	}
	payload, err := json.Marshal(reply)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), r.replyTimeout)
	defer cancel()
	if err := publish(ctx, string(payload)); err != nil {
		slog.WarnContext(ctx, "playback control relay: reply publish failed", "component", "playback", "playback_session_id", request.SessionID, "op", request.Op, "error", err)
	}
}

// observeLane runs under the hub's Register/Unregister; it only enqueues.
func (r *ControlRelay) observeLane(sessionID string, _ bool) {
	select {
	case r.events <- sessionID:
	default:
		// The refresh tick claims open lanes; a missed release expires.
	}
}

// run applies lane changes in order and refreshes claims until ctx ends.
func (r *ControlRelay) run(ctx context.Context) {
	ticker := time.NewTicker(r.refreshInterval)
	defer ticker.Stop()
	r.refresh(ctx)
	for {
		select {
		case <-ctx.Done():
			r.releaseAll()
			return
		case sessionID := <-r.events:
			r.applyLaneEvent(ctx, sessionID)
		case <-ticker.C:
			r.refresh(ctx)
		}
	}
}

// applyLaneEvent acts on the lane's current state rather than the
// notification, so notifications that raced each other cannot leave a claim
// for a closed lane or drop the claim of an open one, and a delayed claim
// carries the lane's real connection time.
func (r *ControlRelay) applyLaneEvent(ctx context.Context, sessionID string) {
	opCtx, cancel := context.WithTimeout(ctx, controlRelayRedisTimeout)
	defer cancel()
	var err error
	if connectedAt, open := r.hub.LaneConnectedAt(sessionID); open {
		err = r.claim(opCtx, sessionID, connectedAt)
	} else if err = r.owners.Release(opCtx, sessionID, r.id); err == nil {
		r.recordReady(sessionID, false, false)
		r.mu.Lock()
		delete(r.ready, sessionID)
		r.mu.Unlock()
	}
	if err != nil && ctx.Err() == nil {
		slog.WarnContext(ctx, "playback control relay: lane ownership update failed", "component", "playback", "playback_session_id", sessionID, "error", err)
	}
}

// heldSessionIDs lists, once each, the sessions with an open lane here and those
// whose lane closed but whose release failed or was never applied.
func (r *ControlRelay) heldSessionIDs() []string {
	sessionIDs := r.hub.LaneSessionIDs()
	open := make(map[string]struct{}, len(sessionIDs))
	for _, sessionID := range sessionIDs {
		open[sessionID] = struct{}{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for sessionID := range r.ready {
		if _, ok := open[sessionID]; !ok {
			sessionIDs = append(sessionIDs, sessionID)
		}
	}
	return sessionIDs
}

// refresh re-asserts the claim of every open lane and releases closed ones. The
// claims go out in concurrent batches, and lane events that queued meanwhile are
// applied between batches to reduce renewal delays and avoid holding a new lane's first
// claim until the sweep ends. Renewal within the TTL still depends on load and
// Redis latency. A session's refresh claim never overlaps its own lane event.
func (r *ControlRelay) refresh(ctx context.Context) {
	sessionIDs := r.heldSessionIDs()
	for start := 0; start < len(sessionIDs); start += controlRelayRefreshBatch {
		if ctx.Err() != nil {
			return
		}
		r.applyQueuedLaneEvents(ctx)
		var wg sync.WaitGroup
		for _, sessionID := range sessionIDs[start:min(start+controlRelayRefreshBatch, len(sessionIDs))] {
			wg.Go(func() { r.reclaim(ctx, sessionID) })
		}
		wg.Wait()
	}
}

// applyQueuedLaneEvents applies up to one batch of the lane events already
// queued, concurrently and once per session. applyLaneEvent acts on the
// lane's current state, so collapsing a session's queued events loses
// nothing, and no two writes for one session overlap. The rest wait for the
// next gap, so a reconnect burst costs one round trip per batch rather than
// one per event, and cannot hold back the renewal of every other claim.
func (r *ControlRelay) applyQueuedLaneEvents(ctx context.Context) {
	sessionIDs := make(map[string]struct{}, controlRelayRefreshBatch)
	for range min(len(r.events), controlRelayRefreshBatch) {
		select {
		case sessionID := <-r.events:
			sessionIDs[sessionID] = struct{}{}
		default:
		}
	}
	var wg sync.WaitGroup
	for sessionID := range sessionIDs {
		wg.Go(func() { r.applyLaneEvent(ctx, sessionID) })
	}
	wg.Wait()
}

// reclaim re-asserts this replica's claim for a lane that is still open, and
// releases one that closed.
func (r *ControlRelay) reclaim(ctx context.Context, sessionID string) {
	connectedAt, open := r.hub.LaneConnectedAt(sessionID)
	if !open {
		r.applyLaneEvent(ctx, sessionID)
		return
	}
	opCtx, cancel := context.WithTimeout(ctx, controlRelayRedisTimeout)
	err := r.claim(opCtx, sessionID, connectedAt)
	cancel()
	if err != nil && ctx.Err() == nil {
		slog.WarnContext(ctx, "playback control relay: lane claim refresh failed", "component", "playback", "playback_session_id", sessionID, "error", err)
	}
}

// claim records this replica's lane and whether its player said hello.
func (r *ControlRelay) claim(ctx context.Context, sessionID string, connectedAt time.Time) error {
	ready := r.hub.Ready(sessionID)
	changed, err := r.owners.Claim(ctx, sessionID, r.id, connectedAt, ready)
	if err != nil {
		return err
	}
	r.recordReady(sessionID, ready, changed)
	return nil
}

// recordReady notes what this replica last wrote about the session's player and
// reports a change. changed says the write replaced what another replica had
// recorded, or what had expired.
func (r *ControlRelay) recordReady(sessionID string, ready, changed bool) {
	r.mu.Lock()
	changed = changed || r.ready[sessionID] != ready
	r.ready[sessionID] = ready
	observer := r.readyObserver
	r.mu.Unlock()
	if changed && observer != nil {
		observer(sessionID, ready)
	}
}

// ObserveReady installs observer, which learns that this replica recorded a
// player as connected, or as gone: a reader the observer notifies finds the
// record already changed. It must not block. Call it before Start.
func (r *ControlRelay) ObserveReady(observer func(sessionID string, ready bool)) {
	r.mu.Lock()
	r.readyObserver = observer
	r.mu.Unlock()
}

// releaseAll gives up this replica's claims on shutdown so requests stop
// waiting for it at once instead of after the TTL.
func (r *ControlRelay) releaseAll() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, sessionID := range r.heldSessionIDs() {
		if ctx.Err() != nil {
			return
		}
		_ = r.owners.Release(ctx, sessionID, r.id)
	}
}

// redisControlRelayOwners stores lane ownership as one expiring key per
// session whose value is "<connected-at unix microseconds> <owner>".
type redisControlRelayOwners struct {
	client *redis.Client
	ttl    time.Duration
}

var (
	// controlRelayClaimScript writes the caller's claim unless the key names
	// another replica whose connection is newer (equal times go to the greater
	// owner id). The claim also records whether its connection is ready, and
	// returns 1 when that differs from before; no record counts as not ready.
	// ARGV: owner, connected-at microseconds, TTL milliseconds, ready ('1').
	controlRelayClaimScript = redis.NewScript(`
local current = redis.call('GET', KEYS[1])
if current then
  local sep = string.find(current, ' ', 1, true)
  if sep then
    local at = tonumber(string.sub(current, 1, sep - 1))
    local owner = string.sub(current, sep + 1)
    local mine = tonumber(ARGV[2])
    if owner ~= ARGV[1] and at and (at > mine or (at == mine and owner > ARGV[1])) then
      return 0
    end
  end
end
redis.call('SET', KEYS[1], ARGV[2] .. ' ' .. ARGV[1], 'PX', ARGV[3])
local before = redis.call('GET', KEYS[2])
local wasReady = before and string.sub(before, 1, 1) ~= '-'
local ready = ARGV[4] == '1'
redis.call('SET', KEYS[2], (ready and '' or '-') .. ARGV[1], 'PX', ARGV[3])
return ready ~= wasReady and 1 or 0`)
	// controlRelayReleaseScript deletes each key only if it names the caller.
	controlRelayReleaseScript = redis.NewScript(`
local current = redis.call('GET', KEYS[1])
local ready = redis.call('GET', KEYS[2])
if ready == ARGV[1] or ready == '-' .. ARGV[1] then
  redis.call('DEL', KEYS[2])
end
if current then
  local sep = string.find(current, ' ', 1, true)
  if sep and string.sub(current, sep + 1) == ARGV[1] then
    return redis.call('DEL', KEYS[1])
  end
end
return 0`)
)

func controlRelayLaneKey(sessionID string) string {
	return controlRelayLaneKeyPrefix + sessionID
}

func (o *redisControlRelayOwners) Claim(ctx context.Context, sessionID, owner string, connectedAt time.Time, ready bool) (bool, error) {
	return controlRelayClaimScript.Run(ctx, o.client, []string{controlRelayLaneKey(sessionID), controlRelayReadyKeyPrefix + sessionID},
		owner, connectedAt.UnixMicro(), o.ttl.Milliseconds(), ready).Bool()
}

func (o *redisControlRelayOwners) Release(ctx context.Context, sessionID, owner string) error {
	return controlRelayReleaseScript.Run(ctx, o.client, []string{controlRelayLaneKey(sessionID), controlRelayReadyKeyPrefix + sessionID}, owner).Err()
}

func (o *redisControlRelayOwners) Owner(ctx context.Context, sessionID string) (string, error) {
	value, err := o.client.Get(ctx, controlRelayLaneKey(sessionID)).Result()
	if errors.Is(err, redis.Nil) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	owner, ok := controlRelayClaimOwner(value)
	if !ok {
		return "", errors.New("playback control relay: malformed lane claim")
	}
	return owner, nil
}

// controlRelayClaimOwner returns the replica a lane key's value names.
func controlRelayClaimOwner(value string) (owner string, ok bool) {
	at, owner, ok := strings.Cut(value, " ")
	_, err := strconv.ParseInt(at, 10, 64)
	return owner, ok && err == nil && owner != ""
}

func (o *redisControlRelayOwners) Ready(ctx context.Context, sessionIDs []string) (map[string]bool, error) {
	keys := make([]string, 0, 2*len(sessionIDs))
	for _, id := range sessionIDs {
		keys = append(keys, controlRelayLaneKey(id), controlRelayReadyKeyPrefix+id)
	}
	values, err := o.client.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, err
	}
	ready := make(map[string]bool, len(sessionIDs))
	for i, id := range sessionIDs {
		claim, _ := values[2*i].(string)
		record, _ := values[2*i+1].(string)
		recorded, unready := strings.CutPrefix(record, "-")
		if owner, ok := controlRelayClaimOwner(claim); ok && owner == recorded {
			ready[id] = !unready
		}
	}
	return ready, nil
}
