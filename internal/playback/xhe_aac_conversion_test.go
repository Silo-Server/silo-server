package playback

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ffmpegMissingAACDecoder is the line FFmpeg logs when a conversion meets a
// packet its AAC decoder has no support for.
const ffmpegMissingAACDecoder = "echo '[aist#0:0/aac @ 0x1] [dec:aac @ 0x2] Error submitting packet to decoder: Not yet implemented in FFmpeg, patches welcome' >&2\n"

// standInConverter is standInFFmpeg running body for a conversion, with an
// ffprobe beside it that reports a file's contents as its audio profile. The
// samples AudioTrackDecodes takes find nothing wrong, so it refuses a file
// only once a conversion has.
func standInConverter(t *testing.T, body string) (string, func() []string) {
	t.Helper()
	ffmpeg, calls := standInFFmpeg(t, "case \"$*\" in *-bsfs* | *'-f null'*) exit 0;; esac\n"+body)
	probe := "#!/bin/sh\nfor input; do :; done\ncat \"$input\"\n"
	if err := os.WriteFile(filepath.Join(filepath.Dir(ffmpeg), "ffprobe"), []byte(probe), 0o700); err != nil {
		t.Fatal(err)
	}
	return ffmpeg, calls
}

// holdProbe makes the ffprobe beside ffmpeg wait for the returned function.
func holdProbe(t *testing.T, ffmpeg string) (release func()) {
	t.Helper()
	dir := filepath.Dir(ffmpeg)
	if err := os.Rename(filepath.Join(dir, "ffprobe"), filepath.Join(dir, "answer")); err != nil {
		t.Fatal(err)
	}
	held := "#!/bin/sh\nuntil [ -e '" + dir + "/released' ]; do sleep 0.01; done\nexec '" + dir + "/answer' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "ffprobe"), []byte(held), 0o700); err != nil {
		t.Fatal(err)
	}
	return func() { _ = os.WriteFile(filepath.Join(dir, "released"), nil, 0o600) }
}

// standInHLSOpts is an audiobook HLS conversion of files, which last a minute
// each.
func standInHLSOpts(t *testing.T, ffmpeg string, seekSeconds float64, files ...string) TranscodeOpts {
	t.Helper()
	opts := TranscodeOpts{
		OutputDir: t.TempDir(), FFmpegPath: ffmpeg, TargetCodecAudio: "aac", AudioOnly: true,
		SegmentDuration: 6, SeekSeconds: seekSeconds, StartSegmentNumber: int(seekSeconds / 6),
	}
	for _, file := range files {
		opts.AudiobookFiles = append(opts.AudiobookFiles, AudiobookFile{Path: file, Duration: 60})
	}
	return opts
}

func startStandInHLS(t *testing.T, ffmpeg string, seekSeconds float64, files ...string) *TranscodeSession {
	t.Helper()
	s, err := StartTranscode(t.Context(), standInHLSOpts(t, ffmpeg, seekSeconds, files...))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// hlsConversions counts the HLS conversions among FFmpeg's calls.
func hlsConversions(calls func() []string) int {
	return strings.Count(strings.Join(calls(), "\n"), "-f hls")
}

// awaitFile waits for FFmpeg to finish a segment.
func awaitFile(t *testing.T, s *TranscodeSession, name string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if info, err := os.Stat(filepath.Join(s.Opts().OutputDir, name)); err == nil && info.Size() > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("FFmpeg did not write %s", name)
		}
		time.Sleep(5 * time.Millisecond) //nolint:forbidigo // Polls observable state: the stand-in FFmpeg writes from its own process.
	}
}

// openWithRecovery asks for a segment as the HLS routes do.
func openWithRecovery(t *testing.T, s *TranscodeSession, name string) error {
	t.Helper()
	lease, err := OpenSegmentWithRecovery(t.Context(), s, name, SegmentRecoveryOptions{Restart: s.RestartSegmentSince})
	if err == nil {
		_ = lease.Close()
	}
	return err
}

