package filesplit

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/issues"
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

// An S01E01-E02 file linked to A also serves B, which its source series shows
// at 1×3 but files at 1×2. Split onto a provider-anchored series, B's state
// follows the target episode the file's name gives (1×2), not the one shown
// at B's source numbers, and so does an issue reported on B in that file.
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

	// Someone reported a problem with B in that file.
	reports := issues.NewStore(pool)
	reporter := issues.Viewer{ProfileID: "split-profile"}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`,
		fmt.Sprintf("split-reporter-%d", suffix)).Scan(&reporter.UserID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, reporter.UserID) })
	issue, err := issues.NewService(reports, catalog.NewItemRepository(pool), nil).Create(ctx, reporter, issues.CreateInput{
		SubmissionID: fmt.Sprintf("split-report-%d", suffix), Target: issues.Target{Kind: issues.KindEpisode, ContentID: sourceB},
		MediaFileID: &fileID, Category: issues.CategoryMetadata, Description: "Wrong show.",
	})
	if err != nil {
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
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	moved, err := reports.Issue(ctx, issue.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if moved.ContentID != target2 || moved.SeriesContentID != to {
		t.Fatalf("the report on B's file is on %q of %q, want %q of %q", moved.ContentID, moved.SeriesContentID, target2, to)
	}
}
