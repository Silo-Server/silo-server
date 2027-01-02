package hub

import (
	"log/slog"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// A channel whose packager failed rests before it is started again: a
// stream that keeps failing would otherwise cost a provider connection and
// an FFmpeg start on every tune, by every viewer who tries again at once.
//
// A failure is a rendition that ended with livetv.ErrPackagerFailed, a
// start whose source sent nothing that can be played
// (livetv.ErrStreamUnreadable), a stream that changed past the replan limit,
// or a rendition that restarted past MaxEpochsPerHour (a stream that fails
// slowly enough to stay under the packager's own restart budget, for ever).
// An epoch that a redial of the feed explains is not counted: a source that
// drops and comes back is the feeder's to bound, and the channel still plays.
// A copy the packager finds unsafe is planned again as a transcode and counts
// as nothing. A conversion this server cannot do as fast as the channel comes
// (livetv.ErrConversionTooSlow) counts, and may work once the server has less
// to do. After a failure, a new start of the channel is refused, before
// anything is claimed, for a period that
// doubles with each failure: CooldownBase, then twice that, up to
// CooldownMax. The count is forgotten after CooldownForget without a
// failure. A successful refresh of the channel's source after the failure
// clears it at once: the administrator or the schedule read the source
// again, and its stream may well have changed.
//
// An ingest that is running when another viewer joins is joined as usual:
// the cooldown refuses only what would start the channel.
const (
	CooldownBase   = 30 * time.Second
	CooldownMax    = 10 * time.Minute
	CooldownForget = 30 * time.Minute
	// MaxEpochsPerHour is how many times a rendition may start a new epoch
	// (a restart of its packager) in an hour, beyond those its feed's
	// redials explain, before its ingest ends as a packager failure.
	MaxEpochsPerHour = 20
	// epochCheckEvery is how often a running ingest's epochs are counted.
	epochCheckEvery = 30 * time.Second
)

// restKey names one output of a channel. That is what rests, so that a conversion
// that fails never keeps out a player that takes the stream as it is, and what a
// gap was measured by (known.go). A source that sent nothing to play rests the
// channel for everyone (wholeChannel).
type restKey struct {
	channelID string
	output    livetv.Output
}

const wholeChannel livetv.Output = ""

// cooldown is one output's record of failures.
type cooldown struct {
	failures int
	last     time.Time
	until    time.Time
	// resting is set while a rest has not been seen over, so that its end
	// is logged once; sourceID is the channel's source, for that line.
	resting  bool
	sourceID string
	// reason is why it last failed.
	reason livetv.RestReason
	// revision is the source's revision at that failure: an edit since
	// ends the rest.
	revision int64
}

// refreshedSince reports a refresh of the source that worked after the
// rest's failure.
func refreshedSince(c *cooldown, source livetv.Source) bool {
	return source.Status == livetv.SourceOK && source.LastRefreshAt != nil && source.LastRefreshAt.After(c.last)
}

// restLifted reports whether a rest is over by what was done to its source
// since the failure: a refresh that worked, or an edit (its revision moved
// past the one the failure saw; a read taken before that edit is older).
// A source that was fixed is tried at once.
func restLifted(c *cooldown, source livetv.Source) bool {
	return refreshedSince(c, source) || source.Revision > c.revision
}

// CooldownError refuses a start of a channel that is resting after it
// failed. It is livetv.ErrUpstreamUnavailable to every caller, a
// 503 to try again, and says when (RetryAfter); but see Reason.
type CooldownError struct {
	Until time.Time
	// After is how long the rest had to go when the start was refused.
	After time.Duration
	// Reason is why the channel rests. A rest after a repeating clip is
	// livetv.ErrRepeatingClip to callers, and one after a conversion that was
	// too slow livetv.ErrConversionTooSlow, so the refusal says why.
	Reason livetv.RestReason
	// whole is a rest of the channel, not of one of its outputs.
	whole bool
}

func (e *CooldownError) Error() string {
	why := "after it failed"
	switch e.Reason {
	case livetv.RestRepeatingClip:
		why = "after it failed, and its source looks to be sending a repeating clip"
	case livetv.RestTooSlow:
		why = "after this server could not convert it as fast as it comes"
	}
	return "livetv: channel resting " + why + ", until " + e.Until.UTC().Format(time.RFC3339)
}

func (e *CooldownError) Unwrap() error {
	switch e.Reason {
	case livetv.RestRepeatingClip:
		return livetv.ErrRepeatingClip
	case livetv.RestTooSlow:
		return livetv.ErrConversionTooSlow
	}
	return livetv.ErrUpstreamUnavailable
}

// RetryAfter is how long until the channel may be started again, a second
// at least.
func (e *CooldownError) RetryAfter() time.Duration { return max(e.After, time.Second) }

// failedLocked records a failure of the channel, and why, logs the rest it
// begins, and answers when that rest ends.
func (h *Hub) failedLocked(key restKey, sourceID string, reason livetv.RestReason, revision int64) time.Time {
	channelID := key.channelID
	now := h.cfg.Now()
	for id, c := range h.cooldowns {
		if now.Sub(c.last) > CooldownForget {
			if c.resting {
				// Over long since, and not seen over by a start: logged
				// over now, not lost.
				h.restOverLocked(c.sourceID, id.channelID)
			}
			delete(h.cooldowns, id)
		}
	}
	c := h.cooldowns[key]
	if c == nil {
		c = &cooldown{}
		h.cooldowns[key] = c
	}
	c.failures++
	c.last = now
	period := h.cfg.CooldownBase << min(c.failures-1, 16)
	c.until = now.Add(min(period, h.cfg.CooldownMax))
	c.resting, c.sourceID, c.reason, c.revision = true, sourceID, reason, revision
	failures, rest := c.failures, int(c.until.Sub(now).Seconds())
	h.logs = append(h.logs, func() {
		attrs := []any{"component", "tv", "source_id", sourceID, "channel_id", channelID, "failures", failures, "rest_seconds", rest}
		switch reason {
		case livetv.RestRepeatingClip:
			h.logger().Warn("a live channel rests: it failed, and its source looks to be sending a repeating clip, as an expired account or one at its connection limit often does",
				attrs...)
		case livetv.RestTooSlow:
			h.logger().Warn("a live channel's conversion rests: this server could not convert it as fast as it comes", attrs...)
		default:
			h.logger().Warn("a live channel rests after it failed", attrs...)
		}
	})
	return c.until
}

// coolingLocked refuses a start of a channel that is resting, unless its
// source was refreshed since the failure. info is the channel's stream, as far
// as it is known: a conversion that was too slow keeps nobody from a stream
// that is only copied now.
func (h *Hub) coolingLocked(key restKey, source livetv.Source, info livetv.StreamInfo) error {
	channelID, c := key.channelID, h.cooldowns[key]
	switch {
	case c == nil:
		return nil
	case restLifted(c, source):
		delete(h.cooldowns, key)
		refreshed := refreshedSince(c, source)
		switch {
		case !c.resting:
		case refreshed && !source.LastRefreshAt.Before(c.until), !refreshed && !h.cfg.Now().Before(c.until):
			// The rest had ended by time before the source was refreshed
			// or changed.
			h.restOverLocked(source.ID, channelID)
		case refreshed:
			sourceID := source.ID
			h.logs = append(h.logs, func() {
				h.logger().Info("a live channel's rest ended: its source was refreshed", "component", "tv", "source_id", sourceID,
					"channel_id", channelID)
			})
		default:
			sourceID := source.ID
			h.logs = append(h.logs, func() {
				h.logger().Info("a live channel's rest ended: its source was changed", "component", "tv", "source_id", sourceID,
					"channel_id", channelID)
			})
		}
		return nil
	case c.reason == livetv.RestTooSlow && h.onlyCopied(info):
		return nil
	case h.cfg.Now().Before(c.until):
		return &CooldownError{Until: c.until, After: c.until.Sub(h.cfg.Now()), Reason: c.reason, whole: key.output == wholeChannel}
	case c.resting:
		// Seen at the first start after it: a rest ends by time alone.
		c.resting = false
		h.restOverLocked(source.ID, channelID)
	}
	return nil
}

// onlyCopied reports a stream whose common output converts no video.
func (h *Hub) onlyCopied(info livetv.StreamInfo) bool {
	plan, err := h.cfg.Parts.Planner.Plan(info)
	return err == nil && !plan.Transcodes()
}

// restOverLocked queues the line of a rest that is over.
func (h *Hub) restOverLocked(sourceID, channelID string) {
	h.logs = append(h.logs, func() {
		h.logger().Info("a live channel's rest is over", "component", "tv", "source_id", sourceID, "channel_id", channelID)
	})
}

// takeLogsLocked hands over the rest lines made under h.mu, to be written
// once it is let go (writeLogs).
func (h *Hub) takeLogsLocked() []func() {
	logs := h.logs
	h.logs = nil
	return logs
}

func writeLogs(logs []func()) {
	for _, write := range logs {
		write()
	}
}

func (h *Hub) logger() *slog.Logger {
	if h.cfg.Logger != nil {
		return h.cfg.Logger
	}
	return slog.Default()
}
