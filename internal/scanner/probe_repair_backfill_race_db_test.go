package scanner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
)

func TestPlaybackProbeRepairPreservesConcurrentBackfillDB(t *testing.T) {
	pool := newScannerTestPool(t)
	repo := NewFileRepository(pool)

	t.Run("preserves concurrent HDR10+ and frame color range backfill", func(t *testing.T) {
		testProbeRepairPreservesHDR10PlusBackfill(t, pool, repo)
	})
	t.Run("waits for uncommitted backfill writer before reconciling", func(t *testing.T) {
		testProbeRepairWaitsForUncommittedBackfill(t, pool, repo)
	})
	t.Run("keeps a title match, sidecars and a missing mark written while probing", func(t *testing.T) {
		testProbeRepairKeepsOtherColumns(t, pool, repo)
	})
	t.Run("keeps a repair another server finished first", func(t *testing.T) {
		testProbeRepairKeepsFinishedRepair(t, pool, repo)
	})
	t.Run("abandons stale write when file revision changes concurrently", func(t *testing.T) {
		testProbeRepairAbandonsStaleRevisionWrite(t, pool, repo)
	})
	t.Run("does not carry frame metadata when primary video stream changes", func(t *testing.T) {
		testProbeRepairSkipsFrameCarryOnStreamChange(t, pool, repo)
	})
	t.Run("gives a replaced file's row the replacement's identity", func(t *testing.T) {
		testProbeRepairOfReplacedFile(t, pool, repo)
	})
	t.Run("repairs missing metadata when there is no concurrent write", func(t *testing.T) {
		testProbeRepairNormalWithoutConcurrentWrite(t, pool, repo)
	})
}

func seedRepairRaceFile(t *testing.T, pool *pgxpool.Pool, repo *FileRepository, prefix, name, tracks string) (int, string, *models.MediaFile) {
	t.Helper()
	ctx := context.Background()
	folderID := seedDeadRootTestFolder(t, pool, "movies", fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano()))
	filePath := t.TempDir() + "/" + name
	fileID, _ := insertHDR10PlusBackfillRow(t, ctx, pool, folderID, filePath, tracks)
	if _, err := pool.Exec(ctx, `UPDATE media_files SET duration = 3600, resolution = '2160p', codec_audio = 'eac3' WHERE id = $1`, fileID); err != nil {
		t.Fatalf("seed media file fields: %v", err)
	}
	initial, err := repo.GetByID(ctx, fileID)
	if err != nil {
		t.Fatalf("read initial row: %v", err)
	}
	if !NeedsCriticalProbeRepair(initial) {
		t.Fatal("seeded row must require critical probe repair")
	}
	return fileID, filePath, initial
}

type repairRaceOutcome struct {
	file *models.MediaFile
	err  error
}

func startPausedProbeRepair(t *testing.T, repo *FileRepository, initial *models.MediaFile, probe *ProbeData) (chan struct{}, <-chan repairRaceOutcome) {
	t.Helper()
	probeStarted := make(chan struct{})
	releaseProbe := make(chan struct{})
	var startOnce sync.Once // a file replaced meanwhile is probed again
	ensurer := NewPlaybackProbeEnsurer(repo, "ffprobe", "", 5*time.Second)
	ensurer.probeFile = func(probeCtx context.Context, _, _ string) (*ProbeData, error) {
		startOnce.Do(func() { close(probeStarted) })
		select {
		case <-releaseProbe:
			return probe, nil
		case <-probeCtx.Done():
			return nil, probeCtx.Err()
		}
	}

	done := make(chan repairRaceOutcome, 1)
	go func() {
		repaired, err := ensurer.EnsureProbeOnly(context.Background(), initial)
		done <- repairRaceOutcome{file: repaired, err: err}
	}()

	select {
	case <-probeStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("probe repair did not start")
	}
	return releaseProbe, done
}

