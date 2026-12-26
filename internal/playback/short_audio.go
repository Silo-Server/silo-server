package playback

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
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
	track, video                    int // video is the stream index
	fileStart, videoStart, videoEnd float64
	// audioEnd is 0 when the end of the file holds none of the track.
	audioEnd float64
	// interleaved is false for MP4, where FFmpeg finds the packets of one track
	// without reading past the others.
	interleaved bool
}

// resolveShortAudio finds out whether the selected audio track of an encoded
// transcode ends before the video. A session asks once per track: seek restarts
// reuse the answer. A source that cannot be read in time plays as it is.
func resolveShortAudio(ctx context.Context, opts TranscodeOpts) TranscodeOpts {
	track := max(opts.AudioTrackIndex, 0)
	if audiobookHLS(opts) || strings.EqualFold(opts.TargetCodecVideo, "copy") || !TranscodesAudio(opts.TargetCodecAudio) ||
		opts.shortAudio != nil && opts.shortAudio.track == track {
		return opts
	}
	short, err := findShortAudio(ctx, opts, track)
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
		Name      string `json:"format_name"`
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
func findShortAudio(ctx context.Context, opts TranscodeOpts, track int) (shortAudio, error) {
	none := shortAudio{track: track}
	tail, err := probeAudioTail(ctx, opts)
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
	return shortAudio{track: track, video: video.Index, fileStart: fileStart, videoStart: videoStart, videoEnd: videoEnd, audioEnd: audioEnd,
		interleaved: !strings.Contains(tail.Format.Name, "mp4")}, nil
}

// probeAudioTail reads the packets at the end of the file. The position is
// relative to the first packets, because a broadcast's clock can start anywhere.
func probeAudioTail(ctx context.Context, opts TranscodeOpts) (shortAudioReport, error) {
	ctx, cancel := context.WithTimeout(ctx, shortAudioProbeTimeout)
	defer cancel()
	analyzeDuration, probeSize := inputProbeBudget(opts.InputPath, false)
	args := []string{
		"-v", "error", "-of", "json", "-analyzeduration", analyzeDuration, "-probesize", probeSize,
		"-read_intervals", fmt.Sprintf("%%+#%d,+%.3f%%", shortAudioHeadPackets, max(opts.TotalDuration-shortAudioTailSeconds, 0)),
		"-show_entries", "format=format_name,start_time:stream=index,codec_type,start_time:stream_disposition=attached_pic:packet=stream_index,pts_time,duration_time",
	}
	if !fspath.IsRelayed(opts.InputPath) {
		args = append(args, localMediaInputRestrictions()...)
	}
	ffprobe := mediaprobe.FFprobePathFromFFmpeg(ResolveFFmpegPath(opts.FFmpegPath))
	output, err := fspath.CommandContext(ctx, ffprobe, append(args, "-i", opts.InputPath)...).Output()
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
// for shortAudioRead, and how the encode gets on. Where FFmpeg reads all of the
// file for the track, the video comes along: after the last sound only its
// packets show that the read goes on. For an MP4 file the video would have to be
// read just for that, so it comes along only where nothing else shows that the
// read got to the end.
func appendShortAudioReport(args []string, opts TranscodeOpts) []string {
	if !fillsShortAudio(opts) {
		return args
	}
	input, short := shortAudioInput(args), opts.shortAudio
	args = append(args, "-progress", "pipe:1", "-map", fmt.Sprintf("%d:a:%d", input, short.track))
	if short.interleaved || short.audioEnd == 0 {
		args = append(args, "-map", fmt.Sprintf("%d:%d", input, short.video))
	}
	// Report each packet at once, not when the other stream has caught up.
	return append(args, "-c", "copy", "-max_interleave_delta", "1", "-flush_packets", "1", "-f", "framecrc", "pipe:1")
}

// dropCutShortAudio cleans up after a filled run that did not read the track to
// its end. The next request restarts FFmpeg, as after any failed read, without
// silence: a file that always fails there would stop every run before it gets
// past the point. None of the run's segments stay. Must hold s.mu.
func (s *TranscodeSession) dropCutShortAudio(ctx context.Context, run TranscodeOpts) {
	s.cleanStaleSegments(run.StartSegmentNumber)
	s.opts.shortAudio = &shortAudio{track: run.shortAudio.track}
	s.shortAudioDrops++
	slog.WarnContext(ctx, "audio track not read to its end; audio that ends before the video is no longer filled with silence",
		"component", "playback", "playback_session_id", run.LogSessionID())
}
