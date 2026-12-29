package playback

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestForwardRestartPrunesPreservedRangeBeforeFreshWindowFills(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-time.Minute)
	opts := TranscodeOpts{
		SessionID:               "partial-restart-window-test",
		SegmentDuration:         2,
		SegmentRetentionSeconds: 10,
		StartSegmentNumber:      100,
	}
	for _, segment := range []int{90, 96, 97, 99, 100, 101, 102} {
		writePrunerTestFile(t, filepath.Join(dir, segmentFilename(segment, opts)), []byte("segment"), old)
	}
	session := &TranscodeSession{
		opts:                 opts,
		outputDir:            dir,
		lastPruneFloor:       90,
		lastPruneHighWater:   opts.StartSegmentNumber - 1,
		lastRequestedSegment: opts.StartSegmentNumber,
		lastCompletedSegment: opts.StartSegmentNumber - 1,
		pruneBeforeStart:     true,
	}

	// Only three replacement segments have been consumed, so the configured
	// five-segment back buffer still reaches into the preserved generation.
	// Files older than that partial window should be reclaimed immediately.
	session.ReportSegmentDownloaded(opts.StartSegmentNumber + 2)
	waitForPrunerFileMissing(t, filepath.Join(dir, segmentFilename(96, opts)))
	waitForPrunePass(t, session, 97)

	for _, segment := range []int{90, 96} {
		assertPrunerFileMissing(t, filepath.Join(dir, segmentFilename(segment, opts)))
	}
	for _, segment := range []int{97, 99, 100, 101, 102} {
		assertPrunerFileExists(t, filepath.Join(dir, segmentFilename(segment, opts)))
	}
	session.mu.Lock()
	pruneBeforeStart := session.pruneBeforeStart
	session.mu.Unlock()
	if !pruneBeforeStart {
		t.Fatal("partial replacement window discarded the remaining preserved back buffer")
	}
}

func TestCopyRetentionUsesManifestDurations(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-time.Minute)
	opts := TranscodeOpts{
		SessionID:               "copy-duration-test",
		SourceVideoCodec:        "h264",
		TargetCodecVideo:        "copy",
		SegmentDuration:         2,
		SegmentRetentionSeconds: 10,
	}
	manifest := strings.Join([]string{
		"#EXTM3U",
		"#EXT-X-VERSION:7",
		"#EXT-X-MEDIA-SEQUENCE:8",
		"#EXTINF:1.0,",
		"seg_00008.m4s",
		"#EXTINF:2.0,",
		"seg_00009.m4s",
		"#EXTINF:3.0,",
		"seg_00010.m4s",
		"#EXTINF:4.0,",
		"seg_00011.m4s",
		"#EXTINF:5.0,",
		"seg_00012.m4s",
		"#EXTINF:6.0,",
		"seg_00013.m4s",
		"#EXTINF:7.0,",
		"seg_00014.m4s",
		"#EXTINF:8.0,",
		"seg_00015.m4s",
		"",
	}, "\n")
	writePrunerTestFile(t, filepath.Join(dir, "stream.m3u8"), []byte(manifest), old)
	for segment := 8; segment <= 15; segment++ {
		writePrunerTestFile(t, filepath.Join(dir, segmentFilename(segment, opts)), []byte("segment"), old)
	}

	session := &TranscodeSession{
		opts:                 opts,
		outputDir:            dir,
		lastPruneFloor:       -1,
		lastRequestedSegment: 0,
	}
	session.ReportSegmentDownloaded(15)
	waitForPrunerFileMissing(t, filepath.Join(dir, segmentFilename(12, opts)))
	t.Cleanup(func() {
		session.mu.Lock()
		session.segmentGeneration++
		session.segmentPruneRunning = false
		session.mu.Unlock()
	})

	assertPrunerFileExists(t, filepath.Join(dir, segmentFilename(13, opts)))
	assertPrunerFileExists(t, filepath.Join(dir, segmentFilename(14, opts)))
	assertPrunerFileExists(t, filepath.Join(dir, segmentFilename(15, opts)))
}

func TestGenerationTokenRejectsPriorSessionIncarnation(t *testing.T) {
	oldDir := t.TempDir()
	newDir := t.TempDir()
	const name = "seg_00007.ts"
	writePrunerTestFile(t, filepath.Join(oldDir, name), []byte("old segment"), time.Now())
	writePrunerTestFile(t, filepath.Join(newDir, name), []byte("new segment"), time.Now())

	oldSession := &TranscodeSession{outputDir: oldDir}
	oldLease, err := oldSession.OpenSegment(name)
	if err != nil {
		t.Fatalf("open old segment: %v", err)
	}
	defer func() { _ = oldLease.Close() }()

	newSession := &TranscodeSession{outputDir: newDir}
	newLease, err := newSession.OpenSegment(name)
	if err != nil {
		t.Fatalf("open new segment: %v", err)
	}
	defer func() { _ = newLease.Close() }()
	if oldLease.Generation != newLease.Generation {
		t.Fatalf("numeric generations differ: old=%d new=%d; test requires restart collision", oldLease.Generation, newLease.Generation)
	}
	if oldLease.GenerationToken == newLease.GenerationToken {
		t.Fatal("separate session objects reused an opaque generation token")
	}

	newSession.ReportSegmentDownloadedForGenerationToken(7, oldLease.GenerationToken)
	if got := newSession.LastRequestedSegment(); got != 0 {
		t.Fatalf("prior-session token advanced replacement to %d", got)
	}
	newSession.ReportSegmentDownloadedForGenerationToken(7, newLease.GenerationToken)
	if got := newSession.LastRequestedSegment(); got != 7 {
		t.Fatalf("current token advanced replacement to %d, want 7", got)
	}
}

func writePrunerTestFile(t *testing.T, path string, contents []byte, modTime time.Time) {
	t.Helper()
	if err := os.WriteFile(path, contents, 0o600); err != nil {
		t.Fatalf("write %s: %v", filepath.Base(path), err)
	}
	if err := os.Chtimes(path, modTime, modTime); err != nil {
		t.Fatalf("set times for %s: %v", filepath.Base(path), err)
	}
}

func waitForPrunePass(t *testing.T, session *TranscodeSession, wantFloor int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		session.mu.Lock()
		running := session.segmentPruneRunning
		floor := session.lastPruneFloor
		session.mu.Unlock()
		if !running && floor >= wantFloor {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("segment prune pass did not finish")
}

func waitForPrunerFileMissing(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("expected %s to be removed", filepath.Base(path))
}

func assertPrunerFileExists(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("expected %s to exist: %v", filepath.Base(path), err)
	}
}

func assertPrunerFileMissing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expected %s to be removed, stat error = %v", filepath.Base(path), err)
	}
}
