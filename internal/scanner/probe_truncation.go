package scanner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/mediaprobe"
	"github.com/Silo-Server/silo-server/internal/processmetrics"
)

// errTruncatedMedia reports a file whose header reads but whose media data
// stops well before the length that header gives, such as a download or copy
// that was cut off. ffprobe reads such a file without an error, so
// IsProbeRejection counts this error as a refusal of the file's content.
var errTruncatedMedia = errors.New("the file's media data ends before the length its header gives")

// truncatedTailSeconds is how far before the end its header gives a file's
// data may stop before the file counts as cut short. A file that plays to
// within a few seconds of its end is left alone. The check reads the file
// from this far before its end.
const truncatedTailSeconds = 5.0

// truncationMarkers are FFmpeg demuxer messages, lowercased, that say a file
// ended before its own structure did: the MP4 demuxer's for a sample that
// lies past the end of the file, and the Matroska demuxer's for an element
// cut off by it.
var truncationMarkers = []string{
	"partial file",
	"file ended prematurely",
}

// indexedContainer reports whether formatName is a container whose header
// says where and how long its media data is: MP4/QuickTime (and so M4A/M4B)
// and Matroska/WebM. Their duration is read, not estimated from the bitrate
// as with MPEG-TS or MP3, so data that stops short of it is missing.
func indexedContainer(formatName string) bool {
	for name := range strings.SplitSeq(formatName, ",") {
		if name == "mov" || name == "matroska" {
			return true
		}
	}
	return false
}

// truncationReadTimeout bounds each read of a file's last seconds. A seek
// usually reads one keyframe interval and a second; a Matroska file whose
// Cues were cut off with its end is read from its start to find them. A read
// that does not finish in time settles nothing (see checkMediaReachesEnd).
const truncationReadTimeout = 30 * time.Second

// truncationReadMaxOutput bounds what one read of a file's last seconds may
// print. That read usually prints tens of KB, but ffprobe prints every packet
// from the keyframe it seeks to: a whole MP4 whose video stops long before its
// audio prints all the audio after the last video keyframe. A read that prints
// more settles nothing.
const truncationReadMaxOutput = 4 << 20

// errTailUnsettled reports a read of a file's last seconds that settled
// nothing: ffprobe failed or timed out, or printed no packet list.
var errTailUnsettled = errors.New("the end of the file could not be read")

// FFprobe reports these media streams in codec_type.
const (
	codecTypeAudio = "audio"
	codecTypeVideo = "video"
)

type tailInterval struct {
	seek, until float64
}

// Compare at the precision FFprobe accepts and reports. Subtracting
// the tail length can otherwise put a boundary just past a valid PTS.
func probeMicros(seconds float64) float64 { return math.Round(seconds * 1e6) }

// FFprobe seeks the video track first in an MP4. If that track starts
// near the end, even the first audio packet it returns can be beyond
// the normal one second window. Keep the original threshold but let
// FFprobe report packets at the first video timestamp.
func tailReadInterval(streams []ffprobeStream, seek, end float64, mp4 bool) tailInterval {
	window := tailInterval{seek, seek + 1}
	if mp4 {
		for _, stream := range streams {
			if !mediaprobe.IsPrimaryVideoStream(stream) {
				continue
			}
			if first := parseFloat(stream.StartTime); probeMicros(first) >= probeMicros(window.until) && first < end {
				window.until = min(first+1, end)
			}
			break
		}
	}
	return window
}

