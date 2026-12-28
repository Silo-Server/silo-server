package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/pathscope"
)

// LibraryItemRepository provides CRUD operations for the media_item_libraries
// junction table.
type LibraryItemRepository struct {
	pool *pgxpool.Pool
	// removalGrace holds an orphaned item back from deletion while one of its
	// files went missing within this window. See WithRemovalGrace.
	removalGrace      time.Duration
	moveInventory     time.Time
	deletedContentIDs []string
}

// NewLibraryItemRepository creates a new LibraryItemRepository backed by the
// given pool.
func NewLibraryItemRepository(pool *pgxpool.Pool) *LibraryItemRepository {
	return &LibraryItemRepository{pool: pool}
}

// WithRemovalGrace returns a copy of the repository whose membership
// reconciliation keeps an orphaned movie, series, audiobook, or ebook while any
// of its files was marked missing within grace (the scanner's file removal
// grace). Its membership is still removed, so the item is hidden at once, but a
// replacement file that arrives in time (an arr upgrade deletes the old release
// before importing the new one, a monitored book folder rename scans the old
// path first, an ebook comes back at its path) relinks to the same item:
// collections, manual edits, artwork, progress, reader state, and the added
// date survive. A reconciliation after the grace has passed
// deletes the item; until then the trash sweep keeps its file rows (see
// scanner FileRepository.DeleteMissingByFolder). Zero keeps the immediate
// delete.
func (r *LibraryItemRepository) WithRemovalGrace(grace time.Duration) *LibraryItemRepository {
	cp := *r
	cp.removalGrace = max(grace, 0)
	return &cp
}

// WithScanInventory lets a full folder scan retire pending moves that
// predate its inventory. Partial scans cannot determine abandonment.
// Include titles of missing files already deleted from confirmed empty roots.
func (r *LibraryItemRepository) WithScanInventory(at time.Time, deletedContentIDs []string) *LibraryItemRepository {
	cp := *r
	cp.moveInventory = at
	cp.deletedContentIDs = deletedContentIDs
	return &cp
}

// libraryItemColumns is the list of columns returned by all SELECT queries on
// media_item_libraries.
const libraryItemColumns = `content_id, media_folder_id, first_seen_at`

// scanLibraryItems scans multiple rows into a []*models.MediaItemLibrary slice.
func scanLibraryItems(rows pgx.Rows) ([]*models.MediaItemLibrary, error) {
	var items []*models.MediaItemLibrary
	for rows.Next() {
		var lib models.MediaItemLibrary
		err := rows.Scan(
			&lib.ContentID,
			&lib.MediaFolderID,
			&lib.FirstSeenAt,
		)
		if err != nil {
			return nil, fmt.Errorf("scanning media item library row: %w", err)
		}
		items = append(items, &lib)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating media item library rows: %w", err)
	}
	return items, nil
}

// itemLibrariesSQL selects the memberships that item $1 gains from a match in
// library $2: that library, and every library of the item's shared files. When
// two overlapping libraries scan a file before it is matched, only one of them
// matches it, and the other can take the file over meanwhile. Inserts go in
// content ID, then library ID order, so that a match and a scan's repair of the
// same title cannot deadlock.
const itemLibrariesSQL = `
		SELECT $1::text, $2::int
		UNION
		SELECT mf.content_id, lib.id
		FROM media_files mf
		JOIN media_folders lib ON lib.id = mf.media_folder_id OR lib.id = ANY(mf.shared_library_ids)
		WHERE mf.content_id = $1 AND mf.shared_library_ids <> '{}'
		  AND mf.missing_since IS NULL AND mf.extra_id IS NULL`

// Upsert links a matched item to a library and to the ones that share its
// files. Existing links keep their first-seen date.
func (r *LibraryItemRepository) Upsert(ctx context.Context, contentID string, folderID int, firstSeenAt time.Time) error {
	query := `
		INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at)
		SELECT linked.content_id, linked.library_id, $3
		FROM (` + itemLibrariesSQL + `) linked (content_id, library_id)
		ORDER BY linked.content_id, linked.library_id
		ON CONFLICT (content_id, media_folder_id) DO NOTHING`

	_, err := r.pool.Exec(ctx, query, contentID, folderID, firstSeenAt)
	if err != nil {
		return fmt.Errorf("upserting media item library: %w", err)
	}

	return nil
}

// UpsertForMovieFile confirms membership, in every library that shares the
// matched file, only while the file still belongs to this movie. Conversion to
// an extra locks the same row.
func (r *LibraryItemRepository) UpsertForMovieFile(ctx context.Context, contentID string, folderID, fileID int) error {
	_, err := r.pool.Exec(ctx, `
		INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at)
		SELECT mf.content_id, lib.id, now() FROM media_files mf`+JoinFileLibrariesSQL("mf")+`
		WHERE mf.id=$1 AND `+FileInLibrarySQL("mf", "$2::int")+` AND mf.content_id=$3 AND mf.extra_id IS NULL
		ORDER BY mf.content_id, lib.id
		FOR SHARE OF mf
		ON CONFLICT (content_id, media_folder_id) DO NOTHING`, fileID, folderID, contentID)
	return err
}

