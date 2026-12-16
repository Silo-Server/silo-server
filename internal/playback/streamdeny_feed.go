package playback

import (
	"context"
	"encoding/json"
	"time"
)

// Deny notices: how a deny reaches the nodes that did not write it.
//
// The marker is read when a request arrives, so by itself it cannot end a
// response that is already being written, and a node that serves one long
// direct-play or progressive response never looks at it again. The server
// that writes a marker therefore also publishes a notice on the event bus
// (cache.ChannelPlaybackRevoke), and every node that follows the channel ends
// its open responses for the ids the notice names (OpenStreams).
//
// A notice also replaces the cached "not denied" answer for each id it names,
// which is what lets the cache keep an answer for longer than one HLS segment
// (streamDenyFedCacheTTL) without a revocation waiting for it to expire.
//
// That only holds while every deny reaches the store as a notice, so a store
// keeps the long window only while it is fed (fedLocked): its own heartbeats
// come back, and it hears a heartbeat from every server that writes markers.
// Otherwise it keeps its cached answers for streamDenyCacheTTL, as a store
// without notices does, and rereads the markers of its open responses that
// often. What each check is for:
//
//   - Redis pub/sub does not replay, so a store whose subscription is down
//     hears nothing. Every store publishes a heartbeat, a notice that names
//     no id, every streamDenyBeatEvery, and counts as hearing the channel
//     only while its own heartbeats come back within streamDenyFeedGrace.
//   - A server can write markers without publishing notices: one on a build
//     from before the notices, or one whose Redis user may write keys and
//     not publish on the channel. Its markers show no gap in any sequence.
//     Servers that write markers say so in their heartbeats, and a store
//     compares the writers it hears with the subscribers of a channel that
//     every such server subscribes to on any build (StreamDenyLane), counted
//     every streamDenyWritersEvery. Fewer heard than subscribed, or a count
//     that fails, and the store is not fed.
//   - Notices are numbered per publishing store. A gap in a store's sequence
//     means a notice may have been lost in a blip too short for the
//     heartbeats to show. So does becoming fed again after not being fed.
//     Either way the follower stops answering from every "not denied" answer
//     it holds and rereads the markers of its open responses at once.
//
// What is left is bounded by streamDenyFedCacheTTL for cached answers and by
// streamDenyOpenRecheck for open responses: a notice lost with no sign at
// all, such as the last one a server published before it died while this
// node was reconnecting; a marker from a writer that publishes nothing and
// is not subscribed to the writers' channel; and, for
// streamDenyWritersEvery at most, a marker from such a writer that has only
// just subscribed.
const (
	// streamDenyOpenRecheck is the longest an open response outlives a deny
	// whose notice this node missed without noticing.
	streamDenyOpenRecheck = 30 * time.Second
	// streamDenyBeatEvery is how often a store publishes its heartbeat.
	streamDenyBeatEvery = 500 * time.Millisecond
	// streamDenyFeedGrace is how old the latest heartbeat heard from a store,
	// this one included, may be while it still counts: one heartbeat may go
	// missing. It stays under streamDenyCacheTTL, so a store whose
	// subscription died falls back to the short window before an answer it
	// read just before the outage is older than that window.
	streamDenyFeedGrace = 3 * streamDenyBeatEvery
	// streamDenyWritersEvery is how often a store counts the deny writers,
	// and streamDenyWritersStale how old a count may be before the store
	// stops trusting it.
	streamDenyWritersEvery = 5 * time.Second
	streamDenyWritersStale = 3 * streamDenyWritersEvery
	// streamDenySourceSilence is how long a publishing store's sequence is
	// remembered after its last notice, and streamDenySourcesMax how many
	// stores' sequences are tracked.
	streamDenySourceSilence = time.Minute
	streamDenySourcesMax    = 1024
	// streamDenyRecheckBatch bounds one MGET of the recheck.
	streamDenyRecheckBatch = 512
	// streamDenyBeatTimeout bounds one heartbeat publish and one count of
	// the writers.
	streamDenyBeatTimeout = time.Second

	// The signal that ended an open response, for the log.
	streamDenySignalLocal   = "local"
	streamDenySignalNotice  = "notice"
	streamDenySignalRecheck = "recheck"
)

