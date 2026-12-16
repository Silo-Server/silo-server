package scanner

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// A file named S01E01-E02 spans the episodes its name gives, in the order the
// files are named in. In a series shown in another order, B (file numbers
// 1×2, shown at 1×3) is the file's second episode; C, shown at 1×2 with file
// numbers 1×3, is not.
func TestMultiEpisodeFileSpansFileNumbersDB(t *testing.T) {
	ctx := context.Background()
	pool := newScannerTestPool(t)
	suffix := time.Now().UnixNano()
	seriesID := fmt.Sprintf("multi-episode-order-%d", suffix)
	a, b, c := seriesID+"-a", seriesID+"-b", seriesID+"-c"
	var folderID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`, seriesID).Scan(&folderID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_files WHERE media_folder_id = $1`, folderID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, seriesID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folderID)
	})
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_items (content_id, type, title, status, genres)
		VALUES ($1, 'series', 'Multi Episode Order', 'matched', '{}'::text[])`, seriesID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO episodes (content_id, series_id, season_number, episode_number, file_season_number, file_episode_number, title, air_date)
		VALUES ($1, $4, 1, 1, NULL, NULL, 'A', '2001-01-01'), ($2, $4, 1, 3, 1, 2, 'B', '2001-01-08'),
		       ($3, $4, 1, 2, 1, 3, 'C', '2001-01-15')`, a, b, c, seriesID); err != nil {
		t.Fatal(err)
	}
	repo := NewFileRepository(pool)
	file, err := repo.Upsert(ctx, models.MediaFile{
		ContentID: seriesID, MediaFolderID: folderID, FileSize: 1024,
		FilePath:     fmt.Sprintf("/tmp/multi-episode-order-%d/Season 01/Show - S01E01-E02.mkv", suffix),
		SeasonNumber: 1, EpisodeNumber: 1, PresentationKind: "multi_episode", MultiEpisodeStart: 1, MultiEpisodeEnd: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.UpdateEpisodeLink(ctx, file.ID, file.FilePath, a, 1, 1); err != nil {
		t.Fatal(err)
	}

	assertEpisodeMemberships(t, ctx, pool, folderID, []string{a, b})
	for id, want := range map[string]int{b: 1, c: 0} {
		files, err := repo.GetByEpisodeID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if len(files) != want {
			t.Errorf("files serving %s = %d, want %d", id, len(files), want)
		}
	}
	rows, err := pool.Query(ctx, `SELECT content_id FROM (`+catalog.SpannedEpisodesSQL("mf.id = $1")+`) spanned`, file.ID)
	if err != nil {
		t.Fatal(err)
	}
	spanned, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if len(spanned) != 1 || spanned[0] != b {
		t.Errorf("episodes the file spans = %v, want [%s]", spanned, b)
	}
	seasons, err := catalog.NewItemRepository(pool).SeriesSeasonAvailability(ctx, []string{seriesID}, catalog.AccessFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if got := seasons[seriesID][1].Have; got != 2 {
		t.Errorf("season 1 has %d episodes, want 2 (A and B)", got)
	}
}
