package playback

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/Silo-Server/silo-server/internal/embeddedsub"
	"github.com/Silo-Server/silo-server/internal/fspath"
)

// Text subtitle burn-in input.
//
// FFmpeg's libass filter (subtitles=) reads every packet of the file it is
// given while it initializes, before it passes on the first frame. Given the
// media file, that is a read of the whole file: 88 s for a 16 GB Matroska
// remux on network storage, far past ManifestStartupTimeout. The selected
// track is instead staged in the session directory as a file of that one
// track, read through the source's own index (embeddedsub), with the
// source's attached fonts beside it, which libass otherwise loads from the
// media file.

const (
	// stagedSubtitleDirPrefix names a start's staging directory in the
	// session directory. Each start stages into its own, so concurrent starts
	// of one session never replace files a running FFmpeg reads, and the
	// segment route, which serves only files directly in the session
	// directory, never serves them.
	stagedSubtitleDirPrefix = "subtitle-stage-"
	// stagedSubtitleTrackName and stagedSubtitleFontsDir are the staged
	// track and the directory of its fonts, in a staging directory.
	stagedSubtitleTrackName = "track.mks"
	stagedSubtitleFontsDir  = "fonts"
	// stageSubtitleTimeout bounds staging. It stays under the shortest
	// budget a remote start gives the node to answer (jellycompat's 20 s),
	// so a slow read falls back to the media file instead of failing.
	stageSubtitleTimeout = 15 * time.Second
	// stageSubtitleMaxBytes bounds the read of the staged track: its packets
	// plus embeddedsub's estimate of 1.5 KB of metadata a packet. Heavy ASS
	// typesetting runs to tens of thousands of packets (17,834 and 6.6 MB in
	// one release, 34 MB as counted), and a refused read here fails the
	// start, where keptsub's tighter bound only demuxes a sidecar instead.
	stageSubtitleMaxBytes = 64 << 20
	// stageSubtitleReadConcurrency is the reads a staging keeps in flight. A
	// whole track is a small read for each of its cues, so the time is
	// network-storage latency: a cold track of 10,000 cues took 27 s at
	// embeddedsub's default of 16 and 13 s at 64, while 128 gained little.
	stageSubtitleReadConcurrency = 64
	// stageSubtitleBusyRetry is how long staging waits before it asks again
	// for a packet read the process refused as busy.
	stageSubtitleBusyRetry = 250 * time.Millisecond
	// maxStagedSubtitleFonts and maxStagedSubtitleFontBytes bound the fonts
	// written for libass. Release groups attach dozens of fonts to one file,
	// some hundreds (258 fonts, 76 MiB, in one library); the client font
	// bundle's tighter limits are for JSON sent to players. The count bounds
	// FFmpeg's argument list.
	maxStagedSubtitleFonts     = 1024
	maxStagedSubtitleFontBytes = 256 << 20
	// bitmapStageMaxBytes bounds staging a bitmap subtitle track (PGS/VobSub/DVB),
	// matching keptsub's PGS bound so nearly every Blu-ray track fits while
	// oversized or crafted inputs fall back to the bounded preroll seek.
	bitmapStageMaxBytes = 128 << 20
	// bitmapStageSlowRead gives up on staging when random reads average past
	// this threshold (matching keptsub), so slow storage takes the bounded
	// preroll fallback instead of stalling playback start or seek recovery.
	bitmapStageSlowRead = 500 * time.Millisecond
	// restartBitmapStageTimeout bounds staging on a mid-playback seek restart
	// so a cold first seek never consumes the caller's segment wait window.
	restartBitmapStageTimeout = 5 * time.Second
)

// errBitmapStageUnsupported marks a track that cannot be staged for this file
// (non-Matroska container, out-of-range track index, or codec mismatch).
var errBitmapStageUnsupported = errors.New("bitmap subtitle burn-in: track cannot be staged")

// errStagedSubtitleFontsTooLarge refuses to stage a track whose source has
// more fonts than staging writes: libass reading the media file would load
// them all.
var errStagedSubtitleFontsTooLarge = errors.New("subtitle burn-in: source has more font attachments than can be staged")

// stagedSubtitleReads shares one read of a track among the starts that stage
// it at the same time: embeddedsub refuses a second read of the same track
// while one runs.
var stagedSubtitleReads singleflight.Group

