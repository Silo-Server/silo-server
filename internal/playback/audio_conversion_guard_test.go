package playback

import (
	"log"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// unchecked reports whether messages wait for an answer.
func unchecked(guard *audioConversionGuard) bool {
	guard.mu.Lock()
	defer guard.mu.Unlock()
	return len(guard.messages) > 0
}

// unansweredGuard watches a finished run whose ffprobe fails until ready
// exists, and counts how often it is asked. Call it in a synctest bubble.
func unansweredGuard(t *testing.T, ready string) (guard *audioConversionGuard, asked func() int) {
	t.Helper()
	ffmpeg, _ := standInConverter(t, "")
	calls := filepath.Join(filepath.Dir(ffmpeg), "asked")
	writeProbeScript(t, ffmpeg, "echo >>'"+calls+"'\n[ -e '"+ready+"' ] || exit 1\n")
	cmd := exec.CommandContext(t.Context(), "true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	guard = &audioConversionGuard{ctx: t.Context(), cmd: cmd, source: newConversionSource(t.Context(), ffmpeg, writeProbeFile(t, "xHE-AAC"), 0)}
	return guard, func() int {
		data, err := os.ReadFile(calls)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(data), "\n")
	}
}

// A mount that hangs for a while must not end the watch, even if FFmpeg logs
// nothing more. The audio is let through for ten seconds, and then the message
// is checked again.
func TestConversionChecksAMessageAfterAPause(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "ready")
	synctest.Test(t, func(t *testing.T) {
		guard, _ := unansweredGuard(t, ready)
		damaged := time.Now()
		guard.suspect(damaged)
		if guard.failed() || guard.withholds(damaged) {
			t.Error("a message holds back segments after two failed checks")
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

// The checks belong to a run. One that outlives it would judge the segments of
// the next run.
func TestConversionEndsItsChecksWithTheRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		guard, asked := unansweredGuard(t, "/nonexistent")
		guard.suspect(time.Now())
		if guard.failed() {
			t.Fatal("failed without an answer")
		}
		for range 3 {
			time.Sleep(time.Second) //nolint:forbidigo // Advances synctest's fake clock.
			guard.suspect(time.Now())
		}

		if guard.verdict() {
			t.Error("failed without an answer")
		}
		ended := asked()
		guard.suspect(time.Now()) // from a copy of stderr that takes long
		time.Sleep(time.Minute)   //nolint:forbidigo // Advances synctest's fake clock.
		synctest.Wait()

		if ended != 3 {
			t.Errorf("asked ffprobe %d times by the end of the run, want 3", ended)
		}
		if later := asked() - ended; later != 0 {
			t.Errorf("asked ffprobe %d times after the run", later)
		}
	})
}

// Checks can queue up behind a slow disk. None holds back audio for more than
// ten seconds after its message.
func TestConversionHoldsAudioForTenSeconds(t *testing.T) {
	ffmpeg, _ := standInConverter(t, "")
	release := holdProbe(t, ffmpeg)
	guard := &audioConversionGuard{ctx: t.Context(), source: newConversionSource(t.Context(), ffmpeg, writeProbeFile(t, "LC"), 0)}
	defer func() {
		release()
		guard.verdict() // The check reads files that go with the test.
	}()
	logged := time.Now().Add(-9 * time.Second)
	guard.suspect(logged)
	if !guard.withholds(logged) {
		t.Fatal("the message holds back nothing")
	}

	if guard.failed() {
		t.Error("failed without an answer")
	}

	if held := time.Since(logged); held > 12*time.Second {
		t.Errorf("held back for %v", held)
	}
	if guard.withholds(logged) {
		t.Error("the segment is still held back")
	}
}

// A request can time out while its segment is held back. Restarting FFmpeg for
// it would only write it again.
func TestSegmentWaitOutlastsTheAudioCheck(t *testing.T) {
	ffmpeg, _ := standInConverter(t, ffmpegMissingAACDecoder+"echo good >seg_00000.ts\nexec sleep 60\n")
	release := holdProbe(t, ffmpeg)
	s := startStandInHLS(t, ffmpeg, 0, writeProbeFile(t, "LC"))
	awaitFile(t, s, "seg_00000.ts")
	time.AfterFunc(300*time.Millisecond, release)

	lease, err := s.WaitForOpenSegmentContext(t.Context(), "seg_00000.ts", 50*time.Millisecond)
	if err != nil {
		t.Fatalf("the segment did not open: %v", err)
	}
	_ = lease.Close()
}

// A segment can become ready, and the run end, just after a request found it
// missing. The segment stays, even if the run failed, so the request gets it.
func TestSegmentWaitOpensWhatAnEndedRunLeft(t *testing.T) {
	for _, test := range []struct {
		name    string
		waitErr error
	}{
		{name: "finished"},
		{name: "failed", waitErr: errAudioUndecodable},
	} {
		t.Run(test.name, func(t *testing.T) {
			const name = "seg_00000.m4s"
			s := &TranscodeSession{outputDir: t.TempDir(), running: true, opts: TranscodeOpts{VideoBitstreamFilter: DV7ToDV81BitstreamFilter}}
			writeRecoverySegmentFile(t, s.outputDir, name, "good")
			// Without its init.mp4 a Dolby Vision segment is not ready. That is
			// logged on the way out, so the log can stop the request there.
			handler := &blockingLog{
				Handler: slog.DiscardHandler, message: "playback: dolby vision 8.1 init segment not convertible yet",
				reached: make(chan struct{}), release: make(chan struct{}),
			}
			logger, writer, flags := slog.Default(), log.Writer(), log.Flags()
			slog.SetDefault(slog.New(handler))
			t.Cleanup(func() {
				slog.SetDefault(logger)
				log.SetOutput(writer)
				log.SetFlags(flags)
			})
			opened := make(chan error, 1)
			go func() {
				lease, err := s.WaitForOpenSegmentContext(t.Context(), name, 20*time.Second)
				if err == nil {
					_ = lease.Close()
				}
				opened <- err
			}()
			select {
			case <-handler.reached:
			case err := <-opened:
				t.Fatalf("the segment was not missing at first: %v", err)
			}

			s.dv81Converted = map[string]uint64{name: 1} // ready
			s.mu.Lock()
			s.running, s.waitErr = false, test.waitErr
			s.mu.Unlock()
			close(handler.release)

			if err := <-opened; err != nil {
				t.Errorf("the segment did not open: %v", err)
			}
		})
	}
}
