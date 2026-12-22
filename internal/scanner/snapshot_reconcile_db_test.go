package scanner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// snapshotSpec is one snapshot row reduced to what the checks vary.
type snapshotSpec struct {
	// path names the row in every table.
	path string
	// variant sets the table's one mutable value column; equal variants make
	// equal rows.
	variant int
	// evidence is the jsonb column of the tables that have one.
	evidence []byte
}

// snapshotAdapter lets one check run against each of the four snapshot tables.
type snapshotAdapter struct {
	table string
	// prunes is true when Reconcile deletes in a scope; root snapshots never do.
	prunes  bool
	hasJSON bool
	// idColumn is the column that holds a spec's path.
	idColumn string
	// seedSQL inserts 10,000 rows named by $2 (a base path) into folder $1.
	seedSQL string
	// deleteSQL is the scoped delete Reconcile sends; empty for roots.
	deleteSQL string
	reconcile func(ctx context.Context, pool *pgxpool.Pool, folderID int, specs []snapshotSpec, scope string) error
	// deleteArgs are the parameters of deleteSQL for scope with specs as the
	// rows the scan saw.
	deleteArgs func(folderID int, scope string, specs []snapshotSpec) []any
	// deleteInTx runs, in tx, the delete a prune sends for scope when the scan
	// saw no row; nil for roots.
	deleteInTx func(ctx context.Context, tx pgx.Tx, folderID int, scope string) error
	// distinct writes one row whose every column holds a value no other column
	// holds and returns what to_jsonb must show for it, without the folder and
	// the two timestamps.
	distinct func(ctx context.Context, pool *pgxpool.Pool, folderID int, path string) (map[string]any, error)
}

func snapshotGroupRows(folderID int, specs []snapshotSpec) []models.ScannedMediaGroup {
	rows := make([]models.ScannedMediaGroup, len(specs))
	for i, s := range specs {
		rows[i] = models.ScannedMediaGroup{
			MediaFolderID: folderID, GroupKeyVersion: 1, ContentGroupKey: "key:" + s.path,
			State: "resolved", InferredType: "movie", TypeConfidence: "high", BaseTitle: "Title", BaseYear: 2020,
			ObservedFileCount: s.variant + 1, SampleFilePath: s.path + "/file.mkv", SampleObservedRootPath: s.path,
			EvidenceJSON: s.evidence, OverrideSource: "none",
		}
	}
	return rows
}

func snapshotLocationRows(folderID int, specs []snapshotSpec) []models.ObservedMediaLocation {
	rows := make([]models.ObservedMediaLocation, len(specs))
	for i, s := range specs {
		rows[i] = models.ObservedMediaLocation{
			MediaFolderID: folderID, ObservedRootPath: s.path, LocationType: "movie_root", SampleFilePath: s.path + "/file.mkv",
			ObservedFileCount: s.variant + 1, ContentGroupCount: 1, PrimaryGroupKeyVersion: 1, PrimaryContentGroupKey: "key:" + s.path,
			State: "resolved", EvidenceJSON: s.evidence,
		}
	}
	return rows
}

func snapshotGroupLocationRows(folderID int, specs []snapshotSpec) []models.MediaGroupLocation {
	rows := make([]models.MediaGroupLocation, len(specs))
	for i, s := range specs {
		rows[i] = models.MediaGroupLocation{
			MediaFolderID: folderID, GroupKeyVersion: 1, ContentGroupKey: "key:" + s.path, ObservedRootPath: s.path,
			IsPrimary: s.variant%2 == 1,
		}
	}
	return rows
}

func snapshotRootRows(folderID int, specs []snapshotSpec) []models.ScannedMediaRoot {
	rows := make([]models.ScannedMediaRoot, len(specs))
	for i, s := range specs {
		rows[i] = models.ScannedMediaRoot{
			MediaFolderID: folderID, RootPath: s.path, State: "resolved", InferredType: "movie", TypeConfidence: "high",
			Title: "Title", Year: 2020, ObservedFileCount: s.variant + 1, SampleFilePath: s.path + "/file.mkv",
			EvidenceJSON: s.evidence, OverrideSource: "none",
		}
	}
	return rows
}

func snapshotAdapters() []snapshotAdapter {
	return []snapshotAdapter{
		scannedGroupSnapshotAdapter(),
		observedLocationSnapshotAdapter(),
		groupLocationSnapshotAdapter(),
		scannedRootSnapshotAdapter(),
	}
}

// scannedGroupSnapshotAdapter drives the checks against scanned_media_groups.
func scannedGroupSnapshotAdapter() snapshotAdapter {
	return snapshotAdapter{
		table: "scanned_media_groups", prunes: true, hasJSON: true, idColumn: "sample_observed_root_path",
		seedSQL: `INSERT INTO scanned_media_groups (media_folder_id, group_key_version, content_group_key, sample_observed_root_path)
			SELECT $1, 1, 'key:' || p, p
			FROM (SELECT $2 || '/Show ' || (g / 10) || '/Season ' || (g % 10) AS p FROM generate_series(0, 9999) g) s`,
		deleteSQL: scannedGroupSnapshot.deleteSQL,
		reconcile: func(ctx context.Context, pool *pgxpool.Pool, folderID int, specs []snapshotSpec, scope string) error {
			return NewScannedGroupRepository(pool).Reconcile(ctx, folderID, snapshotGroupRows(folderID, specs), scope)
		},
		deleteArgs: func(folderID int, scope string, specs []snapshotSpec) []any {
			return scannedGroupSnapshot.deleteArgs(folderID, scope, snapshotGroupRows(folderID, specs))
		},
		deleteInTx: func(ctx context.Context, tx pgx.Tx, folderID int, scope string) error {
			_, err := tx.Exec(ctx, scannedGroupSnapshot.deleteSQL, scannedGroupSnapshot.deleteArgs(folderID, scope, nil)...)
			return err
		},
		distinct: func(ctx context.Context, pool *pgxpool.Pool, folderID int, path string) (map[string]any, error) {
			row := models.ScannedMediaGroup{
				MediaFolderID: folderID, GroupKeyVersion: 7, ContentGroupKey: "group-key-x", State: "ambiguous",
				InferredType: "series", TypeConfidence: "medium", BaseTitle: "Distinct Title", BaseYear: 1999,
				TmdbID: "tmdb-1", ImdbID: "imdb-2", TvdbID: "tvdb-3", ObservedFileCount: 11,
				SampleFilePath: "/lib/Distinct/sample.mkv", SampleObservedRootPath: path,
				EvidenceJSON: []byte(`{"evidence":"group"}`), OverrideSource: "file",
			}
			want := map[string]any{
				"group_key_version": 7.0, "content_group_key": "group-key-x", "state": "ambiguous",
				"inferred_type": "series", "type_confidence": "medium", "base_title": "Distinct Title", "base_year": 1999.0,
				"tmdb_id": "tmdb-1", "imdb_id": "imdb-2", "tvdb_id": "tvdb-3", "observed_file_count": 11.0,
				"sample_file_path": "/lib/Distinct/sample.mkv", "sample_observed_root_path": path,
				"evidence_json": map[string]any{"evidence": "group"}, "override_source": "file",
			}
			return want, NewScannedGroupRepository(pool).Reconcile(ctx, folderID, []models.ScannedMediaGroup{row}, "")
		},
	}
}

// observedLocationSnapshotAdapter drives the checks against observed_media_locations.
func observedLocationSnapshotAdapter() snapshotAdapter {
	return snapshotAdapter{
		table: "observed_media_locations", prunes: true, hasJSON: true, idColumn: "observed_root_path",
		seedSQL: `INSERT INTO observed_media_locations (media_folder_id, observed_root_path)
			SELECT $1, p
			FROM (SELECT $2 || '/Show ' || (g / 10) || '/Season ' || (g % 10) AS p FROM generate_series(0, 9999) g) s`,
		deleteSQL: observedLocationSnapshot.deleteSQL,
		reconcile: func(ctx context.Context, pool *pgxpool.Pool, folderID int, specs []snapshotSpec, scope string) error {
			return NewObservedLocationRepository(pool).Reconcile(ctx, folderID, snapshotLocationRows(folderID, specs), scope)
		},
		deleteArgs: func(folderID int, scope string, specs []snapshotSpec) []any {
			return observedLocationSnapshot.deleteArgs(folderID, scope, snapshotLocationRows(folderID, specs))
		},
		deleteInTx: func(ctx context.Context, tx pgx.Tx, folderID int, scope string) error {
			_, err := tx.Exec(ctx, observedLocationSnapshot.deleteSQL, observedLocationSnapshot.deleteArgs(folderID, scope, nil)...)
			return err
		},
		distinct: func(ctx context.Context, pool *pgxpool.Pool, folderID int, path string) (map[string]any, error) {
			row := models.ObservedMediaLocation{
				MediaFolderID: folderID, ObservedRootPath: path, LocationType: "series_root", SampleFilePath: "/lib/Distinct/sample.mkv",
				ObservedFileCount: 5, ContentGroupCount: 6, PrimaryGroupKeyVersion: 7, PrimaryContentGroupKey: "primary-key-x",
				State: "ambiguous", EvidenceJSON: []byte(`{"evidence":"location"}`),
			}
			want := map[string]any{
				"observed_root_path": path, "location_type": "series_root", "sample_file_path": "/lib/Distinct/sample.mkv",
				"observed_file_count": 5.0, "content_group_count": 6.0, "primary_group_key_version": 7.0,
				"primary_content_group_key": "primary-key-x", "state": "ambiguous",
				"evidence_json": map[string]any{"evidence": "location"},
			}
			return want, NewObservedLocationRepository(pool).Reconcile(ctx, folderID, []models.ObservedMediaLocation{row}, "")
		},
	}
}

// groupLocationSnapshotAdapter drives the checks against media_group_locations.
func groupLocationSnapshotAdapter() snapshotAdapter {
	return snapshotAdapter{
		table: "media_group_locations", prunes: true, idColumn: "observed_root_path",
		seedSQL: `INSERT INTO media_group_locations (media_folder_id, group_key_version, content_group_key, observed_root_path)
			SELECT $1, 1, 'key:' || p, p
			FROM (SELECT $2 || '/Show ' || (g / 10) || '/Season ' || (g % 10) AS p FROM generate_series(0, 9999) g) s`,
		deleteSQL: groupLocationSnapshot.deleteSQL,
		reconcile: func(ctx context.Context, pool *pgxpool.Pool, folderID int, specs []snapshotSpec, scope string) error {
			return NewGroupLocationRepository(pool).Reconcile(ctx, folderID, snapshotGroupLocationRows(folderID, specs), scope)
		},
		deleteArgs: func(folderID int, scope string, specs []snapshotSpec) []any {
			return groupLocationSnapshot.deleteArgs(folderID, scope, snapshotGroupLocationRows(folderID, specs))
		},
		deleteInTx: func(ctx context.Context, tx pgx.Tx, folderID int, scope string) error {
			_, err := tx.Exec(ctx, groupLocationSnapshot.deleteSQL, groupLocationSnapshot.deleteArgs(folderID, scope, nil)...)
			return err
		},
		distinct: func(ctx context.Context, pool *pgxpool.Pool, folderID int, path string) (map[string]any, error) {
			row := models.MediaGroupLocation{
				MediaFolderID: folderID, GroupKeyVersion: 3, ContentGroupKey: "group-key-y", ObservedRootPath: path, IsPrimary: true,
			}
			want := map[string]any{
				"group_key_version": 3.0, "content_group_key": "group-key-y", "observed_root_path": path, "is_primary": true,
			}
			return want, NewGroupLocationRepository(pool).Reconcile(ctx, folderID, []models.MediaGroupLocation{row}, "")
		},
	}
}

