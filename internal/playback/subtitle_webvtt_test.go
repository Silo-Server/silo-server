package playback

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/embeddedsub"
	"github.com/Silo-Server/silo-server/internal/matroska"
	"github.com/Silo-Server/silo-server/internal/mediaprobe"
)

func TestEmbeddedWebVTTSegmentStarts(t *testing.T) {
	if testing.Short() {
		t.Skip("real FFmpeg integration test")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	dir := t.TempDir()
	wrapper, log := filepath.Join(dir, "ffmpeg"), filepath.Join(dir, "starts")
	t.Setenv("SILO_TEST_FFMPEG", ffmpeg)
	t.Setenv("SILO_TEST_FFMPEG_STARTS", log)
	if err := os.WriteFile(wrapper, []byte(`#!/bin/sh
printf 'start\n' | tee -a "$SILO_TEST_FFMPEG_STARTS" | read -r counted
exec "$SILO_TEST_FFMPEG" "$@"
`), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(mediaprobe.FFprobePathFromFFmpeg(ffmpeg), filepath.Join(dir, "ffprobe")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(log, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, codec, payload, text string
		starts                     int
	}{
		{"WebVTT", matroska.CodecIDWebMWebVTT, "\n\nTop", "Top", 0},
		{"WebVTT settings", matroska.CodecIDWebMWebVTT, "id\nline:10% align:start\nTop", "Top", 8},
		{"formatted SubRip", "S_TEXT/UTF8", `{\an8}Top`, "Top", 8},
		{"ASS", "S_TEXT/ASS", `0,0,Default,,0,0,0,,{\i1}Top{\i0}`, "<i>Top</i>", 8},
		{"MP4 text", "mov_text", "Top", "Top", 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := writeWebVTTSegmentTestSource(t, ffmpeg, tc.codec, tc.payload)
			number := subtitleTrackNumbers(t, source)[0]
			opts := TranscodeOpts{
				InputPath: source, OutputDir: t.TempDir(), FFmpegPath: wrapper, TargetCodecVideo: transcodeCodecH264,
				SegmentDuration: 2, TotalDuration: 20, SubtitleRendition: true, SubtitleTrackIndex: -1,
				SubtitleRenditionTracks: []SubtitleRenditionTrack{{TrackNumber: number, Name: tc.name, Default: true}},
			}
			session := &TranscodeSession{outputDir: opts.OutputDir, opts: opts, subtitleSpans: []subtitleCueSpan{
				{file: subtitleCueFileName(0), start: 0, end: 9, originKnown: true},
			}}
			if err := os.Truncate(log, 0); err != nil {
				t.Fatal(err)
			}
			hash := sha256.New()
			// Begin with a seek. Every window is cold, then a repeated request must hit the cache.
			for _, seg := range []int{6, 5, 0, 1, 2, 3, 4, 7, 8, 9, 6} {
				body, err := session.subtitleTrackSegmentVTT(t.Context(), number, seg)
				if err != nil {
					t.Fatalf("segment %d: %v", seg, err)
				}
				hasCue := seg != 4 && seg != 9
				if strings.Contains(string(body), " --> ") != hasCue {
					t.Fatalf("segment %d: unexpected cue presence in %q", seg, body)
				}
				if hasCue {
					from := []int{1, 1, 5, 5, 0, 11, 11, 15, 15}[seg]
					timing := fmt.Sprintf("00:%02d.000 --> 00:%02d.000", from, from+2)
					if !strings.Contains(string(body), timing) || !strings.Contains(string(body), tc.text) {
						t.Fatalf("segment %d: unexpected cue in %q", seg, body)
					}
				}
				_, _ = hash.Write(body)
			}
			starts, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			got := bytes.Count(starts, []byte("start\n"))
			t.Logf("%s: 10 cold segments, 1 cached repeat, %d FFmpeg starts, segment SHA-256 %x", tc.name, got, hash.Sum(nil))
			if got != tc.starts {
				t.Errorf("FFmpeg starts = %d, want %d", got, tc.starts)
			}
		})
	}
}

func writeWebVTTSegmentTestSource(t *testing.T, ffmpeg, codec, payload string) string {
	t.Helper()
	dir := t.TempDir()
	times := []int{1, 5, 11, 15}
	if codec == "mov_text" {
		var srt bytes.Buffer
		for i, at := range times {
			fmt.Fprintf(&srt, "%d\n00:00:%02d,000 --> 00:00:%02d,000\n%s\n\n", i+1, at, at+2, payload)
		}
		input, output := filepath.Join(dir, "source.srt"), filepath.Join(dir, "source.mp4")
		if err := os.WriteFile(input, srt.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.CommandContext(t.Context(), ffmpeg, "-v", "error", "-i", input, "-c:s", codec, output).CombinedOutput(); err != nil {
			t.Fatalf("mux MP4 text: %v\n%s", err, out)
		}
		return output
	}

	idx := &embeddedsub.Index{Container: embeddedsub.ContainerMatroska, TimestampScale: int64(time.Millisecond)}
	track := &embeddedsub.Track{CodecID: codec, Enabled: true}
	if codec == "S_TEXT/ASS" {
		private, _, _ := strings.Cut(burnInTestASS, "\nDialogue:")
		track.CodecPrivate = []byte(private + "\n")
	}
	var packets []embeddedsub.Packet
	for _, at := range times {
		packets = append(packets, embeddedsub.Packet{
			PTS: time.Duration(at) * time.Second, Duration: 2 * time.Second, Data: []byte(payload),
		})
	}
	var file bytes.Buffer
	if err := embeddedsub.WriteKept(&file, idx, track, packets); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(dir, "source.mkv")
	if err := os.WriteFile(output, file.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return output
}

func TestPlainEmbeddedWebVTTMatchesFFmpeg(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing-ffmpeg")
	for _, codec := range []string{matroska.CodecIDWebVTT, matroska.CodecIDWebMWebVTT} {
		t.Run(codec, func(t *testing.T) {
			input := func(texts ...string) *SubtitlePacketInput {
				in := &SubtitlePacketInput{
					Index:           &embeddedsub.Index{Container: embeddedsub.ContainerMatroska, TimestampScale: int64(time.Millisecond)},
					Track:           &embeddedsub.Track{CodecID: codec, Enabled: true, CodecPrivate: []byte("WEBVTT\n\n")},
					SourceStartTime: 7 * time.Second,
				}
				for i, text := range texts {
					if codec == matroska.CodecIDWebMWebVTT {
						text = "\n\n" + text
					}
					in.Packets = append(in.Packets, embeddedsub.Packet{
						PTS: in.SourceStartTime + time.Duration(i)*time.Millisecond, Duration: 1501 * time.Millisecond, Data: []byte(text),
					})
				}
				return in
			}
			plain := input("<i>One</i>\r\nעברית", "<b>Two</b> and <u>三</u>", "Same start", "Final")
			plain.Packets[2].PTS = plain.Packets[1].PTS
			plain.Packets[3].PTS = 27*time.Hour + plain.SourceStartTime
			const want = "WEBVTT\n" +
				"\n00:00.000 --> 00:01.501\n<i>One</i>\nעברית\n" +
				"\n00:00.001 --> 00:01.502\n<b>Two</b> and <u>三</u>\n" +
				"\n00:00.001 --> 00:01.502\nSame start\n" +
				"\n27:00:00.000 --> 27:00:01.501\nFinal\n"
			if got, err := convertRenditionWindow(t.Context(), plain, missing); err != nil || string(got) != want {
				t.Errorf("direct conversion = %q, %v, want %q", got, err, want)
			}
			t.Run("as FFmpeg", func(t *testing.T) {
				ffmpeg, err := exec.LookPath("ffmpeg")
				if err != nil {
					t.Skip("ffmpeg is not installed")
				}
				if got, err := ExtractSubtitlePacketsWebVTT(t.Context(), plain, ffmpeg); err != nil || string(got) != want {
					t.Errorf("FFmpeg conversion = %q, %v, want %q", got, err, want)
				}
			})

			for _, text := range []string{"", "<v Voice>Spoken", "<i><b>Nested</b></i>", "a &amp; b", "a\x00b", "a\n\nb"} {
				in := input("Plain cue", text, "Another plain cue")
				if got, err := convertRenditionWindow(t.Context(), in, missing); err == nil {
					t.Errorf("window with %q bypassed FFmpeg: %q", text, got)
				}
			}
			for name, change := range map[string]func(*SubtitlePacketInput){
				"before clock":     func(in *SubtitlePacketInput) { in.Packets[0].PTS-- },
				"reordered":        func(in *SubtitlePacketInput) { in.Packets[0].PTS += time.Second },
				"rounded clock":    func(in *SubtitlePacketInput) { in.SourceStartTime-- },
				"rounded duration": func(in *SubtitlePacketInput) { in.Packets[1].Duration-- },
				"zero duration":    func(in *SubtitlePacketInput) { in.Packets[1].Duration = 0 },
				"track style":      func(in *SubtitlePacketInput) { in.Track.CodecPrivate = []byte("WEBVTT\n\nSTYLE\n::cue { color: red }") },
			} {
				in := input("Plain cue", "Another plain cue")
				change(in)
				if got, err := convertRenditionWindow(t.Context(), in, missing); err == nil {
					t.Errorf("%s bypassed FFmpeg: %q", name, got)
				}
			}
		})
	}
}
