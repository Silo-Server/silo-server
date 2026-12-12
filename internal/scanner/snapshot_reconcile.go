package scanner

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/pathscope"
)

// The four scan snapshot tables (scanned_media_groups, observed_media_locations,
// media_group_locations and scanned_media_roots) are reconciled by directory
// scans and seeded by single-file scans. A file scan takes the four folder locks
// in one batch, in root, group, location and group-location order. A directory
// scan takes one table's folder lock per batch, upserts changed rows and, for a pruning
// call, deletes the stored rows of one scope that the scan did not see. A full
// scan also sweeps the first three with DeleteOutsideRoots, which takes the same
// folder lock and deletes the rows outside every library path that no file
// inside them backs.
// A row equal to the stored one takes no new version, no row lock and no
// timestamp change. One descriptor per table lists its columns once; the
// renderer builds every statement from it, so a column cannot be added to the
// insert and missed in a compare.

// snapshotPlanPerRunSQL makes the rest of the batch's implicit transaction plan
// each statement for its own values. The prune's anti-join plans well only for
// its own arrays: a cached generic plan scans the whole key array for every
// stored row, which times out on a full library root. The third argument keeps
// the setting to the batch, so the connection returns to its own mode.
const snapshotPlanPerRunSQL = `SELECT set_config('plan_cache_mode', 'force_custom_plan', true)`

// snapshotFolderLockSQL returns the statement that takes the folder lock of one
// snapshot table until the end of the batch's transaction. Every writer of the
// table runs it as the first statement of its batch, so a scan that finds a row
// unchanged cannot lose it to another scan's prune that commits just after.
// $1 is the folder ID as text.
func snapshotFolderLockSQL(table string) string {
	return `SELECT pg_advisory_xact_lock(hashtextextended('scan-snapshot:' || '` + table + `' || ':' || $1::text, 0))`
}

// snapshotFolderLockArg is the text parameter of snapshotFolderLockSQL.
func snapshotFolderLockArg(folderID int) string {
	return strconv.Itoa(folderID)
}

// snapshotColumnSpec is what the renderer needs to know about one column.
type snapshotColumnSpec struct {
	name string
	// sqlType is the element type of the column's unnest array: text, int or bool.
	sqlType string
	// json marks a jsonb column. It travels as text, NULL for a nil slice, and is
	// cast and defaulted to '{}' exactly as the writes before it did.
	json bool
}

// incoming is the column's value in the unnest alias i.
func (c snapshotColumnSpec) incoming() string {
	if c.json {
		return "COALESCE(i." + c.name + "::jsonb, '{}'::jsonb)"
	}
	return "i." + c.name
}

// snapshotColumn is one column of a snapshot table and how to read its value
// from a model row.
type snapshotColumn[T any] struct {
	snapshotColumnSpec
	// array returns the column's values of every row as the typed slice its
	// unnest argument takes.
	array func(rows []T) any
}

func snapshotTextColumn[T any](name string, get func(*T) string) snapshotColumn[T] {
	return snapshotColumn[T]{
		snapshotColumnSpec: snapshotColumnSpec{name: name, sqlType: "text"},
		array: func(rows []T) any {
			values := make([]string, len(rows))
			for i := range rows {
				values[i] = get(&rows[i])
			}
			return values
		},
	}
}

func snapshotIntColumn[T any](name string, get func(*T) int) snapshotColumn[T] {
	return snapshotColumn[T]{
		snapshotColumnSpec: snapshotColumnSpec{name: name, sqlType: "int"},
		array: func(rows []T) any {
			values := make([]int, len(rows))
			for i := range rows {
				values[i] = get(&rows[i])
			}
			return values
		},
	}
}

func snapshotBoolColumn[T any](name string, get func(*T) bool) snapshotColumn[T] {
	return snapshotColumn[T]{
		snapshotColumnSpec: snapshotColumnSpec{name: name, sqlType: "bool"},
		array: func(rows []T) any {
			values := make([]bool, len(rows))
			for i := range rows {
				values[i] = get(&rows[i])
			}
			return values
		},
	}
}

