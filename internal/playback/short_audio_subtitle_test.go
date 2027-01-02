package playback

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/embeddedsub"
	"github.com/Silo-Server/silo-server/internal/fspath"
)

func TestStagedPacketReadOutlivesFirstStart(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "movie")
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		movie := embeddedsub.NewVerifiedFile(file, "original")
		idx := &embeddedsub.Index{}
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		resume := make(chan struct{})
		first := make(chan error, 1)
		go func() {
			_, err := shareStagedSubtitlePackets(ctx, file.Name(), idx, 1, movie, func(context.Context) ([]embeddedsub.Packet, error) {
				<-resume // Another consumer still occupies the packet window.
				_, err := file.Stat()
				return []embeddedsub.Packet{{Data: []byte("cue")}}, err
			})
			movie.Release()
			first <- err
		}()
		synctest.Wait()
		// A different revision must attempt its own read (here the index
		// has no tracks), even while the original is still in flight.
		other := embeddedsub.NewVerifiedPath(file.Name(), "replacement")
		if _, err := readStagedSubtitlePackets(ctx, file.Name(), idx, 1, other); !errors.Is(err, embeddedsub.ErrTrackNotFound) {
			t.Errorf("replacement joined the original read: %v", err)
		}
		survivor := make(chan error, 1)
		go func() {
			same := embeddedsub.NewVerifiedPath(file.Name(), "original")
			packets, err := shareStagedSubtitlePackets(t.Context(), file.Name(), idx, 1, same, func(context.Context) ([]embeddedsub.Packet, error) {
				return nil, errors.New("second start did not join the shared read")
			})
			if err == nil && (len(packets) != 1 || string(packets[0].Data) != "cue") {
				err = errors.New("missing shared cue")
			}
			survivor <- err
		}()
		synctest.Wait()
		cancel()
		err := <-first
		close(resume)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("first start: %v", err)
		}
		if err := <-survivor; err != nil {
			t.Errorf("surviving start: %v", err)
		}
		if _, err := file.Stat(); !errors.Is(err, os.ErrClosed) {
			t.Errorf("packet read left the file open: %v", err)
		}
	})
}

func TestShortAudioRebuildSameMetadata(t *testing.T) {
	runSubtitleSourceModes(t, checkRebuiltSubtitleStyle)
}

func checkRebuiltSubtitleStyle(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	bin, _ := realFFmpeg(t)
	opts := burnInTestOpts(t, bin, relayedTestSource(t, bin))
	opts.TotalDuration, opts.SegmentDuration = 12, 2
	stat := currentAudioRevision
	oldRev, err := stat(ctx, opts.InputPath)
	if err != nil {
		t.Fatal(err)
	}
	// Populate the ordinary path cache before reconstruction can identify
	// the movie. Only the ASS header changes, leaving cue offsets intact.
	currentAudioRevision = func(context.Context, string) (string, error) { return "", context.DeadlineExceeded }
	first, err := StartTranscode(ctx, opts)
	currentAudioRevision = stat
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.CloseProcess() }()
	original := burnedFrameHash(ctx, t, first)
	checkStagedLine(t, first, "DejaVu Sans,28,")
	controlPath := replaceSubtitleStyle(t, opts.InputPath)
	newRev, err := stat(ctx, opts.InputPath)
	if err != nil || oldRev == newRev {
		t.Fatalf("expected a new revision: %v", err)
	}
	if err := first.Restart(ctx, 0, 0); !errors.Is(err, errAudioSourceUnavailable) {
		t.Fatalf("expected unverified restart to fail: %v", err)
	}
	if err := first.CloseProcess(); err != nil {
		t.Fatal(err)
	}

	fresh := opts
	fresh.OutputDir, fresh.InputPath = t.TempDir(), controlPath
	control, err := StartTranscode(ctx, fresh)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = control.Close() }()
	want := burnedFrameHash(ctx, t, control)
	checkStagedLine(t, control, "DejaVu Sans,52,")
	if original == want {
		t.Fatal("replacement style did not change the burned frames")
	}

	opts.Reconstructed = true
	next, err := StartReconstructTranscode(ctx, &AutoTranscodePipeline{base: opts}, TranscodeStartup{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = next.Close() }()
	got := burnedFrameHash(ctx, t, next)
	if next.audioSource().revision != newRev {
		t.Fatal("reconstruction did not verify the new revision")
	}
	if err := next.Restart(ctx, 0, 0); err != nil {
		t.Fatal(err)
	}
	seek := burnedFrameHash(ctx, t, next)
	if got != want || seek != want {
		t.Errorf("burned frames after reconstruction %x, seek %x, original %x, replacement %x", got[:4], seek[:4], original[:4], want[:4])
	}
	checkStagedLine(t, next, "DejaVu Sans,52,")
}

