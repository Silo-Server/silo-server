package playback

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// ffmpegMissingAACDecoder is the line FFmpeg logs when a conversion meets a
// packet its AAC decoder has no support for.
const ffmpegMissingAACDecoder = "echo '[aist#0:0/aac @ 0x1] [dec:aac @ 0x2] Error submitting packet to decoder: Not yet implemented in FFmpeg, patches welcome' >&2\n"

// ffmpegRepeatedAACDecoder is the same message again. Unless FFmpeg is asked for
// every message, it counts those and says so when it exits.
const ffmpegRepeatedAACDecoder = "case \"$*\" in *'-loglevel repeat+error '*) " + ffmpegMissingAACDecoder + ";; *) trap \"echo '    Last message repeated 1 times' >&2\" EXIT;; esac\n"

// standInConverter is standInFFmpeg running body for a conversion, with an
// ffprobe beside it that reports a file's contents as its audio profile. The
// samples AudioTrackDecodes takes find nothing wrong, so it refuses a file
// only once a conversion has.
func standInConverter(t *testing.T, body string) (string, func() []string) {
	t.Helper()
	ffmpeg, calls := standInFFmpeg(t, "case \"$*\" in *-bsfs*) exit 0;;\n*'-f null'*) sample=$(cat \"${0%/*}/unsupported\" 2>/dev/null) && case \"$*\" in *\"$sample\"*) "+ffmpegMissingAACDecoder+";; esac\nexit 0;; esac\n"+body)
	writeProbeScript(t, ffmpeg, "")
	return ffmpeg, calls
}

// failSample makes one sample of a standInConverter meet a missing decoder:
// seconds from start, in a file decoded on its own.
func failSample(t *testing.T, ffmpeg string, start, seconds int) {
	t.Helper()
	sample := fmt.Sprintf("-ss %d.000 -t %d ", start, seconds)
	if err := os.WriteFile(filepath.Join(filepath.Dir(ffmpeg), "unsupported"), []byte(sample), 0o600); err != nil {
		t.Fatal(err)
	}
}

