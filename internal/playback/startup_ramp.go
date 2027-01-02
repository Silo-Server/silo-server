package playback

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

const (
	// StartupRampNone disables opening segment subdivision (uniform SegmentDuration grid).
	StartupRampNone = 0
	// StartupRampHalfSecond subdivides one SegmentDuration slot starting with [0.5, 0.5, 1.0, ...].
	StartupRampHalfSecond = 1
	// StartupRampQuarterSecond subdivides one SegmentDuration slot starting with [0.25, 0.25, 0.5, 1.0, ...].
	StartupRampQuarterSecond = 2
)

// startupTimeline is the single source of truth for an encoded HLS stream's
// segment numbering, per-segment durations, seek-to-segment mapping, and FFmpeg
// forced-keyframe expressions when a geometric opening ramp is active.
//
// When active at slot K (with ramp parts P_0, ..., P_{m-1} summing to segDur):
//   - segments 0 .. K-1 cover [0, K*segDur) in uniform segDur steps
//   - segments K .. K+m-1 cover [K*segDur, (K+1)*segDur) with durations P_0 .. P_{m-1}
//   - segments K+m .. cover [(K+1)*segDur, totalDuration) in uniform segDur steps
//
// Every segment before K keeps its uniform index; every segment from K+m onward
// shifts by ExtraSegments() == m-1.
type startupTimeline struct {
	segDur        int
	totalDuration float64
	mode          int
	slot          int
	parts         []float64
}

func rampPartsForMode(mode, segDur int) []float64 {
	if segDur < 2 {
		return nil
	}
	var parts []float64
	switch mode {
	case StartupRampHalfSecond:
		parts = []float64{0.5, 0.5, 1.0}
	case StartupRampQuarterSecond:
		parts = []float64{0.25, 0.25, 0.5, 1.0}
	default:
		return nil
	}
	if segDur > 2 {
		parts = append(parts, float64(segDur-2))
	}
	return parts
}

func newStartupTimeline(opts TranscodeOpts) startupTimeline {
	return buildStartupTimeline(opts.SegmentDuration, opts.TotalDuration, opts.StartupRampMode, opts.StartupRampSlot)
}

func newStartupTimelineFromRecipe(card RecipeCard) startupTimeline {
	return buildStartupTimeline(card.SegmentDuration, card.TotalDuration, card.StartupRampMode, card.StartupRampSlot)
}

func buildStartupTimeline(segDur int, totalDuration float64, mode, slot int) startupTimeline {
	if segDur <= 0 {
		segDur = defaultSegmentDuration
	}
	tl := startupTimeline{
		segDur:        segDur,
		totalDuration: totalDuration,
		mode:          mode,
		slot:          slot,
	}
	if mode == StartupRampNone || slot < 0 {
		return tl
	}
	parts := rampPartsForMode(mode, segDur)
	if len(parts) == 0 {
		return tl
	}
	if totalDuration > 0 {
		// Never subdivide a partial final slot or push the playlist past the
		// synthetic segment bound.
		if totalDuration < float64(slot+1)*float64(segDur) {
			return tl
		}
		if syntheticSegmentCount(totalDuration, segDur)+len(parts)-1 > maxSyntheticManifestSegments {
			return tl
		}
	}
	tl.parts = parts
	return tl
}

