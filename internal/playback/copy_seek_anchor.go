package playback

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

const (
	maxConcurrentCopySeekProbes   = 4
	copySeekProbeTimeout          = 15 * time.Second
	maxCopySeekAnchorCacheEntries = 2048
	// copySeekKeyframeBoundaryMargin keeps the Matroska keyframe-index fast
	// path strictly inside a GOP so exact/near-keyframe seeks (where B-frame
	// reordering can land FFmpeg on the preceding keyframe) still ask FFmpeg.
	copySeekKeyframeBoundaryMargin = 0.5
)

type copySeekAnchorCacheKey struct {
	ffmpegPath      string
	inputPath       string
	revision        string
	seekMillis      int64
	segmentDuration int
}

var (
	copySeekProbeGroup    singleflight.Group
	copySeekProbeSlots    = make(chan struct{}, maxConcurrentCopySeekProbes)
	copySeekAnchorCacheMu sync.RWMutex
	copySeekAnchorCache   = map[copySeekAnchorCacheKey]copySeekAnchor{}
)

type copySeekAnchor struct {
	seconds float64
	segment int
}

// A local file can be replaced without changing its size or mtime. Relays
// identify each granted revision by URL and expose its size and mtime,
// without a local file handle.
func copySeekRevision(ctx context.Context, path string) (string, error) {
	if !fspath.IsRelayed(path) {
		return fspath.CurrentFileRevision(ctx, path)
	}
	info, err := fspath.StatContext(ctx, path)
	if err != nil || info == nil {
		return "", err
	}
	return fmt.Sprintf("relay:%d:%d", info.Size(), info.ModTime().UnixNano()), nil
}

