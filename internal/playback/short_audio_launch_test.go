package playback

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

func TestShortAudioOptionalOpen(t *testing.T) {
	if !audioSourceFD() {
		t.Skip("requires Linux procfs")
	}
	for _, mode := range []string{"busy", "stalled", "inherited", "checkpoint", "retry", "padded", "canceled"} {
		t.Run(mode, func(t *testing.T) { checkOptionalOpen(t, mode) })
	}
}

func occupyAudioOpens(t *testing.T) func() {
	t.Helper()
	for range cap(audioSourceOpens) {
		audioSourceOpens <- struct{}{}
	}
	release := sync.OnceFunc(func() {
		for range cap(audioSourceOpens) {
			<-audioSourceOpens
		}
	})
	t.Cleanup(release)
	return release
}

func TestShortAudioOpenAfterSubtitleStaging(t *testing.T) {
	if !audioSourceFD() {
		t.Skip("requires Linux procfs")
	}
	ffmpeg, probe := realFFmpeg(t)
	source := relayedTestSource(t, ffmpeg)
	for _, mode := range []string{"slow fonts", "busy", "busy until staged", "busy alias", "busy inherited"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			opts := burnInTestOpts(t, ffmpeg, source)
			opts.TotalDuration, opts.SegmentDuration = 12, 2
			var release func()
			if mode == "slow fonts" {
				// Spend more than the audio probe budget extracting fonts,
				// well within the separate subtitle staging deadline.
				bin := t.TempDir()
				if err := os.Symlink(probe, filepath.Join(bin, "ffprobe")); err != nil {
					t.Fatal(err)
				}
				t.Setenv("REAL_FFMPEG", ffmpeg)
				opts.FFmpegPath = filepath.Join(bin, "ffmpeg")
				script := "#!/bin/sh\ncase \" $* \" in *' -dump_attachment:'*) sleep 2.1 ;; esac\nexec \"$REAL_FFMPEG\" \"$@\"\n"
				if err := os.WriteFile(opts.FFmpegPath, []byte(script), 0o700); err != nil {
					t.Fatal(err)
				}
			} else {
				release = occupyAudioOpens(t)
				if mode == "busy until staged" {
					opts.FFmpegLogSink = swapAtLaunch{NewSlogFFmpegLogSink(nil, ""), "ffmpeg process starting", release}
				}
				if mode == "busy alias" {
					opts.SubtitleCodec = "subrip" // mismatched index forces the libass alias
				}
				if mode == "busy inherited" {
					writeRecoverySegmentFile(t, opts.OutputDir, "seg_00004.ts", "old")
				}
			}
			s, err := StartTranscode(ctx, opts)
			if release != nil {
				release()
			}
			if s != nil {
				defer func() { _ = s.Close() }()
			}
			if mode == "busy inherited" {
				if !errors.Is(err, fspath.ErrOpensBusy) {
					t.Fatalf("inherited media needs binding, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := stagedSubtitleTrackName
			if mode == "busy alias" {
				want = subtitleFilterAliasName
			}
			if filepath.Base(s.Opts().subtitleFilterInputPath) != want || fillsShortAudio(s.Opts()) ||
				(len(s.cmd.ExtraFiles) > 0) != (mode == "slow fonts") {
				t.Fatalf("unexpected subtitle input %q or binding (%d descriptors)", s.Opts().subtitleFilterInputPath, len(s.cmd.ExtraFiles))
			}
			waitForRun(ctx, t, s)
			if _, err := s.GetSegment("seg_00000.ts"); err != nil {
				t.Fatal(err)
			}
			err = s.Restart(ctx, 2, 1)
			if mode == "slow fonts" {
				if err != nil {
					t.Fatal(err)
				}
				waitForRun(ctx, t, s)
				if _, err := s.GetSegment("seg_00001.ts"); err != nil {
					t.Fatal(err)
				}
			} else if !errors.Is(err, errAudioSourceUnavailable) {
				t.Fatalf("reused unverified subtitle input: %v", err)
			}
		})
	}
}

func checkOptionalOpen(t *testing.T, mode string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	opts := shortAudioMovie(ctx, t)
	rev, err := audioSourceRevision(ctx, opts.InputPath)
	if err != nil || rev == "" {
		t.Fatalf("stat revision: %q, %v", rev, err)
	}
	var opens atomic.Int32
	switch mode {
	case "stalled":
		release := make(chan struct{})
		realOpen := openAudioRevision
		openAudioRevision = func(path, revision string) (*os.File, error) {
			opens.Add(1)
			<-release
			return realOpen(path, revision)
		}
		defer func() {
			openAudioRevision = realOpen
			close(release)
		}()
	case "padded":
		opts.FFmpegLogSink = swapAtLaunch{NewSlogFFmpegLogSink(nil, ""), "ffmpeg process starting", func() { occupyAudioOpens(t) }}
	default:
		occupyAudioOpens(t)
		switch mode {
		case "inherited":
			writeRecoverySegmentFile(t, opts.OutputDir, "seg_00004.ts", "old")
		case "checkpoint":
			writeRecoverySegmentFile(t, opts.OutputDir, shortAudioRecord, "")
		case "retry":
			opts.retryAudioRevision = rev
		case "canceled":
			opts.FFmpegLogSink = swapAtLaunch{NewSlogFFmpegLogSink(nil, ""), "ffmpeg process starting", cancel}
		}
	}
	s, err := StartTranscode(ctx, opts)
	if s != nil {
		defer func() { _ = s.Close() }()
	}
	switch mode {
	case "busy", "stalled":
		if err != nil || fillsShortAudio(s.Opts()) || opens.Load() > 1 {
			t.Fatalf("expected an unpadded launch after one optional probe, opens=%d, err=%v", opens.Load(), err)
		}
		waitForRun(ctx, t, s)
		if _, err := s.GetSegment("seg_00000.ts"); err != nil {
			t.Fatal(err)
		}
	case "canceled":
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected caller cancellation, got %v", err)
		}
	default:
		if !errors.Is(err, fspath.ErrOpensBusy) {
			t.Fatalf("expected strict source binding, got %v", err)
		}
	}
}

