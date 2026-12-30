package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/database/pglock"
	"github.com/Silo-Server/silo-server/internal/pathscope"
)

// localSidecarRecord is the stored fingerprint of one target's local sidecar
// files in one library (table local_sidecar_fingerprints).
type localSidecarRecord struct {
	FolderID   int
	TargetType string // RefreshTargetItem, RefreshTargetSeason or RefreshTargetEpisode
	ContentID  string
	// ItemID is the item the target belongs to: itself, or a season's or
	// episode's series.
	ItemID string
	// Fingerprint hashes the sidecar files the local provider applied.
	Fingerprint string
	// FolderDigest (items only) hashes every sidecar file in the item's
	// folders, as a scan lists them.
	FolderDigest string
	// ProviderIDs (items only) are the IDs the item's NFO declared when it was
	// last checked: the baseline an identity correction is measured against.
	ProviderIDs map[string]string
	// Baseline marks a first-sight record. It is stored only where no record
	// exists yet, so a concurrent check's record is kept and an edit made
	// between the two is still found.
	Baseline bool
	// ifFingerprint, when set, makes the write conditional: it replaces the
	// stored record only while that record's fingerprint is still this one,
	// the fingerprint the check read. A scan's batch, written outside the
	// item lock, then never overwrites a record another check stored since.
	ifFingerprint *string
}

// localSidecarContent is a matched item with present files in one library:
// one of its media files, and the folders local sidecars for it can sit in
// (those holding its files, and their observed roots).
type localSidecarContent struct {
	FolderID  int
	ContentID string
	Type      string
	File      string
	Dirs      []string
}

// localSidecarStore persists local sidecar fingerprints.
type localSidecarStore interface {
	ListScopeContents(ctx context.Context, folderID int, scopePath string) ([]localSidecarContent, error)
	ListContents(ctx context.Context, contentID string) ([]localSidecarContent, error)
	Get(ctx context.Context, folderID int, targetType string, contentIDs []string) (map[string]localSidecarRecord, error)
	Upsert(ctx context.Context, records []localSidecarRecord) error
	AdvanceFolderDigest(ctx context.Context, folderID int, contentID, fingerprint, digest string) error
	RecheckJoinedMovie(ctx context.Context, folderID int, contentID string, wrote, addRecord bool) error
	FoldersSaved(ctx context.Context, folderID int, contentID string) (bool, error)
	SeriesChildren(ctx context.Context, seriesID string) (map[int]string, map[episodeResultKey]string, error)
	LockItem(ctx context.Context, contentID string) (unlock func(), locked bool, err error)
	TryLockItem(ctx context.Context, contentID string) (unlock func(), locked bool, err error)
	ContentIDOfFile(ctx context.Context, folderID int, path string) (string, error)
	ItemArtworkState(ctx context.Context, contentID string) (members []int, hasObservations bool, err error)
	ArtworkObservations(ctx context.Context, targetType, contentID string) ([]localArtworkObservation, error)
	CommitArtworkObservations(ctx context.Context, commit artworkCommit) error
	ChildArtworkState(ctx context.Context, seriesID string) (map[childArtworkKey][]int, error)
	ChildArtworkObservations(ctx context.Context, seriesID string) (map[childArtworkKey]map[int]LocalArtworkView, error)
	CommitArtworkObservationBatch(ctx context.Context, commits []artworkCommit) error
	ReconcileMayFindTargets(ctx context.Context, folderID int) (bool, error)
	MarkArtworkObserved(ctx context.Context, folderID int, itemID, targetType string, contentIDs []string) error
	ReconcileTargets(ctx context.Context, q reconcileQuery) ([]reconcileTarget, error)
	WriteSeasonArtwork(ctx context.Context, rows []childArtworkRow) error
	WriteEpisodeArtwork(ctx context.Context, rows []childArtworkRow) error
}

