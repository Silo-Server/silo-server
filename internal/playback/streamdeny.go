package playback

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"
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
	// streamDenyLookupWait keeps a slow Redis from stalling a segment
	// request; a lookup past it fails open like any other Redis error. The
	// read carries on after it, so a late marker still refuses the next
	// request.
	streamDenyLookupWait = time.Second
	// streamDenyReadTimeout bounds one read of the markers by a caller that
	// waits for the answer: a proxy's revocation sync and relay permits, and a
	// transcode move.
	streamDenyReadTimeout = 5 * time.Second
	// streamDenyBackgroundReadTimeout bounds a read no caller waits for: the
	// rest of a Denied or LookupMany its caller gave up on, and WatchOpen's
	// rechecks. A
	// slow Redis has to answer a new connection's handshake several times
	// before the read itself, and a read cut short would teach nothing.
	streamDenyBackgroundReadTimeout = 30 * time.Second
	// streamDenyWriteTimeout bounds the write of one marker. A lost marker
	// leaves the session's tokens valid until they expire, so the write is
	// tried again every streamDenyWriteRetry until then: the client itself
	// gives up at the first handshake that times out.
	streamDenyWriteTimeout = 30 * time.Second
	streamDenyWriteRetry   = 250 * time.Millisecond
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
	// streamDenyKeepMax is the cache size up to which a denial is kept for as
	// long as a token can live. A denied session never comes back, so a server
	// that knows of the stop needs no Redis to keep refusing it. Past this size
	// a denial is kept for streamDenyKeepMin, which outlasts its own write.
	streamDenyKeepMax = streamDenyCacheMax / 2
	streamDenyKeepMin = streamDenyWriteTimeout + streamDenyCacheTTL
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

	// reads joins the requests of one session that wait on the same lookup,
	// so a stalled Redis holds one read per session and not one per request.
	reads singleflight.Group

	// pending are the marker writes still in flight, by session, and writes
	// counts them. closing keeps a Deny that comes after WaitWrites from
	// adding to writes. pending and closing are under mu.
	pending map[string]*streamDenyWrite
	writes  sync.WaitGroup
	closing bool
}

// streamDenyWrite is one marker write in flight. The calls of Deny one stop
// makes share it, and share the time a stop waits for it.
type streamDenyWrite struct {
	done      chan struct{}
	waitUntil time.Time
}

// streamDenyAnswer is the outcome of one shared lookup, and when it began.
type streamDenyAnswer struct {
	denied bool
	began  time.Time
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
	return &StreamDeny{client: client, now: now, cache: make(map[string]streamDenyEntry), pending: make(map[string]*streamDenyWrite)}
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
	d.remember(sessionID, true)
	d.cutOpen(ctx, d.openStreams(), sessionID, streamDenySignalLocal)
	write := d.startWrite(ctx, sessionID)
	wait := time.NewTimer(time.Until(write.waitUntil))
	defer wait.Stop()
	select {
	case <-write.done:
	case <-wait.C:
	}
}

// startWrite writes sessionID's marker in the background, or returns the write
// already doing so.
func (d *StreamDeny) startWrite(ctx context.Context, sessionID string) *streamDenyWrite {
	d.mu.Lock()
	defer d.mu.Unlock()
	if write := d.pending[sessionID]; write != nil {
		return write
	}
	write := &streamDenyWrite{done: make(chan struct{}), waitUntil: time.Now().Add(streamDenyWriteWait)}
	d.pending[sessionID] = write
	tracked := !d.closing
	if tracked {
		d.writes.Add(1)
	}
	go func() {
		if tracked {
			defer d.writes.Done()
		}
		err := d.writeMarker(context.WithoutCancel(ctx), sessionID)
		d.mu.Lock()
		delete(d.pending, sessionID)
		d.mu.Unlock()
		close(write.done)
		if err != nil && d.shouldWarn() {
			d.logger().WarnContext(ctx, "stream deny marker write failed; session may keep serving until its tokens expire",
				"component", "playback", "session", sessionID, "playback_session_id", sessionID, "error", err)
		}
	}()
	return write
}

