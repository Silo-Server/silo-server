package catalog

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
)

const (
	// defaultArtworkGCGracePeriod is how long displaced artwork waits before the
	// collector may delete it: every link issued before the replacement has
	// expired by then.
	defaultArtworkGCGracePeriod = artworkkey.ReplacedRetention
	artworkTargetSeason         = "season"
	artworkTargetEpisode        = "episode"
	artworkCacheTargetItem      = "item"
	artworkImagePoster          = "poster"
	artworkImageBackdrop        = "backdrop"
	artworkImageLogo            = "logo"
	artworkImageStill           = "still"
	artworkPosterPathColumn     = "poster_path"
	artworkBackdropPathColumn   = "backdrop_path"
	artworkLogoPathColumn       = "logo_path"
	artworkPosterSourceColumn   = "poster_source_path"
	artworkBackdropSourceColumn = "backdrop_source_path"
	artworkLogoSourceColumn     = "logo_source_path"
	artworkPosterThumbColumn    = "poster_thumbhash"
	artworkBackdropThumbColumn  = "backdrop_thumbhash"
	artworkItemsTable           = "media_items"
)

// ErrUnsupportedArtworkSelection reports a target/image-type combination that
// has no artwork column. Handlers should reject these before caching anything.
var ErrUnsupportedArtworkSelection = errors.New("catalog: unsupported artwork selection")

// ArtworkRevisionTracker registers every immutable artwork upload before its
// objects are written, allowing the collector to reclaim uploads that are
// never published. Confirmed live revisions remain dormant in the registry so
// database triggers can later reactivate them.
type ArtworkRevisionTracker struct {
	pool        *pgxpool.Pool
	gracePeriod time.Duration
}

func NewArtworkRevisionTracker(pool *pgxpool.Pool) *ArtworkRevisionTracker {
	if pool == nil {
		return nil
	}
	return &ArtworkRevisionTracker{pool: pool, gracePeriod: defaultArtworkGCGracePeriod}
}

// StartArtworkRevision records an immutable revision with an empty manifest
// before its objects are uploaded, so it serializes with a collector that may
// already be deleting an older, unreferenced copy; the image type lets GC
// expand that pending manifest if an upload only partly succeeds. created
// reports that no upload of the revision was on record, so its objects are not
// in the store unless they predate tracking.
//
// It starts the revision's grace period, also for one that was parked: the
// cacher may reuse objects that are already stored, and an unreferenced copy
// left by a crash must not be collected before it is published again.
func (t *ArtworkRevisionTracker) StartArtworkRevision(ctx context.Context, originalPath, imageType string) (created bool, err error) {
	return t.track(ctx, originalPath, imageType, nil)
}

// TrackArtworkRevision records an immutable revision's object manifest. The
// cacher replaces the empty one of StartArtworkRevision with exact keys only
// after every upload succeeds. That parks the revision: the catalog is about to
// reference it, and checking each new image once more after the grace period
// would cost two writes and a search of every surface. Displacement triggers
// re-arm the row when the reference moves away, and if it never comes, the
// collector's dormant sweep does.
func (t *ArtworkRevisionTracker) TrackArtworkRevision(ctx context.Context, originalPath, imageType string, objectKeys []string) error {
	_, err := t.track(ctx, originalPath, imageType, objectKeys)
	return err
}