// localSidecarLockSlots bounds the item locks one process holds or waits for
// at once, as a share of the pool like the chapter thumbnail locks: a lock pins
// a pooled connection while its re-apply runs on others, so the scheduled
// refresh's workers must not take a lock each.
func localSidecarLockSlots(pool *pgxpool.Pool) int {
	return min(4, max(1, int(pool.Config().MaxConns)/4))
}

// localSidecarLockWait bounds how long LockItem waits for a slot and for
// another holder of the item's lock. A merge holds it for milliseconds; a
// re-anchoring refresh can hold it much longer.
const localSidecarLockWait = 30 * time.Second

// LocalSidecarRepository stores local sidecar fingerprints in Postgres.
type LocalSidecarRepository struct {
	pool     *pgxpool.Pool
	slots    chan struct{}
	lockWait time.Duration
	// lockConnConfig, set for a pool of two connections or fewer, makes each
	// item lock take a connection of its own instead of one of the pool's.
	lockConnConfig *pgx.ConnConfig
}

// NewLocalSidecarRepository returns a repository backed by pool, or nil
// without one.
func NewLocalSidecarRepository(pool *pgxpool.Pool) *LocalSidecarRepository {
	if pool == nil {
		return nil
	}
	repo := &LocalSidecarRepository{pool: pool, slots: make(chan struct{}, localSidecarLockSlots(pool)), lockWait: localSidecarLockWait}
	if config := pool.Config(); config.MaxConns <= 2 {
		// A pinned lock connection, beside a chapter thumbnail lock's, could
		// leave such a pool nothing for the re-apply itself.
		repo.lockConnConfig = config.ConnConfig
	}
	return repo
}

// The listings need any fixed order of a title's files. Bytewise is far cheaper
// than the database's language rules for a whole library, and selecting the path
// as it is sorted keeps one copy of it in the sort.
const localSidecarContentColumns = `mf.media_folder_id, mf.content_id, mi.type, mf.file_path COLLATE "C", COALESCE(mf.observed_root_path, '')`

const localSidecarContentFilter = `mf.missing_since IS NULL AND mf.extra_id IS NULL AND mi.status = 'matched'`

// ListScopeContents returns the matched items with a file under scopePath in
// a library, each with the folders of all its files in that library.
func (r *LocalSidecarRepository) ListScopeContents(ctx context.Context, folderID int, scopePath string) ([]localSidecarContent, error) {
	clauses, args := pathscope.RangeCoverageClauses("file_path", []string{scopePath}, 2)
	query := `WITH scoped AS (
			SELECT DISTINCT content_id FROM media_files
			WHERE media_folder_id = $1 AND content_id IS NOT NULL AND (` + strings.Join(clauses, " OR ") + `)
		)
		SELECT ` + localSidecarContentColumns + `
		FROM media_files mf
		JOIN scoped ON scoped.content_id = mf.content_id
		JOIN media_items mi ON mi.content_id = mf.content_id
		WHERE mf.media_folder_id = $1 AND ` + localSidecarContentFilter + `
		ORDER BY mf.content_id, mf.file_path COLLATE "C"`
	return r.listContents(ctx, query, append([]any{folderID}, args...)...)
}

// ListContents returns a matched item once per library holding its files,
// with the folders of its files there.
func (r *LocalSidecarRepository) ListContents(ctx context.Context, contentID string) ([]localSidecarContent, error) {
	query := `SELECT ` + localSidecarContentColumns + `
		FROM media_files mf
		JOIN media_items mi ON mi.content_id = mf.content_id
		WHERE mf.content_id = $1 AND ` + localSidecarContentFilter + `
		ORDER BY mf.media_folder_id, mf.file_path COLLATE "C"`
	return r.listContents(ctx, query, contentID)
}

