package playback

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/mediaprobe"
)

func TestFillsShortAudio(t *testing.T) {
	short := &shortAudio{track: 1, fileStart: 1.4, videoEnd: 121.4}
	tests := []struct {
		name string
		opts TranscodeOpts
		want bool
	}{
		{name: "from the start", opts: TranscodeOpts{AudioTrackIndex: 1, shortAudio: short}, want: true},
		{name: "just before the video's end", opts: TranscodeOpts{AudioTrackIndex: 1, SeekSeconds: 119, shortAudio: short}, want: true},
		// The silence would never end.
		{name: "past the video's end", opts: TranscodeOpts{AudioTrackIndex: 1, SeekSeconds: 120, shortAudio: short}},
		{name: "another audio track", opts: TranscodeOpts{shortAudio: short}},
		{name: "audio that is not short", opts: TranscodeOpts{AudioTrackIndex: 1, shortAudio: &shortAudio{track: 1}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := fillsShortAudio(tc.opts); got != tc.want {
				t.Fatalf("fills = %v, want %v", got, tc.want)
			}
		})
	}
}

// Real encodes show what the arguments cannot: that every segment up to the
// video's end carries sound at its own time, and that all sound of the source
// is still heard. The silence is longer than the ten seconds the muxer waits
// for missing sound by default. The Matroska cases with a stated length have
// one that is wrong, or that counts from where the sound starts: taking it for
// the end would cut sound or leave a gap.
func TestTranscodeCarriesAudioToTheEndOfTheVideo(t *testing.T) {
	ffmpeg, _ := realFFmpeg(t)
	type span = soundSpan
	tests := []struct {
		name, file, codec string
		sound             []span // of the second audio track; the first is as long as the video
		stated            string // replaces the length the file states for it
		videoStart        float64
		muxer             []string
		channels          int
		switches          bool // start on the first track
	}{
		{name: "MKV, after a switch from a full track", file: "source.mkv", codec: audioCodecAACV3, sound: []span{{0, 5}}, switches: true},
		{name: "MKV, sound that starts late and pauses", file: "source.mkv", codec: audioCodecEAC3, sound: []span{{6, 8}, {9, 12}}},
		{name: "MKV, full sound that starts late", file: "source.mkv", codec: audioCodecAACV3, sound: []span{{6, 30}}, stated: "00:00:24.000000000"},
		{name: "MKV, full sound stated too short", file: "source.mkv", codec: audioCodecAACV3, sound: []span{{0, 30}}, stated: "00:00:10.000000000"},
		{name: "MKV, short sound stated too long", file: "source.mkv", codec: audioCodecAACV3, sound: []span{{0, 5}}, stated: "00:00:07.000000000"},
		{name: "MKV, short sound stated as long as the video", file: "source.mkv", codec: audioCodecAACV3, sound: []span{{0, 5}}, stated: "00:00:30.000000000"},
		// Both tracks state 24 seconds, rightly.
		{name: "MP4, video that starts late", file: "source.mp4", codec: audioCodecAACV3, sound: []span{{0, 24}}, videoStart: 6, muxer: []string{"-vf", "trim=start=6"}},
		{name: "MP4, sound that starts late", file: "source.mp4", codec: audioCodecAACV3, sound: []span{{6, 11}}},
		{name: "MOV, nine channels", file: "source.mov", codec: audioCodecAACV3, sound: []span{{0, 5}}, channels: 9, muxer: []string{
			"-filter:a:1", "aselect='between(t,0,5)',pan=FL+FR+FC+LFE+BL+BR+FLC+FRC+BC|FL=c0|FR=c0|FC=c0|LFE=c0|BL=c0|BR=c0|FLC=c0|FRC=c0|BC=c0", "-c:a", "pcm_s16le",
		}},
		{name: "MPEG-TS with a broadcast's clock", file: "source.ts", codec: audioCodecAACV3, sound: []span{{0, 5}}, muxer: []string{"-output_ts_offset", "60000"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			source := filepath.Join(t.TempDir(), tc.file)
			makeSoundSource(ctx, t, ffmpeg, source, tc.sound, tc.muxer...)
			if tc.stated != "" {
				restateLastTrackLength(t, source, tc.stated)
			}

			opts := TranscodeOpts{
				InputPath: source, OutputDir: t.TempDir(), FFmpegPath: ffmpeg, HWAccel: HWAccelNone, SourceVideoCodec: "mpeg2video",
				TargetCodecVideo: "h264", TargetCodecAudio: tc.codec, AudioTrackIndex: 1, SourceAudioChannels: tc.channels, TotalDuration: 30, SegmentDuration: 2,
			}
			if tc.switches {
				opts.AudioTrackIndex = 0
			}
			session, err := StartTranscode(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = session.Close() })
			if tc.switches {
				checkRunSound(ctx, t, session, 0, 0, 30, 15)
				session.SetAudioTrackIndex(1)
				if err := session.Restart(ctx, 0, 0); err != nil {
					t.Fatal(err)
				}
			}
			// From the start, from inside the sound, and from after most of it.
			for _, seek := range []float64{0, 4, 16} {
				if seek > 0 && seek < tc.videoStart {
					continue // FFmpeg seeks to the first picture, with or without silence
				}
				if seek > 0 {
					if err := session.Restart(ctx, seek, int(seek/2)); err != nil {
						t.Fatal(err)
					}
				}
				want := 0.0
				for _, s := range tc.sound {
					want += max(s[1]-max(s[0], seek), 0)
				}
				from := tc.sound[0][0]
				if seek >= tc.sound[len(tc.sound)-1][1] {
					from = 0
				}
				// The first segment then also holds the sound before the video,
				// and the later ones move up.
				late := max(tc.videoStart-seek, 0)
				if late > 0 {
					from = seek + 2
				}
				checkRunSound(ctx, t, session, seek, from, want, 15-int(late/2))
			}
		})
	}
}