func (t *ArtworkRevisionTracker) track(ctx context.Context, originalPath, imageType string, objectKeys []string) (created bool, err error) {
	if t == nil || t.pool == nil {
		return false, fmt.Errorf("catalog: artwork revision tracking is not configured")
	}
	originalPath = strings.TrimSpace(originalPath)
	imageType = strings.ToLower(strings.TrimSpace(imageType))
	keys := compactArtworkObjectKeys(objectKeys)
	if originalPath == "" || strings.Contains(originalPath, "://") || (len(keys) == 0 && imageType == "") {
		return false, nil
	}
	notBefore := time.Now().Add(t.gracePeriod)
	// The list is stored once, in published_keys. object_keys holds keys only
	// for a row without an image type, which the table requires of it; the
	// collector reads both.
	untypedKeys := []string{}
	if imageType == "" {
		untypedKeys = keys
	}
	// deleted_at is cleared because this upsert precedes a re-upload of the
	// exact manifest: the objects exist again once the cacher finishes.
	// Exact keys arrive only after every upload succeeded.
	err = t.pool.QueryRow(ctx, `
		INSERT INTO artwork_revision_gc_candidates (
			original_path, image_type, object_keys, published_keys, not_before, next_attempt_at
		) VALUES ($1, $2, $3, $4, $5::timestamptz, CASE WHEN cardinality($4::text[]) = 0 THEN $5::timestamptz END)
		ON CONFLICT (original_path) DO UPDATE SET
			object_keys = EXCLUDED.object_keys,
            published_keys = CASE
                WHEN cardinality(EXCLUDED.published_keys) > 0 THEN EXCLUDED.published_keys
                WHEN artwork_revision_gc_candidates.deleted_at IS NOT NULL THEN '{}'::text[]
                ELSE coalesce(artwork_revision_gc_candidates.published_keys, '{}'::text[]) END,
			image_type = CASE
				WHEN artwork_revision_gc_candidates.image_type = '' THEN EXCLUDED.image_type
				ELSE artwork_revision_gc_candidates.image_type
			END,
			not_before = EXCLUDED.not_before,
			next_attempt_at = EXCLUDED.next_attempt_at,
			deleted_at = NULL,
			attempt_count = 0,
			locked_at = NULL,
			locked_by = '',
			last_error = '',
			updated_at = NOW()
		RETURNING xmax = 0`, originalPath, imageType, untypedKeys, keys, notBefore).Scan(&created)
	if err != nil {
		return false, fmt.Errorf("catalog: track artwork revision: %w", err)
	}
	return created, nil
}

// ArtworkSelection describes a manually selected, already-cached artwork
// revision. PublishArtworkSelection makes the database pointer and the lock of
// the slot it fills visible atomically, then schedules the displaced revision for delayed cleanup.
type ArtworkSelection struct {
	TargetType      string
	TargetContentID string
	ImageType       string
	StoredPath      string
	SourcePath      string
	Thumbhash       string
}

// ValidateArtworkSelectionTarget reports whether a target/image-type pair maps
// to a real artwork column, so handlers can reject unsupported requests before
// downloading or uploading anything.
func ValidateArtworkSelectionTarget(targetType, imageType string) error {
	_, err := artworkTargetColumns(
		strings.ToLower(strings.TrimSpace(targetType)),
		strings.ToLower(strings.TrimSpace(imageType)),
	)
	return err
}

// PublishArtworkSelection atomically changes the selected artwork, records its
// source, locks that one slot against automatic image refreshes on the row
// that shows it, and queues the old immutable revision
// for reference-aware garbage collection after a grace period.
func (s *DetailService) PublishArtworkSelection(ctx context.Context, selection ArtworkSelection) error {
	if s == nil || s.itemRepo == nil || s.itemRepo.pool == nil {
		return fmt.Errorf("catalog: artwork persistence is not configured")
	}
	tx, err := s.itemRepo.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("catalog: begin artwork publication: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := PublishArtworkSelectionInTx(ctx, tx, selection); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("catalog: commit artwork publication: %w", err)
	}
	return nil
}