func snapshotJSONColumn[T any](name string, get func(*T) []byte) snapshotColumn[T] {
	return snapshotColumn[T]{
		snapshotColumnSpec: snapshotColumnSpec{name: name, sqlType: "text", json: true},
		array: func(rows []T) any {
			values := make([]*string, len(rows))
			for i := range rows {
				if raw := get(&rows[i]); raw != nil {
					text := string(raw)
					values[i] = &text
				}
			}
			return values
		},
	}
}

// snapshotTable describes one snapshot table: its key columns (after
// media_folder_id), its value columns, and the path column that scopes a prune.
type snapshotTable[T any] struct {
	name string
	// scopeColumn is the path column a pruning call bounds; it is empty for a
	// table that never prunes in a scoped call (root snapshots).
	scopeColumn string
	// scopePath reads the path a scan's scope is matched against.
	scopePath func(*T) string
	keys      []snapshotColumn[T]
	values    []snapshotColumn[T]

	fileSQL   string
	upsertSQL string
	deleteSQL string
}

func newSnapshotTable[T any](name, scopeColumn string, scopePath func(*T) string, keys, values []snapshotColumn[T]) snapshotTable[T] {
	table := snapshotTable[T]{name: name, scopeColumn: scopeColumn, scopePath: scopePath, keys: keys, values: values}
	keySpecs, valueSpecs := table.keySpecs(), table.valueSpecs()
	insert := renderSnapshotInsert(name, keySpecs, valueSpecs)
	table.upsertSQL = insert + renderSnapshotUpsert(name, keySpecs, valueSpecs)
	table.fileSQL = insert + fileSnapshotConflict(name, keySpecs, valueSpecs)
	if scopeColumn != "" {
		table.deleteSQL = renderSnapshotDelete(name, scopeColumn, keySpecs)
	}
	return table
}

// A file scan can reveal a conflict. Clear an inferred conflict only
// when no other present file can disagree with the scanned file.
func fileSnapshotConflict(table string, keys, values []snapshotColumnSpec) string {
	switch table {
	case "scanned_media_groups":
		// Refresh an operator's match (including its removal) without
		// replacing the sample and evidence collected across all files.
		var identity []snapshotColumnSpec
		for _, column := range values {
			switch column.name {
			case "observed_file_count", "sample_file_path", "sample_observed_root_path", "evidence_json":
				continue
			}
			identity = append(identity, column)
		}
		return renderSnapshotUpsert(table, keys, identity) + `
			AND (t.override_source = 'manual' OR EXCLUDED.override_source = 'manual'
				OR EXCLUDED.state = 'ambiguous'
				OR (t.state = 'ambiguous' AND NOT EXISTS (
					SELECT 1 FROM media_files f
					WHERE f.media_folder_id = t.media_folder_id AND f.group_key_version = t.group_key_version
						AND f.content_group_key = t.content_group_key AND f.missing_since IS NULL
						AND f.file_path <> EXCLUDED.sample_file_path
				)))`
	case "observed_media_locations":
		// A file can move into or out of a shared group. When the primary
		// changes, count all present groups before allowing a root override.
		return `ON CONFLICT (media_folder_id, observed_root_path) DO UPDATE SET
			(content_group_count, primary_group_key_version, primary_content_group_key, evidence_json) = (
				SELECT count(*),
					CASE WHEN count(*) = 1 THEN EXCLUDED.primary_group_key_version ELSE 0 END,
					CASE WHEN count(*) = 1 THEN EXCLUDED.primary_content_group_key ELSE '' END,
					jsonb_set(t.evidence_json, '{group_count}', to_jsonb(count(*)))
				FROM (
					SELECT EXCLUDED.primary_group_key_version, EXCLUDED.primary_content_group_key
					UNION
					SELECT f.group_key_version, f.content_group_key FROM media_files f
					WHERE f.media_folder_id = t.media_folder_id AND f.observed_root_path = t.observed_root_path
						AND f.missing_since IS NULL
				) present_groups
			),
			state = CASE WHEN EXCLUDED.state = 'ambiguous' THEN EXCLUDED.state ELSE t.state END,
			last_seen_at = statement_timestamp()
			WHERE (EXCLUDED.state = 'ambiguous' AND t.state <> 'ambiguous') OR
				(t.primary_group_key_version, t.primary_content_group_key) <>
					(EXCLUDED.primary_group_key_version, EXCLUDED.primary_content_group_key)`
	default:
		return "ON CONFLICT DO NOTHING"
	}
}

