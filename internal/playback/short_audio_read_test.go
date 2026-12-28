package playback

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// FFmpeg takes a failed read of the short track for its end, and a file that is
// cut off there need not even make it log anything. The player must get all the
// sound, whether it asks while FFmpeg runs or later.
func TestFailedReadDoesNotSilenceShortAudio(t *testing.T) {
	ffmpeg, ffprobe := realFFmpeg(t)
	tests := []struct {
		name, file string
		serve      func([]byte) http.HandlerFunc
	}{
		{"MKV, connection lost", "source.mkv", func(data []byte) http.HandlerFunc { return serveLost(data, 25) }},
		{"MKV, cut off", "source.mkv", serveCutOff},
		{"MP4, cut off", "source.mp4", serveCutOff},
		{"MPEG-TS, cut off", "source.ts", serveCutOff},
		{"MKV, stalled in the sound", "source.mkv", func(data []byte) http.HandlerFunc { return serveStalled(data, 25) }},
		// All sound was read, but the silence starts only at the end of the file.
		{"MKV, stalled after the sound", "source.mkv", func(data []byte) http.HandlerFunc { return serveStalled(data, 75) }},
	}
	for _, tc := range tests {
		for _, pace := range []string{"", slowEncode} {
			t.Run(fmt.Sprintf("%s, slow encode %v", tc.name, pace != ""), func(t *testing.T) {
				t.Parallel()
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
				defer cancel()
				opts := failingShortAudio(ctx, t, ffmpeg, ffprobe, tc.file, pace, tc.serve)
				session, err := StartTranscode(ctx, opts)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = session.Close() })
				if pace == "" {
					select {
					case <-session.Done():
					case <-ctx.Done():
						t.Fatal("transcode did not finish")
					}
				}
				checkTone(ctx, t, ffmpeg, playSegments(ctx, t, session, 0, 15), 15)
			})
		}
	}
}

// A second read that fails at once must not keep the file from playing: without
// it, the file plays as it is.
func TestFailedReadDoesNotPreventStartup(t *testing.T) {
	ffmpeg, ffprobe := realFFmpeg(t)
	tests := []struct {
		name  string
		serve func([]byte) http.HandlerFunc
	}{
		{"refused", func([]byte) http.HandlerFunc { return serveBusy }},
		{"connection lost", func(data []byte) http.HandlerFunc { return serveLost(data, 4) }},
		{"no answer", func([]byte) http.HandlerFunc {
			return func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			opts := failingShortAudio(ctx, t, ffmpeg, ffprobe, "source.mkv", "", tc.serve)
			opts.FastStart = true
			session, err := StartReadyTranscode(ctx, NewAutoTranscodePipeline(ctx, opts), TranscodeStartup{})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = session.Close() })
			checkTone(ctx, t, ffmpeg, playSegments(ctx, t, session, 0, 15), 15)
		})
	}
}

// The read can also begin to fail later, on a seek. The player's first request
// after it must get its segment, also when it fetches several at once.
func TestFailedReadDoesNotPreventSeek(t *testing.T) {
	ffmpeg, ffprobe := realFFmpeg(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	var busy atomic.Bool
	opts := failingShortAudio(ctx, t, ffmpeg, ffprobe, "source.mkv", "", func(data []byte) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if busy.Load() {
				serveBusy(w, r)
				return
			}
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
		}
	})
	opts.SeekSeconds, opts.StartSegmentNumber = 8, 4
	session, err := StartTranscode(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	checkTone(ctx, t, ffmpeg, playSegments(ctx, t, session, 4, 15), 7)
	busy.Store(true)
	// The servers restart a session for one request at a time.
	var lifecycle sync.Mutex
	restart := func(ctx context.Context, segNum int, seenGeneration time.Time) (SegmentRecoveryTarget, bool, error) {
		lifecycle.Lock()
		defer lifecycle.Unlock()
		return session.RestartSegmentSince(ctx, segNum, seenGeneration)
	}
	var fetches sync.WaitGroup
	for number := 1; number < 4; number++ {
		fetches.Go(func() {
			if _, err := fetchSegment(ctx, session, number, restart); err != nil {
				t.Errorf("segment %d: %v", number, err)
			}
		})
	}
	fetches.Wait()
	checkTone(ctx, t, ffmpeg, playSegments(ctx, t, session, 1, 15), 13)
}

// A seek stops the run before it is known to have failed. What it wrote stays
// for a seek back, but not the silence.
func TestSeekKeepsNoSilenceOfAFailedRead(t *testing.T) {
	ffmpeg, ffprobe := realFFmpeg(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	session, err := StartTranscode(ctx, failingShortAudio(ctx, t, ffmpeg, ffprobe, "source.mkv", slowEncode, serveCutOff))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	dir := session.Opts().OutputDir
	legacy := NewTranscodeSessionForTest(dir)
	for {
		// A server restarted on an older version has no checkpoint reader.
		if _, err := legacy.GetSegment("seg_00003.ts"); !errors.Is(err, ErrSegmentNotFound) {
			t.Fatalf("legacy reader could see unchecked silence: %v", err)
		}
		if paths, _ := filepath.Glob(filepath.Join(dir, ".short-audio-*", "seg_00003.ts")); len(paths) != 0 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("no silent segment")
		case <-time.After(outputPollInterval):
		}
	}
	if err := session.Restart(ctx, 20, 10); err != nil {
		t.Fatal(err)
	}
	for number := 3; number < 10; number++ {
		segment, err := session.OpenSegment(fmt.Sprintf("seg_%05d.ts", number))
		if err == nil {
			_ = segment.Close()
		}
		if !errors.Is(err, ErrSegmentNotFound) {
			t.Errorf("segment %d is served after the seek: %v", number, err)
		}
	}
}