// writeMarker writes the marker, and tries again until it lands, the client is
// closed or streamDenyWriteTimeout passes.
func (d *StreamDeny) writeMarker(ctx context.Context, sessionID string) error {
	ctx, cancel := context.WithTimeout(ctx, streamDenyWriteTimeout)
	defer cancel()
	for {
		err := d.client.Set(ctx, StreamDenyKey(sessionID), streamDenyValue, MaxTokenTTL).Err()
		if err == nil || errors.Is(err, redis.ErrClosed) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(streamDenyWriteRetry):
		}
	}
}

// WaitWrites waits for the marker writes that outlived their callers, each of
// which ends within streamDenyWriteTimeout. A server that shuts down calls it
// before it closes the Redis client: otherwise the other servers never learn
// of those stops.
func (d *StreamDeny) WaitWrites() {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.closing = true
	d.mu.Unlock()
	d.writes.Wait()
}

// Denied reports whether sessionID carries a deny marker. An answer of "not
// denied" is cached in-process for streamDenyCacheTTL. A Redis error, or no
// answer within streamDenyLookupWait, fails open: the session is reported as
// not denied and the failure is logged at most once a minute.
func (d *StreamDeny) Denied(ctx context.Context, sessionID string) bool {
	if d == nil || sessionID == "" {
		return false
	}
	if denied, ok := d.cached(sessionID); ok {
		return denied
	}
	if ctx.Err() != nil {
		return false
	}
	wait := time.NewTimer(streamDenyLookupWait)
	defer wait.Stop()
	var denied bool
	var err error
	var asOf time.Time
	for answered := false; !answered; {
		read := d.reads.DoChan(sessionID, func() (any, error) {
			began := d.now()
			// Not the caller's context: a marker that arrives after the caller
			// stopped waiting refuses the next request.
			denied, err := d.lookup(context.WithoutCancel(ctx), sessionID, streamDenyBackgroundReadTimeout)
			return streamDenyAnswer{denied: denied, began: began}, err
		})
		select {
		case got := <-read:
			answer, _ := got.Val.(streamDenyAnswer)
			denied, err, asOf = answer.denied, got.Err, answer.began
			// The read may have begun before this request. Its "not denied"
			// counts for as long as a cached one would, and no longer.
			answered = denied || err != nil || d.now().Before(asOf.Add(streamDenyCacheTTL))
		case <-wait.C:
			err, answered = context.DeadlineExceeded, true
		case <-ctx.Done():
			// The caller went away mid-lookup, which says nothing about the
			// marker. Leave it uncached so the next request reads Redis.
			return false
		}
	}
	if err != nil && d.shouldWarn() {
		d.logger().WarnContext(ctx, "stream deny marker lookup failed; failing open",
			"component", "playback", "session", sessionID, "playback_session_id", sessionID, "error", err)
	}
	// A failed lookup is cached too, so a broken Redis costs one attempt per
	// session per window instead of one per request.
	if err != nil {
		asOf = d.now()
	}
	d.rememberAsOf(sessionID, denied, asOf)
	return denied
}

// learn records a marker found in Redis and ends the responses this process is
// writing for its session: one can have started while the lookup was failing
// open.
func (d *StreamDeny) learn(ctx context.Context, sessionID string) {
	d.remember(sessionID, true)
	d.cutOpen(ctx, d.openStreams(), sessionID, streamDenySignalRecheck)
}

// Lookup reads sessionID's marker from Redis and keeps the read failure. A
// writer that must not act on a session another replica has just stopped uses
// it: the cache can hold a "not denied" answer for up to streamDenyCacheTTL
// after the stop, so only a cached denial, which is final, answers without
// Redis. A nil store reports false.
func (d *StreamDeny) Lookup(ctx context.Context, sessionID string) (bool, error) {
	if d == nil || sessionID == "" {
		return false, nil
	}
	return d.lookup(ctx, sessionID, streamDenyReadTimeout)
}

