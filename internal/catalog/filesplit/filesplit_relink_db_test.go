package filesplit

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// A file named S01E02 split onto a series shown in another order than its
// files are named in links to the episode whose file numbers are 1×2 (shown
// at 1×3), not to the one shown at 1×2.
func TestMoveRelinksByFileNumbersDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	suffix := time.Now().UnixNano()
	from, to := fmt.Sprintf("split-from-%d", suffix), fmt.Sprintf("split-to-%d", suffix)
	named, shown := to+"-x", to+"-y"
	var folderID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`,
		fmt.Sprintf("split relink %d", suffix)).Scan(&folderID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM media_files WHERE media_folder_id = $1`, folderID)
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{from, to})
		_, _ = pool.Exec(bg, `DELETE FROM media_folders WHERE id = $1`, folderID)
	})
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_items (content_id, type, title, status, genres)
		VALUES ($1, 'series', 'Split From', 'matched', '{}'::text[]), ($2, 'series', 'Split To', 'matched', '{}'::text[])`, from, to); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO episodes (content_id, series_id, season_number, episode_number, file_season_number, file_episode_number, title)
		VALUES ($1, $3, 1, 3, 1, 2, 'Named S01E02'), ($2, $3, 1, 2, 1, 3, 'Shown at 1x2')`, named, shown, to); err != nil {
		t.Fatal(err)
	}
	var fileID int
	path := fmt.Sprintf("/split-%d/Show - S01E02.mkv", suffix)
	if err := pool.QueryRow(ctx, `
		INSERT INTO media_files (content_id, media_folder_id, file_path, season_number, episode_number)
		VALUES ($1, $2, $3, 1, 2) RETURNING id`, from, folderID, path).Scan(&fileID); err != nil {
		t.Fatal(err)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := Move(ctx, tx, Options{FromContentID: from, ToContentID: to, ItemType: itemTypeSeries, Files: []File{{
		ID: fileID, ContentID: from, MediaFolderID: folderID, FilePath: path, SeasonNumber: 1, EpisodeNumber: 2,
	}}}); err != nil {
		t.Fatalf("Move = %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var linked string
	if err := pool.QueryRow(ctx, `SELECT COALESCE(episode_id, '') FROM media_files WHERE id = $1`, fileID).Scan(&linked); err != nil {
		t.Fatal(err)
	}
	if linked != named {
		t.Fatalf("S01E02 linked to %q, want %q (file numbers 1x2)", linked, named)
	}
}

// A split creates episode 2 with its own file while an admin removes the
// library path of the S01E01-E02 file that also served it. A preview between
// the two commits must not leave the removed file's bitrate on episode 2.
func TestMoveDuringLibraryFileRemovalDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	suffix := time.Now().UnixNano()
	from, to := fmt.Sprintf("split-remove-from-%d", suffix), fmt.Sprintf("split-remove-to-%d", suffix)
	var folderID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`, to).Scan(&folderID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM media_files WHERE media_folder_id = $1`, folderID)
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{from, to})
		_, _ = pool.Exec(bg, `DELETE FROM media_folders WHERE id = $1`, folderID)
	})
	exec(`INSERT INTO media_items (content_id, type, title, status, genres)
		VALUES ($1, 'series', 'Split From', 'matched', '{}'::text[]), ($2, 'series', 'Split To', 'matched', '{}'::text[])`, from, to)
	exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $3), ($2, $3)`, from, to, folderID)
	exec(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title)
		VALUES ($1 || '-2', $1, 1, 2, 'Source Two'), ($2 || '-1', $2, 1, 1, 'One'), ($2 || '-8', $2, 1, 8, 'Eight')`, from, to)
	exec(`INSERT INTO episode_libraries (episode_id, media_folder_id)
		VALUES ($1 || '-2', $3), ($2 || '-1', $3), ($2 || '-8', $3)`, from, to, folderID)
	addFile := func(series, path string, episode, bitrate, last int) (id int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `
			INSERT INTO media_files (content_id, episode_id, media_folder_id, file_path, season_number, episode_number, bitrate, multi_episode_start, multi_episode_end)
			VALUES ($1, $1 || '-' || $2::int, $3, $4, 1, $2, $5, $2, $6) RETURNING id`,
			series, episode, folderID, path, bitrate, last).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	sharedPath, ownPath := "/"+to+"-shared/S01E01-E02.mkv", "/"+from+"/S01E02.mkv"
	shared := addFile(to, sharedPath, 1, 2000, 2)
	addFile(to, "/"+to+"/S01E08.mkv", 8, 1000, 8)
	own := addFile(from, ownPath, 2, 800, 2)

	ex := &catalog.QueryExecutor{Pool: pool, Scope: "episode"}
	preview := func() []string {
		t.Helper()
		items, _, _, err := ex.PreviewPage(ctx, catalog.QueryDefinition{
			MediaScope: "episode", LibraryIDs: []int{folderID}, Sort: catalog.QuerySort{Field: "bitrate", Order: "desc"},
		}, catalog.AccessFilter{AllowedLibraryIDs: []int{folderID}}, 2, 0, true)
		if err != nil {
			t.Fatal(err)
		}
		titles := make([]string, len(items))
		for i, item := range items {
			titles[i] = item.Title
		}
		return titles
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := Move(ctx, tx, Options{
		FromContentID: from, ToContentID: to, ItemType: itemTypeSeries, MatchLocalEpisodes: true,
		Files: []File{{ID: own, ContentID: from, MediaFolderID: folderID, FilePath: ownPath, SeasonNumber: 1, EpisodeNumber: 2, EpisodeID: from + "-2"}},
	}); err != nil {
		t.Fatalf("Move = %v", err)
	}
	if n, err := catalog.RemoveLibraryFiles(ctx, pool, folderID, []int{shared}, " AND file_path = $2", sharedPath); err != nil || n != 1 {
		t.Fatalf("RemoveLibraryFiles = %d, %v, want 1 file", n, err)
	}
	preview()
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if got := preview(); len(got) != 2 || got[0] != "Eight" || got[1] != "Episode 2" {
			t.Errorf("preview %d = %v, want Eight then Episode 2", i, got)
		}
	}
	var stored int
	if err := pool.QueryRow(ctx, `SELECT c.max_bitrate FROM episode_catalog_entries c JOIN episodes e ON e.content_id = c.episode_id
		WHERE e.series_id = $1 AND e.episode_number = 2`, to).Scan(&stored); err != nil || stored != 800 {
		t.Errorf("episode 2 bitrate = %d, err = %v, want 800", stored, err)
	}
}

