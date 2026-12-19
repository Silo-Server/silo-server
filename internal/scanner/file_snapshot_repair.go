package scanner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/naming"
)

// Keep the pending check on the file itself. A relink replaces the old path,
// so neither a retry nor a removal event can recover it from the old name.
func providerCheckPending(file *scanStateFile) bool {
	return file != nil && bytes.Contains(file.IdentityJSON, []byte(`"pending_provider_check":`))
}

func departurePending(file *scanStateFile) bool {
	return file != nil && bytes.Contains(file.IdentityJSON, []byte(`"pending_departure":`))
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

// departureCleanup describes the rows a cleanup is about to delete, with the
// same conditions its delete applies.
type departureCleanup struct {
	// ids are deleted by ID. A non-zero idsBefore limits them to rows last
	// written before it, and idsSpareHeld leaves held move sources, as the
	// confirmed empty-root delete does.
	ids          []int
	idsBefore    time.Time
	idsSpareHeld bool
	// sweep deletes the folder's missing rows. A non-zero heldBefore also
	// deletes held sources whose hold predates it, as a complete inventory may.
	sweep      bool
	heldBefore time.Time
}

func optionalTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// departingFiles lists the rows a cleanup may delete that still record a
// group they left.
func (r *FileRepository) departingFiles(ctx context.Context, folderID int, c departureCleanup) ([]*scanStateFile, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+scanStateColumns+` FROM media_files
		WHERE $3 AND media_folder_id = $1 AND missing_since IS NOT NULL AND identity_json ? 'pending_departure'
			AND (NOT (identity_json ? 'pending_move') OR updated_at < $4::timestamptz)
		UNION
		SELECT `+scanStateColumns+` FROM media_files
		WHERE id = ANY($2) AND media_folder_id = $1 AND identity_json ? 'pending_departure'
			AND ($5::timestamptz IS NULL OR updated_at < $5)
			AND NOT ($6 AND identity_json ? 'pending_move')`,
		folderID, c.ids, c.sweep, optionalTime(c.heldBefore), optionalTime(c.idsBefore), c.idsSpareHeld)
	if err != nil {
		return nil, fmt.Errorf("listing unfinished departures: %w", err)
	}
	return scanScanStateRows(rows)
}

// finishDepartures completes the group repair each departing row records
// before a scan deletes it. Deletion skips a row that still records one,
// so a failed repair waits for the next scan instead of being lost. A sweep
// leaves a held move's repair to its retry unless it may delete the source.
func (s *Scanner) finishDepartures(ctx context.Context, folder *models.MediaFolder, cleanup departureCleanup) {
	if !cleanup.sweep && len(cleanup.ids) == 0 {
		return
	}
	files, err := s.fileRepo.departingFiles(ctx, folder.ID, cleanup)
	if err != nil {
		slog.WarnContext(ctx, "scanner: listing unfinished departures failed", "component", "scanner", "folder_id", folder.ID, "error", err)
		return
	}
	pool := s.fileRepo.Pool()
	for _, file := range files {
		err := retryDeparture(ctx, pool, folder, file)
		if _, malformed := errors.AsType[*json.UnmarshalTypeError](err); malformed {
			// A marker no version of this code wrote names no group to repair.
			slog.WarnContext(ctx, "scanner: dropping unreadable departure before cleanup", "component", "scanner",
				"folder_id", folder.ID, "file_id", file.ID, "error", err)
			err = nil
		}
		// A missing row no longer counts toward its current group. A present
		// row about to be deleted still would, so leave that group to its
		// directory scan instead of choosing the doomed file as its sample.
		if err == nil && file.MissingSince != nil {
			err = recheckGroupSnapshot(ctx, pool, folder, file, &file.IdentityJSON)
		}
		if err == nil && (providerCheckPending(file) || departurePending(file)) {
			_, err = pool.Exec(ctx, `UPDATE media_files
				SET identity_json = identity_json - 'pending_provider_check' - 'pending_departure'
				WHERE id = $1 AND identity_json = $2::jsonb`, file.ID, file.IdentityJSON)
		}
		if err != nil {
			slog.WarnContext(ctx, "scanner: finishing departure before cleanup failed", "component", "scanner",
				"folder_id", folder.ID, "file_id", file.ID, "error", err)
		}
	}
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
		queueSnapshotRepair(batch, folderID, *g, previous, false)
	}
	if g.State != groupStateResolved {
		write(batch)
		return sendSnapshotBatch(ctx, pool, batch)
	}

	// A relink moves the row before the old path can report a departure.
	// A tag missing from the new name may have lost its only source.
	// The upsert applies an incoming correction to the whole group, so the
	// first one must also read the sibling that supplies the other fields.
	queueProviderCheck(batch, folder, g, recheck || g.OverrideSource == overrideSourceManual)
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
		queueSnapshotRepair(updates, folder.ID, g, file, false)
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
// Use the files now on record, never the incomplete directory tally. Run it
// after the missing pass, so a version deleted from disk no longer counts.
func repairConflictedLocations(ctx context.Context, pool *pgxpool.Pool, folderID int, locations map[string]bool) error {
	if len(locations) == 0 {
		return nil
	}
	batch := &pgx.Batch{}
	for _, table := range []string{scannedGroupSnapshot.name, observedLocationSnapshot.name, groupLocationSnapshot.name} {
		batch.Queue(snapshotFolderLockSQL(table), snapshotFolderLockArg(folderID))
	}
	for root := range locations {
		queueSnapshotRepair(batch, folderID, models.ScannedMediaGroup{SampleObservedRootPath: root}, nil, true)
	}
	return sendSnapshotBatch(ctx, pool, batch)
}

