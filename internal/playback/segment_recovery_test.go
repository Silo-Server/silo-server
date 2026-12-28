package playback

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func writeRecoverySegmentFile(t *testing.T, dir, name, payload string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(payload), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

func readLeaseBytes(t *testing.T, lease *SegmentLease) string {
	t.Helper()
	defer func() { _ = lease.Close() }()
	data, err := io.ReadAll(lease.File)
	if err != nil {
		t.Fatalf("read segment lease: %v", err)
	}
	return string(data)
}

// Roku fetches in order over up to five connections. With the encoder at
// segment 11 it asks for 12, 13 and 14 together, and 14 can arrive first.
// None of them restarts FFmpeg: each gets its segment once FFmpeg writes it.
func TestOpenSegmentWithRecovery_ParallelPrefetchWaitsForEncoder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		producedRun(0, 11, time.Second, 0)(t, dir, time.Now())
		session := &TranscodeSession{
			outputDir: dir,
			running:   true,
			opts:      TranscodeOpts{SessionID: "sess-prefetch", OutputDir: dir, TargetCodecVideo: "h264", SegmentDuration: 2},
		}
		var restarts atomic.Int32
		opts := SegmentRecoveryOptions{
			SessionID: "sess-prefetch",
			Component: "api",
			Restart: func(context.Context, int, time.Time) (SegmentRecoveryTarget, bool, error) {
				restarts.Add(1)
				return SegmentRecoveryTarget{}, false, nil
			},
		}
		lease, err := OpenSegmentWithRecovery(context.Background(), session, "seg_00011.ts", opts)
		if err != nil {
			t.Fatal(err)
		}
		_ = lease.Close()

		errs := make(chan error, 3)
		for _, n := range []int{14, 12, 13} {
			go func() {
				lease, err := OpenSegmentWithRecovery(context.Background(), session, segmentFilename(n, session.opts), opts)
				if err == nil {
					_ = lease.Close()
				}
				errs <- err
			}()
			synctest.Wait()
		}
		producedRun(0, 14, time.Second, 0)(t, dir, time.Now())
		for range 3 {
			if err := <-errs; err != nil {
				t.Fatalf("prefetched segment: %v", err)
			}
		}
		if n := restarts.Load(); n != 0 {
			t.Fatalf("restarted FFmpeg %d times for an in-order prefetch", n)
		}
	})
}

func TestOpenSegmentWithRecovery_WaitTimeoutRestartAndPostRestartOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		writeRecoverySegmentFile(t, dir, "stream.m3u8", "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:2.000000,\nseg_00000.m4s\n")
		writeRecoverySegmentFile(t, dir, "seg_00000.m4s", "initial-segment")

		genStarted := time.Now().Add(-5 * time.Second)
		session := &TranscodeSession{
			outputDir:           dir,
			running:             true,
			generationStartedAt: genStarted,
			copyPlan:            &copySegmentPlan{durations: make([]float64, 50)},
			opts: TranscodeOpts{
				SessionID:          "sess-restart",
				OutputDir:          dir,
				TargetCodecVideo:   "copy",
				StartSegmentNumber: 0,
				SegmentDuration:    2,
			},
		}

		var restartCalls atomic.Int32
		var gotSegNum int
		var gotSeenGen time.Time
		start := time.Now()
		var restartedAt time.Time
		var producerDone chan struct{}
		defer func() {
			if producerDone != nil {
				<-producerDone
			}
		}()
		const (
			targetDelay    = 30 * time.Millisecond
			lookaheadDelay = 40 * time.Millisecond
			lookaheadLimit = 1200 * time.Millisecond
		)

		lease, err := OpenSegmentWithRecovery(context.Background(), session, "seg_00002.m4s", SegmentRecoveryOptions{
			SessionID:            "sess-restart",
			Component:            "api",
			CopyLookaheadTimeout: lookaheadLimit,
			Restart: func(_ context.Context, segNum int, seenGeneration time.Time) (SegmentRecoveryTarget, bool, error) {
				restartCalls.Add(1)
				gotSegNum = segNum
				gotSeenGen = seenGeneration
				restartedAt = time.Now()
				done := make(chan struct{})
				producerDone = done
				go func() {
					defer close(done)
					time.Sleep(targetDelay) //nolint:forbidigo // synctest advances virtual time to simulate post-restart segment production
					writeRecoverySegmentFile(t, dir, "seg_00002.m4s", "restarted-segment-2")
					time.Sleep(lookaheadDelay) //nolint:forbidigo // synctest advances virtual time to simulate copy-video lookahead segment
					writeRecoverySegmentFile(t, dir, "seg_00003.m4s", "lookahead-segment-3")
				}()
				return SegmentRecoveryTarget{
					SeekSeconds:         4.0,
					StreamOriginSeconds: 4.0,
					StartSegmentNumber:  2,
				}, true, nil
			},
		})
		returnedAt := time.Now()
		if err != nil {
			t.Fatalf("OpenSegmentWithRecovery: %v", err)
		}
		if got := readLeaseBytes(t, lease); got != "restarted-segment-2" {
			t.Fatalf("segment bytes = %q, want %q", got, "restarted-segment-2")
		}
		if restartCalls.Load() != 1 {
			t.Fatalf("restart calls = %d, want 1", restartCalls.Load())
		}
		if gotSegNum != 2 {
			t.Fatalf("restart segNum = %d, want 2", gotSegNum)
		}
		if !gotSeenGen.Equal(genStarted) {
			t.Fatalf("restart seenGeneration = %v, want %v", gotSeenGen, genStarted)
		}
		if restartedAt.Sub(start) < activeSegmentWait {
			t.Fatalf("restart happened after %v, want wait timeout >= %v", restartedAt.Sub(start), activeSegmentWait)
		}
		postRestartElapsed := returnedAt.Sub(restartedAt)
		if postRestartElapsed < targetDelay+lookaheadDelay {
			t.Fatalf("returned %v after restart, want >= %v so lookahead waited for seg_00003.m4s", postRestartElapsed, targetDelay+lookaheadDelay)
		}
		if postRestartElapsed >= lookaheadLimit {
			t.Fatalf("returned %v after restart, want < %v (lookahead timed out instead of opening seg_00003.m4s)", postRestartElapsed, lookaheadLimit)
		}
	})
}