// scannedRootSnapshotAdapter drives the checks against scanned_media_roots.
func scannedRootSnapshotAdapter() snapshotAdapter {
	return snapshotAdapter{
		table: "scanned_media_roots", hasJSON: true, idColumn: "root_path",
		reconcile: func(ctx context.Context, pool *pgxpool.Pool, folderID int, specs []snapshotSpec, _ string) error {
			return NewScannedRootRepository(pool).Reconcile(ctx, folderID, snapshotRootRows(folderID, specs))
		},
		distinct: func(ctx context.Context, pool *pgxpool.Pool, folderID int, path string) (map[string]any, error) {
			row := models.ScannedMediaRoot{
				MediaFolderID: folderID, RootPath: path, State: "ambiguous", InferredType: "series", TypeConfidence: "medium",
				Title: "Distinct Root", Year: 1990, TmdbID: "tmdb-4", ImdbID: "imdb-5", TvdbID: "tvdb-6", ObservedFileCount: 8,
				SampleFilePath: "/lib/Distinct/sample.mkv", EvidenceJSON: []byte(`{"evidence":"root"}`), OverrideSource: "root",
			}
			want := map[string]any{
				"root_path": path, "state": "ambiguous", "inferred_type": "series", "type_confidence": "medium",
				"title": "Distinct Root", "year": 1990.0, "tmdb_id": "tmdb-4", "imdb_id": "imdb-5", "tvdb_id": "tvdb-6",
				"observed_file_count": 8.0, "sample_file_path": "/lib/Distinct/sample.mkv",
				"evidence_json": map[string]any{"evidence": "root"}, "override_source": "root",
			}
			return want, NewScannedRootRepository(pool).Reconcile(ctx, folderID, []models.ScannedMediaRoot{row})
		},
	}
}

// snapshotState is one stored row as the checks compare it: its version, its
// timestamps and every other column.
type snapshotState struct {
	xmin      string
	firstSeen time.Time
	lastSeen  time.Time
	columns   string
}

func readSnapshotRows(t *testing.T, pool *pgxpool.Pool, a snapshotAdapter, folderID int) map[string]snapshotState {
	t.Helper()
	rows, err := pool.Query(t.Context(), `
		SELECT `+a.idColumn+`, t.xmin::text, t.first_seen_at, t.last_seen_at,
		       (to_jsonb(t) - 'first_seen_at' - 'last_seen_at')::text
		FROM `+a.table+` t WHERE t.media_folder_id = $1`, folderID)
	if err != nil {
		t.Fatalf("read %s: %v", a.table, err)
	}
	defer rows.Close()
	states := make(map[string]snapshotState)
	for rows.Next() {
		var id string
		var state snapshotState
		if err := rows.Scan(&id, &state.xmin, &state.firstSeen, &state.lastSeen, &state.columns); err != nil {
			t.Fatalf("scan %s row: %v", a.table, err)
		}
		states[id] = state
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate %s rows: %v", a.table, err)
	}
	return states
}

func requireSnapshotReconcile(t *testing.T, a snapshotAdapter, pool *pgxpool.Pool, folderID int, specs []snapshotSpec, scope string) {
	t.Helper()
	if err := a.reconcile(t.Context(), pool, folderID, specs, scope); err != nil {
		t.Fatalf("reconcile %s (scope %q): %v", a.table, scope, err)
	}
}

func requireSnapshotUntouched(t *testing.T, a snapshotAdapter, id string, before, after map[string]snapshotState) {
	t.Helper()
	was, hadRow := before[id]
	now, hasRow := after[id]
	if !hadRow || !hasRow || now.xmin != was.xmin || now.columns != was.columns || !now.firstSeen.Equal(was.firstSeen) || !now.lastSeen.Equal(was.lastSeen) {
		t.Errorf("%s %s = %+v (present %t), want it untouched: %+v (present %t)", a.table, id, now, hasRow, was, hadRow)
	}
}

// TestSnapshotReconcileDB checks, per table and on the real repository, that a
// scan's changes land and its unchanged rows are left alone (Check 2).
func TestSnapshotReconcileDB(t *testing.T) {
	for _, a := range snapshotAdapters() {
		t.Run(a.table, func(t *testing.T) {
			t.Run("kept_changed_new_pruned", func(t *testing.T) { checkSnapshotKeptChangedNewPruned(t, a) })
			t.Run("readback", func(t *testing.T) { checkSnapshotReadback(t, a) })
			if a.hasJSON {
				t.Run("json", func(t *testing.T) { checkSnapshotJSON(t, a) })
			}
			if a.prunes {
				t.Run("scope_bounds", func(t *testing.T) { checkSnapshotScopeBounds(t, a) })
			}
		})
	}
}

func checkSnapshotKeptChangedNewPruned(t *testing.T, a snapshotAdapter) {
	pool := newScannerTestPool(t)
	folderID := seedDeadRootTestFolder(t, pool, "movies", "Snapshot reconcile "+a.table)
	const scope = "/lib/Show"
	kept, changed, pruned, sibling, added := scope+"/Season 1", scope+"/Season 2", scope+"/Season 3", "/lib/Show 2/Season 1", scope+"/Season 4"
	requireSnapshotReconcile(t, a, pool, folderID, []snapshotSpec{{path: kept}, {path: changed}, {path: pruned}, {path: sibling}}, "")
	before := readSnapshotRows(t, pool, a, folderID)
	if len(before) != 4 {
		t.Fatalf("seeded %s rows = %d, want 4", a.table, len(before))
	}

	requireSnapshotReconcile(t, a, pool, folderID, []snapshotSpec{{path: kept}, {path: changed, variant: 1}, {path: added}}, scope)
	after := readSnapshotRows(t, pool, a, folderID)

	requireSnapshotUntouched(t, a, kept, before, after)
	requireSnapshotUntouched(t, a, sibling, before, after)
	was, now := before[changed], after[changed]
	if now.xmin == was.xmin || now.columns == was.columns {
		t.Errorf("%s %s = %+v, want a changed row version after %+v", a.table, changed, now, was)
	}
	if !now.firstSeen.Equal(was.firstSeen) || !now.lastSeen.After(was.lastSeen) {
		t.Errorf("%s %s first_seen_at %s last_seen_at %s, want first_seen_at %s kept and last_seen_at after %s",
			a.table, changed, now.firstSeen, now.lastSeen, was.firstSeen, was.lastSeen)
	}
	if inserted, ok := after[added]; !ok || !inserted.firstSeen.After(before[kept].lastSeen) || inserted.lastSeen.Before(inserted.firstSeen) {
		t.Errorf("%s %s = %+v (present %t), want a new row stamped after the earlier batch", a.table, added, inserted, ok)
	}
	if a.prunes {
		if _, ok := after[pruned]; ok {
			t.Errorf("%s %s survived the prune of %s", a.table, pruned, scope)
		}
	} else {
		requireSnapshotUntouched(t, a, pruned, before, after)
	}
}

func checkSnapshotReadback(t *testing.T, a snapshotAdapter) {
	pool := newScannerTestPool(t)
	folderID := seedDeadRootTestFolder(t, pool, "movies", "Snapshot readback "+a.table)
	const path = "/lib/Distinct/Season 1"
	want, err := a.distinct(t.Context(), pool, folderID, path)
	if err != nil {
		t.Fatalf("write distinct %s row: %v", a.table, err)
	}
	var raw string
	if err := pool.QueryRow(t.Context(), `
		SELECT (to_jsonb(t) - 'media_folder_id' - 'first_seen_at' - 'last_seen_at')::text
		FROM `+a.table+` t WHERE t.media_folder_id = $1 AND `+a.idColumn+` = $2`, folderID, path).Scan(&raw); err != nil {
		t.Fatalf("read back %s row: %v", a.table, err)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("decode %s row %s: %v", a.table, raw, err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s row = %v, want %v", a.table, got, want)
	}
}

func checkSnapshotJSON(t *testing.T, a snapshotAdapter) {
	pool := newScannerTestPool(t)
	folderID := seedDeadRootTestFolder(t, pool, "movies", "Snapshot json "+a.table)
	const path, emptyPath = "/lib/Json/Season 1", "/lib/Json/Season 2"
	write := func(path string, evidence []byte) map[string]snapshotState {
		t.Helper()
		requireSnapshotReconcile(t, a, pool, folderID, []snapshotSpec{{path: path, evidence: evidence}}, "")
		return readSnapshotRows(t, pool, a, folderID)
	}
	first := write(path, []byte(`{"a":1,"b":[1,2]}`))
	reordered := write(path, []byte(`{"b":[1,2],"a":1}`))
	requireSnapshotUntouched(t, a, path, first, reordered)
	arrayChanged := write(path, []byte(`{"a":1,"b":[2,1]}`))
	if arrayChanged[path].xmin == reordered[path].xmin {
		t.Errorf("%s %s: a reordered array wrote no new row version", a.table, path)
	}

	stored := write(emptyPath, []byte(`{}`))
	nilEvidence := write(emptyPath, nil)
	requireSnapshotUntouched(t, a, emptyPath, stored, nilEvidence)
}

func checkSnapshotScopeBounds(t *testing.T, a snapshotAdapter) {
	paths := []string{
		"/lib/Show", "/lib/Show/Season 1", "/lib/Show 2", "/lib/Show 2/Season 1", "/lib/Show2", "/lib/Show2/Season 1", "/lib/ShowX",
		"/lib/Sh_w", "/lib/Sh_w/Season 1", "/lib/Sh%w", "/lib/Sh%w/Season 1", "/other/Show",
	}
	for _, tc := range []struct {
		name, scope string
		deleted     []string
	}{
		{"show_and_its_descendants_only", "/lib/Show", []string{"/lib/Show", "/lib/Show/Season 1"}},
		{"underscore_is_literal", "/lib/Sh_w", []string{"/lib/Sh_w", "/lib/Sh_w/Season 1"}},
		{"percent_is_literal", "/lib/Sh%w", []string{"/lib/Sh%w", "/lib/Sh%w/Season 1"}},
		{"slash_prunes_every_descendant", "/", paths},
		{"empty_scope_deletes_nothing", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := newScannerTestPool(t)
			folderID := seedDeadRootTestFolder(t, pool, "movies", "Snapshot scope "+a.table+" "+tc.name)
			specs := make([]snapshotSpec, len(paths))
			for i, path := range paths {
				specs[i] = snapshotSpec{path: path}
			}
			requireSnapshotReconcile(t, a, pool, folderID, specs, "")
			requireSnapshotReconcile(t, a, pool, folderID, nil, tc.scope)
			left := readSnapshotRows(t, pool, a, folderID)
			var wantLeft []string
			for _, path := range paths {
				if !slices.Contains(tc.deleted, path) {
					wantLeft = append(wantLeft, path)
				}
			}
			var gotLeft []string
			for path := range left {
				gotLeft = append(gotLeft, path)
			}
			slices.Sort(gotLeft)
			slices.Sort(wantLeft)
			if !slices.Equal(gotLeft, wantLeft) {
				t.Errorf("%s rows left after pruning scope %q = %q, want %q", a.table, tc.scope, gotLeft, wantLeft)
			}
		})
	}
}