// repairLeftLocation counts a location again after a row moved out of it
// without changing group, which records no departure to repair it.
func repairLeftLocation(ctx context.Context, pool *pgxpool.Pool, folderID int, root string) error {
	batch := &pgx.Batch{}
	for _, table := range []string{scannedGroupSnapshot.name, observedLocationSnapshot.name, groupLocationSnapshot.name} {
		batch.Queue(snapshotFolderLockSQL(table), snapshotFolderLockArg(folderID))
	}
	queueSnapshotRepair(batch, folderID, models.ScannedMediaGroup{SampleObservedRootPath: root}, nil, false)
	return sendSnapshotBatch(ctx, pool, batch)
}

// queueSnapshotRepair repairs the location at current's sample root, the
// groups current and previous name, the group whose sample is current's
// sample file, and groups that link the root but sample elsewhere.
// allGroups also rechecks every group that samples or links the root, which
// a directory scan's conflict needs because it names no group.
func queueSnapshotRepair(batch *pgx.Batch, folderID int, current models.ScannedMediaGroup, previous *scanStateFile, allGroups bool) {
	var previousVersion int
	var previousKey string
	if previous != nil {
		previousVersion, previousKey = previous.GroupKeyVersion, previous.ContentGroupKey
	}
	batch.Queue(fileSnapshotRepairSQL, folderID, current.SampleObservedRootPath, previousVersion, previousKey, current.State, current.SampleFilePath,
		allGroups, current.GroupKeyVersion, current.ContentGroupKey)
}