func testProbeRepairPreservesHDR10PlusBackfill(t *testing.T, pool *pgxpool.Pool, repo *FileRepository) {
	ctx := context.Background()
	tracks := `[{"codec":"hevc","profile":"Main 10","level":153,"width":3840,"height":2160,"frame_rate":"24000/1001","color_primaries":"bt2020","color_transfer":"smpte2084","color_space":"bt2020nc","bit_depth":10,"pixel_format":"yuv420p10le","video_range":"HDR","video_range_type":"HDR10"}]`
	fileID, filePath, initial := seedRepairRaceFile(t, pool, repo, "probe-repair-backfill", "hdr10plus-race.mkv", tracks)

	probe := &ProbeData{
		Container: "mkv", CodecVideo: "hevc", CodecAudio: "eac3", Resolution: "2160p", AudioChannels: 6, HDR: true, Duration: 3600,
		VideoTracks: []VideoTrackInfo{{
			Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160, FrameRate: "24000/1001",
			ColorRange: "tv", ColorPrimaries: "bt2020", ColorTransfer: "smpte2084", ColorSpace: "bt2020nc",
			BitDepth: 10, PixelFormat: "yuv420p10le", VideoRange: "HDR", VideoRangeType: "HDR10", HDR10PlusUnchecked: true,
		}},
		AudioTracks: []AudioTrackInfo{{Codec: "eac3", Channels: 6}},
		Chapters:    []ChapterInfo{{Index: 0, Title: "Opening", StartSeconds: 0, EndSeconds: 60, Source: "embedded"}},
	}
	releaseProbe, done := startPausedProbeRepair(t, repo, initial, probe)

	backfiller := NewHDR10PlusBackfiller(repo, "ffprobe")
	backfiller.readFrame = func(_ context.Context, _, path, _ string) (firstVideoFrame, error) {
		if path != filePath {
			return firstVideoFrame{}, errors.New("not this test's file")
		}
		return firstVideoFrame{
			SideData:   []ffprobeSideData{{SideDataType: "HDR Dynamic Metadata SMPTE2094-40 (HDR10+)"}},
			ColorRange: "pc",
		}, nil
	}
	if _, err := backfiller.Run(ctx, nil); err != nil {
		close(releaseProbe)
		t.Fatalf("backfill run: %v", err)
	}

	close(releaseProbe)
	res := <-done
	if res.err != nil {
		t.Fatalf("EnsureProbeOnly: %v", res.err)
	}
	stored, err := repo.GetByID(ctx, fileID)
	if err != nil {
		t.Fatalf("read stored row: %v", err)
	}
	for name, got := range map[string]*models.MediaFile{"returned": res.file, "stored": stored} {
		vt := got.VideoTracks[0]
		if vt.ColorRange != "tv" {
			t.Fatalf("%s ColorRange = %q, want tv", name, vt.ColorRange)
		}
		if vt.HDR10PlusUnchecked || !vt.HDR10Plus || vt.VideoRangeType != "HDR10Plus" {
			t.Fatalf("%s HDR10+ lost: unchecked=%v hdr10plus=%v rangeType=%q", name, vt.HDR10PlusUnchecked, vt.HDR10Plus, vt.VideoRangeType)
		}
		if vt.FrameColorRange != "pc" {
			t.Fatalf("%s FrameColorRange = %q, want pc", name, vt.FrameColorRange)
		}
	}
}

// repairableTracks lacks the color range that repairableProbe fills in.
const repairableTracks = `[{"codec":"hevc","width":3840,"height":2160,"color_transfer":"smpte2084","video_range":"HDR","video_range_type":"HDR10"}]`

func repairableProbe(bitrate int) *ProbeData {
	return &ProbeData{
		Container: "mkv", CodecVideo: "hevc", CodecAudio: "eac3", Resolution: "2160p", Duration: 3600, Bitrate: bitrate,
		VideoTracks: []VideoTrackInfo{{
			Codec: "hevc", Width: 3840, Height: 2160, ColorRange: "tv", ColorTransfer: "smpte2084",
			VideoRange: "HDR", VideoRangeType: "HDR10", HDR10PlusUnchecked: true,
		}},
		AudioTracks: []AudioTrackInfo{{Codec: "eac3", Channels: 6}},
		Chapters:    []ChapterInfo{},
	}
}