// TestSnapshotReconcileWaitsForConcurrentPruneDB checks that the folder lock
// orders a Reconcile after a prune that is still open (Check 5). Connection A
// takes the lock and deletes row R; Reconcile on B sees R unchanged and must
// wait for A's commit, so that it writes R back instead of skipping it. Roots
// Reconcile takes the same lock in the same code and never prunes, so the
// roots table runs only the last subtest: DeleteMissingByFolder, whose batch
// takes the roots lock itself.
func TestSnapshotReconcileWaitsForConcurrentPruneDB(t *testing.T) {
	for _, a := range snapshotAdapters() {
		if !a.prunes {
			continue
		}
		t.Run(a.table, func(t *testing.T) {
			pool := newSnapshotLockTestPool(t)
			ctx := t.Context()
			folderID := seedDeadRootTestFolder(t, pool, "movies", "Snapshot lock "+a.table)
			const scope = "/lib/Show"
			row := snapshotSpec{path: scope + "/Season 1"}
			requireSnapshotReconcile(t, a, pool, folderID, []snapshotSpec{row}, "")

			txA, err := pool.Begin(ctx)
			if err != nil {
				t.Fatalf("begin the pruning transaction: %v", err)
			}
			defer func() { _ = txA.Rollback(context.WithoutCancel(ctx)) }()
			if _, err := txA.Exec(ctx, snapshotFolderLockSQL(a.table), snapshotFolderLockArg(folderID)); err != nil {
				t.Fatalf("take the folder lock: %v", err)
			}
			holder := backendPID(t, txA)
			if err := a.deleteInTx(ctx, txA, folderID, scope); err != nil {
				t.Fatalf("prune row R: %v", err)
			}

			done := make(chan error, 1)
			go func() { done <- a.reconcile(ctx, pool, folderID, []snapshotSpec{row}, "") }()
			awaitBlockedBy(t, pool, holder, done)
			if err := txA.Commit(ctx); err != nil {
				t.Fatalf("commit the prune: %v", err)
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("Reconcile after the prune: %v", err)
				}
			case <-ctx.Done():
				t.Fatalf("Reconcile did not return after the prune committed: %v", ctx.Err())
			}
			if _, ok := readSnapshotRows(t, pool, a, folderID)[row.path]; !ok {
				t.Errorf("%s %s is missing: Reconcile read it as unchanged before the prune committed and skipped it", a.table, row.path)
			}
		})
	}
	t.Run("scanned_media_roots_delete_missing", requireRootsDeleteMissingWaitsForFolderLock)
}

// requireRootsDeleteMissingWaitsForFolderLock checks the lock of
// ScannedRootRepository.DeleteMissingByFolder itself. Connection A takes the
// folder lock and adds a root that the scan did not see; DeleteMissingByFolder
// on B must wait for A's commit and then delete that root too. Without its
// lock it would return at once, with the added root still stored.
func requireRootsDeleteMissingWaitsForFolderLock(t *testing.T) {
	a := scannedRootSnapshotAdapter()
	pool := newSnapshotLockTestPool(t)
	ctx := t.Context()
	folderID := seedDeadRootTestFolder(t, pool, "movies", "Snapshot lock roots delete missing")
	const seen, added = "/lib/Seen", "/lib/Added"
	requireSnapshotReconcile(t, a, pool, folderID, []snapshotSpec{{path: seen}}, "")

	txA, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin the writing transaction: %v", err)
	}
	defer func() { _ = txA.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := txA.Exec(ctx, snapshotFolderLockSQL(a.table), snapshotFolderLockArg(folderID)); err != nil {
		t.Fatalf("take the folder lock: %v", err)
	}
	holder := backendPID(t, txA)
	if _, err := txA.Exec(ctx, `INSERT INTO scanned_media_roots (media_folder_id, root_path) VALUES ($1, $2)`, folderID, added); err != nil {
		t.Fatalf("add the unseen root: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- NewScannedRootRepository(pool).DeleteMissingByFolder(ctx, folderID, []string{seen}) }()
	awaitBlockedBy(t, pool, holder, done)
	if err := txA.Commit(ctx); err != nil {
		t.Fatalf("commit the added root: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("DeleteMissingByFolder after the commit: %v", err)
		}
	case <-ctx.Done():
		t.Fatalf("DeleteMissingByFolder did not return after the commit: %v", ctx.Err())
	}
	left := readSnapshotRows(t, pool, a, folderID)
	if _, ok := left[seen]; !ok {
		t.Errorf("scanned_media_roots %s is missing after DeleteMissingByFolder", seen)
	}
	if _, ok := left[added]; ok {
		t.Errorf("scanned_media_roots %s is still stored: DeleteMissingByFolder ran before the writer committed", added)
	}
}

// newSnapshotLockTestPool opens a pool that holds at least three connections
// whatever pool_max_conns the test URL sets: a lock-wait test holds one in the
// open transaction, blocks one in the write under test and polls on the third.
func newSnapshotLockTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse test database config: %v", err)
	}
	config.MaxConns = max(config.MaxConns, 3)
	pool, err := pgxpool.NewWithConfig(context.Background(), config)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// backendPID returns the PID of the backend that runs tx.
func backendPID(t *testing.T, tx pgx.Tx) int {
	t.Helper()
	var pid int
	if err := tx.QueryRow(t.Context(), `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatalf("read the holder's backend pid: %v", err)
	}
	return pid
}

// awaitBlockedBy polls pg_stat_activity until a backend waits on a lock the
// holder backend holds. It counts no other waiter: CI runs the packages' tests
// against one database, and other packages wait on locks too. It fails the test
// when done delivers first: a Reconcile that returned did not wait for the open
// prune.
func awaitBlockedBy(t *testing.T, pool *pgxpool.Pool, holder int, done <-chan error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case err := <-done:
			t.Fatalf("Reconcile returned (%v) before the concurrent prune committed, want it blocked on the folder lock", err)
		case <-ctx.Done():
			t.Fatalf("no backend waited for backend %d: %v", holder, ctx.Err())
		case <-ticker.C:
		}
		var waiting bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`, holder).Scan(&waiting); err != nil {
			t.Fatalf("read pg_stat_activity: %v", err)
		}
		if waiting {
			return
		}
	}
}

// seedSnapshotPlanRows inserts 10,000 rows into a's table for folderID, ten per
// show folder under base, and analyzes the table.
func seedSnapshotPlanRows(t *testing.T, pool *pgxpool.Pool, a snapshotAdapter, folderID int, base string) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), a.seedSQL, folderID, base); err != nil {
		t.Fatalf("seed %s: %v", a.table, err)
	}
	if _, err := pool.Exec(t.Context(), `ANALYZE `+a.table); err != nil {
		t.Fatalf("analyze %s: %v", a.table, err)
	}
}

// TestSnapshotScopeDeletesUsePathRangeDB pins the plan of each scoped delete
// (Check 3a): on one show-sized scope of 10,000 rows per table, with the seen
// keys as the array, every scan of the table is bounded on its path column.
// The batch plans this statement for its own values, so the plan checked is the
// custom plan, as the batch gets it.
func TestSnapshotScopeDeletesUsePathRangeDB(t *testing.T) {
	for _, a := range snapshotAdapters() {
		if !a.prunes {
			continue
		}
		t.Run(a.table, func(t *testing.T) {
			pool := newScannerTestPool(t)
			stamp := time.Now().UnixNano()
			folderID := seedDeadRootTestFolder(t, pool, "series", fmt.Sprintf("Snapshot plan %s %d", a.table, stamp))
			otherID := seedDeadRootTestFolder(t, pool, "series", fmt.Sprintf("Snapshot plan other %s %d", a.table, stamp))
			base := fmt.Sprintf("/snapshot-plan-%d", stamp)
			seedSnapshotPlanRows(t, pool, a, folderID, base)
			seedSnapshotPlanRows(t, pool, a, otherID, base)

			scope := base + "/Show 7"
			seen := make([]snapshotSpec, 10)
			for i := range seen {
				seen[i] = snapshotSpec{path: scope + "/Season " + strconv.Itoa(i)}
			}
			raw := explainCustomPlanJSON(t, pool, a.deleteSQL, a.deleteArgs(folderID, scope, seen))
			requirePlanBoundsPath(t, raw, a.table, a.idColumn, "", "")
		})
	}
}

// explainCustomPlanJSON returns the plan PostgreSQL builds for sql once its
// parameters are args: PREPARE and EXPLAIN EXECUTE under force_custom_plan, in a
// transaction that is rolled back.
func explainCustomPlanJSON(t *testing.T, pool *pgxpool.Pool, sql string, args []any) []byte {
	t.Helper()
	ctx := t.Context()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	types := make([]string, len(args))
	literals := make([]string, len(args))
	for i, arg := range args {
		types[i], literals[i] = snapshotSQLLiteral(t, arg)
	}
	const name = "snapshot_plan_probe"
	script := "BEGIN; SET LOCAL plan_cache_mode = force_custom_plan; " +
		"PREPARE " + name + "(" + strings.Join(types, ", ") + ") AS " + sql + "; " +
		"EXPLAIN (FORMAT JSON) EXECUTE " + name + "(" + strings.Join(literals, ", ") + "); " +
		"DEALLOCATE " + name + "; ROLLBACK"
	results, err := conn.Conn().PgConn().Exec(ctx, script).ReadAll()
	const explainResult = 3 // BEGIN, SET, PREPARE, EXPLAIN
	if err != nil || len(results) <= explainResult || len(results[explainResult].Rows) != 1 {
		t.Fatalf("explain custom plan: %v", err)
	}
	return results[explainResult].Rows[0][0]
}

// snapshotSQLLiteral renders a delete's parameter as a PREPARE type and an
// EXECUTE literal. Only the types the deletes take are supported.
func snapshotSQLLiteral(t *testing.T, arg any) (typ, literal string) {
	t.Helper()
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
	switch v := arg.(type) {
	case int:
		return "int", strconv.Itoa(v)
	case string:
		return "text", quote(v)
	case []int:
		parts := make([]string, len(v))
		for i, n := range v {
			parts[i] = strconv.Itoa(n)
		}
		return "int[]", "ARRAY[" + strings.Join(parts, ", ") + "]::int[]"
	case []string:
		parts := make([]string, len(v))
		for i, s := range v {
			parts[i] = quote(s)
		}
		return "text[]", "ARRAY[" + strings.Join(parts, ", ") + "]::text[]"
	}
	t.Fatalf("snapshotSQLLiteral: unsupported parameter %T", arg)
	return "", ""
}

// TestSnapshotDeletesPlanPerRunDB checks that each delete plans for its own
// values on a connection whose statements would go generic (Check 3b), and that
// the batch leaves that connection's setting alone. A pool of one connection
// runs with plan_cache_mode = force_generic_plan, which stands for a pooled
// connection whose cached statements switched to a generic plan.
func TestSnapshotDeletesPlanPerRunDB(t *testing.T) {
	pool := newScannerTestPool(t)
	ctx := t.Context()
	config, err := pgxpool.ParseConfig(os.Getenv("SILO_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatalf("parse test database config: %v", err)
	}
	config.MaxConns = 1
	config.ConnConfig.RuntimeParams["plan_cache_mode"] = "force_generic_plan"
	// The check reads pg_prepared_statements, which only prepared statements
	// fill: pin the mode and a positive cache whatever default_query_exec_mode
	// the test URL sets (simple_protocol prepares nothing).
	config.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeCacheStatement
	config.ConnConfig.StatementCacheCapacity = 512
	generic, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatalf("open generic-plan pool: %v", err)
	}
	t.Cleanup(generic.Close)
	folderID := seedDeadRootTestFolder(t, pool, "movies", fmt.Sprintf("Snapshot plan per run %d", time.Now().UnixNano()))

	for _, a := range snapshotAdapters() {
		t.Run(a.table, func(t *testing.T) {
			if a.prunes {
				requireSnapshotReconcile(t, a, generic, folderID, []snapshotSpec{{path: "/lib/Show/Season 1"}, {path: "/lib/Show/Season 2"}}, "/lib/Show")
			} else if err := NewScannedRootRepository(generic).DeleteMissingByFolder(ctx, folderID, []string{"/lib/Show"}); err != nil {
				t.Fatalf("DeleteMissingByFolder: %v", err)
			}
			var generics, customs int64
			if err := generic.QueryRow(ctx, `
				SELECT generic_plans, custom_plans FROM pg_prepared_statements
				WHERE statement LIKE '%DELETE FROM ' || $1::text || '%'`, a.table).Scan(&generics, &customs); err != nil {
				t.Fatalf("read the plans of the %s delete: %v", a.table, err)
			}
			if generics != 0 || customs < 1 {
				t.Errorf("%s delete plans: generic %d custom %d, want generic 0 and custom >= 1", a.table, generics, customs)
			}
			var mode string
			if err := generic.QueryRow(ctx, `SELECT current_setting('plan_cache_mode')`).Scan(&mode); err != nil {
				t.Fatalf("read plan_cache_mode: %v", err)
			}
			if mode != "force_generic_plan" {
				t.Errorf("plan_cache_mode after the batch = %q, want force_generic_plan", mode)
			}
		})
	}
}

