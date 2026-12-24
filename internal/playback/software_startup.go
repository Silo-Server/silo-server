package playback

import (
	"bytes"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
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

// A fast downscale can start with one complete segment if it ran at
// least twice as fast as playback. A quiet opening alone says little
// about the cost of the next scene, so also check the source and load.
// The caller holds s.mu and already checked for a fresh CPU encode.
func (s *TranscodeSession) fastSoftwareSegment(manifest []byte, cpus int) bool {
	o := s.opts
	if s.restarting != nil || s.closing || s.segmentGeneration != 0 || s.inheritedManifest != nil ||
		o.Reconstructed || o.ExecutionMode == "transcode_node" || o.StartSegmentNumber != 0 || o.SeekSeconds != 0 {
		return false
	}
	// Once admitted, the same segment must remain readable even if a
	// new viewer arrives or the clock advances before the next poll.
	if !s.servedEarly {
		elapsed := time.Since(s.generationStartedAt)
		if elapsed < 0 || elapsed > time.Second || softwareEncoders.Load() > 1 || !lightSoftwareScale(o, cpus) {
			return false
		}
	}
	// Require the same file the synthetic VOD playlist names. A short
	// tail, gap or playlist inherited from a seek provides no lead.
	name := segmentFilename(0, o)
	if bytes.Count(manifest, []byte("#EXTINF:")) != 1 || bytes.Contains(manifest, []byte("#EXT-X-GAP")) ||
		bytes.Contains(manifest, []byte("#EXT-X-MAP:")) || !bytes.HasSuffix(bytes.TrimSpace(manifest), []byte("\n"+name)) {
		return false
	}
	timeline, err := parseManifestTimeline(manifest)
	if err != nil || timeline.mediaSequence != 0 || len(timeline.entries) != 1 {
		return false
	}
	first := timeline.entries[0]
	if first.number != 0 || math.IsNaN(first.duration) || math.Abs(first.duration-defaultSegmentDuration) > 0.1 {
		return false
	}
	info, err := os.Stat(filepath.Join(s.outputDir, name))
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return false
	}
	// A black opening can finish far ahead of a busy next scene.
	// Keep the normal lead unless this segment covered the AAC budget
	// plus at least a quarter of the requested video rate.
	_, audioKbps := ResolveAACOutputV3(o.TargetAudioChannels, o.TargetAudioBitrateKbps)
	minBytes := first.duration * 125 * (float64(audioKbps) + float64(o.TargetBitrateKbps)/4)
	if !s.servedEarly && float64(info.Size()) < minBytes {
		return false
	}
	s.servedEarly = true
	return true
}

func lightSoftwareScale(o TranscodeOpts, cpus int) bool {
	if cpus < 8 || o.AudioOnly || o.ToneMapMode != "" || o.SubtitleBurnIn || subtitleRenditionActive(o) ||
		o.EffectiveEncoderHWAccel() != HWAccelNone || o.TargetCodecVideo != transcodeCodecH264 ||
		o.TargetBitrateKbps < 1000 || !strings.EqualFold(o.TargetCodecAudio, "aac") ||
		o.SegmentDuration != defaultSegmentDuration || !CanGenerateSyntheticManifest(o.TotalDuration, o.SegmentDuration) ||
		NormalizeTranscodePreset(o.TranscodePreset) != TranscodePresetBalanced || o.sdrCaps.siloScale != sdrCapYes ||
		!o.SourceVideoProgressive || !(o.SourceFrameRate > 0 && o.SourceFrameRate <= 30) || fspath.IsRelayed(o.InputPath) {
		return false
	}
	height, ok := scaleTargetHeight(o.TargetResolution)
	if !ok || height > 720 || height >= o.SourceVideoHeight || o.SourceVideoHeight > 1080 ||
		o.SourceVideoWidth <= 0 || o.SourceVideoWidth > 1920 {
		return false
	}
	return knownScaleProfile(o)
}