// stagedBurnInSubtitle is a staged text track and the directory of its fonts.
type stagedBurnInSubtitle struct {
	trackPath string
	fontsDir  string
}

// stageBurnInSubtitle writes the burn-in track of opts and the source's
// attached fonts into a new staging directory in opts.OutputDir. An error
// means the track can't be staged and libass reads the media file as before;
// it is ctx's error when ctx ended.
func stageBurnInSubtitle(ctx context.Context, opts TranscodeOpts) (stagedBurnInSubtitle, error) {
	started := time.Now()
	ctx, cancel := context.WithTimeout(ctx, stageSubtitleTimeout)
	defer cancel()

	idx, err := SubtitleIndexes().Index(ctx, opts.InputPath)
	if err != nil {
		return stagedBurnInSubtitle{}, err
	}
	// In a Matroska file the index lists the subtitle tracks FFmpeg makes
	// streams of, in track order (isSubtitleTrack), so a track's ordinal among
	// them is FFmpeg's s:N, which SubtitleTrackIndex names. An MP4 file's
	// index leaves out subtitle tracks FFmpeg lists, such as closed captions,
	// so its ordinals can name another track. The codec check refuses a file
	// where the two disagree anyway.
	if idx.Container != embeddedsub.ContainerMatroska {
		return stagedBurnInSubtitle{}, fmt.Errorf("subtitle burn-in: %s tracks are not staged", idx.Container)
	}
	if opts.SubtitleTrackIndex < 0 || opts.SubtitleTrackIndex >= len(idx.Tracks) {
		return stagedBurnInSubtitle{}, fmt.Errorf("subtitle burn-in: index has no subtitle track %d", opts.SubtitleTrackIndex)
	}
	track := &idx.Tracks[opts.SubtitleTrackIndex]
	if codec := track.FFmpegCodec(); opts.SubtitleCodec == "" || !strings.EqualFold(codec, opts.SubtitleCodec) {
		return stagedBurnInSubtitle{}, fmt.Errorf("subtitle burn-in: index track %d is %q, plan names %q", opts.SubtitleTrackIndex, codec, opts.SubtitleCodec)
	}
	if track.Unsupported != "" {
		return stagedBurnInSubtitle{}, fmt.Errorf("%w: %s", embeddedsub.ErrUnsupported, track.Unsupported)
	}

	dir, err := os.MkdirTemp(opts.OutputDir, stagedSubtitleDirPrefix)
	if err != nil {
		return stagedBurnInSubtitle{}, err
	}
	staged := stagedBurnInSubtitle{
		trackPath: filepath.Join(dir, stagedSubtitleTrackName),
		fontsDir:  filepath.Join(dir, stagedSubtitleFontsDir),
	}
	if err := stageBurnInSubtitleFiles(ctx, opts, idx, track, staged); err != nil {
		_ = os.RemoveAll(dir)
		return stagedBurnInSubtitle{}, err
	}
	slog.InfoContext(ctx, "burn-in subtitle staged", "component", "playback", "playback_session_id", opts.LogSessionID(),
		"subtitle_track", opts.SubtitleTrackIndex, "duration_ms", time.Since(started).Milliseconds())
	return staged, nil
}

// stageBurnInSubtitleFiles writes the fonts, then the track, of a staging.
// Fonts go first: a source staging refuses is found from its header.
func stageBurnInSubtitleFiles(ctx context.Context, opts TranscodeOpts, idx *embeddedsub.Index, track *embeddedsub.Track, staged stagedBurnInSubtitle) error {
	if err := os.Mkdir(staged.fontsDir, 0o700); err != nil {
		return err
	}
	if err := writeAttachedSubtitleFonts(ctx, opts.InputPath, opts.FFmpegPath, staged.fontsDir); err != nil {
		return err
	}
	packets, err := readStagedSubtitlePackets(ctx, opts.InputPath, idx, track.Number)
	if err != nil {
		// A damaged track also comes back here: FFmpeg demuxing the source
		// may read more of it.
		return err
	}
	f, err := os.Create(staged.trackPath)
	if err != nil {
		return err
	}
	err = embeddedsub.WriteStream(f, idx, track, packets)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

// readStagedSubtitlePackets reads a whole track through the index, shared
// with every other start staging it now. The read runs to its own deadline
// when the start that began it gives up, so the starts that joined it, or a
// retry of the same start, still get its packets.
func readStagedSubtitlePackets(ctx context.Context, path string, idx *embeddedsub.Index, number uint64) ([]embeddedsub.Packet, error) {
	key := fmt.Sprintf("%s\x00%d\x00%d\x00%d", path, idx.Size, idx.ModTime.UnixNano(), number)
	read := stagedSubtitleReads.DoChan(key, func() (any, error) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stageSubtitleTimeout)
		defer cancel()
		for {
			res, err := embeddedsub.ReadPackets(ctx, path, idx, number, embeddedsub.WholeFrom, embeddedsub.WholeTo,
				embeddedsub.ReadOptions{MaxBytes: stageSubtitleMaxBytes, Concurrency: stageSubtitleReadConcurrency})
			if !errors.Is(err, embeddedsub.ErrReadBusy) {
				if err != nil {
					return nil, err
				}
				return res.Packets, nil
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(stageSubtitleBusyRetry):
			}
		}
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case r := <-read:
		if r.Err != nil {
			return nil, r.Err
		}
		packets, ok := r.Val.([]embeddedsub.Packet)
		if !ok {
			return nil, fmt.Errorf("subtitle burn-in: shared read returned %T", r.Val)
		}
		return packets, nil
	}
}

