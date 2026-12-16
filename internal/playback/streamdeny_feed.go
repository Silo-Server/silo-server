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
// Redis pub/sub does not replay, so a node whose subscription was down when a
// notice went out never hears it. As the safety net, each node rereads the
// markers of the ids it has open responses for every streamDenyOpenRecheck,
// in one MGET per streamDenyRecheckBatch ids.
const (
	// streamDenyOpenRecheck is the longest an open response outlives a deny
	// whose notice this node missed.
	streamDenyOpenRecheck = 30 * time.Second
	// streamDenyRecheckBatch bounds one MGET of the recheck.
	streamDenyRecheckBatch = 512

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
}

// streamDenyNotice is the payload of a cache.EventStreamDenyNotice event.
type streamDenyNotice struct {
	IDs []string `json:"ids,omitempty"`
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
// still publishes, and the periodic recheck still runs, so its open responses
// end within streamDenyOpenRecheck of a deny.
func (d *StreamDeny) Follow(ctx context.Context, lane StreamDenyLane) error {
	if d == nil || lane.Message == nil || lane.Subscribe == nil {
		return nil
	}
	err := d.attach(ctx, lane)
	go d.run(ctx)
	return err
}

// attach is Follow without the loop that rereads the open responses'
// markers. Tests run that step themselves.
func (d *StreamDeny) attach(ctx context.Context, lane StreamDenyLane) error {
	d.mu.Lock()
	d.lane = &lane
	d.mu.Unlock()
	return lane.Subscribe(ctx, d.handleNotice)
}

func (d *StreamDeny) run(ctx context.Context) {
	recheck := time.NewTicker(streamDenyOpenRecheck)
	defer recheck.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-recheck.C:
			d.recheckOpen(ctx)
		}
	}
}

func (d *StreamDeny) wiring() (*OpenStreams, *StreamDenyLane) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.streams, d.lane
}

// notice returns the payload that announces the deny of ids.
func (d *StreamDeny) notice(ids ...string) string {
	// streamDenyNotice holds only strings.
	payload, _ := json.Marshal(streamDenyNotice{IDs: ids})
	return string(payload)
}

func (d *StreamDeny) handleNotice(payload string) {
	var notice streamDenyNotice
	if err := json.Unmarshal([]byte(payload), &notice); err != nil {
		return
	}
	streams, _ := d.wiring()
	for _, id := range notice.IDs {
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
			d.remember(batch[i], true)
			d.cutOpen(ctx, streams, batch[i], streamDenySignalRecheck)
		}
	}
}