// awaitExit returns the error of a run that has to end by itself.
func awaitExit(t *testing.T, s *TranscodeSession) error {
	t.Helper()
	select {
	case <-s.Done():
		return s.WaitError()
	case <-time.After(20 * time.Second):
		t.Fatal("FFmpeg was not stopped")
		return nil
	}
}

// #3479: the decode check samples a track. When the conversion itself reaches
// xHE-AAC that FFmpeg cannot decode, the stream must break rather than end
// normally with damaged sound, and the next plan must know.
func TestServeRemuxBreaksWhereXHEAACCannotBeDecoded(t *testing.T) {
	for _, test := range []struct {
		name, profile, body string
		copies              bool
		// want is the body of a response that ends normally; empty means the
		// response must break.
		want    string
		decodes bool
	}{
		{name: "stops FFmpeg", profile: "xHE-AAC", body: "printf good\n" + ffmpegMissingAACDecoder + "exec sleep 60\n"},
		{name: "FFmpeg finishes first and exits 0", profile: "xHE-AAC", body: "printf good\n" + ffmpegMissingAACDecoder + "printf bad\n"},
		{name: "damaged packet of ordinary AAC", profile: "LC", body: "printf good\n" + ffmpegMissingAACDecoder + "printf bad\n", want: "goodbad", decodes: true},
		{name: "copied audio", profile: "xHE-AAC", copies: true, body: "printf good\n" + ffmpegMissingAACDecoder + "printf bad\n", want: "goodbad", decodes: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ffmpeg, _ := standInConverter(t, test.body)
			source := writeProbeFile(t, test.profile)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = ServeRemuxWithOptions(w, r, source, "mp4", 0, !test.copies, 0, 0, RemuxServeOptions{FFmpegPath: ffmpeg, AudioOnly: true})
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
			if err != nil {
				t.Fatal(err)
			}

			var body []byte
			response, err := server.Client().Do(request)
			if err == nil {
				body, err = io.ReadAll(response.Body)
				_ = response.Body.Close()
			}

			if ctx.Err() != nil {
				t.Fatal("the response outlived the failed conversion")
			}
			if broke := err != nil; broke != (test.want == "") || !broke && string(body) != test.want {
				t.Fatalf("response = %q, %v; want %q (empty: broken)", body, err, test.want)
			}
			// The next plan and a player's retries learn it from this.
			if decodes := AudioTrackDecodes(t.Context(), ffmpeg, source, 0, 60, 0); decodes != test.decodes {
				t.Fatalf("the next plan takes the track for decodable = %v, want %v", decodes, test.decodes)
			}
			if test.decodes {
				return
			}
			retry, err := server.Client().Do(request)
			if err != nil {
				t.Fatalf("retry = %v, want a refusal", err)
			}
			_ = retry.Body.Close()
			if retry.StatusCode != http.StatusInternalServerError {
				t.Fatalf("retry status = %d, want %d without another conversion", retry.StatusCode, http.StatusInternalServerError)
			}
		})
	}
}

// An HLS conversion keeps the segments from before the part FFmpeg cannot
// decode, and fails the ones after it, whether or not FFmpeg wrote them.
func TestTranscodeSessionFailsSegmentsAfterUndecodableXHEAAC(t *testing.T) {
	for _, test := range []struct {
		name, profile string
		wantErr       error
	}{
		{name: "xHE-AAC", profile: "xHE-AAC", wantErr: ErrTranscodeFailed},
		{name: "ordinary AAC", profile: "LC"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ffmpeg, _ := standInConverter(t, "echo good >seg_00000.ts\nsleep 0.2\n"+ffmpegMissingAACDecoder+"echo bad >seg_00001.ts\n")
			s := startStandInHLS(t, ffmpeg, 0, writeProbeFile(t, test.profile))
			_ = awaitExit(t, s)

			if _, err := s.WaitForSegment("seg_00000.ts", time.Second); err != nil {
				t.Fatalf("segment before the undecodable part: %v", err)
			}
			if _, err := s.WaitForSegment("seg_00001.ts", time.Second); !errors.Is(err, test.wantErr) {
				t.Fatalf("segment after the undecodable part: %v, want %v", err, test.wantErr)
			}
		})
	}
}