// FFmpeg 8.1 locked up in one of five runs like these when the run also listed
// the second input's video. They are repeated because one run proves little.
func TestShortAudioAtALowFrameRate(t *testing.T) {
	ffmpeg, _ := realFFmpeg(t)
	for _, rate := range []string{"0.5", "2", "5"} {
		t.Run(rate, func(t *testing.T) {
			source := filepath.Join(t.TempDir(), "source.mkv")
			if output, err := exec.CommandContext(t.Context(), ffmpeg, "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=64x64:duration=30:rate="+rate,
				"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=10", "-c:v", "libx264", "-preset", "ultrafast", "-g", "1", "-c:a", "ac3", source).CombinedOutput(); err != nil {
				t.Fatalf("fixture: %v: %s", err, output)
			}
			for run := range 10 {
				t.Run(strconv.Itoa(run), func(t *testing.T) {
					t.Parallel()
					ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
					defer cancel()
					session, err := StartTranscode(ctx, TranscodeOpts{
						InputPath: source, OutputDir: t.TempDir(), FFmpegPath: ffmpeg, HWAccel: HWAccelNone, SourceVideoCodec: "h264",
						TargetCodecVideo: "h264", TargetCodecAudio: audioCodecAACV3, TotalDuration: 30, SegmentDuration: 2,
					})
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = session.Close() })
					select {
					case <-session.Done():
					case <-ctx.Done():
						t.Fatal("transcode did not finish")
					}
					if drops := session.shortAudioDropCount(); drops != 0 {
						t.Fatal("a healthy run was thrown away")
					}
					end := packetSpans(ctx, t, mediaprobe.FFprobePathFromFFmpeg(ffmpeg), filepath.Join(session.Opts().OutputDir, "seg_00014.ts"))
					if end["audio"][1] < 29.8 {
						t.Errorf("sound ends at %.2f s, want the video's end", end["audio"][1])
					}
				})
			}
		})
	}
}

