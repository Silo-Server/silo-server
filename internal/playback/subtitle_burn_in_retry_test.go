package playback

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/embeddedsub"
	"github.com/Silo-Server/silo-server/internal/fspath"
)

// On storage where every read waits on the network, as an rclone mount of
// WebDAV in #6428, reading a long styled track takes longer than one start's
// staging budget. The start falls back, but the read must finish so the user
// picking the track again gets it staged.
// keepStagedSource makes every test path read as unchanged since its index.
func keepStagedSource(t *testing.T) {
	restore := stagedSourceMatches
	t.Cleanup(func() { stagedSourceMatches = restore })
	stagedSourceMatches = func(context.Context, string, *embeddedsub.Index) bool { return true }
}

func TestStagedTrackReadOutlastsTheStartThatBeganIt(t *testing.T) {
	keepStagedSource(t)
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

// TestStagedTrackReadWaitsForASlotOnlyWithinTheStartsBudget pins that the
// slot wait ends with the deadline the start came with, which its index and
// fonts have already used part of, and that no read starts once it has.
func TestStagedTrackReadWaitsForASlotOnlyWithinTheStartsBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var lateReads atomic.Int32
		restoreRead, restoreCache := readStagedSubtitleTrack, stagedSubtitlePackets
		t.Cleanup(func() { readStagedSubtitleTrack, stagedSubtitlePackets = restoreRead, restoreCache })
		stagedSubtitlePackets = newStagedPacketCache(stagedPacketsMaxBytes, stagedPacketsTTL, time.Now)
		// Fonts took 10 of the start's 15 seconds; a slot frees at 5 s.
		budget := 5 * time.Second
		slotFrees := time.Now().Add(budget)
		readStagedSubtitleTrack = func(context.Context, string, *embeddedsub.Index, uint64) ([]embeddedsub.Packet, error) {
			if time.Now().Before(slotFrees) {
				return nil, embeddedsub.ErrReadBusy
			}
			lateReads.Add(1)
			return []embeddedsub.Packet{{Data: []byte("late")}}, nil
		}
		idx := &embeddedsub.Index{Size: 1 << 30, ModTime: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
		ctx, cancel := context.WithTimeout(t.Context(), budget)
		defer cancel()
		if _, err := readStagedSubtitlePackets(ctx, "/media/show/S01E03.mkv", idx, 3); err == nil {
			t.Fatal("start staged a track it had no budget left to wait for")
		}
		time.Sleep(time.Minute) //nolint:forbidigo // Fake clock inside the synctest bubble.
		synctest.Wait()
		if n := lateReads.Load(); n != 0 {
			t.Fatalf("%d reads started after the start's budget ran out", n)
		}
	})
}

// TestStagedPacketCacheKeepsNoSpareSlots pins that a kept read holds exactly
// its packets, not the spare capacity it was appended into.
func TestStagedPacketCacheKeepsNoSpareSlots(t *testing.T) {
	cache := newStagedPacketCache(stagedPacketsMaxBytes, stagedPacketsTTL, time.Now)
	packets := make([]embeddedsub.Packet, 1, 64)
	cache.put("k", packets)
	kept, ok := cache.get("k")
	if !ok {
		t.Fatal("cache dropped the read")
	}
	if cap(kept) != 1 {
		t.Fatalf("cache kept %d packet slots for 1 packet", cap(kept))
	}
}

// TestStagedTrackReadStartsNoReadPastAnExpiredStart pins that the first
// attempt also waits on the start's budget: a shared read that begins after
// its start has given up takes no slot, even a free one.
func TestStagedTrackReadStartsNoReadPastAnExpiredStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var reads atomic.Int32
		restoreRead, restoreCache := readStagedSubtitleTrack, stagedSubtitlePackets
		t.Cleanup(func() { readStagedSubtitleTrack, stagedSubtitlePackets = restoreRead, restoreCache })
		stagedSubtitlePackets = newStagedPacketCache(stagedPacketsMaxBytes, stagedPacketsTTL, time.Now)
		readStagedSubtitleTrack = func(context.Context, string, *embeddedsub.Index, uint64) ([]embeddedsub.Packet, error) {
			reads.Add(1)
			return []embeddedsub.Packet{{Data: []byte("late")}}, nil
		}
		idx := &embeddedsub.Index{Size: 1 << 30, ModTime: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
		ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()
		if _, err := readStagedSubtitlePackets(ctx, "/media/show/S01E04.mkv", idx, 3); err == nil {
			t.Fatal("an expired start staged a track")
		}
		synctest.Wait()
		if n := reads.Load(); n != 0 {
			t.Fatalf("%d reads started for a start that had already given up", n)
		}
	})
}