// failEverySample is failSample for all of them.
func failEverySample(t *testing.T, ffmpeg string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(filepath.Dir(ffmpeg), "unsupported"), []byte("-f null"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// writeProbeScript writes the ffprobe beside ffmpeg, which runs body before it
// answers.
func writeProbeScript(t *testing.T, ffmpeg, body string) {
	t.Helper()
	probe := "#!/bin/sh\nfor input; do :; done\n" + body + "cat \"$input\"\n"
	if err := os.WriteFile(filepath.Join(filepath.Dir(ffmpeg), "ffprobe"), []byte(probe), 0o700); err != nil {
		t.Fatal(err)
	}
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

// A segment with damaged sound can outlive the run that failed, when the output
// directory turns read-only. It must not be served, unlike the one a later run
// writes in its place, even one the file clock gives the same time.
func TestHLSWithholdsDamagedSegmentsItCannotDelete(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can delete from a read-only directory")
	}
	ffmpeg, calls := standInConverter(t, "case \"$*\" in *'-start_number 10 '*) sleep 0.2; chmod 700 .; echo good >new; touch -r seg_00010.ts new; mv -f new seg_00010.ts; exit 0;; esac\n"+
		"echo good >seg_00007.ts\nsleep 0.2\n"+ffmpegMissingAACDecoder+"echo damaged >seg_00010.ts\nprintf '#EXTM3U\\n#EXT-X-TARGETDURATION:6\\n#EXT-X-MEDIA-SEQUENCE:10\\n#EXTINF:6.0,\\nseg_00010.ts\\n' >stream.m3u8\nchmod 500 .\n")
	opts := standInHLSOpts(t, ffmpeg, 0, writeProbeFile(t, "xHE-AAC"), writeProbeFile(t, "xHE-AAC"))
	dir := opts.OutputDir
	// The check that fails the run ends after the directory turned read-only.
	writeProbeScript(t, ffmpeg, "while [ -w '"+dir+"' ]; do sleep 0.01; done\n")
	s, err := StartTranscode(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(dir, 0o700)
		_ = s.Close()
	})
	if err := awaitExit(t, s); !errors.Is(err, errAudioUndecodable) {
		t.Fatalf("the run ended with %v, want %v", err, errAudioUndecodable)
	}
	if _, err := os.Stat(filepath.Join(dir, "seg_00010.ts")); err != nil {
		t.Fatalf("the damaged segment is gone: %v", err)
	}

	if lease, err := s.OpenSegment("seg_00010.ts"); !errors.Is(err, ErrSegmentNotFound) {
		t.Errorf("the damaged segment opened: %v, %v", lease, err)
	}
	if err := openWithRecovery(t, s, "seg_00007.ts"); err != nil {
		t.Errorf("segment from before the message: %v", err)
	}
	// The player asks again once the later run has started. The old playlist
	// still lists the damaged segment, but that is not the later run's progress.
	restart := func(ctx context.Context, segment int, seen time.Time) (SegmentRecoveryTarget, bool, error) {
		target, ok, err := s.RestartSegmentSince(ctx, segment, seen)
		if err := openWithRecovery(t, s, "seg_00010.ts"); err != nil {
			t.Errorf("a second request: %v", err)
		}
		return target, ok, err
	}
	lease, err := OpenSegmentWithRecovery(t.Context(), s, "seg_00010.ts", SegmentRecoveryOptions{Restart: restart})
	if err != nil {
		t.Fatalf("the same segment from a run past the file that failed: %v", err)
	}
	defer func() { _ = lease.Close() }()
	if data, err := io.ReadAll(lease.File); err != nil || string(data) != "good\n" {
		t.Errorf("served %q, %v; want the segment of the later run", data, err)
	}
	if got := hlsConversions(calls); got != 2 {
		t.Errorf("%d conversions ran, want 2", got)
	}
}

// slowGroupReader reads no group until FFmpeg has exited, and makes the output
// directory read-only at the third.
type slowGroupReader struct {
	copyGroupReader
	dir    string
	exited <-chan struct{}
}

func (r slowGroupReader) start(group []byte) (float64, error) {
	<-r.exited
	at, err := r.copyGroupReader.start(group)
	if err == nil && at == 4 {
		err = os.Chmod(r.dir, 0o500)
	}
	return at, err
}

// A planned copy assembles its last segments after FFmpeg exits. They hold
// damaged sound too, and an error in assembling them does not turn undecodable
// audio into a crash that a restart could fix.
func TestPlannedCopyWithholdsSegmentsAssembledAfterTheFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can delete from a read-only directory")
	}
	dir := t.TempDir()
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	ffmpeg, _ := standInConverter(t, "")
	writeProbeScript(t, ffmpeg, "sleep 0.1\n")
	plan := &copySegmentPlan{durations: []float64{2, 2, 2}, keyframes: []float64{0, 2, 4}, firstKey: []int{0, 1, 2}}
	a := newCopyGroupAssembler(dir, plan)
	prefix := a.startRun(0, "aac", 0)
	if err := os.WriteFile(filepath.Join(dir, "init.mp4"), testInit(), 0o600); err != nil {
		t.Fatal(err)
	}
	writeCopyGroups(t, dir, prefix, 3)
	exited := make(chan struct{})
	a.run.reader = slowGroupReader{a.run.reader, dir, exited}
	s := &TranscodeSession{outputDir: dir, opts: plannedOpts(), copyPlan: plan, copyGroups: a, running: true, done: make(chan struct{})}
	cmd := exec.CommandContext(t.Context(), "sh", "-c", ffmpegMissingAACDecoder)
	cmd.Stderr = s.newStderrWriter(t.Context(), cmd, s.opts, newConversionSource(t.Context(), ffmpeg, writeProbeFile(t, "xHE-AAC"), 0))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	s.monitorFFmpeg(t.Context(), cmd, s.done, func() { close(exited) }, s.opts, nil, time.Now())

	if err := s.WaitError(); !errors.Is(err, errAudioUndecodable) {
		t.Errorf("the run ended with %v, want %v", err, errAudioUndecodable)
	}
	if _, err := os.Stat(filepath.Join(dir, "seg_00001.m4s")); err != nil {
		t.Fatalf("the damaged segment is gone: %v", err)
	}
	if lease, err := s.OpenSegment("seg_00001.m4s"); !errors.Is(err, ErrSegmentNotFound) {
		t.Errorf("the damaged segment opened: %v, %v", lease, err)
	}
	if decision := s.SegmentRecoveryDecision(1, time.Now()); decision.Wait {
		t.Errorf("a request for it waits: %s", decision.Reason)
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

// A message that proved nothing must not hide the one about audio FFmpeg cannot
// decode, whether it was found harmless or is still being checked.
func TestConversionChecksLaterMessages(t *testing.T) {
	for _, test := range []struct {
		// probe runs before ffprobe answers.
		name, probe, later string
	}{
		{name: "damaged packet in an earlier file", later: ffmpegMissingAACDecoder},
		{name: "the same message again", later: ffmpegRepeatedAACDecoder},
		{name: "damaged packet still being checked", probe: "until [ -e \"$input.checked\" ]; do sleep 0.01; done\n", later: ffmpegMissingAACDecoder + "touch \"$first.checked\"\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			first, second := writeProbeFile(t, "LC"), writeProbeFile(t, "xHE-AAC")
			// The second message comes once ten segments, the first file, are done.
			ffmpeg, _ := standInConverter(t, "first='"+first+"'\n"+ffmpegMissingAACDecoder+"sleep 0.2\necho good >seg_00009.ts\necho good >seg_00010.ts\nsleep 0.2\n"+test.later+"sleep 0.1\necho late >seg_00011.ts\nsleep 0.2\n")
			writeProbeScript(t, ffmpeg, test.probe)
			failSample(t, ffmpeg, 6, 12) // of the second file, from segment 11 on
			if err := os.WriteFile(second+".checked", nil, 0o600); err != nil {
				t.Fatal(err)
			}
			s := startStandInHLS(t, ffmpeg, 0, first, second)

			if err := awaitExit(t, s); !errors.Is(err, errAudioUndecodable) {
				t.Fatalf("the run ended with %v, want %v", err, errAudioUndecodable)
			}
			if err := openWithRecovery(t, s, "seg_00010.ts"); err != nil {
				t.Errorf("segment from before the second message: %v", err)
			}
			if err := openWithRecovery(t, s, "seg_00011.ts"); !errors.Is(err, ErrTranscodeFailed) {
				t.Errorf("segment after the second message: %v, want %v", err, ErrTranscodeFailed)
			}
		})
	}
}