// replaceSubtitleStyle returns an uncached copy of the replacement for
// comparison against the movie rebuilt at the original path.
func replaceSubtitleStyle(t *testing.T, path string) string {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	newer := bytes.Replace(data, []byte("DejaVu Sans,28,"), []byte("DejaVu Sans,52,"), 1)
	if bytes.Equal(newer, data) {
		t.Fatal("missing ASS style")
	}
	control := filepath.Join(t.TempDir(), "control.mkv")
	if err := os.WriteFile(control, newer, 0o600); err != nil {
		t.Fatal(err)
	}
	other := path + ".new"
	if err := os.WriteFile(other, newer, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(other, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(other, path); err != nil {
		t.Fatal(err)
	}
	return control
}

func TestShortAudioStagingClosesSource(t *testing.T) {
	if !audioSourceFD() {
		t.Skip("requires Linux procfs")
	}
	ffmpeg, _ := realFFmpeg(t)
	source := relayedTestSource(t, ffmpeg)
	revision, err := audioSourceRevision(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	open := openAudioRevision
	defer func() { openAudioRevision = open }()
	opened := make(chan *os.File, 1)
	openAudioRevision = func(path, expected string) (*os.File, error) {
		file, err := open(path, expected)
		opened <- file
		return file, err
	}
	for _, refused := range []bool{false, true} {
		opts := burnInTestOpts(t, ffmpeg, source)
		if refused {
			opts.SubtitleCodec = "subrip"
			if err := os.Symlink("unexpected", filepath.Join(opts.OutputDir, subtitleFilterAliasName)); err != nil {
				t.Fatal(err)
			}
		}
		input := sessionAudioSource{revision: revision}
		budget := shortAudioProbeTimeout
		err := prepareLaunchSubtitles(t.Context(), &opts, &input, false, false, &budget)
		if (err != nil) != refused {
			t.Fatalf("refused=%v, staging error: %v", refused, err)
		}
		select {
		case file := <-opened:
			if _, err := file.Stat(); !errors.Is(err, os.ErrClosed) {
				t.Fatalf("refused=%v, staging left the source open: %v", refused, err)
			}
		default:
			t.Fatal("staging never opened the movie")
		}
	}
}

func TestShortAudioStagingKeepsVerifiedMovie(t *testing.T) {
	if !audioSourceFD() {
		t.Skip("requires Linux procfs")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	ffmpeg, probe := realFFmpeg(t)
	dir, font := swappedSubtitleFixture(t, ffmpeg)
	opts := burnInTestOpts(t, ffmpeg, filepath.Join(dir, "movie.mkv"))
	opts.TotalDuration, opts.SegmentDuration = 12, 2
	control, err := StartTranscode(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = control.Close() }()
	want := burnedFrameHash(ctx, t, control)

	// The index has been read when the font probe starts. Restore the
	// original directory before the launch verifies the movie again.
	bin := t.TempDir()
	opts.OutputDir, opts.FFmpegPath = t.TempDir(), filepath.Join(bin, "ffmpeg")
	if err := os.Symlink(ffmpeg, opts.FFmpegPath); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MOVIE_DIR", dir)
	t.Setenv("REAL_PROBE", probe)
	script := `#!/bin/sh
set -e
case "$*" in
  *stream_tags=filename,mimetype*)
    if test -d "$MOVIE_DIR.other"; then
      mv "$MOVIE_DIR" "$MOVIE_DIR.original"
      mv "$MOVIE_DIR.other" "$MOVIE_DIR"
    fi ;;
esac
exec "$REAL_PROBE" "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "ffprobe"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	opts.FFmpegLogSink = swapAtLaunch{NewSlogFFmpegLogSink(nil, ""), "ffmpeg process starting", func() {
		restoreMovie(t, dir)
	}}
	s, err := StartTranscode(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	for _, phase := range []string{"start", "restart"} {
		if phase == "restart" {
			if err := s.Restart(ctx, 0, 0); err != nil {
				t.Fatal(err)
			}
		}
		if got := burnedFrameHash(ctx, t, s); got != want {
			t.Errorf("%s burned %x, want %x", phase, got, want)
		}
		staged := s.Opts()
		data, err := os.ReadFile(staged.subtitleFilterInputPath)
		if err != nil || !bytes.Contains(data, []byte("Second line")) {
			t.Errorf("%s lost original cue: %v", phase, err)
		}
		data, err = os.ReadFile(filepath.Join(staged.subtitleFilterFontsDir, "font-3.ttf"))
		if err != nil || !bytes.Equal(data, font) {
			t.Errorf("%s lost original font: %v", phase, err)
		}
	}
}

// Keep size, packet offsets and mtime identical. Neither a cached index
// nor a stat before and after staging can distinguish these two reads.
func swappedSubtitleFixture(t *testing.T, ffmpeg string) (string, []byte) {
	t.Helper()
	original := relayedTestSource(t, ffmpeg)
	font, err := os.ReadFile(testFontFile(t))
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(original)
	if err != nil {
		t.Fatal(err)
	}
	offset := bytes.Index(data, font)
	if offset < 0 || !bytes.Contains(data, []byte("Second line")) {
		t.Fatal("missing fixture font or cue")
	}
	data[offset+len(font)-1] ^= 1
	data = bytes.Replace(data, []byte("Second line"), []byte("Swapped cue"), 1)
	dir := filepath.Join(t.TempDir(), "movie")
	for _, name := range []string{dir, dir + ".other"} {
		if err := os.Mkdir(name, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Rename(original, filepath.Join(dir, "movie.mkv")); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir+".other", "movie.mkv")
	if err := os.WriteFile(other, data, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dir, "movie.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(other, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	return dir, font
}

func TestBindFallbackSubtitle(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "movie")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	opts := TranscodeOpts{subtitleFilterInputPath: "a[b],c/movie", SubtitleTrackIndex: 2}
	graph := "[0:v]" + namedTextSubtitleFilter("subtitles_opencl", opts) + "[v]"
	cmd := &exec.Cmd{
		Args:       []string{"ffmpeg", videoFilterComplexOption, graph, "-metadata", graph},
		ExtraFiles: []*os.File{nil, file},
	}
	if err := bindFallbackSubtitle(cmd, file, opts.subtitleFilterInputPath, opts.SubtitleTrackIndex); err != nil {
		t.Fatal(err)
	}
	if cmd.Args[2] != "[0:v]subtitles_opencl=filename='/proc/self/fd/4':si=2[v]" || cmd.Args[4] != graph {
		t.Fatalf("unexpected filter or metadata: %q", cmd.Args)
	}
	if err := bindFallbackSubtitle(cmd, file, opts.subtitleFilterInputPath, opts.SubtitleTrackIndex); err == nil {
		t.Fatal("accepted a command without the expected filter input")
	}
}

func TestAudioSwitchBindsFallbackSubtitle(t *testing.T) {
	if !audioSourceFD() {
		t.Skip("requires Linux procfs")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	ffmpeg, _ := realFFmpeg(t)
	opts := burnInTestOpts(t, ffmpeg, relayedTestSource(t, ffmpeg))
	opts.TotalDuration, opts.SegmentDuration = 12, 2
	opts.SubtitleCodec = "subrip" // Mismatch the ASS index to exercise libass's media fallback.
	dir := filepath.Join(t.TempDir(), "movie")
	// Identical video, two identical audio tracks and a different cue in
	// segment 1. The switch changes only which audio stream is selected.
	for _, movie := range []struct{ dir, cues string }{
		{dir, opts.InputPath}, {dir + ".other", replacementSubtitleMovie(ctx, t, opts)},
	} {
		if err := os.Mkdir(movie.dir, 0o700); err != nil {
			t.Fatal(err)
		}
		out, err := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-i", opts.InputPath, "-i", movie.cues,
			"-map", "0:v", "-map", "0:a", "-map", "0:a", "-map", "1:s", "-map", "0:t",
			"-c", "copy", filepath.Join(movie.dir, "movie.mkv")).CombinedOutput()
		if err != nil {
			t.Fatalf("mux two tracks: %v: %s", err, out)
		}
	}
	opts.InputPath = filepath.Join(dir, "movie.mkv")
	other := opts
	other.InputPath, other.OutputDir = filepath.Join(dir+".other", "movie.mkv"), t.TempDir()
	control, err := StartTranscode(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = control.Close() }()
	replacement := burnedFrameHash(ctx, t, control)

	swapped := false
	opts.FFmpegLogSink = swapAtLaunch{NewSlogFFmpegLogSink(nil, ""), "ffmpeg process restart", func() {
		if err := os.Rename(dir, dir+".original"); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(dir+".other", dir); err != nil {
			t.Fatal(err)
		}
		swapped = true
	}}
	s, err := StartTranscode(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.CloseProcess() }()
	original := burnedFrameHash(ctx, t, s)
	if original == replacement || filepath.Base(s.Opts().subtitleFilterInputPath) != subtitleFilterAliasName {
		t.Fatal("expected distinct burned cues with a fallback filter")
	}
	if stopped, err := s.RestartWithAudioTrack(ctx, 0, 0, 1, 2, true); err != nil || !stopped || !swapped {
		t.Fatalf("switch stopped=%v swapped=%v err=%v", stopped, swapped, err)
	}
	got := burnedFrameHash(ctx, t, s)
	if got != original {
		t.Errorf("switch burned %x, original %x, replacement %x", got, original, replacement)
	}
	if err := s.CloseProcess(); err != nil {
		t.Fatal(err)
	}
	restoreMovie(t, dir)
	opts = s.Opts()
	opts.FFmpegLogSink = nil
	opts.Reconstructed, opts.StartSegmentNumber, opts.SeekSeconds = true, 3, 6
	next, err := StartReconstructTranscode(ctx, &AutoTranscodePipeline{base: opts}, TranscodeStartup{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = next.Close() }()
	if reused := burnedFrameHash(ctx, t, next); reused != original {
		t.Errorf("checkpoint supplied %x, original %x, replacement %x", reused, original, replacement)
	}
}

func burnedFrameHash(ctx context.Context, t *testing.T, s *TranscodeSession) [sha256.Size]byte {
	t.Helper()
	waitForRun(ctx, t, s)
	if err := s.WaitError(); err != nil {
		t.Fatal(err)
	}
	// The rebuilt run starts at segment 3. No callback can regenerate
	// segment 1 here, so it must have passed the checkpoint check.
	segment, err := fetchSegment(ctx, s, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, s.Opts().FFmpegPath, "-v", "error", "-i", "pipe:0",
		"-map", "0:v:0", "-pix_fmt", "yuv420p", "-f", "rawvideo", "pipe:1")
	cmd.Stdin = bytes.NewReader(segment)
	frames, err := cmd.Output()
	if err != nil || len(frames) == 0 {
		t.Fatalf("decode segment 1: %v", err)
	}
	return sha256.Sum256(frames)
}

func TestShortAudioInheritedSubtitleLaunch(t *testing.T) {
	if !audioSourceFD() {
		t.Skip("requires Linux procfs")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ffmpeg, _ := realFFmpeg(t)
	opts := burnInTestOpts(t, ffmpeg, relayedTestSource(t, ffmpeg))
	opts.TotalDuration, opts.SegmentDuration = 12, 2
	opts.Reconstructed, opts.StartSegmentNumber, opts.SeekSeconds = true, 1, 2
	writeRecoverySegmentFile(t, opts.OutputDir, "seg_00000.ts", "earlier")
	replacement := replacementSubtitleMovie(ctx, t, opts)
	swapped := false
	opts.FFmpegLogSink = swapAtLaunch{NewSlogFFmpegLogSink(nil, ""), "ffmpeg process starting", func() {
		if err := os.Rename(replacement, opts.InputPath); err != nil {
			t.Fatal(err)
		}
		swapped = true
	}}
	stat := currentAudioRevision
	first := true
	currentAudioRevision = func(ctx context.Context, path string) (string, error) {
		if first {
			first = false
			return "", context.DeadlineExceeded
		}
		return stat(ctx, path)
	}
	s, err := StartTranscode(ctx, opts)
	currentAudioRevision = stat
	if s != nil {
		defer func() { _ = s.CloseProcess() }()
		checkStagedLine(t, s, "Replacement line")
	}
	if !swapped || !errors.Is(err, errAudioSourceChanged) {
		t.Fatalf("expected source change after staging, swapped=%v, err=%v", swapped, err)
	}
	if data, err := os.ReadFile(filepath.Join(opts.OutputDir, "seg_00000.ts")); err != nil || string(data) != "earlier" {
		t.Fatalf("refusal lost earlier segment: %v", err)
	}
	opts.FFmpegLogSink = nil
	next, err := StartTranscode(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = next.Close() }()
	waitForRun(ctx, t, next)
	checkStagedLine(t, next, "Replacement line")
	if _, err := next.GetSegment("seg_00001.ts"); err != nil {
		t.Fatal(err)
	}
	// An earlier burn-in has no WebVTT spans to trigger regeneration.
	// Go through the same cache lookup and seek as a backward request.
	video, err := fetchSegment(ctx, next, 0, next.RestartSegmentSince)
	if err != nil || len(video) <= len("earlier") {
		t.Fatalf("backward recovery returned %d bytes of inherited video: %v", len(video), err)
	}
	waitForRun(ctx, t, next)
	if err := next.CloseProcess(); err != nil {
		t.Fatal(err)
	}
	rebuilt, err := StartReconstructTranscode(ctx, &AutoTranscodePipeline{base: opts}, TranscodeStartup{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rebuilt.Close() }()
	waitForRun(ctx, t, rebuilt)
	reused, err := fetchSegment(ctx, rebuilt, 0, nil)
	if err != nil || !bytes.Equal(video, reused) {
		t.Fatalf("lost the verified burn-in on another rebuild: %v", err)
	}
}

func TestShortAudioSubtitleSpans(t *testing.T) {
	if !audioSourceFD() {
		t.Skip("requires Linux procfs")
	}
	for _, test := range []struct {
		name, source string
		rebuild      bool
	}{
		{"seek", "timeout", false},
		{"rebuild", "timeout", true},
		{"busy rebuild", "busy", true},
		{"verified seek", "same", false},
		{"verified rebuild", "same", true},
		{"changed rebuild", "changed", true},
		{"legacy rebuild", "legacy", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			checkSubtitleSpanSource(t, test.source, test.rebuild)
		})
	}
}

func checkSubtitleSpanSource(t *testing.T, source string, rebuild bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ffmpeg, probe := realFFmpeg(t)
	opts := burnInTestOpts(t, ffmpeg, relayedTestSource(t, ffmpeg))
	opts.TotalDuration, opts.SegmentDuration = 12, 2
	opts.SubtitleBurnIn, opts.SubtitleRendition = false, true
	dir := filepath.Dir(opts.InputPath)
	oldLine, newLine := "Second line", "Replacement line"
	var release func()
	switch source {
	case "timeout":
		stat := currentAudioRevision
		release = func() { currentAudioRevision = stat }
		currentAudioRevision = func(context.Context, string) (string, error) { return "", context.DeadlineExceeded }
	case "busy":
		// The path has the same revision on both starts, but the first
		// encoder opened a different movie between the two checks.
		if err := os.Mkdir(dir+".other", 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(replacementSubtitleMovie(ctx, t, opts), filepath.Join(dir+".other", filepath.Base(opts.InputPath))); err != nil {
			t.Fatal(err)
		}
		opts.FFmpegPath = unboundEncoder(t, ffmpeg, probe, dir, true)
		oldLine, newLine = newLine, oldLine
		release = occupyAudioOpens(t)
	}
	s, err := StartTranscode(ctx, opts)
	if release != nil {
		release()
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.CloseProcess() }()
	waitForRun(ctx, t, s)
	checkRenditionLine(ctx, t, s, oldLine)
	// Hold the original inode so its number cannot be recycled on a seek.
	segment := filepath.Join(opts.OutputDir, "seg_00001.ts")
	original, err := os.Open(segment)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = original.Close() }()
	before, err := original.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if source == "busy" {
		restoreMovie(t, dir)
	} else if source != "same" {
		if err := os.Rename(replacementSubtitleMovie(ctx, t, opts), opts.InputPath); err != nil {
			t.Fatal(err)
		}
	}
	if rebuild {
		if err := s.CloseProcess(); err != nil {
			t.Fatal(err)
		}
		if source == "legacy" {
			var record subtitleSpanRecord
			data, err := s.readOutputFile(subtitleSpanRecordName)
			if err != nil || json.Unmarshal(data, &record) != nil || record.SourceRevision == "" {
				t.Fatalf("missing original span revision: %v", err)
			}
			record.SourceRevision = ""
			data, err = json.Marshal(record)
			if err != nil {
				t.Fatal(err)
			}
			if err := writeFileAtomic(opts.OutputDir, subtitleSpanRecordName, data); err != nil {
				t.Fatal(err)
			}
		}
		opts.Reconstructed, opts.StartSegmentNumber, opts.SeekSeconds = true, 3, 6
	}
	retry := func() (*TranscodeSession, error) {
		if rebuild {
			return StartReconstructTranscode(ctx, &AutoTranscodePipeline{base: opts}, TranscodeStartup{})
		}
		err := s.Restart(ctx, 6, 3)
		return s, err
	}
	if source != "same" {
		saved, err := s.readOutputFile(subtitleSpanRecordName)
		if err != nil {
			t.Fatal(err)
		}
		release := occupyAudioOpens(t)
		refused, err := retry()
		release()
		if refused != nil && refused != s {
			_ = refused.CloseProcess()
		}
		if !errors.Is(err, fspath.ErrOpensBusy) {
			t.Fatalf("expected a refused launch, got %v", err)
		}
		if rebuild {
			if data, err := s.readOutputFile(subtitleSpanRecordName); err != nil || !bytes.Equal(data, saved) {
				t.Fatalf("refusal changed the earlier subtitle record: %v", err)
			}
			if data, err := s.readOutputFile(s.Opts().subtitleCueFile); err != nil || !bytes.Contains(data, []byte(oldLine)) {
				t.Fatalf("refusal lost the earlier cue: %v", err)
			}
		} else {
			checkRenditionLine(ctx, t, s, oldLine)
		}
		if info, err := os.Stat(segment); err != nil || !os.SameFile(before, info) {
			t.Fatalf("refusal lost earlier video: %v", err)
		}
	}
	next, err := retry()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = next.Close() }()
	waitForRun(ctx, t, next)
	if _, err := next.GetSegment("seg_00003.ts"); err != nil {
		t.Fatal(err)
	}
	if source != "same" {
		checkRenditionLine(ctx, t, next, "")
	} else {
		newLine = oldLine
	}
	if _, err := fetchSegment(ctx, next, 1, next.RestartSegmentSince); err != nil {
		t.Fatal(err)
	}
	waitForRun(ctx, t, next)
	if info, err := os.Stat(segment); err != nil || os.SameFile(before, info) != (source == "same") {
		t.Errorf("unexpected reuse of video on backward recovery for %s: %v", source, err)
	}
	checkRenditionLine(ctx, t, next, newLine)
}

func TestShortAudioSubtitleReadAcrossRebind(t *testing.T) {
	if !audioSourceFD() {
		t.Skip("requires Linux procfs")
	}
	t.Run("seek", func(t *testing.T) { checkSubtitleReadAcrossRebind(t, false) })
	t.Run("rebuild", func(t *testing.T) { checkSubtitleReadAcrossRebind(t, true) })
}

func checkSubtitleReadAcrossRebind(t *testing.T, rebuild bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	ffmpeg, probe := realFFmpeg(t)
	opts := burnInTestOpts(t, ffmpeg, relayedTestSource(t, ffmpeg))
	opts.TotalDuration, opts.SegmentDuration = 12, 2
	opts.SubtitleBurnIn, opts.SubtitleRendition = false, true
	replacement := replacementSubtitleMovie(ctx, t, opts)

	// Pause the first origin observation after the request has read the
	// cue file but before it can place those cues on the video timeline.
	bin := t.TempDir()
	opts.FFmpegPath = filepath.Join(bin, "ffmpeg")
	if err := os.Symlink(ffmpeg, opts.FFmpegPath); err != nil {
		t.Fatal(err)
	}
	started := filepath.Join(bin, "observing")
	t.Setenv("OBSERVING", started)
	t.Setenv("REAL_PROBE", probe)
	script := `#!/bin/sh
set -e
touch "$OBSERVING"
while test -f "$OBSERVING"; do sleep 0.01; done
exec "$REAL_PROBE" "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "ffprobe"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	stat := currentAudioRevision
	currentAudioRevision = func(context.Context, string) (string, error) { return "", context.DeadlineExceeded }
	s, err := StartTranscode(ctx, opts)
	currentAudioRevision = stat
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	waitForRun(ctx, t, s)
	doc := make(chan []byte, 1)
	go func() {
		data, _ := s.SubtitleSegmentVTT(ctx, 1)
		doc <- data
	}()
	for {
		if _, err := os.Stat(started); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("no origin observation")
		case data := <-doc:
			t.Fatalf("request finished before the origin observation: %q", data)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := os.Rename(replacement, opts.InputPath); err != nil {
		t.Fatal(err)
	}
	var record []byte
	if rebuild {
		if err := s.CloseProcess(); err != nil {
			t.Fatal(err)
		}
		opts.Reconstructed, opts.StartSegmentNumber, opts.SeekSeconds = true, 3, 6
		// The replacement probes the movie normally. Only the old
		// generation's timestamp read stays paused.
		opts.FFmpegPath = ffmpeg
		next, err := StartReconstructTranscode(ctx, &AutoTranscodePipeline{base: opts}, TranscodeStartup{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = next.Close() }()
		record, err = next.readOutputFile(subtitleSpanRecordName)
		if err != nil {
			t.Fatal(err)
		}
	} else if err := s.Restart(ctx, 6, 3); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(started); err != nil {
		t.Fatal(err)
	}
	select {
	case data := <-doc:
		if !bytes.HasPrefix(data, []byte("WEBVTT")) || bytes.Contains(data, []byte("-->")) {
			t.Errorf("expected an empty document after a rebind, got %q", data)
		}
	case <-ctx.Done():
		t.Fatal("subtitle request did not finish")
	}
	if rebuild {
		if data, err := s.readOutputFile(subtitleSpanRecordName); err != nil || !bytes.Equal(data, record) {
			t.Errorf("late origin read overwrote the new session's subtitle record: %v", err)
		}
	}
}

func checkRenditionLine(ctx context.Context, t *testing.T, s *TranscodeSession, want string) {
	t.Helper()
	doc, err := s.SubtitleSegmentVTT(ctx, 1)
	if err != nil || !bytes.HasPrefix(doc, []byte("WEBVTT")) || !bytes.Contains(doc, []byte(want)) ||
		want == "" && bytes.Contains(doc, []byte("-->")) {
		t.Fatalf("expected cue %q in segment 1, got %q, err=%v", want, doc, err)
	}
}
