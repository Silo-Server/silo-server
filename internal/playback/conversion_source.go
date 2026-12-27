package playback

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

const (
	// conversionSourceStatTimeout bounds the stats before a run, which can hold
	// the session's lifecycle lock while a mount hangs.
	conversionSourceStatTimeout = 5 * time.Second
	// audioProfileProbeTimeout covers a cold disk or mount.
	audioProfileProbeTimeout = 5 * time.Second
	// joinedReadAheadSegments is more than FFmpeg reads past the last segment
	// it finished: the segment it is writing, and what its queues hold.
	joinedReadAheadSegments = 2
)

// conversionSource is the audio one FFmpeg run converts, described before
// FFmpeg opens it. What the run finds out holds for the files as they were
// then: a file replaced during the run has another key, and the replacement
// must not inherit the answer.
type conversionSource struct {
	bin        string
	audioIndex int
	files      []conversionFile
	// key names the whole source. For a whole file it is the file's own
	// audioTrackProbeKey, which AudioTrackDecodes asks sharedAudioDecodeProbe
	// for. For an audiobook, in sharedAudiobookFailures, it names the list with
	// the length played of each file: FFmpeg decodes every file with the first
	// one's setup, so a file can fail there and still decode on its own, and a
	// shorter length can leave out the part that failed. It is empty when a
	// file could not be stat'd.
	key string

	// Where a joined run started and writes, to tell which files it has read.
	seekSeconds, segmentSeconds float64
	startSegment                int
	outputDir                   string
	// inherited are the segments of the run it replaced, as they were just
	// before FFmpeg started.
	inherited map[int]time.Time
}

// audiobookFailures remembers how far a failed conversion rules out others of
// the same audiobook. The key is a conversionSource's, and the value the
// position on the book's timeline before which a run is refused: one that starts
// where the file that failed ends, or later, never reads it.
type audiobookFailures struct {
	mu    sync.Mutex
	until map[string]float64
}

var sharedAudiobookFailures audiobookFailures

func (f *audiobookFailures) cover(key string, startSeconds float64) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	until, failed := f.until[key]
	return failed && startSeconds < until
}

func (f *audiobookFailures) remember(key string, until float64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.until == nil {
		f.until = make(map[string]float64)
	}
	if _, exists := f.until[key]; !exists && len(f.until) >= maxSourceProbeEntries {
		// Any of them. Forgetting one costs one more failed conversion.
		for other := range f.until {
			delete(f.until, other)
			break
		}
	}
	f.until[key] = max(f.until[key], until)
}

// conversionFile is one file of a conversionSource. start and duration place it
// on an audiobook's timeline, and FFmpeg reads no further than duration. Both
// are zero for a whole file.
type conversionFile struct {
	path, key       string
	start, duration float64
	// profile is ffprobe's answer, once profiled.
	profile  string
	profiled bool
}

// errConversionFileReplaced reports a file replaced or removed during the run.
var errConversionFileReplaced = errors.New("conversion source was replaced")

func (f conversionFile) end() float64 { return f.start + f.duration }

// newConversionSource describes a run over a single file.
func newConversionSource(ctx context.Context, bin, inputPath string, audioIndex int) *conversionSource {
	c := &conversionSource{bin: ResolveFFmpegPath(bin), audioIndex: max(audioIndex, 0), files: []conversionFile{{path: inputPath}}}
	c.identify(ctx)
	return c
}

// transcodeConversionSource describes a run of opts, or is nil when that run
// copies the audio.
func transcodeConversionSource(ctx context.Context, opts TranscodeOpts) *conversionSource {
	if !TranscodesAudio(opts.TargetCodecAudio) {
		return nil
	}
	if !audiobookHLS(opts) {
		return newConversionSource(ctx, opts.FFmpegPath, opts.InputPath, opts.AudioTrackIndex)
	}
	c := &conversionSource{
		bin:            ResolveFFmpegPath(opts.FFmpegPath), // buildAudiobookHLSArgs maps the first audio track
		seekSeconds:    opts.SeekSeconds,
		segmentSeconds: float64(opts.SegmentDuration),
		startSegment:   opts.StartSegmentNumber,
		outputDir:      opts.OutputDir,
	}
	at := 0.0
	for _, file := range opts.AudiobookFiles {
		c.files = append(c.files, conversionFile{path: file.Path, start: at, duration: file.Duration})
		at += file.Duration
	}
	c.identify(ctx)
	return c
}

func (c *conversionSource) identify(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, conversionSourceStatTimeout)
	defer cancel()
	list := sha256.New()
	complete := true
	for i := range c.files {
		file := &c.files[i]
		file.key = audioTrackProbeKey(ctx, c.bin, file.path, c.audioIndex)
		complete = complete && file.key != ""
		_, _ = list.Write([]byte(file.key + "|" + formatConcatDuration(file.duration) + "\n"))
	}
	switch {
	case !complete:
	case !c.audiobook():
		c.key = c.files[0].key
	default:
		c.key = "list|" + hex.EncodeToString(list.Sum(nil))
	}
}

// audiobook reports whether the run reads a list of files with their lengths.
func (c *conversionSource) audiobook() bool { return c.files[0].duration > 0 }

// knownUndecodable reports whether FFmpeg already failed on audio this run
// would read. A nil source, whose audio is copied, never did.
func (c *conversionSource) knownUndecodable() bool {
	switch {
	case c == nil:
		return false
	case c.audiobook():
		return sharedAudiobookFailures.cover(c.key, c.seekSeconds)
	default:
		return knownUndecodable(c.key)
	}
}