// FFmpeg can read a damaged file before the one it starts in. A count of its
// messages that comes once the start is long done must not be taken for one
// about the playable file.
func TestJoinedConversionPlaysPastRepeatedMessages(t *testing.T) {
	ffmpeg, _ := standInConverter(t, ffmpegMissingAACDecoder+ffmpegRepeatedAACDecoder+"sleep 0.2\necho good >seg_00012.ts\nsleep 0.2\necho good >seg_00013.ts\n")
	first, second := writeProbeFile(t, "LC"), writeProbeFile(t, "xHE-AAC")
	for _, run := range []string{"first", "second"} {
		s, err := StartTranscode(t.Context(), standInHLSOpts(t, ffmpeg, 72, first, second))
		if err != nil {
			t.Fatalf("%s start: %v", run, err)
		}
		t.Cleanup(func() { _ = s.Close() })
		if err := awaitExit(t, s); err != nil {
			t.Errorf("the %s run ended with %v", run, err)
		}
		if err := openWithRecovery(t, s, "seg_00013.ts"); err != nil {
			t.Errorf("the last segment of the %s run: %v", run, err)
		}
	}
}

// While a slow disk holds up a check, a damaged file can log up to the start of
// the unsupported one. The segments between stay playable.
func TestJoinedConversionKeepsSegmentsFromDuringACheck(t *testing.T) {
	messages := "for i in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15; do " + ffmpegMissingAACDecoder + "sleep 0.01; done\n"
	ffmpeg, _ := standInConverter(t, messages+"echo good >seg_00007.ts\n"+messages+"echo good >seg_00008.ts\n"+messages+"echo good >seg_00009.ts\n"+messages+"echo late >seg_00010.ts\nexec sleep 60\n")
	failEverySample(t, ffmpeg)
	release := holdProbe(t, ffmpeg)
	s := startStandInHLS(t, ffmpeg, 0, writeProbeFile(t, "LC"), writeProbeFile(t, "xHE-AAC"))
	awaitFile(t, s, "seg_00010.ts")
	release()

	if err := awaitExit(t, s); !errors.Is(err, errAudioUndecodable) {
		t.Fatalf("the run ended with %v, want %v", err, errAudioUndecodable)
	}
	if err := openWithRecovery(t, s, "seg_00008.ts"); err != nil {
		t.Errorf("segment of the playable file: %v", err)
	}
	if err := openWithRecovery(t, s, "seg_00010.ts"); !errors.Is(err, ErrTranscodeFailed) {
		t.Errorf("segment of the unsupported file: %v, want %v", err, ErrTranscodeFailed)
	}
}

