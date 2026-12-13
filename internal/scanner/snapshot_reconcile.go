package scanner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/naming"
	"github.com/Silo-Server/silo-server/internal/pathscope"
)

// The four scan snapshot tables (scanned_media_groups, observed_media_locations,
// media_group_locations and scanned_media_roots) are reconciled by directory
// scans and seeded by single-file scans. A file scan takes the four folder locks
// in one transaction, in root, group, location and group-location order. A directory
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
	table.upsertSQL = renderSnapshotInsert(name, keySpecs, valueSpecs, false) + renderSnapshotUpsert(name, keySpecs, valueSpecs)
	table.fileSQL = renderSnapshotInsert(name, keySpecs, valueSpecs, true) + fileSnapshotConflict(name, keySpecs, valueSpecs)
	if scopeColumn != "" {
		table.deleteSQL = renderSnapshotDelete(name, scopeColumn, keySpecs)
	}
	return table
}

// These are the reasons naming.InferGroupIdentity marks a file ambiguous.
// An identity override settles that file even if its original name conflicted.
const ambiguousFileSQL = `NOT (f.identity_json ? 'identity_override') AND
	(f.identity_json->'reasons') ?| ARRAY[
		'unrelated_title', 'episode_pattern', 'series_title_conflict',
		'series_assignment_conflict', 'series_identity_missing'
	]`

