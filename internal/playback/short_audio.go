package playback

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/mediaprobe"
)

const (
	// shortAudioSeconds is how far before the video a track's audio must end
	// for an encode to fill the rest. It is below the segment duration: hls.js
	// still reaches the end of a stream whose last segment alone lacks some
	// sound.
	shortAudioSeconds = 1.0
	// shortAudioTailSeconds is how much of the end of a file is read to see
	// whether its audio gets there.
	shortAudioTailSeconds = 5.0
	// shortAudioHeadPackets is how many packets are read at the start of the
	// file first, to place the end relative to them.
	shortAudioHeadPackets = 8
	// silenceInterleaveSeconds is how far the muxer lets sound and video get
	// apart before it writes them into different segments. FFmpeg's default is
	// ten seconds. While a slow encoder works through its last frames, nothing
	// holds the silence back.
	silenceInterleaveSeconds = 60
	// shortAudioProbeTimeout bounds the read that finds short audio, which holds
	// up the start of the transcode.
	shortAudioProbeTimeout = 2 * time.Second
	// shortAudioPad is the filter output that carries the sound and the silence.
	shortAudioPad = "[aout]"
)

// shortAudio says that an audio track ends before the video. Times are on the
// file's own clock, which -copyts keeps. Only track is set for a track that is
// not short, or when that is unknown.
type shortAudio struct {
	track, video, audio             int // video and audio are stream indexes
	fileStart, videoStart, videoEnd float64
	// audioEnd is 0 when the end of the file holds none of the track, until a
	// run has got there (learnShortAudioEnd).
	audioEnd float64
}

// Remember the source even for a full-length first track. A later track
// switch can be the first run that needs padding. Share the tail probe's
// time budget with the revision check and the open.
func initialShortAudio(ctx context.Context, opts TranscodeOpts) (TranscodeOpts, string) {
	retry, revision := opts.skipShortAudio, opts.retryAudioRevision
	opts.shortAudio, opts.skipShortAudio, opts.retryAudioRevision = nil, false, ""
	if !canProbeShortAudio(opts) {
		return opts, ""
	}
	ctx, cancel := context.WithTimeout(ctx, shortAudioProbeTimeout)
	defer cancel()
	if revision == "" && !fspath.IsRelayed(opts.InputPath) {
		revision, _ = audioSourceRevision(ctx, opts.InputPath)
	}
	if retry {
		opts.shortAudio = &shortAudio{track: max(opts.AudioTrackIndex, 0)}
		return opts, revision
	}
	return resolveShortAudio(ctx, opts, revision), revision
}

func canProbeShortAudio(opts TranscodeOpts) bool {
	return !audiobookHLS(opts) && !strings.EqualFold(opts.TargetCodecVideo, "copy") && TranscodesAudio(opts.TargetCodecAudio)
}

// resolveShortAudio finds out whether the selected audio track of an encoded
// transcode ends before the video. A session asks once per track: seek restarts
// reuse the answer. A source that cannot be read in time plays as it is.
func resolveShortAudio(ctx context.Context, opts TranscodeOpts, revision string) TranscodeOpts {
	track := max(opts.AudioTrackIndex, 0)
	if !canProbeShortAudio(opts) || opts.shortAudio != nil && opts.shortAudio.track == track {
		return opts
	}
	// A local probe without a revision could supply another file's stream
	// indexes and trim time. Relayed inputs use the node's source grant.
	if revision == "" && !fspath.IsRelayed(opts.InputPath) {
		opts.shortAudio = &shortAudio{track: track}
		return opts
	}
	short, err := findShortAudio(ctx, opts, track, revision)
	if err != nil {
		slog.WarnContext(ctx, "end of the audio unknown; audio that ends before the video is not filled with silence",
			"component", "playback", "playback_session_id", opts.LogSessionID(), "error", err)
	}
	opts.shortAudio = &short
	return opts
}

type shortAudioStream struct {
	mediaprobe.Stream
	Index     int    `json:"index"`
	StartTime string `json:"start_time"`
}