// writeAttachedSubtitleFonts writes the source's attached fonts into dir,
// named by their stream index, in one FFmpeg run that reads only the
// container's header. Each font goes straight to its file, at a path staging
// chooses rather than the attachment's own file name.
func writeAttachedSubtitleFonts(ctx context.Context, inputPath, ffmpegPath, dir string) error {
	ffmpegPath = ResolveFFmpegPath(ffmpegPath)
	streams, videoStream, err := probeFontAttachmentStreams(ctx, inputPath, ffprobePathFromFFmpeg(ffmpegPath))
	if err != nil {
		return err
	}
	if len(streams) == 0 {
		return nil
	}
	if len(streams) > maxStagedSubtitleFonts {
		return errStagedSubtitleFontsTooLarge
	}
	var total int64
	paths := make([]string, len(streams))
	args := []string{ffmpegHideBannerArg, ffmpegLogLevelArg, ffmpegErrorLogLevel, "-y"}
	for i, stream := range streams {
		if stream.ExtraDataSize <= 0 {
			return errors.New("subtitle burn-in: invalid font attachment size")
		}
		if total += stream.ExtraDataSize; total > maxStagedSubtitleFontBytes {
			return errStagedSubtitleFontsTooLarge
		}
		// libass finds a font by the names inside it, so the file name only
		// has to be unique.
		paths[i] = filepath.Join(dir, fmt.Sprintf("font-%d%s", stream.Index, fontAttachmentExt(stream)))
		args = append(args, fmt.Sprintf("-dump_attachment:%d", stream.Index), paths[i])
	}
	args = append(append(args, "-i", inputPath), attachmentDumpOutputArgs(videoStream)...)
	if out, err := fspath.CommandContext(ctx, ffmpegPath, args...).CombinedOutput(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("subtitle burn-in: write attached fonts: %w: %s", err, bytes.TrimSpace(out))
	}
	for i, stream := range streams {
		info, err := os.Stat(paths[i])
		if err != nil {
			return err
		}
		if info.Size() != stream.ExtraDataSize {
			return fmt.Errorf("subtitle burn-in: font attachment %d is %d bytes, probed %d", stream.Index, info.Size(), stream.ExtraDataSize)
		}
	}
	return nil
}

// bitmapSubtitleSeekIndex holds the precomputed container-timeline recovery
// table for a staged one-track Matroska bitmap subtitle file. Computing it once
// from the bounded packet slice read during staging lets initial and restart
// seeks resolve active display sets in memory without re-reading the staged
// file or hitting backward-walk limits.
type bitmapSubtitleSeekIndex struct {
	isPGS        bool
	nonMonotonic bool
	firstCueTime time.Duration
	pgs          []pgsRecoveryPoint
	timed        []timedBitmapCue
}

type pgsRecoveryPoint struct {
	cueTime   time.Duration
	recoverAt time.Duration
}

type timedBitmapCue struct {
	start    time.Duration
	duration time.Duration
}

type stagedBitmapSubtitle struct {
	stageDir    string
	trackPath   string
	sourceStart time.Duration
	seekIndex   *bitmapSubtitleSeekIndex
}

type writerFunc func([]byte) (int, error)

