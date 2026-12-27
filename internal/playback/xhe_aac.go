package playback

import (
	"bytes"
	"context"
	"log/slog"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/models"
)

// xHE-AAC (MPEG-D USAC, mp4a.40.42) shares its codec name with ordinary AAC
// in ffprobe and in every client's codec list, but needs its own decoder.
// Many devices that play AAC cannot play it, and FFmpeg decodes only part of
// it: a file that uses a coding tool FFmpeg lacks loses those frames, and
// FFmpeg still exits 0 with a full-length output that is mostly damaged.
const (
	// audioProfileXHEAAC is the profile ffprobe reports for it.
	audioProfileXHEAAC = "xHE-AAC"

	// audioDecodeProbeSeconds is the length of each sample. One is not
	// enough, because an intro can be coded with other tools than the speech
	// after it.
	audioDecodeProbeSeconds = 10
	// Decoding the samples takes well under a second. As for
	// dvRPUProbeTimeout, the timeout only covers a cold disk or mount.
	audioDecodeProbeTimeout = 6 * time.Second
	maxAudioDecodeProbes    = 4
	// ffmpegNotImplemented is FFmpeg's text for AVERROR_PATCHWELCOME, its
	// answer to a stream feature it knows of and has no decoder for. Damaged
	// data gets other errors, which say nothing about the rest of the file.
	ffmpegNotImplemented = "not yet implemented in ffmpeg"
)

func isXHEAACTrack(track models.AudioTrack) bool {
	return normalizeCodecV3(track.Codec) == audioCodecAACV3 && strings.EqualFold(strings.TrimSpace(track.Profile), audioProfileXHEAAC)
}

// deliveryRefusesSourceAudioV3 reports whether a delivery that accepts AAC
// rules out this source's AAC because it is xHE-AAC.
func deliveryRefusesSourceAudioV3(request StartRequestV3, deliveryClass string, source SourceDescriptorV3) bool {
	return source.xheAAC && deliverySupportsFeatureV3(request, deliveryClass, FeatureAACWithoutXHEV3)
}

// WithoutXHEAACV3 returns playback context with every delivery marked as
// unable to decode xHE-AAC.
func WithoutXHEAACV3(playbackContext ClientPlaybackContextV3) ClientPlaybackContextV3 {
	playbackContext.Deliveries = maps.Clone(playbackContext.Deliveries)
	for class, delivery := range playbackContext.Deliveries {
		if !HasFeatureV3(delivery.Features, FeatureAACWithoutXHEV3) {
			delivery.Features = append(slices.Clone(delivery.Features), FeatureAACWithoutXHEV3)
			playbackContext.Deliveries[class] = delivery
		}
	}
	return playbackContext
}

// RefusesXHEAACV3 reports whether every delivery is marked as unable to decode
// xHE-AAC. A browser can refuse it on one delivery and play it on another.
func RefusesXHEAACV3(playbackContext ClientPlaybackContextV3) bool {
	for _, delivery := range playbackContext.Deliveries {
		if !HasFeatureV3(delivery.Features, FeatureAACWithoutXHEV3) {
			return false
		}
	}
	return len(playbackContext.Deliveries) > 0
}

// XHEAACDecodeFailedV3 reports whether a client's failure of plan, playing
// file, shows that it cannot decode xHE-AAC: its decoder failed while the plan
// sent such a track unchanged. Another container would carry the same audio.
func XHEAACDecodeFailedV3(plan PlanV3, file *models.MediaFile, failureClassification string) bool {
	switch failureClassification {
	// Web and Apple, then Android and Roku.
	case "decoder_error", "decoder_failure":
	default:
		return false
	}
	audio := plan.SelectedTracks.Audio
	if file == nil || audio == nil || audio.Index == nil || *audio.Index < 0 || *audio.Index >= len(file.AudioTracks) {
		return false
	}
	return isXHEAACTrack(file.AudioTracks[*audio.Index]) && planCopiesAACV3(plan)
}

// planCopiesAACV3 reports whether the client receives the source's own AAC
// rather than AAC the server encoded.
func planCopiesAACV3(plan PlanV3) bool {
	return strings.EqualFold(plan.EffectiveRecipe.AudioCodec, audioCodecAACV3) &&
		!slices.ContainsFunc(plan.Transformations, func(transformation TransformationV3) bool {
			return transformation.Name == TransformationAudioToAACV3
		})
}

var sharedAudioDecodeProbe = sourceProbeCache{endAbandoned: true}

// audioDecodeProbeSlots bounds the probes that plans run at once. A plan needs no
// playback session, so nothing else does. The checks of running conversions are
// not counted: there is one at most for each.
var audioDecodeProbeSlots = make(chan struct{}, maxAudioDecodeProbes)

