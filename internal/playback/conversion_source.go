package playback

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"slices"
	"strconv"
	"strings"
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
	// key names the whole source in sharedAudioDecodeProbe. For a whole file it
	// is the file's own audioTrackProbeKey, which AudioTrackDecodes asks for.
	// For an audiobook it names the list with the length played of each file:
	// FFmpeg decodes every file with the first one's setup, so a file can fail
	// there and still decode on its own, and a shorter length can leave out
	// the part that failed. It is empty when a file could not be stat'd.
	key string

	// Where a joined run started and writes, to tell which files it has read.
	seekSeconds, segmentSeconds float64
	startSegment                int
	outputDir                   string
}

// conversionFile is one file of a conversionSource. start and duration place it
// on an audiobook's timeline, and FFmpeg reads no further than duration. Both
// are zero for a whole file.
type conversionFile struct {
	path, key       string
	start, duration float64
}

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
	case c.files[0].duration == 0:
		c.key = c.files[0].key
	default:
		c.key = "list|" + hex.EncodeToString(list.Sum(nil))
	}
}

// knownUndecodable reports whether FFmpeg already failed on this source. A nil
// source, whose audio is copied, never did.
func (c *conversionSource) knownUndecodable() bool {
	return c != nil && knownUndecodable(c.key)
}

// confirmUndecodable reports whether a message about a missing AAC decoder
// means this source cannot be converted, and records that so the next plan or
// run refuses it. A damaged packet of ordinary AAC can draw the same message,
// and playback should carry on past that, so only xHE-AAC counts.
func (c *conversionSource) confirmUndecodable(ctx context.Context) bool {
	if c.knownUndecodable() {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, audioProfileProbeTimeout)
	defer cancel()
	for _, file := range c.filesRead() {
		profile, err := audioTrackProfile(ctx, c.bin, file.path, c.audioIndex)
		// Checked after the probe, so an unchanged key vouches for what the
		// probe read.
		current := audioTrackProbeKey(ctx, c.bin, file.path, c.audioIndex)
		if ctx.Err() != nil {
			return false
		}
		if file.key != "" && current != file.key {
			// Replaced or removed. Nothing can tell what the run was reading,
			// so stop it without an answer about either file.
			return true
		}
		if err == nil && strings.EqualFold(profile, audioProfileXHEAAC) {
			if c.key != "" {
				sharedAudioDecodeProbe.remember(c.key, false)
				if len(c.files) == 1 {
					// Decoded with its own setup, so the whole file fails too.
					sharedAudioDecodeProbe.remember(file.key, false)
				}
			}
			return true
		}
	}
	return false
}

// filesRead returns the files the run can have read so far, the latest first.
// FFmpeg does not say which file of a joined book a message is about, and the
// files before the seek are never read.
func (c *conversionSource) filesRead() []conversionFile {
	if len(c.files) == 1 {
		return c.files
	}
	head := c.startSegment - 1
	entries, _ := os.ReadDir(c.outputDir)
	for _, entry := range entries {
		if number, err := ParseSegmentNumber(entry.Name()); err == nil {
			head = max(head, number)
		}
	}
	reached := max(c.seekSeconds, float64(head+1)*c.segmentSeconds) + joinedReadAheadSegments*c.segmentSeconds
	var read []conversionFile
	for _, file := range c.files {
		if file.start+file.duration > c.seekSeconds && file.start < reached {
			read = append(read, file)
		}
	}
	slices.Reverse(read)
	return read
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
