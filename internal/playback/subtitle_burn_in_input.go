package playback

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
	// stageSubtitleReadTimeout bounds the shared read of a whole track,
	// which outlives the start that began it. On storage where each read
	// waits on the network a long track takes longer than one start's
	// budget; the read finishes anyway, and a retry joins it or finds its
	// packets kept (stagedSubtitlePackets).
	stageSubtitleReadTimeout = 2 * time.Minute
	// stagedPacketsTTL and stagedPacketsMaxBytes bound the packets of
	// finished track reads kept for the next start: the user picking the
	// track again after a start that ran out of time, or another session of
	// the same file.
	stagedPacketsTTL      = 10 * time.Minute
	stagedPacketsMaxBytes = 128 << 20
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
)

// errStagedSubtitleFontsTooLarge refuses to stage a track whose source has
// more fonts than staging writes: libass reading the media file would load
// them all.
var errStagedSubtitleFontsTooLarge = errors.New("subtitle burn-in: source has more font attachments than can be staged")

// stagedSubtitleReads shares one read of a track among the starts that stage
// it at the same time: embeddedsub refuses a second read of the same track
// while one runs.
var stagedSubtitleReads singleflight.Group

// stagedSubtitlePackets keeps the packets of finished track reads.
var stagedSubtitlePackets = newStagedPacketCache(stagedPacketsMaxBytes, stagedPacketsTTL, time.Now)

// readStagedSubtitleTrack reads a whole track through the index; tests
// replace it.
var readStagedSubtitleTrack = func(ctx context.Context, path string, idx *embeddedsub.Index, number uint64) ([]embeddedsub.Packet, error) {
	res, err := embeddedsub.ReadPackets(ctx, path, idx, number, embeddedsub.WholeFrom, embeddedsub.WholeTo,
		embeddedsub.ReadOptions{MaxBytes: stageSubtitleMaxBytes, Concurrency: stageSubtitleReadConcurrency})
	if err != nil {
		return nil, err //nolint:wrapcheck // The caller branches on embeddedsub.ErrReadBusy.
	}
	return res.Packets, nil
}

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

// readStagedSubtitleTrackWithin gives one read attempt the whole read
// deadline. A busy slot answers at once, so the wait for a slot never eats
// into the time of the read that gets one.
func readStagedSubtitleTrackWithin(ctx context.Context, path string, idx *embeddedsub.Index, number uint64) ([]embeddedsub.Packet, error) {
	ctx, cancel := context.WithTimeout(ctx, stageSubtitleReadTimeout)
	defer cancel()
	return readStagedSubtitleTrack(ctx, path, idx, number)
}

// stagedSubtitleWaiters counts, per shared read key, the starts still waiting
// for that read. A start that gives up while every read slot is busy leaves,
// so the shared read stops asking for a slot once no start waits for it.
var (
	stagedSubtitleWaitersMu sync.Mutex
	stagedSubtitleWaiters   = map[string]int{}
)

func waitForStagedSubtitleRead(key string) (leave func()) {
	stagedSubtitleWaitersMu.Lock()
	stagedSubtitleWaiters[key]++
	stagedSubtitleWaitersMu.Unlock()
	return func() {
		stagedSubtitleWaitersMu.Lock()
		if stagedSubtitleWaiters[key]--; stagedSubtitleWaiters[key] <= 0 {
			delete(stagedSubtitleWaiters, key)
		}
		stagedSubtitleWaitersMu.Unlock()
	}
}

func stagedSubtitleReadWanted(key string) bool {
	stagedSubtitleWaitersMu.Lock()
	defer stagedSubtitleWaitersMu.Unlock()
	return stagedSubtitleWaiters[key] > 0
}