// A restart takes the session's options, then stops the old run. If that run is
// dropped in between, the restart must not go back to the read that failed.
func TestRestartKeepsTheDropOfTheRunItReplaces(t *testing.T) {
	ffmpeg, ffprobe := realFFmpeg(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	fail := make(chan struct{})
	var requests atomic.Int32
	opts := failingShortAudio(ctx, t, ffmpeg, ffprobe, "source.mkv", "", func(data []byte) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			_, _ = w.Write(data[:len(data)/4])
			w.(http.Flusher).Flush()
			select {
			case <-fail:
			case <-r.Context().Done():
			}
			panic(http.ErrAbortHandler)
		}
	})
	session, err := StartTranscode(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	if segment, err := session.WaitForOpenSegmentContext(ctx, "seg_00000.ts", time.Minute); err != nil {
		t.Fatal(err)
	} else {
		_ = segment.Close()
	}

	// The restart stops the run once it has the options, and then waits for it.
	// Here the run goes on until its read fails, and the restart waits for that.
	oldRun, stopping, ended := session.Done(), make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(ended) })
	t.Cleanup(release)
	session.mu.Lock()
	stop := session.cancel
	session.cancel, session.done = sync.OnceFunc(func() { close(stopping) }), ended
	session.mu.Unlock()
	t.Cleanup(stop)
	restarted := make(chan error, 1)
	go func() { restarted <- session.Restart(ctx, 0, 0) }()
	select {
	case <-stopping:
	case <-ctx.Done():
		t.Fatal("the restart did not stop the run")
	}
	close(fail)
	select {
	case <-oldRun:
	case <-ctx.Done():
		t.Fatal("the failed read did not end the run")
	}
	before := requests.Load()
	release()
	if err := <-restarted; err != nil {
		t.Fatal(err)
	}
	checkRunSound(ctx, t, session, 0, 30, 15, 15)
	if again := requests.Load() - before; again != 0 {
		t.Errorf("the restart went back to the failed read: %d requests", again)
	}
}

// switchedShortAudio starts a healthy run at the given segment and waits for its
// end. After that every second read is refused, once refuse is closed if set.
func switchedShortAudio(ctx context.Context, t *testing.T, startSegment int, refuse <-chan struct{}) *TranscodeSession {
	t.Helper()
	ffmpeg, ffprobe := realFFmpeg(t)
	var busy atomic.Bool
	opts := failingShortAudio(ctx, t, ffmpeg, ffprobe, "source.mkv", "", func(data []byte) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if busy.Load() {
				if refuse != nil {
					select {
					case <-refuse:
					case <-ctx.Done():
						return
					case <-r.Context().Done():
						return
					}
				}
				serveBusy(w, r)
				return
			}
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
		}
	})
	opts.SeekSeconds, opts.StartSegmentNumber = float64(2*startSegment), startSegment
	session, err := StartTranscode(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	waitForRun(ctx, t, session)
	busy.Store(true)
	return session
}

func waitForRun(ctx context.Context, t *testing.T, session *TranscodeSession) {
	t.Helper()
	select {
	case <-session.Done():
	case <-ctx.Done():
		t.Fatal("transcode did not finish")
	}
}