func (tb snapshotTable[T]) keySpecs() []snapshotColumnSpec {
	specs := make([]snapshotColumnSpec, len(tb.keys))
	for i, column := range tb.keys {
		specs[i] = column.snapshotColumnSpec
	}
	return specs
}

func (tb snapshotTable[T]) valueSpecs() []snapshotColumnSpec {
	specs := make([]snapshotColumnSpec, len(tb.values))
	for i, column := range tb.values {
		specs[i] = column.snapshotColumnSpec
	}
	return specs
}

// snapshotJoin renders one fragment per column and joins them.
func snapshotJoin(specs []snapshotColumnSpec, separator string, render func(snapshotColumnSpec) string) string {
	parts := make([]string, len(specs))
	for i, spec := range specs {
		parts[i] = render(spec)
	}
	return strings.Join(parts, separator)
}

// snapshotArrayParams renders the unnest arguments $first, $first+1, ... typed
// as the columns' arrays.
func snapshotArrayParams(specs []snapshotColumnSpec, first int) string {
	parts := make([]string, len(specs))
	for i, spec := range specs {
		parts[i] = "$" + strconv.Itoa(first+i) + "::" + spec.sqlType + "[]"
	}
	return strings.Join(parts, ", ")
}

// renderSnapshotInsert is shared by file and directory scans.
// $1 is the folder ID and $2... the column arrays, keys first. Both timestamps
// use statement_timestamp() so every new row gets the same first and last sighting.
func renderSnapshotInsert(table string, keys, values []snapshotColumnSpec) string {
	all := append(append([]snapshotColumnSpec(nil), keys...), values...)
	name := func(c snapshotColumnSpec) string { return c.name }
	return "INSERT INTO " + table + " AS t (media_folder_id, " + snapshotJoin(all, ", ", name) + ", first_seen_at, last_seen_at)\n" +
		"SELECT $1, " + snapshotJoin(all, ", ", snapshotColumnSpec.incoming) + ", statement_timestamp(), statement_timestamp()\n" +
		"FROM unnest(" + snapshotArrayParams(all, 2) + ") AS i(" + snapshotJoin(all, ", ", name) + ")\n"
}

// renderSnapshotUpsert adds the update policy to the insert. The NOT EXISTS
// filter keeps an equal row out of ON CONFLICT, which would otherwise lock it.
// The conflict WHERE guards against older nodes that take no folder lock.
func renderSnapshotUpsert(table string, keys, values []snapshotColumnSpec) string {
	name := func(c snapshotColumnSpec) string { return c.name }
	return "WHERE NOT EXISTS (\n" +
		"\tSELECT 1 FROM " + table + " s\n" +
		"\tWHERE s.media_folder_id = $1 AND " + snapshotJoin(keys, " AND ", func(c snapshotColumnSpec) string { return "s." + c.name + " = i." + c.name }) + "\n" +
		"\t  AND (" + snapshotJoin(values, ", ", func(c snapshotColumnSpec) string { return "s." + c.name }) + ")\n" +
		"\t      IS NOT DISTINCT FROM (" + snapshotJoin(values, ", ", snapshotColumnSpec.incoming) + "))\n" +
		"ON CONFLICT (media_folder_id, " + snapshotJoin(keys, ", ", name) + ") DO UPDATE SET\n" +
		"\t" + snapshotJoin(values, ",\n\t", func(c snapshotColumnSpec) string { return c.name + " = EXCLUDED." + c.name }) + ",\n" +
		"\tlast_seen_at = statement_timestamp()\n" +
		"WHERE (" + snapshotJoin(values, ", ", func(c snapshotColumnSpec) string { return "t." + c.name }) + ")\n" +
		"      IS DISTINCT FROM (" + snapshotJoin(values, ", ", func(c snapshotColumnSpec) string { return "EXCLUDED." + c.name }) + ")"
}