func testProbeRepairKeepsOtherColumns(t *testing.T, pool *pgxpool.Pool, repo *FileRepository) {
	ctx := context.Background()
	fileID, filePath, initial := seedRepairRaceFile(t, pool, repo, "probe-repair-columns", "columns-race.mkv", repairableTracks)
	releaseProbe, done := startPausedProbeRepair(t, repo, initial, repairableProbe(1000))

	matchErr := repo.UpdateContentID(ctx, fileID, filePath, "matched-while-probing")
	_, sidecarErr := pool.Exec(ctx, `UPDATE media_files SET external_subtitles = '[{"path":"/subs/en.srt","language":"en","format":"srt"}]'::jsonb WHERE id = $1`, fileID)
	missingErr := repo.MarkMissing(ctx, fileID, filePath, time.Now())
	close(releaseProbe)
	res := <-done
	if err := errors.Join(matchErr, sidecarErr, missingErr, res.err); err != nil {
		t.Fatalf("writes while probing: %v", err)
	}
	stored, err := repo.GetByID(ctx, fileID)
	if err != nil {
		t.Fatalf("read stored row: %v", err)
	}
	if NeedsCriticalProbeRepair(stored) {
		t.Fatalf("row was not repaired: %+v", stored.VideoTracks)
	}
	if stored.ContentID != "matched-while-probing" {
		t.Errorf("content ID = %q, want the match written while probing", stored.ContentID)
	}
	if len(stored.ExternalSubtitles) != 1 || stored.ExternalSubtitles[0].Path != "/subs/en.srt" {
		t.Errorf("external subtitles = %+v, want the sidecar written while probing", stored.ExternalSubtitles)
	}
	if stored.MissingSince == nil {
		t.Error("the repair cleared a missing mark written while probing")
	}
}

func testProbeRepairKeepsFinishedRepair(t *testing.T, pool *pgxpool.Pool, repo *FileRepository) {
	ctx := context.Background()
	fileID, _, initial := seedRepairRaceFile(t, pool, repo, "probe-repair-finished", "finished-race.mkv", repairableTracks)
	releaseProbe, done := startPausedProbeRepair(t, repo, initial, repairableProbe(1000))

	other := NewPlaybackProbeEnsurer(repo, "ffprobe", "", 5*time.Second)
	other.probeFile = func(context.Context, string, string) (*ProbeData, error) { return repairableProbe(2000), nil }
	_, otherErr := other.EnsureProbeOnly(ctx, initial)
	close(releaseProbe)
	res := <-done
	if err := errors.Join(otherErr, res.err); err != nil {
		t.Fatalf("two repairs of one file: %v", err)
	}
	stored, err := repo.GetByID(ctx, fileID)
	if err != nil {
		t.Fatalf("read stored row: %v", err)
	}
	if stored.Bitrate != 2000 || res.file.Bitrate != 2000 {
		t.Fatalf("bitrate stored = %d, returned = %d; want 2000 from the repair that finished first", stored.Bitrate, res.file.Bitrate)
	}
}