// selectStartupRamp chooses StartupRampMode and StartupRampSlot for a fresh
// live encoded HLS start, or preserves an already-configured ramp on restarts
// and reconstructions.
func selectStartupRamp(opts TranscodeOpts) (mode, slot int) {
	if opts.StartupRampMode != StartupRampNone {
		return opts.StartupRampMode, opts.StartupRampSlot
	}
	if !opts.FastStart || opts.Reconstructed ||
		strings.EqualFold(opts.TargetCodecVideo, "copy") ||
		opts.AudioOnly || audiobookHLS(opts) || opts.preparedFileEncode ||
		opts.SegmentDuration < 2 || opts.StartSegmentNumber < 0 ||
		!CanGenerateSyntheticManifest(opts.TotalDuration, opts.SegmentDuration) ||
		opts.TotalDuration <= float64(opts.SegmentDuration) {
		return StartupRampNone, 0
	}
	slot = opts.StartSegmentNumber
	if slot > 0 && math.Abs(opts.SeekSeconds-float64(slot*opts.SegmentDuration)) > 0.05 {
		return StartupRampNone, 0
	}
	if opts.TotalDuration < float64(slot+1)*float64(opts.SegmentDuration) {
		return StartupRampNone, 0
	}
	mode = StartupRampHalfSecond
	if opts.SourceFrameRate >= 48 {
		mode = StartupRampQuarterSecond
	}
	parts := rampPartsForMode(mode, opts.SegmentDuration)
	if len(parts) == 0 || syntheticSegmentCount(opts.TotalDuration, opts.SegmentDuration)+len(parts)-1 > maxSyntheticManifestSegments {
		return StartupRampNone, 0
	}
	return mode, slot
}

func (t startupTimeline) Active() bool {
	return len(t.parts) > 0
}

func (t startupTimeline) RampParts() []float64 {
	return t.parts
}

func (t startupTimeline) ExtraSegments() int {
	if len(t.parts) <= 1 {
		return 0
	}
	return len(t.parts) - 1
}

// RampEndSegment is the first uniform segment index after the subdivided ramp slot.
func (t startupTimeline) RampEndSegment() int {
	if !t.Active() {
		return 0
	}
	return t.slot + len(t.parts)
}

func (t startupTimeline) TotalSegmentCount() int {
	return syntheticSegmentCount(t.totalDuration, t.segDur) + t.ExtraSegments()
}

// SegmentRange returns the source-timeline start time and duration of segment segNum.
func (t startupTimeline) SegmentRange(segNum int) (start, dur float64) {
	if segNum < 0 {
		segNum = 0
	}
	totalDur := t.totalDuration
	if totalDur <= 0 {
		totalDur = float64(t.segDur)
	}
	totalCount := t.TotalSegmentCount()

	switch {
	case !t.Active() || segNum < t.slot:
		start = float64(segNum * t.segDur)
		dur = float64(t.segDur)
	case segNum < t.slot+len(t.parts):
		idx := segNum - t.slot
		start = float64(t.slot * t.segDur)
		for _, p := range t.parts[:idx] {
			start += p
		}
		dur = t.parts[idx]
		return start, dur
	default:
		uniformIdx := segNum - t.ExtraSegments()
		start = float64(uniformIdx * t.segDur)
		dur = float64(t.segDur)
	}

	if t.totalDuration > 0 && segNum == totalCount-1 {
		rem := totalDur - start
		if rem > 0 && rem < dur {
			dur = rem
		}
	}
	return start, dur
}

// SegmentAtTime returns the segment index containing positionSeconds.
func (t startupTimeline) SegmentAtTime(positionSeconds float64) int {
	if positionSeconds <= 0 {
		return 0
	}
	if !t.Active() {
		return int(positionSeconds / float64(t.segDur))
	}
	slotStart := float64(t.slot * t.segDur)
	slotEnd := float64((t.slot + 1) * t.segDur)
	if positionSeconds < slotStart {
		return int(positionSeconds / float64(t.segDur))
	}
	if positionSeconds < slotEnd {
		acc := slotStart
		for i, d := range t.parts {
			acc += d
			if positionSeconds < acc {
				return t.slot + i
			}
		}
		return t.slot + len(t.parts) - 1
	}
	uniformIdx := int(positionSeconds / float64(t.segDur))
	return uniformIdx + t.ExtraSegments()
}

// RampActiveForRun reports whether an FFmpeg run starting at startSeg emits
// any subdivided ramp segment.
func (t startupTimeline) RampActiveForRun(startSeg int) bool {
	return t.Active() && startSeg < t.slot+len(t.parts)
}

