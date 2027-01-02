package playback

import (
	"bytes"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

// Count a running software encoder from the launch attempt through Wait.
// A restart can replace a process and change its encoder.
var softwareEncoders atomic.Int64

func trackEncoder(opts TranscodeOpts, release func()) func() {
	if opts.AudioOnly || audiobookHLS(opts) || strings.EqualFold(opts.TargetCodecVideo, "copy") || isHardwareTranscodeBackend(opts.EffectiveEncoderHWAccel()) {
		return release
	}
	softwareEncoders.Add(1)
	return func() {
		softwareEncoders.Add(-1)
		release()
	}
}

// fastSoftwareSegment admits 1-segment startup for any fresh CPU encode once
// the opening segment (seg_S) completes at >= 1.33x realtime (elapsed <= 0.75 *
// firstSegDuration) and passes a non-empty / non-black byte floor, using the
// ramp timeline's expected opening duration rather than a hardcoded 2s window.
// Slower CPU encodes fall back to waiting for 2 segments (e.g. 0.5s+0.5s=1.0s
// or 0.25s+0.25s=0.5s under the geometric ramp).
// The caller holds s.mu and already checked for a fresh CPU encode.
func (s *TranscodeSession) fastSoftwareSegment(manifest []byte, _ int) bool {
	o := s.opts
	if s.restarting != nil || s.closing || s.segmentGeneration != 0 || s.inheritedManifest != nil ||
		o.Reconstructed || !o.FastStart || o.AudioOnly || audiobookHLS(o) ||
		strings.EqualFold(o.TargetCodecVideo, "copy") {
		return false
	}
	if bytes.Contains(manifest, []byte("#EXT-X-GAP")) {
		return false
	}
	timeline, err := parseManifestTimeline(manifest)
	if err != nil || len(timeline.entries) == 0 {
		return false
	}
	first := timeline.entries[0]
	if first.number != o.StartSegmentNumber || math.IsNaN(first.duration) || math.IsInf(first.duration, 0) || first.duration <= 0 {
		return false
	}
	_, expectedDur := newStartupTimeline(o).SegmentRange(first.number)
	if expectedDur <= 0 {
		expectedDur = float64(defaultSegmentDuration)
	}
	if first.duration < expectedDur*0.5 || first.duration > expectedDur*1.5+0.1 {
		return false
	}
	if !startupFilesReady(manifest, s.outputDir, 1) {
		return false
	}
	name := segmentFilename(first.number, o)
	info, err := os.Stat(filepath.Join(s.outputDir, name))
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
		return false
	}
	// Once admitted, the same segment must remain readable even if a new
	// viewer arrives or the clock advances before the next poll.
	if !s.servedEarly {
		elapsed := time.Since(s.generationStartedAt)
		// Allow a small fixed process-spawn + demux init allowance (50 ms) on
		// top of 0.75 * first.duration (capped at first.duration) so 0.25s/0.5s
		// ramped segments encoding well ahead of realtime are admitted at n=1
		// instead of waiting for a second segment.
		segDur := time.Duration(first.duration * float64(time.Second))
		maxElapsed := min(time.Duration(first.duration*0.75*float64(time.Second))+50*time.Millisecond, segDur)
		if elapsed < 0 || elapsed > maxElapsed {
			return false
		}
		// Reject nearly-empty / all-black opening stubs while still admitting
		// CRF-compressed dark intros and video-only sources.
		minBytes := max(int64(first.duration*4096), 1024)
		if info.Size() < minBytes {
			return false
		}
		s.servedEarly = true
	}
	return true
}