// ResolveCopySeekAnchor returns the keyframe timestamp FFmpeg's input seek will
// actually use for a copy-video restart. FFmpeg cannot discard the pre-roll
// between that keyframe and requestedSeekSeconds while preserving -c:v copy,
// so callers need both timestamps: requestedSeekSeconds remains the -ss input,
// while the returned anchor defines the stream's real timeline origin.
//
// The one-packet framecrc output is intentional. ffprobe read intervals discard
// Matroska pre-roll at an exact keyframe boundary, while FFmpeg stream copy
// emits that preceding packet. Running FFmpeg with the transport's real seek
// and timestamp policy observes the packet the HLS muxer will actually receive
// without decoding or writing media output. start_at_zero matches the transport
// and makes the returned origin relative to the source start, not raw input PTS.
func ResolveCopySeekAnchor(
	ctx context.Context,
	ffmpegPath string,
	inputPath string,
	requestedSeekSeconds float64,
	segmentDuration int,
) (float64, int, error) {
	if requestedSeekSeconds <= 0 {
		return 0, 0, nil
	}
	if strings.TrimSpace(inputPath) == "" {
		return 0, 0, fmt.Errorf("resolve copy seek anchor: empty input path")
	}
	if segmentDuration <= 0 {
		segmentDuration = DefaultSegmentDuration
	}

	resolvedFFmpegPath := ResolveFFmpegPath(ffmpegPath)
	var cacheKey copySeekAnchorCacheKey
	revision, _ := copySeekRevision(ctx, inputPath)
	if revision != "" {
		cacheKey = copySeekAnchorCacheKey{
			ffmpegPath:      resolvedFFmpegPath,
			inputPath:       inputPath,
			revision:        revision,
			seekMillis:      int64(math.Round(requestedSeekSeconds * 1000)),
			segmentDuration: segmentDuration,
		}
		copySeekAnchorCacheMu.RLock()
		if cached, ok := copySeekAnchorCache[cacheKey]; ok {
			copySeekAnchorCacheMu.RUnlock()
			return cached.seconds, cached.segment, nil
		}
		copySeekAnchorCacheMu.RUnlock()
	}
	if anchor, segment, ok := resolveCopySeekAnchorFromKeyframes(resolvedFFmpegPath, inputPath, revision, requestedSeekSeconds, segmentDuration); ok {
		if revision != "" {
			copySeekAnchorCacheMu.Lock()
			if len(copySeekAnchorCache) >= maxCopySeekAnchorCacheEntries {
				clear(copySeekAnchorCache)
			}
			copySeekAnchorCache[cacheKey] = copySeekAnchor{seconds: anchor, segment: segment}
			copySeekAnchorCacheMu.Unlock()
		}
		return anchor, segment, nil
	}
	key := strings.Join([]string{
		resolvedFFmpegPath,
		inputPath,
		revision,
		strconv.FormatFloat(requestedSeekSeconds, 'f', 6, 64),
		strconv.Itoa(segmentDuration),
	}, "\x00")
	resultCh := copySeekProbeGroup.DoChan(key, func() (any, error) {
		probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), copySeekProbeTimeout)
		defer cancel()
		select {
		case copySeekProbeSlots <- struct{}{}:
			defer func() { <-copySeekProbeSlots }()
		case <-probeCtx.Done():
			return copySeekAnchor{}, probeCtx.Err()
		}
		anchor, err := rereadCopySource(func() (copySeekAnchor, error) {
			seconds, segment, err := resolveCopySeekAnchor(probeCtx, resolvedFFmpegPath, inputPath, requestedSeekSeconds, segmentDuration)
			anchor := copySeekAnchor{seconds: seconds, segment: segment}
			if err != nil || revision == "" {
				return anchor, err
			}
			// A replacement can finish while FFmpeg opens or reads the input.
			current, err := copySeekRevision(probeCtx, inputPath)
			if err != nil {
				return copySeekAnchor{}, fmt.Errorf("resolve copy seek anchor: recheck source: %w", err)
			}
			if current != cacheKey.revision {
				// Probe again against the revision now on disk and cache under it.
				cacheKey.revision = current
				return copySeekAnchor{}, fmt.Errorf("resolve copy seek anchor: %w during the probe", errCopySourceChanged)
			}
			return anchor, nil
		})
		if err == nil && revision != "" {
			copySeekAnchorCacheMu.Lock()
			if len(copySeekAnchorCache) >= maxCopySeekAnchorCacheEntries {
				clear(copySeekAnchorCache)
			}
			copySeekAnchorCache[cacheKey] = anchor
			copySeekAnchorCacheMu.Unlock()
		}
		return anchor, err
	})

	select {
	case <-ctx.Done():
		return 0, 0, ctx.Err()
	case result := <-resultCh:
		if result.Err != nil {
			return 0, 0, result.Err
		}
		anchor := result.Val.(copySeekAnchor) //nolint:errcheck,forcetypeassert // every DoChan closure under a copy-seek key returns a copySeekAnchor
		return anchor.seconds, anchor.segment, nil
	}
}

// resolveCopySeekAnchorFromKeyframes returns the seek anchor purely from
// warm in-memory keyframe index and container start-time caches (<0.1 ms, zero
// media I/O or subprocess spawns). On a cold cache miss it returns false so
// ResolveCopySeekAnchor falls straight through to a single fast FFmpeg seek
// instead of triggering cold multi-seek NFS index reads + ffprobe.
func resolveCopySeekAnchorFromKeyframes(
	ffmpegPath string,
	inputPath string,
	revision string,
	requestedSeekSeconds float64,
	segmentDuration int,
) (float64, int, bool) {
	if revision == "" || fspath.IsRelayed(inputPath) {
		return 0, 0, false
	}
	switch strings.ToLower(filepath.Ext(inputPath)) {
	case ".mkv", ".webm":
	default:
		return 0, 0, false
	}
	idx, ok := lookupCachedKeyframeIndex(inputPath, revision)
	if !ok || len(idx.Keyframes) == 0 || idx.VideoEnd <= idx.Keyframes[len(idx.Keyframes)-1] {
		return 0, 0, false
	}
	inputStart, ok := lookupCachedCopyStart(TranscodeOpts{InputPath: inputPath, FFmpegPath: ffmpegPath}, idx.File)
	if !ok || inputStart > idx.Keyframes[0] {
		return 0, 0, false
	}
	target := requestedSeekSeconds + inputStart
	if target >= idx.VideoEnd {
		return 0, 0, false
	}
	k := sort.SearchFloat64s(idx.Keyframes, target) - 1
	if k < 0 {
		return 0, 0, false
	}
	if target-idx.Keyframes[k] <= copySeekKeyframeBoundaryMargin {
		return 0, 0, false
	}
	if k+1 < len(idx.Keyframes) && idx.Keyframes[k+1]-target <= copySeekKeyframeBoundaryMargin {
		return 0, 0, false
	}
	anchor := math.Max(0, idx.Keyframes[k]-inputStart)
	return anchor, int(anchor / float64(segmentDuration)), true
}