func (fn writerFunc) Write(p []byte) (int, error) { return fn(p) }

// contextBoundWriter wraps w so embeddedsub.WriteKept aborts promptly when
// ctx expires or is canceled between cluster writes.
func contextBoundWriter(ctx context.Context, w io.Writer) io.Writer {
	return writerFunc(func(p []byte) (int, error) {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		return w.Write(p)
	})
}

// clearStagedBitmapSubtitle removes any staging directory owned by opts and
// resets all staged bitmap subtitle fields so callers fall back cleanly to the
// bounded dual-input preroll without leaving orphaned directories behind.
func clearStagedBitmapSubtitle(opts *TranscodeOpts) {
	if opts.bitmapSubtitleStageDir != "" {
		_ = os.RemoveAll(opts.bitmapSubtitleStageDir)
	}
	opts.bitmapSubtitleStageDir = ""
	opts.bitmapSubtitleInputPath = ""
	opts.bitmapSubtitleSourceStart = 0
	opts.bitmapSubtitleSeekIndex = nil
	opts.bitmapSubtitleInputSeek = 0
	opts.bitmapSubtitleInputSeekSet = false
}

// prepareBitmapSubtitleInput stages a Matroska bitmap subtitle track once per
// session and resolves the container-timeline seek target of the display set
// active at opts.SeekSeconds. On failure, timeout, or for unindexed/non-Matroska
// sources it leaves opts.bitmapSubtitleInputPath empty so buildFFmpegArgs falls
// back explicitly to the bounded preroll seek on opts.InputPath.
func prepareBitmapSubtitleInput(ctx context.Context, opts *TranscodeOpts, timeout time.Duration) error {
	opts.bitmapSubtitleInputSeek = 0
	opts.bitmapSubtitleInputSeekSet = false
	if !bitmapSubtitlePrerollActive(*opts) {
		return nil
	}
	if opts.bitmapSubtitleInputPath != "" {
		if opts.bitmapSubtitleSeekIndex == nil {
			clearStagedBitmapSubtitle(opts)
		} else if _, err := os.Stat(opts.bitmapSubtitleInputPath); err != nil {
			clearStagedBitmapSubtitle(opts)
		}
	}
	if err := ensureBitmapSubtitleStaged(ctx, opts, timeout); err != nil {
		clearStagedBitmapSubtitle(opts)
		return err
	}
	if opts.bitmapSubtitleInputPath == "" || opts.bitmapSubtitleSeekIndex == nil {
		clearStagedBitmapSubtitle(opts)
		return nil
	}
	seekContainerTime := opts.bitmapSubtitleSourceStart + time.Duration(math.Round(opts.SeekSeconds*float64(time.Second)))
	seekTarget, useSeek := opts.bitmapSubtitleSeekIndex.resolve(seekContainerTime)
	opts.bitmapSubtitleInputSeek = seekTarget
	opts.bitmapSubtitleInputSeekSet = useSeek
	return nil
}

func ensureBitmapSubtitleStaged(ctx context.Context, opts *TranscodeOpts, timeout time.Duration) error {
	if opts.bitmapSubtitleInputPath != "" || opts.bitmapSubtitleStageUnusable {
		return nil
	}
	staged, err := stageBitmapBurnInSubtitle(ctx, *opts, timeout)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if isPermanentBitmapStageError(err) {
			opts.bitmapSubtitleStageUnusable = true
		}
		slog.InfoContext(ctx, "bitmap burn-in subtitle not staged; using bounded preroll fallback",
			"component", "playback", "playback_session_id", opts.LogSessionID(),
			"subtitle_track", opts.SubtitleTrackIndex, "error", err)
		return nil
	}
	opts.bitmapSubtitleStageDir = staged.stageDir
	opts.bitmapSubtitleInputPath = staged.trackPath
	opts.bitmapSubtitleSourceStart = staged.sourceStart
	opts.bitmapSubtitleSeekIndex = staged.seekIndex
	return nil
}