func testProbeRepairAbandonsStaleRevisionWrite(t *testing.T, pool *pgxpool.Pool, repo *FileRepository) {
	ctx := context.Background()
	tracks := `[{"codec":"hevc","width":3840,"height":2160,"color_transfer":"smpte2084","video_range":"HDR","video_range_type":"HDR10"}]`
	fileID, filePath, initial := seedRepairRaceFile(t, pool, repo, "probe-repair-rev", "revision-race.mkv", tracks)

	probe := &ProbeData{
		Container: "mkv", CodecVideo: "hevc", CodecAudio: "eac3", Resolution: "2160p", Duration: 3600,
		VideoTracks: []VideoTrackInfo{{
			Codec: "hevc", Width: 3840, Height: 2160, ColorRange: "tv", ColorTransfer: "smpte2084",
			VideoRange: "HDR", VideoRangeType: "HDR10", HDR10PlusUnchecked: true,
		}},
		AudioTracks: []AudioTrackInfo{{Codec: "eac3", Channels: 6}},
		Chapters:    []ChapterInfo{},
	}
	releaseProbe, done := startPausedProbeRepair(t, repo, initial, probe)

	newMtime := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	if err := os.WriteFile(filePath, make([]byte, 2000), 0o600); err != nil {
		close(releaseProbe)
		t.Fatal(err)
	}
	// Leave color_range missing on the replacement revision so
	// NeedsCriticalProbeRepair(latest) stays true and sameProbeFileRevision is
	// the sole guard abandoning the stale write.
	if _, err := pool.Exec(ctx, `
		UPDATE media_files
		SET file_size = 2000,
		    file_modified_at = $2,
		    duration = 7200,
		    video_tracks = '[{"codec":"hevc","width":3840,"height":2160,"color_transfer":"smpte2084","hdr10_plus":true,"frame_color_range":"pc","video_range":"HDR","video_range_type":"HDR10Plus"}]'::jsonb,
		    updated_at = NOW()
		WHERE id = $1`, fileID, newMtime); err != nil {
		close(releaseProbe)
		t.Fatalf("simulate replacement file commit: %v", err)
	}

	close(releaseProbe)
	res := <-done
	if res.err != nil {
		t.Fatalf("EnsureProbeOnly: %v", res.err)
	}
	stored, err := repo.GetByID(ctx, fileID)
	if err != nil {
		t.Fatalf("read stored row: %v", err)
	}
	if stored.FileSize != 2000 || stored.Duration != 7200 || res.file.FileSize != 2000 || res.file.Duration != 7200 {
		t.Fatalf("replacement revision overwritten: stored=(%d,%d) returned=(%d,%d)", stored.FileSize, stored.Duration, res.file.FileSize, res.file.Duration)
	}
	if stored.VideoTracks[0].ColorRange != "" || !NeedsCriticalProbeRepair(stored) {
		t.Fatalf("replacement revision was modified by stale repair: color_range=%q needs_repair=%v", stored.VideoTracks[0].ColorRange, NeedsCriticalProbeRepair(stored))
	}
	if !stored.VideoTracks[0].HDR10Plus || stored.VideoTracks[0].FrameColorRange != "pc" || res.file.VideoTracks[0].ColorRange != "" {
		t.Fatalf("replacement track overwritten: stored=%+v returned=%+v", stored.VideoTracks[0], res.file.VideoTracks[0])
	}
}

func testProbeRepairSkipsFrameCarryOnStreamChange(t *testing.T, pool *pgxpool.Pool, repo *FileRepository) {
	ctx := context.Background()
	tracks := `[{"codec":"hevc","width":3840,"height":2160,"color_transfer":"smpte2084","video_range":"HDR","video_range_type":"HDR10"}]`
	fileID, _, initial := seedRepairRaceFile(t, pool, repo, "probe-repair-stream", "stream-change-race.mkv", tracks)

	probe := &ProbeData{
		Container: "mkv", CodecVideo: "hevc", CodecAudio: "eac3", Resolution: "2160p", Duration: 3600,
		VideoTracks: []VideoTrackInfo{{
			Codec: "hevc", Width: 3840, Height: 2160, ColorRange: "tv", ColorTransfer: "smpte2084",
			VideoRange: "HDR", VideoRangeType: "HDR10", HDR10PlusUnchecked: true,
		}},
		AudioTracks: []AudioTrackInfo{{Codec: "eac3", Channels: 6}},
		Chapters:    []ChapterInfo{},
	}
	releaseProbe, done := startPausedProbeRepair(t, repo, initial, probe)

	if _, err := pool.Exec(ctx, `
		UPDATE media_files
		SET video_tracks = '[{"codec":"hevc","width":1920,"height":1080,"color_transfer":"smpte2084","hdr10_plus":true,"frame_color_range":"pc","video_range":"HDR","video_range_type":"HDR10Plus"}]'::jsonb,
		    updated_at = NOW()
		WHERE id = $1`, fileID); err != nil {
		close(releaseProbe)
		t.Fatalf("simulate different stream commit: %v", err)
	}

	close(releaseProbe)
	res := <-done
	if res.err != nil {
		t.Fatalf("EnsureProbeOnly: %v", res.err)
	}
	stored, err := repo.GetByID(ctx, fileID)
	if err != nil {
		t.Fatalf("read stored row: %v", err)
	}
	// The file is the same revision, so its own probe wins over the other row.
	vt := stored.VideoTracks[0]
	if vt.Width != 3840 || vt.ColorRange != "tv" {
		t.Fatalf("repaired track = %+v, want 3840w tv", vt)
	}
	if !vt.HDR10PlusUnchecked || vt.HDR10Plus || vt.FrameColorRange != "" {
		t.Fatalf("frame metadata copied across mismatched stream: %+v", vt)
	}
}