// PublishArtworkSelectionInTx is PublishArtworkSelection in the caller's
// transaction.
func PublishArtworkSelectionInTx(ctx context.Context, tx pgx.Tx, selection ArtworkSelection) error {
	selection.TargetType = strings.ToLower(strings.TrimSpace(selection.TargetType))
	selection.ImageType = strings.ToLower(strings.TrimSpace(selection.ImageType))
	selection.TargetContentID = strings.TrimSpace(selection.TargetContentID)
	selection.StoredPath = strings.TrimSpace(selection.StoredPath)
	if selection.TargetContentID == "" || selection.StoredPath == "" {
		return fmt.Errorf("catalog: artwork target and stored path are required")
	}

	slot, err := artworkTargetColumns(selection.TargetType, selection.ImageType)
	if err != nil {
		return err
	}

	var previousPath string
	selectSQL := fmt.Sprintf("SELECT COALESCE(%s, '') FROM %s WHERE content_id = $1 FOR UPDATE", slot.pathColumn, slot.table)
	if err := tx.QueryRow(ctx, selectSQL, selection.TargetContentID).Scan(&previousPath); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return slot.notFound
		}
		return fmt.Errorf("catalog: lock artwork target: %w", err)
	}

	// The pointer and the slot's lock change in one statement on the row
	// locked above, so a refresh upsert of that row sees both or neither.
	setThumbhash := ""
	args := []any{selection.StoredPath, selection.SourcePath, selection.TargetContentID, slot.lockField}
	if slot.thumbhashColumn != "" {
		setThumbhash = fmt.Sprintf(", %s = $5", slot.thumbhashColumn)
		args = append(args, selection.Thumbhash)
	}
	updateSQL := fmt.Sprintf(`
		UPDATE %s
		SET %s = $1, %s = $2%s,
			locked_fields = CASE
				WHEN $4 = ANY(COALESCE(locked_fields, '{}'::integer[])) THEN COALESCE(locked_fields, '{}'::integer[])
				ELSE array_append(COALESCE(locked_fields, '{}'::integer[]), $4)
			END,
			updated_at = NOW()
		WHERE content_id = $3`, slot.table, slot.pathColumn, slot.sourceColumn, setThumbhash)
	if _, err := tx.Exec(ctx, updateSQL, args...); err != nil {
		return fmt.Errorf("catalog: publish artwork pointer: %w", err)
	}
	if err := dropReplacedArtworkCacheJob(ctx, tx, slot, selection); err != nil {
		return err
	}
	// The selected revision is referenced by construction once this transaction
	// commits, so park it dormant immediately: no first-pass verification cycle
	// is needed, and database triggers re-arm it if a later writer displaces it.
	if err := parkArtworkRevision(ctx, tx, selection.StoredPath, selection.ImageType, time.Now().Add(defaultArtworkGCGracePeriod)); err != nil {
		return err
	}

	if previousPath != "" && previousPath != selection.StoredPath {
		if err := queueArtworkRevisionGC(ctx, tx, previousPath, selection.ImageType, time.Now().Add(defaultArtworkGCGracePeriod)); err != nil {
			return err
		}
	}
	return nil
}

// dropReplacedArtworkCacheJob deletes the slot's image cache job when it is for
// a source other than the one just published. The queue keeps one job per slot,
// and one that succeeded tells a later enqueue of the same source that the slot
// already shows that source's copy. The publication made that untrue: once an
// admin undoes the pick, the refresh offers the earlier source again, and the
// finished job would keep the picked image on screen. Deleting a running job
// also keeps its worker, which finishes only a job it still holds, from
// recording that success after this transaction.
func dropReplacedArtworkCacheJob(ctx context.Context, tx pgx.Tx, slot artworkSlot, selection ArtworkSelection) error {
	if _, err := tx.Exec(ctx, `
		DELETE FROM metadata_image_cache_jobs
		WHERE target_type = $1 AND target_content_id = $2 AND image_type = $3 AND target_language = ''
		  AND source_path <> $4`,
		slot.cacheTarget, selection.TargetContentID, selection.ImageType, strings.TrimSpace(selection.SourcePath)); err != nil {
		return fmt.Errorf("catalog: drop replaced artwork cache job: %w", err)
	}
	return nil
}

// QueueArtworkRevisionGC schedules an unreferenced cached revision for cleanup.
// It is used to reclaim an upload when publication fails after object storage
// succeeded. Cleanup still verifies database references before deleting.
func (s *DetailService) QueueArtworkRevisionGC(ctx context.Context, originalPath, imageType string, notBefore time.Time) error {
	if s == nil || s.itemRepo == nil || s.itemRepo.pool == nil {
		return fmt.Errorf("catalog: artwork persistence is not configured")
	}
	return queueArtworkRevisionGC(ctx, s.itemRepo.pool, originalPath, imageType, notBefore)
}

type artworkGCExecer interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
}

// queueArtworkRevisionGC arms a revision for verification after notBefore. The
// stored manifest (when one was tracked pre-upload) is kept; rows without one
// carry the image type so the collector can expand the object keys itself.
func queueArtworkRevisionGC(ctx context.Context, db artworkGCExecer, originalPath, imageType string, notBefore time.Time) error {
	return upsertArtworkRevision(ctx, db, originalPath, imageType, notBefore, false)
}

// parkArtworkRevision registers a revision as referenced and dormant. Only a
// displacement trigger or the collector's dormant sweep re-arms it.
func parkArtworkRevision(ctx context.Context, db artworkGCExecer, originalPath, imageType string, notBefore time.Time) error {
	return upsertArtworkRevision(ctx, db, originalPath, imageType, notBefore, true)
}