// A lost session can leave both verified and unverified files behind.
// Encode a generated film first so the monitor can establish real coverage
// and the rebuilt session can probe the same track after a failed launch.
func TestShortAudioReconstructKeepsVerifiedSegments(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	original := switchedShortAudio(ctx, t, 0, nil)
	opts := original.Opts()
	if err := original.CloseProcess(); err != nil {
		t.Fatal(err)
	}
	dir := opts.OutputDir
	opts.Reconstructed, opts.StartSegmentNumber, opts.SeekSeconds = true, 8, 16
	// Keep the probe beside the executable so both launches qualify for
	// padding. The first cannot start, the second writes nothing yet.
	if err := os.Remove(opts.FFmpegPath); err != nil {
		t.Fatal(err)
	}
	if s, err := StartTranscode(ctx, opts); err == nil {
		_ = s.CloseProcess()
		t.Fatal("started a missing executable")
	}
	for _, name := range []string{"stream.m3u8", "seg_00001.ts", "seg_00008.ts"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("failed launch lost %s: %v", name, err)
		}
	}
	// An unverified replacement at a formerly verified number must not
	// inherit the old file's coverage, even before the resume point.
	writeRecoverySegmentFile(t, dir, "new", "unknown")
	if err := os.Rename(filepath.Join(dir, "new"), filepath.Join(dir, "seg_00002.ts")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(opts.FFmpegPath, []byte("#!/bin/sh\nexec sleep 30\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := StartReconstructTranscode(ctx, &AutoTranscodePipeline{base: opts}, TranscodeStartup{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if earlier, err := s.OpenSegment("seg_00001.ts"); err != nil {
		t.Errorf("verified earlier segment: %v", err)
	} else {
		_ = earlier.Close()
	}
	if unknown, err := s.OpenSegment("seg_00002.ts"); !errors.Is(err, ErrSegmentNotFound) {
		if unknown != nil {
			_ = unknown.Close()
		}
		t.Fatalf("unverified segment: %v", err)
	}
	// A later rebuild may fail to probe the track at all. It still must
	// not mistake the untouched file for output the last run verified.
	if err := s.CloseProcess(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(filepath.Dir(opts.FFmpegPath), "ffprobe")); err != nil {
		t.Fatal(err)
	}
	plain, err := StartTranscode(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = plain.CloseProcess() }()
	if _, err := plain.GetSegment("seg_00002.ts"); !errors.Is(err, ErrSegmentNotFound) {
		t.Fatalf("unverified segment after probe failure: %v", err)
	}
}

func shortAudioMovie(ctx context.Context, t *testing.T) TranscodeOpts {
	t.Helper()
	ffmpeg, _ := realFFmpeg(t)
	dir := filepath.Join(t.TempDir(), "media")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(dir, "movie.mkv")
	makeSoundSource(ctx, t, ffmpeg, source, []soundSpan{{0, 2}})
	return TranscodeOpts{
		InputPath: source, OutputDir: t.TempDir(), FFmpegPath: ffmpeg, HWAccel: HWAccelNone, SourceVideoCodec: "mpeg2video",
		TargetCodecVideo: "h264", TargetCodecAudio: audioCodecAACV3, AudioTrackIndex: 1, TotalDuration: 30, SegmentDuration: 2,
	}
}

func TestShortAudioReconstructWaitsForNewPlaylist(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	opts := shortAudioMovie(ctx, t)
	opts.TotalDuration, opts.StartSegmentNumber, opts.SeekSeconds = 0, 8, 16
	original, err := StartTranscode(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = original.CloseProcess() }()
	waitForRun(ctx, t, original)
	old, err := original.GetManifest()
	if err != nil || !fillsShortAudio(original.Opts()) || !bytes.Contains(old, []byte("#EXT-X-MEDIA-SEQUENCE:8")) || !bytes.Contains(old, []byte("#EXT-X-ENDLIST")) {
		t.Fatalf("expected a completed padded playlist at segment 8, got %s, %v", old, err)
	}

	// Keep the encoder from publishing its first playlist until the ordinary
	// player request has had a chance to see the one left on disk.
	bin := t.TempDir()
	_, probe := realFFmpeg(t)
	if err := os.Symlink(probe, filepath.Join(bin, "ffprobe")); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nwhile [ ! -e ready ]; do sleep 0.01; done\nexec '" + opts.FFmpegPath + "' \"$@\"\n"
	opts.FFmpegPath = filepath.Join(bin, "ffmpeg")
	if err := os.WriteFile(opts.FFmpegPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	opts.Reconstructed, opts.StartSegmentNumber, opts.SeekSeconds = true, 0, 0
	s, err := StartReconstructTranscode(ctx, &AutoTranscodePipeline{base: opts}, TranscodeStartup{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	request, stop := context.WithTimeout(ctx, 100*time.Millisecond)
	defer stop()
	if playlist, err := s.BuildPlaybackManifestContext(request, "", ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("blocked encoder exposed an inherited playlist: %s, %v", playlist, err)
	}
	if progress := s.SegmentProgress(time.Now()); progress.HasManifest || progress.ProducedHead != -1 {
		t.Errorf("inherited playlist counted as current output through segment %d", progress.ProducedHead)
	}
	if _, _, err := s.SegmentStartTime(8); !errors.Is(err, ErrManifestNotReady) {
		t.Errorf("inherited timeline used for the new seek origin: %v", err)
	}
	writeRecoverySegmentFile(t, opts.OutputDir, "ready", "")
	playlist, err := s.BuildPlaybackManifestContext(ctx, "", "")
	if err != nil || !bytes.Contains(playlist, []byte("seg_00000.ts")) {
		t.Fatalf("new playlist missing its first segment: %s, %v", playlist, err)
	}
}

type swapAtLaunch struct {
	FFmpegLogSink
	event string
	swap  func()
}

func (s swapAtLaunch) WriteEvent(_ context.Context, _ string, _ FFmpegLogAttrs, message string) {
	if message == s.event {
		s.swap()
	}
}

func TestShortAudioProbeUsesEncoderSource(t *testing.T) {
	for _, when := range []string{"during probe", "after probe"} {
		t.Run(when, func(t *testing.T) {
			if when == "during probe" && !audioSourceFD() {
				t.Skip("requires inherited descriptors through procfs")
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			opts := shortAudioMovie(ctx, t)
			dir := filepath.Dir(opts.InputPath)
			if err := os.Mkdir(dir+".replacement", 0o700); err != nil {
				t.Fatal(err)
			}
			makeSoundSource(ctx, t, opts.FFmpegPath, filepath.Join(dir+".replacement", "movie.mkv"), []soundSpan{{0, 30}})
			if when == "after probe" {
				opts.FFmpegLogSink = swapAtLaunch{NewSlogFFmpegLogSink(nil, ""), "ffmpeg process starting", func() {
					if err := os.Rename(dir, dir+".original"); err != nil {
						t.Fatal(err)
					}
					if err := os.Rename(dir+".replacement", dir); err != nil {
						t.Fatal(err)
					}
				}}
			} else {
				// Restore the path before the probe returns. Checking it only
				// before and after the probe would miss the full-length track.
				bin := t.TempDir()
				_, probe := realFFmpeg(t)
				t.Setenv("MEDIA_DIR", dir)
				t.Setenv("REAL_PROBE", probe)
				script := `#!/bin/sh
set -e
case "$*" in
*format=start_time*)
	mv "$MEDIA_DIR" "$MEDIA_DIR.original"
	mv "$MEDIA_DIR.replacement" "$MEDIA_DIR"
	"$REAL_PROBE" "$@"
	mv "$MEDIA_DIR" "$MEDIA_DIR.replacement"
	mv "$MEDIA_DIR.original" "$MEDIA_DIR"
	touch "$MEDIA_DIR.probed" ;;
*) exec "$REAL_PROBE" "$@" ;;
esac
`
				if err := os.WriteFile(filepath.Join(bin, "ffprobe"), []byte(script), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(opts.FFmpegPath, filepath.Join(bin, "ffmpeg")); err != nil {
					t.Fatal(err)
				}
				opts.FFmpegPath = filepath.Join(bin, "ffmpeg")
			}
			s, err := StartTranscode(ctx, opts)
			if err != nil {
				if when == "after probe" && errors.Is(err, errAudioSourceChanged) {
					return
				}
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			if when == "after probe" {
				t.Fatal("encoder accepted a different movie after probing the original")
			}
			waitForRun(ctx, t, s)
			if _, err := os.Stat(dir + ".probed"); err != nil {
				t.Fatalf("probe never swapped the movie: %v", err)
			}
			if !fillsShortAudio(s.Opts()) {
				t.Fatal("probe used the replacement movie's full-length track")
			}
			data, err := fetchSegment(ctx, s, 3, nil)
			if err != nil {
				t.Fatal(err)
			}
			checkTone(ctx, t, opts.FFmpegPath, data, 0)
		})
	}
}

func TestShortAudioCheckpointFollowsTrackSwitches(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	opts := shortAudioMovie(ctx, t)
	opts.AudioTrackIndex = 0
	revision, err := audioSourceRevision(ctx, opts.InputPath)
	if err != nil || revision == "" {
		t.Fatalf("missing fixture revision: %v", err)
	}
	s, err := StartTranscode(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	waitForRun(ctx, t, s)
	if _, err := s.readOutputFile(shortAudioRecord); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected checkpoint on full-length track: %v", err)
	}
	for _, track := range []int{1, 0, 1} {
		s.SetAudioTrackIndex(track)
		if err := s.Restart(ctx, 6, 3); err != nil {
			t.Fatal(err)
		}
		waitForRun(ctx, t, s)
		if err := s.WaitError(); err != nil || fillsShortAudio(s.Opts()) != (track == 1) {
			t.Fatalf("unexpected encoding of track %d: %v", track, err)
		}
		if track == 1 && audioSourceFD() {
			if s.shortAudioRead == nil {
				t.Fatal("switched run skipped audio verification")
			}
			source := s.shortAudioRead.source
			if source == nil {
				t.Fatal("switched run reopened the pathname")
			}
			if _, err := source.Stat(); !errors.Is(err, os.ErrClosed) {
				t.Fatalf("settled run retained the source: %v", err)
			}
		}
		data, err := s.readOutputFile(shortAudioRecord)
		var saved audioCheckpoint
		if err != nil || json.Unmarshal(data, &saved) != nil || saved.SourceRevision != revision ||
			saved.Recipe != audioRecipeKey(s.Opts()) || saved.Files["seg_00003.ts"] == "" {
			t.Fatalf("checkpoint did not follow track %d: %s, %v", track, data, err)
		}
	}
}

func TestShortAudioRestartRejectsSwappedDirectory(t *testing.T) {
	for _, when := range []string{"before validation", "restart event", "after spawn", "track switch", "without procfs"} {
		t.Run(when, func(t *testing.T) { testSwapAtRestart(t, when) })
	}
}

func testSwapAtRestart(t *testing.T, when string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	opts := shortAudioMovie(ctx, t)
	ffmpeg := opts.FFmpegPath
	dir := filepath.Dir(opts.InputPath)
	move := func(from, to string) {
		t.Helper()
		if err := os.Rename(from, to); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(dir+".replacement", 0o700); err != nil {
		t.Fatal(err)
	}
	makeSoundSource(ctx, t, ffmpeg, filepath.Join(dir+".replacement", "movie.mkv"), []soundSpan{{0, 23}})
	// Moving the parent preserves the original movie's revision.
	swap := func() {
		move(dir, dir+".original")
		move(dir+".replacement", dir)
	}
	switch when {
	case "restart event":
		opts.FFmpegLogSink = swapAtLaunch{NewSlogFFmpegLogSink(nil, ""), "ffmpeg process restart", swap}
	case "after spawn", "track switch", "without procfs":
		if when == "track switch" {
			opts.AudioTrackIndex = 0
		}
		if when == "without procfs" {
			original := audioSourceFD
			audioSourceFD = func() bool { return false }
			t.Cleanup(func() { audioSourceFD = original })
		} else if !audioSourceFD() {
			t.Skip("requires inherited descriptors through procfs")
		}
		bin := t.TempDir()
		_, probe := realFFmpeg(t)
		if err := os.Symlink(probe, filepath.Join(bin, "ffprobe")); err != nil {
			t.Fatal(err)
		}
		opts.FFmpegPath = filepath.Join(bin, "ffmpeg")
		script := "#!/bin/sh\nwhile [ -e hold ]; do sleep 0.01; done\nexec '" + ffmpeg + "' \"$@\"\n"
		if err := os.WriteFile(opts.FFmpegPath, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	original, err := StartTranscode(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = original.CloseProcess() }()
	waitForRun(ctx, t, original)
	before, err := fetchSegment(ctx, original, 3, nil)
	if err != nil || fillsShortAudio(original.Opts()) != (opts.AudioTrackIndex == 1) {
		t.Fatalf("unexpected initial audio or missing segment: %v", err)
	}
	if when == "track switch" {
		opts.AudioTrackIndex = 1
		original.SetAudioTrackIndex(1)
	} else {
		checkTone(ctx, t, ffmpeg, before, 0)
	}
	hold := when == "after spawn" || when == "track switch" || when == "without procfs"
	if when == "before validation" {
		swap()
	} else if hold {
		writeRecoverySegmentFile(t, opts.OutputDir, "hold", "")
	}
	if err := original.Restart(ctx, 6, 3); err == nil {
		if hold {
			swap()
			if err := os.Remove(filepath.Join(opts.OutputDir, "hold")); err != nil {
				t.Fatal(err)
			}
		} else {
			t.Error("started a new generation against a different movie")
		}
		waitForRun(ctx, t, original)
		current, err := fetchSegment(ctx, original, 3, nil)
		if when == "without procfs" {
			if !errors.Is(err, ErrSegmentNotFound) {
				t.Fatalf("served unbound output after the source changed: %v", err)
			}
		} else if err != nil {
			t.Fatal(err)
		} else {
			checkTone(ctx, t, ffmpeg, current, 0)
		}
	} else if hold {
		t.Fatal(err)
	}
	move(dir, dir+".replacement")
	move(dir+".original", dir)
	opts.Reconstructed, opts.StartSegmentNumber, opts.SeekSeconds = true, 8, 16
	s, err := StartReconstructTranscode(ctx, &AutoTranscodePipeline{base: opts}, TranscodeStartup{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if when == "without procfs" {
		if _, err := s.GetSegment("seg_00003.ts"); !errors.Is(err, ErrSegmentNotFound) {
			t.Fatalf("reused unbound output after restoring the original: %v", err)
		}
		return
	}
	after, err := fetchSegment(ctx, s, 3, nil)
	if err != nil {
		t.Fatal(err)
	}
	checkTone(ctx, t, ffmpeg, after, 0)
	if !hold && !bytes.Equal(before, after) {
		t.Error("rebuilt session served the replacement movie's segment 3")
	}
}

func TestPendingAudioRetryRejectsSwappedDirectory(t *testing.T) {
	for _, route := range []string{"ordinary", "Vulkan queue", "registered", "during launch", "dropped Vulkan queue", "dropped registered"} {
		t.Run(route, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			opts := shortAudioMovie(ctx, t)
			opts.FastStart = true
			if route == "Vulkan queue" || route == "dropped Vulkan queue" {
				opts.TargetCodecVideo = transcodeCodecHEVC
			}
			padded, revision := initialShortAudio(ctx, opts)
			if !fillsShortAudio(padded) || revision == "" {
				t.Fatal("expected a short track with a local revision")
			}
			first := fakeStartupSession(t, padded, opts.OutputDir, false, true)
			first.audioInput.Store(&sessionAudioSource{revision: revision})
			first.shortAudioRead = newShortAudioRead(padded, opts.OutputDir)
			if route == "dropped Vulkan queue" || route == "dropped registered" {
				first.running = false
				first.shortAudioRead.dropped = true
			} else {
				producedRun(0, 1, time.Second, 0)(t, opts.OutputDir, time.Now())
			}
			// Replace the directory before retrying a dropped read or
			// a run with ready media that has yet to verify the audio.
			dir := filepath.Dir(opts.InputPath)
			if err := os.Mkdir(dir+".new", 0o700); err != nil {
				t.Fatal(err)
			}
			makeSoundSource(ctx, t, opts.FFmpegPath, filepath.Join(dir+".new", "movie.mkv"), []soundSpan{{0, 23}})
			swap := func() {
				if err := os.Rename(dir, dir+".old"); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(dir+".new", dir); err != nil {
					t.Fatal(err)
				}
			}
			if route == "during launch" {
				opts.FFmpegLogSink = swapAtLaunch{NewSlogFFmpegLogSink(nil, ""), "ffmpeg process starting", swap}
			} else {
				swap()
			}
			deadline := time.Now().Add(4 * time.Second)
			startup := TranscodeStartup{}
			var retry *TranscodeSession
			var err error
			switch route {
			case "Vulkan queue", "dropped Vulkan queue":
				retry, err = startup.waitVulkan(ctx, first, opts, deadline)
			case "registered", "dropped registered":
				m := NewTranscodeManager()
				if !m.RegisterTranscodeSession("play", first) {
					t.Fatal("register fixture")
				}
				retry, err = m.WaitForRegisteredManifest("play", first, deadline)
				if m.GetTranscodeSession("play") != nil {
					t.Error("registered a replacement movie")
				}
			default:
				retry, err = startup.WaitForFreshManifest(ctx, first, opts, deadline)
			}
			if retry != nil {
				_ = retry.Close()
				t.Fatal("unpadded retry accepted the replacement movie")
			}
			var failure *TranscodeStartupError
			if !errors.Is(err, errAudioSourceChanged) || !errors.As(err, &failure) || !failure.RetryUnsafe {
				t.Fatalf("expected a terminal source mismatch, got %v", err)
			}
		})
	}
}

func TestShortAudioReconstructWaitsForNewInit(t *testing.T) {
	for _, change := range []string{"source", "recipe"} {
		t.Run(change, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			opts := shortAudioMovie(ctx, t)
			opts.TargetCodecVideo = transcodeCodecHEVC
			original, err := StartTranscode(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = original.CloseProcess() }()
			waitForRun(ctx, t, original)
			if _, err := original.GetSegment(hlsInitSegmentName); err != nil {
				t.Fatal(err)
			}
			if change == "source" {
				replacement := opts.InputPath + ".new.mkv"
				makeSoundSource(ctx, t, opts.FFmpegPath, replacement, []soundSpan{{0, 2}}, "-s:v", "96x96")
				if err := os.Rename(replacement, opts.InputPath); err != nil {
					t.Fatal(err)
				}
			} else {
				opts.AudioTrackIndex = 0
			}
			bin := t.TempDir()
			_, probe := realFFmpeg(t)
			if err := os.Symlink(probe, filepath.Join(bin, "ffprobe")); err != nil {
				t.Fatal(err)
			}
			script := "#!/bin/sh\ncase \" $* \" in *' -f hls '*) while [ ! -e ready ]; do sleep 0.01; done ;; esac\nexec '" + opts.FFmpegPath + "' \"$@\"\n"
			opts.FFmpegPath = filepath.Join(bin, "ffmpeg")
			if err := os.WriteFile(opts.FFmpegPath, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			opts.Reconstructed, opts.StartSegmentNumber, opts.SeekSeconds = true, 8, 16
			s, err := StartReconstructTranscode(ctx, &AutoTranscodePipeline{base: opts}, TranscodeStartup{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			lease, err := s.OpenSegment(hlsInitSegmentName)
			if lease != nil {
				_ = lease.Close()
			}
			if !errors.Is(err, ErrSegmentNotFound) {
				t.Errorf("leased inherited init.mp4 before the new encoder wrote it: %v", err)
			}
			if _, err := s.GetSegment(hlsInitSegmentName); !errors.Is(err, ErrSegmentNotFound) {
				t.Errorf("exposed inherited init.mp4 by path: %v", err)
			}
			writeRecoverySegmentFile(t, opts.OutputDir, "ready", "")
			waitForRun(ctx, t, s)
			lease, err = s.OpenSegment(hlsInitSegmentName)
			if err != nil {
				t.Fatalf("new init.mp4 unavailable: %v", err)
			}
			_ = lease.Close()
		})
	}
}

func TestPendingAudioRetryTracksSource(t *testing.T) {
	for _, route := range []string{"ordinary", "Vulkan queue"} {
		t.Run(route, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			opts := shortAudioMovie(ctx, t)
			opts.FastStart = true
			if route == "Vulkan queue" {
				opts.TargetCodecVideo = transcodeCodecHEVC // software fMP4, no GPU
			}
			// Keep the first attempt waiting for audio. The retry runs real
			// FFmpeg in the directory recreated by the startup path.
			padded, revision := initialShortAudio(ctx, opts)
			if !fillsShortAudio(padded) || revision == "" {
				t.Fatal("expected a short track with a local revision")
			}
			first := fakeStartupSession(t, padded, opts.OutputDir, false, true)
			first.audioInput.Store(&sessionAudioSource{revision: revision})
			first.shortAudioRead = newShortAudioRead(padded, opts.OutputDir)
			writeRecoverySegmentFile(t, opts.OutputDir, shortAudioRecord, "")
			producedRun(0, 1, time.Second, 0)(t, opts.OutputDir, time.Now())
			deadline := time.Now().Add(6 * time.Second)
			startup := TranscodeStartup{}
			var plain *TranscodeSession
			var err error
			if route == "Vulkan queue" {
				plain, err = startup.waitVulkan(ctx, first, opts, deadline)
			} else {
				plain, err = startup.WaitForFreshManifest(ctx, first, opts, deadline)
			}
			if plain != nil {
				defer func() { _ = plain.CloseProcess() }()
			}
			if err != nil {
				t.Fatal(err)
			}
			waitForRun(ctx, t, plain)
			name := segmentFilename(3, opts)
			if _, err := plain.GetSegment(name); err != nil || fillsShortAudio(plain.Opts()) {
				t.Fatalf("missing unpadded segment: %v", err)
			}
			if _, err := os.Stat(filepath.Join(opts.OutputDir, shortAudioRecord)); err != nil {
				t.Errorf("retry lost the audio checkpoint: %v", err)
			}
			replacement := filepath.Join(filepath.Dir(opts.InputPath), "replacement.mkv")
			makeSoundSource(ctx, t, opts.FFmpegPath, replacement, []soundSpan{{0, 23}})
			if err := os.Rename(replacement, opts.InputPath); err != nil {
				t.Fatal(err)
			}
			bin := t.TempDir()
			if err := os.Symlink(opts.FFmpegPath, filepath.Join(bin, "ffmpeg")); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(bin, "ffprobe"), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			opts.FFmpegPath = filepath.Join(bin, "ffmpeg")
			opts.Reconstructed, opts.StartSegmentNumber, opts.SeekSeconds = true, 8, 16
			s, err := StartReconstructTranscode(ctx, &AutoTranscodePipeline{base: opts}, TranscodeStartup{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			if _, err := s.GetSegment(name); !errors.Is(err, ErrSegmentNotFound) || fillsShortAudio(s.Opts()) {
				t.Fatalf("expected a failed probe and no inherited segment, got %v", err)
			}
		})
	}
}

func TestShortAudioReconstructRejectsReplacedSource(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	opts := shortAudioMovie(ctx, t)
	source, ffmpeg := opts.InputPath, opts.FFmpegPath
	original, err := StartTranscode(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = original.CloseProcess() }()
	waitForRun(ctx, t, original)
	if _, err := original.GetSegment("seg_00003.ts"); err != nil || !fillsShortAudio(original.Opts()) {
		t.Fatalf("missing padded segment: %v", err)
	}
	replacement := filepath.Join(filepath.Dir(source), "replacement.mkv")
	makeSoundSource(ctx, t, ffmpeg, replacement, []soundSpan{{0, 23}})
	if err := os.Rename(replacement, source); err != nil {
		t.Fatal(err)
	}
	opts.Reconstructed, opts.StartSegmentNumber, opts.SeekSeconds = true, 8, 16
	s, err := StartReconstructTranscode(ctx, &AutoTranscodePipeline{base: opts}, TranscodeStartup{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	waitForRun(ctx, t, s)
	if stale, err := s.OpenSegment("seg_00003.ts"); !errors.Is(err, ErrSegmentNotFound) {
		if stale != nil {
			_ = stale.Close()
		}
		t.Fatalf("served silence where the replacement has sound: %v", err)
	}
	if err := s.Restart(ctx, 6, 3); err != nil {
		t.Fatal(err)
	}
	checkRunSound(ctx, t, s, 6, 6, 17, 15)
}

// What earlier runs wrote is still good when the read of a later one fails, and
// the player may have been promised it.
func TestFailedReadKeepsEarlierSegments(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	session := switchedShortAudio(ctx, t, 0, nil)
	if err := session.Restart(ctx, 4, 2); err != nil {
		t.Fatal(err)
	}
	waitForRun(ctx, t, session)
	if !session.shortAudioRead.wasDropped() {
		t.Fatal("the refused read did not end the run")
	}
	for number := range 15 {
		segment, err := session.OpenSegment(fmt.Sprintf("seg_%05d.ts", number))
		if err != nil {
			t.Errorf("segment %d is gone: %v", number, err)
			continue
		}
		_ = segment.Close()
	}
}

// Where the end of the track is known, a run after it needs no sound. If its
// second input cannot be opened, it still cannot start.
func TestFailedReadDoesNotPreventSeekPastTheKnownEnd(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	session := switchedShortAudio(ctx, t, 0, nil)
	if end := session.Opts().shortAudio.audioEnd; end == 0 {
		t.Fatal("the first run did not find the end of the track")
	}
	session.cleanStaleSegments(10)
	playSegments(ctx, t, session, 12, 15)
}

// A request that only waited may start FFmpeg again when the run it waited for
// was dropped, but not once a seek has put another run in its place.
func TestFailedReadDoesNotInterruptALaterSeek(t *testing.T) {
	for _, tc := range []struct {
		name string
		// waits is whether the request waits for a run that is under way, and
		// seekBefore is the restart that a seek elsewhere gets ahead of.
		waits      bool
		seekBefore int
	}{
		{"waited only", true, 1},
		{"restarted once itself", false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			refuse := make(chan struct{})
			session := switchedShortAudio(ctx, t, 8, refuse)
			if tc.waits {
				session.cleanStaleSegments(0) // nothing there tells the request not to wait
				if err := session.Restart(ctx, 4, 2); err != nil {
					t.Fatal(err)
				}
			}
			var seekErr error
			restarts, seekStart := 0, time.Time{}
			restart := func(ctx context.Context, segNum int, seenGeneration time.Time) (SegmentRecoveryTarget, bool, error) {
				if restarts++; restarts == tc.seekBefore {
					seekErr = session.Restart(ctx, 12, 6)
					seekStart = session.SegmentProgress(time.Now()).GenerationStartedAt
				}
				return session.RestartSegmentSince(ctx, segNum, seenGeneration)
			}
			result := make(chan error, 1)
			go func() {
				_, err := fetchSegment(ctx, session, 2, restart)
				result <- err
			}()
			if tc.waits {
				// noteSegmentRequest advances the frontier only after the
				// request has decided whether to wait for the running encoder.
				until(ctx, t, session, func() bool { return session.requestFrontier >= 2 })
			}
			close(refuse)
			err := <-result
			if restarts != tc.seekBefore || seekErr != nil {
				t.Fatalf("%d restarts, want %d; the seek: %v", restarts, tc.seekBefore, seekErr)
			}
			if !errors.Is(err, ErrSegmentNotFound) {
				t.Errorf("the request for a segment before the seek got %v", err)
			}
			if now := session.SegmentProgress(time.Now()); !now.GenerationStartedAt.Equal(seekStart) || now.StartSegmentNumber != 6 {
				t.Errorf("the seek's run was replaced by one from segment %d", now.StartSegmentNumber)
			}
		})
	}
}

// The second attempt at a start can take long to get going. A request that waits
// for the playlist still ends on time, and leaves the attempt to the others.
func TestManifestWaitEndsWhileADroppedStartIsRetried(t *testing.T) {
	ffmpeg, ffprobe := realFFmpeg(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	session, err := StartTranscode(ctx, failingShortAudio(ctx, t, ffmpeg, ffprobe, "source.mkv", "", func([]byte) http.HandlerFunc { return serveBusy }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	waitForRun(ctx, t, session)

	held := make(chan struct{}) // the new run waits for the end of the old one
	release := sync.OnceFunc(func() { close(held) })
	t.Cleanup(release)
	session.mu.Lock()
	session.done = held
	session.mu.Unlock()
	canceled, stop := context.WithCancel(ctx)
	defer stop()
	result := make(chan error, 1)
	go func() {
		_, err := session.WaitForGenerationManifestContext(canceled, time.Minute)
		result <- err
	}()
	until(ctx, t, session, func() bool { return session.restarting != nil })
	stop()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("a canceled request got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the canceled request is still waiting for the restart")
	}
	waiter, cancelWait := context.WithTimeout(ctx, 5*time.Second)
	defer cancelWait()
	if _, err := session.WaitForGenerationManifestContext(waiter, 200*time.Millisecond); !errors.Is(err, ErrManifestNotReady) {
		t.Errorf("a request whose manifest deadline expired got %v", err)
	}
	release()
	if _, err := session.WaitForGenerationManifestContext(ctx, 30*time.Second); err != nil {
		t.Fatal(err)
	}
	if session.restartCount != 1 {
		t.Errorf("FFmpeg was started again %d times, want 1", session.restartCount)
	}
}

// A second read that gets no answer after a seek holds up FFmpeg even where no
// sound is left to read.
func TestStalledReadDoesNotPreventSeekPastTheSound(t *testing.T) {
	ffmpeg, ffprobe := realFFmpeg(t)
	for _, file := range []string{"source.mkv", "source.mp4"} {
		t.Run(file, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			opts := failingShortAudio(ctx, t, ffmpeg, ffprobe, file, "", func(data []byte) http.HandlerFunc { return serveStalled(data, 0) })
			opts.SeekSeconds, opts.StartSegmentNumber = 20, 10
			session, err := StartTranscode(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = session.Close() })
			playSegments(ctx, t, session, 10, 15)
		})
	}
}

// A stall is known only when the pictures have stopped too. With a slow encode
// that is later than a request for a segment waits otherwise. The first request
// must still get its segment.
func TestSegmentRequestOutlastsAStalledRead(t *testing.T) {
	ffmpeg, ffprobe := realFFmpeg(t)
	for _, tc := range []struct {
		name, pace    string
		percent, last int
	}{
		{"in the sound", "-readrate 1", 25, 3},
		{"before the first picture", "-readrate 0.2", 4, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			opts := failingShortAudio(ctx, t, ffmpeg, ffprobe, "source.mkv", tc.pace, func(data []byte) http.HandlerFunc { return serveStalled(data, tc.percent) })
			session, err := StartTranscode(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = session.Close() })
			playSegments(ctx, t, session, 0, tc.last+1)
			if session.lastDroppedAudioRead() == nil {
				t.Error("the stalled run was not thrown away")
			}
		})
	}
}

// slowEncode still takes only a few seconds for the whole file.
const slowEncode = "-readrate 12"

// failingShortAudio returns options for a 30-second file whose second audio
// track has 15 seconds of sound. FFmpeg reads the file normally the first time
// it is an input, at the given pace, and from the handler the second time.
func failingShortAudio(ctx context.Context, t *testing.T, ffmpeg, ffprobe, file, pace string, serve func([]byte) http.HandlerFunc) TranscodeOpts {
	t.Helper()
	source := filepath.Join(t.TempDir(), file)
	var muxer []string
	if filepath.Ext(file) == ".mp4" {
		muxer = []string{"-movflags", "+faststart"}
	}
	makeSoundSource(ctx, t, ffmpeg, source, []soundSpan{{0, 15}}, muxer...)
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(serve(data))
	t.Cleanup(server.Close)

	bin := t.TempDir()
	if err := os.Symlink(ffprobe, filepath.Join(bin, "ffprobe")); err != nil {
		t.Fatal(err)
	}
	wrapper := fmt.Sprintf(`#!/bin/sh
last= seen=
for arg; do
	shift
	case "$last$arg" in
	-protocol_whitelistfile) arg=file,http,tcp ;;
	"-i%s"|"-i/proc/self/fd/"*) [ -z "$seen" ] || arg=%s/%s; seen=1 ;;
	esac
	set -- "$@" "$arg"
	last=$arg
done
exec '%s' %s "$@"
`, source, server.URL, file, ffmpeg, pace)
	if err := os.WriteFile(filepath.Join(bin, "ffmpeg"), []byte(wrapper), 0o700); err != nil {
		t.Fatal(err)
	}
	return TranscodeOpts{
		InputPath: source, OutputDir: t.TempDir(), FFmpegPath: filepath.Join(bin, "ffmpeg"), HWAccel: HWAccelNone, SourceVideoCodec: "mpeg2video",
		TargetCodecVideo: "h264", TargetCodecAudio: audioCodecAACV3, AudioTrackIndex: 1, TotalDuration: 30, SegmentDuration: 2,
	}
}

// serveCutOff serves the first quarter of the file as if it were all of it.
func serveCutOff(data []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data[:len(data)/4]))
	}
}

func serveBusy(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }

// serveLost closes the connection after the given part of the file.
func serveLost(data []byte, percent int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		_, _ = w.Write(data[:len(data)*percent/100])
		panic(http.ErrAbortHandler)
	}
}

// serveStalled goes quiet after the given part of the file and keeps the
// connection open.
func serveStalled(data []byte, percent int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		_, _ = w.Write(data[:len(data)*percent/100])
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}
}

// playSegments asks for the segments in order, as a player does, and returns
// what it is served.
func playSegments(ctx context.Context, t *testing.T, session *TranscodeSession, from, end int) []byte {
	t.Helper()
	var stream []byte
	for number := from; number < end; number++ {
		segment, err := fetchSegment(ctx, session, number, session.RestartSegmentSince)
		if err != nil {
			t.Fatalf("segment %d: %v", number, err)
		}
		stream = append(stream, segment...)
	}
	return stream
}

type segmentRestart = func(ctx context.Context, segNum int, seenGeneration time.Time) (SegmentRecoveryTarget, bool, error)

func fetchSegment(ctx context.Context, session *TranscodeSession, number int, restart segmentRestart) ([]byte, error) {
	segment, err := OpenSegmentWithRecovery(ctx, session, fmt.Sprintf("seg_%05d.ts", number), SegmentRecoveryOptions{Restart: restart})
	if err != nil {
		return nil, err
	}
	defer func() { _ = segment.Close() }()
	return io.ReadAll(segment.File)
}

func checkTone(ctx context.Context, t *testing.T, ffmpeg string, stream []byte, want float64) {
	t.Helper()
	if tone := toneSeconds(ctx, t, ffmpeg, stream); math.Abs(tone-want) > 0.1 {
		t.Errorf("%.2f s of the tone are heard, want %.2f", tone, want)
	}
}