// AudioTrackDecodes reports whether FFmpeg has the decoders this file's audio
// track needs, by decoding short samples: the start, the middle, and where
// playback starts. No probe metadata answers that: two xHE-AAC files with the
// same ffprobe output can differ. It fails open, like DVRPUStrippable, when the
// samples cannot be read.
//
// A pass covers only its samples, so it is cached under them. One failure, in
// any sample, rules out the track.
func AudioTrackDecodes(ctx context.Context, ffmpegPath, inputPath string, audioIndex int, durationSeconds, startSeconds float64) bool {
	bin := ResolveFFmpegPath(ffmpegPath)
	track, err := audioTrackProbeKey(ctx, bin, inputPath, audioIndex)
	if err != nil {
		return true
	}
	if knownUndecodable(track) {
		return false
	}
	samples := audioDecodeSamples(durationSeconds, startSeconds)
	return sharedAudioDecodeProbe.ask(ctx, track+"|"+strings.Join(samples, ","), func(probeCtx context.Context) (decodes, conclusive bool, report func()) {
		started := time.Now()
		decodes, conclusive = runPlanningDecodeProbe(probeCtx, bin, inputPath, track, audioIndex, samples)
		took := time.Since(started)
		if !decodes {
			sharedAudioDecodeProbe.remember(track, false)
		}
		return decodes, conclusive, func() {
			slog.InfoContext(ctx, "audio decode probed", "component", "playback", "input", inputPath, "audio_track", audioIndex,
				"samples", samples, "decodes", decodes, "conclusive", conclusive, "took_ms", took.Milliseconds())
		}
	})
}

// runPlanningDecodeProbe is runAudioDecodeProbe once it is this probe's turn.
// Waiting counts towards the timeout: without an answer the plan goes ahead, and
// the conversion watches for the missing decoder itself.
func runPlanningDecodeProbe(ctx context.Context, bin, inputPath, track string, audioIndex int, samples []string) (decodes, conclusive bool) {
	ctx, cancel := context.WithTimeout(ctx, audioDecodeProbeTimeout)
	defer cancel()
	select {
	case audioDecodeProbeSlots <- struct{}{}:
		defer func() { <-audioDecodeProbeSlots }()
	case <-ctx.Done():
		return true, false
	}
	if knownUndecodable(track) { // from another start, meanwhile
		return false, true
	}
	return runAudioDecodeProbe(ctx, bin, inputPath, audioIndex, samples, audioDecodeProbeSeconds)
}

// audioTrackProbeKey names one audio track of a file, as the file is now, in
// sharedAudioDecodeProbe. The cache holds an answer under it only for a track
// FFmpeg cannot decode. The error is that of a file that cannot be stat'd.
func audioTrackProbeKey(ctx context.Context, bin, inputPath string, audioIndex int) (string, error) {
	key, err := sourceProbeKey(ctx, bin, inputPath)
	if err != nil {
		return "", err
	}
	return key + "|" + strconv.Itoa(audioIndex), nil
}

// knownUndecodable reports whether a sample or a conversion already found that
// FFmpeg cannot decode what key names: an audioTrackProbeKey or a
// conversionSource's key.
func knownUndecodable(key string) bool {
	_, undecodable := sharedAudioDecodeProbe.known(key)
	return undecodable
}

// audioDecodeSamples lists where the samples start, in seconds as FFmpeg takes
// them. A start inside another sample adds none, and whole seconds let nearby
// starts share an answer.
func audioDecodeSamples(durationSeconds, startSeconds float64) []string {
	starts := []float64{0}
	if durationSeconds > audioDecodeProbeSeconds {
		starts = append(starts, durationSeconds/2)
	}
	startSeconds = math.Floor(startSeconds)
	sampled := slices.ContainsFunc(starts, func(at float64) bool {
		return startSeconds >= at && startSeconds < at+audioDecodeProbeSeconds
	})
	if !sampled && startSeconds > 0 && (durationSeconds <= 0 || startSeconds < durationSeconds) {
		starts = append(starts, startSeconds)
	}
	samples := make([]string, len(starts))
	for i, at := range starts {
		samples[i] = strconv.FormatFloat(at, 'f', 3, 64)
	}
	return samples
}

// runAudioDecodeProbe decodes the given seconds from the start of each sample.
func runAudioDecodeProbe(ctx context.Context, bin, inputPath string, audioIndex int, samples []string, seconds float64) (decodes, conclusive bool) {
	probeCtx, cancel := context.WithTimeout(ctx, audioDecodeProbeTimeout)
	defer cancel()

	args := []string{"-hide_banner", "-nostats", "-nostdin", "-v", "error"}
	var mapping []string
	for i, start := range samples {
		args = append(args, "-ss", start, "-t", strconv.FormatFloat(seconds, 'f', -1, 64), "-i", inputPath)
		mapping = append(mapping, "-map", strconv.Itoa(i)+":a:"+strconv.Itoa(audioIndex))
	}
	args = append(append(args, mapping...), "-f", "null", "-")
	cmd := fspath.CommandContext(probeCtx, bin, args...)
	// The whole output is searched: a damaged first sample can print more than
	// a capped buffer holds before a later one reaches the missing decoder.
	output := &textSearcher{text: ffmpegNotImplemented}
	cmd.Stdout, cmd.Stderr = output, output
	err := cmd.Run()

	// As for the RPU probe, stderr is the signal and not the exit code.
	if output.found {
		return false, true
	}
	return true, err == nil
}

// textSearcher reports whether a stream contains text, which is lowercase
// ASCII, in any letter case. It keeps only what a match split between two
// writes needs.
type textSearcher struct {
	text  string
	tail  []byte
	found bool
}

func (s *textSearcher) Write(p []byte) (int, error) {
	if !s.found {
		window := append(s.tail, p...)
		s.found = bytes.Contains(bytes.ToLower(window), []byte(s.text))
		s.tail = append(s.tail[:0], window[max(0, len(window)-len(s.text)+1):]...)
	}
	return len(p), nil
}