// StreamDenyLane is how a store's notices travel. A store publishes with its
// own Redis client, in the round trip that writes the marker, so the lane
// gives it the event bus's names and not a publish function.
type StreamDenyLane struct {
	// Channel is the Redis channel that carries the notices, and Message
	// returns the Redis message that carries one notice on it: the event
	// bus's channel name for this install and its envelope
	// (cache.RedisChannel, cache.EventMessage).
	Channel string
	Message func(payload string) string
	// Subscribe delivers the payload of every notice published on Channel
	// to handler, until ctx ends.
	Subscribe func(ctx context.Context, handler func(payload string)) error
	// Writer says that this process writes deny markers: it is an API
	// server. Its heartbeats then tell the other stores that its denies
	// come with notices.
	Writer bool
	// WriterChannel is a Redis channel that every process that writes deny
	// markers subscribes to, on any build, and that no other process does.
	// Its subscriber count is how many writers a store has to hear a
	// heartbeat from before it trusts the notices. Empty never trusts them.
	WriterChannel string
}

// streamDenyNotice is the payload of a cache.EventStreamDenyNotice event.
// Source and Seq number the notices of one publishing store, so a follower
// can tell that it missed one. At is when the store published it, as the time
// since that store was built, which only the publisher reads back. Writer
// marks a store that writes deny markers. A notice that names no id is a
// heartbeat.
type streamDenyNotice struct {
	Source string   `json:"src"`
	Seq    uint64   `json:"seq"`
	At     int64    `json:"at"`
	Writer bool     `json:"w,omitempty"`
	IDs    []string `json:"ids,omitempty"`
}

type streamDenySource struct {
	seq    uint64
	heard  time.Time
	writer bool
}

// SetOpenStreams installs the open responses a deny ends, here and on a
// notice from another node. Call it during construction, before the store
// serves requests. A nil registry, the default, ends none.
func (d *StreamDeny) SetOpenStreams(streams *OpenStreams) {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.streams = streams
	d.mu.Unlock()
}

// Follow publishes this store's denies on lane and applies the ones other
// nodes publish there, until ctx ends. Call it once, during construction. A
// store that follows nothing still writes and reads markers, as before.
//
// A subscription that fails is returned for the caller to report. The store
// still publishes, never counts as fed, and so keeps the short cache window
// and rereads the markers of its open responses that often.
func (d *StreamDeny) Follow(ctx context.Context, lane StreamDenyLane) error {
	if d == nil || lane.Message == nil || lane.Subscribe == nil {
		return nil
	}
	err := d.attach(ctx, lane)
	go d.run(ctx)
	return err
}

// attach is Follow without the loop that publishes the heartbeat, counts the
// writers and rereads the open responses' markers. Tests run those steps on
// their own clock.
func (d *StreamDeny) attach(ctx context.Context, lane StreamDenyLane) error {
	d.mu.Lock()
	d.lane = &lane
	d.mu.Unlock()
	return lane.Subscribe(ctx, d.handleNotice)
}

// Fed reports whether the store trusts the deny notices now, and so keeps
// its cached lookups for the long window. A nil store is never fed.
func (d *StreamDeny) Fed() bool {
	if d == nil {
		return false
	}
	now, elapsed := d.now(), d.elapsed()
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.fedLocked(now, elapsed)
}

func (d *StreamDeny) run(ctx context.Context) {
	beat := time.NewTicker(streamDenyBeatEvery)
	defer beat.Stop()
	wasFed := false
	d.countWriters(ctx)
	lastCount := d.now()
	lastRecheck := lastCount
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.recheck:
			d.recheckOpen(ctx)
			lastRecheck = d.now()
		case <-beat.C:
			d.beat(ctx)
			now := d.now()
			if now.Sub(lastCount) >= streamDenyWritersEvery {
				d.countWriters(ctx)
				lastCount = now
			}
			fed := d.Fed()
			if fed != wasFed {
				wasFed = fed
				d.logFeed(ctx, fed)
			}
			every := streamDenyCacheTTL
			if fed {
				every = streamDenyOpenRecheck
			}
			if now.Sub(lastRecheck) >= every {
				d.recheckOpen(ctx)
				lastRecheck = now
			}
		}
	}
}

