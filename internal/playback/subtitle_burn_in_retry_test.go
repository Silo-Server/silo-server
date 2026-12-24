package playback

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/embeddedsub"
)

// fakeStagedReads replaces the index read with read, over an empty cache and
// sources that never change.
func fakeStagedReads(t *testing.T, read func(context.Context, stagedSubtitleSource) ([]embeddedsub.Packet, error)) {
	t.Helper()
	restoreRead, restoreCache, restoreMatches := readStagedSubtitleTrack, stagedSubtitlePackets, stagedSourceMatches
	t.Cleanup(func() {
		readStagedSubtitleTrack, stagedSubtitlePackets, stagedSourceMatches = restoreRead, restoreCache, restoreMatches
	})
	readStagedSubtitleTrack = read
	stagedSubtitlePackets = newStagedPacketCache(stagedPacketsMaxBytes, stagedPacketsTTL, time.Now)
	stagedSourceMatches = func(context.Context, string, *embeddedsub.Index) bool { return true }
}

func fakeStagedSource(path string) stagedSubtitleSource {
	return stagedSubtitleSource{
		path:  path,
		idx:   &embeddedsub.Index{Size: 1 << 30, ModTime: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)},
		track: &embeddedsub.Track{Number: 3},
	}
}

// stageWithin reads src's track as a start with budget left does.
func stageWithin(t *testing.T, budget time.Duration, src stagedSubtitleSource) ([]embeddedsub.Packet, error) {
	ctx, cancel := context.WithTimeout(t.Context(), budget)
	defer cancel()
	return readStagedSubtitlePackets(ctx, src)
}

var stagedTestPackets = []embeddedsub.Packet{{PTS: time.Second, Duration: time.Second, Data: []byte("0,0,Default,,0,0,0,,Line")}}

// readTaking answers with one packet after d, or with ctx's end.
func readTaking(ctx context.Context, d time.Duration) ([]embeddedsub.Packet, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(d):
		return stagedTestPackets, nil
	}
}

// A long track can take longer to read than one start's budget (#6428). The
// read finishes anyway, so picking the track again stages it.
func TestStagedTrackReadOutlastsTheStartThatBeganIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var reads atomic.Int32
		fakeStagedReads(t, func(ctx context.Context, _ stagedSubtitleSource) ([]embeddedsub.Packet, error) {
			reads.Add(1)
			return readTaking(ctx, 25*time.Second)
		})
		src := fakeStagedSource("/media/show/S01E01.mkv")
		if _, err := stageWithin(t, stageSubtitleTimeout, src); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("first start = %v, want its staging budget to run out", err)
		}
		if got, err := stageWithin(t, stageSubtitleTimeout, src); err != nil || len(got) != 1 {
			t.Fatalf("second start = %d packets, %v; want the first start's read", len(got), err)
		}
		time.Sleep(5 * time.Minute) //nolint:forbidigo // Fake clock inside the synctest bubble.
		if got, err := stageWithin(t, stageSubtitleTimeout, src); err != nil || len(got) != 1 {
			t.Fatalf("a later start = %d packets, %v; want the kept packets", len(got), err)
		}
		if n := reads.Load(); n != 1 {
			t.Fatalf("track read %d times, want once", n)
		}
	})
}

// Reads whose starts may have left hold at most maxLongStagedReads of the
// read slots every viewer's subtitles share.
func TestStagedTrackReadsPastTheStartAreFew(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var running atomic.Int32
		fakeStagedReads(t, func(ctx context.Context, _ stagedSubtitleSource) ([]embeddedsub.Packet, error) {
			running.Add(1)
			defer running.Add(-1)
			return readTaking(ctx, time.Minute)
		})
		for _, name := range []string{"a", "b", "c", "d", "e"} {
			go func() { _, _ = stageWithin(t, 3*time.Second, fakeStagedSource("/media/"+name+".mkv")) }()
		}
		time.Sleep(stageSubtitleTimeout - time.Second) //nolint:forbidigo // Fake clock inside the synctest bubble.
		if n := running.Load(); n != 5 {
			t.Fatalf("%d reads within a start's budget, want all 5", n)
		}
		time.Sleep(2 * time.Second) //nolint:forbidigo // Fake clock inside the synctest bubble.
		if n := running.Load(); n != maxLongStagedReads {
			t.Fatalf("%d reads past a start's budget, want %d", n, maxLongStagedReads)
		}
		time.Sleep(time.Minute) //nolint:forbidigo // Fake clock inside the synctest bubble.
		if n := len(longStagedReads); n != 0 {
			t.Fatalf("%d long-read slots held after every read ended", n)
		}
	})
}