// snapshotReconcileRow is one stored snapshot row of a scan test.
type snapshotReconcileRow struct {
	columns   string
	xmin      string
	firstSeen time.Time
	lastSeen  time.Time
	fileCount int
}

// snapshotReconcileLibrary seeds a movies library with roots, stored as its
// library paths, and returns its folder and a scanner.
func snapshotReconcileLibrary(t *testing.T, roots ...string) (*pgxpool.Pool, *models.MediaFolder, *Scanner) {
	t.Helper()
	return snapshotReconcileLibraryOfType(t, "movies", roots...)
}

// snapshotReconcileLibraryOfType seeds a library of folderType with roots and
// returns its folder and a scanner.
func snapshotReconcileLibraryOfType(t *testing.T, folderType string, roots ...string) (*pgxpool.Pool, *models.MediaFolder, *Scanner) {
	t.Helper()
	pool := newScannerTestPool(t)
	folderID := seedDeadRootTestFolder(t, pool, folderType, fmt.Sprintf("Snapshot reconciliation %d", time.Now().UnixNano()))
	folder := &models.MediaFolder{ID: folderID, Type: folderType}
	snapshotReconcileSetPaths(t, pool, folder, roots)
	return pool, folder, NewScanner(NewFileRepository(pool), "", nil, 2, false, time.Hour)
}

// snapshotReconcileSetPaths commits paths as the library paths, as an admin's
// edit does, and sets them on folder, the copy a scan loads.
func snapshotReconcileSetPaths(t *testing.T, pool *pgxpool.Pool, folder *models.MediaFolder, paths []string) {
	t.Helper()
	paths = slices.Clone(paths)
	if _, err := catalog.NewFolderRepository(pool).Update(t.Context(), folder.ID, catalog.UpdateFolderInput{Paths: &paths}); err != nil {
		t.Fatalf("set library paths: %v", err)
	}
	folder.Paths = paths
}

// snapshotReconcileMovie writes one movie file in its own folder under root and
// returns that folder.
func snapshotReconcileMovie(t *testing.T, root, title string, seed byte) string {
	t.Helper()
	dir := filepath.Join(root, title)
	writeRelinkTestMedia(t, filepath.Join(dir, title+".mkv"), seed)
	return dir
}

func snapshotReconcileScan(t *testing.T, scan *Scanner, folder *models.MediaFolder) *ScanResult {
	t.Helper()
	result, err := scan.ScanFolder(t.Context(), folder)
	if err != nil {
		t.Fatalf("scan library: %v", err)
	}
	if result.Errors != 0 {
		t.Fatalf("scan errors = %d, want 0", result.Errors)
	}
	return result
}

// snapshotReconcileRead reads the group, location and group location the scan
// recorded at path, and requires wantRows of them.
func snapshotReconcileRead(t *testing.T, pool *pgxpool.Pool, folderID int, path string, wantRows int) map[string]snapshotReconcileRow {
	t.Helper()
	rows, err := pool.Query(t.Context(), `
		SELECT 'group', to_jsonb(s)::text, s.xmin::text, first_seen_at, last_seen_at, observed_file_count
		FROM scanned_media_groups s WHERE media_folder_id = $1 AND sample_observed_root_path = $2
		UNION ALL
		SELECT 'location', to_jsonb(s)::text, s.xmin::text, first_seen_at, last_seen_at, observed_file_count
		FROM observed_media_locations s WHERE media_folder_id = $1 AND observed_root_path = $2
		UNION ALL
		SELECT 'group_location', to_jsonb(s)::text, s.xmin::text, first_seen_at, last_seen_at, 0
		FROM media_group_locations s WHERE media_folder_id = $1 AND observed_root_path = $2`, folderID, path)
	if err != nil {
		t.Fatalf("read snapshots for %s: %v", path, err)
	}
	defer rows.Close()
	snapshots := make(map[string]snapshotReconcileRow)
	for rows.Next() {
		var table string
		var row snapshotReconcileRow
		if err := rows.Scan(&table, &row.columns, &row.xmin, &row.firstSeen, &row.lastSeen, &row.fileCount); err != nil {
			t.Fatalf("read snapshot row: %v", err)
		}
		if _, exists := snapshots[table]; exists {
			t.Fatalf("%s at %s: more than one row, want at most one", table, path)
		}
		snapshots[table] = row
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate snapshot rows: %v", err)
	}
	if len(snapshots) != wantRows {
		t.Errorf("snapshots at %s = %v, want %d rows", path, snapshots, wantRows)
	}
	return snapshots
}