// HLSTimeForRun returns the -hls_time value for an FFmpeg run starting at startSeg.
func (t startupTimeline) HLSTimeForRun(startSeg int) string {
	if !t.RampActiveForRun(startSeg) {
		return strconv.Itoa(t.segDur)
	}
	if t.mode == StartupRampQuarterSecond {
		return "0.2"
	}
	return "0.4"
}

// PaddedGOPFrames pads the encoder's automatic GOP size above one full
// SegmentDuration when a short -hls_time is active so automatic GOP boundaries
// never trigger a stray IDR ahead of our forced keyframes.
func (t startupTimeline) PaddedGOPFrames(gop int) int {
	return gop + max(12, gop/2)
}

// ForceKeyFramesExpr returns FFmpeg's -force_key_frames expression for a run
// starting at startSeg so cuts match SegmentRange exactly.
func (t startupTimeline) ForceKeyFramesExpr(startSeg int) string {
	if !t.RampActiveForRun(startSeg) {
		return fmt.Sprintf("expr:gte(t,n_forced*%d)", t.segDur)
	}
	if startSeg == t.slot && t.segDur == 2 {
		switch t.mode {
		case StartupRampHalfSecond:
			return "expr:if(lt(n_forced,3),gte(t,n_forced*0.5),gte(t,(n_forced-2)*2))"
		case StartupRampQuarterSecond:
			return "expr:if(lt(n_forced,3),gte(t,n_forced*0.25),if(eq(n_forced,3),gte(t,1),gte(t,(n_forced-3)*2)))"
		}
	}
	if startSeg < t.slot {
		// Emit uniform segDur cuts up to slot, then ramp cuts at offset, then
		// uniform segDur cuts shifted by ExtraSegments. Constant expression size
		// regardless of how far before slot the run starts.
		nBefore := t.slot - startSeg
		offset := nBefore * t.segDur
		extra := t.ExtraSegments()
		afterRamp := fmt.Sprintf("gte(t,(n_forced-%d)*%d)", extra, t.segDur)
		rampExpr := buildOffsetRampExpr(nBefore, float64(offset), t.parts, afterRamp)
		return fmt.Sprintf("expr:if(lt(n_forced,%d),gte(t,n_forced*%d),%s)", nBefore, t.segDur, rampExpr)
	}
	// startSeg is within [slot, slot+len(parts)): build exact relative prefix cuts
	// for the remaining ramp parts, followed by uniform segDur segments.
	runStart, _ := t.SegmentRange(startSeg)
	rampEnd := t.slot + len(t.parts)
	remaining := rampEnd - startSeg
	baseAfter := float64((t.slot+1)*t.segDur) - runStart
	afterRamp := fmt.Sprintf("gte(t,%s+(n_forced-%d)*%d)", formatExprSeconds(baseAfter), remaining, t.segDur)
	cuts := make([]float64, remaining)
	for i := range remaining {
		segStart, _ := t.SegmentRange(startSeg + i)
		cuts[i] = segStart - runStart
	}
	return "expr:" + buildExactCutsExpr(0, cuts, afterRamp)
}

func buildOffsetRampExpr(startIdx int, offset float64, parts []float64, fallback string) string {
	cuts := make([]float64, len(parts))
	acc := offset
	for i, d := range parts {
		cuts[i] = acc
		acc += d
	}
	return buildExactCutsExpr(startIdx, cuts, fallback)
}

func buildExactCutsExpr(startIdx int, cuts []float64, fallback string) string {
	expr := fallback
	for i := len(cuts) - 1; i >= 0; i-- {
		expr = fmt.Sprintf("if(eq(n_forced,%d),gte(t,%s),%s)", startIdx+i, formatExprSeconds(cuts[i]), expr)
	}
	return expr
}

func formatExprSeconds(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}