// ffprobe can take seconds on a cold disk while FFmpeg writes on. Segments
// from that time wait for the answer, because a player that has opened one
// keeps it. A failed conversion is not started again for the player's retries.
func TestHLSWithholdsSegmentsUntilTheAudioIsChecked(t *testing.T) {
	for _, test := range []struct {
		name, profile string
		wantErr       error
	}{
		{name: "xHE-AAC", profile: "xHE-AAC", wantErr: ErrTranscodeFailed},
		{name: "ordinary AAC", profile: "LC"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ffmpeg, calls := standInConverter(t, "echo good >seg_00000.ts\nsleep 0.2\n"+ffmpegMissingAACDecoder+"sleep 0.1\necho late >seg_00001.ts\nexec sleep 60\n")
			release := holdProbe(t, ffmpeg)
			source := writeProbeFile(t, test.profile)
			s := startStandInHLS(t, ffmpeg, 0, source)
			awaitFile(t, s, "seg_00001.ts")

			if err := openWithRecovery(t, s, "seg_00000.ts"); err != nil {
				t.Errorf("segment from before the message: %v", err)
			}
			if lease, err := s.OpenSegment("seg_00001.ts"); !errors.Is(err, ErrSegmentNotFound) {
				t.Errorf("segment after the message opened before the check: %v, %v", lease, err)
			}
			time.AfterFunc(200*time.Millisecond, release)
			for range 2 {
				if err := openWithRecovery(t, s, "seg_00001.ts"); !errors.Is(err, test.wantErr) {
					t.Errorf("segment after the message: %v, want %v", err, test.wantErr)
				}
			}
			if test.wantErr != nil {
				if err := openWithRecovery(t, s, "seg_00000.ts"); err != nil {
					t.Errorf("segment from before the message, after the failure: %v", err)
				}
				if crashed, _ := s.crashState(); crashed {
					t.Error("counts as a crash, whose output is deleted")
				}
				if _, err := StartTranscode(t.Context(), standInHLSOpts(t, ffmpeg, 0, source)); !errors.Is(err, test.wantErr) {
					t.Errorf("another session's start: %v, want %v", err, test.wantErr)
				}
			}
			if got := hlsConversions(calls); got != 1 {
				t.Errorf("%d conversions ran, want 1", got)
			}
		})
	}
}

// A seek stops the run while its audio is being checked. The answer still
// decides whether another run starts.
func TestRestartWaitsForTheAudioCheck(t *testing.T) {
	ffmpeg, calls := standInConverter(t, ffmpegMissingAACDecoder+"sleep 0.1\necho late >seg_00000.ts\nexec sleep 60\n")
	release := holdProbe(t, ffmpeg)
	s := startStandInHLS(t, ffmpeg, 0, writeProbeFile(t, "xHE-AAC"))
	awaitFile(t, s, "seg_00000.ts")
	time.AfterFunc(200*time.Millisecond, release)

	if err := s.Restart(t.Context(), 30, 5); !errors.Is(err, errAudioUndecodable) {
		t.Errorf("restart = %v, want %v", err, errAudioUndecodable)
	}

	if got := hlsConversions(calls); got != 1 {
		t.Errorf("%d conversions ran, want 1", got)
	}
}