func (d *StreamDeny) logFeed(ctx context.Context, fed bool) {
	if fed {
		d.logger().InfoContext(ctx, "stream deny notices arriving from every writer; a deny overrides cached lookups at once",
			"component", "playback", "cache_window", streamDenyFedCacheTTL.String())
		return
	}
	now := d.now()
	d.mu.Lock()
	heard, writers, counted := d.writersHeardLocked(now), d.writers, d.writersKnown
	d.mu.Unlock()
	d.logger().WarnContext(ctx, "stream deny notices are not arriving from every writer; cached lookups fall back to the short window",
		"component", "playback", "cache_window", streamDenyCacheTTL.String(),
		"writers_heard", heard, "writers_subscribed", writers, "writers_counted", counted)
}

func (d *StreamDeny) wiring() (*OpenStreams, *StreamDenyLane) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.streams, d.lane
}

// notice returns the payload of this store's next notice, which announces
// the deny of ids, or is a heartbeat when there are none. Its number is
// taken here and not when it is sent, so no lock is held across the network.
// Two notices sent at once can then arrive out of order, which a follower
// reads as a gap: a reread it did not need, never a notice it missed. A
// notice that is never sent leaves a gap too, which is the point.
func (d *StreamDeny) notice(lane *StreamDenyLane, ids ...string) string {
	// streamDenyNotice holds only strings, numbers and a flag.
	payload, _ := json.Marshal(streamDenyNotice{
		Source: d.source, Seq: d.sequence.Add(1), At: int64(d.elapsed()), Writer: lane.Writer, IDs: ids,
	})
	return string(payload)
}

// beat publishes this store's heartbeat. Hearing it back is what tells the
// store that notices published now reach it, and hearing a writer's is what
// tells every store that the writer's denies come with notices.
func (d *StreamDeny) beat(ctx context.Context) {
	_, lane := d.wiring()
	if lane == nil {
		return
	}
	publishCtx, cancel := context.WithTimeout(ctx, streamDenyBeatTimeout)
	defer cancel()
	err := d.client.Publish(publishCtx, lane.Channel, lane.Message(d.notice(lane))).Err()
	if err != nil && ctx.Err() == nil && d.shouldWarn() {
		d.logger().WarnContext(ctx, "stream deny heartbeat not published; cached lookups fall back to the short window",
			"component", "playback", "error", err)
	}
}

// countWriters counts the processes that write deny markers: the subscribers
// of the lane's writers' channel. A count that fails leaves the store unfed
// until one succeeds.
func (d *StreamDeny) countWriters(ctx context.Context) {
	_, lane := d.wiring()
	if lane == nil {
		return
	}
	writers, counted := 0, false
	if lane.WriterChannel != "" {
		countCtx, cancel := context.WithTimeout(ctx, streamDenyBeatTimeout)
		counts, err := d.client.PubSubNumSub(countCtx, lane.WriterChannel).Result()
		cancel()
		switch {
		case err == nil:
			writers, counted = int(counts[lane.WriterChannel]), true
		case ctx.Err() == nil && d.shouldWarn():
			d.logger().WarnContext(ctx, "stream deny writers not counted; cached lookups fall back to the short window",
				"component", "playback", "error", err)
		}
	}
	d.feedChanged(func(now time.Time) bool {
		d.writers, d.writersKnown, d.writersAt = writers, counted, now
		return false
	})
}

// feedChanged applies change, which alters what fedLocked reads and reports
// whether it saw that a notice went missing. When one did, or when the change
// makes a store fed that was not, every "not denied" answer read so far is
// given up and the open responses' markers are reread: a notice may have
// been lost while the store could not tell.
//
// Only a change can make a store fed, so comparing the moments before and
// after it sees every such turn once. A store that is not fed after the
// change either, such as one whose heartbeats all arrive late, gives up
// nothing: its answers are already on the short window.
func (d *StreamDeny) feedChanged(change func(now time.Time) (missed bool)) {
	now, elapsed := d.now(), d.elapsed()
	d.mu.Lock()
	wasFed := d.fedLocked(now, elapsed)
	missed := change(now)
	if !wasFed && d.fedLocked(now, elapsed) {
		missed = true
	}
	if missed {
		d.epoch++
	}
	d.mu.Unlock()
	if missed {
		select {
		case d.recheck <- struct{}{}:
		default:
		}
	}
}

