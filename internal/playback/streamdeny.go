package playback

import (
	"context"
	"errors"
	"log/slog"
	"sync"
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
// written is ended through OpenStreams: at once on the server that writes the
// marker, and on every other API server by WatchOpen, which rereads the
// markers of its open responses every streamDenyOpenRecheck.
const (
	streamDenyKeyPrefix = "silo:streamauth:"
	streamDenyValue     = "deny"
	// streamDenyCacheTTL bounds Redis load to one GET per session per window
	// on each replica; it is also the longest a revocation can lag on a
	// replica that has just checked the same session.
	streamDenyCacheTTL = 2 * time.Second
	// streamDenyOpenRecheck is how often WatchOpen rereads the markers of
	// the open responses: the longest one outlives a deny another server
	// wrote.
	streamDenyOpenRecheck = 2 * time.Second
	// streamDenyRecheckBatch bounds one MGET of a recheck or LookupMany.
	streamDenyRecheckBatch = 512
	// streamDenyLookupTimeout keeps a slow Redis from stalling a segment
	// request; a lookup past it fails open like any other Redis error.
	streamDenyLookupTimeout = time.Second
	// streamDenyWriteTimeout bounds the write of one marker. A lost marker
	// leaves the session's tokens valid until they expire, so it leaves room
	// for the client to retry past a stall or a dead connection.
	streamDenyWriteTimeout = 20 * time.Second
	// streamDenyWriteWait is how long a stop waits for that write. The write
	// carries on after it.
	streamDenyWriteWait = 2 * time.Second
	streamDenyWarnEvery = time.Minute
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
}

// StreamDeny writes and checks session-deny markers. A nil *StreamDeny is a
// no-op: Deny does nothing and Denied is always false, so a deployment without
// Redis keeps the pre-marker behavior.
type StreamDeny struct {
	client streamDenyClient
	now    func() time.Time
	log    *slog.Logger

	mu        sync.Mutex
	cache     map[string]streamDenyEntry
	nextSweep time.Time
	lastWarn  time.Time
	// streams are the open responses a deny ends; nil until SetOpenStreams.
	streams *OpenStreams
}

type streamDenyEntry struct {
	denied  bool
	expires time.Time
}

// NewStreamDeny returns the marker store backed by client, or nil when there
// is no Redis client. The store bounds its calls with context deadlines, which
// end a stalled socket read only on a client that honors them there
// (cache.NewDeadlineRedisClientForRole).
func NewStreamDeny(client *redis.Client) *StreamDeny {
	if client == nil {
		return nil
	}
	return newStreamDeny(client, time.Now)
}

func newStreamDeny(client streamDenyClient, now func() time.Time) *StreamDeny {
	return &StreamDeny{client: client, now: now, cache: make(map[string]streamDenyEntry)}
}

// SetOpenStreams installs the open responses a deny ends, here and through
// WatchOpen. Call it during construction, before the store serves requests.
// A nil registry, the default, ends none.
func (d *StreamDeny) SetOpenStreams(streams *OpenStreams) {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.streams = streams
	d.mu.Unlock()
}

// StreamDenyKey is the Redis key that marks one session denied.
func StreamDenyKey(sessionID string) string {
	return streamDenyKeyPrefix + sessionID
}

// Deny marks sessionID denied for MaxTokenTTL. The local cache is updated
// first so this replica refuses the session immediately even if the Redis
// write fails; the write failure is logged and otherwise ignored, because the
// session is already stopped and nothing useful can be done with the error.
// The write has its own time limit, streamDenyWriteTimeout, and not ctx's: a
// caller that disconnected or ran out of time has still ended the session. A
// caller waits for it only for streamDenyWriteWait.
// It also ends the responses this process is still writing for the session;
// the other API servers end theirs at their next WatchOpen pass.
func (d *StreamDeny) Deny(ctx context.Context, sessionID string) {
	if d == nil || sessionID == "" {
		return
	}
	// Until the write settles a lookup can miss the marker, so this process
	// answers from its own record for as long as the write may take.
	d.rememberFor(sessionID, true, streamDenyWriteTimeout+streamDenyCacheTTL)
	d.cutOpen(ctx, d.openStreams(), sessionID, streamDenySignalLocal)
	written := make(chan struct{})
	go func() {
		defer close(written)
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), streamDenyWriteTimeout)
		defer cancel()
		if err := d.client.Set(writeCtx, StreamDenyKey(sessionID), streamDenyValue, MaxTokenTTL).Err(); err != nil && d.shouldWarn() {
			d.logger().WarnContext(ctx, "stream deny marker write failed; session may keep serving until its tokens expire",
				"component", "playback", "session", sessionID, "playback_session_id", sessionID, "error", err)
		}
	}()
	wait := time.NewTimer(streamDenyWriteWait)
	defer wait.Stop()
	select {
	case <-written:
	case <-wait.C:
	}
}

