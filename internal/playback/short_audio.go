package playback

import (
	"context"
	"encoding/json"
	"errors"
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
	// silenceInterleaveSeconds is how far the muxer lets sound and video get
	// apart before it writes them into different segments. FFmpeg's default is
	// ten seconds. While a slow encoder works through its last frames, nothing
	// holds the silence back.
	silenceInterleaveSeconds = 60
	// shortAudioProbeTimeout bounds the reads that find short audio, which hold
	// up the start of the transcode.
	shortAudioProbeTimeout = 2 * time.Second
	// shortAudioPad is the filter output that carries the sound and the silence.
	shortAudioPad = "[aout]"
)

// shortAudio says that an audio track ends before the video. Times are on the
// file's own clock, which -copyts keeps. Only track is set for a track that is
// not short, or when that is unknown.
type shortAudio struct {
	track                int
	fileStart, videoEnd  float64
	sampleRate, channels int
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
	Index int `json:"index"`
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

// end is when the last packet read of the stream is over, or 0.
func (r shortAudioReport) end(stream int) float64 {
	end := 0.0
	for _, packet := range r.Packets {
		if pts, err := strconv.ParseFloat(packet.PTS, 64); err == nil && packet.Stream == stream {
			duration, _ := strconv.ParseFloat(packet.Duration, 64)
			end = max(end, pts+duration)
		}
	}
	return end
}

// findShortAudio reports the audio track as short when the end of the file holds
// video but none of its sound. The lengths that Matroska and MP4 headers state
// only rule files out, which spares most starts that read. They can be stale,
// and a Matroska length can count from the start of the track or of the file,
// so they must not say where sound ends.
func findShortAudio(ctx context.Context, opts TranscodeOpts, track int) (shortAudio, error) {
	none := shortAudio{track: track}
	ctx, cancel := context.WithTimeout(ctx, shortAudioProbeTimeout)
	defer cancel()
	// Without -nofind_stream_info ffprobe reads packets, and gives a Matroska
	// track that it has seen none of the length of the whole file.
	header, err := probeShortAudio(ctx, opts, "-nofind_stream_info",
		"-show_entries", "stream=index,codec_type,duration:stream_disposition=attached_pic:stream_tags")
	if err != nil {
		return none, err
	}
	if video, audio := header.tracks(track); video != nil && audio != nil {
		videoLength, videoStated := mediaprobe.TrackLength(video.Stream)
		audioLength, audioStated := mediaprobe.TrackLength(audio.Stream)
		if videoStated && audioStated && videoLength-audioLength < shortAudioSeconds {
			return none, nil
		}
	}

	// The position is relative to the first packets, because a broadcast's
	// clock can start anywhere.
	analyzeDuration, probeSize := inputProbeBudget(opts.InputPath, false)
	tail, err := probeShortAudio(ctx, opts, "-analyzeduration", analyzeDuration, "-probesize", probeSize,
		"-read_intervals", fmt.Sprintf("%%+#8,+%.3f%%", max(opts.TotalDuration-shortAudioTailSeconds, 0)),
		"-show_entries", "format=start_time:stream=index,codec_type,sample_rate,channels:stream_disposition=attached_pic:packet=stream_index,pts_time,duration_time")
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
	videoEnd := tail.end(video.Index)
	// A file whose video does not get to the stored duration was not read to
	// its end, or has another problem (#7080).
	if videoEnd < fileStart+opts.TotalDuration-shortAudioSeconds || videoEnd-max(tail.end(audio.Index), fileStart) < shortAudioSeconds {
		return none, nil
	}
	sampleRate, err := strconv.Atoi(audio.SampleRate)
	if err != nil || sampleRate <= 0 || audio.Channels <= 0 {
		return none, errors.New("audio format unknown")
	}
	return shortAudio{track: track, fileStart: fileStart, videoEnd: videoEnd, sampleRate: sampleRate, channels: audio.Channels}, nil
}

func probeShortAudio(ctx context.Context, opts TranscodeOpts, args ...string) (shortAudioReport, error) {
	args = append([]string{"-v", "error", "-of", "json"}, args...)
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
// a failed read looks the same to FFmpeg (dropCutShortAudio).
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
	short := opts.shortAudio
	return append(args, "-i", opts.InputPath, "-f", ffmpegInputFormatLavfiV3,
		"-i", fmt.Sprintf("anullsrc=sample_rate=%d:channel_layout=%dc", short.sampleRate, short.channels))
}

// appendShortAudioArgs joins the two inputs, after the audio filters that may
// end args. One frame of silence on the track itself gives the rest its place
// in a run that starts after the last sound.
func appendShortAudioArgs(args []string, opts TranscodeOpts) []string {
	if !fillsShortAudio(opts) {
		return args
	}
	filters := ""
	if n := len(args); args[n-2] == "-af" {
		filters, args = args[n-1]+",", args[:n-2]
	}
	inputs := 0
	for _, arg := range args {
		if arg == "-i" {
			inputs++
		}
	}
	short := opts.shortAudio
	return append(args,
		videoFilterComplexOption, fmt.Sprintf("[%d:a:%d]%sapad=pad_len=1024,asetpts='if(isnan(PTS),%.3f/TB,PTS)'[sound];[sound][%d:a:0]concat=v=0:a=1,atrim=end=%.3f%s",
			inputs-2, short.track, filters, short.fileStart+opts.SeekSeconds, inputs-1, short.videoEnd, shortAudioPad),
		"-max_interleave_delta", strconv.Itoa(silenceInterleaveSeconds*1_000_000))
}

// dropCutShortAudio cleans up after a filled run that could not read its input
// to the end. FFmpeg takes a failed read for the end of the sound, and exits 0
// with silence in place of the rest. It is killed when it reports the failure,
// but may have written such a segment by then, so none of the run's segments
// stay. The next request restarts FFmpeg, as after any failed read, without
// silence: a file that always fails there would stop every run before it gets
// past the point. Must hold s.mu.
func (s *TranscodeSession) dropCutShortAudio(ctx context.Context, run TranscodeOpts) {
	s.cleanStaleSegments(run.StartSegmentNumber)
	s.opts.shortAudio = &shortAudio{track: run.shortAudio.track}
	slog.WarnContext(ctx, "source read failed; audio that ends before the video is no longer filled with silence",
		"component", "playback", "playback_session_id", run.LogSessionID())
}