// GetByItem returns all library junction records for a given content ID.
func (r *LibraryItemRepository) GetByItem(ctx context.Context, contentID string) ([]*models.MediaItemLibrary, error) {
	query := `SELECT ` + libraryItemColumns + `
		FROM media_item_libraries
		WHERE content_id = $1
		ORDER BY media_folder_id ASC`

	rows, err := r.pool.Query(ctx, query, contentID)
	if err != nil {
		return nil, fmt.Errorf("getting library items by content: %w", err)
	}
	defer rows.Close()

	return scanLibraryItems(rows)
}

// GetByFolder returns all library junction records for a given media folder ID.
func (r *LibraryItemRepository) GetByFolder(ctx context.Context, folderID int) ([]*models.MediaItemLibrary, error) {
	query := `SELECT ` + libraryItemColumns + `
		FROM media_item_libraries
		WHERE media_folder_id = $1
		ORDER BY first_seen_at DESC`

	rows, err := r.pool.Query(ctx, query, folderID)
	if err != nil {
		return nil, fmt.Errorf("getting library items by folder: %w", err)
	}
	defer rows.Close()

	return scanLibraryItems(rows)
}

// GetItemsInFolder returns a membership map for the provided content IDs within
// a single library folder.
func (r *LibraryItemRepository) GetItemsInFolder(ctx context.Context, contentIDs []string, folderID int) (map[string]bool, error) {
	result := make(map[string]bool, len(contentIDs))
	if len(contentIDs) == 0 {
		return result, nil
	}

	rows, err := r.pool.Query(ctx,
		`SELECT req.content_id
		FROM unnest($2::text[]) AS req(content_id)
		WHERE EXISTS (
			SELECT 1
			FROM media_item_libraries mil
			WHERE mil.media_folder_id = $1
			  AND mil.content_id = req.content_id
		)
		OR EXISTS (
			SELECT 1
			FROM episode_libraries el
			WHERE el.media_folder_id = $1
			  AND el.episode_id = req.content_id
		)`,
		folderID, contentIDs,
	)
	if err != nil {
		return nil, fmt.Errorf("getting folder membership for items: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var contentID string
		if err := rows.Scan(&contentID); err != nil {
			return nil, fmt.Errorf("scanning folder membership row: %w", err)
		}
		result[contentID] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating folder membership rows: %w", err)
	}

	return result, nil
}

// GetItemsInFolders returns membership for the provided content IDs across
// any of the supplied folders. Used by the user-collection sync service to
// constrain imports to a chosen subset of libraries in one query rather than
// looping GetItemsInFolder per library.
func (r *LibraryItemRepository) GetItemsInFolders(ctx context.Context, contentIDs []string, folderIDs []int) (map[string]bool, error) {
	result := make(map[string]bool, len(contentIDs))
	if len(contentIDs) == 0 || len(folderIDs) == 0 {
		return result, nil
	}

	rows, err := r.pool.Query(ctx,
		`SELECT req.content_id
		FROM unnest($2::text[]) AS req(content_id)
		WHERE EXISTS (
			SELECT 1
			FROM media_item_libraries mil
			WHERE mil.media_folder_id = ANY($1)
			  AND mil.content_id = req.content_id
		)
		OR EXISTS (
			SELECT 1
			FROM episode_libraries el
			WHERE el.media_folder_id = ANY($1)
			  AND el.episode_id = req.content_id
		)`,
		folderIDs, contentIDs,
	)
	if err != nil {
		return nil, fmt.Errorf("getting multi-folder membership for items: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var contentID string
		if err := rows.Scan(&contentID); err != nil {
			return nil, fmt.Errorf("scanning multi-folder membership row: %w", err)
		}
		result[contentID] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating multi-folder membership rows: %w", err)
	}
	return result, nil
}

// FilterAccessibleContentIDs returns the subset of contentIDs that pass the
// viewer's access scope, checking library membership and the content-rating
// ceiling for legacy reads and backups. This check does not
// authorize catalog details for a video retained by another profile.
//   - A media item (movie/series) is accessible when its media_items row
//     satisfies the rating ceiling and — when the viewer is library-restricted
//     — it has a media_item_libraries membership in a permitted folder (within
//     allowedFolderIDs when that slice is non-nil, and not in disabledFolderIDs).
//   - An episode is gated on its PARENT SERIES, mirroring how the detail/watch
//     path resolves an episode id to episode.SeriesID and calls
//     EnsureAccessible(series_id) (catalog.DetailService.GetItemDetail): series
//     media_item_libraries membership + series content_rating. It deliberately
//     does NOT key off episode_libraries — that membership can diverge from the
//     series for multi-folder shows, which would re-introduce the dead-tile /
//     leak this filter exists to prevent.
//   - When the viewer has no library restriction, membership is not required
//     for these operations. A rating-only viewer is gated on rating alone.
//
// A non-nil but empty allowedFolderIDs, or a content-rating ceiling that
// permits no ratings, means nothing is accessible. limits carries the viewer's
// maturity limits (access.Scope.MaturityLimits); every one of them applies. ExcludedMediaTypes is intentionally
// omitted: the viewer access.Scope does not carry it and the native request
// path never sets it (only the jellycompat layer populates it), so it is a
// no-op here.
//
// The emitted SQL is built by buildFilterAccessibleContentIDsSQL so its shape
// (placeholder numbering, the parent-series join for episodes, the optional
// rating predicate) is unit-testable without a database.
func (r *LibraryItemRepository) FilterAccessibleContentIDs(ctx context.Context, contentIDs []string, allowedFolderIDs, disabledFolderIDs []int, limits access.MaturityLimits) (map[string]bool, error) {
	return filterAccessibleContentIDs(ctx, r.pool, contentIDs, AccessFilter{
		AllowedLibraryIDs: allowedFolderIDs, DisabledLibraryIDs: disabledFolderIDs, MaturityLimits: limits,
	}, libraryAndMaturityConditions)
}

// FilterAccessibleContentIDsInTransaction uses the same catalog visibility query
// as ordinary reads, in the caller's consistent snapshot.
func FilterAccessibleContentIDsInTransaction(ctx context.Context, tx pgx.Tx, contentIDs []string, allowedFolderIDs, disabledFolderIDs []int, limits access.MaturityLimits) (map[string]bool, error) {
	return filterAccessibleContentIDs(ctx, tx, contentIDs, AccessFilter{
		AllowedLibraryIDs: allowedFolderIDs, DisabledLibraryIDs: disabledFolderIDs, MaturityLimits: limits,
	}, libraryAndMaturityConditions)
}

func libraryAndMaturityConditions(filter AccessFilter, args *[]any, argIdx *int) []string {
	var conditions []string
	appendLibraryAccessConditions("mi.content_id", filter, &conditions, args, argIdx)
	ApplyMaturityLimits("mi", filter, &conditions, args, argIdx)
	return conditions
}

func contentAccessFilter(scope access.Scope) AccessFilter {
	return AccessFilter{
		UserID: scope.UserID, ProfileID: scope.ProfileID,
		AllowedLibraryIDs: scope.AllowedLibraryIDs, DisabledLibraryIDs: scope.DisabledLibraryIDs,
		MaturityLimits: scope.MaturityLimits,
	}
}

// FilterProgressWriteIDs uses the same profile-bound rule as item details.
// A different profile's playback cannot authorize a new progress write.
func (r *LibraryItemRepository) FilterProgressWriteIDs(ctx context.Context, ids []string, scope access.Scope) (map[string]bool, error) {
	return FilterDetailContentIDs(ctx, r.pool, ids, scope)
}

// FilterDetailContentIDs applies the viewer's item detail access in one
// batch, using the caller's transaction for a consistent profile export.
func FilterDetailContentIDs(ctx context.Context, db RowQuerier, ids []string, scope access.Scope) (map[string]bool, error) {
	return filterAccessibleContentIDs(ctx, db, ids, contentAccessFilter(scope), itemAccessConditions)
}

// FilterListedContentIDs excludes unlisted titles from progress pages.
func (r *LibraryItemRepository) FilterListedContentIDs(ctx context.Context, ids []string, scope access.Scope) (map[string]bool, error) {
	return FilterListedContentIDs(ctx, r.pool, ids, scope)
}

// FilterListedContentIDs applies the progress listing rule on a pool or
// inside a bootstrap snapshot.
func FilterListedContentIDs(ctx context.Context, db RowQuerier, ids []string, scope access.Scope) (map[string]bool, error) {
	return filterAccessibleContentIDs(ctx, db, ids, contentAccessFilter(scope), listedItemAccessConditions)
}

func filterAccessibleContentIDs(ctx context.Context, db RowQuerier, contentIDs []string, filter AccessFilter, conditions itemConditions) (map[string]bool, error) {
	result := make(map[string]bool, len(contentIDs))
	if len(contentIDs) == 0 {
		return result, nil
	}
	if filter.AllowedLibraryIDs != nil && len(filter.AllowedLibraryIDs) == 0 {
		// Library-restricted to nothing → nothing is accessible.
		return result, nil
	}

	limits := filter.MaturityLimits
	// access.HasCeiling, not a trimmed emptiness test, so this agrees with
	// ApplyMaturityLimits: a stored " " is a set ceiling that resolves to
	// nothing, and it must block here too. These callers are the progress list
	// and sync paths, so treating it as absent would let a viewer read and
	// write progress for titles the catalog hides from them.
	if access.HasCeiling(limits.MaxContentRating) && len(limits.AllowedTitleIDs) == 0 {
		if _, ok := access.AgeForCeiling(limits.MaxContentRating); !ok {
			// Ceiling names no usable age → nothing is accessible. With
			// allowed titles the query still runs: they pass any ceiling.
			return result, nil
		}
	}

	query, args := buildFilterAccessibleContentIDsSQL(contentIDs, filter, conditions)

	rows, err := db.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("filtering accessible content ids: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var contentID string
		if err := rows.Scan(&contentID); err != nil {
			return nil, fmt.Errorf("scanning accessible content id row: %w", err)
		}
		result[contentID] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating accessible content id rows: %w", err)
	}
	return result, nil
}

// Both branches apply one set of predicates and bound parameters to mi:
// the requested item itself or, for an episode, its parent series.
func buildFilterAccessibleContentIDsSQL(contentIDs []string, filter AccessFilter, conditions itemConditions) (string, []any) {
	args := []any{contentIDs}
	argIdx := 2
	predicates := conditions(filter, &args, &argIdx)
	itemConds := append([]string{"mi.content_id = req.content_id"}, predicates...)
	episodeConds := append([]string{"e.content_id = req.content_id"}, predicates...)

	query := fmt.Sprintf(`
		SELECT req.content_id
		FROM unnest($1::text[]) AS req(content_id)
		WHERE EXISTS (
			SELECT 1
			FROM media_items mi
			WHERE %s
		)
		OR EXISTS (
			SELECT 1
			FROM episodes e JOIN media_items mi ON mi.content_id = e.series_id
			WHERE %s
		)`,
		strings.Join(itemConds, " AND "), strings.Join(episodeConds, " AND "),
	)
	return query, args
}

func (r *LibraryItemRepository) GetFolderIDsForItem(ctx context.Context, contentID string) ([]int, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT media_folder_id
		FROM media_item_libraries
		WHERE content_id = $1
		ORDER BY media_folder_id ASC
	`, contentID)
	if err != nil {
		return nil, fmt.Errorf("getting folder IDs for item: %w", err)
	}
	defer rows.Close()

	var ids []int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scanning folder ID for item: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating folder IDs for item: %w", err)
	}
	return ids, nil
}

func (r *LibraryItemRepository) GetDistinctMetadataLanguagesForItem(ctx context.Context, contentID string) ([]string, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT DISTINCT COALESCE(NULLIF(mf.metadata_language, ''), 'en') AS language
		FROM media_item_libraries mil
		JOIN media_folders mf ON mf.id = mil.media_folder_id
		WHERE mil.content_id = $1
		ORDER BY language ASC
	`, contentID)
	if err != nil {
		return nil, fmt.Errorf("getting metadata languages for item: %w", err)
	}
	defer rows.Close()

	var languages []string
	for rows.Next() {
		var language string
		if err := rows.Scan(&language); err != nil {
			return nil, fmt.Errorf("scanning metadata language for item: %w", err)
		}
		languages = append(languages, language)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating metadata languages for item: %w", err)
	}
	return slices.Compact(languages), nil
}

// Delete removes a junction record linking a media item to a media folder.
func (r *LibraryItemRepository) Delete(ctx context.Context, contentID string, folderID int) error {
	_, err := r.pool.Exec(ctx,
		"DELETE FROM media_item_libraries WHERE content_id = $1 AND media_folder_id = $2",
		contentID, folderID,
	)
	if err != nil {
		return fmt.Errorf("deleting media item library: %w", err)
	}

	return nil
}

// ReconcileFolderMembership removes library memberships for content that no
// longer has any non-missing files in the given folder. It also deletes orphaned
// media items once they no longer belong to any library. Returns removed
// membership count, deleted item count, orphaned S3 image dirs, and any error.
//
// protectedPathPrefixes lists library roots that are currently unreachable
// (dead drive, lost mount). Membership removal proceeds regardless — browse
// and home queries hide items via media_item_libraries, so removal is what
// keeps a title with no playable files out of the catalog — but items whose
// files in this folder sit under a protected prefix are exempt from the
// orphan delete. Deleting them is not losslessly recoverable (user
// collections cascade via library_collection_items, manual metadata edits and
// cached artwork are lost), whereas a hidden membership-less item restores
// automatically: when the root returns, the scanner clears missing_since on
// its surviving media_files rows and syncPresentLibraryState re-inserts the
// membership from those rows.
func (r *LibraryItemRepository) ReconcileFolderMembership(ctx context.Context, folderID int, protectedPathPrefixes []string) (int, int, []string, error) {
	return r.reconcileMemberships(ctx, folderID, nil, protectedPathPrefixes, reconcileMissingFiles)
}

// ReconcileItemMemberships removes stale memberships and orphaned items only
// for the supplied content IDs. File presence is checked across the whole
// folder, so a version outside the scanned subtree preserves its membership.
// An empty list removes nothing.
func (r *LibraryItemRepository) ReconcileItemMemberships(ctx context.Context, folderID int, contentIDs, protectedPathPrefixes []string) (int, int, []string, error) {
	if len(contentIDs) == 0 {
		return 0, 0, nil, nil
	}
	return r.reconcileMemberships(ctx, folderID, contentIDs, protectedPathPrefixes, reconcileMissingFiles)
}

// ReconcileRelinkedItems cleans up after code outside the scanner relinks
// files away from the listed items. It removes their memberships in the folder,
// and in the libraries that overlap it, when no present file there still links
// to them, and deletes those left with no membership and no file rows at all.
// An item that still has file rows is kept: those files may sit under an
// unreachable root, which only a scan can tell, and the scan's orphan check
// covers them. An empty list removes nothing.
func (r *LibraryItemRepository) ReconcileRelinkedItems(ctx context.Context, folderID int, contentIDs []string) (int, int, []string, error) {
	return r.reconcileRelinkedItems(ctx, folderID, contentIDs, reconcileRelinks)
}

// ReconcileFilelessBookRelinks runs the relink cleanup after a book publish.
// A scoped scan cannot remove the membership of an item with remaining rows:
// those files have their own cleanup scope, including when they are missing.
func (r *LibraryItemRepository) ReconcileFilelessBookRelinks(ctx context.Context, folderID int, contentIDs []string) (int, int, []string, error) {
	return r.reconcileRelinkedItems(ctx, folderID, contentIDs, reconcileFilelessRelinks)
}

func (r *LibraryItemRepository) reconcileRelinkedItems(ctx context.Context, folderID int, contentIDs []string, mode membershipReconcileMode) (int, int, []string, error) {
	if len(contentIDs) == 0 {
		return 0, 0, nil, nil
	}
	return r.reconcileMemberships(ctx, folderID, contentIDs, nil, mode)
}

type membershipReconcileMode int

const (
	reconcileMissingFiles membershipReconcileMode = iota
	reconcileRelinks
	reconcileFilelessRelinks
)

const anyMediaFilePredicate = "TRUE"

// Concurrent catalog writers touch the same membership and item rows, so
// Postgres can pick this transaction as a deadlock victim. It rolls the whole
// transaction back, and a rerun recomputes from the current rows, so a
// deadlock is retried rather than failing the scan.
func (r *LibraryItemRepository) reconcileMemberships(ctx context.Context, folderID int, contentIDs, protectedPathPrefixes []string, mode membershipReconcileMode) (int, int, []string, error) {
	var (
		removed, deleted int
		imageDirs        []string
	)
	err := retryOnDeadlock(ctx, func() error {
		var err error
		removed, deleted, imageDirs, err = r.reconcileMembershipsOnce(ctx, folderID, contentIDs, protectedPathPrefixes, mode)
		return err
	})
	if err != nil {
		return 0, 0, nil, err
	}
	return removed, deleted, imageDirs, nil
}

func (r *LibraryItemRepository) reconcileMembershipsOnce(ctx context.Context, folderID int, contentIDs, protectedPathPrefixes []string, mode membershipReconcileMode) (int, int, []string, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, 0, nil, fmt.Errorf("beginning membership reconciliation transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	removed, deleted, imageDirs, err := r.reconcileMembershipsTx(ctx, tx, folderID, contentIDs, protectedPathPrefixes, nil, mode)
	if err != nil {
		return 0, 0, nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, 0, nil, fmt.Errorf("committing membership reconciliation transaction: %w", err)
	}
	return removed, deleted, imageDirs, nil
}

// ReconcileConvertedFileTx repairs a primary file's former memberships in the
// transaction that cleared its links. Like ReconcileRelinkedItems, it leaves
// items with missing files for a scan that knows which roots are reachable.
func (r *LibraryItemRepository) ReconcileConvertedFileTx(ctx context.Context, tx pgx.Tx, folderID int, contentID, episodeID string) ([]string, error) {
	if episodeID != "" {
		_, seriesIDs, err := deleteStaleEpisodeMemberships(ctx, tx, folderID, []string{episodeID})
		if err != nil {
			return nil, err
		}
		if err := RecomputeSeriesEpisodeMembershipDenorms(ctx, tx, seriesIDs); err != nil {
			return nil, err
		}
	}
	if contentID == "" {
		return nil, nil
	}
	_, _, dirs, err := r.reconcileMembershipsTx(ctx, tx, folderID, []string{contentID}, nil, nil, reconcileRelinks)
	return dirs, err
}

func (r *LibraryItemRepository) reconcileMembershipsTx(ctx context.Context, tx pgx.Tx, folderID int, contentIDs, protectedPathPrefixes []string, scope *BookCleanupScope, mode membershipReconcileMode) (int, int, []string, error) {
	removedContentIDs, err := deleteStaleFolderMemberships(ctx, tx, folderID, contentIDs, scope, mode)
	if err != nil {
		return 0, 0, nil, err
	}

	deletedItems := 0
	var orphanedImageDirs []string
	// Find both newly orphaned items and items preserved by an earlier
	// protected-root pass. The latter no longer have a membership to return from
	// the DELETE above, but their surviving media_files row still ties them to
	// this folder so they can be reconsidered after the root recovers.
	// Relink cleanup considers every listed item: one an earlier relink kept
	// because it still had files has no membership left to remove here, yet
	// may just have lost its last file.
	onlyFileless := mode != reconcileMissingFiles
	orphanCandidates := removedContentIDs
	// Confirmed empty roots directly delete files. A previously held title
	// can then have neither a membership nor a file to find it by.
	if contentIDs == nil && len(r.deletedContentIDs) > 0 {
		orphanCandidates = appendUniqueStrings(orphanCandidates, r.deletedContentIDs...)
	}
	if onlyFileless {
		orphanCandidates = contentIDs
	}
	orphanIDs, err := collectOrphanIDs(ctx, tx, orphanCandidates)
	if err != nil {
		return 0, 0, nil, err
	}
	if onlyFileless {
		orphanIDs, err = excludeOrphansWithFiles(ctx, tx, orphanIDs)
		if err != nil {
			return 0, 0, nil, err
		}
	} else {
		previouslyProtected, err := collectFolderFileOrphanIDs(ctx, tx, folderID, contentIDs, scope)
		if err != nil {
			return 0, 0, nil, err
		}
		orphanIDs = appendUniqueStrings(orphanIDs, previouslyProtected...)
	}
	if len(orphanIDs) > 0 {

		// Exempt orphans whose files sit under an unreachable root: the files
		// still exist, the root is just offline. See the doc comment above.
		if len(orphanIDs) > 0 && len(protectedPathPrefixes) > 0 {
			orphanIDs, err = excludeOrphansUnderProtectedPrefixes(ctx, tx, orphanIDs, folderID, protectedPathPrefixes)
			if err != nil {
				return 0, 0, nil, err
			}
		}

		if len(orphanIDs) > 0 && r.removalGrace > 0 && !onlyFileless {
			orphanIDs, err = excludeOrphansWithRecentlyMissingFiles(ctx, tx, orphanIDs, time.Now().UTC().Add(-r.removalGrace))
			if err != nil {
				return 0, 0, nil, err
			}
		}

		if len(orphanIDs) > 0 {
			var deletedContentIDs []string
			var inventoryAt *time.Time
			if contentIDs == nil && len(protectedPathPrefixes) == 0 && !r.moveInventory.IsZero() {
				inventoryAt = &r.moveInventory
			}
			deletedContentIDs, orphanedImageDirs, err = deleteOrphanedItemsAndImageDirs(ctx, tx, orphanIDs, folderID, inventoryAt, scope, mode)
			if err != nil {
				return 0, 0, nil, err
			}
			deletedItems = len(deletedContentIDs)
			if err := EnqueueSearchIndexDeletes(ctx, tx, deletedContentIDs); err != nil {
				return 0, 0, nil, fmt.Errorf("enqueueing catalog search orphan deletes: %w", err)
			}
		}
	}

	return len(removedContentIDs), deletedItems, orphanedImageDirs, nil
}

// overlappingLibrariesSQL selects library $1 and the libraries with a root above,
// below or equal to one of its roots.
const overlappingLibrariesSQL = `
			SELECT $1::int
			UNION
			SELECT other.media_folder_id
			FROM media_folder_paths own
			JOIN media_folder_paths other ON other.path NOT IN ('', '.')
			 AND (starts_with(rtrim(other.path, '/') || '/', rtrim(own.path, '/') || '/')
			   OR starts_with(rtrim(own.path, '/') || '/', rtrim(other.path, '/') || '/'))
			WHERE own.media_folder_id = $1 AND own.path NOT IN ('', '.')`

func deleteStaleFolderMemberships(ctx context.Context, tx pgx.Tx, folderID int, contentIDs []string, scope *BookCleanupScope, mode membershipReconcileMode) ([]string, error) {
	args := []any{folderID}
	folders := "= $1"
	if mode != reconcileMissingFiles {
		// A match lists its title in every library that shares the files, so
		// undoing it has to cover those libraries too.
		folders = "IN (" + overlappingLibrariesSQL + ")"
	}
	itemPredicate := ""
	if contentIDs != nil {
		args = append(args, contentIDs)
		itemPredicate = " AND mil.content_id = ANY($2::text[])"
	}
	keepFile := playableFileExists
	sameFolder := " AND " + FileInLibrarySQL("mf", "mil.media_folder_id")
	if mode == reconcileFilelessRelinks {
		sameFolder = ""
		keepFile = anyMediaFilePredicate
	}
	if scope != nil {
		if !scope.Full {
			eligible, eligibleArgs := scope.EligibleFilesSQL(len(args) + 1)
			args = append(args, eligibleArgs...)
			// An item with no file row in any library has nothing outside the
			// scope to protect. An interrupted relink leaves one behind.
			itemPredicate += `
			  AND (EXISTS (
				SELECT 1
				FROM media_files mf
				WHERE mf.media_folder_id = mil.media_folder_id
				  AND mf.content_id = mil.content_id
				  AND mf.missing_since IS NOT NULL` + eligible + `
			  ) OR NOT EXISTS (
				SELECT 1 FROM media_files mf WHERE mf.content_id = mil.content_id
			  ))`
		}
		if keep, keepArgs := scope.keepFilesSQL(len(args) + 1); keep != "" {
			keepFile += " OR " + keep
			args = append(args, keepArgs...)
		}
	}

	// Manga series items (type='manga') are virtual parents with no media_file of
	// their own — their membership is keyed to having chapters, not files. Exclude
	// them here so file-presence reconciliation never sweeps a live series; orphan
	// series (no remaining chapters) are cleaned up separately by the manga scan.
	rows, err := tx.Query(ctx, `
		DELETE FROM media_item_libraries mil
		WHERE mil.media_folder_id `+folders+itemPredicate+`
		  AND NOT EXISTS (
			SELECT 1
			FROM media_files mf
			WHERE mf.content_id = mil.content_id`+sameFolder+`
			  AND (`+keepFile+`)
		  )
		  AND NOT EXISTS (
			SELECT 1
			FROM media_items mi
			WHERE mi.content_id = mil.content_id
			  AND mi.type = 'manga'
		  )
		RETURNING mil.content_id
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("deleting stale folder memberships: %w", err)
	}
	removed, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("reading removed folder memberships: %w", err)
	}
	// An item can leave several overlapping libraries at once.
	slices.Sort(removed)
	return slices.Compact(removed), nil
}

// deleteOrphanedItemsAndImageDirs deletes the orphanIDs that still have no
// library membership, present file or applicable playback hold. It returns the IDs it deleted,
// plus the artwork directories that no surviving row references any more.
//
// A present file spares the item because scanners publish a new item in
// separate statements: item, then file row, then membership. Between the last
// two, a concurrent scan of the folder sees an item with a present file and
// no membership; deleting it would fail the publishing scan and leave its file
// row pointing at nothing. If that scan stopped instead, the next scan of the
// file restores the membership. Items that are really gone (held, or under a
// root that was unreachable) have only missing file rows.
//
// The directories are filtered after the DELETE, against the IDs it actually
// removed. orphanIDs was read earlier in the transaction, and a concurrent scan
// can link one of those items to a library before the DELETE runs; the guarded
// DELETE then keeps it. Filtering before the DELETE would have treated that
// item as gone and reported its directories as unreferenced, so the caller
// would delete artwork a surviving item still uses. The raw paths are read
// first because the deleted rows are gone afterwards.
func deleteOrphanedItemsAndImageDirs(ctx context.Context, tx pgx.Tx, orphanIDs []string, folderID int, inventoryAt *time.Time, scope *BookCleanupScope, mode membershipReconcileMode) ([]string, []string, error) {
	rawImageDirs, err := collectRawImageDirs(ctx, tx, orphanIDs)
	if err != nil {
		return nil, nil, err
	}
	args := []any{orphanIDs, folderID, inventoryAt}
	keepFile := playableFileExists
	playbackGuard := ""
	switch mode {
	case reconcileMissingFiles:
		playbackGuard = " AND NOT " + HasVideoPlaybackSQL
	case reconcileFilelessRelinks:
		keepFile = anyMediaFilePredicate
	}
	if scope != nil {
		// A scoped scan can judge older missing parts in its library, but
		// it cannot determine whether another library's files are gone.
		if !scope.Full {
			keepFile += " OR mf.media_folder_id <> $2"
		}
		if keep, keepArgs := scope.keepFilesSQL(len(args) + 1); keep != "" {
			keepFile += " OR (mf.media_folder_id = $2 AND (" + keep + "))"
			args = append(args, keepArgs...)
		}
	}

	// Lock the linked rows before testing for a hold. A renewal can be
	// uncommitted when this statement starts. Filtering the old row before
	// the lock would let the purge skip the wait and erase the held item.
	// Only the same complete inventory that can sweep a move source may
	// also discard its item.
	rows, err := tx.Query(ctx, `
		WITH linked_files AS MATERIALIZED (
			SELECT mf.content_id, `+keepFile+` OR (
				mf.identity_json ? 'pending_move'
				AND (mf.media_folder_id <> $2 OR $3::timestamptz IS NULL OR mf.updated_at >= $3)
			) AS keep_item
			FROM media_files mf
			WHERE mf.content_id = ANY($1)
			ORDER BY mf.id
			FOR SHARE
		)
		DELETE FROM media_items mi
		WHERE mi.content_id = ANY($1)
		  AND NOT EXISTS (
			SELECT 1
			FROM media_item_libraries mil
			WHERE mil.content_id = mi.content_id
		  )
		  AND NOT EXISTS (
			SELECT 1
			FROM linked_files mf
			WHERE mf.content_id = mi.content_id AND mf.keep_item
		  )`+playbackGuard+`
		RETURNING mi.content_id
	`, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("deleting orphaned media items after folder reconciliation: %w", err)
	}
	deletedContentIDs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, nil, fmt.Errorf("collecting deleted orphaned media item IDs: %w", err)
	}
	if len(deletedContentIDs) == 0 || len(rawImageDirs) == 0 {
		return deletedContentIDs, nil, nil
	}
	imageDirs, err := filterUnreferencedImageDirs(ctx, tx, rawImageDirs, deletedContentIDs)
	if err != nil {
		return nil, nil, err
	}
	return deletedContentIDs, imageDirs, nil
}

func collectFolderFileOrphanIDs(ctx context.Context, tx pgx.Tx, folderID int, contentIDs []string, scope *BookCleanupScope) ([]string, error) {
	args := []any{folderID}
	itemPredicate := ""
	if contentIDs != nil {
		args = append(args, contentIDs)
		itemPredicate = " AND mf.content_id = ANY($2::text[])"
	}
	if scope != nil && !scope.Full {
		eligible, eligibleArgs := scope.EligibleFilesSQL(len(args) + 1)
		itemPredicate += " AND mf.missing_since IS NOT NULL" + eligible
		args = append(args, eligibleArgs...)
	}

	rows, err := tx.Query(ctx, `
		SELECT DISTINCT mf.content_id
		FROM media_files mf
		WHERE mf.media_folder_id = $1`+itemPredicate+`
		  AND mf.content_id IS NOT NULL
		  AND mf.content_id <> ''
		  AND NOT EXISTS (
			SELECT 1 FROM media_item_libraries mil WHERE mil.content_id = mf.content_id
		  )
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("finding previously protected folder orphans: %w", err)
	}
	defer rows.Close()
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("collecting previously protected folder orphans: %w", err)
	}
	return ids, nil
}

// excludeOrphansWithRecentlyMissingFiles returns the orphanIDs to delete now:
// all but movies, series, audiobooks, and ebooks with a file marked missing at
// or after cutoff. A held item keeps its file rows, so
// collectFolderFileOrphanIDs finds it again on a later pass, and its reader
// state (ebook_reader_progress, ebook_reader_config, ebook_reader_annotations
// cascade from the item) survives until then. Book listings, the ebook series
// and author rows included, require a library membership, so a held book
// stays out of them. Manga chapters (type 'ebook' rows linked in
// manga_chapters) are never held: a series' chapter list reads manga_chapters
// without a membership check, and only an item delete clears that row. A
// chapter the manga scanner published only in part (item, file and membership
// written, the manga_chapters link not yet) is told apart by its file's
// library type, so it takes the same immediate delete.
func excludeOrphansWithRecentlyMissingFiles(ctx context.Context, tx pgx.Tx, orphanIDs []string, cutoff time.Time) ([]string, error) {
	rows, err := tx.Query(ctx, `
		SELECT cid FROM unnest($1::text[]) AS cid
		WHERE NOT EXISTS (
			SELECT 1
			FROM media_items mi
			JOIN media_files mf ON mf.content_id = mi.content_id
			WHERE mi.content_id = cid
			  AND (
				mi.type IN ('movie', 'series', 'audiobook')
				OR (
					mi.type = 'ebook'
					AND `+MangaChapterExclusionWhere("mi")+`
					AND NOT EXISTS (
						SELECT 1 FROM media_folders lib
						WHERE lib.id = mf.media_folder_id AND lower(btrim(lib.type)) = 'manga'
					)
				)
			  )
			  AND mf.missing_since >= $2
		)
	`, orphanIDs, cutoff)
	if err != nil {
		return nil, fmt.Errorf("filtering orphans with recently missing files: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("collecting orphans without recently missing files: %w", err)
	}
	return ids, nil
}

// excludeOrphansWithFiles returns the orphanIDs no media_files row links to.
func excludeOrphansWithFiles(ctx context.Context, tx pgx.Tx, orphanIDs []string) ([]string, error) {
	if len(orphanIDs) == 0 {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `
		SELECT cid FROM unnest($1::text[]) AS cid
		WHERE NOT EXISTS (SELECT 1 FROM media_files mf WHERE mf.content_id = cid)
	`, orphanIDs)
	if err != nil {
		return nil, fmt.Errorf("filtering orphans that still have files: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("collecting fileless orphans: %w", err)
	}
	return ids, nil
}

func appendUniqueStrings(values []string, additions ...string) []string {
	seen := make(map[string]struct{}, len(values)+len(additions))
	for _, value := range values {
		seen[value] = struct{}{}
	}
	for _, value := range additions {
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		values = append(values, value)
	}
	return values
}

// excludeOrphansUnderProtectedPrefixes returns the subset of orphanIDs that
// have no media_files row in the folder at or under any protected prefix.
// Matching uses the exact-path + escaped prefix-LIKE shape shared with the
// scanner's root matching, so a sibling root that merely shares a string
// prefix (/mnt/movies2 vs /mnt/movies) is never protected by accident.
//
// Known limitation: the check is scoped to the reconciled folder's own files
// (mf.media_folder_id = folderID). An item shared across two libraries whose
// only surviving files sit under ANOTHER folder's currently-unreachable root
// is not exempted here — if its membership in this folder is genuinely
// removed while the other folder's root is offline, the item is purged even
// though its files under the dead root would have resurrected. Closing this
// would require probing every enabled folder's roots (or persisting per-
// folder unreachable state) on each reconcile; accepted for now given how
// narrow the window is.
func excludeOrphansUnderProtectedPrefixes(ctx context.Context, tx pgx.Tx, orphanIDs []string, folderID int, prefixes []string) ([]string, error) {
	conds, condArgs := pathscope.CoverageClauses("mf.file_path", prefixes, 3)
	args := append([]any{orphanIDs, folderID}, condArgs...)

	rows, err := tx.Query(ctx, fmt.Sprintf(`
		SELECT cid FROM unnest($1::text[]) AS cid
		WHERE NOT EXISTS (
			SELECT 1
			FROM media_files mf
			WHERE mf.media_folder_id = $2
			  AND mf.content_id = cid
			  AND (%s)
		)
	`, strings.Join(conds, " OR ")), args...)
	if err != nil {
		return nil, fmt.Errorf("filtering orphans under protected prefixes: %w", err)
	}
	defer rows.Close()

	ids := make([]string, 0, len(orphanIDs))
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scanning unprotected orphan id: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