func upsertArtworkRevision(
	ctx context.Context,
	db artworkGCExecer,
	originalPath string,
	imageType string,
	notBefore time.Time,
	dormant bool,
) error {
	originalPath = strings.TrimSpace(originalPath)
	imageType = strings.ToLower(strings.TrimSpace(imageType))
	if originalPath == "" || strings.Contains(originalPath, "://") || imageType == "" {
		return nil
	}
	_, err := db.Exec(ctx, `
		INSERT INTO artwork_revision_gc_candidates (
			original_path, image_type, object_keys, not_before, next_attempt_at
		) VALUES ($1, $2, '{}', $3::timestamptz, CASE WHEN $4 THEN NULL ELSE $3::timestamptz END)
		ON CONFLICT (original_path) DO UPDATE SET
			image_type = CASE
				WHEN artwork_revision_gc_candidates.image_type = '' THEN EXCLUDED.image_type
				ELSE artwork_revision_gc_candidates.image_type
			END,
			not_before = EXCLUDED.not_before,
			next_attempt_at = EXCLUDED.next_attempt_at,
			attempt_count = 0,
			locked_at = NULL,
			locked_by = '',
			last_error = '',
			updated_at = NOW()`, originalPath, imageType, notBefore, dormant)
	if err != nil {
		return fmt.Errorf("catalog: queue artwork revision cleanup: %w", err)
	}
	return nil
}

// lockedArtworkAssignments returns ON CONFLICT DO UPDATE assignments for one
// artwork slot of table: columns[0] is the slot's path, the rest its source and
// thumbhash. While lockedSQL holds and the stored slot shows an image, the
// stored columns stay, so a refresh that read the row before an admin
// published artwork cannot write its older copy back. An empty slot still
// fills, as the refresh merge does under the lock.
//
// DO UPDATE sees the conflicting row's latest version, but a subquery in
// lockedSQL reads the statement's snapshot; lockArtworkRowsForUpsert keeps a
// publication that commits while the upsert waits from slipping past it.
func lockedArtworkAssignments(table, lockedSQL string, columns ...string) string {
	assignments := make([]string, len(columns))
	for i, column := range columns {
		assignments[i] = column + " = " + lockedArtworkExpression(table, lockedSQL, column, columns[0])
	}
	return strings.Join(assignments, ",\n\t\t\t")
}

// lockedArtworkExpression is the value the conflict update gives column of the
// slot whose path column is pathColumn; see lockedArtworkAssignments.
func lockedArtworkExpression(table, lockedSQL, column, pathColumn string) string {
	return fmt.Sprintf("CASE WHEN %[2]s AND COALESCE(%[1]s.%[4]s, '') <> '' THEN %[1]s.%[3]s ELSE EXCLUDED.%[3]s END",
		table, lockedSQL, column, pathColumn)
}

// imagesLockedSQL holds when the locked_fields column named by lockedFields
// has FieldImages locked.
func imagesLockedSQL(lockedFields string) string {
	return fmt.Sprintf("%d = ANY(%s)", fieldImagesLocked, lockedFields)
}

// itemSlotLockedSQL holds when an item's slot, named by its lock field, keeps
// its image: the slot's own lock or FieldImages is set in the locked_fields
// column named by lockedFields.
func itemSlotLockedSQL(lockedFields string, slotField int) string {
	return fmt.Sprintf("(%s OR %d = ANY(%s))", imagesLockedSQL(lockedFields), slotField, lockedFields)
}

// seriesImagesLockedSQL holds when the series of the table row being written
// has FieldImages locked, which locks every season and episode image.
func seriesImagesLockedSQL(table string) string {
	return fmt.Sprintf("EXISTS (SELECT 1 FROM media_items WHERE content_id = %s.series_id AND %s)",
		table, imagesLockedSQL("media_items.locked_fields"))
}

// childSlotLockedSQL holds when a season's or episode's slot, named by its
// lock field, keeps its image: the row has the slot locked, which is where an
// admin pick sets it, or its series has FieldImages locked.
func childSlotLockedSQL(table string, slotField int) string {
	return fmt.Sprintf("(%d = ANY(%s.locked_fields) OR %s)", slotField, table, seriesImagesLockedSQL(table))
}

// artworkUpsertTxOptions runs a season or episode upsert at READ COMMITTED, so
// the upsert statement takes a snapshot after lockArtworkRowsForUpsert waited.
var artworkUpsertTxOptions = pgx.TxOptions{IsoLevel: pgx.ReadCommitted}