// confirmUndecodable reports whether a message about a missing AAC decoder,
// read at since, means this source cannot be converted, and records that so the
// next plan or run refuses it. A damaged packet of ordinary AAC can draw the
// same message, and playback should carry on past that, so only xHE-AAC counts.
// answered is false when a file could not be checked. Only one call runs at a
// time.
func (c *conversionSource) confirmUndecodable(ctx context.Context, since time.Time) (undecodable, answered bool) {
	if c.knownUndecodable() {
		return true, true
	}
	ctx, cancel := context.WithTimeout(ctx, audioProfileProbeTimeout)
	defer cancel()
	files, decoded := c.filesRead(since)
	answered = true
	for _, file := range files {
		profile, err := c.profile(ctx, file)
		switch {
		case errors.Is(err, errConversionFileReplaced):
			// Nothing can tell what the run was reading, so stop it without an
			// answer about either file.
			return true, true
		case err != nil:
			answered = false
		case strings.EqualFold(profile, audioProfileXHEAAC):
			c.rememberUndecodable(file, decoded)
			return true, true
		}
	}
	return false, answered
}

func (c *conversionSource) rememberUndecodable(file *conversionFile, decoded float64) {
	if c.key == "" {
		return
	}
	if c.audiobook() {
		sharedAudiobookFailures.remember(c.key, c.failsUntil(file, decoded))
	}
	if len(c.files) == 1 {
		// Decoded with its own setup, so the whole file fails too.
		sharedAudioDecodeProbe.remember(file.key, false)
	}
}

// profile returns the audio profile of a file of this source. It keeps an
// answer, because a damaged file can draw many messages.
func (c *conversionSource) profile(ctx context.Context, file *conversionFile) (string, error) {
	if file.profiled {
		return file.profile, nil
	}
	profile, err := audioTrackProfile(ctx, c.bin, file.path, c.audioIndex)
	// Checked after the probe, so an unchanged key vouches for what the probe
	// read.
	current := audioTrackProbeKey(ctx, c.bin, file.path, c.audioIndex)
	switch {
	case ctx.Err() != nil:
		return "", ctx.Err()
	case file.key != "" && current != file.key:
		return "", errConversionFileReplaced
	case err != nil:
		return "", err
	}
	file.profile, file.profiled = profile, true
	return profile, nil
}

// segments returns when each segment in outputDir was written, by number.
func (c *conversionSource) segments() map[int]time.Time {
	written := make(map[int]time.Time)
	entries, _ := os.ReadDir(c.outputDir)
	for _, entry := range entries {
		if number, err := ParseSegmentNumber(entry.Name()); err == nil {
			if info, err := entry.Info(); err == nil {
				written[number] = info.ModTime()
			}
		}
	}
	return written
}

// noteInherited must run between the end of the replaced run and the start of
// this one.
func (c *conversionSource) noteInherited() {
	if c != nil && len(c.files) > 1 {
		c.inherited = c.segments()
	}
}

// filesRead returns the files the run can have read when FFmpeg logged a
// message at since, and the position it had decoded without one. FFmpeg does
// not say which file of a joined book the message is about. The files that
// reach past that position come first, in order, then the ones before it,
// which can still have given FFmpeg its decoder setup. Files before the seek
// are never read.
func (c *conversionSource) filesRead(since time.Time) (read []*conversionFile, decoded float64) {
	if len(c.files) == 1 {
		return []*conversionFile{&c.files[0]}, c.seekSeconds
	}
	head, before := c.startSegment-1, c.startSegment-1
	for number, written := range c.segments() {
		if written.Equal(c.inherited[number]) {
			continue
		}
		head = max(head, number)
		if written.Before(since.Add(-decoderMessageLag)) {
			before = max(before, number)
		}
	}
	decoded = max(c.seekSeconds, float64(before+1)*c.segmentSeconds)
	reached := max(c.seekSeconds, float64(head+1)*c.segmentSeconds) + joinedReadAheadSegments*c.segmentSeconds
	var earlier []*conversionFile
	for i := range c.files {
		file := &c.files[i]
		switch {
		case file.end() <= c.seekSeconds || file.start >= reached:
		case file.end() <= decoded:
			earlier = append(earlier, file)
		default:
			read = append(read, file)
		}
	}
	slices.Reverse(earlier)
	return append(read, earlier...), decoded
}

// failsUntil returns the position before which another run would read the audio
// this one failed on. file is the xHE-AAC file it was traced to, and decoded is
// how far the run got before. As for a file on its own, one unsupported part
// rules out all of that file, down to a last segment it shares with the next
// file. Past the last file there is nothing to play.
func (c *conversionSource) failsUntil(file *conversionFile, decoded float64) float64 {
	from := max(decoded, file.start)
	for _, failed := range c.files[:len(c.files)-1] {
		// In milliseconds, like the start buildAudiobookHLSArgs gives FFmpeg.
		// Summed lengths can land just past the second they mean.
		if end := math.Round(failed.end()*1000) / 1000; end > from {
			return end
		}
	}
	return math.Inf(1)
}

// audioTrackProfile returns the profile ffprobe reports for one audio track.
func audioTrackProfile(ctx context.Context, bin, inputPath string, audioIndex int) (string, error) {
	profile, err := fspath.CommandContext(ctx, ffprobePathFromFFmpeg(bin),
		"-v", "error",
		"-select_streams", "a:"+strconv.Itoa(audioIndex),
		"-show_entries", "stream=profile",
		"-of", "default=noprint_wrappers=1:nokey=1",
		inputPath,
	).Output()
	return strings.TrimSpace(string(profile)), err
}
