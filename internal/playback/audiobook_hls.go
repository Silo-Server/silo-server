package playback

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/mediacontainer"
	"github.com/Silo-Server/silo-server/internal/nodesource"
)

// AudiobookFile is one file of a book that TranscodeOpts.AudiobookFiles plays
// as part of a single timeline.
type AudiobookFile struct {
	// MediaFileID is the file's catalog row. A transcode node is granted
	// each file by it; FFmpeg never reads it.
	MediaFileID int `json:"media_file_id,omitempty"`
	// Path is the input FFmpeg reads: the catalog path, or on a transcode
	// node the path or relay URL of the source the core granted.
	Path string `json:"path"`
	// Duration is the file's length on the book's timeline, in seconds. The
	// file is cut, or followed by silence, to exactly this length, so every
	// segment sits where the book's track offsets put it.
	Duration float64 `json:"duration"`
}

// PlayAudiobookHLSV1 is the recipe card play method of an audiobook HLS run
// (RecipeCard.AudiobookFiles). It is its own method, not PlayTranscode, so a
// binary that predates it, which would transcode only the card's InputPath,
// refuses the card rather than rebuilding a stream of the wrong bytes.
const PlayAudiobookHLSV1 PlayMethod = "audiobook_hls_v1"

// IsAudiobookHLSRecipe reports whether c is the card of an audiobook HLS run.
func (c RecipeCard) IsAudiobookHLSRecipe() bool {
	return c.PlayMethod == PlayAudiobookHLSV1 && len(c.AudiobookFiles) > 0
}

// audiobookConcatListName is the ffconcat list an audiobook HLS run reads,
// written into its output directory. It is no segment name, so neither the
// stale-segment cleanup nor a segment route ever touches it.
const audiobookConcatListName = "audiobook.ffconcat"

// errAudiobookFiles reports an audiobook recipe that cannot form a timeline.
var errAudiobookFiles = errors.New("audiobook HLS needs files with positive durations")

// audiobookHLS reports whether opts is an audiobook HLS run.
func audiobookHLS(opts TranscodeOpts) bool {
	return len(opts.AudiobookFiles) > 0
}

// writeAudiobookConcatList writes the ffconcat list of an audiobook HLS run
// into its output directory. Each entry declares its duration, so FFmpeg can
// seek anywhere in the book without opening the files before it, and ends at
// that duration (outpoint), so a file longer than the catalog says cannot
// overlap the next one; a shorter one leaves a gap the AAC encoder's
// aresample fills with silence.
//
// On a transcode node that reads its sources through the core, an entry is
// the relay URL of its file's source. The argv guard cannot see a URL inside
// the list, so the entry names it itself, followed by the directives that hold
// it to the relay (nodesource.ConcatEntryOptions), as a trickplay Samples list
// does; buildAudiobookHLSArgs opens such a list with the relay's protocols.
// Each file is its own relayed source with its own grant, so FFmpeg still
// opens only the file it plays, and the timeline is the same either way.
func writeAudiobookConcatList(opts TranscodeOpts) error {
	var b strings.Builder
	b.WriteString("ffconcat version 1.0\n")
	start := 0.0
	for i, end := range audiobookFileEnds(opts.AudiobookFiles) {
		f := opts.AudiobookFiles[i]
		if f.Duration <= 0 {
			return errAudiobookFiles
		}
		entry, err := audiobookConcatEntry(f.Path)
		if err != nil {
			return fmt.Errorf("audiobook file: %w", err)
		}
		duration := formatConcatDuration(end - start)
		b.WriteString(entry + "duration " + duration + "\noutpoint " + duration + "\n")
		start = end
	}
	return os.WriteFile(filepath.Join(opts.OutputDir, audiobookConcatListName), []byte(b.String()), 0o600)
}

// audiobookFileEnds returns where each file ends on the book's timeline, in
// whole milliseconds, like the start buildAudiobookHLSArgs gives FFmpeg. A file
// that ended a fraction of one after the second a run starts at would still be
// the file FFmpeg starts in, and it decodes the whole run with that file's
// setup. It can still start there when that file's own timestamps begin below
// zero, as an edit list for encoder delay makes them. Every file keeps at least
// a millisecond.
func audiobookFileEnds(files []AudiobookFile) []float64 {
	ends := make([]float64, len(files))
	total, last := 0.0, 0.0
	for i, f := range files {
		total += f.Duration
		last = roundToMillisecond(max(total, last+0.001))
		ends[i] = last
	}
	return ends
}