// isPermanentBitmapStageError reports errors caused by the source file or its
// storage rather than a transient timeout or contention, so later seek
// restarts skip re-staging the same unstageable source.
func isPermanentBitmapStageError(err error) bool {
	return errors.Is(err, errBitmapStageUnsupported) ||
		errors.Is(err, embeddedsub.ErrNotSupportedContainer) ||
		errors.Is(err, embeddedsub.ErrMalformed) ||
		errors.Is(err, embeddedsub.ErrNoCues) ||
		errors.Is(err, embeddedsub.ErrIncompleteCues) ||
		errors.Is(err, embeddedsub.ErrUnsupported) ||
		errors.Is(err, embeddedsub.ErrTooLarge) ||
		errors.Is(err, embeddedsub.ErrTrackNotFound) ||
		errors.Is(err, embeddedsub.ErrSlowReads)
}

func sameBitmapSubtitleCodec(a, b string) bool {
	na, nb := normalizeCodecV3(a), normalizeCodecV3(b)
	if na == subtitleCodecPGS {
		na = subtitleCodecPGSFFmpeg
	}
	if nb == subtitleCodecPGS {
		nb = subtitleCodecPGSFFmpeg
	}
	return na != "" && na == nb
}

// stageBitmapBurnInSubtitle reads opts's bitmap subtitle track through the
// Matroska Cues index, precomputes its recovery seek index, and writes a
// seekable one-track .mks (embeddedsub.WriteKept) into a new staging directory
// in opts.OutputDir, alongside the source file's format start_time so seeks
// align on the container timeline.
func stageBitmapBurnInSubtitle(ctx context.Context, opts TranscodeOpts, timeout time.Duration) (stagedBitmapSubtitle, error) {
	started := time.Now()
	if timeout <= 0 {
		timeout = stageSubtitleTimeout
	}
	stageCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	idx, err := SubtitleIndexes().Index(stageCtx, opts.InputPath)
	if err != nil {
		return stagedBitmapSubtitle{}, err
	}
	if idx.Container != embeddedsub.ContainerMatroska {
		return stagedBitmapSubtitle{}, fmt.Errorf("%w: %s tracks are not staged", errBitmapStageUnsupported, idx.Container)
	}
	if idx.TimestampScale <= 0 {
		return stagedBitmapSubtitle{}, embeddedsub.ErrMalformed
	}
	if opts.SubtitleTrackIndex < 0 || opts.SubtitleTrackIndex >= len(idx.Tracks) {
		return stagedBitmapSubtitle{}, fmt.Errorf("%w: index has no subtitle track %d", errBitmapStageUnsupported, opts.SubtitleTrackIndex)
	}
	track := &idx.Tracks[opts.SubtitleTrackIndex]
	if codec := track.FFmpegCodec(); !sameBitmapSubtitleCodec(codec, opts.SubtitleCodec) {
		return stagedBitmapSubtitle{}, fmt.Errorf("%w: index track %d is %q, plan names %q", errBitmapStageUnsupported, opts.SubtitleTrackIndex, codec, opts.SubtitleCodec)
	}
	if track.Unsupported != "" {
		return stagedBitmapSubtitle{}, fmt.Errorf("%w: %s", embeddedsub.ErrUnsupported, track.Unsupported)
	}
	if track.Completeness == embeddedsub.CompletenessNone {
		return stagedBitmapSubtitle{}, embeddedsub.ErrNoCues
	}
	if track.Completeness == embeddedsub.CompletenessIncomplete {
		return stagedBitmapSubtitle{}, embeddedsub.ErrIncompleteCues
	}

	sourceStart, err := SubtitleSourceStartTime(stageCtx, ResolveFFmpegPath(opts.FFmpegPath), opts.InputPath)
	if err != nil {
		return stagedBitmapSubtitle{}, err
	}
	packets, err := readStagedBitmapSubtitlePackets(stageCtx, opts.InputPath, idx, track.Number, timeout)
	if err != nil {
		return stagedBitmapSubtitle{}, err
	}
	if len(packets) == 0 {
		return stagedBitmapSubtitle{}, embeddedsub.ErrNoCues
	}
	if err := stageCtx.Err(); err != nil {
		return stagedBitmapSubtitle{}, err
	}
	seekIndex := buildBitmapSubtitleSeekIndex(opts.SubtitleCodec, idx.TimestampScale, packets)
	if err := stageCtx.Err(); err != nil {
		return stagedBitmapSubtitle{}, err
	}

	dir, err := os.MkdirTemp(opts.OutputDir, stagedSubtitleDirPrefix)
	if err != nil {
		return stagedBitmapSubtitle{}, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		_ = os.RemoveAll(dir)
		return stagedBitmapSubtitle{}, err
	}
	f, err := root.Create(stagedSubtitleTrackName)
	_ = root.Close()
	if err != nil {
		_ = os.RemoveAll(dir)
		return stagedBitmapSubtitle{}, err
	}
	err = embeddedsub.WriteKept(contextBoundWriter(stageCtx, f), idx, track, packets)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = stageCtx.Err()
	}
	if err != nil {
		_ = os.RemoveAll(dir)
		return stagedBitmapSubtitle{}, err
	}
	trackPath := filepath.Join(dir, stagedSubtitleTrackName)
	slog.InfoContext(ctx, "bitmap burn-in subtitle staged", "component", "playback",
		"playback_session_id", opts.LogSessionID(), "subtitle_track", opts.SubtitleTrackIndex,
		"packets", len(packets), "duration_ms", time.Since(started).Milliseconds())
	return stagedBitmapSubtitle{
		stageDir:    dir,
		trackPath:   trackPath,
		sourceStart: sourceStart,
		seekIndex:   seekIndex,
	}, nil
}