// checkMediaReachesEnd reads a file with an indexed container from
// truncatedTailSeconds before its end and returns errTruncatedMedia when its
// audio and video stop before that point, and ffprobe either found nothing
// to read there in an MP4 (its index points past the end of the file) or
// reported an early end or a corrupt packet there. This keeps a whole file whose
// header overstates its length, which ffprobe reads to its real end without
// complaint, from being called damaged. ffprobe can also end that read
// quietly on a storage error, so a file that looks cut short is read a second
// time, and only two reads that agree make it damaged.
//
// An MP4's duration spans from its first timestamp, so its data ends at
// start plus duration. A Matroska file's end is its duration taken as a
// timestamp: when its timestamps start later, its real end is later still,
// so the check there is only more lenient.
//
// A Matroska file without Cues is not checked: FFmpeg could only reach its
// end by reading every cluster before it, and a file written without Cues,
// such as a live recording, is usually whole.
//
// A read that fails, times out, or prints too much settles nothing. A file
// not marked damaged is then treated as whole; a probe of one already marked
// (markedProbeLimits) fails instead, so it cannot clear the mark without
// checking the file. A storage error ffprobe reports fails the probe either
// way. None of these errors is one IsProbeRejection counts against the file,
// so the probe is retried later.
func checkMediaReachesEnd(ctx context.Context, ffprobePath, filePath string, raw *ffprobeOutput, limits probeLimits, preverified preverifiedTail) error {
	start := parseFloat(raw.Format.StartTime)
	end := parseFloat(raw.Format.Duration)
	// media maps the streams with a timeline to whether they are the file's
	// audio or video; data streams, such as an MP4 timecode track whose one
	// sample sits at the front of the file, and attachments are left out.
	media := make(map[int]bool)
	hasMedia := false
	for _, s := range raw.Streams {
		switch {
		case s.CodecType == codecTypeAudio || mediaprobe.IsPrimaryVideoStream(s):
			media[s.Index], hasMedia = true, true
		case s.CodecType == "subtitle":
			media[s.Index] = false
		}
	}
	if !indexedContainer(raw.Format.FormatName) || !durationIsPositiveFinite(end) || math.IsNaN(start) || math.IsInf(start, 0) || !hasMedia {
		return nil
	}
	mp4 := slices.Contains(strings.Split(raw.Format.FormatName, ","), "mov")
	if mp4 {
		end += start
	}
	seek := max(start, end-truncatedTailSeconds)
	if preverified.whole && preverified.format == raw.Format.FormatName &&
		preverified.from <= seek && seek <= preverified.end && preverified.sameFile(ctx, filePath) {
		return nil
	}
	// Only use a combined read for the same interval as the opening
	// metadata requires. A timestamp on audio or video proves it reaches
	// that point. Leave all other cases to the usual independent checks.
	if preverified.seek > 0 && preverified.format == raw.Format.FormatName &&
		probeMicros(preverified.seek) == probeMicros(seek) && preverified.sameFile(ctx, filePath) {
		for _, packet := range raw.Packets {
			pts, err := strconv.ParseFloat(packet.PTS, 64)
			if err == nil && media[packet.StreamIndex] && !strings.Contains(packet.Flags, "C") &&
				probeMicros(pts) >= probeMicros(seek) && probeMicros(pts) <= probeMicros(end) {
				return nil
			}
		}
	}
	if !mp4 {
		// A header that cannot be parsed leaves the question open, so the
		// file is checked. One that could not be read in time, because the
		// header reads are all busy or the storage stalled, settles nothing:
		// checking anyway could read a whole file without Cues to its end.
		hasCues, _, err := readBoundedProbeFile(ctx, filePath, mediaprobe.MatroskaHasCues, false)
		switch {
		case err == nil && !hasCues:
			slog.DebugContext(ctx, "scanner: Matroska file has no Cues; not checking that it reaches its end", "component", "scanner", "path", filePath)
			return nil
		case errors.Is(err, errMatroskaTracksReadBusy) || errors.Is(err, errMatroskaTracksReadTimeout) || ctx.Err() != nil:
			return ignoreUnsettledTail(ctx, filePath, fmt.Errorf("%w: %s: %w", errTailUnsettled, filePath, err), limits)
		}
	}
	window := tailReadInterval(raw.Streams, seek, end, mp4)
	err := readMediaTail(ctx, ffprobePath, filePath, window, end, media, mp4, limits)
	if !errors.Is(err, errTruncatedMedia) {
		return ignoreUnsettledTail(ctx, filePath, err, limits)
	}
	switch again := readMediaTail(ctx, ffprobePath, filePath, window, end, media, mp4, limits); {
	case again == nil:
		slog.WarnContext(ctx, "scanner: a second read of the end of the file found it whole; check the storage it lives on", "component", "scanner", "path", filePath, "first_read", err)
		return nil
	case errors.Is(again, errTruncatedMedia):
		return err
	default:
		return ignoreUnsettledTail(ctx, filePath, again, limits)
	}
}

