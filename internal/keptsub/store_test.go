package keptsub

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/embeddedsub"
	"github.com/Silo-Server/silo-server/internal/playback"
)

func TestCopiedFrameCountOnlyAllowsDialogueRead(t *testing.T) {
	ffmpeg := requireFFmpeg(t)
	// Only the first track has evidence FFmpeg copied the count from a previous muxer.
	path, file := fixtureFile(t, ffmpeg, true,
		"-metadata:s:s:0", "NUMBER_OF_FRAMES=9", "-metadata:s:s:0", "_STATISTICS_WRITING_APP=mkvmerge v82.0",
		"-metadata:s:s:1", "NUMBER_OF_FRAMES=9")
	ref := *playback.EmbeddedSubtitleRefFor(file, 0)
	reader := NewIndexReader(func() string { return ffmpeg })
	in, err := reader.ReadText(t.Context(), path, ref)
	if err != nil {
		t.Fatal(err)
	}
	if len(in.Packets) != 3 {
		t.Errorf("dialogue got %d packets, want 3", len(in.Packets))
	}
	other := *playback.EmbeddedSubtitleRefFor(file, 1)
	if _, err := reader.ReadText(t.Context(), path, other); !errors.Is(err, embeddedsub.ErrIncompleteCues) {
		t.Errorf("unexplained count mismatch: %v", err)
	}

	// The same cached index cannot vouch for a whole copy or an HLS window.
	store, _, _ := newTestStore(t, ffmpeg)
	if _, err := store.WholeTrack(t.Context(), path, ref); !errors.Is(err, embeddedsub.ErrIncompleteCues) {
		t.Errorf("whole track: got %v, want ErrIncompleteCues", err)
	}
	indexed, err := playback.CueIndexedSubtitleTracks(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	if indexed.Tracks[2] {
		t.Error("offered a mismatched track for on-demand HLS")
	}
}

func TestKeptTrackFollowsTheSourceVersion(t *testing.T) {
	ffmpeg := requireFFmpeg(t)
	path, file := fixtureFile(t, ffmpeg, true)
	s, repo, blobs := newTestStore(t, ffmpeg)
	ref := *playback.EmbeddedSubtitleRefFor(file, 0)
	if _, err := s.WholeTrack(t.Context(), path, ref); err != nil {
		t.Fatal(err)
	}
	first, _ := repo.Track(t.Context(), file.ID, 1)

	// The file changes: the kept track is stale, so a window reads the
	// source and the next whole-track request reads it again.
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Window(t.Context(), path, ref, 0, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if puts, _ := repo.counts(); puts != 1 {
		t.Fatal("a window kept the track")
	}
	if _, err := s.WholeTrack(t.Context(), path, ref); err != nil {
		t.Fatal(err)
	}
	second, _ := repo.Track(t.Context(), file.ID, 1)
	if second.SourceModTime != later.UnixNano() || second.SourceModTime == first.SourceModTime {
		t.Fatalf("kept row after the change = %+v", second)
	}

	// A row whose object is gone is read again.
	delete(blobs.objects, second.BlobKey)
	if err := os.RemoveAll(s.mirrorDir()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WholeTrack(t.Context(), path, ref); err != nil {
		t.Fatal(err)
	}
	if puts, _ := repo.counts(); puts != 3 || blobs.objects[second.BlobKey] == nil {
		t.Fatalf("missing object: %d keeps", puts)
	}

	// A track the catalog describes differently isn't this one.
	other := ref
	other.ContainerTrackID = "9"
	if _, err := s.WholeTrack(t.Context(), path, other); !errors.Is(err, embeddedsub.ErrTrackNotFound) {
		t.Fatalf("another track id: %v", err)
	}
}

func TestConcurrentRequestsShareOneRead(t *testing.T) {
	ffmpeg := requireFFmpeg(t)
	path, file := fixtureFile(t, ffmpeg, true)
	s, repo, _ := newTestStore(t, ffmpeg)
	ref := *playback.EmbeddedSubtitleRefFor(file, 1)
	// Hold every request at its first lookup until all have arrived.
	const requests = 8
	var arrived sync.WaitGroup
	arrived.Add(requests)
	var once sync.Once
	release := make(chan struct{})
	repo.trackHook = func(context.Context) error {
		once.Do(func() {
			go func() {
				arrived.Wait()
				close(release)
			}()
		})
		select {
		case <-release:
		default:
			arrived.Done()
			<-release
		}
		return nil
	}
	var wg sync.WaitGroup
	for range requests {
		wg.Go(func() {
			if _, err := s.WholeTrack(t.Context(), path, ref); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if puts, claims := repo.counts(); puts != 1 || claims != 1 {
		t.Fatalf("%d requests made %d reads and %d keeps", requests, claims, puts)
	}
}

// Windows never run FFmpeg on the source: they come from the kept track,
// else from the index. A window past a sparse track's last cue is empty
// instead of a read to the end of the file (#1406).
func TestWindows(t *testing.T) {
	ffmpeg := requireFFmpeg(t)
	path, file := fixtureFile(t, ffmpeg, true)
	s, repo, _ := newTestStore(t, ffmpeg)
	forced := *playback.EmbeddedSubtitleRefFor(file, 1)
	// A window's read holds at most windowMaxBytes; past it the read
	// refuses, and the subtitle cache demuxes instead.
	overBudget := func(where string) {
		t.Helper()
		windowMaxBytes = 1
		defer func() { windowMaxBytes = embeddedsub.WindowMaxBytes }()
		if _, err := s.Window(t.Context(), path, forced, 5*time.Second, 8*time.Second); !errors.Is(err, embeddedsub.ErrTooLarge) {
			t.Fatalf("window over its budget %s: err = %v", where, err)
		}
	}
	overBudget("from the index")
	fromIndex, err := s.Window(t.Context(), path, forced, 5*time.Second, 8*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if fromIndex.Index == nil || len(fromIndex.Packets) != 1 || filepath.Clean(fromIndex.Index.Tracks[0].CodecID) != "S_TEXT/UTF8" {
		t.Fatalf("window from the index = %+v", fromIndex)
	}
	if _, err := s.WholeTrack(t.Context(), path, forced); err != nil {
		t.Fatal(err)
	}
	fromKept, err := s.Window(t.Context(), path, forced, 5*time.Second, 8*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(fromKept.Packets) != 1 || fromKept.Index.Size == fromIndex.Index.Size {
		t.Fatalf("window from the kept track = %d packets from a %d byte file", len(fromKept.Packets), fromKept.Index.Size)
	}
	overBudget("from the kept track")
	if got, want := convert(t, ffmpeg, fromKept), convert(t, ffmpeg, fromIndex); got != want || !strings.Contains(got, "Noch einer") {
		t.Fatalf("kept window %q, index window %q", got, want)
	}
	empty, err := s.Window(t.Context(), path, forced, 8*time.Second, 11*time.Second)
	if err != nil || len(empty.Packets) != 0 || convert(t, ffmpeg, empty) != "WEBVTT\n" {
		t.Fatalf("empty window: %+v, %v", empty, err)
	}
	if puts, _ := repo.counts(); puts != 1 {
		t.Fatalf("windows kept %d tracks", puts-1)
	}
	// A window open to the end reads the track whole and keeps it.
	english := *playback.EmbeddedSubtitleRefFor(file, 0)
	open, err := s.Window(t.Context(), path, english, 2500*time.Millisecond, embeddedsub.WholeTo)
	if err != nil || len(open.Packets) != 2 {
		t.Fatalf("open window: %+v, %v", open, err)
	}
	if kept, _ := repo.Track(t.Context(), file.ID, 1); kept == nil {
		t.Fatal("an open window didn't keep the track")
	}
}

// A file without cues is demuxed once; the copy that demux kept serves
// whole tracks and windows after that.
func TestDemuxedCopyServesFilesWithoutCues(t *testing.T) {
	ffmpeg := requireFFmpeg(t)
	path, file := fixtureFile(t, ffmpeg, false)
	s, repo, _ := newTestStore(t, ffmpeg)
	ref := *playback.EmbeddedSubtitleRefFor(file, 0)
	if _, err := s.WholeTrack(t.Context(), path, ref); !errors.Is(err, embeddedsub.ErrNoCues) {
		t.Fatalf("whole track without cues: %v", err)
	}
	if _, err := s.Window(t.Context(), path, ref, 0, 5*time.Second); !errors.Is(err, embeddedsub.ErrNoCues) {
		t.Fatalf("window without cues: %v", err)
	}
	demuxCopy, err := s.DemuxCopy(t.Context(), path, ref)
	if err != nil || demuxCopy.Format != "matroska" {
		t.Fatalf("demux copy = %+v, %v", demuxCopy, err)
	}
	demuxCopy.Path = filepath.Join(t.TempDir(), "kept.part-1")
	if err := os.WriteFile(demuxCopy.Path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(path)
	var served strings.Builder
	if err := playback.StreamExtractSubtitle(t.Context(), playback.StreamExtractOpts{
		InputPath: path, SourceCodec: "subrip", FFmpegPath: ffmpeg, Writer: &served,
		KeepPath: demuxCopy.Path, KeepFormat: demuxCopy.Format, KeepOffset: demuxCopy.StartTime,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.KeepDemuxed(t.Context(), path, ref, demuxCopy, info.Size(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(demuxCopy.Path); !os.IsNotExist(err) {
		t.Fatalf("the copy was copied, not moved, to the local copies: %v", err)
	}
	kept, _ := repo.Track(t.Context(), file.ID, 1)
	if kept == nil || kept.Method != MethodFFmpeg || kept.Completeness != CompletenessComplete || kept.HasOverrideTags == nil || !*kept.HasOverrideTags {
		t.Fatalf("kept row = %+v", kept)
	}
	in, err := s.WholeTrack(t.Context(), path, ref)
	if err != nil {
		t.Fatal(err)
	}
	if got := convert(t, ffmpeg, in); got != served.String() {
		t.Fatalf("kept copy converts to %q, the demux served %q", got, served.String())
	}
	window, err := s.Window(t.Context(), path, ref, 2500*time.Millisecond, 5*time.Second)
	if err != nil || len(window.Packets) != 1 {
		t.Fatalf("window from the kept copy: %+v, %v", window, err)
	}
	// A track the scanner recorded no ID for is kept by its demux too.
	noID := ref
	noID.ContainerTrackID = ""
	demuxCopy.Path = filepath.Join(t.TempDir(), "kept.part-2")
	if err := playback.StreamExtractSubtitle(t.Context(), playback.StreamExtractOpts{
		InputPath: path, SourceCodec: "subrip", FFmpegPath: ffmpeg, Writer: &strings.Builder{},
		KeepPath: demuxCopy.Path, KeepFormat: demuxCopy.Format, KeepOffset: demuxCopy.StartTime,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.KeepDemuxed(t.Context(), path, noID, demuxCopy, info.Size(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WholeTrack(t.Context(), path, noID); err != nil {
		t.Fatalf("kept track without an ID: %v", err)
	}
	// It still serves the track once the scanner records the ID.
	window, err = s.Window(t.Context(), path, ref, 2500*time.Millisecond, 5*time.Second)
	if err != nil || len(window.Packets) != 1 {
		t.Fatalf("window from the copy kept without an ID: %+v, %v", window, err)
	}
	// A copy made while the source changed is never kept.
	demuxCopy.Path = filepath.Join(t.TempDir(), "kept.part-3")
	if err := playback.StreamExtractSubtitle(t.Context(), playback.StreamExtractOpts{
		InputPath: path, SourceCodec: "subrip", FFmpegPath: ffmpeg, Writer: &strings.Builder{},
		KeepPath: demuxCopy.Path, KeepFormat: demuxCopy.Format, KeepOffset: demuxCopy.StartTime,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.KeepDemuxed(t.Context(), path, ref, demuxCopy, info.Size()+1, info.ModTime()); !errors.Is(err, errSourceChanged) {
		t.Fatalf("changed source: %v", err)
	}
}

// A request stops waiting on a slow read and demuxes instead; the read goes
// on and keeps the track for the next request.
func TestSlowReadsHandOverToTheDemux(t *testing.T) {
	ffmpeg := requireFFmpeg(t)
	path, file := fixtureFile(t, ffmpeg, true)
	s, repo, _ := newTestStore(t, ffmpeg)
	s.foregroundWait = 20 * time.Millisecond
	// The read stalls, once started, until released.
	release := make(chan struct{})
	stallStartedRead(s, release)
	ref := *playback.EmbeddedSubtitleRefFor(file, 0)
	if _, err := s.WholeTrack(t.Context(), path, ref); !errors.Is(err, errStillReading) {
		t.Fatalf("slow read: %v", err)
	}
	close(release)
	waitFor(t, "the read to keep the track", func() bool {
		tr, _ := repo.Track(t.Context(), file.ID, 1)
		return tr != nil
	})
}

// What is kept stays within a text track's cap, its file's share, and the
// store's total for its kind, past which nothing more is kept.
func TestKeptTracksStayWithinTheirBounds(t *testing.T) {
	ffmpeg := requireFFmpeg(t)
	path, file := fixtureFile(t, ffmpeg, true)
	en, de := *playback.EmbeddedSubtitleRefFor(file, 0), *playback.EmbeddedSubtitleRefFor(file, 1)

	t.Run("text track over its cap", func(t *testing.T) {
		s, repo, blobs := newTestStore(t, ffmpeg)
		s.limits.text = 16
		if _, err := s.WholeTrack(t.Context(), path, en); !errors.Is(err, embeddedsub.ErrTooLarge) {
			t.Fatalf("an oversized text track: %v, want ErrTooLarge", err)
		}
		if puts, _ := repo.counts(); puts != 0 || blobs.puts != 0 {
			t.Fatal("an oversized text track was kept")
		}
	})

	t.Run("file share and unchanged content", func(t *testing.T) {
		s, repo, blobs := newTestStore(t, ffmpeg)
		if _, err := s.WholeTrack(t.Context(), path, en); err != nil {
			t.Fatal(err)
		}
		kept, _ := repo.Track(t.Context(), file.ID, en.StreamIndex)
		// Room for less than the track: read, then refused.
		s.limits.file = kept.Bytes + 1
		if _, err := s.WholeTrack(t.Context(), path, de); !errors.Is(err, embeddedsub.ErrTooLarge) {
			t.Fatalf("a track past its file's share: %v, want ErrTooLarge", err)
		}
		// No room at all: refused before a read.
		s.limits.file = kept.Bytes
		_, claims := repo.counts()
		if _, err := s.WholeTrack(t.Context(), path, de); !errors.Is(err, embeddedsub.ErrTooLarge) {
			t.Fatalf("a track of a full file: %v, want ErrTooLarge", err)
		}
		if puts, after := repo.counts(); puts != 1 || after != claims {
			t.Fatalf("a track past its file's share was read (%d claims) or kept (%d rows)", after-claims, puts)
		}
		// The file changes but the track doesn't: read again, its row is
		// replaced and its stored object reused.
		later := time.Now().Add(time.Hour)
		if err := os.Chtimes(path, later, later); err != nil {
			t.Fatal(err)
		}
		if _, err := s.WholeTrack(t.Context(), path, en); err != nil {
			t.Fatalf("a track within its file's share: %v", err)
		}
		if puts, _ := repo.counts(); puts != 2 || blobs.puts != 1 {
			t.Fatalf("unchanged content: %d rows written, %d objects stored", puts, blobs.puts)
		}
	})

	t.Run("store total", func(t *testing.T) {
		s, repo, blobs := newTestStore(t, ffmpeg)
		refs := make([]playback.EmbeddedSubtitleRef, 3)
		for i := range refs {
			refs[i] = en
			refs[i].MediaFileID = 50 + i
		}
		if _, err := s.WholeTrack(t.Context(), path, refs[0]); err != nil {
			t.Fatal(err)
		}
		first, _ := repo.Track(t.Context(), refs[0].MediaFileID, en.StreamIndex)
		// Room for two: the node counts what it keeps itself before its
		// next count of the store, so the third isn't kept, or stored.
		s.limits.store.text = 2 * first.Bytes
		if _, err := s.WholeTrack(t.Context(), path, refs[1]); err != nil {
			t.Fatal(err)
		}
		puts, _ := repo.counts()
		if _, err := s.WholeTrack(t.Context(), path, refs[2]); !errors.Is(err, embeddedsub.ErrTooLarge) {
			t.Fatalf("a track past the store's total: %v, want ErrTooLarge", err)
		}
		if after, _ := repo.counts(); after != puts || blobs.puts != 2 {
			t.Fatalf("a track past the store's total was kept: %d rows, %d objects", after-puts, blobs.puts)
		}
		// A node that hasn't kept them counts them too, and PGS tracks have
		// their own total.
		s.totals, s.totalsAt = keptBytes{}, time.Time{}
		if err := s.room(t.Context(), refs[2].MediaFileID, 1, "subrip", 1<<30, 1, false); !errors.Is(err, embeddedsub.ErrTooLarge) {
			t.Fatalf("after a fresh count: %v, want ErrTooLarge", err)
		}
		if err := s.room(t.Context(), refs[2].MediaFileID, 1, "hdmv_pgs_subtitle", 1<<30, first.Bytes, false); err != nil {
			t.Fatalf("a PGS track with the text total full: %v", err)
		}
	})
}
