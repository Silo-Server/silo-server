package playback

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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

func checkOptionalOpen(t *testing.T, mode string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	opts := shortAudioMovie(ctx, t)
	rev, err := audioSourceRevision(ctx, opts.InputPath)
	if err != nil || rev == "" {
		t.Fatalf("stat revision: %q, %v", rev, err)
	}
	block := func() {
		for range cap(audioSourceOpens) {
			audioSourceOpens <- struct{}{}
		}
		t.Cleanup(func() {
			for range cap(audioSourceOpens) {
				<-audioSourceOpens
			}
		})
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
		opts.FFmpegLogSink = swapAtLaunch{NewSlogFFmpegLogSink(nil, ""), "ffmpeg process starting", block}
	default:
		block()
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

func TestAudioSwitchOpenTimeoutAfterStop(t *testing.T) {
	if !audioSourceFD() {
		t.Skip("requires Linux procfs")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	opts := shortAudioMovie(ctx, t)
	opts.AudioTrackIndex = 0
	var stall atomic.Bool
	opts.FFmpegLogSink = swapAtLaunch{NewSlogFFmpegLogSink(nil, ""), "ffmpeg process restart", func() { stall.Store(true) }}
	s, err := StartTranscode(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	previous := s.Done()
	release := make(chan struct{})
	realOpen := openAudioRevision
	openAudioRevision = func(path, revision string) (*os.File, error) {
		if stall.Load() {
			<-release
		}
		return realOpen(path, revision)
	}
	report, stop := context.WithTimeout(ctx, time.Second)
	defer stop()
	stopped, err := s.RestartWithAudioTrack(report, 0, 0, 1, 2, true)
	openAudioRevision = realOpen
	close(release)
	if !stopped || !errors.Is(err, context.DeadlineExceeded) || !errors.Is(report.Err(), context.DeadlineExceeded) {
		t.Fatalf("stopped=%v, launch error=%v, report error=%v", stopped, err, report.Err())
	}
	if err := s.Restart(ctx, 0, 0); err != nil {
		t.Fatal(err)
	}
	waitForRun(ctx, t, s)
	if _, err := s.GetSegment("seg_00000.ts"); err != nil || s.Done() == previous || s.Opts().AudioTrackIndex != 0 {
		t.Fatalf("failed to restore original track: %v", err)
	}
}

func TestReconstructRefusedAudioRetryKeepsSegments(t *testing.T) {
	for _, route := range []string{"explicit", "auto"} {
		t.Run(route, func(t *testing.T) {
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
			if route == "auto" {
				pipeline = newResolvedAutoTranscodePipeline(opts, newAutoTranscodePipelineCache())
			}
			start := func(_ context.Context, run TranscodeOpts) (*TranscodeSession, error) {
				s := fakeStartupSession(t, run, opts.OutputDir, false, false)
				s.audioSourceRevision = revision
				s.audioCheckpointActive.Store(true)
				s.saveAudioCheckpoint(run, nil)
				// The encoder saw a cut-off read. Replace the movie before
				// the startup waiter can retry the dropped run.
				writeRecoverySegmentFile(t, filepath.Dir(opts.InputPath), "movie.mkv", "replacement")
				s.shortAudioRead = &shortAudioRead{dropped: true}
				s.waitErr = nil
				return s, nil
			}
			s, err := StartReconstructTranscode(t.Context(), pipeline, TranscodeStartup{Start: start, Timeout: time.Second})
			if s != nil || !UnsafeStartupRetry(err) || !errors.Is(err, errAudioSourceChanged) {
				t.Fatalf("expected refusal, got session=%v, err=%v", s != nil, err)
			}
			for _, name := range []string{"seg_00001.ts", shortAudioRecord} {
				if _, err := os.Stat(filepath.Join(opts.OutputDir, name)); err != nil {
					t.Errorf("lost %s: %v", name, err)
				}
			}
		})
	}
}