// ignoreUnsettledTail returns err unless it is errTailUnsettled and limits
// let such a read leave the file treated as whole, which it logs.
func ignoreUnsettledTail(ctx context.Context, filePath string, err error, limits probeLimits) error {
	if !errors.Is(err, errTailUnsettled) || limits.unsettledTailFails {
		return err
	}
	slog.DebugContext(ctx, "scanner: could not read the end of the file to check it is whole", "component", "scanner", "path", filePath, "error", err)
	return nil
}

type tailPacket struct {
	StreamIndex int    `json:"stream_index"`
	PTS         string `json:"pts_time"`
	DTS         string `json:"dts_time"`
	Duration    string `json:"duration_time"`
	Flags       string `json:"flags"`
}

// A packet seek can change stream parameters. Only pass metadata arguments
// when FFprobe can report the opening metadata before that seek.
func probeTail(ctx context.Context, ffprobePath, filePath string, window tailInterval, limits probeLimits, metadata []string) (ffprobeOutput, string, error) {
	runCtx, cancel := context.WithTimeout(ctx, min(limits.probe, truncationReadTimeout))
	defer cancel()
	// -read_intervals goes first: ffprobe 8.0 skips every packet when an open
	// interval follows a -show_entries naming several packet fields.
	args := []string{"-read_intervals", probeSeconds(window.seek) + "%" + probeSeconds(window.until)}
	if metadata != nil {
		// An interval can begin many packets before the requested
		// timestamp. A single qualifying packet keeps their JSON from
		// exhausting the output budget and forcing a second tail read.
		args = append(args, "-silo_metadata_first", "-silo_tail_packet", "-show_entries", "packet=stream_index,pts_time,flags")
		args = append(args, metadata...)
	} else {
		entries := "packet=stream_index,pts_time,dts_time,duration_time"
		if window.until > window.seek+1 {
			// A partial first picture still has its index timestamp.
			// Request flags only on this wider read to keep the usual
			// packet list within the same output budget.
			entries += ",flags"
		}
		args = append(args, "-v", "error", "-print_format", "json", "-show_entries", entries, filePath)
	}
	cmd := fspath.CommandContext(runCtx, ffprobePath, args...)
	cmd.WaitDelay = limits.waitDelay
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout := &cappedBuffer{limit: truncationReadMaxOutput}
	cmd.Stdout = stdout
	err := cmd.Run()
	processmetrics.Record(processmetrics.Probe, cmd.ProcessState, err, runCtx.Err())
	// A storage error counts whether or not ffprobe went on to exit 0.
	if accessErr := probeStderrAccessFailure(stderr.Bytes()); accessErr != nil {
		return ffprobeOutput{}, "", fmt.Errorf("reading the end of %s to check it is whole failed: %w", filePath, accessErr)
	}
	if stdout.exceeded {
		return ffprobeOutput{}, "", fmt.Errorf("%w: %s: ffprobe printed more than %d bytes", errTailUnsettled, filePath, truncationReadMaxOutput)
	}
	if err != nil {
		// Its text, not the error: the exit error must not make
		// IsProbeRejection blame the file.
		return ffprobeOutput{}, "", fmt.Errorf("%w: %s: %s", errTailUnsettled, filePath, err.Error())
	}
	var tail ffprobeOutput
	if err := json.Unmarshal(stdout.buf.Bytes(), &tail); err != nil || tail.Packets == nil {
		return ffprobeOutput{}, "", fmt.Errorf("%w: %s: ffprobe printed no packet list", errTailUnsettled, filePath)
	}
	return tail, stderr.String(), nil
}