// readStagedSubtitlePackets reads a whole track through the index, shared
// with every other start staging it now, or returns the packets a finished
// read kept. The read runs to its own deadline when the start that began it
// gives up, so the starts that joined it, or a retry of the same start, still
// get its packets.
func readStagedSubtitlePackets(ctx context.Context, path string, idx *embeddedsub.Index, number uint64) ([]embeddedsub.Packet, error) {
	key := fmt.Sprintf("%s\x00%d\x00%d\x00%d", path, idx.Size, idx.ModTime.UnixNano(), number)
	if packets, ok := cachedStagedPackets(ctx, key, path, idx); ok {
		return packets, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	leave := waitForStagedSubtitleRead(key)
	defer leave()
	// A start can join a shared read that another start's budget ends: that
	// read answers busy, or made no attempt at all when that budget ended
	// before it began, and this start asks again while its own budget lasts.
	admitBy := stagedReadAdmitBy(ctx)
	for {
		packets, err := joinStagedSubtitleRead(ctx, key, path, idx, number, admitBy)
		retry := errors.Is(err, embeddedsub.ErrReadBusy) || errors.Is(err, errStagedReadNotAttempted)
		if !retry || ctx.Err() != nil || !time.Now().Before(admitBy) {
			return packets, err
		}
	}
}

// errStagedReadNotAttempted is a shared read's answer when it made no attempt:
// the budget of the start that began it ended first, or no start waited. It
// is a deadline to that start, and a start that joined with time left asks
// again.
var errStagedReadNotAttempted = fmt.Errorf("subtitle burn-in: no staged read attempt within the budget: %w", context.DeadlineExceeded)

// stagedReadAdmitBy is when a start stops waiting for a read slot: the end
// of its own budget, or the staging timeout when it has no deadline.
func stagedReadAdmitBy(ctx context.Context) time.Time {
	admitBy := time.Now().Add(stageSubtitleTimeout)
	if deadline, ok := ctx.Deadline(); ok && deadline.Before(admitBy) {
		admitBy = deadline
	}
	return admitBy
}

// stagedSourceMatches reports whether the source on disk is still the
// version the index read. A kept read is keyed by that version, but the file
// can change after the index checked it, and the read itself would refuse it.
// path is an fspath path or a relayed input. The check ends with ctx, even
// while a stalled mount holds the stat.
var stagedSourceMatches = func(ctx context.Context, path string, idx *embeddedsub.Index) bool {
	info, err := fspath.StatContext(ctx, path)
	return err == nil && info.Size() == idx.Size && info.ModTime().UnixNano() == idx.ModTime.UnixNano()
}

// cachedStagedPackets returns the packets a finished read kept, while the
// source is still the version they were read from.
func cachedStagedPackets(ctx context.Context, key, path string, idx *embeddedsub.Index) ([]embeddedsub.Packet, bool) {
	packets, ok := stagedSubtitlePackets.get(key)
	if !ok || !stagedSourceMatches(ctx, path, idx) {
		return nil, false
	}
	return packets, true
}

func joinStagedSubtitleRead(ctx context.Context, key, path string, idx *embeddedsub.Index, number uint64, admitBy time.Time) ([]embeddedsub.Packet, error) {
	read := stagedSubtitleReads.DoChan(key, func() (any, error) {
		detached := context.WithoutCancel(ctx)
		// A read that finished after the check above has kept its packets.
		// The check ends with this start's budget, so a stalled stat doesn't
		// hold the shared key.
		checkCtx, cancelCheck := context.WithDeadline(detached, admitBy)
		packets, ok := cachedStagedPackets(checkCtx, key, path, idx)
		cancelCheck()
		if ok {
			return packets, nil
		}
		// Waiting for a read slot keeps what is left of the start's own
		// budget: only a read that got a slot runs to the longer deadline,
		// so a busy process isn't left with retries no start waits for.
		//
		// Every attempt, the first one too, starts only within the budget
		// and while a start still waits: the shared read can begin after
		// the start that asked for it has already given up. A read that got
		// a slot keeps its own deadline either way.
		lastErr := errStagedReadNotAttempted
		for time.Now().Before(admitBy) && stagedSubtitleReadWanted(key) {
			packets, err := readStagedSubtitleTrackWithin(detached, path, idx, number)
			if !errors.Is(err, embeddedsub.ErrReadBusy) {
				if err != nil {
					return nil, err
				}
				stagedSubtitlePackets.put(key, packets)
				return packets, nil
			}
			lastErr = err
			<-time.After(min(time.Until(admitBy), stageSubtitleBusyRetry))
		}
		return nil, lastErr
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

// writeAttachedSubtitleFonts stages a Matroska source's fonts using their
// stream indexes as file names. Try to read the attachments without first
// analyzing media packets, then retry with stream analysis if needed.
func writeAttachedSubtitleFonts(ctx context.Context, inputPath, ffmpegPath, dir string) error {
	ffmpegPath = ResolveFFmpegPath(ffmpegPath)
	ffprobePath := ffprobePathFromFFmpeg(ffmpegPath)
	streams, videoStream, err := probeFontAttachmentStreams(ctx, inputPath, ffprobePath, true)
	headerOnly := err == nil && videoStream >= 0
	if !headerOnly && ctx.Err() == nil {
		// Some custom probes reject -nofind_stream_info. A missing video
		// stream also needs the normal probe before mapping the output.
		streams, videoStream, err = probeFontAttachmentStreams(ctx, inputPath, ffprobePath, false)
	}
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
	dumpArgs := args
	if headerOnly {
		dumpArgs = append([]string{"-nofind_stream_info"}, args...)
	}
	out, err := fspath.CommandContext(ctx, ffmpegPath, dumpArgs...).CombinedOutput()
	if err != nil && headerOnly && ctx.Err() == nil {
		// Missing video dimensions can prevent even a zero frame output
		// from opening. Retry with stream analysis and overwrite any files.
		out, err = fspath.CommandContext(ctx, ffmpegPath, args...).CombinedOutput()
	}
	if err != nil {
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

// stagedPacketCache keeps the packets of finished whole-track reads, keyed by
// source path, size, modification time and track number, so a changed file
// is read again. Entries expire after ttl, and the oldest go first when the
// packets would pass maxBytes. A read larger than maxBytes is not kept.
type stagedPacketCache struct {
	maxBytes int64
	ttl      time.Duration
	now      func() time.Time

	mu      sync.Mutex
	bytes   int64
	entries map[string]stagedPacketEntry
}

type stagedPacketEntry struct {
	packets []embeddedsub.Packet
	bytes   int64
	at      time.Time
}

func newStagedPacketCache(maxBytes int64, ttl time.Duration, now func() time.Time) *stagedPacketCache {
	return &stagedPacketCache{maxBytes: maxBytes, ttl: ttl, now: now, entries: map[string]stagedPacketEntry{}}
}

func (c *stagedPacketCache) get(key string) ([]embeddedsub.Packet, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	if c.now().Sub(e.at) > c.ttl {
		c.remove(key)
		return nil, false
	}
	return e.packets, true
}

func (c *stagedPacketCache) put(key string, packets []embeddedsub.Packet) {
	// An exact-length copy frees the spare slots a read appended into, so
	// the size below is all the entry keeps alive.
	packets = append(make([]embeddedsub.Packet, 0, len(packets)), packets...)
	size := stagedPacketBytes(packets)
	if size > c.maxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.remove(key)
	now := c.now()
	for k, e := range c.entries {
		if now.Sub(e.at) > c.ttl {
			c.remove(k)
		}
	}
	for c.bytes+size > c.maxBytes {
		oldest := ""
		for k, e := range c.entries {
			if oldest == "" || e.at.Before(c.entries[oldest].at) {
				oldest = k
			}
		}
		c.remove(oldest)
	}
	c.entries[key] = stagedPacketEntry{packets: packets, bytes: size, at: now}
	c.bytes += size
}

// remove drops key; the caller holds mu.
func (c *stagedPacketCache) remove(key string) {
	if e, ok := c.entries[key]; ok {
		c.bytes -= e.bytes
		delete(c.entries, key)
	}
}

// stagedPacketBytes is the memory packets keep alive, each with the whole
// capacity of its buffers.
func stagedPacketBytes(packets []embeddedsub.Packet) int64 {
	var n int64
	for i := range packets {
		n += packets[i].RetainedBytes()
	}
	return n
}