type shortAudioReport struct {
	Format struct {
		StartTime string `json:"start_time"`
	} `json:"format"`
	Streams []shortAudioStream `json:"streams"`
	Packets []struct {
		Stream   int    `json:"stream_index"`
		PTS      string `json:"pts_time"`
		Duration string `json:"duration_time"`
	} `json:"packets"`
}

// tracks returns the primary video track and the audio track at index.
func (r shortAudioReport) tracks(index int) (video, audio *shortAudioStream) {
	for i := range r.Streams {
		stream := &r.Streams[i]
		switch {
		case video == nil && mediaprobe.IsPrimaryVideoStream(stream.Stream):
			video = stream
		case stream.CodecType == "audio":
			if index == 0 {
				audio = stream
			}
			index--
		}
	}
	return video, audio
}

// end is when the last packet of the stream is over that was read at the end of
// the file, or 0.
func (r shortAudioReport) end(stream int) float64 {
	end := 0.0
	for _, packet := range r.Packets[min(shortAudioHeadPackets, len(r.Packets)):] {
		if pts, err := strconv.ParseFloat(packet.PTS, 64); err == nil && packet.Stream == stream {
			duration, _ := strconv.ParseFloat(packet.Duration, 64)
			end = max(end, pts+duration)
		}
	}
	return end
}

// findShortAudio reports the audio track as short when the end of the file holds
// video but none of its sound. Only the packets tell: the lengths that a header
// states can be stale, and equal lengths can start at different times.
func findShortAudio(ctx context.Context, opts TranscodeOpts, track int, revision string) (shortAudio, error) {
	none := shortAudio{track: track}
	tail, err := probeAudioTail(ctx, opts, revision)
	if err != nil {
		return none, err
	}
	video, audio := tail.tracks(track)
	if video == nil || audio == nil {
		return none, nil
	}
	fileStart, err := strconv.ParseFloat(tail.Format.StartTime, 64)
	if err != nil {
		return none, fmt.Errorf("file start: %w", err)
	}
	videoEnd, audioEnd := tail.end(video.Index), tail.end(audio.Index)
	// A file whose video does not get to the stored duration was not read to
	// its end, or has another problem (#7080).
	if videoEnd < fileStart+opts.TotalDuration-shortAudioSeconds || videoEnd-max(audioEnd, fileStart) < shortAudioSeconds {
		return none, nil
	}
	videoStart, err := strconv.ParseFloat(video.StartTime, 64)
	if err != nil {
		videoStart = fileStart
	}
	return shortAudio{track: track, video: video.Index, audio: audio.Index,
		fileStart: fileStart, videoStart: videoStart, videoEnd: videoEnd, audioEnd: audioEnd}, nil
}

// probeAudioTail reads the packets at the end of the file. The position is
// relative to the first packets, because a broadcast's clock can start anywhere.
func probeAudioTail(ctx context.Context, opts TranscodeOpts, revision string) (shortAudioReport, error) {
	ctx, cancel := context.WithTimeout(ctx, shortAudioProbeTimeout)
	defer cancel()
	cmd := shortAudioProbe(ctx, opts, "json",
		fmt.Sprintf("%%+#%d,+%.3f%%", shortAudioHeadPackets, max(opts.TotalDuration-shortAudioTailSeconds, 0)),
		"format=start_time:stream=index,codec_type,start_time:stream_disposition=attached_pic:"+shortAudioPacketFields)
	source, err := bindAudioSource(ctx, cmd, opts.InputPath, revision)
	if err != nil {
		return shortAudioReport{}, err
	}
	if source != nil {
		defer func() { _ = source.Close() }()
	}
	output, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return shortAudioReport{}, fmt.Errorf("ffprobe track ends: %w", err)
	}
	var report shortAudioReport
	if err := json.Unmarshal(output, &report); err != nil {
		return shortAudioReport{}, fmt.Errorf("ffprobe track ends: %w", err)
	}
	return report, nil
}

const shortAudioPacketFields = "packet=stream_index,pts_time,duration_time"