// Denied reports whether sessionID carries a deny marker. Results are cached
// in-process for streamDenyCacheTTL. A Redis error fails open: the session is
// reported as not denied and the failure is logged at most once a minute.
func (d *StreamDeny) Denied(ctx context.Context, sessionID string) bool {
	if d == nil || sessionID == "" {
		return false
	}
	if denied, ok := d.cached(sessionID); ok {
		return denied
	}
	lookupCtx, cancel := context.WithTimeout(ctx, streamDenyLookupTimeout)
	defer cancel()
	err := d.client.Get(lookupCtx, StreamDenyKey(sessionID)).Err()
	denied := false
	switch {
	case err == nil:
		// Presence is the marker; the value only documents intent.
		denied = true
	case errors.Is(err, redis.Nil):
	case ctx.Err() != nil:
		// The caller went away mid-lookup, which says nothing about the
		// marker. Leave it uncached so the next request reads Redis.
		return false
	default:
		if d.shouldWarn() {
			d.logger().WarnContext(ctx, "stream deny marker lookup failed; failing open",
				"component", "playback", "session", sessionID, "playback_session_id", sessionID, "error", err)
		}
	}
	// A failed lookup is cached too, so a broken Redis costs one attempt per
	// session per window instead of one per request.
	d.remember(sessionID, denied)
	return denied
}

// Lookup reads sessionID's marker from Redis, skipping the local cache, and
// keeps the read failure. A writer that must not act on a session another
// replica has just stopped uses it: the cache can hold a "not denied" answer
// for up to streamDenyCacheTTL after the stop. A nil store reports false.
func (d *StreamDeny) Lookup(ctx context.Context, sessionID string) (bool, error) {
	if d == nil || sessionID == "" {
		return false, nil
	}
	lookupCtx, cancel := context.WithTimeout(ctx, streamDenyLookupTimeout)
	defer cancel()
	err := d.client.Get(lookupCtx, StreamDenyKey(sessionID)).Err()
	switch {
	case err == nil:
		d.remember(sessionID, true)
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
				d.remember(batch[i], true)
				denied = append(denied, batch[i])
			}
		}
	}
	return denied, nil
}

func (d *StreamDeny) cached(sessionID string) (denied, ok bool) {
	now := d.now()
	d.mu.Lock()
	defer d.mu.Unlock()
	entry, ok := d.cache[sessionID]
	if !ok {
		return false, false
	}
	if !now.Before(entry.expires) {
		delete(d.cache, sessionID)
		return false, false
	}
	return entry.denied, true
}

func (d *StreamDeny) remember(sessionID string, denied bool) {
	d.rememberFor(sessionID, denied, streamDenyCacheTTL)
}

func (d *StreamDeny) rememberFor(sessionID string, denied bool, ttl time.Duration) {
	now := d.now()
	expires := now.Add(ttl)
	d.mu.Lock()
	defer d.mu.Unlock()
	if held, holds := d.cache[sessionID]; holds && held.denied && now.Before(held.expires) && (!denied || held.expires.After(expires)) {
		// A deny landed while the lookup that found no marker was in
		// flight, so the lookup is the older answer. A lookup that found the
		// marker must not cut short what Deny remembers while it writes.
		return
	}
	if len(d.cache) >= streamDenyCacheSweepAt && !now.Before(d.nextSweep) {
		for id, entry := range d.cache {
			if !now.Before(entry.expires) {
				delete(d.cache, id)
			}
		}
		d.nextSweep = now.Add(streamDenyCacheTTL)
	}
	if _, holds := d.cache[sessionID]; len(d.cache) >= streamDenyCacheMax && !denied && !holds {
		return
	}
	d.cache[sessionID] = streamDenyEntry{denied: denied, expires: expires}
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