// renderSnapshotDelete renders Statement 2, the stale-row delete of one scope.
// $1 is the folder ID, $2-$5 the scope's range bounds (pathscope.RangeCoverageClauses,
// which a text_pattern_ops index on (media_folder_id, scopeColumn) serves even
// under a generic plan) and $6... the key arrays of the rows the scan saw.
func renderSnapshotDelete(table, scopeColumn string, keys []snapshotColumnSpec) string {
	clauses, _ := pathscope.RangeCoverageClauses("t."+scopeColumn, []string{"/"}, 2)
	return "DELETE FROM " + table + " t\n" +
		"WHERE t.media_folder_id = $1\n" +
		"  AND " + clauses[0] + "\n" +
		"  AND NOT EXISTS (SELECT 1 FROM unnest(" + snapshotArrayParams(keys, 6) + ") AS i(" +
		snapshotJoin(keys, ", ", func(c snapshotColumnSpec) string { return c.name }) + ")\n" +
		"                  WHERE " + snapshotJoin(keys, " AND ", func(c snapshotColumnSpec) string { return "i." + c.name + " = t." + c.name }) + ")"
}

// upsertArgs are the parameters of upsertSQL.
func (tb snapshotTable[T]) upsertArgs(folderID int, rows []T) []any {
	args := make([]any, 0, 1+len(tb.keys)+len(tb.values))
	args = append(args, folderID)
	for _, column := range tb.keys {
		args = append(args, column.array(rows))
	}
	for _, column := range tb.values {
		args = append(args, column.array(rows))
	}
	return args
}

// deleteArgs are the parameters of deleteSQL for one scope. scope must be clean.
func (tb snapshotTable[T]) deleteArgs(folderID int, scope string, rows []T) []any {
	_, scopeArgs := pathscope.RangeCoverageClauses("t."+tb.scopeColumn, []string{scope}, 2)
	args := make([]any, 0, 1+len(scopeArgs)+len(tb.keys))
	args = append(args, folderID)
	args = append(args, scopeArgs...)
	for _, column := range tb.keys {
		args = append(args, column.array(rows))
	}
	return args
}

// seedFileSnapshots records newly discovered roots and groups for matching.
// One file cannot describe its siblings, so only a directory scan may replace
// existing file counts and usable samples. A conflict can invalidate a primary group.
func seedFileSnapshots(ctx context.Context, pool *pgxpool.Pool, folderID int, roots []models.ScannedMediaRoot, groups groupInferenceResult, previous *scanStateFile) error {
	batch := &pgx.Batch{}
	scannedRootSnapshot.queueFileSnapshot(batch, folderID, roots)
	scannedGroupSnapshot.queueFileSnapshot(batch, folderID, groups.ScannedGroups)
	observedLocationSnapshot.queueFileSnapshot(batch, folderID, groups.Locations)
	// The root override dialog targets the sample. Check both the group
	// receiving this file (it may have been empty) and the one it left.
	if len(groups.ScannedGroups) == 1 {
		current := groups.ScannedGroups[0]
		queueSampleRepair(batch, folderID, current.GroupKeyVersion, current.ContentGroupKey)
		if previous != nil && previous.ContentGroupKey != "" &&
			(previous.ContentGroupKey != current.ContentGroupKey || previous.GroupKeyVersion != current.GroupKeyVersion) {
			queueSampleRepair(batch, folderID, previous.GroupKeyVersion, previous.ContentGroupKey)
		}
		// Catalog Health submits the sample's root. A file can resolve on
		// its own while the stored group still has a sibling conflict.
		// Move the sample only if the new root uniquely identifies the
		// group and the current root does not.
		batch.Queue(`UPDATE scanned_media_groups g
			SET sample_file_path = $4, sample_observed_root_path = $5
			FROM observed_media_locations candidate
			WHERE g.media_folder_id = $1 AND g.group_key_version = $2 AND g.content_group_key = $3
				AND g.state = 'ambiguous' AND g.sample_observed_root_path IS DISTINCT FROM $5
				AND candidate.media_folder_id = $1 AND candidate.observed_root_path = $5
				AND candidate.primary_group_key_version = $2 AND candidate.primary_content_group_key = $3
				AND NOT EXISTS (
					SELECT 1 FROM observed_media_locations l
					WHERE l.media_folder_id = $1 AND l.observed_root_path = g.sample_observed_root_path
						AND l.primary_group_key_version = $2 AND l.primary_content_group_key = $3
				)`, folderID, current.GroupKeyVersion, current.ContentGroupKey, current.SampleFilePath, current.SampleObservedRootPath)
	}
	groupLocationSnapshot.queueFileSnapshot(batch, folderID, groups.GroupLocations)
	return sendSnapshotBatch(ctx, pool, batch)
}

