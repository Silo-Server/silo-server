package tonemap

import (
	"context"
	"errors"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// TestSourceRevisionRoundTripAndPathValidation verifies encoded revisions retain stable filesystem facts.
func TestSourceRevisionRoundTripAndPathValidation(t *testing.T) {
	path := t.TempDir() + "/source.mkv"
	if err := os.WriteFile(path, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	modified := normalizeRevisionTime(info.ModTime())
	probed := time.Now().UTC()
	file := &models.MediaFile{
		ID: 42, FileSize: info.Size(), FileModifiedAt: &modified, FileHash: "hash", ProbeUpdatedAt: &probed,
		VideoTracks: []models.VideoTrack{{
			Codec: "hevc", Profile: "Main 10", BitDepth: 10, PixelFormat: "yuv420p10le",
			DVProfile: 7, DVBLCompatID: 6, DVConfigPresent: true, DVBLCompatIDPresent: true, DVBLPresent: true, DVRPUPresent: true,
			ColorRange: "tv", ColorPrimaries: "bt2020", ColorTransfer: "smpte2084", ColorSpace: "bt2020nc",
		}},
	}
	revision := RevisionForFile(file)
	if !revision.Stable() {
		t.Fatalf("revision = %#v, want stable", revision)
	}
	decoded, err := DecodeSourceRevision(revision.Encode())
	if err != nil || decoded != revision {
		t.Fatalf("round trip = %#v, %v; want %#v", decoded, err, revision)
	}
	if err := revision.ValidatePath(t.Context(), path); err != nil {
		t.Fatalf("ValidatePath(original) = %v", err)
	}
	if err := os.WriteFile(path, []byte("replaced"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime().Add(time.Second), info.ModTime().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := revision.ValidatePath(t.Context(), path); err == nil {
		t.Fatal("ValidatePath accepted replacement bytes")
	}
}

func TestValidatePathRejectsReplacementWithPreservedSizeAndModTime(t *testing.T) {
	path := t.TempDir() + "/source.mkv"
	original := make([]byte, 128*1024)
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	revision := SourceRevision{
		MediaFileID:          42,
		FileSize:             info.Size(),
		FileModifiedUnixNano: normalizeRevisionTime(info.ModTime()).UnixNano(),
		// The OpenSubtitles hash of an all-zero 128 KiB file is its size.
		FileHash: "0000000000020000",
	}
	replacement := make([]byte, len(original))
	replacement[0] = 1
	if err := os.WriteFile(path, replacement, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}

	if err := revision.ValidatePath(t.Context(), path); err == nil {
		t.Fatal("ValidatePath accepted replacement bytes with preserved size and modification time")
	}
}

func TestValidatePathCachesOpenSubtitlesHashAndDetectsInPlaceReplacement(t *testing.T) {
	resetOpenSubtitlesHashCacheForTest()
	t.Cleanup(resetOpenSubtitlesHashCacheForTest)

	var reads atomic.Int32
	prevReader := openSubtitlesHashReader
	openSubtitlesHashReader = func(ctx context.Context, path string, size int64) (string, error) {
		reads.Add(1)
		return prevReader(ctx, path, size)
	}
	t.Cleanup(func() { openSubtitlesHashReader = prevReader })

	path := t.TempDir() + "/source.mkv"
	original := make([]byte, 128*1024)
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	revision := SourceRevision{
		MediaFileID:          42,
		FileSize:             info.Size(),
		FileModifiedUnixNano: normalizeRevisionTime(info.ModTime()).UnixNano(),
		FileHash:             "0000000000020000",
	}

	if err := revision.ValidatePath(t.Context(), path); err != nil {
		t.Fatalf("first ValidatePath() = %v", err)
	}
	if err := revision.ValidatePath(t.Context(), path); err != nil {
		t.Fatalf("second ValidatePath() = %v", err)
	}
	if got := reads.Load(); got != 1 {
		t.Fatalf("OpenSubtitles hash reads = %d, want 1 (cached on repeat)", got)
	}

	// Even when replaced in place with preserved size and mtime, ctime changes
	// on Linux/macOS and invalidates the cached hash.
	replacement := make([]byte, len(original))
	replacement[0] = 1
	if err := os.WriteFile(path, replacement, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := revision.ValidatePath(t.Context(), path); !errors.Is(err, ErrSourceRevisionChanged) {
		t.Fatalf("ValidatePath after replacement = %v, want ErrSourceRevisionChanged", err)
	}
}

func TestValidateLivePrimaryVideoTrackRequiresExactFrozenSignature(t *testing.T) {
	track := models.VideoTrack{
		Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160,
		FrameRate: "23.976", DVProfile: 7, DVLevel: 6, DVBLCompatID: 6,
		DVConfigPresent: true, DVBLCompatIDPresent: true, DVBLPresent: true, DVRPUPresent: true,
		ColorRange: "tv", ColorPrimaries: "bt2020", ColorTransfer: "smpte2084", ColorSpace: "bt2020nc",
		BitDepth: 10, PixelFormat: "yuv420p10le",
	}
	frozen := RevisionForFile(&models.MediaFile{ID: 42, VideoTracks: []models.VideoTrack{track}})
	if err := ValidateLivePrimaryVideoTrack(frozen, track); err != nil {
		t.Fatalf("matching live track rejected: %v", err)
	}

	mutations := []struct {
		name   string
		mutate func(*models.VideoTrack)
	}{
		{name: "codec profile", mutate: func(track *models.VideoTrack) { track.Profile = "Main" }},
		{name: "bit depth", mutate: func(track *models.VideoTrack) { track.BitDepth = 8 }},
		{name: "PQ to HLG", mutate: func(track *models.VideoTrack) { track.ColorTransfer = "arib-std-b67" }},
		{name: "color primaries", mutate: func(track *models.VideoTrack) { track.ColorPrimaries = "bt709" }},
		{name: "color space", mutate: func(track *models.VideoTrack) { track.ColorSpace = "bt709" }},
		{name: "Dolby Vision profile", mutate: func(track *models.VideoTrack) { track.DVProfile = 8 }},
		{name: "Dolby Vision provenance", mutate: func(track *models.VideoTrack) { track.DVRPUPresent = false }},
		{name: "Dolby Vision enhancement layer presence", mutate: func(track *models.VideoTrack) { track.DVELPresent = true }},
	}
	for _, tt := range mutations {
		t.Run(tt.name, func(t *testing.T) {
			live := track
			tt.mutate(&live)
			if err := ValidateLivePrimaryVideoTrack(frozen, live); !errors.Is(err, ErrSourceRevisionChanged) {
				t.Fatalf("ValidateLivePrimaryVideoTrack() error = %v, want ErrSourceRevisionChanged", err)
			}
		})
	}
}