// The roots API advertises each group's sample as its override path. Check
// the scanned root and retained samples against the same view of media_files.
// Another scan may have committed file changes without updating locations.
// Old links survive retries, and the sample itself can predate those links.
//
// A flat library keeps thousands of groups at one root, so a root that was
// and still is split keeps its stored counts, and only a root that splits,
// stops being split or has no location yet rechecks all of its groups.
// Otherwise no group sampled there gains or loses an alternative root. The
// named groups and the group the scanned file samples (a retry after its
// write committed) cover a sample that left, and groups that link the root
// but sample elsewhere carry that other root's repair. A stale sample an
// interrupted walk left elsewhere at the root waits for a directory scan.
const fileSnapshotRepairSQL = `WITH stored AS MATERIALIZED (
	SELECT content_group_count, observed_file_count, sample_file_path, location_type
	FROM observed_media_locations WHERE media_folder_id = $1 AND observed_root_path = $2
), steady AS MATERIALIZED (
	-- A root the last directory scan stored as split that still holds two
	-- groups keeps its stored counts, as single-file scans keep file counts.
	-- Counting a flat library's root exactly costs a sort of every file there.
	SELECT NOT $7::bool AND EXISTS (SELECT 1 FROM stored WHERE content_group_count > 1) AND EXISTS (
		SELECT 1 FROM (
			SELECT group_key_version, content_group_key FROM media_files
			WHERE media_folder_id = $1 AND observed_root_path = $2 AND missing_since IS NULL
			LIMIT 1
		) first JOIN media_files other ON other.media_folder_id = $1 AND other.observed_root_path = $2
			AND other.missing_since IS NULL
			AND (other.group_key_version, other.content_group_key) <> (first.group_key_version, first.content_group_key)
	) AS kept
), here AS MATERIALIZED (
	SELECT content_group_count::bigint AS groups, 0 AS version, ''::text AS key,
		observed_file_count::bigint AS files, sample_file_path AS sample, location_type
	FROM stored WHERE (SELECT kept FROM steady)
	UNION ALL
	-- Group first: a hash aggregate on two columns is far cheaper than
	-- count(DISTINCT) over row values at a root with thousands of groups.
	SELECT * FROM (
		SELECT count(*) AS groups, min(group_key_version) AS version, min(content_group_key) AS key,
			COALESCE(sum(files), 0) AS files, min(sample) AS sample, min(location_type) AS location_type
		FROM (
			SELECT group_key_version, content_group_key, count(*) AS files,
				min(file_path) AS sample, min(base_type) AS location_type
			FROM media_files WHERE media_folder_id = $1 AND observed_root_path = $2
				AND missing_since IS NULL
			GROUP BY group_key_version, content_group_key
		) per_group
	) exact WHERE NOT (SELECT kept FROM steady)
), reshaped AS MATERIALIZED (
	SELECT $7::bool OR NOT EXISTS (
		SELECT 1 FROM observed_media_locations l CROSS JOIN here h
		WHERE l.media_folder_id = $1 AND l.observed_root_path = $2
			AND (l.content_group_count = 1) = (h.groups = 1)
	) AS all_groups
), candidates AS (
	SELECT $3::int AS group_key_version, $4::text AS content_group_key WHERE $4 <> ''
	UNION
	SELECT $8::int, $9::text WHERE $9 <> ''
	UNION
	SELECT l.group_key_version, l.content_group_key FROM media_group_locations l
	JOIN scanned_media_groups g ON g.media_folder_id = l.media_folder_id
		AND g.group_key_version = l.group_key_version AND g.content_group_key = l.content_group_key
	WHERE l.media_folder_id = $1 AND l.observed_root_path = $2
		AND ((SELECT all_groups FROM reshaped) OR g.sample_observed_root_path <> $2)
	UNION
	SELECT group_key_version, content_group_key FROM scanned_media_groups
	WHERE media_folder_id = $1 AND sample_observed_root_path = $2
		AND ((SELECT all_groups FROM reshaped) OR sample_file_path = $6)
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
	SELECT sample_observed_root_path AS observed_root_path FROM affected
	EXCEPT
	SELECT $2::text
), membership AS MATERIALIZED (
	SELECT $2::text AS observed_root_path, h.groups, h.files, h.sample, h.location_type,
		CASE WHEN $5 = 'ambiguous' OR (h.files = 1 AND h.sample = $6) THEN NULLIF($5, '') END AS new_state,
		CASE WHEN h.groups = 1 THEN h.version ELSE 0 END AS version,
		CASE WHEN h.groups = 1 THEN h.key ELSE '' END AS key
	FROM here h
	UNION ALL
	SELECT r.observed_root_path, m.groups, m.files, m.sample, m.location_type, NULL::text,
		CASE WHEN m.groups = 1 THEN m.version ELSE 0 END,
		CASE WHEN m.groups = 1 THEN m.key ELSE '' END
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