// snapshotReconcileRootRows counts the root snapshots stored at path.
func snapshotReconcileRootRows(t *testing.T, pool *pgxpool.Pool, folderID int, path string) int {
	t.Helper()
	var rows int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM scanned_media_roots WHERE media_folder_id = $1 AND root_path = $2`, folderID, path).Scan(&rows); err != nil {
		t.Fatalf("count root snapshots at %s: %v", path, err)
	}
	return rows
}

func snapshotReconcileCheckFirstSeen(t *testing.T, before, after map[string]snapshotReconcileRow) {
	t.Helper()
	for table, previous := range before {
		if current, ok := after[table]; !ok || !current.firstSeen.Equal(previous.firstSeen) {
			t.Errorf("%s first_seen_at = %s (present %t), want %s", table, current.firstSeen, ok, previous.firstSeen)
		}
	}
}

func snapshotReconcileCheckUnchanged(t *testing.T, table string, before, after map[string]snapshotReconcileRow) {
	t.Helper()
	previous, hadRow := before[table]
	current, hasRow := after[table]
	if !hadRow || !hasRow || current.columns != previous.columns || current.xmin != previous.xmin {
		t.Errorf("%s row = %s xmin=%s (present %t), want %s xmin=%s (present %t)",
			table, current.columns, current.xmin, hasRow, previous.columns, previous.xmin, hadRow)
	}
}

// TestRescanRewritesChangedSnapshotsDB: a rescan writes the rows whose content
// changed, advances their last_seen_at and keeps their first_seen_at.
func TestRescanRewritesChangedSnapshotsDB(t *testing.T) {
	root := t.TempDir()
	x := snapshotReconcileMovie(t, root, "Alpha (2020)", 1)
	pool, folder, scan := snapshotReconcileLibrary(t, root)
	snapshotReconcileScan(t, scan, folder)
	before := snapshotReconcileRead(t, pool, folder.ID, x, 3)
	writeRelinkTestMedia(t, filepath.Join(x, "Alpha (2020) - 2160p.mkv"), 2)
	snapshotReconcileScan(t, scan, folder)
	after := snapshotReconcileRead(t, pool, folder.ID, x, 3)
	snapshotReconcileCheckFirstSeen(t, before, after)
	for _, table := range []string{"group", "location"} {
		if after[table].fileCount != 2 {
			t.Errorf("%s observed_file_count = %d, want 2", table, after[table].fileCount)
		}
		if !after[table].lastSeen.After(before[table].lastSeen) {
			t.Errorf("%s last_seen_at = %s, want after %s", table, after[table].lastSeen, before[table].lastSeen)
		}
	}
}

// TestPartialWalkKeepsUnseenSnapshotsDB: a scan that could not read part of the
// tree prunes nothing, and a scan that finds a row unchanged leaves it alone,
// whether it walks the library or scans one file.
func TestPartialWalkKeepsUnseenSnapshotsDB(t *testing.T) {
	root := t.TempDir()
	x := snapshotReconcileMovie(t, root, "Alpha (2020)", 1)
	y := snapshotReconcileMovie(t, root, "Beta (2021)", 2)
	pool, folder, scan := snapshotReconcileLibrary(t, root)
	snapshotReconcileScan(t, scan, folder)
	xBefore := snapshotReconcileRead(t, pool, folder.ID, x, 3)
	yBefore := snapshotReconcileRead(t, pool, folder.ID, y, 3)
	if err := os.RemoveAll(y); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "missing"), filepath.Join(root, "dangling")); err != nil {
		t.Fatal(err)
	}
	snapshotReconcileScan(t, scan, folder)
	yAfter := snapshotReconcileRead(t, pool, folder.ID, y, 3)
	xAfter := snapshotReconcileRead(t, pool, folder.ID, x, 3)
	for _, table := range []string{"group", "location", "group_location"} {
		snapshotReconcileCheckUnchanged(t, table, yBefore, yAfter)
		snapshotReconcileCheckUnchanged(t, table, xBefore, xAfter)
	}

	if err := scan.ScanFile(t.Context(), filepath.Join(x, "Alpha (2020).mkv"), folder); err != nil {
		t.Fatalf("scan file: %v", err)
	}
	xFile := snapshotReconcileRead(t, pool, folder.ID, x, 3)
	yFile := snapshotReconcileRead(t, pool, folder.ID, y, 3)
	for _, table := range []string{"group", "location", "group_location"} {
		snapshotReconcileCheckUnchanged(t, table, xBefore, xFile)
		snapshotReconcileCheckUnchanged(t, table, yBefore, yFile)
	}
}

// TestCompleteRescanPrunesUnseenSnapshotsDB: a complete rescan deletes the
// snapshots of what it did not see, including the root snapshot, which the
// healthy full-scan prune removes.
func TestCompleteRescanPrunesUnseenSnapshotsDB(t *testing.T) {
	for _, emptyScope := range []bool{false, true} {
		name := "removed_movie"
		if emptyScope {
			name = "scope_without_media"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			xRoot, yRoot := root, root
			if emptyScope {
				xRoot, yRoot = filepath.Join(root, "R1"), filepath.Join(root, "R2")
			}
			x := snapshotReconcileMovie(t, xRoot, "Alpha (2020)", 1)
			y := snapshotReconcileMovie(t, yRoot, "Beta (2021)", 2)
			roots := []string{xRoot}
			if emptyScope {
				roots = append(roots, yRoot)
			}
			pool, folder, scan := snapshotReconcileLibrary(t, roots...)
			snapshotReconcileScan(t, scan, folder)
			snapshotReconcileRead(t, pool, folder.ID, x, 3)
			snapshotReconcileRead(t, pool, folder.ID, y, 3)
			if got := snapshotReconcileRootRows(t, pool, folder.ID, y); got != 1 {
				t.Fatalf("root snapshots at %s = %d, want 1", y, got)
			}
			if err := os.RemoveAll(y); err != nil {
				t.Fatal(err)
			}
			if emptyScope {
				if err := os.WriteFile(filepath.Join(yRoot, "notes.txt"), []byte("notes"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			snapshotReconcileScan(t, scan, folder)
			snapshotReconcileRead(t, pool, folder.ID, y, 0)
			snapshotReconcileRead(t, pool, folder.ID, x, 3)
			if got := snapshotReconcileRootRows(t, pool, folder.ID, y); got != 0 {
				t.Errorf("root snapshots at %s after the complete rescan = %d, want 0", y, got)
			}
			if got := snapshotReconcileRootRows(t, pool, folder.ID, x); got != 1 {
				t.Errorf("root snapshots at %s after the complete rescan = %d, want 1", x, got)
			}
		})
	}
}

// A file scan can import the next episode after the directory scan loads
// its batch but before that episode is checked for a rename.
func TestScanPreservesConcurrentImportDB(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	show := filepath.Join(root, "Show")
	first := filepath.Join(show, "Season 1", "Show S01E01.mkv")
	next := filepath.Join(show, "Season 1", "Show S01E02.mkv")
	writeRelinkTestMedia(t, first, 1)
	pool, folder, scan := snapshotReconcileLibraryOfType(t, "series", root)
	snapshotReconcileScan(t, scan, folder)
	writeRelinkTestMedia(t, next, 2)
	// One worker visits the first file before trying to import the second.
	scan.SetWorkers(1)
	stamp := time.Now().Add(-time.Hour)
	if err := os.Chtimes(first, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	other := NewScanner(NewFileRepository(pool), "", nil, 1, false, time.Hour)
	scan.markerFetcher = func(ctx context.Context, _ string) *IntroCreditsMarkers {
		err := NewMediaIdentityOverrideRepository(pool).Upsert(ctx, models.MediaIdentityOverride{
			MediaFolderID: folder.ID, Scope: "file", FilePath: next, ForcedTitle: "Other", ForcedTvdbID: "123",
		})
		if err != nil {
			t.Errorf("override: %v", err)
		} else if err := other.ScanFile(ctx, next, folder); err != nil {
			t.Errorf("concurrent import: %v", err)
		}
		return nil
	}
	result, err := scan.ScanSubtree(ctx, folder, show)
	if err != nil || result.Errors != 1 {
		t.Errorf("want one concurrent write conflict: %+v, %v", result, err)
	}
	location, err := NewObservedLocationRepository(pool).Get(ctx, folder.ID, show)
	if err != nil || location == nil || location.ContentGroupCount != 2 || location.PrimaryContentGroupKey != "" {
		t.Errorf("concurrent import lost its split location: %+v, %v", location, err)
	}
}

func scanTemporarilyAbsentFile(t *testing.T, scan *Scanner, outer *models.MediaFolder, dest string) {
	t.Helper()
	ctx := t.Context()
	away := filepath.Join(t.TempDir(), "away.mkv")
	if err := os.Rename(dest, away); err != nil {
		t.Fatal(err)
	}
	if err := scan.ScanFile(ctx, dest, outer); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(away, dest); err != nil {
		t.Fatal(err)
	}
}

func checkNestedRenameRecovery(t *testing.T, vanished bool) {
	t.Helper()
	ctx := t.Context()
	root := t.TempDir()
	nested := filepath.Join(root, "Movies")
	dir := snapshotReconcileMovie(t, nested, "Harbor (2025)", 1)
	pool, outer, scan := snapshotReconcileLibraryOfType(t, "movies", root)
	_, inner, innerScan := snapshotReconcileLibraryOfType(t, "movies", nested)
	snapshotReconcileScan(t, scan, outer)
	dest := filepath.Join(dir, "Harbor (2025) - 1080p.mkv")
	if err := os.Rename(filepath.Join(dir, "Harbor (2025).mkv"), dest); err != nil {
		t.Fatal(err)
	}
	interruptBeforeSnapshots(t, pool, outer.ID, "scanned_media_roots", func(ctx context.Context) error {
		return scan.ScanFile(ctx, dest, outer)
	})
	moved, err := scan.fileRepo.GetByPath(ctx, dest)
	if err != nil || !providerCheckPending(scanStateFromMediaFile(moved)) {
		t.Fatalf("want pending rename repair: %+v, %v", moved, err)
	}
	if vanished {
		scanTemporarilyAbsentFile(t, scan, outer, dest)
	} else {
		snapshotReconcileScan(t, scan, outer)
	}
	snapshotReconcileScan(t, innerScan, inner)
	after, err := innerScan.fileRepo.GetByPath(ctx, dest)
	if err != nil || after.ID != moved.ID || after.MediaFolderID != inner.ID {
		t.Fatalf("nested scan did not inherit repaired file: %+v, %v", after, err)
	}
}

func TestScanNestedLibrariesDB(t *testing.T) {
	t.Run("interrupted rename", func(t *testing.T) { checkNestedRenameRecovery(t, false) })
	t.Run("interrupted rename then vanished", func(t *testing.T) { checkNestedRenameRecovery(t, true) })

	ctx := t.Context()
	outerRoot := t.TempDir()
	innerRoot := filepath.Join(outerRoot, "Movies")
	dir := snapshotReconcileMovie(t, innerRoot, "Harbor (2025)", 1)
	path := filepath.Join(dir, "Harbor (2025).mkv")
	pool, outer, outerScan := snapshotReconcileLibraryOfType(t, "movies", outerRoot)
	_, inner, innerScan := snapshotReconcileLibraryOfType(t, "movies", innerRoot)
	snapshotReconcileScan(t, outerScan, outer)
	before, err := outerScan.fileRepo.GetByPath(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	snapshotReconcileScan(t, innerScan, inner)
	after, err := innerScan.fileRepo.GetByPath(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if before.ID != after.ID || after.MediaFolderID != inner.ID {
		t.Fatalf("want file %d in nested library %d, got file %d in %d", before.ID, inner.ID, after.ID, after.MediaFolderID)
	}
	snapshotReconcileRead(t, pool, inner.ID, dir, 3)

	// Single-file handoff must not treat a settled row as a new import.
	if _, err := pool.Exec(ctx, `UPDATE media_files SET codec_video='h264', duration=500,
       edition_raw='Festival Cut', edition_key='festival-cut', edition_source='import'
       WHERE id=$1`, before.ID); err != nil {
		t.Fatal(err)
	}
	for _, owner := range []*models.MediaFolder{outer, inner} {
		if err := outerScan.ScanFile(ctx, path, owner); err != nil {
			t.Fatal(err)
		}
		row, err := outerScan.fileRepo.GetByPath(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		if row.ID != before.ID || row.MediaFolderID != owner.ID || row.CodecVideo != "h264" || row.Duration != 500 || row.EditionKey != "festival-cut" || row.EditionSource != "import" {
			t.Fatalf("handoff to %d got file %d folder %d codec %q duration %d edition %q source %q", owner.ID, row.ID, row.MediaFolderID, row.CodecVideo, row.Duration, row.EditionKey, row.EditionSource)
		}
	}

	// The outer library sees a rename first. The inner library still
	// has a matching move source, but the new path already has a row.
	dest := filepath.Join(dir, "Harbor (2025) - 1080p.mkv")
	if err := os.Rename(path, dest); err != nil {
		t.Fatal(err)
	}
	snapshotReconcileScan(t, outerScan, outer)
	snapshotReconcileScan(t, innerScan, inner)
	renamed, err := innerScan.fileRepo.GetByPath(ctx, dest)
	if err != nil || renamed.MediaFolderID != inner.ID {
		t.Fatalf("nested library did not take over renamed path: %+v, %v", renamed, err)
	}
	old, err := innerScan.fileRepo.GetByPath(ctx, path)
	if err != nil || old.MissingSince == nil || movePending(old.IdentityJSON) {
		t.Fatalf("old path should age out normally: %+v, %v", old, err)
	}

	// A single-file scan sees all paths, even rows from other libraries.
	// It must leave an unfinished move with the library that owns it.
	if err := innerScan.fileRepo.holdMoveSource(ctx, scanStateFromMediaFile(renamed)); err != nil {
		t.Fatal(err)
	}
	if err := outerScan.ScanFile(ctx, dest, outer); !errors.Is(err, errScanIdentityChanged) {
		t.Fatalf("want conflict on held destination, got %v", err)
	}
	held, err := innerScan.fileRepo.GetByPath(ctx, dest)
	if err != nil || held.MediaFolderID != inner.ID || !movePending(held.IdentityJSON) {
		t.Fatalf("foreign scan cleared the move hold: %+v, %v", held, err)
	}
}

// TestFullScanWritesRootPromotedAboveLibraryFolderDB: an episode file with no
// show title in its name, directly in a series library folder, has the library
// folder as its candidate root (applyFilenameSeriesIdentity gives a titled
// file its own root instead). Under a same-named tagged show folder, promotion
// climbs past that root and infers the show folder. The full scan walked every
// file that root counts, so it stores the root's snapshot, as it stored every
// inferred root before scans filtered their writes by scope.
func TestFullScanWritesRootPromotedAboveLibraryFolderDB(t *testing.T) {
	show := filepath.Join(t.TempDir(), "The Bay (2019) {tvdb-368807}")
	library := filepath.Join(show, "The Bay (2019)")
	writeRelinkTestMedia(t, filepath.Join(library, "S01E01.mkv"), 1)
	pool, folder, scan := snapshotReconcileLibraryOfType(t, "series", library)

	result := snapshotReconcileScan(t, scan, folder)
	var inferred []string
	for _, observation := range result.RootObservations {
		inferred = append(inferred, observation.RootPath)
	}
	if !slices.Contains(inferred, show) {
		t.Fatalf("scan inferred roots %v, want %s among them: the library folder no longer resolves above itself", inferred, show)
	}
	if got := snapshotReconcileRootRows(t, pool, folder.ID, show); got != 1 {
		t.Errorf("root snapshots at %s after the full scan = %d, want 1", show, got)
	}
}

// TestFullScanWritesPromotedGroupRowsDB: a series library folder inside a
// same-named tagged show folder has its group rooted at the show folder, above
// the library path. A full scan writes that group's three snapshots as it writes
// the root's, and the next full scan updates them when an episode is added, with
// no single-file scan in between.
func TestFullScanWritesPromotedGroupRowsDB(t *testing.T) {
	show := filepath.Join(t.TempDir(), "The Bay (2019) {tvdb-368807}")
	library := filepath.Join(show, "The Bay (2019)")
	writeRelinkTestMedia(t, filepath.Join(library, "S01E01.mkv"), 1)
	pool, folder, scan := snapshotReconcileLibraryOfType(t, "series", library)

	snapshotReconcileScan(t, scan, folder)
	before := snapshotReconcileRead(t, pool, folder.ID, show, 3)
	for _, table := range []string{"group", "location"} {
		if before[table].fileCount != 1 {
			t.Errorf("%s observed_file_count after the first full scan = %d, want 1", table, before[table].fileCount)
		}
	}

	writeRelinkTestMedia(t, filepath.Join(library, "S01E02.mkv"), 2)
	snapshotReconcileScan(t, scan, folder)
	after := snapshotReconcileRead(t, pool, folder.ID, show, 3)
	snapshotReconcileCheckFirstSeen(t, before, after)
	for _, table := range []string{"group", "location"} {
		if after[table].fileCount != 2 {
			t.Errorf("%s observed_file_count after the second full scan = %d, want 2", table, after[table].fileCount)
		}
	}
	// The group location holds only the group key and the primary flag, which
	// the added episode leaves as they were.
	snapshotReconcileCheckUnchanged(t, "group_location", before, after)
}

// TestSnapshotSweepKeepsRowsBackedByFilesDB: a series library folder inside a
// same-named tagged show folder has its group rooted at the show folder, above
// every library path. A single-file scan writes the three snapshots there, and
// neither a full scan nor a sweep deletes them while a file inside the library
// backs them, whether or not the file is marked missing (an offline root's
// files stay marked missing and keep their rows).
func TestSnapshotSweepKeepsRowsBackedByFilesDB(t *testing.T) {
	setup := func(t *testing.T) (pool *pgxpool.Pool, folder *models.MediaFolder, scan *Scanner, show string, before map[string]snapshotReconcileRow) {
		t.Helper()
		show = filepath.Join(t.TempDir(), "The Bay (2019) {tvdb-368807}")
		library := filepath.Join(show, "The Bay (2019)")
		episode := filepath.Join(library, "S01E01.mkv")
		writeRelinkTestMedia(t, episode, 1)
		pool, folder, scan = snapshotReconcileLibraryOfType(t, "series", library)
		if err := scan.ScanFile(t.Context(), episode, folder); err != nil {
			t.Fatalf("scan episode: %v", err)
		}
		return pool, folder, scan, show, snapshotReconcileRead(t, pool, folder.ID, show, 3)
	}
	unchanged := func(t *testing.T, pool *pgxpool.Pool, folderID int, show string, before map[string]snapshotReconcileRow) {
		t.Helper()
		after := snapshotReconcileRead(t, pool, folderID, show, 3)
		for _, table := range []string{"group", "location", "group_location"} {
			snapshotReconcileCheckUnchanged(t, table, before, after)
		}
	}

	t.Run("full_scan", func(t *testing.T) {
		pool, folder, scan, show, before := setup(t)
		snapshotReconcileScan(t, scan, folder)
		unchanged(t, pool, folder.ID, show, before)
	})

	t.Run("missing_file", func(t *testing.T) {
		pool, folder, _, show, before := setup(t)
		if _, err := pool.Exec(t.Context(), `UPDATE media_files SET missing_since = now() WHERE media_folder_id = $1`, folder.ID); err != nil {
			t.Fatalf("mark the file missing: %v", err)
		}
		roots := slices.Clone(folder.Paths)
		for table, sweep := range map[string]func() error{
			"group": func() error {
				return NewScannedGroupRepository(pool).DeleteOutsideRoots(t.Context(), folder.ID, roots, folder.Paths)
			},
			"location": func() error {
				return NewObservedLocationRepository(pool).DeleteOutsideRoots(t.Context(), folder.ID, roots, folder.Paths)
			},
			"group_location": func() error {
				return NewGroupLocationRepository(pool).DeleteOutsideRoots(t.Context(), folder.ID, roots, folder.Paths)
			},
		} {
			if err := sweep(); err != nil {
				t.Fatalf("%s sweep: %v", table, err)
			}
		}
		unchanged(t, pool, folder.ID, show, before)
	})
}

// snapshotReconcileRootFileCount returns observed_file_count of the root
// snapshot stored at path and fails the test when there is none.
func snapshotReconcileRootFileCount(t *testing.T, pool *pgxpool.Pool, folderID int, path string) int {
	t.Helper()
	var count int
	if err := pool.QueryRow(t.Context(), `SELECT observed_file_count FROM scanned_media_roots WHERE media_folder_id = $1 AND root_path = $2`, folderID, path).Scan(&count); err != nil {
		t.Fatalf("read the root snapshot at %s: %v", path, err)
	}
	return count
}

// TestSubtreeScanKeepsRootAboveItsScopeDB: a scan of one season's folder infers
// the show's root and group from that season's files alone, so their file counts
// are partial. The subtree scan must leave the stored root and the three group
// snapshots as the full scan wrote them, whether or not its own walk could read
// everything.
func TestSubtreeScanKeepsRootAboveItsScopeDB(t *testing.T) {
	for _, partialWalk := range []bool{false, true} {
		name := "complete_walk"
		if partialWalk {
			name = "partial_walk"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			show := filepath.Join(root, "Show")
			season := filepath.Join(show, "Season 1")
			writeRelinkTestMedia(t, filepath.Join(season, "Show S01E01.mkv"), 1)
			writeRelinkTestMedia(t, filepath.Join(show, "Season 2", "Show S02E01.mkv"), 2)
			pool, folder, scan := snapshotReconcileLibraryOfType(t, "series", root)
			snapshotReconcileScan(t, scan, folder)
			if got := snapshotReconcileRootFileCount(t, pool, folder.ID, show); got != 2 {
				t.Fatalf("root snapshot at %s after the full scan counts %d files, want 2", show, got)
			}
			groupsBefore := snapshotReconcileRead(t, pool, folder.ID, show, 3)

			if partialWalk {
				if err := os.Symlink(filepath.Join(root, "missing"), filepath.Join(season, "dangling")); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := scan.ScanSubtree(t.Context(), folder, season); err != nil {
				t.Fatalf("scan subtree: %v", err)
			}
			if got := snapshotReconcileRootFileCount(t, pool, folder.ID, show); got != 2 {
				t.Errorf("root snapshot at %s after the subtree scan counts %d files, want 2: the scan wrote the root it inferred from one season", show, got)
			}
			groupsAfter := snapshotReconcileRead(t, pool, folder.ID, show, 3)
			for _, table := range []string{"group", "location", "group_location"} {
				snapshotReconcileCheckUnchanged(t, table, groupsBefore, groupsAfter)
			}
		})
	}
}

// TestSnapshotUpsertStampsOneTimePerStatementDB: one Reconcile stamps every row
// it writes with the same time, and a new row's first_seen_at equals its
// last_seen_at. clock_timestamp() would give each row its own.
func TestSnapshotUpsertStampsOneTimePerStatementDB(t *testing.T) {
	const rows = 200
	for _, a := range snapshotAdapters() {
		t.Run(a.table, func(t *testing.T) {
			pool := newScannerTestPool(t)
			folderID := seedDeadRootTestFolder(t, pool, "movies", fmt.Sprintf("Snapshot stamp %s %d", a.table, time.Now().UnixNano()))
			specs := make([]snapshotSpec, rows)
			for i := range specs {
				specs[i] = snapshotSpec{path: fmt.Sprintf("/lib/Show/Season %03d", i)}
			}
			requireSnapshotReconcile(t, a, pool, folderID, specs, "")
			inserted := readSnapshotRows(t, pool, a, folderID)
			if len(inserted) != rows {
				t.Fatalf("%s rows = %d, want %d", a.table, len(inserted), rows)
			}
			stamp := inserted[specs[0].path].lastSeen
			for path, state := range inserted {
				if !state.firstSeen.Equal(stamp) || !state.lastSeen.Equal(stamp) {
					t.Fatalf("%s %s first_seen_at %s last_seen_at %s, want both %s as in the batch's other rows", a.table, path, state.firstSeen, state.lastSeen, stamp)
				}
			}

			for i := range specs {
				specs[i].variant = 1
			}
			requireSnapshotReconcile(t, a, pool, folderID, specs, "")
			updated := readSnapshotRows(t, pool, a, folderID)
			restamp := updated[specs[0].path].lastSeen
			if !restamp.After(stamp) {
				t.Fatalf("%s last_seen_at after the update = %s, want after %s", a.table, restamp, stamp)
			}
			for path, state := range updated {
				if !state.lastSeen.Equal(restamp) || !state.firstSeen.Equal(stamp) {
					t.Fatalf("%s %s first_seen_at %s last_seen_at %s, want first_seen_at %s kept and last_seen_at %s as in the batch's other rows", a.table, path, state.firstSeen, state.lastSeen, stamp, restamp)
				}
			}
		})
	}
}

// TestLibraryPathReplacementPrunesRemovedPathSnapshotsDB: a complete scan deletes
// the snapshots under a library path the admin removed and keeps those under an
// offline root; a scan that loaded the paths before an edit deletes nothing, so
// it cannot remove the snapshots the scan of the edit wrote under the new path.
// The root names sort differently in byte order (B-root, Z-root, a-root) and in
// en_US order (a-root, B-root, Z-root), so a sweep that compared the paths in the
// database's own order could find equal sets unequal and delete nothing.
func TestLibraryPathReplacementPrunesRemovedPathSnapshotsDB(t *testing.T) {
	roots := func() (aRoot, bRoot, cRoot string) {
		root := t.TempDir()
		return filepath.Join(root, "a-root"), filepath.Join(root, "B-root"), filepath.Join(root, "Z-root")
	}

	t.Run("unreachable_replacement_defers_cleanup_until_recovery", func(t *testing.T) {
		aRoot, bRoot, _ := roots()
		a := snapshotReconcileMovie(t, aRoot, "Alpha (2020)", 1)
		pool, folder, scan := snapshotReconcileLibrary(t, aRoot)
		snapshotReconcileScan(t, scan, folder)

		checkOldPath := func(wantFiles, wantSnapshots int) {
			t.Helper()
			files, err := NewFileRepository(pool).GetByFolderAndPathPrefix(t.Context(), folder.ID, aRoot)
			if err != nil {
				t.Fatal(err)
			}
			if len(files) != wantFiles {
				t.Errorf("old path has %d files, want %d", len(files), wantFiles)
			}
			snapshotReconcileRead(t, pool, folder.ID, a, wantSnapshots)
		}
		checkOldPath(1, 3)
		snapshotReconcileSetPaths(t, pool, folder, []string{bRoot})

		dropAt := func(phase string) context.Context {
			return WithProgressReporter(t.Context(), func(update ProgressUpdate) {
				if update.Phase == phase && update.CurrentScope == bRoot {
					if err := os.RemoveAll(bRoot); err != nil {
						t.Fatal(err)
					}
				}
			})
		}
		checkOutage := func(ctx context.Context) *ScanResult {
			t.Helper()
			result, err := scan.ScanFolder(ctx, folder)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(result.UnreachableRoots, folder.Paths) || result.FilesDeleted != 0 {
				t.Errorf("unreachable roots = %v, deleted = %d, want [%s] and 0", result.UnreachableRoots, result.FilesDeleted, bRoot)
			}
			checkOldPath(1, 3)
			warning, err := catalog.NewFolderRepository(pool).GetScanWarning(ctx, folder.ID)
			if err != nil || warning.Code == nil || *warning.Code != "dead_root" {
				t.Fatalf("scan warning = %+v, %v, want dead_root", warning, err)
			}
			return result
		}

		// Lose the replacement before the walk, retry while it is still
		// offline, then disconnect before the movie or its extra is read.
		snapshotReconcileMovie(t, bRoot, "Beta (2021)", 2)
		checkOutage(dropAt("walking"))
		checkOutage(t.Context())
		snapshotReconcileMovie(t, bRoot, "Beta (2021)", 2)
		checkOutage(dropAt("processing"))
		dir := snapshotReconcileMovie(t, bRoot, "Beta (2021)", 2)
		writeRelinkTestMedia(t, filepath.Join(dir, "Extras", "making-of.mkv"), 3)
		// The scanner commits this retirement before the extra fails.
		score := writeNoVideoTestFile(t, bRoot, "Score (2021)", "Score (2021).mkv")
		seedAudioOnlyMovieRow(t, scan.fileRepo, folder.ID, score)
		scan.ffprobePath = writeNoVideoTestProbe(t).path
		if result := checkOutage(dropAt("reconciling")); result.Missing != 1 {
			t.Errorf("missing = %d, want 1 retired file", result.Missing)
		}

		b := snapshotReconcileMovie(t, bRoot, "Beta (2021)", 2)
		snapshotReconcileScan(t, scan, folder)
		checkOldPath(0, 0)
		snapshotReconcileRead(t, pool, folder.ID, b, 3)
	})

	t.Run("removed_path_pruned_offline_root_kept", func(t *testing.T) {
		aRoot, bRoot, cRoot := roots()
		a := snapshotReconcileMovie(t, aRoot, "Alpha (2020)", 1)
		b := snapshotReconcileMovie(t, bRoot, "Beta (2021)", 2)
		c := snapshotReconcileMovie(t, cRoot, "Gamma (2022)", 3)
		pool, folder, scan := snapshotReconcileLibrary(t, aRoot, bRoot)
		snapshotReconcileScan(t, scan, folder)
		aBefore := snapshotReconcileRead(t, pool, folder.ID, a, 3)
		snapshotReconcileRead(t, pool, folder.ID, b, 3)
		snapshotReconcileSetPaths(t, pool, folder, []string{aRoot, cRoot})
		snapshotReconcileScan(t, scan, folder)
		snapshotReconcileRead(t, pool, folder.ID, b, 0)
		aAfter := snapshotReconcileRead(t, pool, folder.ID, a, 3)
		snapshotReconcileCheckFirstSeen(t, aBefore, aAfter)
		cBefore := snapshotReconcileRead(t, pool, folder.ID, c, 3)
		if err := os.RemoveAll(cRoot); err != nil {
			t.Fatal(err)
		}
		result := snapshotReconcileScan(t, scan, folder)
		if len(result.UnreachableRoots) != 1 || result.UnreachableRoots[0] != cRoot {
			t.Errorf("unreachable roots = %v, want [%s]", result.UnreachableRoots, cRoot)
		}
		cAfter := snapshotReconcileRead(t, pool, folder.ID, c, 3)
		for _, table := range []string{"group", "location", "group_location"} {
			snapshotReconcileCheckUnchanged(t, table, cBefore, cAfter)
		}
	})

	t.Run("stale_scan_keeps_new_path_rows", func(t *testing.T) {
		aRoot, bRoot, cRoot := roots()
		snapshotReconcileMovie(t, aRoot, "Alpha (2020)", 1)
		snapshotReconcileMovie(t, bRoot, "Beta (2021)", 2)
		c := snapshotReconcileMovie(t, cRoot, "Gamma (2022)", 3)
		pool, folder, scan := snapshotReconcileLibrary(t, aRoot, bRoot)
		snapshotReconcileScan(t, scan, folder)
		// The scan that loaded the old paths and is still running.
		stale := *folder
		snapshotReconcileSetPaths(t, pool, folder, []string{aRoot, cRoot})
		// The scan the edit enqueued writes the new path's snapshots.
		snapshotReconcileScan(t, scan, folder)
		cBefore := snapshotReconcileRead(t, pool, folder.ID, c, 3)
		// The old scan reaches its sweep.
		snapshotReconcileScan(t, scan, &stale)
		cAfter := snapshotReconcileRead(t, pool, folder.ID, c, 3)
		for _, table := range []string{"group", "location", "group_location"} {
			snapshotReconcileCheckUnchanged(t, table, cBefore, cAfter)
		}
	})

	t.Run("empty_roots_refused", func(t *testing.T) {
		aRoot, _, _ := roots()
		a := snapshotReconcileMovie(t, aRoot, "Alpha (2020)", 1)
		pool, folder, scan := snapshotReconcileLibrary(t, aRoot)
		snapshotReconcileScan(t, scan, folder)
		before := snapshotReconcileRead(t, pool, folder.ID, a, 3)
		sweeps := map[string]func() error{
			"group": func() error {
				return NewScannedGroupRepository(pool).DeleteOutsideRoots(t.Context(), folder.ID, nil, folder.Paths)
			},
			"location": func() error {
				return NewObservedLocationRepository(pool).DeleteOutsideRoots(t.Context(), folder.ID, nil, folder.Paths)
			},
			"group_location": func() error {
				return NewGroupLocationRepository(pool).DeleteOutsideRoots(t.Context(), folder.ID, []string{}, folder.Paths)
			},
		}
		for table, sweep := range sweeps {
			if err := sweep(); err == nil {
				t.Errorf("%s sweep over no roots = nil, want an error", table)
			}
		}
		after := snapshotReconcileRead(t, pool, folder.ID, a, 3)
		for _, table := range []string{"group", "location", "group_location"} {
			snapshotReconcileCheckUnchanged(t, table, before, after)
		}
	})
}

func TestFullScanReportsOfflineNestedRootsDB(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "library")
	child := filepath.Join(parent, "child")
	item := snapshotReconcileMovie(t, child, "Alpha (2020)", 1)
	pool, folder, scan := snapshotReconcileLibrary(t, parent, child)
	snapshotReconcileScan(t, scan, folder)

	// The child looks empty at the first probe. Both mounts disappear
	// before the walk, so the second probe supersedes that diagnosis.
	if err := os.RemoveAll(item); err != nil {
		t.Fatal(err)
	}
	ctx := WithProgressReporter(t.Context(), func(update ProgressUpdate) {
		if update.Phase == "walking" && update.CurrentScope == parent {
			if err := os.RemoveAll(parent); err != nil {
				t.Fatal(err)
			}
		}
	})
	result, err := scan.ScanFolder(ctx, folder)
	if err != nil {
		t.Fatal(err)
	}
	if result.MissingSkippedProtected != 1 {
		t.Errorf("protected files = %d, want 1", result.MissingSkippedProtected)
	}
	warning, err := catalog.NewFolderRepository(pool).GetScanWarning(ctx, folder.ID)
	if err != nil {
		t.Fatal(err)
	}
	if warning.Code == nil || *warning.Code != "dead_root" || warning.Message == nil {
		t.Fatal("expected a dead_root warning with a message")
	}
	if strings.Count(*warning.Message, child) != 1 {
		t.Errorf("expected the offline child exactly once in %q", *warning.Message)
	}
}

func TestFullScanCountsUnseenFilesOnceWhenOneRootDropsDB(t *testing.T) {
	dir := t.TempDir()
	first, second := filepath.Join(dir, "first"), filepath.Join(dir, "second")
	unseen := snapshotReconcileMovie(t, first, "Alpha (2020)", 1)
	snapshotReconcileMovie(t, first, "Beta (2021)", 2)
	snapshotReconcileMovie(t, second, "Gamma (2022)", 3)
	_, folder, scan := snapshotReconcileLibrary(t, first, second)
	snapshotReconcileScan(t, scan, folder)

	// One file disappears before the walk. Its root drops after the walk,
	// while the other root stays reachable for folder-wide reconciliation.
	if err := os.Rename(unseen, filepath.Join(dir, "aside")); err != nil {
		t.Fatal(err)
	}
	dropRoot := sync.OnceFunc(func() {
		if err := os.Rename(first, filepath.Join(dir, "offline")); err != nil {
			t.Error(err)
		}
	})
	ctx := WithProgressReporter(t.Context(), func(update ProgressUpdate) {
		if update.Phase == "processing" && update.CurrentScope == first {
			dropRoot()
		}
	})
	result, err := scan.ScanFolder(ctx, folder)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(result.UnreachableRoots, []string{first}) || result.MissingSkippedProtected != 1 || result.Missing != 0 {
		t.Fatalf("unreachable roots = %v, protected = %d, missing = %d; want [%s], 1, 0",
			result.UnreachableRoots, result.MissingSkippedProtected, result.Missing, first)
	}
}

func TestFullScanPreservesCatalogItemForRenewedMoveDB(t *testing.T) {
	t.Run("populated", func(t *testing.T) { checkRenewedMove(t, false) })
	t.Run("confirmed empty", func(t *testing.T) { checkRenewedMove(t, true) })
}

func checkRenewedMove(t *testing.T, empty bool) {
	t.Helper()
	ctx := t.Context()
	root := t.TempDir()
	path := filepath.Join(snapshotReconcileMovie(t, root, "Alpha (2020)", 1), "Alpha (2020).mkv")
	snapshotReconcileMovie(t, root, "Keeper (2021)", 2)
	pool, folder, scan := snapshotReconcileLibrary(t, root)
	snapshotReconcileScan(t, scan, folder)
	file, err := scan.fileRepo.GetByPath(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := seedRelinkItem(t, pool, folder.Type, strconv.Itoa(file.ID))
	if _, err := pool.Exec(ctx, "UPDATE media_files SET content_id = $1 WHERE id = $2", id, file.ID); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, filepath.Join(t.TempDir(), "moved.mkv")); err != nil {
		t.Fatal(err)
	}
	if err := scan.fileRepo.MarkMissing(ctx, file.ID, path, time.Now().Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}

	// The file is already beyond the removal grace. A different scan selects
	// it for a move after this scan took its inventory.
	renew := sync.OnceFunc(func() {
		if err := scan.fileRepo.holdMoveSource(ctx, scanStateFromMediaFile(file)); err != nil {
			t.Error(err)
		}
	})
	full := NewScanner(scan.fileRepo, "", nil, 2, true, time.Hour)
	result, err := full.ScanFolder(WithProgressReporter(ctx, func(update ProgressUpdate) {
		if update.Phase == "reconciling" && update.CurrentScope == "folder" {
			renew()
		}
	}), folder)
	if err != nil {
		t.Fatal(err)
	}
	var linked bool
	if err := pool.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM media_items JOIN media_files USING (content_id) WHERE content_id = $1 AND media_files.id = $2)", id, file.ID).Scan(&linked); err != nil {
		t.Fatal(err)
	}
	if !linked || result.ItemsDeleted != 0 || result.FilesDeleted != 0 {
		t.Fatalf("renewed move lost its title or file: linked=%v, deleted items=%d files=%d", linked, result.ItemsDeleted, result.FilesDeleted)
	}
	// A confirmed empty root deletes the files before membership cleanup.
	wantFiles := 1
	if empty {
		if err := os.Rename(root, filepath.Join(t.TempDir(), "aside")); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(root, 0755); err != nil {
			t.Fatal(err)
		}
		if err := scan.folderRepo.AllowEmptyCleanupOnce(ctx, folder.ID); err != nil {
			t.Fatal(err)
		}
		wantFiles = 2
	}
	if next := snapshotReconcileScan(t, full, folder); next.ItemsDeleted != 1 || next.FilesDeleted != wantFiles {
		t.Fatalf("abandoned move: deleted items=%d files=%d, want one item and %d files", next.ItemsDeleted, next.FilesDeleted, wantFiles)
	}
}

// failFirstQuery cancels the first query whose SQL contains match, as a
// dropped connection or statement timeout would.
type failFirstQuery struct {
	match string
	once  sync.Once
}

func (h *failFirstQuery) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if !strings.Contains(data.SQL, h.match) {
		return ctx
	}
	failed := false
	h.once.Do(func() { failed = true })
	if !failed {
		return ctx
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	return canceled
}

func (*failFirstQuery) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// A full walk that could not look up a moved file's candidates never learns
// which held source it came from. It must not sweep that source as
// abandoned, or the retry loses the row that the destination should keep.
func TestFullScanKeepsHeldMoveWhenCandidateLookupFailsDB(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	source := filepath.Join(snapshotReconcileMovie(t, root, "Alpha (2020)", 1), "Alpha (2020).mkv")
	snapshotReconcileMovie(t, root, "Keeper (2021)", 2)
	_, folder, scan := snapshotReconcileLibrary(t, root)
	snapshotReconcileScan(t, scan, folder)
	file, err := scan.fileRepo.GetByPath(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(root, "Alpha (2020) Moved", "Alpha (2020).mkv")
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(source, destination); err != nil {
		t.Fatal(err)
	}
	// An earlier move attempt held the source after it was already missing.
	if err := scan.fileRepo.MarkMissing(ctx, file.ID, source, time.Now().Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if file, err = scan.fileRepo.GetByPath(ctx, source); err != nil {
		t.Fatal(err)
	}
	if err := scan.fileRepo.holdMoveSource(ctx, scanStateFromMediaFile(file)); err != nil {
		t.Fatal(err)
	}

	cfg, err := pgxpool.ParseConfig(os.Getenv("SILO_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Tracer = &failFirstQuery{match: "file_hash = $1 AND file_size = $2 AND extra_id IS NULL"}
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)
	// Immediate trash cleanup would delete any missing row this walk abandons.
	interrupted := NewScanner(NewFileRepository(traced), "", nil, 1, true, 0)
	result, err := interrupted.ScanFolder(ctx, folder)
	if err != nil || result.Errors != 1 {
		t.Fatalf("want one failed lookup: %+v, %v", result, err)
	}
	if held, err := scan.fileRepo.GetByPath(ctx, source); err != nil || held.ID != file.ID {
		t.Fatalf("held source was swept after a failed candidate lookup: %+v, %v", held, err)
	}

	snapshotReconcileScan(t, NewScanner(scan.fileRepo, "", nil, 1, true, 0), folder)
	moved, err := scan.fileRepo.GetByPath(ctx, destination)
	if err != nil || moved.ID != file.ID {
		t.Fatalf("retry did not move the held row: %+v, %v (want id %d)", moved, err, file.ID)
	}
}

// A moved file whose hash cannot be read may resume a held move. The full
// walk must not give it a new row or sweep the held source as abandoned.
func TestFullScanKeepsHeldMoveWhenDestinationHashFailsDB(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	source := filepath.Join(snapshotReconcileMovie(t, root, "Alpha (2020)", 1), "Alpha (2020).mkv")
	snapshotReconcileMovie(t, root, "Keeper (2021)", 2)
	_, folder, scan := snapshotReconcileLibrary(t, root)
	snapshotReconcileScan(t, scan, folder)
	file, err := scan.fileRepo.GetByPath(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(root, "Alpha (2020) Moved", "Alpha (2020).mkv")
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(source, destination); err != nil {
		t.Fatal(err)
	}
	if err := scan.fileRepo.MarkMissing(ctx, file.ID, source, time.Now().Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if file, err = scan.fileRepo.GetByPath(ctx, source); err != nil {
		t.Fatal(err)
	}
	if err := scan.fileRepo.holdMoveSource(ctx, scanStateFromMediaFile(file)); err != nil {
		t.Fatal(err)
	}
	// The walk still lists the file, but its bytes cannot be read.
	if err := os.Chmod(destination, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(destination); err == nil {
		t.Skip("running with permission to read a mode 0 file")
	}
	sweeping := NewScanner(scan.fileRepo, "", nil, 1, true, 0)
	if result, err := sweeping.ScanFolder(ctx, folder); err != nil || result.Errors != 1 {
		t.Fatalf("want one unreadable file: %+v, %v", result, err)
	}
	if held, err := scan.fileRepo.GetByPath(ctx, source); err != nil || held.ID != file.ID {
		t.Fatalf("held source was swept after an unreadable destination: %+v, %v", held, err)
	}
	if _, err := scan.fileRepo.GetByPath(ctx, destination); !errors.Is(err, ErrFileNotFound) {
		t.Fatalf("unreadable destination took a new row: %v", err)
	}
	if err := os.Chmod(destination, 0o644); err != nil {
		t.Fatal(err)
	}
	snapshotReconcileScan(t, sweeping, folder)
	if moved, err := scan.fileRepo.GetByPath(ctx, destination); err != nil || moved.ID != file.ID {
		t.Fatalf("retry did not move the held row: %+v, %v (want id %d)", moved, err, file.ID)
	}
}

// A one-connection pool is a supported setting. A full scan's inventory
// lock must not take the connection its own queries need.
func TestFullScanCompletesOnOneConnectionPoolDB(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	snapshotReconcileMovie(t, root, "Alpha (2020)", 1)
	_, folder, scan := snapshotReconcileLibrary(t, root)
	cfg, err := pgxpool.ParseConfig(os.Getenv("SILO_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 1
	single, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(single.Close)
	scanCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if result, err := NewScanner(NewFileRepository(single), "", nil, 1, false, time.Hour).ScanFolder(scanCtx, folder); err != nil || result.Errors != 0 {
		t.Fatalf("full scan on one connection: %+v, %v", result, err)
	}
	_ = scan
}

// Scoped scans skip sightings once a full scan's lock session is gone. A
// session lost after the walk's own check must still stop the full scan
// before anything it cannot undo, such as the trash sweep.
func TestFullScanStopsCleanupWhenInventoryLockDropsDB(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	gone := filepath.Join(snapshotReconcileMovie(t, root, "Alpha (2020)", 1), "Alpha (2020).mkv")
	snapshotReconcileMovie(t, root, "Keeper (2021)", 2)
	pool, folder, scan := snapshotReconcileLibrary(t, root)
	snapshotReconcileScan(t, scan, folder)
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	var dropped sync.Once
	walk := WithProgressReporter(ctx, func(p ProgressUpdate) {
		if p.Phase != "reconciling" || p.CurrentScope != "folder" {
			return
		}
		dropped.Do(func() {
			if _, err := pool.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_locks
				WHERE locktype = 'advisory' AND mode = 'ShareLock' AND granted
					AND ((classid::bigint << 32) | objid::bigint) = $1`, fullScanInventoryKey(folder.ID)); err != nil {
				t.Error(err)
			}
		})
	})
	if _, err := NewScanner(scan.fileRepo, "", nil, 1, true, 0).ScanFolder(walk, folder); !errors.Is(err, errFullScanInventoryLost) {
		t.Fatalf("want the scan to stop for its lost lock, got %v", err)
	}
	if _, err := scan.fileRepo.GetByPath(ctx, gone); err != nil {
		t.Fatalf("trash sweep ran without the inventory lock: %v", err)
	}
}