func TestShortAudioInheritedOpenAfterProbeTimeout(t *testing.T) {
	if !audioSourceFD() {
		t.Skip("requires Linux procfs")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	opts := shortAudioMovie(ctx, t)
	writeRecoverySegmentFile(t, opts.OutputDir, "seg_00004.ts", "old")
	// Only ffprobe stalls. The movie remains immediately openable and the
	// inherited segment has no audio checkpoint to force binding on its own.
	bin := t.TempDir()
	if err := os.Symlink(opts.FFmpegPath, filepath.Join(bin, "ffmpeg")); err != nil {
		t.Fatal(err)
	}
	opts.FFmpegPath = filepath.Join(bin, "ffmpeg")
	if err := os.WriteFile(filepath.Join(bin, "ffprobe"), []byte("#!/bin/sh\nexec sleep 30\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	s, err := StartTranscode(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if time.Since(start) < shortAudioProbeTimeout || fillsShortAudio(s.Opts()) ||
		len(s.cmd.ExtraFiles) != 1 || !slices.Contains(s.cmd.Args, "/proc/self/fd/3") {
		t.Fatal("expected a bound, unpadded encode after the audio probe timed out")
	}
	if _, err := s.cmd.ExtraFiles[0].Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("parent kept the encoder input open: %v", err)
	}
	waitForRun(ctx, t, s)
	if _, err := s.GetSegment("seg_00000.ts"); err != nil {
		t.Fatal(err)
	}
}

func TestShortAudioInitialStatTimeout(t *testing.T) {
	if !audioSourceFD() {
		t.Skip("requires Linux procfs")
	}
	for _, mode := range []string{"recovered", "stalled", "canceled", "busy", "changed", "empty", "fresh", "fresh canceled"} {
		t.Run(mode, func(t *testing.T) { checkInitialStatTimeout(t, mode) })
	}
}

func checkInitialStatTimeout(t *testing.T, mode string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	opts := shortAudioMovie(ctx, t)
	if mode != "fresh" && mode != "fresh canceled" {
		writeRecoverySegmentFile(t, opts.OutputDir, "seg_00004.ts", "old")
	}
	if mode == "busy" {
		occupyAudioOpens(t)
	}
	var calls int
	stat := currentAudioRevision
	defer func() { currentAudioRevision = stat }()
	currentAudioRevision = func(check context.Context, path string) (string, error) {
		calls++
		if calls == 1 {
			if mode == "fresh canceled" {
				cancel()
				return "", check.Err()
			}
			if mode == "recovered" {
				<-check.Done() // the mount comes back after the optional lookup
				return "", check.Err()
			}
			return "", context.DeadlineExceeded
		}
		switch mode {
		case "stalled":
			<-check.Done()
			return "", check.Err()
		case "canceled":
			cancel()
			return stat(check, path)
		case "changed":
			return "previous revision", nil
		case "empty":
			return "", nil
		}
		return stat(check, path)
	}
	s, err := StartTranscode(ctx, opts)
	if s != nil {
		defer func() { _ = s.Close() }()
	}
	if mode == "fresh canceled" {
		if s != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("expected cancellation before path fallback, got session=%v, err=%v", s != nil, err)
		}
		return
	}
	want := map[string]error{
		"stalled": context.DeadlineExceeded, "canceled": context.Canceled,
		"busy": fspath.ErrOpensBusy, "changed": errAudioSourceChanged,
		"empty": errAudioSourceUnavailable,
	}[mode]
	if want != nil {
		if s != nil || !errors.Is(err, want) || calls != 2 || mode == "stalled" && ctx.Err() != nil {
			t.Fatalf("expected %v after two checks, got session=%v, err=%v, checks=%d", want, s != nil, err, calls)
		}
		if _, err := os.Stat(filepath.Join(opts.OutputDir, "seg_00004.ts")); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err != nil || fillsShortAudio(s.Opts()) {
		t.Fatalf("expected unpadded playback, got %v", err)
	}
	if mode == "fresh" {
		if calls != 1 || len(s.cmd.ExtraFiles) != 0 {
			t.Fatal("fresh playback waited for a mandatory check")
		}
	} else {
		revision, err := stat(ctx, opts.InputPath)
		if err != nil || revision == "" || s.audioSource().revision != revision || calls != 2 ||
			len(s.cmd.ExtraFiles) != 1 || !slices.Contains(s.cmd.Args, "/proc/self/fd/3") {
			t.Fatalf("expected verified input after mount recovery, got %d checks and %d descriptors", calls, len(s.cmd.ExtraFiles))
		}
		if _, err := s.cmd.ExtraFiles[0].Stat(); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("parent kept the encoder input open: %v", err)
		}
	}
	waitForRun(ctx, t, s)
	if _, err := s.GetSegment("seg_00000.ts"); err != nil {
		t.Fatal(err)
	}
}

func TestShortAudioSeekAfterStatTimeout(t *testing.T) {
	if !audioSourceFD() {
		t.Skip("requires Linux procfs")
	}
	for _, mode := range []string{"restart event", "before seek", "recovered", "unavailable", "busy"} {
		t.Run(mode, func(t *testing.T) { checkSeekAfterStatTimeout(t, mode) })
	}
}

func checkSeekAfterStatTimeout(t *testing.T, mode string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	opts := shortAudioMovie(ctx, t)
	opts.AudioTrackIndex = 0
	stat := currentAudioRevision
	defer func() { currentAudioRevision = stat }()
	currentAudioRevision = func(check context.Context, _ string) (string, error) {
		if mode == "restart event" {
			<-check.Done()
		}
		return "", context.DeadlineExceeded
	}
	replacement := filepath.Join(t.TempDir(), "replacement.mkv")
	makeSoundSource(ctx, t, opts.FFmpegPath, replacement, []soundSpan{{0, 23}})
	swap := func() {
		if err := os.Rename(replacement, opts.InputPath); err != nil {
			t.Fatal(err)
		}
	}
	if mode == "restart event" {
		opts.FFmpegLogSink = swapAtLaunch{NewSlogFFmpegLogSink(nil, ""), "ffmpeg process restart", swap}
	}
	s, err := StartTranscode(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	waitForRun(ctx, t, s)
	if _, err := s.GetSegment("seg_00000.ts"); err != nil || len(s.cmd.ExtraFiles) != 0 {
		t.Fatalf("expected segment 0 from an unbound launch: %v", err)
	}
	currentAudioRevision = stat
	switch mode {
	case "before seek":
		swap()
	case "unavailable":
		if err := os.Remove(opts.InputPath); err != nil {
			t.Fatal(err)
		}
	case "busy":
		occupyAudioOpens(t)
	}
	err = s.Restart(ctx, 12, 6)
	want := map[string]error{
		"restart event": errAudioSourceChanged, "unavailable": os.ErrNotExist, "busy": fspath.ErrOpensBusy,
	}[mode]
	if want != nil {
		if !errors.Is(err, want) {
			t.Fatalf("restart returned %v, want %v", err, want)
		}
		if _, err := s.GetSegment("seg_00000.ts"); err != nil {
			t.Fatalf("refused restart lost the first run's segment: %v", err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	waitForRun(ctx, t, s)
	if _, err := s.GetSegment("seg_00006.ts"); err != nil || len(s.cmd.ExtraFiles) != 1 {
		t.Fatalf("expected a bound run from segment 6: %v", err)
	}
	if _, err := s.GetSegment("seg_00000.ts"); !errors.Is(err, ErrSegmentNotFound) {
		t.Fatalf("reused a segment without a source revision: %v", err)
	}
	data, err := s.readOutputFile(shortAudioRecord)
	var saved audioCheckpoint
	if err != nil || json.Unmarshal(data, &saved) != nil || saved.SourceRevision == "" ||
		saved.Files["seg_00000.ts"] != "" || saved.Files["seg_00006.ts"] == "" {
		t.Fatalf("checkpoint mixed the two runs: %s, %v", data, err)
	}
	if mode == "recovered" {
		swap()
		if err := s.Restart(ctx, 0, 0); !errors.Is(err, errAudioSourceChanged) {
			t.Fatalf("later restart lost the recovered revision: %v", err)
		}
	} else if err := s.Restart(ctx, 0, 0); err != nil {
		t.Fatal(err)
	} else {
		waitForRun(ctx, t, s)
		if _, err := s.GetSegment("seg_00000.ts"); err != nil {
			t.Fatalf("could not regenerate the excluded segment: %v", err)
		}
	}
}

func TestShortAudioUnboundOutput(t *testing.T) {
	if !audioSourceFD() {
		t.Skip("requires Linux procfs")
	}
	for _, mode := range []string{"stat timeout rebuild", "busy rebuild", "busy seek"} {
		t.Run(mode, func(t *testing.T) { checkUnboundOutput(t, mode) })
	}
}

func checkUnboundOutput(t *testing.T, mode string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	opts := shortAudioMovie(ctx, t)
	ffmpeg, probe := realFFmpeg(t)
	dir := filepath.Dir(opts.InputPath)
	if err := os.Mkdir(dir+".other", 0o700); err != nil {
		t.Fatal(err)
	}
	makeSoundSource(ctx, t, ffmpeg, filepath.Join(dir+".other", "movie.mkv"), []soundSpan{{0, 30}}, "-filter:a:0", "volume=0")
	swap := mode != "stat timeout rebuild"
	if swap {
		opts.AudioTrackIndex = 0
	}
	opts.FFmpegPath = unboundEncoder(t, ffmpeg, probe, dir, swap)
	var restore func()
	if swap {
		restore = occupyAudioOpens(t)
	} else {
		stat := currentAudioRevision
		restore = func() { currentAudioRevision = stat }
		currentAudioRevision = func(context.Context, string) (string, error) { return "", context.DeadlineExceeded }
	}
	first, err := StartTranscode(ctx, opts)
	restore()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.CloseProcess() }()
	waitForRun(ctx, t, first)
	segment, err := fetchSegment(ctx, first, 0, nil)
	if err != nil || len(first.cmd.ExtraFiles) != 0 || fillsShortAudio(first.Opts()) {
		t.Fatalf("expected segment 0 from an unpadded path launch: %v", err)
	}
	if _, err := os.Stat(os.Getenv("MARKED")); err != nil {
		t.Error("no checkpoint marker at encoder launch")
	}
	if marker, err := first.readOutputFile(shortAudioRecord); err != nil || len(marker) != 0 {
		t.Errorf("expected an empty marker after the path-only run: %v", err)
	}
	if swap {
		checkTone(ctx, t, ffmpeg, segment, 0)
		restoreMovie(t, dir)
	}
	checkUnboundRetry(ctx, t, opts, first, mode)
}

// Observe the marker before FFmpeg can write anything. For the busy
// pool, swap the parent after the final stat but before FFmpeg opens it.
func unboundEncoder(t *testing.T, ffmpeg, probe, dir string, swap bool) string {
	t.Helper()
	bin := t.TempDir()
	t.Setenv("MOVIE_DIR", dir)
	t.Setenv("REAL_FFMPEG", ffmpeg)
	t.Setenv("MARKED", filepath.Join(bin, "marked"))
	t.Setenv("SWAP_MOVIE", "")
	if swap {
		t.Setenv("SWAP_MOVIE", "yes")
	}
	script := `#!/bin/sh
set -e
if test -f .short-audio.json; then touch "$MARKED"; fi
if test "$SWAP_MOVIE" = yes && test -d "$MOVIE_DIR.other"; then
  mv "$MOVIE_DIR" "$MOVIE_DIR.original"
  mv "$MOVIE_DIR.other" "$MOVIE_DIR"
fi
while test -f hold; do sleep 0.01; done
exec "$REAL_FFMPEG" "$@"
`
	if err := os.Symlink(probe, filepath.Join(bin, "ffprobe")); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(bin, "ffmpeg")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func restoreMovie(t *testing.T, dir string) {
	t.Helper()
	if err := os.Rename(dir, dir+".used"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir+".original", dir); err != nil {
		t.Fatal(err)
	}
}

func TestShortAudioUnboundStreamEnd(t *testing.T) {
	if !audioSourceFD() {
		t.Skip("requires Linux procfs")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	opts := shortAudioMovie(ctx, t)
	opts.AudioTrackIndex = 0
	ffmpeg, probe := realFFmpeg(t)
	dir := filepath.Dir(opts.InputPath)
	if err := os.Mkdir(dir+".other", 0o700); err != nil {
		t.Fatal(err)
	}
	out, err := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-i", opts.InputPath, "-map", "0:v:0",
		"-map", "0:a:0", "-t", "6", "-c", "copy", filepath.Join(dir+".other", "movie.mkv")).CombinedOutput()
	if err != nil {
		t.Fatalf("short movie: %v: %s", err, out)
	}
	opts.FFmpegPath = unboundEncoder(t, ffmpeg, probe, dir, true)
	release := occupyAudioOpens(t)
	s, err := StartTranscode(ctx, opts)
	release()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	waitForRun(ctx, t, s)
	restoreMovie(t, dir)

	// The local client still needs an empty segment past this run's end.
	// Neither the manager nor a node should report that end for the file.
	_, err = fetchSegment(ctx, s, 8, nil)
	called := false
	m := NewTranscodeManager()
	m.StreamEndsFn = func() *StreamEndRecorder {
		called = true
		return nil
	}
	if !errors.Is(err, ErrPastEndOfStream) || !m.ServePastEndOfStream(ctx, httptest.NewRecorder(), s, 42, "seg_00008.ts", err) {
		t.Fatalf("expected local end of stream, got %v", err)
	}
	if end, ok := s.LearnedStreamEnd(); ok || called {
		t.Errorf("reported unbound end %+v, recorder called %v", end, called)
	}
	checkReboundEnd(ctx, t, s)
}

func checkReboundEnd(ctx context.Context, t *testing.T, s *TranscodeSession) {
	t.Helper()
	release := occupyAudioOpens(t)
	err := s.Restart(ctx, 2, 1)
	release()
	if !errors.Is(err, fspath.ErrOpensBusy) || !s.pastEndOfStream(8) {
		t.Fatalf("refused restart lost the local end: %v", err)
	}
	// Block the new encoder before it can learn an end of its own.
	dir := s.Opts().OutputDir
	writeRecoverySegmentFile(t, dir, "hold", "")
	if err := s.Restart(ctx, 2, 1); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.LearnedStreamEnd(); ok || s.pastEndOfStream(8) {
		t.Error("bound run inherited the shorter movie's end")
	}
	if err := os.Remove(filepath.Join(dir, "hold")); err != nil {
		t.Fatal(err)
	}
	waitForRun(ctx, t, s)
	if _, err := fetchSegment(ctx, s, 8, nil); err != nil {
		t.Fatal(err)
	}
	if end, ok := s.LearnedStreamEnd(); !ok || end.Seconds < 29 {
		t.Fatalf("missing bound end: %+v", end)
	}
}

func TestShortAudioUnboundSubtitle(t *testing.T) {
	runSubtitleSourceModes(t, checkUnboundSubtitle)
}

func runSubtitleSourceModes(t *testing.T, check func(*testing.T)) {
	t.Helper()
	if audioSourceFD() {
		t.Run("with procfs", check)
	}
	t.Run("without procfs", func(t *testing.T) {
		original := audioSourceFD
		audioSourceFD = func() bool { return false }
		t.Cleanup(func() { audioSourceFD = original })
		check(t)
	})
}

func checkUnboundSubtitle(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ffmpeg, _ := realFFmpeg(t)
	opts := burnInTestOpts(t, ffmpeg, relayedTestSource(t, ffmpeg))
	opts.TotalDuration, opts.SegmentDuration = 12, 2
	stat := currentAudioRevision
	currentAudioRevision = func(context.Context, string) (string, error) { return "", context.DeadlineExceeded }
	s, err := StartTranscode(ctx, opts)
	currentAudioRevision = stat
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.CloseProcess() }()
	waitForRun(ctx, t, s)
	checkStagedLine(t, s, "Second line")
	if _, err := s.GetSegment("seg_00000.ts"); err != nil {
		t.Fatalf("fresh playback failed after the lookup timeout: %v", err)
	}
	replacement := replacementSubtitleMovie(ctx, t, opts)
	if err := os.Rename(replacement, opts.InputPath); err != nil {
		t.Fatal(err)
	}
	if err := s.Restart(ctx, 2, 1); !errors.Is(err, errAudioSourceUnavailable) {
		if err == nil {
			checkStagedLine(t, s, "Replacement line")
		}
		t.Fatalf("expected unsafe seek to be refused, got %v", err)
	}
	if marker, err := s.readOutputFile(shortAudioRecord); err != nil || len(marker) != 0 {
		t.Fatalf("refusal lost marker: %v", err)
	}
	if _, err := s.GetSegment("seg_00000.ts"); err != nil {
		t.Fatal(err)
	}
	if err := s.CloseProcess(); err != nil {
		t.Fatal(err)
	}
	opts.Reconstructed, opts.StartSegmentNumber, opts.SeekSeconds = true, 1, 2
	next, err := StartReconstructTranscode(ctx, &AutoTranscodePipeline{base: opts}, TranscodeStartup{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = next.Close() }()
	waitForRun(ctx, t, next)
	checkStagedLine(t, next, "Replacement line")
	if _, err := next.GetSegment("seg_00001.ts"); err != nil {
		t.Fatal(err)
	}
	// Once reconstruction identifies the new movie, a path check alone
	// still permits an unchanged input on a host without procfs.
	if err := next.Restart(ctx, 4, 2); err != nil {
		t.Fatalf("refused a verified restart: %v", err)
	}
	waitForRun(ctx, t, next)
	if _, err := next.GetSegment("seg_00002.ts"); err != nil {
		t.Fatal(err)
	}
}

func replacementSubtitleMovie(ctx context.Context, t *testing.T, opts TranscodeOpts) string {
	t.Helper()
	sub := filepath.Join(t.TempDir(), "new.ass")
	if err := os.WriteFile(sub, []byte(strings.ReplaceAll(burnInTestASS, "Second line", "Replacement line")), 0o600); err != nil {
		t.Fatal(err)
	}
	replacement := opts.InputPath + ".new.mkv"
	out, err := exec.CommandContext(ctx, opts.FFmpegPath, "-v", "error", "-i", opts.InputPath, "-i", sub,
		"-map", "0:v", "-map", "0:a", "-map", "1:s", "-map", "0:t", "-c", "copy", replacement).CombinedOutput()
	if err != nil {
		t.Fatalf("replacement: %v: %s", err, out)
	}
	return replacement
}

func checkStagedLine(t *testing.T, s *TranscodeSession, line string) {
	t.Helper()
	opts := s.Opts()
	data, err := os.ReadFile(opts.subtitleFilterInputPath)
	if err != nil || opts.subtitleFilterFontsDir == "" || !bytes.Contains(data, []byte(line)) {
		t.Fatalf("expected staged track with %q and fonts, got %s: %v", line, opts.subtitleFilterInputPath, err)
	}
}

func checkUnboundRetry(ctx context.Context, t *testing.T, opts TranscodeOpts, first *TranscodeSession, mode string) {
	t.Helper()
	if mode != "busy seek" {
		if err := first.CloseProcess(); err != nil {
			t.Fatal(err)
		}
		if mode == "stat timeout rebuild" {
			if err := os.Rename(filepath.Dir(opts.InputPath)+".other/movie.mkv", opts.InputPath); err != nil {
				t.Fatal(err)
			}
		}
		opts.Reconstructed, opts.StartSegmentNumber, opts.SeekSeconds = true, 6, 12
	}
	retry := func() (*TranscodeSession, error) {
		if opts.Reconstructed {
			return StartReconstructTranscode(ctx, &AutoTranscodePipeline{base: opts}, TranscodeStartup{})
		}
		err := first.Restart(ctx, 12, 6)
		return first, err
	}
	release := occupyAudioOpens(t)
	refused, err := retry()
	release()
	if !errors.Is(err, fspath.ErrOpensBusy) {
		if refused != nil && refused != first {
			_ = refused.CloseProcess()
		}
		t.Fatalf("expected mandatory open to fail, got %v", err)
	}
	for _, name := range []string{"seg_00000.ts", shortAudioRecord} {
		if _, err := os.Stat(filepath.Join(opts.OutputDir, name)); err != nil {
			t.Errorf("refusal lost %s: %v", name, err)
		}
	}
	s, err := retry()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.CloseProcess() }()
	waitForRun(ctx, t, s)
	segment, err := fetchSegment(ctx, s, 6, nil)
	if err != nil || len(s.cmd.ExtraFiles) != 1 || fillsShortAudio(s.Opts()) {
		t.Fatalf("expected a bound full-length encode from segment 6: %v", err)
	}
	ffmpeg, _ := realFFmpeg(t)
	checkTone(ctx, t, ffmpeg, segment, 2)
	if _, err := s.GetSegment("seg_00000.ts"); !errors.Is(err, ErrSegmentNotFound) {
		t.Error("reused segment 0 from the path-only launch")
	}
	data, err := s.readOutputFile(shortAudioRecord)
	var saved audioCheckpoint
	if err != nil || json.Unmarshal(data, &saved) != nil || saved.SourceRevision == "" ||
		saved.Files["seg_00000.ts"] != "" || saved.Files["seg_00006.ts"] == "" {
		t.Errorf("expected only verified output in the checkpoint: %v", err)
	}
}

func TestShortAudioInheritedOpenCanceled(t *testing.T) {
	if !audioSourceFD() {
		t.Skip("requires Linux procfs")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dir := t.TempDir()
	writeRecoverySegmentFile(t, dir, "seg_00004.ts", "old")
	s := &TranscodeSession{outputDir: dir}
	realOpen := openAudioRevision
	release := make(chan struct{})
	openAudioRevision = func(string, string) (*os.File, error) {
		cancel()
		<-release
		return nil, os.ErrNotExist
	}
	defer func() {
		openAudioRevision = realOpen
		close(release)
	}()
	cmd := &exec.Cmd{Args: []string{"ffmpeg", "-i", "movie.mkv"}}
	_, err := s.bindLaunchAudioSource(ctx, cmd, "movie.mkv", "expected", time.Now().Add(-time.Second))
	if !errors.Is(err, context.Canceled) || len(cmd.ExtraFiles) != 0 {
		t.Fatalf("expected cancellation during mandatory open, got %v", err)
	}
}

func TestAudioSwitchBusyBeforeStop(t *testing.T) {
	if !audioSourceFD() {
		t.Skip("requires Linux procfs")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	opts := shortAudioMovie(ctx, t)
	opts.AudioTrackIndex = 0
	bin := t.TempDir()
	ffmpeg, probe := realFFmpeg(t)
	if err := os.Symlink(probe, filepath.Join(bin, "ffprobe")); err != nil {
		t.Fatal(err)
	}
	// Keep the first process alive with a complete, readable playlist.
	finished := filepath.Join(bin, "finished")
	t.Setenv("FINISHED", finished)
	t.Setenv("REAL_FFMPEG", ffmpeg)
	var fillAtLaunch func()
	opts.FFmpegLogSink = swapAtLaunch{NewSlogFFmpegLogSink(nil, ""), "ffmpeg process restart", func() {
		if fillAtLaunch != nil {
			// The replacement must use the file it already acquired.
			fillAtLaunch()
		}
	}}
	opts.FFmpegPath = filepath.Join(bin, "ffmpeg")
	script := `#!/bin/sh
set -e
if test -f "$FINISHED"; then exec "$REAL_FFMPEG" "$@"; fi
"$REAL_FFMPEG" "$@"
touch "$FINISHED"
exec sleep 30
`
	if err := os.WriteFile(opts.FFmpegPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	release := occupyAudioOpens(t)
	s, err := StartTranscode(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	previous := s.Done()
	for {
		if _, err := os.Stat(finished); err == nil {
			break
		}
		select {
		case <-previous:
			t.Fatalf("first process exited: %v", s.WaitError())
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
	files := make(map[string][]byte)
	for _, name := range []string{"stream.m3u8", "seg_00000.ts", "seg_00003.ts", shortAudioRecord} {
		files[name], err = s.readOutputFile(name)
		if err != nil {
			t.Fatal(err)
		}
	}
	stopped, err := s.RestartWithAudioTrack(ctx, 6, 3, 1, 2, true)
	if !errors.Is(err, fspath.ErrOpensBusy) {
		t.Fatalf("expected busy switch refusal: %v", err)
	}
	if stopped {
		// This is the compatibility handler's rollback when the old
		// encoder was stopped. It would need another slot in the same pool.
		t.Errorf("switch stopped the original encoder, rollback returned %v", s.Restart(ctx, 6, 3))
	}
	if !s.IsRunning() || s.Done() != previous || s.Opts().AudioTrackIndex != 0 || !s.audioSource().unboundLocal {
		t.Error("refused switch did not leave the original path-only run in place")
	}
	for name, before := range files {
		if after, err := s.readOutputFile(name); err != nil || !bytes.Equal(before, after) {
			t.Errorf("refused switch changed %s: %v", name, err)
		}
	}
	release()
	var releaseAtLaunch func()
	fillAtLaunch = func() { releaseAtLaunch = occupyAudioOpens(t) }
	stopped, err = s.RestartWithAudioTrack(ctx, 6, 3, 1, 2, true)
	if err != nil || !stopped || releaseAtLaunch == nil {
		t.Fatalf("retry stopped=%v, err=%v", stopped, err)
	}
	releaseAtLaunch()
	waitForRun(ctx, t, s)
	if _, err := s.GetSegment("seg_00003.ts"); err != nil || s.Opts().AudioTrackIndex != 1 || s.audioSource().unboundLocal || len(s.cmd.ExtraFiles) != 1 {
		t.Fatalf("retry failed to publish track 1: %v", err)
	}
	if _, err := s.cmd.ExtraFiles[0].Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("settled switch kept a source descriptor: %v", err)
	}
	if _, err := os.Stat(filepath.Join(opts.OutputDir, "seg_00000.ts")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("successful switch kept old audio: %v", err)
	}
}

func TestAudioSwitchOpenTimeoutBeforeStop(t *testing.T) {
	if !audioSourceFD() {
		t.Skip("requires Linux procfs")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	opts := shortAudioMovie(ctx, t)
	opts.AudioTrackIndex = 0
	s, err := StartTranscode(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	previous := s.Done()
	release := make(chan struct{})
	realOpen := openAudioRevision
	openAudioRevision = func(path, revision string) (*os.File, error) {
		<-release
		return realOpen(path, revision)
	}
	report, stop := context.WithTimeout(ctx, time.Second)
	defer stop()
	stopped, err := s.RestartWithAudioTrack(report, 0, 0, 1, 2, true)
	openAudioRevision = realOpen
	close(release)
	if stopped || !errors.Is(err, context.DeadlineExceeded) || !errors.Is(report.Err(), context.DeadlineExceeded) {
		t.Fatalf("stopped=%v, launch error=%v, report error=%v", stopped, err, report.Err())
	}
	waitForRun(ctx, t, s)
	if _, err := s.GetSegment("seg_00000.ts"); err != nil || s.Done() != previous || s.Opts().AudioTrackIndex != 0 {
		t.Fatalf("failed to preserve original track: %v", err)
	}
}

func TestReconstructRefusedAudioRetryKeepsSegments(t *testing.T) {
	for _, tc := range []struct{ route, change string }{
		{"explicit", "replaced"},
		{"auto", "replaced"},
		{"explicit", "removed"},
		{"last automatic attempt", "removed"},
		{"last automatic attempt", "removed at open"},
	} {
		t.Run(tc.route+"/"+tc.change, func(t *testing.T) {
			opts := startupTestOpts()
			opts.OutputDir, opts.Reconstructed, opts.StartSegmentNumber = t.TempDir(), true, 8
			opts.InputPath = filepath.Join(t.TempDir(), "movie.mkv")
			writeRecoverySegmentFile(t, filepath.Dir(opts.InputPath), "movie.mkv", "original")
			revision, err := audioSourceRevision(t.Context(), opts.InputPath)
			if err != nil || revision == "" {
				t.Fatalf("source revision: %q, %v", revision, err)
			}
			writeRecoverySegmentFile(t, opts.OutputDir, "seg_00001.ts", "verified")
			pipeline := &AutoTranscodePipeline{base: opts}
			if tc.route != "explicit" {
				pipeline = newResolvedAutoTranscodePipeline(opts, newAutoTranscodePipelineCache())
				if tc.route == "last automatic attempt" {
					pipeline.index = len(pipeline.stages) - 1
				}
			}
			remove := func() {
				if err := os.Remove(opts.InputPath); err != nil {
					t.Error(err)
				}
			}
			start := func(_ context.Context, run TranscodeOpts) (*TranscodeSession, error) {
				s := fakeStartupSession(t, run, opts.OutputDir, false, false)
				s.audioInput.Store(&sessionAudioSource{revision: revision})
				s.audioCheckpointActive.Store(true)
				s.saveAudioCheckpoint(run, nil)
				// The movie can disappear before validation, or between
				// validation and opening the retry's actual input.
				switch tc.change {
				case "removed":
					remove()
				case "removed at open":
					s.opts.FFmpegLogSink = swapAtLaunch{NewSlogFFmpegLogSink(nil, ""), "ffmpeg process restart", remove}
				case "replaced":
					writeRecoverySegmentFile(t, filepath.Dir(opts.InputPath), "movie.mkv", "replacement")
				}
				s.opts.shortAudio = &shortAudio{track: run.AudioTrackIndex}
				s.shortAudioRead = &shortAudioRead{dropped: true}
				s.waitErr = nil
				return s, nil
			}
			s, err := StartReconstructTranscode(t.Context(), pipeline, TranscodeStartup{Start: start, Timeout: time.Second})
			want := errAudioSourceChanged
			if tc.change != "replaced" {
				want = os.ErrNotExist
			}
			if s != nil || !UnsafeStartupRetry(err) || !errors.Is(err, want) {
				t.Errorf("expected refusal, got session=%v, err=%v", s != nil, err)
			}
			for _, name := range []string{"seg_00001.ts", shortAudioRecord} {
				if _, err := os.Stat(filepath.Join(opts.OutputDir, name)); err != nil {
					t.Errorf("lost %s: %v", name, err)
				}
			}
		})
	}
}