// readMediaTail reads the requested interval from the preceding keyframe.
// It returns errTruncatedMedia when the audio and video in media stop
// before seek as checkMediaReachesEnd describes, a storage error ffprobe
// reported, errTailUnsettled, or nil. Only packets of the streams in media
// count as something found there; mp4 reports an MP4/QuickTime file.
func readMediaTail(ctx context.Context, ffprobePath, filePath string, window tailInterval, end float64, media map[int]bool, mp4 bool, limits probeLimits) error {
	seek := window.seek
	tail, stderr, err := probeTail(ctx, ffprobePath, filePath, window, limits, nil)
	if err != nil {
		return err
	}
	// A subtitle cue that outlasts the cut says nothing about the audio and
	// video, so only their packets count toward where the data ends. Any of
	// their packets counts as something found, since a seek lands on the
	// keyframe before seek. In an MP4 a subtitle cue counts only when it
	// reaches seek: the MP4 demuxer returns the last cue before seek from the
	// surviving front of a cut file. A Matroska file cut short says so (a
	// truncation marker), so any of its cues counts.
	found, dataEnd := false, math.Inf(-1)
	var corruptTail bool
	for _, packet := range tail.Packets {
		isMedia, timed := media[packet.StreamIndex]
		if !timed {
			continue
		}
		found = found || isMedia
		at, err := strconv.ParseFloat(packet.PTS, 64)
		if err != nil {
			if at, err = strconv.ParseFloat(packet.DTS, 64); err != nil {
				continue
			}
		}
		length, err := strconv.ParseFloat(packet.Duration, 64)
		if err != nil || length < 0 {
			length = 0
		}
		found = found || !mp4 || at+length >= seek
		if !isMedia {
			continue
		}
		if strings.Contains(packet.Flags, "C") {
			// A cut into the only picture can leave no later sample
			// for the MP4 demuxer to report as missing. Earlier audio
			// does not make that picture readable.
			if mp4 && window.until > seek+1 && probeMicros(at) >= probeMicros(seek) {
				corruptTail = true
			}
			continue
		}
		dataEnd = max(dataEnd, at+length)
	}
	if probeMicros(dataEnd) >= probeMicros(seek) {
		return nil
	}
	lower := strings.ToLower(stderr)
	endedEarly := slices.ContainsFunc(truncationMarkers, func(marker string) bool { return strings.Contains(lower, marker) })
	switch {
	case !found && (mp4 || endedEarly):
		// Only an MP4 counts an empty read by itself: its index pointing
		// past the end of the file reads nothing there. A whole Matroska
		// file with no audio or video around seek reads nothing too, so it
		// must also say it ended early.
		return fmt.Errorf("%w: %s has no media data after %.1fs of %.1fs", errTruncatedMedia, filePath, seek, end)
	case corruptTail:
		return fmt.Errorf("%w: %s has only corrupt media after %.1fs of %.1fs", errTruncatedMedia, filePath, seek, end)
	case endedEarly:
		return fmt.Errorf("%w: %s has audio and video to %.1fs of %.1fs", errTruncatedMedia, filePath, dataEnd, end)
	}
	return nil
}

// cappedBuffer keeps what is written to it up to limit bytes. A write past
// limit fails, which ends the copy from ffprobe's output and so ffprobe, and
// sets exceeded. It holds its buffer in a field rather than embedding it, so
// io.Copy cannot bypass Write through bytes.Buffer's ReadFrom.
type cappedBuffer struct {
	buf      bytes.Buffer
	limit    int
	exceeded bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > b.limit {
		b.exceeded = true
		return 0, errors.New("output limit reached")
	}
	return b.buf.Write(p)
}
