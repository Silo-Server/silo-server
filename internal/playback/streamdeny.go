package playback

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
)

// Stream deny marker: one Redis key per playback session that revokes every
// stream token minted for that session before the tokens expire. Stream tokens
// are self-contained JWTs (see docs/architecture/restart-resilient-playback.md),
// so without the marker a stopped, expired, or admin-terminated session could
// keep serving for up to MaxTokenTTL from any replica that reconstructs it.
//
// The marker outlives every token (its TTL is MaxTokenTTL) and is checked by
// every serve path that loads or reconstructs a session. Redis is not on the
// critical path: a lookup that fails or times out is treated as "not denied",
// with a rate-limited warning, so an unreachable Redis never blocks serving.
//
// The marker answers the next request. A response that is already being
// written is ended through OpenStreams, and the notices that carry a deny to
// the other nodes are in streamdeny_feed.go.
//
// Lookups are cached in process. How long a "not denied" answer is kept
// depends on whether the store is hearing the deny notices. While it is, a
// notice replaces the answer the moment the deny is written, so the answer
// can be kept for streamDenyFedCacheTTL. While it is not, the answer's age is
// the only bound on how stale it is, and it is kept for streamDenyCacheTTL.
const (
	streamDenyKeyPrefix = "silo:streamauth:"
	streamDenyValue     = "deny"
	// streamDenyCacheTTL is how long a "not denied" answer is kept by a store
	// that cannot trust the deny notices: one that follows none, whose own
	// heartbeat stopped coming back, or that does not hear every server that
	// writes markers. It bounds Redis load to one GET per session per
	// window, and is then the longest a revocation can lag on a replica that
	// has just checked the same session.
	streamDenyCacheTTL = 2 * time.Second
	// streamDenyFedCacheTTL is how long an answer is kept while the store is
	// fed. HLS segments are 2 seconds by default, so with the short window
	// nearly every segment request missed the cache and read Redis. 30
	// seconds covers fifteen of them, and several of the longer segments of
	// a keyframe-aligned copy. It is not the revocation latency: a notice
	// overrides the answer at once. It bounds the cases nothing detects
	// (streamdeny_feed.go lists them), and matches streamDenyOpenRecheck,
	// which bounds the same cases for open responses.
	streamDenyFedCacheTTL = 30 * time.Second
	// streamDenyLookupTimeout keeps a slow Redis from stalling a segment
	// request; a lookup past it fails open like any other Redis error.
	streamDenyLookupTimeout = time.Second
	streamDenyWarnEvery     = time.Minute
	// streamDenyCacheSweepAt is the cache size past which expired entries are
	// swept on insert (at most once per cache window).
	streamDenyCacheSweepAt = 1024
	// streamDenyCacheMax is the cache size past which a "not denied" answer
	// for a session it does not hold is not cached. Those sessions read Redis
	// on every request until the sweep makes room.
	streamDenyCacheMax = 16384
)

// streamDenyClient is the slice of the go-redis client the marker needs.
type streamDenyClient interface {
	Set(ctx context.Context, key string, value any, expiration time.Duration) *redis.StatusCmd
	Get(ctx context.Context, key string) *redis.StringCmd
	MGet(ctx context.Context, keys ...string) *redis.SliceCmd
	// SetAndPublish writes key and publishes message on channel in one
	// round trip, and returns each command's own error. The two are not a
	// transaction: a publish Redis refuses must not undo the write.
	SetAndPublish(ctx context.Context, key string, value any, expiration time.Duration, channel, message string) (setErr, publishErr error)
	Publish(ctx context.Context, channel string, message any) *redis.IntCmd
	PubSubNumSub(ctx context.Context, channels ...string) *redis.MapStringIntCmd
}

// redisStreamDenyClient is the go-redis client as a streamDenyClient.
type redisStreamDenyClient struct{ *redis.Client }

func (c redisStreamDenyClient) SetAndPublish(ctx context.Context, key string, value any, expiration time.Duration, channel, message string) (setErr, publishErr error) {
	pipe := c.Pipeline()
	set := pipe.Set(ctx, key, value, expiration)
	publish := pipe.Publish(ctx, channel, message)
	// Exec returns the first command's error again; each is read below.
	_, _ = pipe.Exec(ctx)
	return set.Err(), publish.Err()
}