func (r *LocalSidecarRepository) listContents(ctx context.Context, query string, args ...any) ([]localSidecarContent, error) {
	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing local sidecar contents: %w", err)
	}
	defer rows.Close()
	var out []localSidecarContent
	for rows.Next() {
		var folderID int
		var contentID, itemType, filePath, observedRoot string
		if err := rows.Scan(&folderID, &contentID, &itemType, &filePath, &observedRoot); err != nil {
			return nil, fmt.Errorf("scanning local sidecar content: %w", err)
		}
		if n := len(out); n == 0 || out[n-1].ContentID != contentID || out[n-1].FolderID != folderID {
			out = append(out, localSidecarContent{FolderID: folderID, ContentID: contentID, Type: itemType, File: filePath})
		}
		content := &out[len(out)-1]
		content.Dirs = append(content.Dirs, filepath.Dir(filePath), observedRoot)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing local sidecar contents: %w", err)
	}
	for i := range out {
		out[i].Dirs = compactUniqueFilePaths(out[i].Dirs)
	}
	return out, nil
}

// Get returns a library's stored records of one target type, keyed by
// content ID.
func (r *LocalSidecarRepository) Get(ctx context.Context, folderID int, targetType string, contentIDs []string) (map[string]localSidecarRecord, error) {
	out := make(map[string]localSidecarRecord, len(contentIDs))
	if len(contentIDs) == 0 {
		return out, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT content_id, item_id, fingerprint, folder_digest, provider_ids
		FROM local_sidecar_fingerprints
		WHERE content_id = ANY($1::text[]) AND target_type = $2 AND media_folder_id = $3`, contentIDs, targetType, folderID)
	if err != nil {
		return nil, fmt.Errorf("loading local sidecar fingerprints: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		record := localSidecarRecord{FolderID: folderID, TargetType: targetType}
		var providerIDs []byte
		if err := rows.Scan(&record.ContentID, &record.ItemID, &record.Fingerprint, &record.FolderDigest, &providerIDs); err != nil {
			return nil, fmt.Errorf("scanning local sidecar fingerprint: %w", err)
		}
		if err := json.Unmarshal(providerIDs, &record.ProviderIDs); err != nil {
			return nil, fmt.Errorf("decoding local sidecar provider ids: %w", err)
		}
		out[record.ContentID] = record
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("loading local sidecar fingerprints: %w", err)
	}
	return out, nil
}

// Upsert stores records, replacing any stored for the same targets. A
// baseline record replaces none, and a conditional one (ifFingerprint) only a
// record whose fingerprint still matches. A record whose item was deleted
// meanwhile is dropped.
func (r *LocalSidecarRepository) Upsert(ctx context.Context, records []localSidecarRecord) error {
	var baselines, conditional, updates []localSidecarRecord
	for _, record := range records {
		switch {
		case record.Baseline:
			baselines = append(baselines, record)
		case record.ifFingerprint != nil:
			conditional = append(conditional, record)
		default:
			updates = append(updates, record)
		}
	}
	if len(records) == 0 {
		return nil
	}
	// One transaction: a batch never lands half stored, such as a series'
	// record without its seasons' and episodes'.
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("storing local sidecar fingerprints: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if err := storeRecords(ctx, tx, baselines, `DO NOTHING`); err != nil {
		return err
	}
	if err := storeRecordsIfUnchanged(ctx, tx, conditional); err != nil {
		return err
	}
	if err := storeRecords(ctx, tx, updates, localSidecarReplace); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("storing local sidecar fingerprints: %w", err)
	}
	return nil
}

// AdvanceFolderDigest stores an item record's folder digest while its
// fingerprint is still fingerprint; a record another check stored since is
// left as it is.
func (r *LocalSidecarRepository) AdvanceFolderDigest(ctx context.Context, folderID int, contentID, fingerprint, digest string) error {
	_, err := r.pool.Exec(ctx, `
		UPDATE local_sidecar_fingerprints SET folder_digest = $4, checked_at = now()
		WHERE content_id = $2 AND target_type = 'item' AND media_folder_id = $1 AND fingerprint = $3`,
		folderID, contentID, fingerprint, digest)
	if err != nil {
		return fmt.Errorf("storing local sidecar folder digest: %w", err)
	}
	return nil
}

// recordColumns are records laid out as the arrays the batch statements
// unnest.
type recordColumns struct {
	folderIDs                                                                  []int32
	targetTypes, contentIDs, itemIDs, fingerprints, folderDigests, providerIDs []string
	ifFingerprints                                                             []string
}

func columnsOf(records []localSidecarRecord) (recordColumns, error) {
	n := len(records)
	c := recordColumns{
		folderIDs:   make([]int32, n),
		targetTypes: make([]string, n), contentIDs: make([]string, n), itemIDs: make([]string, n),
		fingerprints: make([]string, n), folderDigests: make([]string, n), providerIDs: make([]string, n),
		ifFingerprints: make([]string, n),
	}
	for i, record := range records {
		ids := record.ProviderIDs
		if ids == nil {
			ids = map[string]string{}
		}
		encoded, err := json.Marshal(ids)
		if err != nil {
			return recordColumns{}, fmt.Errorf("encoding local sidecar provider ids: %w", err)
		}
		c.folderIDs[i] = int32(record.FolderID) //nolint:gosec // media_folders.id is an integer column
		c.targetTypes[i] = record.TargetType
		c.contentIDs[i] = record.ContentID
		c.itemIDs[i] = record.ItemID
		c.fingerprints[i] = record.Fingerprint
		c.folderDigests[i] = record.FolderDigest
		c.providerIDs[i] = string(encoded)
		if record.ifFingerprint != nil {
			c.ifFingerprints[i] = *record.ifFingerprint
		}
	}
	return c, nil
}

// localSidecarReplace is the conflict clause of a record that replaces the one
// stored for its target.
const localSidecarReplace = `DO UPDATE SET
			item_id = EXCLUDED.item_id,
			fingerprint = EXCLUDED.fingerprint,
			folder_digest = EXCLUDED.folder_digest,
			provider_ids = EXCLUDED.provider_ids,
			checked_at = EXCLUDED.checked_at`

// writeItemWithMatchRecord runs upsert, the write that moves an item to
// matched, and stores record in the same transaction when the item was absent
// or had no match yet (pending, unmatched or ambiguous). It reports whether it
// stored the record. A scan lists only matched items, so the record is
// committed before any scan can see the item, and no scan has stored one for an
// item without a match: replacing is safe. A row that was already matched keeps
// its records, which a scan may have advanced past what this match read; for a
// movie, which this match gave another version, they are marked for the next
// check (recheckJoinedMovie). An existing row is read under the row lock the
// upsert takes anyway, so no other writer changes its status between the read
// and the write. An absent row has nothing to lock, so a writer that inserts it
// between the read and the write is not excluded; every caller passes the ID of
// the item it matches, so the row exists.
func writeItemWithMatchRecord(ctx context.Context, tx pgx.Tx, record localSidecarRecord, isSeries bool, upsert func() error) (bool, error) {
	var status string
	var provisional bool
	switch err := tx.QueryRow(ctx, `SELECT status FROM media_items WHERE content_id = $1 FOR UPDATE`, record.ContentID).Scan(&status); {
	case errors.Is(err, pgx.ErrNoRows):
		provisional = true
	case err != nil:
		return false, fmt.Errorf("reading status of %s: %w", record.ContentID, err)
	default:
		provisional = isProvisionalOwnershipStatus(status)
	}
	if err := upsert(); err != nil {
		return false, err
	}
	onConflict := localSidecarReplace
	if !provisional {
		if isSeries {
			return false, nil
		}
		if err := recheckJoinedMovie(ctx, tx, record.FolderID, record.ContentID, true); err != nil {
			return false, err
		}
		record.FolderDigest = matchedBeforeDigest
		onConflict = `DO NOTHING`
	}
	if err := storeRecords(ctx, tx, []localSidecarRecord{record}, onConflict); err != nil {
		return false, err
	}
	return provisional, nil
}

// recheckJoinedMovie makes a library's next check look at a matched movie's
// local files again, because another of its versions joined it there. The
// folder digest does not show that: the version's files can have been listed
// before it joined.
//
// When the version's match also wrote to the movie (matched), the check applies
// the files even if they are the same ones. The match read only its own
// version's files, so it can have added the providers' lists to those of an NFO
// beside another version, or replaced that version's artwork. The check itself
// asks whether other text was chosen meanwhile (textFromElsewhere).
//
// The mark is part of the fingerprint and differs each time, so a check that
// read the record before the version joined does not replace it.
func recheckJoinedMovie(ctx context.Context, db interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}, folderID int, contentID string, matched bool) error {
	_, err := db.Exec(ctx, `
		UPDATE local_sidecar_fingerprints l SET
			folder_digest = CASE WHEN l.folder_digest = $6 THEN l.folder_digest ELSE '' END,
			fingerprint = split_part(l.fingerprint, $4, 1)
				|| CASE WHEN $3 OR strpos(l.fingerprint, $5) > 0 THEN $5 ELSE $4 END || gen_random_uuid()
		WHERE l.fingerprint <> ''
		  AND l.content_id = $1 AND l.target_type = 'item' AND l.media_folder_id = $2`,
		contentID, folderID, matched, sidecarRecheckMark, sidecarReapplyMark, matchedBeforeDigest)
	if err != nil {
		return fmt.Errorf("marking the local files of %s for a check: %w", contentID, err)
	}
	return nil
}

// RecheckJoinedMovie is recheckJoinedMovie for a version whose match, if it had
// one, stored no record. With addRecord, a movie the library has no record of,
// such as one that came back with it and was found by its folder's tag, gets a
// marked one.
func (r *LocalSidecarRepository) RecheckJoinedMovie(ctx context.Context, folderID int, contentID string, wrote, addRecord bool) error {
	if err := recheckJoinedMovie(ctx, r.pool, folderID, contentID, wrote); err != nil || !addRecord {
		return err
	}
	return r.Upsert(ctx, []localSidecarRecord{{
		FolderID: folderID, TargetType: RefreshTargetItem, ContentID: contentID, ItemID: contentID,
		Fingerprint: unsettledSidecarFingerprint, FolderDigest: matchedBeforeDigest, Baseline: true,
	}})
}

// FoldersSaved reports whether scans have saved the folder of every file an item
// has in a library. A match can link a file before its scan does that, and until
// then the folder's own NFO and artwork do not count as the item's.
func (r *LocalSidecarRepository) FoldersSaved(ctx context.Context, folderID int, contentID string) (bool, error) {
	var saved bool
	err := r.pool.QueryRow(ctx, `SELECT NOT EXISTS (
		SELECT 1 FROM media_files mf
		WHERE mf.content_id = $2 AND mf.media_folder_id = $1 AND mf.missing_since IS NULL AND mf.extra_id IS NULL
		  AND mf.observed_root_path <> '' AND NOT EXISTS (
			SELECT 1 FROM observed_media_locations l
			WHERE l.media_folder_id = mf.media_folder_id AND l.observed_root_path = mf.observed_root_path))`, folderID, contentID).Scan(&saved)
	if err != nil {
		return false, fmt.Errorf("checking the saved folders of %s: %w", contentID, err)
	}
	return saved, nil
}

// storeRecords inserts records, resolving a conflict with onConflict.
func storeRecords(ctx context.Context, tx pgx.Tx, records []localSidecarRecord, onConflict string) error {
	if len(records) == 0 {
		return nil
	}
	c, err := columnsOf(records)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO local_sidecar_fingerprints (media_folder_id, target_type, content_id, item_id, fingerprint, folder_digest, provider_ids, checked_at)
		SELECT t.media_folder_id, t.target_type, t.content_id, t.item_id, t.fingerprint, t.folder_digest, t.provider_ids::jsonb, now()
		FROM unnest($1::int[], $2::text[], $3::text[], $4::text[], $5::text[], $6::text[], $7::text[])
			AS t(media_folder_id, target_type, content_id, item_id, fingerprint, folder_digest, provider_ids)
		JOIN media_items mi ON mi.content_id = t.item_id
		ON CONFLICT (content_id, target_type, media_folder_id) `+onConflict,
		c.folderIDs, c.targetTypes, c.contentIDs, c.itemIDs, c.fingerprints, c.folderDigests, c.providerIDs)
	if err != nil {
		return fmt.Errorf("storing local sidecar fingerprints: %w", err)
	}
	return nil
}