// queueSampleRepair replaces a stale sample with any present member of its group.
func queueSampleRepair(batch *pgx.Batch, folderID, version int, key string) {
	batch.Queue(`UPDATE scanned_media_groups g
		SET sample_file_path = remaining.file_path, sample_observed_root_path = remaining.observed_root_path
		FROM (
			SELECT file_path, observed_root_path FROM media_files
			WHERE media_folder_id = $1 AND group_key_version = $2 AND content_group_key = $3
				AND missing_since IS NULL
			LIMIT 1
		) remaining
		WHERE g.media_folder_id = $1 AND g.group_key_version = $2 AND g.content_group_key = $3
			AND NOT EXISTS (
				SELECT 1 FROM media_files f
				WHERE f.media_folder_id = $1 AND f.group_key_version = $2 AND f.content_group_key = $3
					AND f.file_path = g.sample_file_path AND f.observed_root_path = g.sample_observed_root_path
					AND f.missing_since IS NULL
			)`, folderID, version, key)
}

func (tb snapshotTable[T]) queueFileSnapshot(batch *pgx.Batch, folderID int, rows []T) {
	if len(rows) == 0 {
		return
	}
	batch.Queue(snapshotFolderLockSQL(tb.name), snapshotFolderLockArg(folderID))
	batch.Queue(tb.fileSQL, tb.upsertArgs(folderID, rows)...)
}

// reconcile makes the stored rows of folderID match rows in one batch, which
// runs as one implicit transaction: the folder lock, the upsert of the rows that
// differ and, when pruneScope is not empty and the table prunes, the plan
// setting and the delete of the stored rows at or under pruneScope that rows
// does not hold. An empty pruneScope deletes nothing. rows may include rows
// outside pruneScope: they are written, and the delete never reaches them.
func (tb snapshotTable[T]) reconcile(ctx context.Context, pool *pgxpool.Pool, folderID int, rows []T, pruneScope string) error {
	prune := tb.scopeColumn != "" && pruneScope != ""
	if len(rows) == 0 && !prune {
		return nil
	}
	batch := &pgx.Batch{}
	batch.Queue(snapshotFolderLockSQL(tb.name), snapshotFolderLockArg(folderID))
	if len(rows) > 0 {
		batch.Queue(tb.upsertSQL, tb.upsertArgs(folderID, rows)...)
	}
	if prune {
		batch.Queue(snapshotPlanPerRunSQL)
		batch.Queue(tb.deleteSQL, tb.deleteArgs(folderID, filepath.Clean(pruneScope), rows)...)
	}
	if err := sendSnapshotBatch(ctx, pool, batch); err != nil {
		return fmt.Errorf("reconciling %s: %w", tb.name, err)
	}
	return nil
}

// deleteOutsideRoots deletes the stored rows of folderID whose path lies outside
// every one of roots and that no kept file of the folder backs, in one batch: the
// folder lock, then the delete. A scan that infers a root above its library path
// (a show folder over a same-named library folder) stores rows there, outside
// roots; the media file at the row's key inside roots keeps the row, marked
// missing or not: a file the scan could not reach keeps its row. The key columns
// of every table this sweeps are media_files columns of the same name.
// The delete also requires the folder's committed library paths to equal
// loadedPaths, the set the scan loaded when it started. An edit that replaced the
// paths while the scan ran makes them differ, and the delete then removes
// nothing: the scan the edit enqueued does the cleanup, and the rows that scan
// wrote under a path the stale scan never knew stay. Both reads share the
// delete's snapshot, so a path edit commits before it or after it, never between
// the check and the delete.
// roots is never empty: an empty list would put every row outside it.
func (tb snapshotTable[T]) deleteOutsideRoots(ctx context.Context, pool *pgxpool.Pool, folderID int, roots, loadedPaths []string) error {
	if len(roots) == 0 {
		return fmt.Errorf("deleting %s outside roots: no configured roots", tb.name)
	}
	// The committed side sorts bytewise (COLLATE "C"), which is sort.Strings' order.
	sorted := append([]string{}, loadedPaths...)
	sort.Strings(sorted)
	clauses, rootArgs := pathscope.CoverageClauses("t."+tb.scopeColumn, roots, 3)
	// The same placeholders bind the file path's clauses: only the column differs.
	fileClauses, _ := pathscope.CoverageClauses("f.file_path", roots, 3)
	args := append([]any{folderID, sorted}, rootArgs...)
	batch := &pgx.Batch{}
	batch.Queue(snapshotFolderLockSQL(tb.name), snapshotFolderLockArg(folderID))
	batch.Queue("DELETE FROM "+tb.name+" t\n"+
		"WHERE t.media_folder_id = $1\n"+
		"  AND NOT ("+strings.Join(clauses, " OR ")+")\n"+
		"  AND NOT EXISTS (SELECT 1 FROM media_files f\n"+
		"                  WHERE f.media_folder_id = $1 AND "+snapshotJoin(tb.keySpecs(), " AND ", func(c snapshotColumnSpec) string { return "f." + c.name + " = t." + c.name })+"\n"+
		"                    AND ("+strings.Join(fileClauses, " OR ")+"))\n"+
		"  AND (SELECT array_agg(p.path ORDER BY p.path COLLATE \"C\") FROM media_folder_paths p WHERE p.media_folder_id = $1) = $2::text[]", args...)
	if err := sendSnapshotBatch(ctx, pool, batch); err != nil {
		return fmt.Errorf("deleting %s outside roots: %w", tb.name, err)
	}
	return nil
}