// A start that gives up while every read slot is busy leaves its shared read,
// which then starts no further attempt: nothing would use its packets.
func TestStagedTrackReadStopsAskingForASlotOnceNoStartWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var reads atomic.Int32
		var busy atomic.Bool
		busy.Store(true)
		restoreRead, restoreCache := readStagedSubtitleTrack, stagedSubtitlePackets
		t.Cleanup(func() { readStagedSubtitleTrack, stagedSubtitlePackets = restoreRead, restoreCache })
		stagedSubtitlePackets = newStagedPacketCache(stagedPacketsMaxBytes, stagedPacketsTTL, time.Now)
		readStagedSubtitleTrack = func(context.Context, string, *embeddedsub.Index, uint64) ([]embeddedsub.Packet, error) {
			reads.Add(1)
			if busy.Load() {
				return nil, embeddedsub.ErrReadBusy
			}
			return []embeddedsub.Packet{{Data: []byte("unwanted")}}, nil
		}
		idx := &embeddedsub.Index{Size: 1 << 30, ModTime: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, err := readStagedSubtitlePackets(ctx, "/media/show/S01E05.mkv", idx, 3)
			done <- err
		}()
		synctest.Wait()
		if n := reads.Load(); n != 1 {
			t.Fatalf("%d attempts before the start gave up, want 1", n)
		}
		cancel()
		if err := <-done; err == nil {
			t.Fatal("a canceled start staged a track")
		}
		busy.Store(false)
		// synctest's fake clock: run past the start's whole budget so any retry fires.
		time.Sleep(stageSubtitleTimeout) //nolint:forbidigo // advances the synctest bubble's clock, no real wait
		synctest.Wait()
		if n := reads.Load(); n != 1 {
			t.Fatalf("%d attempts in all, want 1: the read kept asking for a slot after its start left", n)
		}
	})
}

// Kept packets are used only while the source is the version they were read
// from: a file replaced after its index was read is read again.
func TestStagedTrackReadSkipsKeptPacketsOfAChangedSource(t *testing.T) {
	var reads atomic.Int32
	changed := false
	restoreRead, restoreCache, restoreSource := readStagedSubtitleTrack, stagedSubtitlePackets, stagedSourceMatches
	t.Cleanup(func() {
		readStagedSubtitleTrack, stagedSubtitlePackets, stagedSourceMatches = restoreRead, restoreCache, restoreSource
	})
	stagedSubtitlePackets = newStagedPacketCache(stagedPacketsMaxBytes, stagedPacketsTTL, time.Now)
	stagedSourceMatches = func(context.Context, string, *embeddedsub.Index) bool { return !changed }
	readStagedSubtitleTrack = func(context.Context, string, *embeddedsub.Index, uint64) ([]embeddedsub.Packet, error) {
		reads.Add(1)
		return []embeddedsub.Packet{{Data: []byte("line")}}, nil
	}
	idx := &embeddedsub.Index{Size: 1 << 30, ModTime: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	for range 2 {
		if _, err := readStagedSubtitlePackets(t.Context(), "/media/show/S01E06.mkv", idx, 3); err != nil {
			t.Fatal(err)
		}
	}
	if n := reads.Load(); n != 1 {
		t.Fatalf("unchanged source read %d times, want once", n)
	}
	changed = true
	if _, err := readStagedSubtitlePackets(t.Context(), "/media/show/S01E06.mkv", idx, 3); err != nil {
		t.Fatal(err)
	}
	if n := reads.Load(); n != 2 {
		t.Fatalf("source read %d times in all, want the changed source read again", n)
	}
}

// A start that joins a shared read whose own start's budget runs out while
// every slot is busy asks again within its own budget, instead of taking the
// other start's busy answer.
func TestStagedTrackReadJoinerKeepsItsOwnBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		restoreRead, restoreCache := readStagedSubtitleTrack, stagedSubtitlePackets
		t.Cleanup(func() { readStagedSubtitleTrack, stagedSubtitlePackets = restoreRead, restoreCache })
		stagedSubtitlePackets = newStagedPacketCache(stagedPacketsMaxBytes, stagedPacketsTTL, time.Now)
		slotFrees := time.Now().Add(3 * time.Second)
		readStagedSubtitleTrack = func(context.Context, string, *embeddedsub.Index, uint64) ([]embeddedsub.Packet, error) {
			if time.Now().Before(slotFrees) {
				return nil, embeddedsub.ErrReadBusy
			}
			return []embeddedsub.Packet{{Data: []byte("line")}}, nil
		}
		idx := &embeddedsub.Index{Size: 1 << 30, ModTime: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
		short, cancelShort := context.WithTimeout(t.Context(), time.Second)
		defer cancelShort()
		first := make(chan error, 1)
		go func() {
			_, err := readStagedSubtitlePackets(short, "/media/show/S01E07.mkv", idx, 3)
			first <- err
		}()
		synctest.Wait()
		long, cancelLong := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancelLong()
		got, err := readStagedSubtitlePackets(long, "/media/show/S01E07.mkv", idx, 3)
		if err != nil || len(got) != 1 {
			t.Fatalf("joining start = %d packets, %v; want the read once a slot frees", len(got), err)
		}
		if err := <-first; err == nil {
			t.Fatal("the short start staged a track past its budget")
		}
	})
}

