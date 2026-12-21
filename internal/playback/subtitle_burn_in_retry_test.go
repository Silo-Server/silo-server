package playback

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/embeddedsub"
)

// On storage where every read waits on the network, as an rclone mount of
// WebDAV in #6428, reading a long styled track takes longer than one start's
// staging budget. The start falls back, but the read must finish so the user
// picking the track again gets it staged.
func TestStagedTrackReadOutlastsTheStartThatBeganIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const readTakes = 30 * time.Second
		var reads atomic.Int32
		packets := []embeddedsub.Packet{{PTS: time.Second, Duration: time.Second, Data: []byte("0,0,Default,,0,0,0,,Line")}}
		restoreRead, restoreCache := readStagedSubtitleTrack, stagedSubtitlePackets
		t.Cleanup(func() { readStagedSubtitleTrack, stagedSubtitlePackets = restoreRead, restoreCache })
		stagedSubtitlePackets = newStagedPacketCache(stagedPacketsMaxBytes, stagedPacketsTTL, time.Now)
		readStagedSubtitleTrack = func(ctx context.Context, _ string, _ *embeddedsub.Index, _ uint64) ([]embeddedsub.Packet, error) {
			reads.Add(1)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(readTakes):
				return packets, nil
			}
		}
		idx := &embeddedsub.Index{Size: 1 << 30, ModTime: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
		start := func() ([]embeddedsub.Packet, error) {
			ctx, cancel := context.WithTimeout(t.Context(), stageSubtitleTimeout)
			defer cancel()
			return readStagedSubtitlePackets(ctx, "/media/show/S01E01.mkv", idx, 3)
		}

		if _, err := start(); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("first start = %v, want its staging budget to run out", err)
		}
		time.Sleep(time.Second) //nolint:forbidigo // Fake clock inside the synctest bubble.
		got, err := start()
		if err != nil || len(got) != 1 {
			t.Fatalf("second start = %d packets, %v; want the first start's read", len(got), err)
		}
		time.Sleep(5 * time.Minute) //nolint:forbidigo // Fake clock inside the synctest bubble.
		if got, err := start(); err != nil || len(got) != 1 {
			t.Fatalf("a later start = %d packets, %v; want the kept packets", len(got), err)
		}
		if n := reads.Load(); n != 1 {
			t.Fatalf("track read %d times, want once", n)
		}
	})
}

func TestStagedPacketCacheBoundsAgeAndSize(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	fields := embeddedsub.Packet{}.RetainedBytes()
	c := newStagedPacketCache(200+2*fields, time.Minute, func() time.Time { return now })
	track := func(payload int) []embeddedsub.Packet {
		return []embeddedsub.Packet{{Data: make([]byte, payload)}}
	}

	c.put("a", track(100)) // 100 bytes and the packet's own fields
	now = now.Add(time.Second)
	c.put("b", track(50))
	if _, ok := c.get("a"); !ok {
		t.Fatal("a is gone before anything pushed it out")
	}
	now = now.Add(time.Second)
	c.put("c", track(50)) // a, the oldest, goes to fit it
	if _, ok := c.get("a"); ok {
		t.Fatal("a kept past the byte bound")
	}
	if _, ok := c.get("b"); !ok {
		t.Fatal("b dropped while a was older")
	}
	c.put("huge", track(1000))
	if _, ok := c.get("huge"); ok {
		t.Fatal("a read past the whole bound was kept")
	}
	now = now.Add(time.Minute + time.Second)
	if _, ok := c.get("c"); ok {
		t.Fatal("c kept past its age")
	}
}

// A payload's spare capacity is memory the cache keeps too.
func TestStagedPacketCacheCountsBufferCapacity(t *testing.T) {
	c := newStagedPacketCache(1000, time.Minute, time.Now)
	c.put("a", []embeddedsub.Packet{{Data: make([]byte, 10, 4096)}})
	if _, ok := c.get("a"); ok {
		t.Fatal("kept 10 bytes of a 4 KiB buffer under a 1,000-byte bound")
	}
}

// While every read slot is taken, the shared read waits for one only as long
// as a start waits for staging, as it did before the read got its own
// deadline. No start is left to want the packets after that.
func TestStagedTrackReadStopsWaitingForASlotWithItsStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var tries atomic.Int32
		restoreRead, restoreCache := readStagedSubtitleTrack, stagedSubtitlePackets
		t.Cleanup(func() { readStagedSubtitleTrack, stagedSubtitlePackets = restoreRead, restoreCache })
		stagedSubtitlePackets = newStagedPacketCache(stagedPacketsMaxBytes, stagedPacketsTTL, time.Now)
		readStagedSubtitleTrack = func(context.Context, string, *embeddedsub.Index, uint64) ([]embeddedsub.Packet, error) {
			tries.Add(1)
			return nil, embeddedsub.ErrReadBusy
		}
		idx := &embeddedsub.Index{Size: 1 << 30, ModTime: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
		ctx, cancel := context.WithTimeout(t.Context(), stageSubtitleTimeout)
		defer cancel()
		// The start's budget and the slot wait end at the same instant, so
		// the start sees either error; both fall back the same way.
		if _, err := readStagedSubtitlePackets(ctx, "/media/show/S01E02.mkv", idx, 3); !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, embeddedsub.ErrReadBusy) {
			t.Fatalf("start = %v, want its staging budget to run out", err)
		}
		time.Sleep(time.Second) //nolint:forbidigo // Fake clock inside the synctest bubble.
		synctest.Wait()
		atBudget := tries.Load()
		time.Sleep(time.Minute) //nolint:forbidigo // Fake clock inside the synctest bubble.
		synctest.Wait()
		if n := tries.Load(); n != atBudget {
			t.Fatalf("read slot tried %d more times after the start gave up", n-atBudget)
		}
	})
}
