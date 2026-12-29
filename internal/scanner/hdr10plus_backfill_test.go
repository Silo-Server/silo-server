package scanner

import (
	"context"
	"errors"
	"fmt"

	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func insertHDR10PlusBackfillRow(t *testing.T, ctx context.Context, pool *pgxpool.Pool, folderID int, path, tracks string) (int, time.Time) {
	t.Helper()
	probedAt := time.Date(2026, 8, 13, 5, 47, 23, 0, time.UTC)
	modifiedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	var fileID int
	if err := pool.QueryRow(ctx, `
		INSERT INTO media_files (content_id, media_folder_id, file_path, file_size, file_modified_at,
			container, codec_video, video_tracks, audio_tracks, chapters, probe_source, probe_updated_at)
		VALUES ($1, $2, $3, 1000, $4, 'mkv', 'hevc', $5::jsonb, '[{"codec":"eac3"}]',
			'[{"start":0,"end":60,"title":"Opening","thumbnail_path":"chapters/1.jpg"}]', 'local', $6)
		RETURNING id`,
		fmt.Sprintf("hdr10plus-backfill-%d", time.Now().UnixNano()), folderID, path, modifiedAt, tracks, probedAt,
	).Scan(&fileID); err != nil {
		t.Fatalf("insert media file %s: %v", path, err)
	}
	// The file on disk matches the row, as it does until something changes it.
	if err := os.WriteFile(path, make([]byte, 1000), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, modifiedAt, modifiedAt); err != nil {
		t.Fatal(err)
	}
	return fileID, probedAt
}

// A row rewritten while its frame was read keeps what the rewrite stored.
func TestHDR10PlusBackfillLeavesARowRewrittenDuringTheReadDB(t *testing.T) {
	pool := newScannerTestPool(t)
	ctx := context.Background()
	folderID := seedDeadRootTestFolder(t, pool, "movies", fmt.Sprintf("hdr10plus-rewrite-%d", time.Now().UnixNano()))
	path := t.TempDir() + "/rewritten.mkv"
	fileID, _ := insertHDR10PlusBackfillRow(t, ctx, pool, folderID, path, `[{"codec":"hevc","color_transfer":"smpte2084","video_range_type":"HDR10"}]`)

	backfiller := NewHDR10PlusBackfiller(NewFileRepository(pool), "ffprobe")
	backfiller.readFrame = func(ctx context.Context, _, filePath, _ string) (firstVideoFrame, error) {
		if filePath != path {
			return firstVideoFrame{}, errors.New("not this test's file")
		}
		// A scan reprobes the file while its frame is being read.
		if _, err := pool.Exec(ctx, `UPDATE media_files SET video_tracks = '[{"codec":"hevc","color_transfer":"smpte2084","video_range_type":"HDR10","bit_depth":10}]' WHERE id = $1`, fileID); err != nil {
			t.Errorf("rewrite row: %v", err)
		}
		return firstVideoFrame{SideData: []ffprobeSideData{{SideDataType: "HDR Dynamic Metadata SMPTE2094-40 (HDR10+)"}}}, nil
	}
	result, err := backfiller.Run(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.Changed < 1 {
		t.Fatalf("result = %+v, want the rewritten row counted as changed", result)
	}
	var kept bool
	if err := pool.QueryRow(ctx, `SELECT video_tracks->0->>'hdr10_plus' IS NULL AND (video_tracks->0->>'bit_depth') = '10' FROM media_files WHERE id = $1`, fileID).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if !kept {
		t.Fatal("the backfill wrote over a row a scan rewrote during the read")
	}
}