func buildCopySeekAnchorArgs(inputPath string, requestedSeekSeconds float64) []string {
	analyzeDuration, probeSize := inputProbeBudget(inputPath, false)
	args := []string{
		"-v", "error",
		"-fflags", "+genpts+fastseek",
		"-analyzeduration", analyzeDuration,
		"-probesize", probeSize,
	}
	if !needsWideInputProbe(inputPath) {
		args = append(args, "-fpsprobesize", "0")
	}
	args = append(args,
		"-ss", fmt.Sprintf("%.3f", requestedSeekSeconds),
		"-i", inputPath,
		// Match the remux transport's 0:V:0 map. Uppercase V excludes attached
		// pictures, thumbnails, and cover art from the video stream ordinal.
		"-map", "0:V:0",
		"-c:v", "copy",
		"-copyts",
		"-start_at_zero",
		"-avoid_negative_ts", "disabled",
		"-frames:v", "1",
		"-f", "framecrc",
		"-",
	)
	return args
}

func resolveCopySeekAnchor(
	ctx context.Context,
	ffmpegPath string,
	inputPath string,
	requestedSeekSeconds float64,
	segmentDuration int,
) (float64, int, error) {
	cmd := fspath.CommandContext(ctx, ffmpegPath, buildCopySeekAnchorArgs(inputPath, requestedSeekSeconds)...)
	var stdout bytes.Buffer
	stderr := newBoundedTailBuffer(stderrTailMaxBytes)
	cmd.Stdout = &stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		if tail := truncateStderr(stderr.String()); tail != "" {
			return 0, 0, fmt.Errorf("resolve copy seek anchor: ffmpeg failed: %w (stderr: %s)", err, tail)
		}
		return 0, 0, fmt.Errorf("resolve copy seek anchor: ffmpeg failed: %w", err)
	}

	anchor, ok := firstFramecrcTimestamp(stdout.Bytes())
	if !ok {
		return 0, 0, errors.New("resolve copy seek anchor: ffmpeg returned no video packet timestamp")
	}
	anchor = math.Max(0, anchor)
	return anchor, int(anchor / float64(segmentDuration)), nil
}

// firstFramecrcTimestamp returns the presentation time, in seconds, of the
// first stream-0 packet a framecrc report lists (its decode time when the
// packet has none).
func firstFramecrcTimestamp(report []byte) (float64, bool) {
	timeBaseNumerator, timeBaseDenominator := int64(0), int64(0)
	for line := range bytes.SplitSeq(report, []byte("\n")) {
		trimmed := strings.TrimSpace(string(line))
		if strings.HasPrefix(trimmed, "#tb 0:") {
			parts := strings.Split(strings.TrimSpace(strings.TrimPrefix(trimmed, "#tb 0:")), "/")
			if len(parts) != 2 {
				continue
			}
			timeBaseNumerator, _ = strconv.ParseInt(strings.TrimSpace(parts[0]), 10, 64)
			timeBaseDenominator, _ = strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
			continue
		}
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || timeBaseNumerator <= 0 || timeBaseDenominator <= 0 {
			continue
		}
		fields := strings.Split(trimmed, ",")
		if len(fields) < 3 || strings.TrimSpace(fields[0]) != "0" {
			continue
		}
		timestamp := strings.TrimSpace(fields[2])
		if timestamp == "" || strings.EqualFold(timestamp, "N/A") {
			timestamp = strings.TrimSpace(fields[1])
		}
		timestampTicks, err := strconv.ParseInt(timestamp, 10, 64)
		anchor := float64(timestampTicks) * float64(timeBaseNumerator) / float64(timeBaseDenominator)
		if err != nil || math.IsNaN(anchor) || math.IsInf(anchor, 0) {
			continue
		}
		return anchor, true
	}
	return 0, false
}
