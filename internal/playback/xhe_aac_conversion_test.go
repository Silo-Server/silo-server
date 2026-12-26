package playback

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

// ffmpegMissingAACDecoder is the line FFmpeg logs when a conversion meets a
// packet its AAC decoder has no support for.
const ffmpegMissingAACDecoder = "echo '[aist#0:0/aac @ 0x1] [dec:aac @ 0x2] Error submitting packet to decoder: Not yet implemented in FFmpeg, patches welcome' >&2\n"

// standInConverter is standInFFmpeg with an ffprobe beside it that reports
// profile for the audio track.
func standInConverter(t *testing.T, profile, body string) string {
	t.Helper()
	// The bitstream filter probe runs the same binary and must not wait for body.
	ffmpeg, _ := standInFFmpeg(t, "case \"$*\" in *-bsfs*) exit 0;; esac\n"+body)
	probe := "#!/bin/sh\necho '" + profile + "'\n"
	if err := os.WriteFile(filepath.Join(filepath.Dir(ffmpeg), "ffprobe"), []byte(probe), 0o700); err != nil {
		t.Fatal(err)
	}
	return ffmpeg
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
			ffmpeg, source := standInConverter(t, test.profile, test.body), writeProbeFile(t, "audio")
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
			if undecodable := audioTrackKnownUndecodable(ffmpeg, source, 0); undecodable == test.decodes {
				t.Fatalf("recorded as undecodable = %v, want %v", undecodable, !test.decodes)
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
			ffmpeg := standInConverter(t, test.profile, "echo good >seg_00000.ts\nsleep 0.1\n"+ffmpegMissingAACDecoder+"echo bad >seg_00001.ts\n")
			dir := t.TempDir()
			opts := TranscodeOpts{InputPath: writeProbeFile(t, "audio"), OutputDir: dir, FFmpegPath: ffmpeg, TargetCodecAudio: "aac"}
			s := &TranscodeSession{outputDir: dir, opts: opts, running: true, done: make(chan struct{})}
			cmd := fspath.CommandContext(t.Context(), ffmpeg, "-i", opts.InputPath)
			cmd.Dir = dir
			cmd.Stderr = s.newStderrWriter(t.Context(), cmd)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			s.monitorFFmpeg(t.Context(), cmd, s.done, func() {}, opts, nil, time.Now())

			if _, err := s.WaitForSegment("seg_00000.ts", time.Second); err != nil {
				t.Fatalf("segment before the undecodable part: %v", err)
			}
			if _, err := s.WaitForSegment("seg_00001.ts", time.Second); !errors.Is(err, test.wantErr) {
				t.Fatalf("segment after the undecodable part: %v, want %v", err, test.wantErr)
			}
		})
	}
}

// FFmpeg does not say which file of a joined run it failed on, so the failure
// must not make a book's first file count as undecodable on its own.
func TestAudioConversionGuardBlamesNoFileOfAJoinedRun(t *testing.T) {
	ffmpeg := standInConverter(t, "xHE-AAC", "")
	cmd := fspath.CommandContext(t.Context(), ffmpeg)
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	first := writeProbeFile(t, "first")
	guard := newAudioConversionGuard(t.Context(), cmd, TranscodeOpts{
		TargetCodecAudio: "aac", FFmpegPath: ffmpeg,
		AudiobookFiles: []AudiobookFile{{Path: first, Duration: 20}, {Path: writeProbeFile(t, "second"), Duration: 20}},
	})
	_, _ = guard.Write([]byte("[aist#0:0/aac @ 0x1] [dec:aac @ 0x2] Error submitting packet to decoder: Not yet implemented in FFmpeg, patches welcome\n"))

	if _, failed := guard.failed(); !failed {
		t.Error("the joined run did not fail")
	}
	if audioTrackKnownUndecodable(ffmpeg, first, 0) {
		t.Error("the first file was recorded as undecodable")
	}
}

// Other lines can carry the same text, such as a file name FFmpeg echoes.
func TestAudioConversionGuardReadsOnlyTheAACDecoder(t *testing.T) {
	for _, line := range []string{
		"Error opening input file /books/Not yet implemented in FFmpeg.m4b\n",
		"[vist#0:0/hevc @ 0x1] [dec:hevc @ 0x2] Error submitting packet to decoder: Not yet implemented in FFmpeg, patches welcome\n",
		"[aist#0:0/aac @ 0x1] [dec:aac @ 0x2] Error submitting packet to decoder: Invalid data found when processing input\n",
	} {
		guard := &audioConversionGuard{ctx: t.Context()}
		for _, part := range strings.SplitAfter(line, " ") {
			_, _ = guard.Write([]byte(part))
		}
		if guard.checked {
			t.Errorf("took %q for undecodable audio", line)
		}
	}
}