// A start that joins a shared read which never made an attempt, because the
// start that began it ran out of budget before the read began, asks again
// within its own budget instead of taking the other start's deadline.
func TestStagedTrackReadLaterJoinerRetriesAReadThatNeverBegan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		restoreRead, restoreCache, restoreSource := readStagedSubtitleTrack, stagedSubtitlePackets, stagedSourceMatches
		t.Cleanup(func() {
			readStagedSubtitleTrack, stagedSubtitlePackets, stagedSourceMatches = restoreRead, restoreCache, restoreSource
		})
		stagedSubtitlePackets = newStagedPacketCache(stagedPacketsMaxBytes, stagedPacketsTTL, time.Now)
		path, idx := "/media/show/S01E08.mkv", &embeddedsub.Index{Size: 1 << 30, ModTime: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
		// Kept packets of an older version of the source make the shared read
		// check the source first; holding that check holds the read before
		// its first attempt.
		stagedSubtitlePackets.put(fmt.Sprintf("%s\x00%d\x00%d\x00%d", path, idx.Size, idx.ModTime.UnixNano(), 3), []embeddedsub.Packet{{Data: []byte("old")}})
		var checks atomic.Int32
		release := make(chan struct{})
		stagedSourceMatches = func(context.Context, string, *embeddedsub.Index) bool {
			if checks.Add(1) == 2 { // the first start's shared read
				<-release
			}
			return false
		}
		readStagedSubtitleTrack = func(context.Context, string, *embeddedsub.Index, uint64) ([]embeddedsub.Packet, error) {
			return []embeddedsub.Packet{{Data: []byte("line")}}, nil
		}
		short, cancelShort := context.WithTimeout(t.Context(), time.Second)
		defer cancelShort()
		first := make(chan error, 1)
		go func() {
			_, err := readStagedSubtitlePackets(short, path, idx, 3)
			first <- err
		}()
		synctest.Wait()
		time.Sleep(2 * time.Second) //nolint:forbidigo // advances the synctest bubble's clock past the first start's budget
		if err := <-first; err == nil {
			t.Fatal("the short start staged a track past its budget")
		}
		long, cancelLong := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancelLong()
		later := make(chan error, 1)
		var got []embeddedsub.Packet
		go func() {
			var err error
			got, err = readStagedSubtitlePackets(long, path, idx, 3)
			later <- err
		}()
		synctest.Wait()
		close(release)
		if err := <-later; err != nil || len(got) != 1 || string(got[0].Data) != "line" {
			t.Fatalf("later start = %d packets, %v; want the read it asked for", len(got), err)
		}
	})
}

// relayedStagedSource answers for one relayed input the way
// internal/nodesource does: the URL is no local path, and a stat ends with its
// context.
type relayedStagedSource struct {
	name    string
	info    os.FileInfo
	stalled atomic.Bool
}

func (r *relayedStagedSource) Owns(name string) bool { return name == r.name }

func (r *relayedStagedSource) Stat(ctx context.Context, _ string) (os.FileInfo, error) {
	if r.stalled.Load() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return r.info, nil
}

func (r *relayedStagedSource) OpenReader(context.Context, string) (fspath.Reader, error) {
	return nil, fspath.ErrRelayed
}
func (r *relayedStagedSource) GuardArgs(_ bool, args []string) []string { return args }
func (r *relayedStagedSource) Redact(s string) string                   { return s }

// Kept packets of a source read through the core relay are reused, and a
// source check that stalls ends with the start that asked, so the start can
// still fall back.
func TestStagedTrackReadChecksARelayedSourceWithinTheStart(t *testing.T) {
	file := filepath.Join(t.TempDir(), "S01E09.mkv")
	if err := os.WriteFile(file, []byte("media"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	source := &relayedStagedSource{name: "http://127.0.0.1:1/relay/S01E09", info: info}
	fspath.RegisterRelayedSources(source)
	t.Cleanup(func() { fspath.RegisterRelayedSources(nil) })
	idx := &embeddedsub.Index{Size: info.Size(), ModTime: info.ModTime()}
	synctest.Test(t, func(t *testing.T) {
		restoreRead, restoreCache := readStagedSubtitleTrack, stagedSubtitlePackets
		t.Cleanup(func() { readStagedSubtitleTrack, stagedSubtitlePackets = restoreRead, restoreCache })
		stagedSubtitlePackets = newStagedPacketCache(stagedPacketsMaxBytes, stagedPacketsTTL, time.Now)
		var reads atomic.Int32
		readStagedSubtitleTrack = func(context.Context, string, *embeddedsub.Index, uint64) ([]embeddedsub.Packet, error) {
			reads.Add(1)
			return []embeddedsub.Packet{{Data: []byte("line")}}, nil
		}
		for range 2 {
			if _, err := readStagedSubtitlePackets(t.Context(), source.name, idx, 3); err != nil {
				t.Fatal(err)
			}
		}
		if n := reads.Load(); n != 1 {
			t.Fatalf("relayed source read %d times, want its kept packets reused", n)
		}
		source.stalled.Store(true)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		began := time.Now()
		if _, err := readStagedSubtitlePackets(ctx, source.name, idx, 3); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("start on a stalled source = %v, want its own deadline", err)
		}
		if took := time.Since(began); took != time.Second {
			t.Fatalf("start on a stalled source returned after %s, want its 1s budget", took)
		}
	})
}