func testProbeRepairNormalWithoutConcurrentWrite(t *testing.T, pool *pgxpool.Pool, repo *FileRepository) {
	ctx := context.Background()
	fileID, _, initial := seedRepairRaceFile(t, pool, repo, "probe-repair-normal", "normal-repair.mkv", repairableTracks)

	ensurer := NewPlaybackProbeEnsurer(repo, "ffprobe", "", 5*time.Second)
	ensurer.probeFile = func(context.Context, string, string) (*ProbeData, error) { return repairableProbe(1000), nil }
	repaired, err := ensurer.EnsureProbeOnly(ctx, initial)
	if err != nil {
		t.Fatalf("EnsureProbeOnly: %v", err)
	}
	if NeedsCriticalProbeRepair(repaired) {
		t.Fatalf("repaired row still needs critical probe repair: %+v", repaired)
	}
	stored, err := repo.GetByID(ctx, fileID)
	if err != nil {
		t.Fatalf("read stored row: %v", err)
	}
	if stored.VideoTracks[0].ColorRange != "tv" {
		t.Fatalf("stored ColorRange = %q, want tv", stored.VideoTracks[0].ColorRange)
	}
}

// The replacement has the old file's size, so only its hash shows the database
// that the old file's subtitle timing no longer applies. The next scan cannot
// show it: by then the row describes the replacement.
func testProbeRepairOfReplacedFile(t *testing.T, pool *pgxpool.Pool, repo *FileRepository) {
	ctx := context.Background()
	fileID, filePath, _ := seedRepairRaceFile(t, pool, repo, "probe-repair-replaced", "replaced.mkv", repairableTracks)
	const size = 2 * oshashMinFileSize
	media := make([]byte, size)
	if err := os.WriteFile(filePath, media, 0o600); err != nil {
		t.Fatal(err)
	}
	scannedHash, err := ComputeOSHash(filePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE media_files SET file_hash = $2, file_size = $3 WHERE id = $1`, fileID, scannedHash, size); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO downloaded_subtitles (media_file_id, provider, language, format, s3_key, timing_offset_ms)
		VALUES ($1, 'test', 'en', 'srt', $2, 1500)`, fileID, fmt.Sprintf("replaced-%d", fileID)); err != nil {
		t.Fatalf("seed corrected subtitle: %v", err)
	}
	media[0] = 1
	if err := os.WriteFile(filePath, media, 0o600); err != nil {
		t.Fatal(err)
	}
	replacementHash, err := ComputeOSHash(filePath)
	if err != nil {
		t.Fatal(err)
	}

	initial, err := repo.GetByID(ctx, fileID)
	if err != nil {
		t.Fatal(err)
	}
	ensurer := NewPlaybackProbeEnsurer(repo, "ffprobe", "", 5*time.Second)
	ensurer.probeFile = func(context.Context, string, string) (*ProbeData, error) { return repairableProbe(1000), nil }
	if _, err := ensurer.EnsureProbeOnly(ctx, initial); err != nil {
		t.Fatalf("EnsureProbeOnly: %v", err)
	}
	stored, err := repo.GetByID(ctx, fileID)
	if err != nil {
		t.Fatalf("read stored row: %v", err)
	}
	if stored.Bitrate != 1000 || stored.FileSize != size || stored.FileModifiedAt != nil || stored.FileHash != replacementHash {
		t.Fatalf("stored bitrate %d, size %d, mtime %v, hash %q; want the replacement's probe, size and hash %q and no mtime",
			stored.Bitrate, stored.FileSize, stored.FileModifiedAt, stored.FileHash, replacementHash)
	}
	var offset int
	if err := pool.QueryRow(ctx, `SELECT timing_offset_ms FROM downloaded_subtitles WHERE media_file_id = $1`, fileID).Scan(&offset); err != nil {
		t.Fatal(err)
	}
	if offset != 0 {
		t.Errorf("subtitle timing offset = %d, want the old file's correction reset", offset)
	}
}