// storeRecordsIfUnchanged replaces each record's stored row while that row's
// fingerprint is still the record's ifFingerprint and it still belongs to the
// record's live item. A row that changed, moved to another item (a rename
// cascades into item_id) or went away since is left as it is.
func storeRecordsIfUnchanged(ctx context.Context, tx pgx.Tx, records []localSidecarRecord) error {
	if len(records) == 0 {
		return nil
	}
	c, err := columnsOf(records)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		UPDATE local_sidecar_fingerprints AS l SET
			fingerprint = t.fingerprint,
			folder_digest = t.folder_digest,
			provider_ids = t.provider_ids::jsonb,
			checked_at = now()
		FROM unnest($1::int[], $2::text[], $3::text[], $4::text[], $5::text[], $6::text[], $7::text[], $8::text[])
			AS t(media_folder_id, target_type, content_id, item_id, fingerprint, folder_digest, provider_ids, if_fingerprint)
		JOIN media_items mi ON mi.content_id = t.item_id
		WHERE l.media_folder_id = t.media_folder_id AND l.target_type = t.target_type
		  AND l.content_id = t.content_id AND l.item_id = t.item_id
		  AND l.fingerprint = t.if_fingerprint`,
		c.folderIDs, c.targetTypes, c.contentIDs, c.itemIDs, c.fingerprints, c.folderDigests, c.providerIDs, c.ifFingerprints)
	if err != nil {
		return fmt.Errorf("storing local sidecar fingerprints: %w", err)
	}
	return nil
}

// ContentIDOfFile returns the content ID a library's media file belongs to,
// or "" when the file is not cataloged or has none.
func (r *LocalSidecarRepository) ContentIDOfFile(ctx context.Context, folderID int, path string) (string, error) {
	var contentID *string
	err := r.pool.QueryRow(ctx, `
		SELECT content_id FROM media_files
		WHERE media_folder_id = $1 AND file_path = $2`, folderID, path).Scan(&contentID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("loading content id of %s: %w", path, err)
	case contentID == nil:
		return "", nil
	}
	return *contentID, nil
}

// SeriesChildren returns a series' season content IDs by season number and
// its episode content IDs by season and episode number.
func (r *LocalSidecarRepository) SeriesChildren(ctx context.Context, seriesID string) (map[int]string, map[episodeResultKey]string, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT content_id, season_number, NULL::int FROM seasons WHERE series_id = $1
		UNION ALL
		SELECT content_id, season_number, episode_number FROM episodes WHERE series_id = $1`, seriesID)
	if err != nil {
		return nil, nil, fmt.Errorf("listing series children: %w", err)
	}
	defer rows.Close()
	seasons := make(map[int]string)
	episodes := make(map[episodeResultKey]string)
	for rows.Next() {
		var contentID string
		var seasonNumber int
		var episodeNumber *int
		if err := rows.Scan(&contentID, &seasonNumber, &episodeNumber); err != nil {
			return nil, nil, fmt.Errorf("scanning series child: %w", err)
		}
		if episodeNumber == nil {
			seasons[seasonNumber] = contentID
		} else {
			episodes[episodeResultKey{seasonNumber, *episodeNumber}] = contentID
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("listing series children: %w", err)
	}
	return seasons, episodes, nil
}