func (d *StreamDeny) lookup(ctx context.Context, sessionID string, limit time.Duration) (bool, error) {
	if denied, _ := d.cached(sessionID); denied {
		return true, nil
	}
	lookupCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	err := d.client.Get(lookupCtx, StreamDenyKey(sessionID)).Err()
	switch {
	case err == nil:
		d.learn(ctx, sessionID)
		return true, nil
	case errors.Is(err, redis.Nil):
		return false, nil
	default:
		return false, err
	}
}

// LookupMany is Lookup for many ids at once, in batched reads: it returns
// the ids that are denied, those this process already knows of first. An error
// means some markers could not be read, and then no id is reported. A nil
// store reports none. A read the caller stopped waiting for carries on, so a
// proxy that asks again learns of a stop however slowly Redis answered.
func (d *StreamDeny) LookupMany(ctx context.Context, ids []string) ([]string, error) {
	if d == nil {
		return nil, nil
	}
	type answer struct {
		denied []string
		err    error
	}
	read := make(chan answer, 1)
	go func() {
		denied, err := d.lookupMany(context.WithoutCancel(ctx), ids, streamDenyBackgroundReadTimeout)
		read <- answer{denied, err}
	}()
	wait := time.NewTimer(streamDenyReadTimeout)
	defer wait.Stop()
	select {
	case got := <-read:
		return got.denied, got.err
	case <-wait.C:
		return nil, context.DeadlineExceeded
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (d *StreamDeny) lookupMany(ctx context.Context, ids []string, limit time.Duration) ([]string, error) {
	var denied, unknown []string
	for _, id := range ids {
		if known, _ := d.cached(id); known {
			d.cutOpen(ctx, d.openStreams(), id, streamDenySignalRecheck)
			denied = append(denied, id)
		} else {
			unknown = append(unknown, id)
		}
	}
	// The batches run at once under one limit, so a slow Redis costs a long
	// list one round trip.
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	found := make([][]string, (len(unknown)+streamDenyRecheckBatch-1)/streamDenyRecheckBatch)
	var reads errgroup.Group
	for n := range found {
		batch := unknown[n*streamDenyRecheckBatch : min(len(unknown), (n+1)*streamDenyRecheckBatch)]
		reads.Go(func() error {
			keys := make([]string, len(batch))
			for i, id := range batch {
				keys[i] = StreamDenyKey(id)
			}
			values, err := d.client.MGet(ctx, keys...).Result()
			if err != nil {
				return err
			}
			for i, value := range values {
				if value != nil && i < len(batch) && batch[i] != "" {
					d.learn(ctx, batch[i])
					found[n] = append(found[n], batch[i])
				}
			}
			return nil
		})
	}
	if err := reads.Wait(); err != nil {
		return nil, err
	}
	return append(denied, slices.Concat(found...)...), nil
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
	d.rememberAsOf(sessionID, denied, d.now())
}

// rememberAsOf caches an answer that was read no earlier than asOf.
func (d *StreamDeny) rememberAsOf(sessionID string, denied bool, asOf time.Time) {
	now := d.now()
	d.mu.Lock()
	defer d.mu.Unlock()
	held, holds := d.cache[sessionID]
	if !denied && holds && held.denied && now.Before(held.expires) {
		// A denial is final. A lookup that found no marker was in flight when
		// the deny landed, or the marker is still being written.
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
	if len(d.cache) >= streamDenyCacheMax && !denied && !holds {
		return
	}
	ttl := streamDenyCacheTTL
	if denied {
		ttl = MaxTokenTTL
		if len(d.cache) >= streamDenyKeepMax {
			ttl = streamDenyKeepMin
		}
	}
	expires := asOf.Add(ttl)
	if denied && held.denied && held.expires.After(expires) {
		expires = held.expires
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
