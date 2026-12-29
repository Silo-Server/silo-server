package hub

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// What a channel's stream is, is only known once its feed is up: too late
// to keep the channel a switch had to close first. So the hub remembers the
// stream each channel last had. A channel known to need a transcode is
// refused, when it is to be refused, before anything is closed or dialed.

// knownFor is how long a channel's stream is remembered, as long as the
// planner remembers a copy that proved unsafe. An account refused by a stale
// memory is asked to dial again after it at the latest.
const knownFor = time.Hour

// tooLargeFor is how long a stream that was too large to convert is refused
// without asking the packager again. It is short: an administrator may have
// given the server an encoder or a worker since.
const tooLargeFor = 10 * time.Minute

// maxKnown bounds the channels remembered; past it the memory starts again.
const maxKnown = 4096

type knownStream struct {
	info livetv.StreamInfo
	at   time.Time
	// revision is the source's when the stream was seen: an edited source,
	// or one refreshed since, may give the channel another stream.
	revision int64
	// hevcBitrate is what the copy of its H.265 was last measured at, 0 when
	// never: a player that takes less is given the common output.
	hevcBitrate int64
	// tooLarge is when the stream last was livetv.ErrTooLargeToConvert.
	tooLarge time.Time
}

func (h *Hub) rememberLocked(in *ingest) {
	held := h.known[in.channelID]
	if held.at.IsZero() && len(h.known) >= maxKnown {
		clear(h.known)
	}
	if !sameVideo(held.info, in.latest) {
		held.hevcBitrate, held.tooLarge = 0, time.Time{}
	}
	held.info, held.at, held.revision = in.latest, h.cfg.Now(), in.source.Revision
	h.known[in.channelID] = held
}

// sameVideo reports two finds of a channel with the same video, which is what a
// copy's rate and a conversion's size are about. The audio's details are not
// always waited for (livetv.FeedTarget.Enough).
func sameVideo(a, b livetv.StreamInfo) bool {
	for _, info := range []*livetv.StreamInfo{&a, &b} {
		info.AudioChannels, info.AudioSampleRate, info.AudioProfile, info.AudioCoreProfile = 0, 0, "", ""
	}
	return a == b
}

func (h *Hub) rememberRateLocked(in *ingest, bitrate int64) {
	held := h.known[in.channelID]
	held.hevcBitrate = bitrate
	h.known[in.channelID] = held
}

func (h *Hub) rememberTooLarge(in *ingest) {
	h.mu.Lock()
	defer h.mu.Unlock()
	held := h.known[in.channelID]
	held.tooLarge = h.cfg.Now()
	h.known[in.channelID] = held
}

// expectedLocked is the output a join would be given, by what its channel's
// stream was last: the common one for a channel not seen yet.
func (h *Hub) expectedLocked(req livetv.JoinRequest, source livetv.Source) livetv.Output {
	known, held := h.known[req.ChannelID]
	if !held {
		return livetv.OutputCommon
	}
	kind, _ := h.wants(known.info, req.Capabilities, known.hevcBitrate)
	if kind == livetv.OutputHEVC && h.hevcRestLocked(req.ChannelID, source) != nil {
		return livetv.OutputCommon
	}
	return kind
}

// notGivenHEVC is why a join is not given the channel's H.265 copy, by what the
// stream was last; "" when it is, or there is none.
func (h *Hub) notGivenHEVC(req livetv.JoinRequest) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	known := h.known[req.ChannelID]
	_, why := h.wants(known.info, req.Capabilities, known.hevcBitrate)
	return why
}