// A departure marker that names no group cannot be finished. It must not
// keep a removed library path's row from being deleted.
func TestFullScanDeletesOutsideRootRowWithUnreadableDepartureDB(t *testing.T) {
	ctx := t.Context()
	kept, removed := t.TempDir(), t.TempDir()
	snapshotReconcileMovie(t, kept, "Keeper (2021)", 1)
	stale := filepath.Join(snapshotReconcileMovie(t, removed, "Alpha (2020)", 2), "Alpha (2020).mkv")
	pool, folder, scan := snapshotReconcileLibrary(t, kept, removed)
	snapshotReconcileScan(t, scan, folder)
	if _, err := pool.Exec(ctx, `UPDATE media_files SET identity_json = identity_json || '{"pending_departure":"unreadable"}'::jsonb
		WHERE file_path = $1`, stale); err != nil {
		t.Fatal(err)
	}
	snapshotReconcileSetPaths(t, pool, folder, []string{kept})
	snapshotReconcileScan(t, scan, folder)
	if _, err := scan.fileRepo.GetByPath(ctx, stale); !errors.Is(err, ErrFileNotFound) {
		t.Fatalf("row outside the library survived its unreadable departure: %v", err)
	}
}

// An unreadable new file that no held move could match is indexed as new, as
// before move holds existed, instead of failing on every scan.
func TestFullScanIndexesUnreadableFileWithoutHeldMoveDB(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	snapshotReconcileMovie(t, root, "Keeper (2021)", 1)
	_, folder, scan := snapshotReconcileLibrary(t, root)
	snapshotReconcileScan(t, scan, folder)
	added := filepath.Join(snapshotReconcileMovie(t, root, "Alpha (2020)", 2), "Alpha (2020).mkv")
	if err := os.Chmod(added, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(added, 0o644) })
	if _, err := os.ReadFile(added); err == nil {
		t.Skip("running with permission to read a mode 0 file")
	}
	snapshotReconcileScan(t, scan, folder)
	if _, err := scan.fileRepo.GetByPath(ctx, added); err != nil {
		t.Fatalf("unreadable file without a held move was not indexed: %v", err)
	}
}