// fedLocked reports whether every deny written until a moment ago has
// reached this store as a notice.
//
// The store's own notices must be coming back: the latest that did was
// published within streamDenyFeedGrace. Dating it by its publish and not
// its arrival also catches a subscription that delivers late. And every
// process that writes markers must be publishing: the writers heard within
// the grace are at least as many as the writers' channel had subscribers at
// a recent count, and at least one.
func (d *StreamDeny) fedLocked(now time.Time, elapsed time.Duration) bool {
	if !d.heardAnySelf {
		return false
	}
	if age := elapsed - d.heardSelf; age < 0 || age > streamDenyFeedGrace {
		return false
	}
	if !d.writersKnown || now.Sub(d.writersAt) > streamDenyWritersStale {
		return false
	}
	return d.writersHeardLocked(now) >= max(d.writers, 1)
}

func (d *StreamDeny) writersHeardLocked(now time.Time) int {
	heard := 0
	for _, source := range d.sources {
		if source.writer && now.Sub(source.heard) <= streamDenyFeedGrace {
			heard++
		}
	}
	return heard
}

// heardLocked records a notice's publisher and sequence and reports whether
// a notice from the same store went missing before it. A store first heard
// past its first notice counts: this follower was subscribed, or it holds no
// answers yet.
func (d *StreamDeny) heardLocked(notice streamDenyNotice, now time.Time) (missed bool) {
	last, known := d.sources[notice.Source]
	if !known && len(d.sources) >= streamDenySourcesMax {
		for source, other := range d.sources {
			if now.Sub(other.heard) >= streamDenySourceSilence {
				delete(d.sources, source)
			}
		}
		if len(d.sources) >= streamDenySourcesMax {
			// More publishers than are tracked: this one's gaps go unseen
			// and it never counts as a writer, which leaves the store unfed.
			return false
		}
	}
	missed = notice.Seq > last.seq+1
	last.seq = max(last.seq, notice.Seq)
	last.heard, last.writer = now, notice.Writer
	d.sources[notice.Source] = last
	return missed
}

func (d *StreamDeny) handleNotice(payload string) {
	var notice streamDenyNotice
	if err := json.Unmarshal([]byte(payload), &notice); err != nil || notice.Source == "" {
		return
	}
	d.feedChanged(func(now time.Time) bool {
		missed := d.heardLocked(notice, now)
		if published := time.Duration(notice.At); notice.Source == d.source && (!d.heardAnySelf || published > d.heardSelf) {
			d.heardSelf, d.heardAnySelf = published, true
		}
		return missed
	})
	streams, _ := d.wiring()
	for _, id := range notice.IDs {
		if id == "" {
			continue
		}
		d.rememberDenied(id)
		d.cutOpen(context.Background(), streams, id, streamDenySignalNotice)
	}
}

// cutOpen ends the responses this process is still writing for id.
func (d *StreamDeny) cutOpen(ctx context.Context, streams *OpenStreams, id, signal string) {
	if ended := streams.Cut(id); ended > 0 {
		d.logger().InfoContext(ctx, "ended open media responses of a denied playback session",
			"component", "playback", "session", id, "playback_session_id", id, "responses", ended, "signal", signal)
	}
}

// recheckOpen reads the marker of every id that has an open response and
// ends the responses of those that are denied. A read that fails is logged
// and leaves the responses alone, like any other failed lookup.
func (d *StreamDeny) recheckOpen(ctx context.Context) {
	streams, _ := d.wiring()
	ids := streams.IDs()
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
			if ctx.Err() == nil && d.shouldWarn() {
				d.logger().WarnContext(ctx, "stream deny marker recheck failed; open responses keep serving",
					"component", "playback", "error", err)
			}
			return
		}
		for i, value := range values {
			if value == nil || i >= len(batch) {
				continue
			}
			d.rememberDenied(batch[i])
			d.cutOpen(ctx, streams, batch[i], streamDenySignalRecheck)
		}
	}
}