// Only a read that gets to the end of the video tells that the sound is over.
func TestSoundIsOver(t *testing.T) {
	ffmpeg, _ := realFFmpeg(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	for _, file := range []string{"source.mkv", "source.mp4", "source.ts"} {
		source := filepath.Join(t.TempDir(), file)
		makeSoundSource(ctx, t, ffmpeg, source, []soundSpan{{0, 4}, {12, 15}})
		opts := resolveShortAudio(ctx, TranscodeOpts{
			InputPath: source, FFmpegPath: ffmpeg, TargetCodecVideo: "h264", TargetCodecAudio: audioCodecAACV3, AudioTrackIndex: 1, TotalDuration: 30,
		})
		if !fillsShortAudio(opts) {
			t.Fatalf("%s: audio not found to be short", file)
		}
		for _, tc := range []struct {
			name       string
			from       float64
			over, move bool
		}{
			{name: "in the sound", from: 2},
			{name: "in a pause", from: 4.1, move: true},
			{name: "after the last sound", from: 15.1, over: true, move: true},
			{name: "at the end", from: 29.9, over: true},
		} {
			moved := false
			over, err := soundIsOver(ctx, opts, opts.shortAudio.fileStart+tc.from, func() { moved = true })
			if err != nil || over != tc.over || moved != tc.move {
				t.Errorf("%s, %s: over = %v, moved = %v, %v", file, tc.name, over, moved, err)
			}
		}
		data, err := os.ReadFile(source)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(source, data[:len(data)*3/4], 0o600); err != nil {
			t.Fatal(err)
		}
		if over, err := soundIsOver(ctx, opts, opts.shortAudio.fileStart+15.1, func() {}); over || err == nil {
			t.Errorf("%s, cut off: over = %v, %v", file, over, err)
		}
	}
}

func realFFmpeg(t *testing.T) (ffmpeg, ffprobe string) {
	t.Helper()
	if testing.Short() {
		t.Skip("real FFmpeg integration test")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	ffprobe, err = exec.LookPath(mediaprobe.FFprobePathFromFFmpeg(ffmpeg))
	if err != nil {
		t.Skip("ffprobe is not installed")
	}
	return ffmpeg, ffprobe
}

// soundSpan is when a track has sound, in seconds.
type soundSpan [2]float64

// The silence must not decide the format of the sound: every surround channel
// has to reach the encoder. Here only the last one, back right, has any sound.
func TestShortSurroundAudioKeepsItsChannels(t *testing.T) {
	ffmpeg, _ := realFFmpeg(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	source := filepath.Join(t.TempDir(), "source.mkv")
	makeSoundSource(ctx, t, ffmpeg, source, []soundSpan{{0, 5}}, "-filter:a:1", "aselect='between(t,0,5)',pan=5.1|BR=c0")
	session, err := StartTranscode(ctx, TranscodeOpts{
		InputPath: source, OutputDir: t.TempDir(), FFmpegPath: ffmpeg, HWAccel: HWAccelNone, SourceVideoCodec: "mpeg2video", TargetCodecVideo: "h264",
		TargetCodecAudio: audioCodecAACV3, AudioTrackIndex: 1, SourceAudioChannels: 6, TargetAudioChannels: 6, TotalDuration: 30, SegmentDuration: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	select {
	case <-session.Done():
	case <-ctx.Done():
		t.Fatal("transcode did not finish")
	}
	segment := filepath.Join(session.Opts().OutputDir, "seg_00001.ts")
	for channel, want := range []bool{false, false, false, false, false, true} {
		samples, err := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-i", segment, "-map", "0:a",
			"-af", fmt.Sprintf("pan=mono|c0=c%d", channel), "-f", "s16le", "-").Output()
		if err != nil {
			t.Fatal(err)
		}
		peak := 0
		for ; len(samples) >= 2; samples = samples[2:] {
			peak = max(peak, int(int16(binary.LittleEndian.Uint16(samples))))
		}
		if got := peak > 500; got != want {
			t.Errorf("channel %d peaks at %d, want sound: %v", channel, peak, want)
		}
	}
}

// makeSoundSource writes a 30-second file with two audio tracks. The first is
// as long as the video, the second holds only the given parts of its tone.
func makeSoundSource(ctx context.Context, t *testing.T, ffmpeg, path string, sound []soundSpan, muxer ...string) {
	t.Helper()
	heard := make([]string, len(sound))
	for i, s := range sound {
		heard[i] = fmt.Sprintf("between(t,%g,%g)", s[0], s[1])
	}
	args := append([]string{"-v", "error", "-f", "lavfi", "-i", "testsrc2=size=64x64:rate=24:duration=30",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=30", "-map", "0:v", "-map", "1:a", "-map", "1:a",
		"-filter:a:1", "aselect='" + strings.Join(heard, "+") + "'", "-c:v", "mpeg2video", "-g", "12", "-c:a", "ac3", "-max_interleave_delta", "0"}, muxer...)
	if output, err := exec.CommandContext(ctx, ffmpeg, append(args, path)...).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v: %s", err, output)
	}
}

// checkRunSound waits for the run from seek, whose segments end before number
// end. It checks their sound from soundFrom on, and how many seconds of the
// source's tone they hold.
func checkRunSound(ctx context.Context, t *testing.T, session *TranscodeSession, seek, soundFrom, want float64, end int) {
	t.Helper()
	select {
	case <-session.Done():
	case <-ctx.Done():
		t.Fatal("transcode did not finish")
	}
	if err := session.WaitError(); err != nil {
		t.Fatal(err)
	}
	opts := session.Opts()
	var stream []byte
	for number := int(seek / 2); number < end; number++ {
		path := filepath.Join(opts.OutputDir, fmt.Sprintf("seg_%05d.ts", number))
		segment, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		stream = append(stream, segment...)
		if float64(number*2) < soundFrom {
			continue
		}
		spans := packetSpans(ctx, t, mediaprobe.FFprobePathFromFFmpeg(opts.FFmpegPath), path)
		video, audio := spans["video"], spans["audio"]
		if video[1]-video[0] < 1.8 || math.Abs(audio[0]-video[0]) > 0.15 || math.Abs(audio[1]-video[1]) > 0.15 {
			t.Errorf("run from %g, segment %d: sound %.3f to %.3f, want the video's %.3f to %.3f", seek, number, audio[0], audio[1], video[0], video[1])
		}
	}
	if tone := toneSeconds(ctx, t, opts.FFmpegPath, stream); math.Abs(tone-want) > 0.1 {
		t.Errorf("run from %g: %.2f s of the tone are heard, want %.2f", seek, tone, want)
	}
}

// toneSeconds is how long the joined segments are not silent.
func toneSeconds(ctx context.Context, t *testing.T, ffmpeg string, stream []byte) float64 {
	t.Helper()
	all := filepath.Join(t.TempDir(), "run.ts")
	if err := os.WriteFile(all, stream, 0o600); err != nil {
		t.Fatal(err)
	}
	samples, err := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-i", all, "-map", "0:a", "-ac", "1", "-ar", "8000", "-f", "s16le", "-").Output()
	if err != nil {
		t.Fatal(err)
	}
	const window = 80 // samples, 10 ms
	tone := 0.0
	for ; len(samples) >= 2*window; samples = samples[2*window:] {
		peak := 0
		for i := range window {
			peak = max(peak, int(int16(binary.LittleEndian.Uint16(samples[2*i:]))))
		}
		if peak > 500 {
			tone += 0.01
		}
	}
	return tone
}

// restateLastTrackLength overwrites the DURATION tag of the last track.
func restateLastTrackLength(t *testing.T, path, length string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	tags := regexp.MustCompile(`\d\d:\d\d:\d\d\.\d{9}`).FindAllIndex(data, -1)
	if len(tags) != 3 {
		t.Fatalf("%d DURATION tags, want one for each track", len(tags))
	}
	copy(data[tags[2][0]:], length)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// packetSpans returns the first and last timestamp of each kind of packet.
func packetSpans(ctx context.Context, t *testing.T, ffprobe, path string) map[string][2]float64 {
	t.Helper()
	output, err := exec.CommandContext(ctx, ffprobe, "-v", "error", "-show_entries", "packet=codec_type,pts_time", "-of", "json", path).Output()
	if err != nil {
		t.Fatal(err)
	}
	var report struct {
		Packets []struct {
			Type string `json:"codec_type"`
			PTS  string `json:"pts_time"`
		} `json:"packets"`
	}
	if err := json.Unmarshal(output, &report); err != nil {
		t.Fatal(err)
	}
	spans := map[string][2]float64{}
	for _, packet := range report.Packets {
		pts, err := strconv.ParseFloat(packet.PTS, 64)
		if err != nil {
			t.Fatal(err)
		}
		span, ok := spans[packet.Type]
		if !ok {
			span = [2]float64{pts, pts}
		}
		spans[packet.Type] = [2]float64{min(span[0], pts), max(span[1], pts)}
	}
	return spans
}