// A damaged file can log for as long as FFmpeg reads it. The checks that wait
// hold back segments, so they must not pile up.
func TestConversionBoundsTheWaitingChecks(t *testing.T) {
	ffmpeg, _ := standInConverter(t, "")
	release := holdProbe(t, ffmpeg)
	guard := &audioConversionGuard{ctx: t.Context(), source: newConversionSource(t.Context(), ffmpeg, writeProbeFile(t, "LC"), 0)}
	started := time.Now()
	for i := range 1000 {
		guard.suspect(started.Add(time.Duration(i) * 2 * decoderMessageLag))
	}
	guard.mu.Lock()
	waiting := len(guard.messages)
	guard.mu.Unlock()
	release()

	if waiting > 10 {
		t.Errorf("%d checks wait", waiting)
	}
	if guard.failed() || guard.suspected() {
		t.Error("damaged packets of ordinary AAC count as undecodable")
	}
}

// FFmpeg may not log again after a check that failed, so the same message is
// checked again. A run that got no answer twice still checks its later messages.
func TestConversionAsksFFprobeAgain(t *testing.T) {
	for _, test := range []struct {
		name, body string
		failures   int
	}{
		{name: "for the same message", failures: 1, body: ffmpegMissingAACDecoder},
		{name: "for a later message", failures: 2, body: ffmpegMissingAACDecoder + "sleep 0.5\n" + ffmpegMissingAACDecoder},
	} {
		t.Run(test.name, func(t *testing.T) {
			ffmpeg, _ := standInConverter(t, test.body+"sleep 0.1\necho late >seg_00000.ts\nsleep 0.2\n")
			writeProbeScript(t, ffmpeg, fmt.Sprintf("tries=${0%%/*}/tries\necho >>\"$tries\"\n[ $(wc -l <\"$tries\") -gt %d ] || exit 1\n", test.failures))
			s := startStandInHLS(t, ffmpeg, 0, writeProbeFile(t, "xHE-AAC"))

			if err := awaitExit(t, s); !errors.Is(err, errAudioUndecodable) {
				t.Errorf("the run ended with %v, want %v", err, errAudioUndecodable)
			}
			if err := openWithRecovery(t, s, "seg_00000.ts"); !errors.Is(err, ErrTranscodeFailed) {
				t.Errorf("segment after the message: %v, want %v", err, ErrTranscodeFailed)
			}
		})
	}
}

// A mount that hangs for a while must not end the watch. The audio is let
// through for ten seconds. Then what FFmpeg logged meanwhile is checked, even if
// it logs nothing more because the throttler stopped it.
func TestConversionChecksMessagesAfterAPause(t *testing.T) {
	ffmpeg, _ := standInConverter(t, "")
	ready := filepath.Join(t.TempDir(), "ready")
	writeProbeScript(t, ffmpeg, "[ -e '"+ready+"' ] || exit 1\n")
	source := writeProbeFile(t, "xHE-AAC")
	synctest.Test(t, func(t *testing.T) {
		cmd := exec.CommandContext(t.Context(), "true")
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
		guard := &audioConversionGuard{ctx: t.Context(), cmd: cmd, source: newConversionSource(t.Context(), ffmpeg, source, 0)}
		guard.suspect(time.Now())
		if guard.failed() {
			t.Fatal("failed without an answer")
		}

		damaged := time.Now()
		guard.suspect(damaged)
		if guard.suspected() || guard.withholds(damaged) {
			t.Error("a message right after two failed checks holds back segments")
		}
		if err := os.WriteFile(ready, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * audioProfileProbeTimeout) //nolint:forbidigo // Advances synctest's fake clock.
		synctest.Wait()

		if !guard.failed() || !guard.withholds(damaged) {
			t.Error("the message was not checked after the pause")
		}
	})
}