// A start refused a read slot asks again only while it waits itself.
func TestStagedTrackReadAsksForASlotWhileItsStartWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var tries atomic.Int32
		slotFrees := time.Now().Add(5 * time.Second)
		fakeStagedReads(t, func(context.Context, stagedSubtitleSource) ([]embeddedsub.Packet, error) {
			tries.Add(1)
			if time.Now().Before(slotFrees) {
				return nil, embeddedsub.ErrReadBusy
			}
			return stagedTestPackets, nil
		})
		src := fakeStagedSource("/media/show/S01E02.mkv")
		if _, err := stageWithin(t, 2*time.Second, src); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("start = %v, want its budget to run out", err)
		}
		left := tries.Load()
		time.Sleep(2 * time.Second) //nolint:forbidigo // Fake clock inside the synctest bubble.
		if n := tries.Load(); n != left {
			t.Fatalf("slot asked for %d more times after the start gave up", n-left)
		}
		if got, err := stageWithin(t, 10*time.Second, src); err != nil || len(got) != 1 {
			t.Fatalf("a start with time left = %d packets, %v; want the read once a slot frees", len(got), err)
		}
	})
}

// Kept packets aren't used for a file that changed after its index was read.
func TestStagedTrackReadSkipsKeptPacketsOfAChangedSource(t *testing.T) {
	changed := false
	fakeStagedReads(t, func(context.Context, stagedSubtitleSource) ([]embeddedsub.Packet, error) {
		if changed {
			return nil, embeddedsub.ErrFileChanged
		}
		return stagedTestPackets, nil
	})
	stagedSourceMatches = func(context.Context, string, *embeddedsub.Index) bool { return !changed }
	src := fakeStagedSource("/media/show/S01E03.mkv")
	if _, err := readStagedSubtitlePackets(t.Context(), src); err != nil {
		t.Fatal(err)
	}
	changed = true
	if _, err := readStagedSubtitlePackets(t.Context(), src); !errors.Is(err, embeddedsub.ErrFileChanged) {
		t.Fatalf("changed source = %v, want ErrFileChanged", err)
	}
}

// slowBurnInSource is a Matroska file whose timestamps start at 5 seconds,
// with two ASS tracks.
func slowBurnInSource(t *testing.T, ffmpeg string) string {
	t.Helper()
	first := relayedTestSource(t, ffmpeg)
	ass := filepath.Join(t.TempDir(), "second.ass")
	if err := os.WriteFile(ass, bytes.ReplaceAll([]byte(burnInTestASS), []byte(" line"), []byte(" sign")), 0o600); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "slow.mkv")
	if out, err := exec.Command(ffmpeg, "-nostdin", "-v", "error", "-i", first, "-i", ass, "-map", "0:v", "-map", "0:a",
		"-map", "0:s", "-map", "1:s", "-map", "0:t", "-c", "copy", "-output_ts_offset", "5", src).CombinedOutput(); err != nil {
		t.Fatalf("make the slow source: %v: %s", err, out)
	}
	return src
}

