package playback

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWarmHardwareEncoderWithRunnerBoundsEachAttempt(t *testing.T) {
	timeout := 20 * time.Millisecond
	started := time.Now()
	err := warmHardwareEncoderWithRunner(context.Background(), timeout, "ffmpeg", transcodeHWNVENC, nil,
		func(ctx context.Context, _ string, _ ...string) ([]byte, error) {
			<-ctx.Done()
			return []byte("timed out"), ctx.Err()
		})
	if err == nil || !strings.Contains(err.Error(), "deadline exceeded") {
		t.Fatalf("error = %v, want deadline exceeded", err)
	}
	if elapsed := time.Since(started); elapsed < timeout || elapsed > timeout+time.Second {
		t.Fatalf("elapsed = %v, want bounded near %v", elapsed, timeout)
	}
}

func TestWarmHardwareEncoderCachedSharesSuccessfulWarmupPastCallerCancellation(t *testing.T) {
	state := newHardwareEncoderWarmupState()
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	runner := func(ctx context.Context, _ string, _ ...string) ([]byte, error) {
		calls.Add(1)
		close(started)
		select {
		case <-release:
			return nil, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	callerCtx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		result <- warmHardwareEncoderCached(callerCtx, "/test/ffmpeg-cancel", transcodeHWNVENC, "", state, runner)
	}()
	<-started
	cancel()
	close(release)
	if err := <-result; err != nil {
		t.Fatalf("first warmup error = %v", err)
	}
	if err := warmHardwareEncoderCached(context.Background(), "/test/ffmpeg-cancel", transcodeHWNVENC, "", state, runner); err != nil {
		t.Fatalf("cached warmup error = %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("runner calls = %d, want one shared cached warmup", got)
	}
}

func TestAutoNVENCWarmupChecksLivePreset(t *testing.T) {
	env := setupHEVCEncoderTest(t)
	env.addRenderDevice(t, "renderD128", "0x10de")
	bin := writeFakeFFmpeg(t, successfulNVENCProbe())
	if err := WarmHardwareEncoder(t.Context(), bin.path, HWAccelAuto, "", TranscodePresetBalanced); err != nil {
		t.Fatal(err)
	}
	// Automatic detection has verified H.264. A missing optional feature
	// on the second encode must leave that verdict alone.
	if got := ResolveHWAccelWithFFmpegContext(t.Context(), HWAccelAuto, bin.path, ""); got != transcodeHWNVENC {
		t.Fatalf("automatic detection returned %s", got)
	}
	log := fakeFFmpegLog(t, bin)
	if strings.Count(log, "-c:v h264_nvenc") != 1 || strings.Count(log, "-split_encode_mode 2") != 1 ||
		strings.Count(log, "-init_hw_device cuda=cu -filter_hw_device cu") != 2 || strings.Count(log, "-vf hwupload ") != 2 {
		t.Fatalf("unexpected startup probes:\n%s", log)
	}
}

func TestQSVWarmupReapsExpiredProbeBeforeReturning(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	defer close(release)
	stopped := make(chan struct{})
	err := warmHardwareEncoderWithRunner(t.Context(), 50*time.Millisecond, t.TempDir()+"/ffmpeg", transcodeHWQSV, nil,
		func(ctx context.Context, _ string, _ ...string) ([]byte, error) {
			if calls.Add(1) == 1 {
				defer close(stopped)
				select {
				case <-ctx.Done():
				case <-release:
				}
			}
			return nil, context.DeadlineExceeded
		})
	if err == nil || !strings.Contains(err.Error(), "deadline exceeded") {
		t.Errorf("warmup error = %v, want deadline exceeded", err)
	}
	select {
	case <-stopped:
	default:
		t.Error("warmup returned before the probe stopped")
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("ran %d probes, want only one when the deadline expires", n)
	}
}