// readStagedBitmapSubtitlePackets reads a bitmap subtitle track through the
// source's index, sharing one read among concurrent starts for the same track.
func readStagedBitmapSubtitlePackets(ctx context.Context, path string, idx *embeddedsub.Index, number uint64, timeout time.Duration) ([]embeddedsub.Packet, error) {
	key := fmt.Sprintf("bitmap\x00%s\x00%d\x00%d\x00%d", path, idx.Size, idx.ModTime.UnixNano(), number)
	read := stagedSubtitleReads.DoChan(key, func() (any, error) {
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
		defer cancel()
		for {
			res, err := embeddedsub.ReadPackets(readCtx, path, idx, number, embeddedsub.WholeFrom, embeddedsub.WholeTo,
				embeddedsub.ReadOptions{
					MaxBytes:    bitmapStageMaxBytes,
					Concurrency: stageSubtitleReadConcurrency,
					SlowRead:    bitmapStageSlowRead,
				})
			if !errors.Is(err, embeddedsub.ErrReadBusy) {
				if err != nil {
					return nil, err
				}
				return res.Packets, nil
			}
			select {
			case <-readCtx.Done():
				return nil, readCtx.Err()
			case <-time.After(stageSubtitleBusyRetry):
			}
		}
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case r := <-read:
		if r.Err != nil {
			return nil, r.Err
		}
		packets, ok := r.Val.([]embeddedsub.Packet)
		if !ok {
			return nil, fmt.Errorf("bitmap subtitle burn-in: shared read returned %T", r.Val)
		}
		return packets, nil
	}
}

// mksCueTime matches embeddedsub's Matroska cue quantization (ticks clamped at
// zero, scaled back by TimestampScale).
func mksCueTime(pts time.Duration, scale int64) time.Duration {
	if scale <= 0 {
		if pts < 0 {
			return 0
		}
		return pts
	}
	ticks := int64(pts) / scale
	if ticks < 0 {
		ticks = 0
	}
	return time.Duration(ticks * scale)
}

// buildBitmapSubtitleSeekIndex precomputes the recovery table for a staged
// bitmap subtitle track directly from the packets written to track.mks.
func buildBitmapSubtitleSeekIndex(codec string, scale int64, packets []embeddedsub.Packet) *bitmapSubtitleSeekIndex {
	if len(packets) == 0 {
		return nil
	}
	if IsPGS(codec) {
		points, firstCueTime, nonMonotonic := buildPGSRecoveryPoints(packets, scale)
		return &bitmapSubtitleSeekIndex{
			isPGS:        true,
			nonMonotonic: nonMonotonic,
			firstCueTime: firstCueTime,
			pgs:          points,
		}
	}
	cues := make([]timedBitmapCue, len(packets))
	firstCueTime := mksCueTime(packets[0].PTS, scale)
	for i, p := range packets {
		start := mksCueTime(p.PTS, scale)
		if start < firstCueTime {
			firstCueTime = start
		}
		cues[i] = timedBitmapCue{
			start:    start,
			duration: p.Duration,
		}
	}
	return &bitmapSubtitleSeekIndex{
		isPGS:        false,
		firstCueTime: firstCueTime,
		timed:        cues,
	}
}

// resolve returns the container-timeline timestamp to seek the staged .mks
// input to so the display set active at seekContainerTime (and any decoder
// state needed by later display sets in the same PGS epoch) is decoded before
// frame 0. When useSeek is false, FFmpeg must omit -ss and read from the start
// of the staged track (e.g. when the recovery point is at or before the first
// cue, where seeking before the first packet fails, when a PGS stream begins
// mid-epoch before its first Epoch Start / Acquisition Point, or when PGS
// timestamps go backward in file order).
func (idx *bitmapSubtitleSeekIndex) resolve(seekContainerTime time.Duration) (time.Duration, bool) {
	if idx == nil {
		return 0, false
	}
	var (
		resolved time.Duration
		found    bool
	)
	if idx.isPGS {
		resolved, found = idx.resolvePGS(seekContainerTime)
	} else {
		resolved, found = idx.resolveTimed(seekContainerTime)
	}
	if !found || resolved <= idx.firstCueTime || resolved <= 0 {
		return 0, false
	}
	return resolved, true
}

func (idx *bitmapSubtitleSeekIndex) resolvePGS(seekContainerTime time.Duration) (time.Duration, bool) {
	if idx.nonMonotonic {
		return 0, false
	}
	latestIdx := -1
	for i, p := range idx.pgs {
		if p.cueTime <= seekContainerTime {
			latestIdx = i
		}
	}
	if latestIdx < 0 {
		return 0, false
	}
	return idx.pgs[latestIdx].recoverAt, true
}

func (idx *bitmapSubtitleSeekIndex) resolveTimed(seekContainerTime time.Duration) (time.Duration, bool) {
	hasCueAtOrBefore := false
	for _, c := range idx.timed {
		if c.start <= seekContainerTime {
			hasCueAtOrBefore = true
			break
		}
	}
	if !hasCueAtOrBefore {
		return 0, false
	}
	return resolveStagedTimedBitmapSeek(idx.timed, seekContainerTime), true
}

// resolveStagedTimedBitmapSeek chooses the earliest cue still active at
// seekContainerTime for duration-bearing bitmap tracks (VobSub/DVB), else the
// latest open-ended cue at or before seekContainerTime, else the next future
// cue, else the latest past cue.
func resolveStagedTimedBitmapSeek(cues []timedBitmapCue, seekContainerTime time.Duration) time.Duration {
	var (
		earliestActive time.Duration
		hasActive      bool
		latestOpen     time.Duration
		hasOpen        bool
		earliestFuture time.Duration
		hasFuture      bool
		latestPast     time.Duration
	)
	for _, c := range cues {
		if c.start > seekContainerTime {
			if !hasFuture || c.start < earliestFuture {
				earliestFuture = c.start
				hasFuture = true
			}
			continue
		}
		latestPast = c.start
		if c.duration <= 0 {
			if !hasOpen || c.start >= latestOpen {
				latestOpen = c.start
				hasOpen = true
			}
			continue
		}
		if c.start+c.duration > seekContainerTime && (!hasActive || c.start < earliestActive) {
			earliestActive = c.start
			hasActive = true
		}
	}
	if hasActive {
		return earliestActive
	}
	if hasOpen {
		return latestOpen
	}
	if hasFuture {
		return earliestFuture
	}
	return latestPast
}

type pgsCueGroup struct {
	cueTime         time.Duration
	hasPCS          bool
	isSelfContained bool
	isClear         bool
}

// buildPGSRecoveryPoints precomputes, for every distinct PGS cue timestamp in
// the staged track, the safe container-timeline restart point while preserving
// physical file (decoder) order.
//
// In HDMV PGS, Epoch Start (0x80) flushes and rebuilds decoder state, and
// Acquisition Point (0x40) refreshes decoder state for random access, whereas
// Normal Case (0x00) display sets—including 0-object clears—preserve palette
// and object buffers within the current epoch. A clear is therefore safe to
// seek to directly only when no subsequent non-self-contained display set
// precedes the next Epoch Start / Acquisition Point (or EOF); otherwise both
// seeks into the blank gap and seeks into later updates rewind to the enclosing
// self-contained display set (or the start of the staged track if none precedes
// them). When quantized timestamps go backward in file order, nonMonotonic is
// reported so resolvePGS conservatively replays the staged track from the
// beginning instead of seeking past an earlier-in-file display set.
func buildPGSRecoveryPoints(packets []embeddedsub.Packet, scale int64) ([]pgsRecoveryPoint, time.Duration, bool) {
	groups := make([]pgsCueGroup, 0, len(packets))
	firstCueTime := mksCueTime(packets[0].PTS, scale)
	nonMonotonic := false
	for i := 0; i < len(packets); {
		cueTime := mksCueTime(packets[i].PTS, scale)
		if cueTime < firstCueTime {
			firstCueTime = cueTime
		}
		if len(groups) > 0 && cueTime < groups[len(groups)-1].cueTime {
			nonMonotonic = true
		}
		end := i + 1
		for end < len(packets) && mksCueTime(packets[end].PTS, scale) == cueTime {
			end++
		}
		info := inspectPGSPackets(packets[i:end])
		groups = append(groups, pgsCueGroup{
			cueTime:         cueTime,
			hasPCS:          info.hasPCS,
			isSelfContained: info.hasSelfContained,
			isClear:         info.hasPCS && info.lastNumObjects == 0,
		})
		i = end
	}

	enclosing := make([]time.Duration, len(groups))
	lastSelfContained := firstCueTime
	for i, g := range groups {
		if g.isSelfContained {
			lastSelfContained = g.cueTime
		}
		enclosing[i] = lastSelfContained
	}

	points := make([]pgsRecoveryPoint, len(groups))
	futureNeedsEpochState := false
	for i := len(groups) - 1; i >= 0; i-- {
		g := groups[i]
		switch {
		case g.isSelfContained:
			points[i] = pgsRecoveryPoint{cueTime: g.cueTime, recoverAt: g.cueTime}
			futureNeedsEpochState = false
		case g.hasPCS && g.isClear && !futureNeedsEpochState:
			points[i] = pgsRecoveryPoint{cueTime: g.cueTime, recoverAt: g.cueTime}
		default:
			points[i] = pgsRecoveryPoint{cueTime: g.cueTime, recoverAt: enclosing[i]}
			futureNeedsEpochState = true
		}
	}
	return points, firstCueTime, nonMonotonic
}

type pgsPacketInfo struct {
	hasPCS           bool
	hasSelfContained bool
	lastNumObjects   byte
}

// inspectPGSPackets scans Matroska S_HDMV/PGS packet payloads (3-byte segment
// headers: 1-byte type, 2-byte big-endian length) for Presentation Composition
// Segments (0x16) and Palette/Object Definition Segments (0x14/0x15) to
// classify whether a timestamp group starts a self-contained display set
// (Epoch Start 0x80, or Acquisition Point 0x40 carrying objects or palette/
// object definitions), clears the screen (0 composition objects), or is an
// incremental Normal Case update (0x00).
func inspectPGSPackets(packets []embeddedsub.Packet) pgsPacketInfo {
	const (
		pgsSegmentPDS           = 0x14
		pgsSegmentODS           = 0x15
		pgsSegmentPCS           = 0x16
		pgsPCSMinPayloadLen     = 11
		pgsPCSCompStateOffset   = 7
		pgsPCSNumObjectsOffset  = 10
		pgsCompStateMask        = 0xc0
		pgsCompStateAcquisition = 0x40
		pgsCompStateEpochStart  = 0x80
	)
	var (
		info           pgsPacketInfo
		hasAcquisition bool
		acqHasObjects  bool
		hasStateDef    bool
	)
	for _, p := range packets {
		data := p.Data
		for pos := 0; pos+3 <= len(data); {
			kind := data[pos]
			segLen := int(binary.BigEndian.Uint16(data[pos+1 : pos+3]))
			pos += 3
			if pos+segLen > len(data) {
				break
			}
			switch kind {
			case pgsSegmentPDS, pgsSegmentODS:
				hasStateDef = true
			case pgsSegmentPCS:
				if segLen >= pgsPCSMinPayloadLen {
					info.hasPCS = true
					compState := data[pos+pgsPCSCompStateOffset] & pgsCompStateMask
					numObjects := data[pos+pgsPCSNumObjectsOffset]
					info.lastNumObjects = numObjects
					switch compState {
					case pgsCompStateEpochStart:
						info.hasSelfContained = true
					case pgsCompStateAcquisition:
						hasAcquisition = true
						if numObjects > 0 {
							acqHasObjects = true
						}
					}
				}
			}
			pos += segLen
		}
	}
	if hasAcquisition && (acqHasObjects || hasStateDef) {
		info.hasSelfContained = true
	}
	return info
}