// With an ffprobe that never answers, every message must not cost the listener
// another wait.
func TestConversionStopsAskingAnFFprobeThatFails(t *testing.T) {
	ffmpeg, _ := standInConverter(t, strings.Repeat(ffmpegMissingAACDecoder+"sleep 0.1\n", 5)+"echo good >seg_00000.ts\n")
	asked := filepath.Join(filepath.Dir(ffmpeg), "asked")
	writeProbeScript(t, ffmpeg, "echo >>'"+asked+"'\nexit 1\n")
	s := startStandInHLS(t, ffmpeg, 0, writeProbeFile(t, "xHE-AAC"))

	if err := awaitExit(t, s); err != nil {
		t.Errorf("the run ended with %v", err)
	}
	if err := openWithRecovery(t, s, "seg_00000.ts"); err != nil {
		t.Errorf("segment: %v", err)
	}

	calls, err := os.ReadFile(asked)
	if err != nil {
		t.Fatal(err)
	}
	// Twice for the first message, and once for the others when the run ended.
	if got := strings.Count(string(calls), "\n"); got != 3 {
		t.Errorf("asked ffprobe %d times, want 3", got)
	}
}

// A book's files are one FFmpeg input, and FFmpeg does not say which of them
// it failed on. A damaged packet of ordinary AAC must not stop a book whose
// xHE-AAC can be played, and no file may end up refused on its own.
func TestJoinedConversionChecksTheFilesItRead(t *testing.T) {
	for _, test := range []struct {
		name          string
		first, second string
		seekSeconds   float64
		// unsupported is a sample of the second file that fails on its own:
		// its start and length.
		unsupported [2]int
		want        error
	}{
		{name: "unsupported xHE-AAC after the seek", first: "LC", second: "xHE-AAC", seekSeconds: 72, unsupported: [2]int{12, 12}, want: errAudioUndecodable},
		{name: "playable xHE-AAC after the seek", first: "LC", second: "xHE-AAC", seekSeconds: 72},
		{name: "unsupported xHE-AAC next", first: "LC", second: "xHE-AAC", seekSeconds: 54, unsupported: [2]int{0, 6}, want: errAudioUndecodable},
		{name: "playable xHE-AAC next", first: "LC", second: "xHE-AAC", seekSeconds: 54},
		{name: "xHE-AAC before the seek", first: "xHE-AAC", second: "LC", seekSeconds: 72},
		{name: "xHE-AAC first", first: "xHE-AAC", second: "LC", want: errAudioUndecodable},
		{name: "xHE-AAC not reached", first: "LC", second: "xHE-AAC"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ffmpeg, _ := standInConverter(t, ffmpegMissingAACDecoder)
			if test.unsupported != [2]int{} {
				failSample(t, ffmpeg, test.unsupported[0], test.unsupported[1])
			}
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

// An audiobook is converted up to the length the catalog gives each file. Once
// that leaves out the audio that failed, the book can be converted.
func TestAudiobookFailureHoldsForTheLengthsPlayed(t *testing.T) {
	for _, files := range [][]string{{"xHE-AAC"}, {"LC", "xHE-AAC"}} {
		t.Run(strings.Join(files, " and "), func(t *testing.T) {
			ffmpeg, _ := standInConverter(t, "grep -q 'outpoint 45' audiobook.ffconcat && exit 0\necho good >seg_00010.ts\nsleep 0.2\n"+ffmpegMissingAACDecoder)
			failSample(t, ffmpeg, 6, 12) // of the second file, from segment 11 on
			opts := standInHLSOpts(t, ffmpeg, 0)
			for _, profile := range files {
				opts.AudiobookFiles = append(opts.AudiobookFiles, AudiobookFile{Path: writeProbeFile(t, profile), Duration: 60})
			}
			last := len(files) - 1
			for _, test := range []struct {
				length float64
				want   error
			}{{60, errAudioUndecodable}, {45, nil}, {60, errAudioUndecodable}} {
				opts.OutputDir = t.TempDir()
				opts.AudiobookFiles[last].Duration = test.length
				s, err := StartTranscode(t.Context(), opts)
				if err == nil {
					err = awaitExit(t, s)
					_ = s.Close()
				}
				if !errors.Is(err, test.want) {
					t.Errorf("converting the last file up to %v s: %v, want %v", test.length, err, test.want)
				}
			}
		})
	}
}

// A listener who resumes past the file that failed hears audio FFmpeg can
// decode, in the same session or in another one.
func TestAudiobookResumesPastTheFileThatFailed(t *testing.T) {
	for _, test := range []struct {
		// decoded is the last segment, of ten a file, finished before the
		// message. FFmpeg can finish another as it logs it.
		name, decoded, next string
		// length is the first file's, in seconds.
		length float64
		// unsupported files fail on their own too, not only with the setup of
		// the file before them.
		unsupported bool
		// fails and plays are the segments runs start at after the failure.
		fails, plays []int
	}{
		{name: "first file failed", decoded: "seg_00007.ts", next: "seg_00008.ts", length: 60, fails: []int{0, 9}, plays: []int{10, 15}},
		{name: "first file failed and ends inside a segment", decoded: "seg_00007.ts", next: "seg_00008.ts", length: 61, fails: []int{0, 10}, plays: []int{11, 15}},
		{name: "first file failed and its length was rounded up", decoded: "seg_00007.ts", next: "seg_00008.ts", length: 60.0004, fails: []int{0, 9}, plays: []int{10, 15}},
		{name: "second file failed", decoded: "seg_00009.ts", next: "seg_00010.ts", length: 60, unsupported: true, fails: []int{0, 10, 19}},
		{name: "second file failed with the setup of the first", decoded: "seg_00009.ts", next: "seg_00010.ts", length: 60, fails: []int{0, 9}, plays: []int{10, 15}},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Like FFmpeg, a run starts in the first file if the list has that
			// end even a fraction of a millisecond later.
			inFirst := "awk -v at=$((segment * 6)) '$1 == \"duration\" { exit $2 <= at }' audiobook.ffconcat && " + ffmpegMissingAACDecoder
			ffmpeg, calls := standInConverter(t, "for segment in 10 11 15; do case \"$*\" in *\"-start_number $segment \"*) "+inFirst+"echo good >seg_000$segment.ts; exit 0;; esac; done\n"+
				"echo good >"+test.decoded+"\nsleep 0.2\necho late >"+test.next+"\n"+ffmpegMissingAACDecoder)
			if test.unsupported {
				failEverySample(t, ffmpeg)
			}
			paths := []string{writeProbeFile(t, "xHE-AAC"), writeProbeFile(t, "xHE-AAC")}
			start := func(segment int) (*TranscodeSession, error) {
				opts := standInHLSOpts(t, ffmpeg, float64(6*segment), paths...)
				opts.AudiobookFiles[0].Duration = test.length
				s, err := StartTranscode(t.Context(), opts)
				if err == nil {
					t.Cleanup(func() { _ = s.Close() })
				}
				return s, err
			}
			// The run that fails finds segment 15 there from before the seek.
			failed, err := start(15)
			if err != nil {
				t.Fatal(err)
			}
			if err := awaitExit(t, failed); err != nil {
				t.Fatal(err)
			}
			if err := failed.Restart(t.Context(), 0, 0); err != nil {
				t.Fatal(err)
			}
			if err := awaitExit(t, failed); !errors.Is(err, errAudioUndecodable) {
				t.Fatalf("the run from the start ended with %v, want %v", err, errAudioUndecodable)
			}

			for _, segment := range test.fails {
				if _, err := start(segment); !errors.Is(err, errAudioUndecodable) {
					t.Errorf("start at segment %d: %v, want %v", segment, err, errAudioUndecodable)
				}
			}
			if got := hlsConversions(calls); got != 2 {
				t.Errorf("%d conversions ran before the resume, want 2", got)
			}
			for _, segment := range test.plays {
				resumed, err := start(segment)
				if err == nil {
					err = awaitExit(t, resumed)
				}
				if err != nil {
					t.Errorf("start at segment %d: %v", segment, err)
				}
			}
			if test.plays != nil {
				if err := openWithRecovery(t, failed, fmt.Sprintf("seg_%05d.ts", test.plays[0])); err != nil {
					t.Errorf("seek past the file in the failed session: %v", err)
				}
			}
		})
	}
}

// FFmpeg keeps reading the file it opened when another one takes its place, so
// what it reports says nothing about the new file, even one that a copy tool
// gave the old one's size and modification time.
func TestConversionDoesNotBlameAReplacedFile(t *testing.T) {
	ffmpeg, _ := standInConverter(t, "until [ -e replaced.ts ]; do sleep 0.01; done\n"+ffmpegMissingAACDecoder+"exec sleep 60\n")
	source, replacement := writeProbeFile(t, "xHE-AAC"), writeProbeFile(t, "xHE-AAC")
	info, err := os.Stat(source)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(replacement, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	s := startStandInHLS(t, ffmpeg, 0, source)
	if err := os.Rename(replacement, source); err != nil {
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

// A damaged file can draw a message for every packet. Decoding the playable file
// after it for each would hold segments back until their requests time out.
func TestJoinedConversionDecodesAPlayableStretchOnce(t *testing.T) {
	ffmpeg, calls := standInConverter(t, strings.Repeat(ffmpegMissingAACDecoder+"sleep 0.1\n", 5))
	s := startStandInHLS(t, ffmpeg, 54, writeProbeFile(t, "LC"), writeProbeFile(t, "xHE-AAC"))

	if err := awaitExit(t, s); err != nil {
		t.Errorf("the run ended with %v", err)
	}
	if got := strings.Count(strings.Join(calls(), "\n"), "-f null"); got != 1 {
		t.Errorf("decoded the second file %d times, want 1", got)
	}
}

// A file of a joined book can be replaced after a message about the file before
// it had it checked. The replacement then says nothing about what FFmpeg reads.
func TestJoinedConversionDoesNotTrustAReplacedFile(t *testing.T) {
	ffmpeg, calls := standInConverter(t, ffmpegMissingAACDecoder+"echo >started.ts\nuntil [ -e replaced.ts ]; do sleep 0.01; done\n"+ffmpegMissingAACDecoder)
	second, replacement := writeProbeFile(t, "xHE-AAC"), writeProbeFile(t, "xHE-AAC")
	s := startStandInHLS(t, ffmpeg, 54, writeProbeFile(t, "LC"), second)
	awaitFile(t, s, "started.ts")
	for deadline := time.Now().Add(20 * time.Second); s.currentAudioGuard().suspected() || !strings.Contains(strings.Join(calls(), "\n"), "-f null"); {
		if time.Now().After(deadline) {
			t.Fatal("the first message was not checked")
		}
		time.Sleep(5 * time.Millisecond) //nolint:forbidigo // Polls observable state: the check runs in processes of its own.
	}
	if err := os.Rename(replacement, second); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Opts().OutputDir, "replaced.ts"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := awaitExit(t, s); !errors.Is(err, errAudioUndecodable) {
		t.Errorf("the run ended with %v, want %v", err, errAudioUndecodable)
	}
}

// blockingLineSink holds every line until release is closed.
type blockingLineSink struct {
	release chan struct{}
	lines   atomic.Int64
}

func (s *blockingLineSink) WriteLine(context.Context, string, FFmpegLogAttrs, string) {
	<-s.release
	s.lines.Add(1)
}

func (s *blockingLineSink) WriteEvent(context.Context, string, FFmpegLogAttrs, string) {}

// A log sink stuck on an earlier line must not hide the message about the
// missing decoder while FFmpeg finishes segments.
func TestHLSStopsAtUndecodableAudioWhileTheLogSinkBlocks(t *testing.T) {
	ffmpeg, _ := standInConverter(t, "echo 'an earlier line' >&2\nsleep 0.1\n"+ffmpegMissingAACDecoder+"sleep 0.2\necho late >seg_00000.ts\nexec sleep 60\n")
	releaseProbe := holdProbe(t, ffmpeg)
	opts := standInHLSOpts(t, ffmpeg, 0, writeProbeFile(t, "xHE-AAC"))
	sink := &blockingLineSink{release: make(chan struct{})}
	opts.FFmpegLogSink = sink
	s, err := StartTranscode(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	defer close(sink.release)
	awaitFile(t, s, "seg_00000.ts")

	if lease, err := s.OpenSegment("seg_00000.ts"); !errors.Is(err, ErrSegmentNotFound) {
		t.Errorf("segment after the message opened: %v, %v", lease, err)
	}
	releaseProbe()
	if err := openWithRecovery(t, s, "seg_00000.ts"); !errors.Is(err, ErrTranscodeFailed) {
		t.Errorf("segment after the message: %v, want %v", err, ErrTranscodeFailed)
	}
}

// runLineSink takes no line until release is closed, then notes the run each
// one is logged under.
type runLineSink struct {
	release chan struct{}
	lines   chan string
}

func (s *runLineSink) WriteLine(_ context.Context, _ string, attrs FFmpegLogAttrs, line string) {
	<-s.release
	s.lines <- fmt.Sprintf("%s: segment %d at %v s, restart %d", line, attrs.StartSegmentNumber, attrs.SeekSeconds, attrs.RestartCount)
}

func (s *runLineSink) WriteEvent(context.Context, string, FFmpegLogAttrs, string) {}

// Lines can wait for the sink past a seek. They still belong to the run that
// wrote them.
func TestFFmpegLinesKeepTheirRunAcrossARestart(t *testing.T) {
	ffmpeg, _ := standInConverter(t, "echo first >&2\necho second >&2\necho good >seg_00000.ts\necho good >seg_00004.ts\nexec sleep 60\n")
	opts := standInHLSOpts(t, ffmpeg, 0, writeProbeFile(t, "LC"))
	sink := &runLineSink{release: make(chan struct{}), lines: make(chan string, 10)}
	opts.FFmpegLogSink = sink
	s, err := StartTranscode(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	release := sync.OnceFunc(func() { close(sink.release) })
	defer release()
	awaitFile(t, s, "seg_00000.ts")

	if err := s.Restart(t.Context(), 24, 4); err != nil {
		t.Fatal(err)
	}
	release()

	for _, want := range []string{
		"first: segment 0 at 0 s, restart 0", "second: segment 0 at 0 s, restart 0",
		"first: segment 4 at 24 s, restart 1", "second: segment 4 at 24 s, restart 1",
	} {
		select {
		case got := <-sink.lines:
			if got != want {
				t.Errorf("logged %q, want %q", got, want)
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("not logged: %q", want)
		}
	}
}

// A joined book asks FFmpeg for every message. A damaged file must not use up
// the lines a session may log.
func TestJoinedConversionLogsRepeatedLinesOnce(t *testing.T) {
	ffmpeg, _ := standInConverter(t, "for i in 1 2 3 4 5; do echo damaged >&2; done\necho other >&2\necho last >&2\necho last >&2\nprintf unfinished >&2\n")
	opts := standInHLSOpts(t, ffmpeg, 0, writeProbeFile(t, "LC"))
	sink := &runLineSink{release: make(chan struct{}), lines: make(chan string, 20)}
	close(sink.release)
	opts.FFmpegLogSink = sink
	s, err := StartTranscode(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := awaitExit(t, s); err != nil {
		t.Fatal(err)
	}

	var logged []string
	for len(sink.lines) > 0 {
		line, _, _ := strings.Cut(<-sink.lines, ":")
		logged = append(logged, strings.TrimSpace(line))
	}
	want := "damaged, Last message repeated 4 times, other, last, Last message repeated 1 times, unfinished"
	if got := strings.Join(logged, ", "); got != want {
		t.Errorf("logged %q, want %q", got, want)
	}
}

// FFmpeg can log without end while the sink is stuck. What waits for the sink
// stays within the caps on what a session logs.
func TestFFmpegLinesWaitingForTheSinkAreBounded(t *testing.T) {
	sink := &blockingLineSink{release: make(chan struct{})}
	s := &TranscodeSession{opts: TranscodeOpts{FFmpegLogSink: sink}}
	const written = 3 * maxPersistedFFmpegLines
	for range written {
		s.queueFFmpegLine(t.Context(), &FFmpegLogAttrs{}, "line")
	}
	s.stderrLines.mu.Lock()
	waiting := len(s.stderrLines.lines)
	s.stderrLines.mu.Unlock()
	if waiting > maxPersistedFFmpegLines+1 {
		t.Errorf("%d lines wait for the sink", waiting)
	}

	close(sink.release)
	s.awaitFFmpegLines(20 * time.Second)

	s.mu.Lock()
	defer s.mu.Unlock()
	if got := sink.lines.Load(); got != maxPersistedFFmpegLines || s.stderrDroppedLines != written-maxPersistedFFmpegLines || !s.stderrCapLogged {
		t.Errorf("logged %d lines, counted %d dropped, cap reported %v", got, s.stderrDroppedLines, s.stderrCapLogged)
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