// LockItem takes a cluster-wide lock on one title's local sidecar and artwork
// state, held until unlock is called. The lock names the title, not a library:
// a scan and the scheduled refresh, on any node and in any library holding the
// title, then re-apply it and store its fingerprints and artwork observations
// one at a time, so a stored fingerprint never describes newer files than the
// item shows and one library's write never publishes art chosen from a view
// another library has already replaced.
//
// It waits up to lockWait in all, for a slot, a connection and another
// holder, so an edit saved while one re-applies the item is applied right
// after it. locked is false when the wait runs out; the next check then looks
// again.
func (r *LocalSidecarRepository) LockItem(ctx context.Context, contentID string) (func(), bool, error) {
	return r.lockItem(ctx, contentID, r.lockWait)
}

// localSidecarLockConnectWait bounds the connection a small pool's lock opens
// for itself (lockConnConfig), apart from the lock's own wait.
const localSidecarLockConnectWait = time.Second

// TryLockItem is LockItem that gives up after one millisecond, for a write that
// already holds a lock another thing may wait on and must not wait for this one
// (pglock waits at least a millisecond).
func (r *LocalSidecarRepository) TryLockItem(ctx context.Context, contentID string) (func(), bool, error) {
	return r.lockItem(ctx, contentID, time.Millisecond)
}

