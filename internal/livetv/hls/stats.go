package hls

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// A rendition's decision and how it runs (livetv.RenditionReporter): what the
// player's playback information, the admin stream list and the live history
// show. Kept under the rendition's mutex.

// speedSegments is how many of the newest segments the speed is measured over.
const speedSegments = 5

// renditionStats is what a rendition counts as it runs.
type renditionStats struct {
	decision livetv.Decision
	epochs   int
	causes   map[string]int
	segments int
	first    time.Duration
	rate     float64
	// gap is the most a run that had settled was measured to leave out, in
	// seconds (arrivals).
	gap float64
	// gapSure is a gap measured for arrivalsKept.
	gapSure bool
	// gapFalls is how often a run was seen to leave livetv.UnevenGap or more.
	gapFalls int
	// recent is the newest segments: when each was taken in, its length and
	// its size.
	recent []segmentSeen
}

type segmentSeen struct {
	at       time.Time
	duration float64
	size     int64
}

// decide makes the rendition's decision record: the stream, the plan it was
// given, and the reasons the planner gives for it.
func (r *rendition) decide() {
	d := livetv.Decision{Source: r.req.Info, Plan: r.req.Plan}
	if planner := r.p.cfg.Planner; planner != nil {
		plan, reasons, err := planner.Decide(r.req.Info)
		if d.Plan.Output() == livetv.OutputHEVC {
			plan, reasons, _ = planner.DecideHEVC(r.req.Info)
		}
		if err == nil && plan.VideoCopy == r.req.Plan.VideoCopy && plan.AudioCopy == r.req.Plan.AudioCopy {
			d.Reasons = reasons
			if !plan.VideoCopy && r.req.Plan.Height < plan.Height {
				// A worker's planner does not know what the hub's was told.
				video := len(planner.videoReasons(r.req.Info))
				d.Reasons = slices.Insert(d.Reasons, video, livetv.PlanReason{Code: livetv.ReasonTooSlow})
			}
		}
	}
	d.Scaled = !d.Plan.VideoCopy && d.Plan.Width > 0 && d.Source.Width > 0 && d.Plan.Width < d.Source.Width
	r.stats = renditionStats{decision: d, epochs: 1, causes: map[string]int{}}
	r.logDecision()
}

// logDecision says once, at info, what the rendition does with its stream and
// why. Ids and stream facts only: no source, host or address.
func (r *rendition) logDecision() {
	d := r.stats.decision
	in := d.Source
	codes := make([]string, 0, len(d.Reasons))
	for _, reason := range d.Reasons {
		code := string(reason.Code)
		if reason.Value != "" {
			code += "=" + reason.Value
		}
		codes = append(codes, code)
	}
	video := "copy"
	if !d.Plan.VideoCopy {
		video = "transcode h264 " + strconv.Itoa(d.Plan.Width) + "x" + strconv.Itoa(d.Plan.Height)
		if d.Plan.Deinterlace {
			video += " deinterlaced"
		}
		if d.Plan.ToneMap != "" {
			video += " tone mapped"
		}
	}
	audio := "none"
	switch {
	case d.Plan.AudioCodec == "":
	case d.Plan.AudioCopy:
		audio = "copy"
	default:
		audio = "transcode aac " + strconv.Itoa(max(d.Plan.AudioChannels, 2)) + "ch"
	}
	r.logger.InfoContext(context.WithoutCancel(r.ctx), "live rendition planned",
		"method", string(livetv.MethodOf(d.Plan)), "video", video, "audio", audio,
		"reasons", strings.Join(codes, ","),
		"input", in.Input, "video_codec", in.VideoCodec, "video_profile", in.VideoProfile, "video_level", in.VideoLevel,
		"size", strconv.Itoa(in.Width)+"x"+strconv.Itoa(in.Height), "frame_rate", in.FrameRate, "interlaced", in.Interlaced,
		"bit_depth", in.BitDepth, "chroma", string(in.Chroma),
		"audio_codec", in.AudioCodec, "audio_profile", in.AudioProfile, "audio_channels", in.AudioChannels,
		"audio_sample_rate", in.AudioSampleRate)
}

