package scanner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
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

// A file override puts the third episode in a separate group at the same
// location. Scanning the second must neither replace the first as the sample
// nor make its group the only one at that location.
func TestScanFileKeepsSharedSnapshotsDB(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	show := filepath.Join(root, "Show")
	episode := func(n int) string { return filepath.Join(show, "Season 1", fmt.Sprintf("Show S01E%02d.mkv", n)) }
	for n := 1; n <= 3; n++ {
		writeRelinkTestMedia(t, episode(n), byte(n))
	}
	pool, folder, scan := snapshotReconcileLibraryOfType(t, "series", root)
	if err := NewMediaIdentityOverrideRepository(pool).Upsert(ctx, models.MediaIdentityOverride{
		MediaFolderID: folder.ID, Scope: "file", FilePath: episode(3), ForcedTitle: "Other", ForcedTvdbID: "123",
	}); err != nil {
		t.Fatal(err)
	}
	snapshotReconcileScan(t, scan, folder)
	var lastSeen time.Time
	check := func() {
		t.Helper()
		if got := snapshotReconcileRootFileCount(t, pool, folder.ID, show); got != 3 {
			t.Errorf("root file count = %d, want 3", got)
		}
		location, err := NewObservedLocationRepository(pool).Get(ctx, folder.ID, show)
		if err != nil || location == nil {
			t.Fatalf("read location: %v, %v", location, err)
		}
		if !lastSeen.IsZero() && !location.LastSeenAt.Equal(lastSeen) {
			t.Error("unchanged split location was rewritten")
		}
		lastSeen = location.LastSeenAt
		if location.ObservedFileCount != 3 || location.SampleFilePath != episode(1) ||
			location.ContentGroupCount != 2 || location.PrimaryContentGroupKey != "" || location.PrimaryGroupKeyVersion != 0 {
			t.Errorf("want three files, first episode sample and two groups without a primary, got %+v", location)
		}
		groups, _, err := NewScannedGroupRepository(pool).ListByFolder(ctx, folder.ID, "", "", 10, 0)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(groups, func(g models.ScannedMediaGroup) bool {
			return g.SampleFilePath == episode(1) && g.ObservedFileCount == 2
		}) {
			t.Errorf("want a two-file group with first episode sample, got %+v", groups)
		}
	}
	check()
	// A directory scan writes locations and links in separate transactions.
	// Even if it stopped before linking the second group, overrides must
	// remain blocked by the two groups in media_files.
	if _, err := pool.Exec(ctx, `DELETE FROM media_group_locations WHERE media_folder_id = $1`, folder.ID); err != nil {
		t.Fatal(err)
	}
	if err := scan.ScanFile(ctx, episode(2), folder); err != nil {
		t.Fatal(err)
	}
	check()

	// An interrupted walk may have written the second group's file but
	// left both the original primary and the original set of links.
	if _, err := pool.Exec(ctx, `UPDATE observed_media_locations l
		SET content_group_count = 1, primary_group_key_version = f.group_key_version,
			primary_content_group_key = f.content_group_key
		FROM media_files f WHERE l.media_folder_id = $1 AND f.media_folder_id = $1 AND f.file_path = $2`,
		folder.ID, episode(2)); err != nil {
		t.Fatal(err)
	}
	lastSeen = time.Time{}
	if err := scan.ScanFile(ctx, episode(2), folder); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestScanFileRefreshesGroupOverrideDB(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	path := filepath.Join(root, "Harbor (2025)", "Harbor (2025).mkv")
	writeRelinkTestMedia(t, path, 1)
	pool, folder, scan := snapshotReconcileLibraryOfType(t, "movies", root)
	snapshotReconcileScan(t, scan, folder)
	group := func() models.ScannedMediaGroup {
		t.Helper()
		rows, _, err := NewScannedGroupRepository(pool).ListByFolder(ctx, folder.ID, "", "", 10, 0)
		if err != nil || len(rows) != 1 {
			t.Fatalf("want one group, got %v, %v", rows, err)
		}
		return rows[0]
	}
	initial := group()
	overrides := NewMediaGroupOverrideRepository(pool)
	if err := overrides.Upsert(ctx, models.MediaGroupOverride{
		MediaFolderID: folder.ID, GroupKeyVersion: initial.GroupKeyVersion,
		ContentGroupKey: initial.ContentGroupKey, ForcedTmdbID: "123",
	}); err != nil {
		t.Fatal(err)
	}
	snapshotReconcileScan(t, scan, folder)
	if got := group(); got.TmdbID != "123" {
		t.Fatalf("manual match missing: %+v", got)
	}
	if err := overrides.Delete(ctx, folder.ID, initial.GroupKeyVersion, initial.ContentGroupKey); err != nil {
		t.Fatal(err)
	}
	if err := scan.ScanFile(ctx, path, folder); err != nil {
		t.Fatal(err)
	}
	if got := group(); got.TmdbID != initial.TmdbID || got.OverrideSource != initial.OverrideSource {
		t.Errorf("removed match retained: tmdb=%q, source=%q", got.TmdbID, got.OverrideSource)
	}
}

func TestScanFileSurfacesConflictingTitleDB(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	dir := filepath.Join(root, "On Fire (2024)")
	first := filepath.Join(dir, "On Fire (2024).mkv")
	writeRelinkTestMedia(t, first, 1)
	// Neither clean version can settle the conflict on its own.
	copyPath := filepath.Join(dir, "On Fire (2024).mp4")
	writeRelinkTestMedia(t, copyPath, 3)
	pool, folder, scan := snapshotReconcileLibraryOfType(t, "movies", root)
	snapshotReconcileScan(t, scan, folder)
	second := filepath.Join(dir, "Soul on Fire (2025).mkv")
	writeRelinkTestMedia(t, second, 2)
	if err := scan.ScanFile(ctx, second, folder); err != nil {
		t.Fatal(err)
	}
	if err := scan.ScanFile(ctx, first, folder); err != nil {
		t.Fatal(err)
	}
	groups, _, err := NewScannedGroupRepository(pool).ListByFolder(ctx, folder.ID, "", "", 10, 0)
	if err != nil || len(groups) != 1 {
		t.Fatalf("want one group, got %v, %v", groups, err)
	}
	if groups[0].State != "ambiguous" {
		t.Errorf("conflicting title left group %q", groups[0].State)
	}
	location, err := NewObservedLocationRepository(pool).Get(ctx, folder.ID, dir)
	if err != nil || location == nil || location.State != "ambiguous" {
		t.Errorf("want ambiguous location, got %+v, %v", location, err)
	}
	// Correcting just the clean file does not resolve its sibling.
	if err := NewMediaIdentityOverrideRepository(pool).Upsert(ctx, models.MediaIdentityOverride{
		MediaFolderID: folder.ID, Scope: "file", FilePath: first, ForcedTitle: "On Fire",
	}); err != nil {
		t.Fatal(err)
	}
	if err := scan.ScanFile(ctx, first, folder); err != nil {
		t.Fatal(err)
	}
	if got := fileScanGroups(t, pool, folder.ID); len(got) != 1 || got[0].State != groupStateAmbiguous {
		t.Fatalf("file override hid sibling conflict: %+v", got)
	}
	if err := NewMediaIdentityOverrideRepository(pool).Upsert(ctx, models.MediaIdentityOverride{
		MediaFolderID: folder.ID, Scope: "file", FilePath: second, ForcedTitle: "Other", ForcedTmdbID: "123",
	}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{second, first, copyPath} {
		if err := scan.ScanFile(ctx, path, folder); err != nil {
			t.Fatal(err)
		}
	}
	current, _, err := NewScannedGroupRepository(pool).ListByFolder(ctx, folder.ID, "", "", 10, 0)
	if err != nil || !slices.ContainsFunc(current, func(g models.ScannedMediaGroup) bool {
		return g.ContentGroupKey == groups[0].ContentGroupKey && g.State == groupStateResolved
	}) {
		t.Errorf("original movie should be resolved after its conflicting sibling leaves: %v", err)
	}
}

func TestScanFileChangesGroupDB(t *testing.T) {
	for _, tc := range []struct {
		name       string
		wantGroups int
	}{
		{"reclassify only file", 1},
		{"add file in another group", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			dir := filepath.Join(root, "Show")
			first := filepath.Join(dir, "Season 1", "Show S01E01.mkv")
			writeRelinkTestMedia(t, first, 1)
			pool, folder, scan := snapshotReconcileLibraryOfType(t, "series", root)
			snapshotReconcileScan(t, scan, folder)
			target := first
			if tc.wantGroups == 2 {
				target = filepath.Join(dir, "Season 1", "Show S01E02.mkv")
				writeRelinkTestMedia(t, target, 2)
			}
			if err := NewMediaIdentityOverrideRepository(pool).Upsert(ctx, models.MediaIdentityOverride{
				MediaFolderID: folder.ID, Scope: "file", FilePath: target, ForcedTitle: "Other", ForcedTvdbID: "123",
			}); err != nil {
				t.Fatal(err)
			}
			if err := scan.ScanFile(ctx, target, folder); err != nil {
				t.Fatal(err)
			}
			location, err := NewObservedLocationRepository(pool).Get(ctx, folder.ID, dir)
			if err != nil || location == nil || location.ContentGroupCount != tc.wantGroups ||
				(location.PrimaryContentGroupKey != "") != (tc.wantGroups == 1) || location.State != groupStateResolved {
				t.Errorf("want %d resolved groups and a primary only for a single group, got %+v, %v", tc.wantGroups, location, err)
			}
			if groups := fileScanGroups(t, pool, folder.ID); len(groups) != tc.wantGroups {
				t.Errorf("got %d override targets, want %d", len(groups), tc.wantGroups)
			}
			if tc.wantGroups == 2 {
				// Moving the other episode into the same group removes the split.
				if err := NewMediaIdentityOverrideRepository(pool).Upsert(ctx, models.MediaIdentityOverride{
					MediaFolderID: folder.ID, Scope: "file", FilePath: first, ForcedTitle: "Other", ForcedTvdbID: "123",
				}); err != nil {
					t.Fatal(err)
				}
				if err := scan.ScanFile(ctx, first, folder); err != nil {
					t.Fatal(err)
				}
				location, err = NewObservedLocationRepository(pool).Get(ctx, folder.ID, dir)
				if err != nil || location == nil || location.ContentGroupCount != 1 || location.PrimaryContentGroupKey == "" {
					t.Errorf("want one override target after both files move, got %+v, %v", location, err)
				}
			}
		})
	}
}

func fileScanGroups(t *testing.T, pool *pgxpool.Pool, folderID int) []models.ScannedMediaGroup {
	t.Helper()
	groups, _, err := NewScannedGroupRepository(pool).ListByFolder(t.Context(), folderID, "", "", 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	return groups
}

func TestScanFileRetiresEmptyConflictDB(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	dir := filepath.Join(root, "On Fire (2024)")
	first := filepath.Join(dir, "On Fire (2024).mkv")
	conflict := filepath.Join(dir, "Soul on Fire (2025).mkv")
	writeRelinkTestMedia(t, first, 1)
	pool, folder, scan := snapshotReconcileLibraryOfType(t, "movies", root)
	snapshotReconcileScan(t, scan, folder)
	writeRelinkTestMedia(t, conflict, 2)
	if err := scan.ScanFile(ctx, conflict, folder); err != nil {
		t.Fatal(err)
	}
	if groups := fileScanGroups(t, pool, folder.ID); len(groups) != 1 || groups[0].State != groupStateAmbiguous {
		t.Fatalf("expected one ambiguous group, got %+v", groups)
	}
	for _, path := range []string{first, conflict} {
		if err := NewMediaIdentityOverrideRepository(pool).Upsert(ctx, models.MediaIdentityOverride{
			MediaFolderID: folder.ID, Scope: "file", FilePath: path, ForcedTitle: "Other", ForcedTmdbID: "123",
		}); err != nil {
			t.Fatal(err)
		}
		if err := scan.ScanFile(ctx, path, folder); err != nil {
			t.Fatal(err)
		}
	}
	if groups := fileScanGroups(t, pool, folder.ID); len(groups) != 1 || groups[0].TmdbID != "123" {
		t.Fatalf("expected only the new override target, got %+v", groups)
	}
}

func TestScanFileOverlappingGroupChangeDB(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	dir := snapshotReconcileMovie(t, root, "Harbor (2025)", 1)
	path := filepath.Join(dir, "Harbor (2025).mkv")
	pool, folder, scan := snapshotReconcileLibraryOfType(t, "movies", root)
	snapshotReconcileScan(t, scan, folder)

	// Pause the file scan between its file write and its snapshot batch.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, snapshotFolderLockSQL("scanned_media_roots"), snapshotFolderLockArg(folder.ID)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- scan.ScanFile(ctx, path, folder) }()
	awaitBlockedBy(t, pool, backendPID(t, tx), done)
	if _, err := tx.Exec(ctx, `UPDATE media_files SET content_group_key = 'newer', group_key_version = 2
		WHERE media_folder_id = $1 AND file_path = $2`, folder.ID, path); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	got, err := NewObservedLocationRepository(pool).Get(ctx, folder.ID, dir)
	if err != nil || got == nil || got.ContentGroupCount != 1 || got.PrimaryGroupKeyVersion != 2 || got.PrimaryContentGroupKey != "newer" {
		t.Errorf("stale scan displaced the current primary: %+v, %v", got, err)
	}
}

func TestScanFileRetiresReplacedConflictDB(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	dir := filepath.Join(root, "On Fire (2024)")
	old := filepath.Join(dir, "Soul on Fire (2025).mkv")
	writeRelinkTestMedia(t, old, 1)
	pool, folder, scan := snapshotReconcileLibraryOfType(t, "movies", root)
	snapshotReconcileScan(t, scan, folder)
	groups := fileScanGroups(t, pool, folder.ID)
	if len(groups) != 1 || groups[0].State != groupStateAmbiguous {
		t.Fatalf("expected one ambiguous group, got %+v", groups)
	}
	override := NewMediaGroupOverrideRepository(pool)
	g := groups[0]
	if err := override.Upsert(ctx, models.MediaGroupOverride{
		MediaFolderID: folder.ID, GroupKeyVersion: g.GroupKeyVersion, ContentGroupKey: g.ContentGroupKey, ForcedTitle: "On Fire",
	}); err != nil {
		t.Fatal(err)
	}
	if err := scan.ScanFile(ctx, old, folder); err != nil {
		t.Fatal(err)
	}
	location, err := NewObservedLocationRepository(pool).Get(ctx, folder.ID, dir)
	if err != nil || location == nil || location.State != groupStateResolved {
		t.Errorf("sole corrected file left location ambiguous: %+v, %v", location, err)
	}
	if err := override.Delete(ctx, folder.ID, g.GroupKeyVersion, g.ContentGroupKey); err != nil {
		t.Fatal(err)
	}
	if err := scan.ScanFile(ctx, old, folder); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(old); err != nil {
		t.Fatal(err)
	}
	if err := scan.ScanFile(ctx, old, folder); err != nil {
		t.Fatal(err)
	}
	next := filepath.Join(dir, "Other (2025).mkv")
	writeRelinkTestMedia(t, next, 2)
	if err := NewMediaIdentityOverrideRepository(pool).Upsert(ctx, models.MediaIdentityOverride{
		MediaFolderID: folder.ID, Scope: "file", FilePath: next, ForcedTitle: "Other", ForcedTmdbID: "123",
	}); err != nil {
		t.Fatal(err)
	}
	if err := scan.ScanFile(ctx, next, folder); err != nil {
		t.Fatal(err)
	}
	if got := fileScanGroups(t, pool, folder.ID); len(got) != 1 || got[0].SampleFilePath != next {
		t.Errorf("want only the replacement group, got %d groups", len(got))
	}
}

func TestScanFileRepairsSplitSampleDB(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	const title = "On Fire (2024)"
	a := snapshotReconcileMovie(t, filepath.Join(root, "A"), title, 1)
	b := snapshotReconcileMovie(t, filepath.Join(root, "B"), title, 2)
	pool, folder, scan := snapshotReconcileLibraryOfType(t, "movies", root)
	snapshotReconcileScan(t, scan, folder)
	for i, dir := range []string{a, b} {
		conflict := filepath.Join(dir, "Soul on Fire (2025).mkv")
		writeRelinkTestMedia(t, conflict, byte(i+3))
		if err := scan.ScanFile(ctx, conflict, folder); err != nil {
			t.Fatal(err)
		}
	}
	groups := fileScanGroups(t, pool, folder.ID)
	if len(groups) != 1 || groups[0].State != groupStateAmbiguous {
		t.Fatalf("expected one ambiguous group, got %+v", groups)
	}
	if groups[0].SampleObservedRootPath == b {
		a, b = b, a
	}

	// A directory scan splits both roots but stops before updating locations.
	// Scanning B must clear A's primary even with no usable replacement.
	if _, err := pool.Exec(ctx, `UPDATE media_files SET content_group_key = 'other'
		WHERE media_folder_id = $1 AND file_path IN ($2, $3)`, folder.ID,
		filepath.Join(a, "Soul on Fire (2025).mkv"), filepath.Join(b, "Soul on Fire (2025).mkv")); err != nil {
		t.Fatal(err)
	}
	if err := scan.ScanFile(ctx, filepath.Join(b, title+".mkv"), folder); err != nil {
		t.Fatal(err)
	}
	location, err := NewObservedLocationRepository(pool).Get(ctx, folder.ID, a)
	if err != nil || location == nil || location.ContentGroupCount != 2 || location.PrimaryContentGroupKey != "" {
		t.Errorf("split sample root still allows an override: %+v, %v", location, err)
	}
	// Rescanning the conflicting file rejoins B's group, making B usable.
	if err := scan.ScanFile(ctx, filepath.Join(b, "Soul on Fire (2025).mkv"), folder); err != nil {
		t.Fatal(err)
	}
	requireAmbiguousTarget(t, pool, groups[0], b)
}

func TestScanFileAmbiguityTargetsCurrentGroupDB(t *testing.T) {
	for _, tc := range []struct {
		name        string
		empty       bool
		splitBefore bool
		splitAfter  bool
		retry       bool
		noLocation  bool
		stale       bool
	}{
		{name: "sample moves after conflict"},
		{name: "another root has a stale primary", stale: true, splitAfter: true},
		{name: "retry after file changed groups", retry: true},
		{name: "replacement location not yet recorded", retry: true, noLocation: true},
		{name: "empty group refills", empty: true},
		{name: "sample stays in a split location", splitBefore: true},
		{name: "another group splits the sample location", splitAfter: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			title := "On Fire (2024)"
			a := filepath.Join(root, "A", title, title+".mkv")
			b := filepath.Join(root, "B", title, title+".mkv")
			writeRelinkTestMedia(t, a, 1)
			if !tc.empty {
				writeRelinkTestMedia(t, b, 2)
			}
			if tc.stale {
				writeRelinkTestMedia(t, filepath.Join(root, "C", title, title+".mkv"), 5)
			}
			pool, folder, scan := snapshotReconcileLibraryOfType(t, "movies", root)
			snapshotReconcileScan(t, scan, folder)
			initial := fileScanGroups(t, pool, folder.ID)
			if len(initial) != 1 {
				t.Fatalf("expected a shared group, got %d", len(initial))
			}
			if initial[0].SampleFilePath == b {
				a, b = b, a
			}
			scanConflict := func() {
				t.Helper()
				conflict := filepath.Join(filepath.Dir(b), "Soul on Fire (2025).mkv")
				writeRelinkTestMedia(t, conflict, 3)
				if err := scan.ScanFile(ctx, conflict, folder); err != nil {
					t.Fatal(err)
				}
			}
			if tc.splitBefore || tc.splitAfter {
				// Add a second group beside the sample without moving it.
				a = filepath.Join(filepath.Dir(a), "Separate (2024).mkv")
				writeRelinkTestMedia(t, a, 4)
			}
			if !tc.empty && !tc.splitBefore {
				scanConflict()
			}
			before := fileScanGroups(t, pool, folder.ID)[0]
			if tc.stale {
				// The scan saved a second group in B but not its location.
				if _, err := pool.Exec(ctx, `UPDATE media_files SET content_group_key = 'other'
					WHERE media_folder_id = $1 AND file_path = $2`, folder.ID, b); err != nil {
					t.Fatal(err)
				}
				b = filepath.Join(root, "C", title, title+".mkv")
			}
			if tc.splitAfter {
				// A directory scan can stop after saving samples but before links.
				if _, err := pool.Exec(ctx, `DELETE FROM media_group_locations WHERE media_folder_id = $1 AND observed_root_path = $2`, folder.ID, filepath.Dir(a)); err != nil {
					t.Fatal(err)
				}
			}
			if err := NewMediaIdentityOverrideRepository(pool).Upsert(ctx, models.MediaIdentityOverride{MediaFolderID: folder.ID, Scope: "file", FilePath: a, ForcedTitle: "Other", ForcedTmdbID: "123"}); err != nil {
				t.Fatal(err)
			}
			if tc.noLocation {
				if _, err := pool.Exec(ctx, `DELETE FROM observed_media_locations WHERE media_folder_id = $1 AND observed_root_path = $2`, folder.ID, filepath.Dir(b)); err != nil {
					t.Fatal(err)
				}
			}
			if tc.retry {
				// The only remaining root has a stale primary. The repair
				// must update both the sample and the override target.
				if _, err := pool.Exec(ctx, `UPDATE observed_media_locations SET primary_content_group_key = 'stale'
					WHERE media_folder_id = $1 AND observed_root_path = $2`, folder.ID, filepath.Dir(b)); err != nil {
					t.Fatal(err)
				}
				// The file write committed, but the snapshot batch did not.
				// The retry no longer sees the original key in media_files.
				if _, err := pool.Exec(ctx, `UPDATE media_files SET content_group_key = 'v1|movie|anchor|tmdb-123'
					WHERE media_folder_id = $1 AND file_path = $2`, folder.ID, a); err != nil {
					t.Fatal(err)
				}
			}
			if err := scan.ScanFile(ctx, a, folder); err != nil {
				t.Fatal(err)
			}
			if tc.empty || tc.splitBefore {
				scanConflict()
			}
			requireAmbiguousTarget(t, pool, before, filepath.Dir(b))
		})
	}
}

func requireAmbiguousTarget(t *testing.T, pool *pgxpool.Pool, before models.ScannedMediaGroup, root string) {
	t.Helper()
	ctx := t.Context()
	group, err := NewScannedGroupRepository(pool).Get(ctx, before.MediaFolderID, before.GroupKeyVersion, before.ContentGroupKey)
	if err != nil || group == nil || group.State != groupStateAmbiguous {
		t.Fatalf("missing ambiguous group: %+v, %v", group, err)
	}
	if group.SampleObservedRootPath != root || !group.LastSeenAt.After(before.LastSeenAt) {
		t.Errorf("want a new sample at %q, got %q at %s", root, group.SampleObservedRootPath, group.LastSeenAt)
	}
	location, err := NewObservedLocationRepository(pool).Get(ctx, before.MediaFolderID, root)
	if err != nil || location == nil || location.PrimaryContentGroupKey != group.ContentGroupKey {
		t.Errorf("sample does not target its group: %+v, %v", location, err)
	}
}

func TestScanFileRefreshesReplacementDB(t *testing.T) {
	t.Run("sole file", func(t *testing.T) { checkReplacementIdentity(t, false) })
	t.Run("another version remains", func(t *testing.T) { checkReplacementIdentity(t, true) })
}

func checkReplacementIdentity(t *testing.T, withSibling bool) {
	t.Helper()
	ctx := t.Context()
	root := t.TempDir()
	dir := filepath.Join(root, "Harbor (2025) {tmdb-123}")
	old := filepath.Join(dir, "Harbor (2025) {imdb-tt1111111}.mkv")
	writeRelinkTestMedia(t, old, 1)
	pool, folder, scan := snapshotReconcileLibraryOfType(t, "movies", root)
	snapshotReconcileScan(t, scan, folder)
	sibling := filepath.Join(dir, "Harbor (2025) - 1080p.mp4")
	if withSibling {
		// Another version shares the TMDB key but supplies no IMDb ID.
		writeRelinkTestMedia(t, sibling, 3)
		if err := scan.ScanFile(ctx, sibling, folder); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(old); err != nil {
		t.Fatal(err)
	}
	if err := scan.ScanFile(ctx, old, folder); err != nil {
		t.Fatal(err)
	}
	replacement := filepath.Join(dir, "Harbor (2025) {imdb-tt2222222}.mkv")
	writeRelinkTestMedia(t, replacement, 2)
	if err := scan.ScanFile(ctx, replacement, folder); err != nil {
		t.Fatal(err)
	}
	groups := fileScanGroups(t, pool, folder.ID)
	if len(groups) != 1 || groups[0].ImdbID != "tt2222222" {
		t.Fatalf("want the replacement's IMDb ID, got %+v", groups)
	}
	if sample := groups[0].SampleFilePath; sample != replacement && (!withSibling || sample != sibling) {
		t.Errorf("sample %q is not a present version", sample)
	}
	if !withSibling {
		return
	}
	// A second replacement must not inherit a departed ID just because
	// the untagged version sorts first.
	if err := os.Remove(replacement); err != nil {
		t.Fatal(err)
	}
	if err := scan.ScanFile(ctx, replacement, folder); err != nil {
		t.Fatal(err)
	}
	next := filepath.Join(dir, "Harbor (2025) {imdb-tt3333333}.mkv")
	writeRelinkTestMedia(t, next, 4)
	if err := scan.ScanFile(ctx, next, folder); err != nil {
		t.Fatal(err)
	}
	if got := fileScanGroups(t, pool, folder.ID)[0].ImdbID; got != "tt3333333" {
		t.Errorf("second replacement kept IMDb ID %q", got)
	}

	// A rename can reuse the old row before a removal event arrives.
	// The surviving sample still has the group key, but neither version
	// supports the IMDb tag any more.
	renamed := filepath.Join(dir, "Harbor (2025) - 2160p.mkv")
	if err := os.Rename(next, renamed); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{renamed, next, renamed} {
		if err := scan.ScanFile(ctx, path, folder); err != nil {
			t.Fatal(err)
		}
	}
	if got := fileScanGroups(t, pool, folder.ID)[0].ImdbID; got != "" {
		t.Errorf("rename kept unsupported IMDb ID %q", got)
	}
}

func TestScanFileRepairsResolvedSampleDB(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	const title = "Harbor (2025) {tmdb-321}"
	a := filepath.Join(root, "A", title)
	old := filepath.Join(a, "Harbor (2025) {imdb-tt1111111} {tvdb-777}.mkv")
	writeRelinkTestMedia(t, old, 1)
	pool, folder, scan := snapshotReconcileLibraryOfType(t, "movies", root)
	snapshotReconcileScan(t, scan, folder)
	groups := fileScanGroups(t, pool, folder.ID)
	if len(groups) != 1 || groups[0].State != groupStateResolved || groups[0].TvdbID != "777" {
		t.Fatalf("expected one resolved group, got %+v", groups)
	}
	b := snapshotReconcileMovie(t, filepath.Join(root, "B"), title, 2)
	if err := scan.ScanFile(ctx, filepath.Join(b, title+".mkv"), folder); err != nil {
		t.Fatal(err)
	}
	// A directory scan committed the group with sample A, but stopped
	// before updating A's location. A is the override path the API returns.
	if _, err := pool.Exec(ctx, `UPDATE observed_media_locations SET primary_content_group_key = 'former'
		WHERE media_folder_id = $1 AND observed_root_path = $2`, folder.ID, a); err != nil {
		t.Fatal(err)
	}
	if err := scan.ScanFile(ctx, filepath.Join(b, title+".mkv"), folder); err != nil {
		t.Fatal(err)
	}
	group := fileScanGroups(t, pool, folder.ID)[0]
	location, err := NewObservedLocationRepository(pool).Get(ctx, folder.ID, group.SampleObservedRootPath)
	if err != nil || location == nil || location.PrimaryContentGroupKey != group.ContentGroupKey {
		t.Errorf("advertised root targets the wrong group: %+v, %v", location, err)
	}

	// A now splits. B still identifies the original group uniquely.
	other := filepath.Join(a, "Other (2025).mkv")
	writeRelinkTestMedia(t, other, 3)
	if err := NewMediaIdentityOverrideRepository(pool).Upsert(ctx, models.MediaIdentityOverride{
		MediaFolderID: folder.ID, Scope: "file", FilePath: other, ForcedTitle: "Other", ForcedTmdbID: "123",
	}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{other, filepath.Join(b, title+".mkv")} {
		if err := scan.ScanFile(ctx, path, folder); err != nil {
			t.Fatal(err)
		}
	}
	got, err := NewScannedGroupRepository(pool).Get(ctx, folder.ID, group.GroupKeyVersion, group.ContentGroupKey)
	if err != nil || got == nil || got.SampleObservedRootPath != b {
		t.Errorf("want usable sample at B, got %+v, %v", got, err)
	}

	// The usable override path and the source of the IMDb ID now differ.
	if err := os.Remove(old); err != nil {
		t.Fatal(err)
	}
	if err := scan.ScanFile(ctx, old, folder); err != nil {
		t.Fatal(err)
	}
	replacement := filepath.Join(a, "Harbor (2025) {imdb-tt2222222}.mkv")
	writeRelinkTestMedia(t, replacement, 4)
	for _, path := range []string{replacement, replacement, filepath.Join(b, title+".mkv")} {
		if err := scan.ScanFile(ctx, path, folder); err != nil {
			t.Fatal(err)
		}
	}
	got, err = NewScannedGroupRepository(pool).Get(ctx, folder.ID, group.GroupKeyVersion, group.ContentGroupKey)
	if err != nil || got == nil || got.ImdbID != "tt2222222" || got.TvdbID != "" || got.SampleObservedRootPath != b {
		t.Errorf("want the replacement ID and the usable sample at B, got %+v, %v", got, err)
	}
}

func TestScanFileKeepsSupportedProviderIDsDB(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	dir := filepath.Join(root, "Harbor (2025) {tmdb-123}")
	first := filepath.Join(dir, "Harbor (2025) {imdb-tt1111111} {tvdb-777}.mkv")
	writeRelinkTestMedia(t, first, 1)
	pool, folder, scan := snapshotReconcileLibraryOfType(t, "movies", root)
	snapshotReconcileScan(t, scan, folder)
	other := filepath.Join(dir, "Harbor (2025) {imdb-tt2222222} {tvdb-888}.mp4")
	writeRelinkTestMedia(t, other, 2)
	scanAndCheck := func(path, imdb, tvdb string) {
		t.Helper()
		if err := scan.ScanFile(ctx, path, folder); err != nil {
			t.Fatal(err)
		}
		groups := fileScanGroups(t, pool, folder.ID)
		if len(groups) != 1 || groups[0].ImdbID != imdb || groups[0].TvdbID != tvdb {
			t.Fatalf("want IMDb %s and TVDB %s, got %+v", imdb, tvdb, groups)
		}
	}
	// A live version still supports both IDs, regardless of scan order.
	for _, path := range []string{other, first, other} {
		scanAndCheck(path, "tt1111111", "777")
	}
	// Only TVDB survives on a third version after the first leaves.
	sibling := filepath.Join(dir, "Harbor (2025) {tvdb-777}.mkv")
	writeRelinkTestMedia(t, sibling, 3)
	scanAndCheck(sibling, "tt1111111", "777")
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	if err := scan.ScanFile(ctx, first, folder); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{other, sibling, other} {
		scanAndCheck(path, "tt2222222", "777")
	}

	// An override supplies evidence even when the file name lacks the tag.
	if err := NewMediaIdentityOverrideRepository(pool).Upsert(ctx, models.MediaIdentityOverride{
		MediaFolderID: folder.ID, Scope: "file", FilePath: sibling, ForcedTitle: "Corrected", ForcedTmdbID: "123", ForcedImdbID: "tt3333333",
	}); err != nil {
		t.Fatal(err)
	}
	scanAndCheck(sibling, "tt3333333", "777")
	scanAndCheck(other, "tt3333333", "777")
	if got := fileScanGroups(t, pool, folder.ID)[0]; got.OverrideSource != overrideSourceManual || got.BaseTitle != "Corrected" {
		t.Errorf("automatic sibling cleared manual match: %q %q", got.OverrideSource, got.BaseTitle)
	}

	// The addition arrived first. Retiring the old version must now
	// refresh the sample and tags without another scan of the survivor.
	if err := os.Remove(sibling); err != nil {
		t.Fatal(err)
	}
	scanAndCheck(sibling, "tt2222222", "888")
	got := fileScanGroups(t, pool, folder.ID)[0]
	if got.SampleFilePath != other || got.OverrideSource != overrideSourceNone {
		t.Errorf("departed version still supplies sample or override: %+v", got)
	}
	scanAndCheck(sibling, "tt2222222", "888")
	if !fileScanGroups(t, pool, folder.ID)[0].LastSeenAt.Equal(got.LastSeenAt) {
		t.Error("retry rewrote unchanged group")
	}
}