// sendSnapshotBatch sends batch, reads every statement's result and closes it;
// an error from any statement fails the call.
func sendSnapshotBatch(ctx context.Context, pool *pgxpool.Pool, batch *pgx.Batch) error {
	results := pool.SendBatch(ctx, batch)
	for range batch.Len() {
		if _, err := results.Exec(); err != nil {
			_ = results.Close()
			return err
		}
	}
	return results.Close()
}

// rowsWithinScope keeps the rows whose path lies at or under scope, so a scan
// writes only the rows inside the scope it reconciles. It follows
// pathWithinAnyRoot, the rule the SQL range bounds of the prune repeat.
func rowsWithinScope[T any](rows []T, scope string, path func(*T) string) []T {
	scopes := []string{scope}
	kept := make([]T, 0, len(rows))
	for i := range rows {
		if pathWithinAnyRoot(path(&rows[i]), scopes) {
			kept = append(kept, rows[i])
		}
	}
	return kept
}

var scannedGroupSnapshot = newSnapshotTable("scanned_media_groups", "sample_observed_root_path",
	func(g *models.ScannedMediaGroup) string { return g.SampleObservedRootPath },
	[]snapshotColumn[models.ScannedMediaGroup]{
		snapshotIntColumn("group_key_version", func(g *models.ScannedMediaGroup) int { return g.GroupKeyVersion }),
		snapshotTextColumn("content_group_key", func(g *models.ScannedMediaGroup) string { return g.ContentGroupKey }),
	},
	[]snapshotColumn[models.ScannedMediaGroup]{
		snapshotTextColumn("state", func(g *models.ScannedMediaGroup) string { return g.State }),
		snapshotTextColumn("inferred_type", func(g *models.ScannedMediaGroup) string { return g.InferredType }),
		snapshotTextColumn("type_confidence", func(g *models.ScannedMediaGroup) string { return g.TypeConfidence }),
		snapshotTextColumn("base_title", func(g *models.ScannedMediaGroup) string { return g.BaseTitle }),
		snapshotIntColumn("base_year", func(g *models.ScannedMediaGroup) int { return g.BaseYear }),
		snapshotTextColumn("tmdb_id", func(g *models.ScannedMediaGroup) string { return g.TmdbID }),
		snapshotTextColumn("imdb_id", func(g *models.ScannedMediaGroup) string { return g.ImdbID }),
		snapshotTextColumn("tvdb_id", func(g *models.ScannedMediaGroup) string { return g.TvdbID }),
		snapshotIntColumn("observed_file_count", func(g *models.ScannedMediaGroup) int { return g.ObservedFileCount }),
		snapshotTextColumn("sample_file_path", func(g *models.ScannedMediaGroup) string { return g.SampleFilePath }),
		snapshotTextColumn("sample_observed_root_path", func(g *models.ScannedMediaGroup) string { return g.SampleObservedRootPath }),
		snapshotJSONColumn("evidence_json", func(g *models.ScannedMediaGroup) []byte { return g.EvidenceJSON }),
		snapshotTextColumn("override_source", func(g *models.ScannedMediaGroup) string { return g.OverrideSource }),
	},
)