// hevcRest is the rest of the channel's H.265 copy, for a join that would be given
// it but for that; nil for any other. A join that is given nothing else comes back
// for it.
func (h *Hub) hevcRest(ctx context.Context, req livetv.JoinRequest) *CooldownError {
	h.mu.Lock()
	known := h.known[req.ChannelID]
	kind, _ := h.wants(known.info, req.Capabilities, known.hevcBitrate)
	h.mu.Unlock()
	if kind != livetv.OutputHEVC {
		return nil
	}
	source, err := h.cfg.Parts.Sources.GetPlaybackSource(ctx, req.SourceID)
	if err != nil {
		return nil // the refusal stands
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	rest := h.hevcRestLocked(req.ChannelID, source)
	if whole := h.restOfLocked(restKey{req.ChannelID, wholeChannel}, source); rest != nil && whole != nil && whole.Until.After(rest.Until) {
		return whole
	}
	return rest
}

// mayTranscode refuses a join whose channel is known to need a transcode
// that the server or the account may not start now.
func (h *Hub) mayTranscode(ctx context.Context, req livetv.JoinRequest, source livetv.Source) error {
	h.mu.Lock()
	known, held := h.known[req.ChannelID]
	expected := h.expectedLocked(req, source)
	h.mu.Unlock()
	stale := h.cfg.Now().Sub(known.at) > knownFor || known.revision != source.Revision ||
		(source.LastRefreshAt != nil && source.LastRefreshAt.After(known.at))
	if !held || stale || expected != livetv.OutputCommon || req.Capabilities.TakesDirect(known.info) {
		return nil
	}
	plan, err := h.cfg.Parts.Planner.Plan(known.info)
	if err != nil || !plan.Transcodes() {
		return nil //nolint:nilerr // a stream that cannot be planned is the start's to find out
	}
	if err := h.mayConvert(ctx, known.info, plan); err != nil {
		return err
	}
	if h.cfg.TranscodeCapacity != nil && h.cfg.TranscodeCapacity() <= 0 {
		return &livetv.LimitError{Scope: livetv.LimitConversionOff}
	}
	if h.cfg.Now().Sub(known.tooLarge) < tooLargeFor {
		return livetv.ErrTooLargeToConvert
	}
	if req.MayTranscode == nil {
		return nil
	}
	return req.MayTranscode(ctx)
}

// mayConvertTimeout bounds one question to Config.MayConvert, which reads
// settings: a database connection that hangs must not hold a start, or a running
// channel that changes its plan.
const mayConvertTimeout = 2 * time.Second

// mayConvert asks Config.MayConvert.
func (h *Hub) mayConvert(ctx context.Context, info livetv.StreamInfo, plan livetv.RenditionPlan) error {
	if h.cfg.MayConvert == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, mayConvertTimeout)
	defer cancel()
	return h.cfg.MayConvert(ctx, info, plan)
}

// unevenGap is the gap from which a channel's end says how it arrived.
const unevenGap = livetv.UnevenGap

// knownGap is the longest gap in how the channel arrives that one of its outputs
// has to reckon with, 0 when none is known: what a copy found and is still remembered, or
// has found by now when one runs. A conversion reckons with what conversions found
// as well. The copy does not, for a conversion too slow for its channel leaves
// gaps of its own, and a player of the copy would wait for nothing.
func (h *Hub) knownGap(in *ingest, kind livetv.Output) time.Duration {
	h.mu.Lock()
	gap := h.freshGapLocked(restKey{in.channelID, livetv.OutputHEVC}).Gap
	var copied livetv.Rendition
	if kind != livetv.OutputHEVC {
		gap = max(gap, h.freshGapLocked(restKey{in.channelID, kind}).Gap)
		if o := in.outputs[livetv.OutputHEVC]; o != nil && !o.ended {
			copied = o.rendition
		}
	}
	h.mu.Unlock()
	if copied != nil {
		// Asked without mu: a rendition has a lock of its own.
		_, stats, _ := livetv.ReportOf(copied)
		gap = max(gap, stats.Gap)
	}
	return gap
}

// How long a gap is remembered: two days, and twice as long each time the
// channel is found uneven again, up to a month. So a bad evening is soon
// forgotten, and a channel that is always sent this way is known when somebody
// comes back to it after weeks. One long gap that nothing has borne out yet is
// remembered for an hour, for whoever comes straight back: it may be the source's
// only one, or a hole in its sound that the packager waited out.
const (
	gapKnownOnce   = time.Hour
	gapKnownFor    = 48 * time.Hour
	gapKnownAtMost = 30 * 24 * time.Hour
	// gapCountsEvery is how far apart two finds have to be to count as two:
	// somebody going through the channels finds the same one again and again.
	gapCountsEvery = time.Hour
	// gapStoreLimit bounds a read or write of the kept gaps. A start does
	// without them rather than wait on a slow database.
	gapStoreLimit = time.Second
)

// GapStore keeps how unevenly channels arrive, so that a channel seen before
// starts with enough after a restart too, and what administrators set instead.
type GapStore interface {
	ChannelGaps(ctx context.Context, channelID string) ([]livetv.ChannelGap, error)
	// KeepChannelGap replaces what was kept of the output, and forgets it when
	// the gap is 0. One measured before what is kept changes nothing. A channel that is gone by now is no error.
	KeepChannelGap(ctx context.Context, channelID string, gap livetv.ChannelGap) error
	// FixedDelay is the distance from live an administrator set for the
	// channel, 0 for none.
	FixedDelay(ctx context.Context, channelID string) (time.Duration, error)
}

