package metadata

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// recordedSQLContaining returns the first statement the recorder saw that
// contains marker, or "" when none did.
func recordedSQLContaining(recorder *skippedRootQueryRecorder, marker string) string {
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	for _, query := range recorder.queries {
		if strings.Contains(query, marker) {
			return query
		}
	}
	return ""
}

// seedSeriesRootPlanFolder adds an enabled series folder with 10,000 eligible
// files, 50 under each of 200 roots, and analyzes media_files so the planner
// weighs the path index against a folder-wide scan.
func seedSeriesRootPlanFolder(t *testing.T, pool *pgxpool.Pool) (folderID int, base string) {
	t.Helper()
	ctx := t.Context()
	if err := pool.QueryRow(ctx, `
		INSERT INTO media_folders (name, type, enabled)
		VALUES ($1, 'series', true)
		RETURNING id
	`, fmt.Sprintf("series-root-scope-plan-%d", time.Now().UnixNano())).Scan(&folderID); err != nil {
		t.Fatalf("seed media folder: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folderID)
	})

	base = fmt.Sprintf("/series-root-scope-plan-%d", time.Now().UnixNano())
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_files (media_folder_id, file_path, observed_root_path, file_size)
		SELECT $1,
			$2 || '/show-' || (g / 50) || '/Season 01/episode-' || g || '.mkv',
			$2 || '/show-' || (g / 50),
			1024
		FROM generate_series(0, 9999) g
	`, folderID, base); err != nil {
		t.Fatalf("seed folder files: %v", err)
	}
	if _, err := pool.Exec(ctx, `ANALYZE media_files`); err != nil {
		t.Fatalf("analyze media_files: %v", err)
	}
	return folderID, base
}

// TestSeriesRootSyncInScopeUsesPathRangeUnderGenericPlanDB pins the generic
// query plan of the scoped series root upsert. Under a generic prepared plan
// a path test that only LIKE and equality express cannot use
// idx_media_files_folder_file_path_pattern, and the statement reads every
// active file of the folder; bytewise ~>=~ / ~<~ bounds keep root discovery
// on the path index, so a call reads the scope's files.
// It takes more than a second because the planner needs analyzed statistics on
// a folder large enough that a folder-wide scan costs more than the index
// (10,000 files, as in TestUpsertObservedFileUsesPathRangeUnderGenericPlanDB).
func TestSeriesRootSyncInScopeUsesPathRangeUnderGenericPlanDB(t *testing.T) {
	ctx := t.Context()
	pool, recorder := openSkippedRootPlanPool(t)
	folderID, base := seedSeriesRootPlanFolder(t, pool)
	repo := NewSeriesRootMatchQueueRepository(pool)

	recorder.reset()
	if err := repo.SyncInScope(ctx, folderID, base+"/show-7/Season 01"); err != nil {
		t.Fatalf("sync series roots in scope: %v", err)
	}
	// The recorder also holds the transaction's begin and commit and the
	// stale-row DELETE; only the upsert reads files to discover roots.
	upsertSQL := recordedSQLContaining(recorder, "in_scope_roots")
	if upsertSQL == "" {
		t.Fatal("query recorder captured no in_scope_roots SQL for SyncInScope")
	}

	requireSkippedRootPathRangeIndexed(t, pool, upsertSQL)
}

// seriesRootScopeFile is one eligible file: a path relative to its root.
type seriesRootScopeFile struct {
	root string
	rel  string
}

func seedSeriesRootScopeFiles(t *testing.T, pool *pgxpool.Pool, folderID int, files []seriesRootScopeFile) {
	t.Helper()
	for _, f := range files {
		if _, err := pool.Exec(t.Context(), `
			INSERT INTO media_files (media_folder_id, file_path, observed_root_path, file_size)
			VALUES ($1, $2, $3, 1024)
		`, folderID, f.root+"/"+f.rel, f.root); err != nil {
			t.Fatalf("seed file %q under %q: %v", f.rel, f.root, err)
		}
	}
}

// TestSeriesRootSyncInScopeQueuesRootsUnderScopeDB pins which roots a scoped
// sync queues: those with an eligible file at or under the scope. The scopes
// are a file, a season directory under a root, and the parent of two roots.
func TestSeriesRootSyncInScopeQueuesRootsUnderScopeDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)

	base := fmt.Sprintf("/series-root-scope-%d", time.Now().UnixNano())
	showA := base + "/Group/Show A (2001)"
	showB := base + "/Group/Show B (2002)"
	showC := base + "/Other/Show C (2003)"
	files := []seriesRootScopeFile{
		{showA, "Season 01/ep1.mkv"},
		{showA, "Season 01/ep2.mkv"},
		{showA, "Season 02/ep1.mkv"},
		{showB, "Season 01/ep1.mkv"},
		{showC, "Season 01/ep1.mkv"}, // outside every scope below
	}

	cases := []struct {
		name  string
		scope string
		want  []string
	}{
		{name: "file", scope: showA + "/Season 01/ep1.mkv", want: []string{showA}},
		{name: "season directory", scope: showA + "/Season 02", want: []string{showA}},
		{name: "parent of two roots", scope: base + "/Group", want: []string{showA, showB}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			folderID := insertTestFolder(t, pool, "series")
			seedSeriesRootScopeFiles(t, pool, folderID, files)

			queue := NewSeriesRootMatchQueueRepository(pool)
			if err := queue.SyncInScope(t.Context(), folderID, tc.scope); err != nil {
				t.Fatalf("case %q: sync series roots in scope %q: %v", tc.name, tc.scope, err)
			}

			rows, err := pool.Query(t.Context(), `
				SELECT observed_root_path FROM series_root_match_queue
				WHERE media_folder_id = $1 ORDER BY 1
			`, folderID)
			if err != nil {
				t.Fatalf("case %q: read queue rows: %v", tc.name, err)
			}
			defer rows.Close()
			var got []string
			for rows.Next() {
				var root string
				if err := rows.Scan(&root); err != nil {
					t.Fatalf("case %q: scan queue row: %v", tc.name, err)
				}
				got = append(got, root)
			}
			if err := rows.Err(); err != nil {
				t.Fatalf("case %q: read queue rows: %v", tc.name, err)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("case %q: scope %q queued %q, want %q", tc.name, tc.scope, got, tc.want)
			}

			// Flushing the same scope must reach the queued root even when
			// the root is above it, without waking an unrelated show.
			if err := queue.EnqueueSeriesRoot(t.Context(), folderID, showC); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(t.Context(), `UPDATE series_root_match_queue
				SET available_at = NOW() + INTERVAL '1 day' WHERE media_folder_id = $1`, folderID); err != nil {
				t.Fatal(err)
			}
			if n, err := queue.FlushQuietWindow(t.Context(), folderID, tc.scope); err != nil || n != len(tc.want) {
				t.Fatalf("flushed %d roots, want %d: %v", n, len(tc.want), err)
			}
			jobs, err := queue.ClaimByFolderAndPathPrefix(t.Context(), folderID, tc.scope, len(tc.want), time.Time{})
			if err != nil || len(jobs) != len(tc.want) {
				t.Fatalf("claimed %d roots, want %d: %v", len(jobs), len(tc.want), err)
			}
		})
	}
}