// A file can reveal a conflict or carry a manual correction. Automatic
// provider IDs have already been checked against the group's present files.
func fileSnapshotConflict(table string, keys, values []snapshotColumnSpec) string {
	if table == scannedGroupTable {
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
			AND (EXCLUDED.state = 'ambiguous'
				OR (t.state = 'resolved' AND (t.override_source = 'manual' OR EXCLUDED.override_source = 'manual'
					OR (t.tmdb_id, t.imdb_id, t.tvdb_id) <> (EXCLUDED.tmdb_id, EXCLUDED.imdb_id, EXCLUDED.tvdb_id)))
				OR (EXCLUDED.override_source = 'manual' AND EXISTS (
					SELECT 1 FROM media_group_overrides o
					WHERE o.media_folder_id = t.media_folder_id AND o.group_key_version = t.group_key_version
						AND o.content_group_key = t.content_group_key
				))
				OR NOT EXISTS (
					SELECT 1 FROM media_files f
					WHERE f.media_folder_id = t.media_folder_id AND f.group_key_version = t.group_key_version
						AND f.content_group_key = t.content_group_key AND f.missing_since IS NULL
						AND f.file_path <> EXCLUDED.sample_file_path
						AND CASE WHEN t.state = 'ambiguous' THEN
							COALESCE(` + ambiguousFileSQL + `, true)
						ELSE t.sample_file_path = EXCLUDED.sample_file_path OR f.file_path = t.sample_file_path END
				))`
	}
	return "ON CONFLICT DO NOTHING"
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
func renderSnapshotInsert(table string, keys, values []snapshotColumnSpec, singleFile bool) string {
	all := append(append([]snapshotColumnSpec(nil), keys...), values...)
	name := func(c snapshotColumnSpec) string { return c.name }
	incoming := snapshotColumnSpec.incoming
	var seed string
	if singleFile && table != "media_group_locations" {
		seed, incoming = fileSnapshotSeed(table, keys)
	}
	return "INSERT INTO " + table + " AS t (media_folder_id, " + snapshotJoin(all, ", ", name) + ", first_seen_at, last_seen_at)\n" +
		"SELECT $1, " + snapshotJoin(all, ", ", incoming) + ", statement_timestamp(), statement_timestamp()\n" +
		"FROM unnest(" + snapshotArrayParams(all, 2) + ") AS i(" + snapshotJoin(all, ", ", name) + ")\n" + seed
}

func fileSnapshotSeed(table string, keys []snapshotColumnSpec) (string, func(snapshotColumnSpec) string) {
	// An interrupted walk can leave the files committed without their
	// snapshots. Count present siblings only for a missing snapshot. On
	// conflict the directory scan's existing count and evidence win.
	match := snapshotJoin(keys, " AND ", func(c snapshotColumnSpec) string { return "s." + c.name + " = i." + c.name })
	members := snapshotJoin(keys, " AND ", func(c snapshotColumnSpec) string { return "f." + c.name + " = i." + c.name })
	if table == "scanned_media_roots" {
		members = "f.canonical_root_path = i.root_path"
	}
	var aggregates string
	if table == scannedGroupTable || table == "observed_media_locations" {
		// A folder scan marks both the group and the location ambiguous
		// when a member conflicts, unless the operator settled its group.
		aggregates = `, bool_or(` + ambiguousFileSQL + ` AND NOT EXISTS (
			SELECT 1 FROM media_group_overrides o WHERE o.media_folder_id = f.media_folder_id
				AND o.group_key_version = f.group_key_version AND o.content_group_key = f.content_group_key
		)) AS ambiguous`
	}
	if table == scannedGroupTable {
		aggregates += ", jsonb_agg(f.observed_root_path ORDER BY f.file_path) AS roots"
	}
	seed := `CROSS JOIN LATERAL (
	SELECT count(*) AS files` + aggregates + `
	FROM media_files f WHERE f.media_folder_id = $1 AND f.missing_since IS NULL AND ` + members + `
	AND NOT EXISTS (SELECT 1 FROM ` + table + ` s WHERE s.media_folder_id = $1 AND ` + match + `)
) seed
`
	return seed, func(c snapshotColumnSpec) string {
		if c.name == "state" && aggregates != "" {
			return "CASE WHEN seed.ambiguous THEN 'ambiguous' ELSE i.state END"
		}
		if c.name == "observed_file_count" {
			return "COALESCE(NULLIF(seed.files, 0), i.observed_file_count)"
		}
		if c.name == "evidence_json" && table == scannedGroupTable {
			return "CASE WHEN seed.files > 0 THEN jsonb_build_object('file_count', seed.files, 'observed_roots', seed.roots) ELSE " + c.incoming() + " END"
		}
		return c.incoming()
	}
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

// Keep the pending check on the file itself. A relink replaces the old path,
// so neither a retry nor a removal event can recover it from the old name.
func providerCheckPending(file *scanStateFile) bool {
	return file != nil && bytes.Contains(file.IdentityJSON, []byte(`"pending_provider_check":`))
}

type pendingDeparture struct {
	ScanID  string `json:"scan_id"`
	Version int    `json:"version"`
	Key     string `json:"key"`
	Root    string `json:"root"`
}

// Finish an interrupted group change before the file can be rewritten or
// moved again. Retrying the same check is safe if the snapshot already committed.
func retryDeparture(ctx context.Context, pool *pgxpool.Pool, folder *models.MediaFolder, file *scanStateFile) error {
	var evidence struct {
		Departure *pendingDeparture `json:"pending_departure"`
	}
	if err := json.Unmarshal(file.IdentityJSON, &evidence); err != nil {
		return err
	}
	if d := evidence.Departure; d != nil {
		return reconcileDepartedSnapshot(ctx, pool, folder, &scanStateFile{
			GroupKeyVersion: d.Version, ContentGroupKey: d.Key, ObservedRootPath: d.Root, FilePath: file.FilePath,
		})
	}
	return nil
}

// Only a departure needs an owner. The provider check reads the current
// group under lock, but a different scan may have left another group.
func withProviderCheck(group fileGroupAssignment, departure *scanStateFile, scanID string) (fileGroupAssignment, error) {
	var evidence map[string]json.RawMessage
	if err := json.Unmarshal(group.EvidenceJSON, &evidence); err != nil {
		return group, err
	}
	if evidence == nil {
		return group, errors.New("missing file identity evidence")
	}
	evidence["pending_provider_check"] = json.RawMessage("true")
	if departure != nil {
		evidence["pending_departure"], _ = json.Marshal(pendingDeparture{
			ScanID: scanID, Version: departure.GroupKeyVersion, Key: departure.ContentGroupKey, Root: departure.ObservedRootPath,
		})
	}
	data, err := json.Marshal(evidence)
	if err != nil {
		return group, err
	}
	group.EvidenceJSON = data
	return group, nil
}

// seedFileSnapshots records newly discovered roots and groups for matching.
// One file cannot describe its siblings, so only a directory scan may replace
// existing file counts and usable samples. A conflict can invalidate a primary group.
func seedFileSnapshots(ctx context.Context, pool *pgxpool.Pool, folder *models.MediaFolder, roots []models.ScannedMediaRoot, groups groupInferenceResult, previous *scanStateFile, scanID string, recheck bool) error {
	folderID := folder.ID
	batch := &pgx.Batch{}
	scannedRootSnapshot.queueFileSnapshot(batch, folderID, roots)
	if len(groups.ScannedGroups) == 0 {
		return sendSnapshotBatch(ctx, pool, batch)
	}

	// One file has one group. Keep the root and group locks across the
	// provider check and the write so competing file scans agree on the
	// stored tags.
	g := &groups.ScannedGroups[0]
	if previous != nil && (previous.GroupKeyVersion != g.GroupKeyVersion || previous.ContentGroupKey != g.ContentGroupKey) {
		recheck = true
		if err := reconcileDepartedSnapshot(ctx, pool, folder, previous); err != nil {
			return err
		}
	}
	batch.Queue(snapshotFolderLockSQL(scannedGroupSnapshot.name), snapshotFolderLockArg(folderID))
	if recheck {
		// Lock the changed row before reading provider evidence. A rollback
		// leaves its pending check in place for the next attempt.
		batch.Queue(`UPDATE media_files SET identity_json = identity_json - 'pending_provider_check' - 'pending_departure'
			WHERE media_folder_id = $1 AND file_path = $2 AND group_key_version = $3 AND content_group_key = $4
				AND identity_json ? 'pending_provider_check'
				AND (NOT (identity_json ? 'pending_departure') OR identity_json->'pending_departure'->>'scan_id' = $5)`, folderID, g.SampleFilePath, g.GroupKeyVersion, g.ContentGroupKey, scanID)
	}
	write := func(batch *pgx.Batch) {
		batch.Queue(scannedGroupSnapshot.fileSQL, scannedGroupSnapshot.upsertArgs(folderID, groups.ScannedGroups)...)
		observedLocationSnapshot.queueFileSnapshot(batch, folderID, groups.Locations)
		groupLocationSnapshot.queueFileSnapshot(batch, folderID, groups.GroupLocations)
		queueSnapshotRepair(batch, folderID, *g, previous)
	}
	if g.State != groupStateResolved {
		write(batch)
		return sendSnapshotBatch(ctx, pool, batch)
	}

	// A relink moves the row before the old path can report a departure.
	// A tag missing from the new name may have lost its only source.
	queueProviderCheck(batch, folder, g, recheck)
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if err := tx.SendBatch(ctx, batch).Close(); err != nil {
			return err
		}
		updates := &pgx.Batch{}
		write(updates)
		return tx.SendBatch(ctx, updates).Close()
	})
}

// Removing a version can be the last event of a replacement. Recheck
// the surviving tags before the missing row is swept, including on retry.
func reconcileDepartedSnapshot(ctx context.Context, pool *pgxpool.Pool, folder *models.MediaFolder, file *scanStateFile) error {
	return recheckGroupSnapshot(ctx, pool, folder, file, nil)
}

// A directory retry also finishes the changed file's own provider check.
// Clear only the evidence we read, in the same transaction as the repair.
// The caller uses the returned identity for any subsequent guarded write.
func recheckGroupSnapshot(ctx context.Context, pool *pgxpool.Pool, folder *models.MediaFolder, file *scanStateFile, repairedIdentity *[]byte) error {
	if file.ContentGroupKey == "" || file.ObservedRootPath == "" || !SupportsVideoFile(file.FilePath) {
		return nil
	}
	g := models.ScannedMediaGroup{
		GroupKeyVersion: file.GroupKeyVersion, ContentGroupKey: file.ContentGroupKey,
		SampleObservedRootPath: file.ObservedRootPath, OverrideSource: overrideSourceNone,
	}
	batch := &pgx.Batch{}
	batch.Queue(snapshotFolderLockSQL(scannedGroupSnapshot.name), snapshotFolderLockArg(folder.ID))
	if repairedIdentity != nil {
		batch.Queue(`UPDATE media_files SET identity_json = identity_json - 'pending_provider_check' - 'pending_departure'
			WHERE media_folder_id = $1 AND id = $2 AND file_path = $3
				AND group_key_version = $4 AND content_group_key = $5 AND identity_json = $6::jsonb
			RETURNING identity_json`, folder.ID, file.ID, file.FilePath, file.GroupKeyVersion, file.ContentGroupKey, file.IdentityJSON).
			QueryRow(func(row pgx.Row) error {
				err := row.Scan(repairedIdentity)
				if errors.Is(err, pgx.ErrNoRows) {
					return errScanIdentityChanged
				}
				return err
			})
	}
	queueProviderCheck(batch, folder, &g, true)
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if err := tx.SendBatch(ctx, batch).Close(); err != nil {
			return err
		}
		updates := &pgx.Batch{}
		updates.Queue(`UPDATE scanned_media_groups SET tmdb_id=$4, imdb_id=$5, tvdb_id=$6, override_source=$7,
			base_title=COALESCE(NULLIF($8, ''), base_title),
			base_year=CASE WHEN $8 <> '' THEN $9 ELSE base_year END,
			inferred_type=COALESCE(NULLIF($10, ''), inferred_type),
			type_confidence=COALESCE(NULLIF($11, ''), type_confidence),
			last_seen_at=statement_timestamp()
			WHERE media_folder_id=$1 AND group_key_version=$2 AND content_group_key=$3 AND state='resolved'
				AND ((tmdb_id, imdb_id, tvdb_id, override_source) IS DISTINCT FROM ($4, $5, $6, $7)
					OR ($8 <> '' AND (base_title, base_year) IS DISTINCT FROM ($8, $9))
					OR ($10 <> '' AND inferred_type <> $10)
					OR ($11 <> '' AND type_confidence <> $11))
				AND EXISTS (SELECT 1 FROM media_files WHERE media_folder_id=$1 AND group_key_version=$2
					AND content_group_key=$3 AND missing_since IS NULL)`,
			folder.ID, g.GroupKeyVersion, g.ContentGroupKey, g.TmdbID, g.ImdbID, g.TvdbID, g.OverrideSource, g.BaseTitle, g.BaseYear, g.InferredType, g.TypeConfidence)
		for _, table := range []string{observedLocationSnapshot.name, groupLocationSnapshot.name} {
			updates.Queue(snapshotFolderLockSQL(table), snapshotFolderLockArg(folder.ID))
		}
		queueSnapshotRepair(updates, folder.ID, g, file)
		return tx.SendBatch(ctx, updates).Close()
	})
}

func queueProviderCheck(batch *pgx.Batch, folder *models.MediaFolder, g *models.ScannedMediaGroup, recheck bool) {
	batch.Queue(disputedGroupIDsSQL, folder.ID, g.GroupKeyVersion, g.ContentGroupKey,
		g.TmdbID, g.ImdbID, g.TvdbID, recheck, g.SampleFilePath).Query(func(rows pgx.Rows) error {
		return reconcileGroupIDs(rows, g, folder.Paths)
	})
}

// Start from the requested key. A walk can commit all the files before
// writing the first group snapshot, so a new group needs their tags too.
// A non-sample episode omitting another version's tag is not a dispute. Return
// the stored tags alone in that case. Expand the group on a sample mismatch, conflicting
// evidence, loss of a source or a manual correction. OFFSET 0 keeps the
// gate ahead of the member lookup. Lock the files used as evidence
// until the snapshot commits so they cannot disappear mid-decision.
const disputedGroupIDsSQL = `SELECT COALESCE(g.tmdb_id, ''), COALESCE(g.imdb_id, ''), COALESCE(g.tvdb_id, ''),
		COALESCE(f.file_path, ''), COALESCE(f.observed_root_path, ''),
		COALESCE(f.identity_json ? 'identity_override', false), COALESCE(f.file_path = g.sample_file_path, false),
		COALESCE(f.base_title, ''), COALESCE(f.base_year, 0), COALESCE(f.base_type, ''), COALESCE(f.identity_confidence, ''),
		COALESCE(f.identity_json #>> '{identity_override,forced_title}', '') <> '',
		COALESCE(f.identity_json #>> '{identity_override,forced_year}', '0') <> '0',
		COALESCE(f.identity_json #>> '{identity_override,forced_type}', '') <> '',
		COALESCE(f.identity_json #>> '{identity_override,forced_tmdb_id}', ''),
		COALESCE(f.identity_json #>> '{identity_override,forced_imdb_id}', ''),
		COALESCE(f.identity_json #>> '{identity_override,forced_tvdb_id}', ''),
		COALESCE(o.content_group_key, ''), COALESCE(o.forced_type, ''), COALESCE(o.forced_title, ''), COALESCE(o.forced_year, 0),
		COALESCE(o.forced_tmdb_id, ''), COALESCE(o.forced_imdb_id, ''), COALESCE(o.forced_tvdb_id, '')
	FROM (VALUES ($1::int, $2::int, $3::text)) AS target(media_folder_id, group_key_version, content_group_key)
	LEFT JOIN scanned_media_groups g USING (media_folder_id, group_key_version, content_group_key)
	LEFT JOIN media_group_overrides o USING (media_folder_id, group_key_version, content_group_key)
	LEFT JOIN LATERAL (
		SELECT file_path, observed_root_path, identity_json, base_title, base_year, base_type, identity_confidence FROM media_files
		WHERE media_folder_id=$1 AND group_key_version=$2 AND content_group_key=$3 AND missing_since IS NULL
			AND (g.media_folder_id IS NULL OR $7 OR g.override_source='manual' OR o.content_group_key IS NOT NULL OR ($4 <> '' AND g.tmdb_id <> $4)
				OR ($5 <> '' AND g.imdb_id <> $5) OR ($6 <> '' AND g.tvdb_id <> $6)
				-- A sample rescan must verify inherited tags, even if a moved
				-- sibling has not yet retried its interrupted departure.
				OR g.sample_file_path=$8
				OR NOT EXISTS (SELECT 1 FROM media_files s WHERE s.media_folder_id=$1
					AND s.file_path=g.sample_file_path AND s.missing_since IS NULL
					AND s.group_key_version=$2 AND s.content_group_key=$3))
		OFFSET 0 FOR SHARE
	) f ON true
	WHERE (g.media_folder_id IS NULL AND $8 <> '')
		OR (g.state='resolved'
			AND ($7 OR g.override_source='manual' OR o.content_group_key IS NOT NULL OR (g.tmdb_id,g.imdb_id,g.tvdb_id) <> ($4,$5,$6)))`

// A file correction outranks the sample only for the field it sets.
// Prefer the sample on ties, then path order for a stable fallback.
type snapshotFieldSource struct {
	file string
	rank int
}

func (s *snapshotFieldSource) prefer(file string, forced, sample, departure bool) bool {
	rank := 0
	if forced {
		rank += 2
	}
	if sample {
		rank++
	}
	// Without a stored sample, keep the incoming file unless it left.
	if rank == 0 && !departure {
		return false
	}
	if s.file != "" && (rank < s.rank || (rank == s.rank && file >= s.file)) {
		return false
	}
	s.file, s.rank = file, rank
	return true
}

func reconcileGroupIDs(rows pgx.Rows, group *models.ScannedMediaGroup, libraryPaths []string) error {
	var tmdb, imdb, tvdb providerSupport
	var override models.MediaGroupOverride
	var titleSource, yearSource, typeSource snapshotFieldSource
	departure := group.SampleFilePath == ""
	for rows.Next() {
		var stored, forced naming.FolderIDHints
		var file, root, title, kind, confidence string
		var year int
		var manual, sample, forcedTitle, forcedYear, forcedType bool
		if err := rows.Scan(&stored.TmdbID, &stored.ImdbID, &stored.TvdbID, &file, &root, &manual, &sample,
			&title, &year, &kind, &confidence, &forcedTitle, &forcedYear, &forcedType,
			&forced.TmdbID, &forced.ImdbID, &forced.TvdbID,
			&override.ContentGroupKey, &override.ForcedType, &override.ForcedTitle, &override.ForcedYear,
			&override.ForcedTmdbID, &override.ForcedImdbID, &override.ForcedTvdbID); err != nil {
			return err
		}
		if file == "" {
			group.TmdbID, group.ImdbID, group.TvdbID = stored.TmdbID, stored.ImdbID, stored.TvdbID
			continue
		}
		if manual {
			group.OverrideSource = overrideSourceManual
		}
		if titleSource.prefer(file, forcedTitle, sample, departure) {
			group.BaseTitle = title
		}
		if yearSource.prefer(file, forcedYear, sample, departure) {
			group.BaseYear = year
		}
		if typeSource.prefer(file, forcedType, sample, departure) {
			group.InferredType, group.TypeConfidence = kind, confidence
		}
		// A configured library directory is never an identity anchor.
		for _, path := range libraryPaths {
			if root == filepath.Clean(path) {
				root = ""
				break
			}
		}
		ids := naming.GroupProviderIDs(file, root, "")
		group.TmdbID = tmdb.observe(stored.TmdbID, ids.TmdbID, forced.TmdbID)
		group.ImdbID = imdb.observe(stored.ImdbID, ids.ImdbID, forced.ImdbID)
		group.TvdbID = tvdb.observe(stored.TvdbID, ids.TvdbID, forced.TvdbID)
	}
	// As in a directory scan, a group correction replaces only the fields it sets.
	if override.ContentGroupKey != "" {
		*group = applyGroupOverrideToSnapshot(*group, override)
	}
	return rows.Err()
}

// Keep a supported tag. If its source left, only adopt a replacement
// when the remaining versions that name this provider agree.
type providerSupport struct {
	id       string
	conflict bool
	forced   bool
}

func (s *providerSupport) observe(stored, id, forced string) string {
	if forced = strings.TrimSpace(forced); forced != "" {
		if !s.forced {
			*s = providerSupport{forced: true}
		}
		id = forced
	} else if s.forced {
		id = ""
	}
	switch {
	case id == "":
	case id == stored:
		s.id, s.conflict = stored, false
	case s.id == "":
		s.id = id
	case s.id != stored && s.id != id:
		s.conflict = true
	}
	if s.conflict {
		return ""
	}
	return s.id
}

// A sibling correction can commit after another scan split this location.
// Use the files now on record, never the incomplete directory tally.
func repairConflictedLocations(ctx context.Context, pool *pgxpool.Pool, folderID int, locations map[string]bool) error {
	batch := &pgx.Batch{}
	for _, table := range []string{scannedGroupSnapshot.name, observedLocationSnapshot.name, groupLocationSnapshot.name} {
		batch.Queue(snapshotFolderLockSQL(table), snapshotFolderLockArg(folderID))
	}
	for root := range locations {
		queueSnapshotRepair(batch, folderID, models.ScannedMediaGroup{SampleObservedRootPath: root}, nil)
	}
	return sendSnapshotBatch(ctx, pool, batch)
}

func queueSnapshotRepair(batch *pgx.Batch, folderID int, current models.ScannedMediaGroup, previous *scanStateFile) {
	var previousVersion int
	var previousKey string
	if previous != nil {
		previousVersion, previousKey = previous.GroupKeyVersion, previous.ContentGroupKey
	}
	batch.Queue(fileSnapshotRepairSQL, folderID, current.SampleObservedRootPath, previousVersion, previousKey, current.State, current.SampleFilePath)
}

// The roots API advertises each group's sample as its override path. Check
// the scanned root and retained samples against the same view of media_files.
// Another scan may have committed file changes without updating locations.
// Old links survive retries, and the sample itself can predate those links.
const fileSnapshotRepairSQL = `WITH candidates AS (
	SELECT $3::int AS group_key_version, $4::text AS content_group_key WHERE $4 <> ''
	UNION
	SELECT group_key_version, content_group_key FROM media_group_locations
	WHERE media_folder_id = $1 AND observed_root_path = $2
	UNION
	SELECT group_key_version, content_group_key FROM scanned_media_groups
	WHERE media_folder_id = $1 AND sample_observed_root_path = $2
), affected AS (
	SELECT g.group_key_version, g.content_group_key, g.sample_observed_root_path, g.sample_file_path, g.state,
		EXISTS (
			SELECT 1 FROM media_files f
			WHERE f.media_folder_id = $1 AND f.file_path = g.sample_file_path
				AND f.observed_root_path = g.sample_observed_root_path AND f.missing_since IS NULL
				AND f.group_key_version = g.group_key_version AND f.content_group_key = g.content_group_key
		) AS present
	FROM candidates JOIN scanned_media_groups g USING (group_key_version, content_group_key)
	WHERE g.media_folder_id = $1
), roots AS (
	SELECT $2::text AS observed_root_path
	UNION
	SELECT sample_observed_root_path FROM affected
), membership AS MATERIALIZED (
	SELECT r.observed_root_path, m.groups, m.files, m.sample, m.location_type,
		CASE WHEN r.observed_root_path = $2 AND ($5 = 'ambiguous'
			OR (m.files = 1 AND m.sample = $6)) THEN NULLIF($5, '') END AS new_state,
		CASE WHEN m.groups = 1 THEN m.version ELSE 0 END AS version,
		CASE WHEN m.groups = 1 THEN m.key ELSE '' END AS key
	FROM roots r CROSS JOIN LATERAL (
		SELECT count(DISTINCT (group_key_version, content_group_key)) AS groups,
			min(group_key_version) AS version, min(content_group_key) AS key,
			count(*) AS files, min(file_path) AS sample, min(base_type) AS location_type
		FROM media_files WHERE media_folder_id = $1 AND observed_root_path = r.observed_root_path
			AND missing_since IS NULL
	) m
), invalid AS MATERIALIZED (
	SELECT a.*, m.groups FROM affected a
	JOIN membership m ON m.observed_root_path = a.sample_observed_root_path
	WHERE NOT a.present OR m.groups <> 1 OR NOT EXISTS (
		SELECT 1 FROM observed_media_locations l
		WHERE l.media_folder_id = $1 AND l.observed_root_path = a.sample_observed_root_path
	)
), retired AS (
	-- A different title can take over the root without reusing the filename.
	DELETE FROM scanned_media_groups g USING invalid a
	WHERE g.media_folder_id = $1 AND g.group_key_version = a.group_key_version
		AND g.content_group_key = a.content_group_key AND NOT a.present
		AND (a.groups = 1 OR EXISTS (
			SELECT 1 FROM media_files f WHERE f.media_folder_id = $1
				AND f.file_path = g.sample_file_path AND f.missing_since IS NULL
		))
		AND NOT EXISTS (
			SELECT 1 FROM media_files f WHERE f.media_folder_id = $1
				AND f.group_key_version = a.group_key_version AND f.content_group_key = a.content_group_key
				AND f.missing_since IS NULL
		)
), members AS MATERIALIZED (
	-- Collapse all versions at a root before counting its groups. A flat
	-- library can have thousands of invalid samples at the same root.
	SELECT a.group_key_version, a.content_group_key, a.present, f.observed_root_path,
		COALESCE(min(f.file_path) FILTER (WHERE f.file_path = $6), min(f.file_path)) AS file_path,
		bool_or(f.file_path = a.sample_file_path) AS has_sample, min(f.base_type) AS location_type, a.state
	FROM invalid a JOIN media_files f USING (group_key_version, content_group_key)
	WHERE f.media_folder_id = $1 AND f.missing_since IS NULL
	GROUP BY a.group_key_version, a.content_group_key, a.present, f.observed_root_path, a.state
), counts AS MATERIALIZED (
	SELECT observed_root_path, groups, files FROM membership
	UNION ALL
	SELECT r.observed_root_path, m.groups, m.files FROM (
		SELECT observed_root_path FROM members EXCEPT SELECT observed_root_path FROM membership
	) r CROSS JOIN LATERAL (
		SELECT count(DISTINCT (group_key_version, content_group_key)) AS groups, count(*) AS files
		FROM media_files WHERE media_folder_id = $1 AND observed_root_path = r.observed_root_path
			AND missing_since IS NULL
	) m
), chosen AS MATERIALIZED (
	SELECT DISTINCT ON (m.group_key_version, m.content_group_key) m.*, c.groups, c.files,
		l.observed_root_path IS NULL AS unrecorded
	FROM members m JOIN counts c USING (observed_root_path)
	LEFT JOIN observed_media_locations l ON l.media_folder_id = $1
		AND l.observed_root_path = m.observed_root_path
	-- Keep the sample on a split root when there is no unique alternative,
	-- but record its location so the override reports the split.
	WHERE NOT m.present OR c.groups = 1 OR (m.has_sample AND l.observed_root_path IS NULL)
	ORDER BY m.group_key_version, m.content_group_key, c.groups <> 1, l.observed_root_path IS NULL,
		m.file_path <> $6, m.file_path
), unrecorded_roots AS (
	SELECT observed_root_path, location_type, file_path, files, groups, group_key_version, content_group_key, state
	FROM chosen WHERE unrecorded
	UNION ALL
	-- A group outside this repair can still advertise the split root
	-- after the repaired group switches to a unique alternative.
	SELECT m.observed_root_path, m.location_type, m.sample, m.files, m.groups, 0, '', g.state
	FROM membership m
	JOIN scanned_media_groups g ON g.media_folder_id = $1 AND g.sample_observed_root_path = m.observed_root_path
	WHERE m.groups > 1 AND NOT EXISTS (
		SELECT 1 FROM observed_media_locations l
		WHERE l.media_folder_id = $1 AND l.observed_root_path = m.observed_root_path
	) AND NOT EXISTS (
		SELECT 1 FROM affected a
		WHERE a.group_key_version = g.group_key_version AND a.content_group_key = g.content_group_key
	)
), seeded AS (
	-- An interrupted walk can leave a retained or replacement root without a location.
	-- Several groups can choose the same root. Record it once, with a
	-- primary only when every present file belongs to the same group.
	INSERT INTO observed_media_locations (media_folder_id, observed_root_path, location_type,
		sample_file_path, observed_file_count, content_group_count, primary_group_key_version,
		primary_content_group_key, state, evidence_json)
	SELECT DISTINCT ON (observed_root_path) $1, observed_root_path, location_type, file_path, files, groups,
		CASE WHEN groups = 1 THEN group_key_version ELSE 0 END,
		CASE WHEN groups = 1 THEN content_group_key ELSE '' END,
		state, jsonb_build_object('group_count', groups, 'observed_root_path', observed_root_path)
	FROM unrecorded_roots
	ORDER BY observed_root_path, file_path
	ON CONFLICT DO NOTHING
), targets AS (
	SELECT observed_root_path, groups, version, key, new_state FROM membership
	UNION
	SELECT observed_root_path, groups,
		CASE WHEN groups = 1 THEN group_key_version ELSE 0 END AS version,
		CASE WHEN groups = 1 THEN content_group_key ELSE '' END AS key, NULL
	FROM chosen c WHERE NOT EXISTS (SELECT 1 FROM membership m WHERE m.observed_root_path = c.observed_root_path)
), repaired AS (
	UPDATE observed_media_locations l
	SET content_group_count = c.groups, primary_group_key_version = c.version, primary_content_group_key = c.key,
		evidence_json = jsonb_set(l.evidence_json, '{group_count}', to_jsonb(c.groups)),
		-- A file can reveal a conflict. Only the sole remaining file
		-- can clear it without a directory scan.
		state = COALESCE(c.new_state, l.state),
		last_seen_at = statement_timestamp()
	FROM targets c
	WHERE l.media_folder_id = $1 AND l.observed_root_path = c.observed_root_path
		AND ((l.content_group_count, l.primary_group_key_version, l.primary_content_group_key)
			IS DISTINCT FROM (c.groups, c.version, c.key)
			OR l.state <> c.new_state)
)
UPDATE scanned_media_groups g
SET sample_file_path = c.file_path, sample_observed_root_path = c.observed_root_path,
	last_seen_at = statement_timestamp()
FROM chosen c
WHERE g.media_folder_id = $1 AND g.group_key_version = c.group_key_version
	AND g.content_group_key = c.content_group_key
	AND (NOT c.present OR c.groups = 1)
	AND (g.sample_file_path, g.sample_observed_root_path) <> (c.file_path, c.observed_root_path)`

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

const scannedGroupTable = "scanned_media_groups"

var scannedGroupSnapshot = newSnapshotTable(scannedGroupTable, "sample_observed_root_path",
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