// On storage whose small reads are slow, staging takes the track from one
// sequential copy: the same staged file as through the index, kept for the
// next start.
func TestStageBurnInSubtitleCopiesTheTrackFromSlowStorageRealFFmpeg(t *testing.T) {
	if testing.Short() {
		t.Skip("real FFmpeg integration test")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	src := slowBurnInSource(t, ffmpeg)
	byIndex := readStagedSubtitleTrack
	stage := func(track int) ([]byte, error) {
		opts := burnInTestOpts(t, ffmpeg, src)
		opts.SubtitleTrackIndex = track
		staged, err := stageBurnInSubtitle(t.Context(), opts)
		if err != nil {
			return nil, err
		}
		return os.ReadFile(staged.trackPath)
	}
	for track, text := range []string{"First line", "First sign"} {
		fakeStagedReads(t, byIndex)
		want, err := stage(track)
		if err != nil || !bytes.Contains(want, []byte(text)) {
			t.Fatalf("track %d through the index: %v, want %q in it", track, err, text)
		}
		var reads atomic.Int32
		fakeStagedReads(t, func(context.Context, stagedSubtitleSource) ([]embeddedsub.Packet, error) {
			reads.Add(1)
			return nil, embeddedsub.ErrSlowReads
		})
		for range 2 {
			if got, err := stage(track); err != nil || !bytes.Equal(got, want) {
				t.Fatalf("track %d from slow storage: %v, %d bytes; want the index's %d", track, err, len(got), len(want))
			}
		}
		if n := reads.Load(); n != 1 {
			t.Fatalf("slow source read %d times for two starts, want once", n)
		}
	}

	// With every long-read slot taken, the start falls back as it did.
	for range maxLongStagedReads {
		longStagedReads <- struct{}{}
	}
	t.Cleanup(func() {
		for range maxLongStagedReads {
			<-longStagedReads
		}
	})
	stagedSubtitlePackets = newStagedPacketCache(stagedPacketsMaxBytes, stagedPacketsTTL, time.Now)
	if _, err := stage(0); !errors.Is(err, embeddedsub.ErrSlowReads) {
		t.Fatalf("staging without a slot = %v, want ErrSlowReads", err)
	}
}

// A source whose reads start failing partway leaves a copy that ends early,
// and FFmpeg still exits 0 for it. Keeping that copy would stop the subtitles
// partway on every retry, so the copy fails instead.
func TestCopyStagedTrackRefusesACutOffCopyRealFFmpeg(t *testing.T) {
	if testing.Short() {
		t.Skip("real FFmpeg integration test")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	const cues = 60
	dir := t.TempDir()
	var srt bytes.Buffer
	for i := range cues {
		fmt.Fprintf(&srt, "%d\n00:00:%02d,000 --> 00:00:%02d,900\nLine %d\n\n", i+1, i, i, i)
	}
	subs, src := filepath.Join(dir, "lines.srt"), filepath.Join(dir, "source.mkv")
	if err := os.WriteFile(subs, srt.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(ffmpeg, "-nostdin", "-v", "error", "-f", "lavfi", "-i", "nullsrc=s=640x360:r=10:d=60,noise=alls=60:allf=t",
		"-i", subs, "-c:v", "mpeg4", "-q:v", "4", "-c:s", "srt", src).CombinedOutput(); err != nil {
		t.Fatalf("make the source: %v: %s", err, out)
	}
	media, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := embeddedsub.ReadIndex(t.Context(), src)
	if err != nil {
		t.Fatal(err)
	}
	// FFmpeg reads the source from a server that drops the connection halfway,
	// which it sees as the read error a failing disk or mount gives.
	var failing atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !failing.Load() {
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(media))
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(media)))
		_, _ = w.Write(media[:len(media)/2])
		panic(http.ErrAbortHandler)
	}))
	defer server.Close()
	wrapper := filepath.Join(dir, "ffmpeg")
	script := fmt.Sprintf(`#!/bin/sh
for arg do
	shift
	case "$arg" in
	file) arg=file,http,tcp ;;
	%q) arg=%q ;;
	esac
	set -- "$@" "$arg"
done
exec %q "$@"
`, src, server.URL, ffmpeg)
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	source := stagedSubtitleSource{path: src, idx: idx, track: &idx.Tracks[0], ffmpegPath: wrapper}
	if packets, err := copyStagedTrack(t.Context(), source); err != nil || len(packets) != cues {
		t.Fatalf("copy of a readable source = %d packets, %v; want %d", len(packets), err, cues)
	}
	failing.Store(true)
	if packets, err := copyStagedTrack(t.Context(), source); err == nil {
		t.Fatalf("copy of a source that fails halfway kept %d of %d packets, want an error", len(packets), cues)
	}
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