func (h *Hub) freshGapLocked(key restKey) livetv.ChannelGap {
	if seen := h.gaps[key]; h.cfg.Now().Before(seen.Until) {
		return seen
	}
	return livetv.ChannelGap{}
}

// learned is what is known of a channel after a run of one of its outputs was
// measured. What was measured for minutes stands, and an even channel is then
// one again. A shorter look may miss the longest gap, so what was known goes
// only step by step.
func learned(known livetv.ChannelGap, ran livetv.RenditionStats, now time.Time) livetv.ChannelGap {
	next := known
	next.At = now
	if ran.Gap < unevenGap {
		if next.Gap /= 2; ran.GapSure || next.Gap < unevenGap {
			return livetv.ChannelGap{Output: known.Output, At: now}
		}
		return next
	}
	next.Gap = ran.Gap
	if !ran.GapSure {
		next.Gap = max(ran.Gap, known.Gap*3/4)
	}
	if known.Gap == 0 && ran.GapFalls < 2 {
		next.Until = now.Add(gapKnownOnce)
		return next
	}
	if known.Times == 0 || now.Sub(known.CountedAt) >= gapCountsEvery {
		next.Times, next.CountedAt = known.Times+1, now
	}
	next.Until = now.Add(min(gapKnownFor<<min(next.Times-1, 4), gapKnownAtMost))
	return next
}

// recallGaps reads the channel's kept gaps when this hub has none of it yet.
func (h *Hub) recallGaps(ctx context.Context, channelID string) {
	h.mu.Lock()
	recalled := h.cfg.Gaps == nil || h.recalled[channelID]
	h.mu.Unlock()
	if recalled {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, gapStoreLimit)
	defer cancel()
	kept, err := h.cfg.Gaps.ChannelGaps(ctx, channelID)
	if err != nil {
		h.logger().WarnContext(ctx, "how a live channel arrives could not be read; it starts as one not seen before", "component", "tv", "channel_id", channelID, "error", err)
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.roomForGapsLocked()
	h.recalled[channelID] = true
	for _, gap := range kept {
		if key := (restKey{channelID, gap.Output}); h.gaps[key].At.Before(gap.At) {
			h.gaps[key] = gap
		}
	}
}

func (h *Hub) hasFixedDelay(ctx context.Context, channelID string) bool {
	if h.cfg.Gaps == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, gapStoreLimit)
	defer cancel()
	fixed, err := h.cfg.Gaps.FixedDelay(ctx, channelID)
	return err == nil && fixed > 0
}

func (h *Hub) roomForGapsLocked() {
	if len(h.gaps) >= maxKnown || len(h.recalled) >= maxKnown {
		clear(h.gaps)
		clear(h.recalled)
	}
}

// rememberGap keeps what a rendition of an output measured, for the channel's
// next start.
func (h *Hub) rememberGap(in *ingest, kind livetv.Output, ran livetv.Rendition) {
	_, stats, _ := livetv.ReportOf(ran)
	if stats.Gap <= 0 || errors.Is(ran.Err(), livetv.ErrConversionTooSlow) {
		return // it did not run long enough to say, or the gap is its own
	}
	if stats.Gap >= unevenGap {
		h.logger().Info("a live channel arrived unevenly", "component", "tv", "source_id", in.sourceID, "channel_id", in.channelID,
			"ingest", in.id, "gap_seconds", math.Round(stats.Gap.Seconds()*10)/10)
	}
	h.mu.Lock()
	key := restKey{in.channelID, kind}
	known := h.freshGapLocked(key)
	known.Output = kind
	next := learned(known, stats, h.cfg.Now())
	h.roomForGapsLocked()
	h.gaps[key] = next
	h.mu.Unlock()
	if h.cfg.Gaps == nil || known.Gap == 0 && next.Gap == 0 {
		return // an even channel has nothing to keep
	}
	h.running.Go(func() {
		ctx, cancel := context.WithTimeout(context.Background(), gapStoreLimit)
		defer cancel()
		if err := h.cfg.Gaps.KeepChannelGap(ctx, in.channelID, next); err != nil {
			h.logger().WarnContext(ctx, "how a live channel arrives could not be kept", "component", "tv", "channel_id", in.channelID, "error", err)
		}
	})
}
