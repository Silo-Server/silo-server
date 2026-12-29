package playback

import (
	"context"
	"time"
)

const (
	// streamDenyRestoreTimeout bounds the reads of one Restore.
	streamDenyRestoreTimeout = 5 * time.Second
	// streamDenyRestoreWrites bounds the markers one Restore writes back, so
	// a Redis that came back empty is refilled over several calls.
	streamDenyRestoreWrites = streamDenyRecheckBatch
	// streamDenyRestoreLearn bounds the stops one Restore teaches this process,
	// which leaves the cache room for sessions that still play.
	streamDenyRestoreLearn = streamDenyKeepMax / 2
)

// Restore makes sure that the sessions in ids, newest stop first, are denied.
// The caller knows from the database that each was stopped for good. A session
// whose marker Redis does not hold, because the server that stopped it died
// before its write landed, is refused here at once and its marker is written
// again. While Redis cannot be read, the sessions are refused by this process
// alone. It reports whether Redis held every marker; until it does, the
// caller passes the same ids again.
func (d *StreamDeny) Restore(ctx context.Context, ids []string) bool {
	if d == nil {
		return true
	}
	readCtx, cancel := context.WithTimeout(ctx, streamDenyRestoreTimeout)
	defer cancel()
	complete := true
	learned, written := 0, 0
	for start := 0; start < len(ids); start += streamDenyRecheckBatch {
		batch := ids[start:min(len(ids), start+streamDenyRecheckBatch)]
		keys := make([]string, len(batch))
		for i, id := range batch {
			keys[i] = StreamDenyKey(id)
		}
		// Not lookupMany: a stop this process knows of can still lack its
		// marker.
		values, err := d.client.MGet(readCtx, keys...).Result()
		for i, id := range batch {
			if err == nil && values[i] != nil {
				continue
			}
			complete = false
			if learned < streamDenyRestoreLearn {
				learned++
				d.learn(ctx, id)
			}
			if err == nil && written < streamDenyRestoreWrites {
				written++
				d.startWrite(ctx, id)
			}
		}
	}
	if written > 0 {
		d.logger().InfoContext(ctx, "writing missing deny markers of stopped playback sessions again",
			"component", "playback", "sessions", written)
	}
	return complete
}
