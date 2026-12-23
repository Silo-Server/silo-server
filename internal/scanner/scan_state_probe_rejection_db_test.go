package scanner

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// TestRescanKeepsProbeFactsOfARejectedUnchangedFileDB covers a row probed
// before rejections were tracked: it keeps old probe facts without
// probe_updated_at, and ffprobe now rejects it. A rescan for a new subtitle
// sidecar probes it again and fails; that must record the subtitle without
// overwriting the probe facts the row still has.
func TestRescanKeepsProbeFactsOfARejectedUnchangedFileDB(t *testing.T) {
	pool := newScannerTestPool(t)
	ctx := t.Context()
	root := t.TempDir()
	folderID := seedDeadRootTestFolder(t, pool, "movies", fmt.Sprintf("rejected-legacy-%d", time.Now().UnixNano()))
	folder := &models.MediaFolder{ID: folderID, Type: "movies", Paths: []string{root}}
	moviePath := filepath.Join(root, "Legacy Movie (2020).mkv")
	if err := os.WriteFile(moviePath, []byte("not a video"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(moviePath)
	if err != nil {
		t.Fatal(err)
	}
	modifiedAt := info.ModTime().UTC()
	rejectedAt := time.Now().UTC()
	repo := NewFileRepository(pool)
	if _, err := repo.Upsert(ctx, models.MediaFile{
		MediaFolderID:     folderID,
		FilePath:          moviePath,
		FileSize:          info.Size(),
		FileModifiedAt:    &modifiedAt,
		CodecVideo:        "h264",
		Container:         "matroska",
		Duration:          5400,
		ProbeFailedAt:     &rejectedAt,
		SubtitleTracks:    []models.SubtitleTrack{},
		ExternalSubtitles: []models.ExternalSubtitle{},
	}); err != nil {
		t.Fatalf("seed rejected legacy file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "Legacy Movie (2020).en.srt"), []byte("1\n00:00:01,000 --> 00:00:02,000\nHello\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	s := NewScanner(repo, writeRejectingFFprobe(t), nil, 1, false, 0)
	if _, err := s.ScanFolder(ctx, folder); err != nil {
		t.Fatalf("rescan: %v", err)
	}

	stored, err := repo.GetByPath(ctx, moviePath)
	if err != nil {
		t.Fatalf("GetByPath: %v", err)
	}
	if stored.CodecVideo != "h264" || stored.Container != "matroska" || stored.Duration != 5400 {
		t.Fatalf("probe facts after rescan = %q %q %d, want h264 matroska 5400", stored.CodecVideo, stored.Container, stored.Duration)
	}
	if len(stored.ExternalSubtitles) != 1 {
		t.Fatalf("external subtitles after rescan = %+v, want the new sidecar", stored.ExternalSubtitles)
	}
	if stored.ProbeFailedAt == nil || stored.ProbeUpdatedAt != nil {
		t.Fatalf("probe state after rescan: failed=%v updated=%v, want the rejection kept", stored.ProbeFailedAt, stored.ProbeUpdatedAt)
	}
}