// epochCause names what ended an epoch, for the counts of restarts, which are
// limited here and by the hub. It is "" for an end that starts no other, and for
// those of a copy whose source lost pictures or was without sound: they
// have limits of their own (takeLoss, takeReturn), and a source with bad
// reception would otherwise use up the hour's restarts.
func epochCause(out outcome) string {
	switch out {
	case outDiscontinuity:
		return livetv.EpochClockJump
	case outProgramChanged:
		return livetv.EpochProgramChanged
	case outLapped:
		return livetv.EpochFellBehind
	case outTargetExceeded:
		return livetv.EpochSegmentTooLong
	case outSetsChanged:
		return livetv.EpochVideoChanged
	case outExited, outStalled:
		return livetv.EpochPackagerFailed
	}
	return ""
}

// countEpoch counts a new epoch begun after one that ended for cause.
func (r *rendition) countEpoch(cause string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stats.epochs++
	r.stats.causes[cause]++
}

// tookSegmentsLocked counts segments an epoch took in.
func (r *rendition) tookSegmentsLocked(ep *epochState, fresh []segment) {
	now := time.Now()
	if r.stats.segments == 0 && len(fresh) > 0 {
		r.stats.first = now.Sub(r.began)
	}
	for _, s := range fresh {
		r.stats.segments++
		r.stats.recent = append(r.stats.recent, segmentSeen{at: now, duration: s.duration, size: s.size})
	}
	if over := len(r.stats.recent) - (speedSegments + 1); over > 0 {
		r.stats.recent = r.stats.recent[over:]
	}
	if ep.rate > 0 {
		r.stats.rate = ep.rate
	}
	if ep.arrivals.settled(now) {
		gap := min(ep.arrivals.measured(), maxHoldGap)
		if now.Sub(ep.arrivals.began) >= arrivalsKept {
			// The channel as it is now. A single long gap has passed from
			// what counts, and the next start need not wait for it.
			r.stats.gap, r.stats.gapSure = gap, true
		} else {
			r.stats.gap = max(r.stats.gap, gap)
		}
		r.stats.gapFalls = max(r.stats.gapFalls, ep.arrivals.falls(livetv.UnevenGap.Seconds()))
	}
}

// Decision is livetv.RenditionReporter.Decision.
func (r *rendition) Decision() livetv.Decision {
	r.mu.Lock()
	defer r.mu.Unlock()
	d := r.stats.decision
	d.Reasons = append([]livetv.PlanReason(nil), d.Reasons...)
	return d
}

// Stats is livetv.RenditionReporter.Stats.
func (r *rendition) Stats() livetv.RenditionStats {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.stats
	out := livetv.RenditionStats{Epochs: st.epochs, EpochCauses: maps.Clone(st.causes), Segments: st.segments,
		FirstSegment: st.first, FrameRate: st.rate, Gap: seconds(st.gap), GapSure: st.gapSure, GapFalls: st.gapFalls}
	if n := len(st.recent); n >= 2 {
		// Media made between the first and the newest of the recent
		// segments, against the wall time between their arrival. Segments
		// arrive in bursts when FFmpeg has caught up, so a short span is
		// not measured.
		wall := st.recent[n-1].at.Sub(st.recent[0].at).Seconds()
		var media float64
		var bytes int64
		for _, s := range st.recent[1:] {
			media += s.duration
			bytes += s.size
		}
		if wall >= 1 && media > 0 {
			out.Speed = media / wall
			out.OutputBitrate = int64(float64(bytes*8) / media)
		}
	}
	if !st.decision.Plan.VideoCopy && out.Speed > 0 && st.rate > 0 {
		out.EncoderFPS = st.rate * out.Speed
	}
	return out
}