// A book's files are one FFmpeg input, and FFmpeg does not say which of them
// it failed on. The profile that counts is that of a file the run has read,
// and no file may end up refused on its own.
func TestJoinedConversionChecksTheFilesItRead(t *testing.T) {
	for _, test := range []struct {
		name          string
		first, second string
		seekSeconds   float64
		want          error
	}{
		{name: "xHE-AAC after the seek", first: "LC", second: "xHE-AAC", seekSeconds: 72, want: errAudioUndecodable},
		{name: "xHE-AAC before the seek", first: "xHE-AAC", second: "LC", seekSeconds: 72},
		{name: "xHE-AAC first", first: "xHE-AAC", second: "LC", want: errAudioUndecodable},
		{name: "xHE-AAC not reached", first: "LC", second: "xHE-AAC"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ffmpeg, _ := standInConverter(t, ffmpegMissingAACDecoder)
			first, second := writeProbeFile(t, test.first), writeProbeFile(t, test.second)

			if err := awaitExit(t, startStandInHLS(t, ffmpeg, test.seekSeconds, first, second)); !errors.Is(err, test.want) {
				t.Errorf("the run ended with %v, want %v", err, test.want)
			}

			again, err := StartTranscode(t.Context(), standInHLSOpts(t, ffmpeg, test.seekSeconds, first, second))
			if err == nil {
				_ = again.Close()
			}
			if !errors.Is(err, test.want) {
				t.Errorf("starting the book again: %v, want %v", err, test.want)
			}
			for _, file := range []string{first, second} {
				if !AudioTrackDecodes(t.Context(), ffmpeg, file, 0, 60, 0) {
					t.Error("a file of the book is refused on its own")
				}
			}
		})
	}
}

// FFmpeg keeps reading the file it opened when another one takes its place, so
// what it reports says nothing about the new file.
func TestConversionDoesNotBlameAReplacedFile(t *testing.T) {
	ffmpeg, _ := standInConverter(t, "until [ -e replaced.ts ]; do sleep 0.01; done\n"+ffmpegMissingAACDecoder+"exec sleep 60\n")
	source := writeProbeFile(t, "xHE-AAC")
	s := startStandInHLS(t, ffmpeg, 0, source)
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(source, later, later); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Opts().OutputDir, "replaced.ts"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := awaitExit(t, s); !errors.Is(err, errAudioUndecodable) {
		t.Errorf("the run ended with %v, want %v", err, errAudioUndecodable)
	}

	if !AudioTrackDecodes(t.Context(), ffmpeg, source, 0, 60, 0) {
		t.Error("the replacement is refused for what FFmpeg found in the old file")
	}
}

// slowSink takes delay for its first write.
type slowSink struct{ delay time.Duration }

func (s *slowSink) Write(p []byte) (int, error) {
	time.Sleep(s.delay) //nolint:forbidigo // The delay is the condition under test.
	s.delay = 0
	return len(p), nil
}

// The message can wait behind a line that a slow log sink is busy with, while
// FFmpeg finishes segments.
func TestAudioConversionGuardAllowsForASlowLogSink(t *testing.T) {
	ffmpeg, _ := standInConverter(t, "")
	cmd := exec.Command(ffmpeg)
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	guard := &audioConversionGuard{
		ctx: t.Context(), cmd: cmd, next: &slowSink{delay: 200 * time.Millisecond},
		source: newConversionSource(t.Context(), ffmpeg, writeProbeFile(t, "xHE-AAC"), 0),
	}
	_, _ = guard.Write([]byte("another line\n"))
	during := time.Now().Add(-150 * time.Millisecond)
	_, _ = guard.Write([]byte("[aist#0:0/aac @ 0x1] [dec:aac @ 0x2] Error submitting packet to decoder: Not yet implemented in FFmpeg, patches welcome\n"))

	if !guard.failed() || !guard.withholds(during) {
		t.Error("a segment finished while the message waited can be served")
	}
}

// Other lines can carry the same text, such as a file name FFmpeg echoes.
func TestAudioConversionGuardReadsOnlyTheAACDecoder(t *testing.T) {
	for _, line := range []string{
		"Error opening input file /books/Not yet implemented in FFmpeg.m4b\n",
		"[vist#0:0/hevc @ 0x1] [dec:hevc @ 0x2] Error submitting packet to decoder: Not yet implemented in FFmpeg, patches welcome\n",
		"[aist#0:0/aac @ 0x1] [dec:aac @ 0x2] Error submitting packet to decoder: Invalid data found when processing input\n",
	} {
		guard := &audioConversionGuard{ctx: t.Context(), next: io.Discard}
		for _, part := range strings.SplitAfter(line, " ") {
			_, _ = guard.Write([]byte(part))
		}
		if guard.suspected() {
			t.Errorf("took %q for undecodable audio", line)
		}
	}
}