// lockArtworkRowsForUpsert locks the existing rows an episode upsert is about
// to update, in content-id order, and returns their content IDs; query selects
// content_id. Season upserts lock theirs the same way (see lockSeasonIDs). PublishArtworkSelection changes a season or episode
// row's artwork and its slot lock in one statement under the row's lock, so
// once these locks are held, the next statement's snapshot either includes a
// publication of these rows or none can commit until the upsert does. Rows are
// locked as the upsert would lock them anyway, child before series.
//
// A row another writer creates after this query is not covered, so the upsert
// passes each row it updated (rather than inserted) to checkArtworkRowLocked.
func lockArtworkRowsForUpsert(ctx context.Context, tx pgx.Tx, query string, args ...any) (map[string]struct{}, error) {
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("locking artwork rows: %w", err)
	}
	contentIDs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("locking artwork rows: %w", err)
	}
	locked := make(map[string]struct{}, len(contentIDs))
	for _, contentID := range contentIDs {
		locked[contentID] = struct{}{}
	}
	return locked, nil
}

// errArtworkRowAppeared reports that an upsert updated a row
// lockArtworkRowsForUpsert did not lock: another writer created it in between,
// possibly with published artwork the upsert's snapshot predates.
var errArtworkRowAppeared = errors.New("catalog: artwork row appeared after its lock")

// checkArtworkRowLocked fails an upsert that updated a row it never locked.
// inserted comes from RETURNING (xmax = 0).
func checkArtworkRowLocked(locked map[string]struct{}, contentID string, inserted bool) error {
	if _, ok := locked[contentID]; ok || inserted {
		return nil
	}
	return errArtworkRowAppeared
}

// retryArtworkUpsert reruns a season or episode upsert transaction that failed
// with errArtworkRowAppeared. The rerun locks the row that appeared, so one
// retry normally settles it.
func retryArtworkUpsert(upsert func() error) error {
	const attempts = 3
	var err error
	for range attempts {
		if err = upsert(); !errors.Is(err, errArtworkRowAppeared) {
			return err
		}
	}
	return err
}

func compactArtworkObjectKeys(keys []string) []string {
	seen := make(map[string]struct{}, len(keys))
	result := make([]string, 0, len(keys))
	for _, key := range keys {
		key = strings.TrimSpace(key)
		if key == "" || strings.Contains(key, "://") {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, key)
	}
	return result
}

// artworkSlot is the table, columns and lock of one artwork slot, and the
// target type its image cache jobs carry.
type artworkSlot struct {
	cacheTarget                                      string
	table, pathColumn, sourceColumn, thumbhashColumn string
	lockField                                        int
	notFound                                         error
}

// artworkTargetColumns maps a selection target to its artwork slot. Season
// and episode rows have dedicated tables; every other catalog item type
// (movie, series, audiobook, ebook, manga, ...) stores artwork on its
// media_items row.
func artworkTargetColumns(targetType, imageType string) (artworkSlot, error) {
	switch targetType {
	case artworkTargetSeason:
		switch imageType {
		case artworkImagePoster:
			return artworkSlot{artworkTargetSeason, "seasons", artworkPosterPathColumn, artworkPosterSourceColumn, artworkPosterThumbColumn, fieldPosterLocked, ErrSeasonNotFound}, nil
		case artworkImageBackdrop:
			return artworkSlot{artworkTargetSeason, "seasons", artworkBackdropPathColumn, artworkBackdropSourceColumn, artworkBackdropThumbColumn, fieldBackdropLocked, ErrSeasonNotFound}, nil
		}
	case artworkTargetEpisode:
		if imageType == artworkImageStill {
			return artworkSlot{artworkTargetEpisode, "episodes", "still_path", "still_source_path", "still_thumbhash", fieldStillLocked, ErrEpisodeNotFound}, nil
		}
	default:
		switch imageType {
		case artworkImagePoster:
			return artworkSlot{artworkCacheTargetItem, artworkItemsTable, artworkPosterPathColumn, artworkPosterSourceColumn, artworkPosterThumbColumn, fieldPosterLocked, ErrItemNotFound}, nil
		case artworkImageBackdrop:
			return artworkSlot{artworkCacheTargetItem, artworkItemsTable, artworkBackdropPathColumn, artworkBackdropSourceColumn, artworkBackdropThumbColumn, fieldBackdropLocked, ErrItemNotFound}, nil
		case artworkImageLogo:
			return artworkSlot{artworkCacheTargetItem, artworkItemsTable, artworkLogoPathColumn, artworkLogoSourceColumn, "", fieldLogoLocked, ErrItemNotFound}, nil
		}
	}
	return artworkSlot{}, fmt.Errorf("%w: %s does not accept %q images", ErrUnsupportedArtworkSelection, targetType, imageType)
}