func roundToMillisecond(seconds float64) float64 { return math.Round(seconds*1000) / 1000 }

// formatConcatDuration is a file's length as the list states it.
func formatConcatDuration(seconds float64) string {
	return strconv.FormatFloat(seconds, 'f', 6, 64)
}

// audiobookConcatEntry is the file directive of one input of the list, with
// the relay's restrictions after a relayed input. fspath refuses to name a
// relayed input in an ffconcat list, since only a list that restricts each
// such entry may.
func audiobookConcatEntry(input string) (string, error) {
	if !fspath.IsRelayed(input) {
		fileURL, err := fspath.FFConcatFileURL(input)
		return "file " + fileURL + "\n" + mediacontainer.LocalConcatEntryOptions(), err
	}
	if strings.ContainsAny(input, "'\\\n\r\x00") {
		return "", errors.New("a relayed input must be a plain URL")
	}
	return "file '" + input + "'\n" + nodesource.ConcatEntryOptions, nil
}

// audiobookRelayed reports whether any input of an audiobook HLS run is a
// relayed source.
func audiobookRelayed(opts TranscodeOpts) bool {
	return slices.ContainsFunc(opts.AudiobookFiles, func(f AudiobookFile) bool { return fspath.IsRelayed(f.Path) })
}

// buildAudiobookHLSArgs is buildFFmpegArgs for an audiobook HLS run: the
// book's files as one input, its first audio stream encoded to AAC (cover
// art and every other stream dropped), and MPEG-TS segments with the same
// names, playlist and timestamp policy as an encoded transcode, so segment
// recovery, pruning, throttling and the learned stream end work unchanged.
// A seek is a position in the book.
//
// FFmpeg logs repeats as they come, not as a count when another line follows or
// it exits: audioConversionGuard tells from a message's time which file it is
// about. repeatedLines keeps them out of the session's log.
func buildAudiobookHLSArgs(opts TranscodeOpts) []string {
	args := []string{
		ffmpegHideBannerArg,
		ffmpegLogLevelArg, "repeat+" + ffmpegErrorLogLevel,
		"-fflags", "+genpts+fastseek",
	}
	if opts.SeekSeconds > 0 {
		args = append(args, "-ss", fmt.Sprintf("%.3f", roundToMillisecond(opts.SeekSeconds)))
	}
	// The list is a local file; relayed entries add the relay's protocols,
	// and the list's own demuxer is the only one its input may use.
	listInput := []string{ffmpegProtocolWhitelistArg, ffmpegProtocolFile, ffmpegFormatWhitelistArg, ffmpegConcatDemuxer}
	if audiobookRelayed(opts) {
		listInput = []string{ffmpegProtocolWhitelistArg, ffmpegProtocolFile + "," + nodesource.ProtocolWhitelist, ffmpegFormatWhitelistArg, ffmpegConcatDemuxer}
	}
	args = append(args, listInput...)
	args = append(args,
		"-f", ffmpegConcatDemuxer, "-safe", "0",
		"-i", filepath.Join(opts.OutputDir, audiobookConcatListName),
		"-map_metadata", "-1",
		"-map_chapters", "-1",
		"-map", "0:a:0",
		"-vn", "-sn", "-dn",
	)
	args = appendTimestampNormalizationArgs(args, opts)
	args = appendAudioArgs(args, opts)
	args = append(args,
		"-max_muxing_queue_size", "2048",
		"-max_delay", strconv.Itoa(hlsMuxMaxDelayMicros),
		"-f", "hls",
		"-hls_time", strconv.Itoa(opts.SegmentDuration),
		"-hls_list_size", strconv.Itoa(maxSyntheticManifestSegments),
		"-hls_segment_type", OutputContainerMPEGTS,
		"-hls_flags", "independent_segments+temp_file",
		"-hls_segment_filename", filepath.Join(opts.OutputDir, "seg_%05d.ts"),
	)
	if opts.StartSegmentNumber > 0 {
		args = append(args, "-start_number", strconv.Itoa(opts.StartSegmentNumber))
	}
	return append(args, filepath.Join(opts.OutputDir, "stream.m3u8"))
}