var observedLocationSnapshot = newSnapshotTable("observed_media_locations", "observed_root_path",
	func(l *models.ObservedMediaLocation) string { return l.ObservedRootPath },
	[]snapshotColumn[models.ObservedMediaLocation]{
		snapshotTextColumn("observed_root_path", func(l *models.ObservedMediaLocation) string { return l.ObservedRootPath }),
	},
	[]snapshotColumn[models.ObservedMediaLocation]{
		snapshotTextColumn("location_type", func(l *models.ObservedMediaLocation) string { return l.LocationType }),
		snapshotTextColumn("sample_file_path", func(l *models.ObservedMediaLocation) string { return l.SampleFilePath }),
		snapshotIntColumn("observed_file_count", func(l *models.ObservedMediaLocation) int { return l.ObservedFileCount }),
		snapshotIntColumn("content_group_count", func(l *models.ObservedMediaLocation) int { return l.ContentGroupCount }),
		snapshotIntColumn("primary_group_key_version", func(l *models.ObservedMediaLocation) int { return l.PrimaryGroupKeyVersion }),
		snapshotTextColumn("primary_content_group_key", func(l *models.ObservedMediaLocation) string { return l.PrimaryContentGroupKey }),
		snapshotTextColumn("state", func(l *models.ObservedMediaLocation) string { return l.State }),
		snapshotJSONColumn("evidence_json", func(l *models.ObservedMediaLocation) []byte { return l.EvidenceJSON }),
	},
)

var groupLocationSnapshot = newSnapshotTable("media_group_locations", "observed_root_path",
	func(l *models.MediaGroupLocation) string { return l.ObservedRootPath },
	[]snapshotColumn[models.MediaGroupLocation]{
		snapshotIntColumn("group_key_version", func(l *models.MediaGroupLocation) int { return l.GroupKeyVersion }),
		snapshotTextColumn("content_group_key", func(l *models.MediaGroupLocation) string { return l.ContentGroupKey }),
		snapshotTextColumn("observed_root_path", func(l *models.MediaGroupLocation) string { return l.ObservedRootPath }),
	},
	[]snapshotColumn[models.MediaGroupLocation]{
		snapshotBoolColumn("is_primary", func(l *models.MediaGroupLocation) bool { return l.IsPrimary }),
	},
)

// scannedRootSnapshot has no scope column: root snapshots are only upserted by
// a scan. The healthy full-scan prune of unseen roots is DeleteMissingByFolder.
var scannedRootSnapshot = newSnapshotTable("scanned_media_roots", "",
	func(r *models.ScannedMediaRoot) string { return r.RootPath },
	[]snapshotColumn[models.ScannedMediaRoot]{
		snapshotTextColumn("root_path", func(r *models.ScannedMediaRoot) string { return r.RootPath }),
	},
	[]snapshotColumn[models.ScannedMediaRoot]{
		snapshotTextColumn("state", func(r *models.ScannedMediaRoot) string { return r.State }),
		snapshotTextColumn("inferred_type", func(r *models.ScannedMediaRoot) string { return r.InferredType }),
		snapshotTextColumn("type_confidence", func(r *models.ScannedMediaRoot) string { return r.TypeConfidence }),
		snapshotTextColumn("title", func(r *models.ScannedMediaRoot) string { return r.Title }),
		snapshotIntColumn("year", func(r *models.ScannedMediaRoot) int { return r.Year }),
		snapshotTextColumn("tmdb_id", func(r *models.ScannedMediaRoot) string { return r.TmdbID }),
		snapshotTextColumn("imdb_id", func(r *models.ScannedMediaRoot) string { return r.ImdbID }),
		snapshotTextColumn("tvdb_id", func(r *models.ScannedMediaRoot) string { return r.TvdbID }),
		snapshotIntColumn("observed_file_count", func(r *models.ScannedMediaRoot) int { return r.ObservedFileCount }),
		snapshotTextColumn("sample_file_path", func(r *models.ScannedMediaRoot) string { return r.SampleFilePath }),
		snapshotJSONColumn("evidence_json", func(r *models.ScannedMediaRoot) []byte { return r.EvidenceJSON }),
		snapshotTextColumn("override_source", func(r *models.ScannedMediaRoot) string { return r.OverrideSource }),
	},
)