// An S01E01-E02 file linked to A also serves B, which its source series shows
// at 1×3 but files at 1×2. Split onto a provider-anchored series, B's state
// follows the target episode the file's name gives (1×2), not the one shown
// at B's source numbers.
func TestMoveSpannedEpisodeStateByFileNumbersDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	suffix := time.Now().UnixNano()
	from := fmt.Sprintf("split-span-from-%d", suffix)
	to := fmt.Sprintf("series-tmdb-%d", suffix%1_000_000_000+1)
	sourceA, sourceB := from+"-a", from+"-b"
	target2, target3 := to+"-x2", to+"-x3"
	var folderID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`,
		fmt.Sprintf("split span %d", suffix)).Scan(&folderID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM media_files WHERE media_folder_id = $1`, folderID)
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{from, to})
		_, _ = pool.Exec(bg, `DELETE FROM media_folders WHERE id = $1`, folderID)
	})
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_items (content_id, type, title, status, genres)
		VALUES ($1, 'series', 'Split Span From', 'matched', '{}'::text[]), ($2, 'series', 'Split Span To', 'matched', '{}'::text[])`, from, to); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO episodes (content_id, series_id, season_number, episode_number, file_season_number, file_episode_number, title)
		VALUES ($1, $3, 1, 1, NULL, NULL, 'A'), ($2, $3, 1, 3, 1, 2, 'B')`, sourceA, sourceB, from); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO episodes (content_id, series_id, season_number, episode_number, title)
		VALUES ($1, $3, 1, 2, 'Target 1x2'), ($2, $3, 1, 3, 'Target 1x3')`, target2, target3, to); err != nil {
		t.Fatal(err)
	}
	var fileID int
	path := fmt.Sprintf("/split-span-%d/Show - S01E01-E02.mkv", suffix)
	if err := pool.QueryRow(ctx, `
		INSERT INTO media_files (content_id, media_folder_id, file_path, season_number, episode_number,
		                         multi_episode_start, multi_episode_end, episode_id)
		VALUES ($1, $2, $3, 1, 1, 1, 2, $4) RETURNING id`, from, folderID, path, sourceA).Scan(&fileID); err != nil {
		t.Fatal(err)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	result, err := Move(ctx, tx, Options{FromContentID: from, ToContentID: to, ItemType: itemTypeSeries, Files: []File{{
		ID: fileID, ContentID: from, MediaFolderID: folderID, FilePath: path, SeasonNumber: 1, EpisodeNumber: 1, EpisodeID: sourceA,
	}}})
	if err != nil {
		t.Fatalf("Move = %v", err)
	}
	var gotB string
	for _, pair := range result.EpisodePairs {
		if pair.From == sourceB {
			gotB = pair.To
		}
	}
	if gotB != target2 {
		t.Fatalf("B's state moves to %q, want %q (file numbers 1x2); pairs %+v", gotB, target2, result.EpisodePairs)
	}
}
