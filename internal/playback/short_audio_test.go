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
	if testing.Short() {
		t.Skip("real FFmpeg integration test")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	if _, err := exec.LookPath(mediaprobe.FFprobePathFromFFmpeg(ffmpeg)); err != nil {
		t.Skip("ffprobe is not installed")
	}
	type span [2]float64
	tests := []struct {
		name, file, codec string
		sound             []span // of the second audio track; the first is as long as the video
		stated            string // replaces the length the file states for it
		muxer             []string
		switches          bool // start on the first track
	}{
		{name: "MKV, after a switch from a full track", file: "source.mkv", codec: audioCodecAACV3, sound: []span{{0, 5}}, switches: true},
		{name: "MKV, sound that starts late and pauses", file: "source.mkv", codec: audioCodecEAC3, sound: []span{{6, 8}, {9, 12}}},
		{name: "MKV, full sound that starts late", file: "source.mkv", codec: audioCodecAACV3, sound: []span{{6, 30}}, stated: "00:00:24.000000000"},
		{name: "MKV, full sound stated too short", file: "source.mkv", codec: audioCodecAACV3, sound: []span{{0, 30}}, stated: "00:00:10.000000000"},
		{name: "MKV, short sound stated too long", file: "source.mkv", codec: audioCodecAACV3, sound: []span{{0, 5}}, stated: "00:00:07.000000000"},
		{name: "MP4, sound that starts late", file: "source.mp4", codec: audioCodecAACV3, sound: []span{{6, 11}}},
		{name: "MPEG-TS with a broadcast's clock", file: "source.ts", codec: audioCodecAACV3, sound: []span{{0, 5}}, muxer: []string{"-output_ts_offset", "60000"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			heard := ""
			for i, s := range tc.sound {
				if i > 0 {
					heard += "+"
				}
				heard += fmt.Sprintf("between(t,%g,%g)", s[0], s[1])
			}
			source := filepath.Join(t.TempDir(), tc.file)
			args := append([]string{"-v", "error", "-f", "lavfi", "-i", "testsrc2=size=64x64:rate=24:duration=30",
				"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=30", "-map", "0:v", "-map", "1:a", "-map", "1:a",
				"-filter:a:1", "aselect='" + heard + "'", "-c:v", "mpeg2video", "-g", "12", "-c:a", "ac3", "-max_interleave_delta", "0"}, tc.muxer...)
			if output, err := exec.CommandContext(ctx, ffmpeg, append(args, source)...).CombinedOutput(); err != nil {
				t.Fatalf("fixture: %v: %s", err, output)
			}
			if tc.stated != "" {
				restateLastTrackLength(t, source, tc.stated)
			}

			opts := TranscodeOpts{
				InputPath: source, OutputDir: t.TempDir(), FFmpegPath: ffmpeg, HWAccel: HWAccelNone, SourceVideoCodec: "mpeg2video",
				TargetCodecVideo: "h264", TargetCodecAudio: tc.codec, AudioTrackIndex: 1, TotalDuration: 30, SegmentDuration: 2,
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
				checkRunSound(ctx, t, session, 0, 0, 30)
				session.SetAudioTrackIndex(1)
				if err := session.Restart(ctx, 0, 0); err != nil {
					t.Fatal(err)
				}
			}
			// From the start, from inside the sound, and from after most of it.
			for _, seek := range []float64{0, 4, 16} {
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
				checkRunSound(ctx, t, session, seek, from, want)
			}
		})
	}
}

// checkRunSound waits for the run from seek and checks the sound of its segments
// from soundFrom on, and how many seconds of the source's tone they hold.
func checkRunSound(ctx context.Context, t *testing.T, session *TranscodeSession, seek, soundFrom, want float64) {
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
	for number := int(seek / 2); number < 15; number++ {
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
	all := filepath.Join(t.TempDir(), "run.ts")
	if err := os.WriteFile(all, stream, 0o600); err != nil {
		t.Fatal(err)
	}
	samples, err := exec.CommandContext(ctx, opts.FFmpegPath, "-v", "error", "-i", all, "-map", "0:a", "-ac", "1", "-ar", "8000", "-f", "s16le", "-").Output()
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
	if math.Abs(tone-want) > 0.1 {
		t.Errorf("run from %g: %.2f s of the tone are heard, want %.2f", seek, tone, want)
	}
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