func awaitRepairBlockedBy(t *testing.T, pool *pgxpool.Pool, holder int, done <-chan repairRaceOutcome) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case res := <-done:
			t.Fatalf("EnsureProbeOnly returned early (err=%v) before uncommitted backfill committed", res.err)
		case <-ctx.Done():
			t.Fatalf("probe repair did not block on uncommitted backfill backend %d: %v", holder, ctx.Err())
		case <-ticker.C:
		}
		var waiting bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1::int = ANY(pg_blocking_pids(pid)))`, holder).Scan(&waiting); err != nil {
			t.Fatalf("read pg_stat_activity: %v", err)
		}
		if waiting {
			return
		}
	}
}

func testProbeRepairWaitsForUncommittedBackfill(t *testing.T, pool *pgxpool.Pool, repo *FileRepository) {
	ctx := context.Background()
	tracks := `[{"codec":"hevc","profile":"Main 10","level":153,"width":3840,"height":2160,"frame_rate":"24000/1001","color_primaries":"bt2020","color_transfer":"smpte2084","color_space":"bt2020nc","bit_depth":10,"pixel_format":"yuv420p10le","video_range":"HDR","video_range_type":"HDR10"}]`
	fileID, _, initial := seedRepairRaceFile(t, pool, repo, "probe-repair-uncommitted", "uncommitted-race.mkv", tracks)

	probe := &ProbeData{
		Container: "mkv", CodecVideo: "hevc", CodecAudio: "eac3", Resolution: "2160p", AudioChannels: 6, HDR: true, Duration: 3600,
		VideoTracks: []VideoTrackInfo{{
			Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160, FrameRate: "24000/1001",
			ColorRange: "tv", ColorPrimaries: "bt2020", ColorTransfer: "smpte2084", ColorSpace: "bt2020nc",
			BitDepth: 10, PixelFormat: "yuv420p10le", VideoRange: "HDR", VideoRangeType: "HDR10", HDR10PlusUnchecked: true,
		}},
		AudioTracks: []AudioTrackInfo{{Codec: "eac3", Channels: 6}},
		Chapters:    []ChapterInfo{{Index: 0, Title: "Opening", StartSeconds: 0, EndSeconds: 60, Source: "embedded"}},
	}
	releaseProbe, done := startPausedProbeRepair(t, repo, initial, probe)

	tx, err := pool.Begin(ctx)
	if err != nil {
		close(releaseProbe)
		t.Fatalf("begin backfill tx: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	holder := int(tx.Conn().PgConn().PID())

	if _, err := tx.Exec(ctx, `
		UPDATE media_files
		SET video_tracks = jsonb_set(
			jsonb_set(jsonb_set(video_tracks, '{0,hdr10_plus}', 'true'::jsonb), '{0,video_range_type}', '"HDR10Plus"'::jsonb),
			'{0,frame_color_range}', '"pc"'::jsonb
		), updated_at = NOW()
		WHERE id = $1`, fileID); err != nil {
		close(releaseProbe)
		t.Fatalf("uncommitted backfill update: %v", err)
	}

	close(releaseProbe)
	awaitRepairBlockedBy(t, pool, holder, done)

	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit backfill tx: %v", err)
	}

	res := <-done
	if res.err != nil {
		t.Fatalf("EnsureProbeOnly: %v", res.err)
	}
	stored, err := repo.GetByID(ctx, fileID)
	if err != nil {
		t.Fatalf("read stored row: %v", err)
	}
	for name, got := range map[string]*models.MediaFile{"returned": res.file, "stored": stored} {
		vt := got.VideoTracks[0]
		if vt.ColorRange != "tv" {
			t.Fatalf("%s ColorRange = %q, want tv", name, vt.ColorRange)
		}
		if vt.HDR10PlusUnchecked || !vt.HDR10Plus || vt.VideoRangeType != "HDR10Plus" {
			t.Fatalf("%s HDR10+ lost after waiting on uncommitted backfill: unchecked=%v hdr10plus=%v rangeType=%q", name, vt.HDR10PlusUnchecked, vt.HDR10Plus, vt.VideoRangeType)
		}
		if vt.FrameColorRange != "pc" {
			t.Fatalf("%s FrameColorRange = %q, want pc", name, vt.FrameColorRange)
		}
	}
}
