package playback

import (
	"context"
	"time"
)

// The signal that ended an open response, for the log.
const (
	streamDenySignalLocal   = "local"
	streamDenySignalRecheck = "recheck"
)

// WatchOpen rereads the markers of the responses this process is still
// writing every streamDenyOpenRecheck, until ctx ends, and ends those whose
// session or transport another server denied. A pass with no open response
// reads nothing. Call it once, after SetOpenStreams.
func (d *StreamDeny) WatchOpen(ctx context.Context) {
	if d == nil {
		return
	}
	go func() {
		ticker := time.NewTicker(streamDenyOpenRecheck)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				d.recheckOpen(ctx)
			}
		}
	}()
}

func (d *StreamDeny) openStreams() *OpenStreams {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.streams
}

// cutOpen ends the responses this process is still writing for id.
func (d *StreamDeny) cutOpen(ctx context.Context, streams *OpenStreams, id, signal string) {
	if ended := streams.Cut(id); ended > 0 {
		d.logger().InfoContext(ctx, "ended open media responses of a denied playback session",
			"component", "playback", "session", id, "playback_session_id", id, "responses", ended, "signal", signal)
	}
}

// recheckOpen reads the marker of every id that has an open response, in
// batched reads, and ends the responses of those that are denied. A read
// that fails is logged and leaves the responses alone, like any other failed
// lookup.
func (d *StreamDeny) recheckOpen(ctx context.Context) {
	streams := d.openStreams()
	ids := streams.IDs()
	if len(ids) == 0 {
		return
	}
	denied, err := d.LookupMany(ctx, ids)
	if err != nil {
		if ctx.Err() == nil && d.shouldWarn() {
			d.logger().WarnContext(ctx, "stream deny marker recheck failed; open responses keep serving",
				"component", "playback", "error", err)
		}
		return
	}
	for _, id := range denied {
		d.cutOpen(ctx, streams, id, streamDenySignalRecheck)
	}
}