func shortAudioProbe(ctx context.Context, opts TranscodeOpts, format, interval, entries string) *exec.Cmd {
	analyzeDuration, probeSize := inputProbeBudget(opts.InputPath, false)
	args := []string{
		"-v", "error", "-of", format, "-analyzeduration", analyzeDuration, "-probesize", probeSize, "-read_intervals", interval, "-show_entries", entries,
	}
	if !fspath.IsRelayed(opts.InputPath) {
		args = append(args, localMediaInputRestrictions()...)
	}
	ffprobe := mediaprobe.FFprobePathFromFFmpeg(ResolveFFmpegPath(opts.FFmpegPath))
	return fspath.CommandContext(ctx, ffprobe, append(args, "-i", opts.InputPath)...)
}

// soundIsOver reads the file from where a run found no more of the short track,
// and reports whether that is so up to the end of the video. A read that does
// not get to the end of the video proves nothing, and one that gets stuck is
// given up.
func soundIsOver(ctx context.Context, opts TranscodeOpts, from float64, source *os.File) (bool, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stuck := time.AfterFunc(shortAudioStallTimeout, cancel)
	defer stuck.Stop()
	short := opts.shortAudio
	// A file can hold the sound of a moment some way before its picture.
	cmd := shortAudioProbe(ctx, opts, "compact", fmt.Sprintf("%.3f%%", max(from-shortAudioTailSeconds, short.fileStart, 0)), shortAudioPacketFields)
	if source != nil {
		if err := useAudioSource(cmd, opts.InputPath, source); err != nil {
			return false, err
		}
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return false, fmt.Errorf("ffprobe rest of the sound: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return false, fmt.Errorf("ffprobe rest of the sound: %w", err)
	}
	seen, more := 0.0, false // seen is the end of the video read
	for lines := bufio.NewScanner(stdout); !more && lines.Scan(); {
		stuck.Reset(shortAudioStallTimeout)
		// "packet|stream_index=0|pts_time=1.200000|duration_time=0.040000".
		// ffprobe writes the rows in blocks, and short ones would come rarely.
		stream, end := -1, 0.0
		for field := range strings.SplitSeq(lines.Text(), "|") {
			name, value, _ := strings.Cut(field, "=")
			number, err := strconv.ParseFloat(value, 64)
			if err != nil {
				continue // N/A
			}
			switch name {
			case "stream_index":
				stream = int(number)
			case "pts_time", "duration_time":
				end += number
			}
		}
		switch stream {
		case short.audio:
			more = end > from+shortAudioEndTolerance
		case short.video:
			seen = max(seen, end)
		}
	}
	if more {
		cancel()
		_ = cmd.Wait()
		return false, nil
	}
	if err := cmd.Wait(); err != nil {
		return false, fmt.Errorf("ffprobe rest of the sound: %w", err)
	}
	if seen < short.videoEnd-shortAudioSeconds {
		return false, fmt.Errorf("ffprobe rest of the sound: read to %.3f of %.3f seconds", seen, short.videoEnd)
	}
	return true, nil
}

// fillsShortAudio reports whether this run follows the selected audio track with
// silence to the end of the video.
//
// Without it the last segments hold video only. hls.js picks its next segment
// from the point up to which both audio and video are buffered, which then
// stands still, so it never loads the last segment and the stream never ends
// (#7079).
func fillsShortAudio(opts TranscodeOpts) bool {
	short := opts.shortAudio
	return short != nil && short.track == max(opts.AudioTrackIndex, 0) && short.fileStart+opts.SeekSeconds < short.videoEnd &&
		!strings.EqualFold(opts.TargetCodecVideo, "copy") && TranscodesAudio(opts.TargetCodecAudio)
}

// appendShortAudioInputs adds two inputs: the file again, for the short track
// alone, and silence.
//
// FFmpeg knows that a track is over only at the end of its input. In the input
// that also feeds the video that is too late: the muxer stops waiting for sound
// when it is ten seconds behind, and writes segments without any. An input that
// feeds only the track reaches the end as soon as its sound is out, while
// FFmpeg holds the video back. The silence starts there, wherever that is. Only
// a failed read looks the same to FFmpeg (shortAudioRead).
func appendShortAudioInputs(args []string, opts TranscodeOpts) []string {
	if !fillsShortAudio(opts) {
		return args
	}
	analyzeDuration, probeSize := inputProbeBudget(opts.InputPath, false)
	args = append(args, "-fflags", "+genpts+fastseek", "-analyzeduration", analyzeDuration, "-probesize", probeSize)
	if opts.SeekSeconds > 0 {
		args = append(args, "-ss", fmt.Sprintf("%.3f", opts.SeekSeconds))
	}
	if !fspath.IsRelayed(opts.InputPath) {
		args = append(args, localMediaInputRestrictions()...)
	}
	return append(args, "-i", opts.InputPath, "-f", ffmpegInputFormatLavfiV3, "-i", "anullsrc")
}

// appendShortAudioArgs joins the two inputs, after the audio filters that may
// end args. One frame of silence on the track itself gives the rest its place
// in a run that starts after the last sound. The silence has its own aresample,
// which takes on whatever format the sound has. Without it FFmpeg can settle on
// the format of the silence instead, and mix surround sound down to that.
func appendShortAudioArgs(args []string, opts TranscodeOpts) []string {
	if !fillsShortAudio(opts) {
		return args
	}
	filters := ""
	if n := len(args); args[n-2] == "-af" {
		filters, args = args[n-1]+",", args[:n-2]
	}
	input, short := shortAudioInput(args), opts.shortAudio
	return append(args,
		videoFilterComplexOption, fmt.Sprintf("[%d:a:%d]%sapad=pad_len=1024,asetpts='if(isnan(PTS),%.3f/TB,PTS)'[sound];[%d:a:0]aresample[silence];[sound][silence]concat=v=0:a=1,atrim=end=%.3f%s",
			input, short.track, filters, short.fileStart+opts.SeekSeconds, input+1, short.videoEnd, shortAudioPad),
		"-max_interleave_delta", strconv.Itoa(silenceInterleaveSeconds*1_000_000))
}

// shortAudioInput is the input that reads the short track; the silence follows it.
func shortAudioInput(args []string) int {
	inputs := 0
	for _, arg := range args {
		if arg == "-i" {
			inputs++
		}
	}
	return inputs - 2
}

// appendShortAudioReport lists the packets read of the short track on stdout,
// for shortAudioRead, and how the encode gets on.
//
// The video of that input would show when the read gets to the end of the file.
// But FFmpeg 8.1 can lock up when it copies a second stream of the input: with a
// low frame rate one run in five never ended. soundIsOver looks instead.
func appendShortAudioReport(args []string, opts TranscodeOpts) []string {
	if !fillsShortAudio(opts) {
		return args
	}
	return append(args, "-progress", "pipe:1", "-map", fmt.Sprintf("%d:a:%d", shortAudioInput(args), opts.shortAudio.track),
		"-c", "copy", "-flush_packets", "1", "-f", "framecrc", "pipe:1")
}

// learnShortAudioEnd keeps where a run found the last sound, so that later runs
// need not look for more. Must hold s.mu.
func (s *TranscodeSession) learnShortAudioEnd(read *shortAudioRead) {
	if end := read.foundEnd(); end > 0 && s.opts.shortAudio == read.run.shortAudio {
		known := *s.opts.shortAudio
		known.audioEnd = end
		s.opts.shortAudio = &known
	}
}

// dropCutShortAudio cleans up after a filled run that did not read the track to
// its end. The next request restarts FFmpeg, as after any failed read, without
// silence: a file that always fails there would stop every run before it gets
// past the point. The segments that were served or could have been stay, from
// this run and from earlier ones. Its playlist goes, since it also lists the
// others. Must hold s.mu.
func (s *TranscodeSession) dropCutShortAudio(ctx context.Context, read *shortAudioRead) {
	run := read.run
	read.removeSilenced(run.OutputDir)
	_ = os.Remove(filepath.Join(run.OutputDir, "stream.m3u8"))
	s.opts.shortAudio = &shortAudio{track: run.shortAudio.track}
	s.droppedAudioRead = read
	slog.WarnContext(ctx, "audio track not read to its end; audio that ends before the video is no longer filled with silence",
		"component", "playback", "playback_session_id", run.LogSessionID())
}