// Adding or restoring a library root while a full scan runs must not cause the
// in-flight scan to delete media_files under that root using its stale
// folder.Paths snapshot.
func TestFullScanKeepsFilesWhenPathsChangeDuringScanDB(t *testing.T) {
	t.Run("root_added_during_scan", func(t *testing.T) {
		ctx := t.Context()
		archive, added := t.TempDir(), t.TempDir()
		snapshotReconcileMovie(t, archive, "Keeper (2021)", 1)
		addedMovie := filepath.Join(snapshotReconcileMovie(t, added, "New Arrival (2022)", 2), "New Arrival (2022).mkv")
		pool, folder, scan := snapshotReconcileLibrary(t, archive)
		snapshotReconcileScan(t, scan, folder)

		// Capture the stale folder snapshot the in-flight full scan started with.
		staleFolder := *folder
		staleFolder.Paths = slices.Clone(folder.Paths)

		var indexedID int
		var once sync.Once
		walk := WithProgressReporter(ctx, func(p ProgressUpdate) {
			if p.Phase != "reconciling" || p.CurrentScope != "folder" {
				return
			}
			once.Do(func() {
				updated := *folder
				snapshotReconcileSetPaths(t, pool, &updated, []string{archive, added})
				if err := scan.ScanFile(ctx, addedMovie, &updated); err != nil {
					t.Errorf("scan file in newly added root: %v", err)
					return
				}
				f, err := scan.fileRepo.GetByPath(ctx, addedMovie)
				if err != nil {
					t.Errorf("read file in newly added root: %v", err)
					return
				}
				indexedID = f.ID
			})
		})

		result, err := scan.ScanFolder(walk, &staleFolder)
		if err != nil {
			t.Fatal(err)
		}
		if indexedID == 0 {
			t.Fatal("progress hook did not run")
		}
		if result.FilesDeleted != 0 {
			t.Fatalf("FilesDeleted = %d, want 0", result.FilesDeleted)
		}
		after, err := scan.fileRepo.GetByPath(ctx, addedMovie)
		if err != nil {
			t.Fatalf("file in added root was deleted by concurrent full scan: %v", err)
		}
		if after.ID != indexedID {
			t.Fatalf("file id changed from %d to %d", indexedID, after.ID)
		}
	})

	t.Run("removed_root_restored_during_scan", func(t *testing.T) {
		ctx := t.Context()
		archive, restored := t.TempDir(), t.TempDir()
		snapshotReconcileMovie(t, archive, "Keeper (2021)", 1)
		restoredMovie := filepath.Join(snapshotReconcileMovie(t, restored, "Returned (2023)", 2), "Returned (2023).mkv")
		pool, folder, scan := snapshotReconcileLibrary(t, archive, restored)
		snapshotReconcileScan(t, scan, folder)

		before, err := scan.fileRepo.GetByPath(ctx, restoredMovie)
		if err != nil {
			t.Fatal(err)
		}
		// Simulate the removal scan starting with only archive in folder.Paths,
		// while the user restores the removed root before the scan reconciles.
		snapshotReconcileSetPaths(t, pool, folder, []string{archive})
		staleFolder := *folder
		staleFolder.Paths = slices.Clone(folder.Paths)

		var once sync.Once
		walk := WithProgressReporter(ctx, func(p ProgressUpdate) {
			if p.Phase != "reconciling" || p.CurrentScope != "folder" {
				return
			}
			once.Do(func() {
				updated := *folder
				snapshotReconcileSetPaths(t, pool, &updated, []string{archive, restored})
			})
		})

		result, err := scan.ScanFolder(walk, &staleFolder)
		if err != nil {
			t.Fatal(err)
		}
		if result.FilesDeleted != 0 {
			t.Fatalf("FilesDeleted = %d, want 0", result.FilesDeleted)
		}
		after, err := scan.fileRepo.GetByPath(ctx, restoredMovie)
		if err != nil {
			t.Fatalf("restored root file was deleted by stale removal scan: %v", err)
		}
		if after.ID != before.ID {
			t.Fatalf("file id changed from %d to %d", before.ID, after.ID)
		}

		// Direct race guard: even if DeleteOutsideRootsByIDs receives stale IDs
		// listed before the path change, it must delete zero rows once paths differ.
		deleted, err := scan.fileRepo.DeleteOutsideRootsByIDs(ctx, folder.ID, []int{before.ID}, []string{archive})
		if err != nil {
			t.Fatal(err)
		}
		if deleted != 0 {
			t.Fatalf("DeleteOutsideRootsByIDs deleted %d rows after path change, want 0", deleted)
		}
	})
}