// StreamDeny writes and checks session-deny markers. A nil *StreamDeny is a
// no-op: Deny does nothing and Denied is always false, so a deployment without
// Redis keeps the pre-marker behavior.
type StreamDeny struct {
	client streamDenyClient
	now    func() time.Time
	log    *slog.Logger

	// source names this store in the notices it publishes and sequence
	// numbers them.
	source   string
	sequence atomic.Uint64
	// elapsed is the time since the store was built, on a clock that never
	// steps back: the publish time a notice carries, which only this store
	// reads back. Both come from now, whose readings are monotonic.
	elapsed func() time.Duration

	// recheck asks the run loop to reread the markers of the open responses
	// now, after a notice was missed.
	recheck chan struct{}

	mu        sync.Mutex
	cache     map[string]streamDenyEntry
	nextSweep time.Time
	lastWarn  time.Time
	// streams are the open responses a deny ends, and lane carries the
	// notices. Both are nil until SetOpenStreams and Follow.
	streams *OpenStreams
	lane    *StreamDenyLane
	// epoch counts the times a notice may have been missed. A "not denied"
	// answer read in an earlier epoch is not answered from.
	epoch uint64
	// The rest is what decides whether the store is fed; see fedLocked.
	//
	// heardSelf is the publish time, on elapsed's clock, of the latest of
	// this store's own notices that came back to it.
	heardSelf    time.Duration
	heardAnySelf bool
	// sources holds what was last heard from each publishing store.
	sources map[string]streamDenySource
	// writers is how many deny writers the roster channel counted at
	// writersAt, and writersKnown whether that count succeeded.
	writers      int
	writersKnown bool
	writersAt    time.Time
}

type streamDenyEntry struct {
	denied bool
	// failed marks a "not denied" that stands in for a lookup that failed.
	failed bool
	// read is when the answer was asked for, and epoch the store's epoch
	// then. Both are taken before the lookup, so an answer is never dated
	// later than the read it came from.
	read  time.Time
	epoch uint64
}

// NewStreamDeny returns the marker store backed by client, or nil when there
// is no Redis client.
func NewStreamDeny(client *redis.Client) *StreamDeny {
	if client == nil {
		return nil
	}
	return newStreamDeny(redisStreamDenyClient{client}, time.Now)
}

func newStreamDeny(client streamDenyClient, now func() time.Time) *StreamDeny {
	started := now()
	return &StreamDeny{
		client: client, now: now, source: rand.Text(),
		elapsed: func() time.Duration { return now().Sub(started) },
		recheck: make(chan struct{}, 1),
		cache:   make(map[string]streamDenyEntry),
		sources: make(map[string]streamDenySource),
	}
}

// StreamDenyKey is the Redis key that marks one session denied.
func StreamDenyKey(sessionID string) string {
	return streamDenyKeyPrefix + sessionID
}

// Deny marks sessionID denied for MaxTokenTTL. The local cache is updated
// first so this replica refuses the session immediately even if the Redis
// write fails; the write failure is logged and otherwise ignored, because the
// session is already stopped and nothing useful can be done with the error.
//
// It also ends the responses this process is still writing for the session,
// and tells the other nodes to do the same (see Follow). The notice goes out
// in the same round trip as the write and behind it, so no lock is held
// across the network, the server cannot stop between the two, and a node
// that hears the notice finds the marker.
func (d *StreamDeny) Deny(ctx context.Context, sessionID string) {
	if d == nil || sessionID == "" {
		return
	}
	d.rememberDenied(sessionID)
	streams, lane := d.wiring()
	d.cutOpen(ctx, streams, sessionID, streamDenySignalLocal)
	var setErr, publishErr error
	if lane == nil {
		setErr = d.client.Set(ctx, StreamDenyKey(sessionID), streamDenyValue, MaxTokenTTL).Err()
	} else {
		setErr, publishErr = d.client.SetAndPublish(ctx, StreamDenyKey(sessionID), streamDenyValue, MaxTokenTTL,
			lane.Channel, lane.Message(d.notice(lane, sessionID)))
	}
	if setErr != nil && d.shouldWarn() {
		d.logger().WarnContext(ctx, "stream deny marker write failed; session may keep serving until its tokens expire",
			"component", "playback", "session", sessionID, "playback_session_id", sessionID, "error", setErr)
	}
	if publishErr != nil && d.shouldWarn() {
		d.logger().WarnContext(ctx, "stream deny notice not published; other nodes see the gap at this server's next heartbeat",
			"component", "playback", "session", sessionID, "playback_session_id", sessionID, "error", publishErr)
	}
}

// Denied reports whether sessionID carries a deny marker. Results are cached
// in process: for streamDenyFedCacheTTL while the store hears deny notices,
// which override a cached answer at once, and for streamDenyCacheTTL while it
// does not. A Redis error fails open: the session is reported as not denied
// and the failure is logged at most once a minute.
func (d *StreamDeny) Denied(ctx context.Context, sessionID string) bool {
	if d == nil || sessionID == "" {
		return false
	}
	denied, ok, answer := d.cached(sessionID)
	if ok {
		return denied
	}
	lookupCtx, cancel := context.WithTimeout(ctx, streamDenyLookupTimeout)
	defer cancel()
	err := d.client.Get(lookupCtx, StreamDenyKey(sessionID)).Err()
	switch {
	case err == nil:
		// Presence is the marker; the value only documents intent.
		answer.denied = true
	case errors.Is(err, redis.Nil):
	case ctx.Err() != nil:
		// The caller went away mid-lookup, which says nothing about the
		// marker. Leave it uncached so the next request reads Redis.
		return false
	default:
		answer.failed = true
		if d.shouldWarn() {
			d.logger().WarnContext(ctx, "stream deny marker lookup failed; failing open",
				"component", "playback", "session", sessionID, "playback_session_id", sessionID, "error", err)
		}
	}
	// A failed lookup is cached too, for the short window whatever the
	// notices say, so a broken Redis costs one attempt per session per
	// window instead of one per request.
	d.remember(sessionID, answer)
	return answer.denied
}