func (r *LocalSidecarRepository) lockItem(ctx context.Context, contentID string, wait time.Duration) (func(), bool, error) {
	deadline := time.Now().Add(wait)
	waitCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	timedOut := func(err error) bool { return ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) }
	select {
	case r.slots <- struct{}{}:
	case <-waitCtx.Done():
		if timedOut(waitCtx.Err()) {
			return nil, false, nil
		}
		return nil, false, ctx.Err()
	}
	releaseSlot := func() { <-r.slots }
	key := localSidecarLockKey(contentID)

	if r.lockConnConfig == nil {
		lock, locked, err := pglock.Acquire(ctx, r.pool, key, time.Until(deadline))
		if err != nil || !locked {
			releaseSlot()
			if err != nil {
				return nil, false, fmt.Errorf("locking local sidecar state: %w", err)
			}
			return nil, false, nil
		}
		return func() {
			_ = lock.Release(ctx)
			releaseSlot()
		}, true, nil
	}

	// A small pool cannot spare a connection for the lock: the re-apply needs
	// them. The lock takes a connection of its own instead, one per process (a
	// single slot), as the chapter thumbnail locks do for one-connection pools.
	// Connecting has its own budget, as pglock gives a pool's connection:
	// TryLockItem's millisecond is for the lock, and no handshake fits in it.
	connectCtx, cancelConnect := context.WithTimeout(ctx, max(time.Until(deadline), localSidecarLockConnectWait))
	conn, err := pgx.ConnectConfig(connectCtx, r.lockConnConfig.Copy())
	cancelConnect()
	if err != nil {
		releaseSlot()
		if timedOut(err) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("connecting for local sidecar lock: %w", err)
	}
	closeConn := func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		// Unlock before closing: the server drops a closed session's locks
		// only once its backend exits.
		_, _ = conn.Exec(closeCtx, `SELECT pg_advisory_unlock_all()`)
		_ = conn.Close(closeCtx)
		releaseSlot()
	}
	locked, err := pglock.LockWithin(ctx, conn, key, time.Until(deadline))
	if err != nil || !locked {
		closeConn()
		if err != nil {
			return nil, false, fmt.Errorf("locking local sidecar state: %w", err)
		}
		return nil, false, nil
	}
	return closeConn, true, nil
}

// localSidecarLockKey is the advisory lock key of one title's local sidecar and
// artwork state.
func localSidecarLockKey(contentID string) int64 {
	h := fnv.New64a()
	_, _ = fmt.Fprintf(h, "local_sidecar:%s", contentID)
	return int64(h.Sum64()) //nolint:gosec // a hash; wrapping into the sign bit is fine for a lock key
}