// Lookup reads sessionID's marker from Redis, skipping the local cache, and
// keeps the read failure. A writer that must not act on a session another
// replica has just stopped uses it: the cache can hold a "not denied" answer
// until the stop's notice arrives, or for a full cache window when the notice
// is lost. A nil store reports false.
func (d *StreamDeny) Lookup(ctx context.Context, sessionID string) (bool, error) {
	if d == nil || sessionID == "" {
		return false, nil
	}
	lookupCtx, cancel := context.WithTimeout(ctx, streamDenyLookupTimeout)
	defer cancel()
	err := d.client.Get(lookupCtx, StreamDenyKey(sessionID)).Err()
	switch {
	case err == nil:
		d.rememberDenied(sessionID)
		return true, nil
	case errors.Is(err, redis.Nil):
		return false, nil
	default:
		return false, err
	}
}

// LookupMany is Lookup for many ids at once, in batched reads: it returns
// the ids that carry a marker, in the order given. An error means some
// markers could not be read, and then no id is reported. A nil store
// reports none.
func (d *StreamDeny) LookupMany(ctx context.Context, ids []string) ([]string, error) {
	if d == nil {
		return nil, nil
	}
	var denied []string
	for len(ids) > 0 {
		batch := ids[:min(len(ids), streamDenyRecheckBatch)]
		ids = ids[len(batch):]
		keys := make([]string, len(batch))
		for i, id := range batch {
			keys[i] = StreamDenyKey(id)
		}
		lookupCtx, cancel := context.WithTimeout(ctx, streamDenyLookupTimeout)
		values, err := d.client.MGet(lookupCtx, keys...).Result()
		cancel()
		if err != nil {
			return nil, err
		}
		for i, value := range values {
			if value != nil && i < len(batch) && batch[i] != "" {
				d.rememberDenied(batch[i])
				denied = append(denied, batch[i])
			}
		}
	}
	return denied, nil
}

// cached returns the cached answer for sessionID. On a miss it returns the
// blank answer of a lookup that starts now, dated before the lookup runs.
func (d *StreamDeny) cached(sessionID string) (denied, ok bool, answer streamDenyEntry) {
	now, elapsed := d.now(), d.elapsed()
	d.mu.Lock()
	defer d.mu.Unlock()
	if entry, held := d.cache[sessionID]; held {
		if d.currentLocked(entry, now, elapsed) {
			return entry.denied, true, entry
		}
		delete(d.cache, sessionID)
	}
	return false, false, streamDenyEntry{read: now, epoch: d.epoch}
}

// currentLocked reports whether entry can still be answered from.
func (d *StreamDeny) currentLocked(entry streamDenyEntry, now time.Time, elapsed time.Duration) bool {
	age := now.Sub(entry.read)
	switch {
	case entry.denied:
		// Nothing lifts a marker before its tokens expire, so a denied
		// answer cannot go stale. Its age only bounds the cache.
		return age < streamDenyFedCacheTTL
	case entry.failed:
		return age < streamDenyCacheTTL
	case entry.epoch != d.epoch:
		// A notice may have been missed since the answer was read.
		return false
	case d.fedLocked(now, elapsed):
		return age < streamDenyFedCacheTTL
	default:
		return age < streamDenyCacheTTL
	}
}

func (d *StreamDeny) remember(sessionID string, entry streamDenyEntry) {
	now, elapsed := d.now(), d.elapsed()
	d.mu.Lock()
	defer d.mu.Unlock()
	held, holds := d.cache[sessionID]
	if !entry.denied && holds && held.denied && d.currentLocked(held, now, elapsed) {
		// A deny landed while the lookup that found no marker was in
		// flight. The lookup is the older answer.
		return
	}
	if len(d.cache) >= streamDenyCacheSweepAt && !now.Before(d.nextSweep) {
		for id, other := range d.cache {
			if !d.currentLocked(other, now, elapsed) {
				delete(d.cache, id)
			}
		}
		d.nextSweep = now.Add(streamDenyCacheTTL)
		_, holds = d.cache[sessionID]
	}
	if len(d.cache) >= streamDenyCacheMax && !entry.denied && !holds {
		return
	}
	d.cache[sessionID] = entry
}

// rememberDenied caches a deny this store wrote, read or was told of.
func (d *StreamDeny) rememberDenied(sessionID string) {
	d.remember(sessionID, streamDenyEntry{denied: true, read: d.now()})
}

// shouldWarn admits one warning per streamDenyWarnEvery across both paths.
func (d *StreamDeny) shouldWarn() bool {
	now := d.now()
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.lastWarn.IsZero() && now.Sub(d.lastWarn) < streamDenyWarnEvery {
		return false
	}
	d.lastWarn = now
	return true
}

func (d *StreamDeny) logger() *slog.Logger {
	if d.log != nil {
		return d.log
	}
	return slog.Default()
}
