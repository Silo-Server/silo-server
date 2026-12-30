package catalog

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const libraryCollectionTypeManual = "manual"

var (
	ErrLibraryCollectionNotManual        = errors.New("library collection is not manual")
	ErrLibraryCollectionItemNotFound     = errors.New("item not found in collection libraries")
	ErrLibraryCollectionRevisionMismatch = errors.New("library collection revision mismatch")
	ErrLibraryCollectionInUse            = errors.New("library collection is used by a page section")
)

// A collection witness covers its definition and items. A library witness covers
// all collection memberships, groups, and the synthetic ungrouped position in
// that library. Group editors use their owning library's witness.
type libraryCollectionMutation struct {
	pool              *pgxpool.Pool
	collectionID      string
	libraryID         int
	groupID           string
	committedRevision *int64 // optional result of a guarded collection edit
}

type libraryRevisionReader interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func (m libraryCollectionMutation) revision(ctx context.Context, q libraryRevisionReader) (int64, error) {
	var revision int64
	if m.collectionID != "" {
		err := q.QueryRow(ctx, `SELECT v.revision FROM library_collections c JOIN library_collection_revisions v ON v.collection_id=c.id WHERE c.id=$1`, m.collectionID).Scan(&revision)
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, ErrLibraryCollectionNotFound
		}
		return revision, err
	}
	libraryID := m.libraryID
	if m.groupID != "" {
		err := q.QueryRow(ctx, `SELECT library_id FROM library_collection_groups WHERE id=$1`, m.groupID).Scan(&libraryID)
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, ErrLibraryCollectionGroupNotFound
		}
		if err != nil {
			return 0, err
		}
	}
	err := q.QueryRow(ctx, `SELECT COALESCE(v.revision,1) FROM media_folders f LEFT JOIN library_collection_order_revisions v ON v.library_id=f.id WHERE f.id=$1`, libraryID).Scan(&revision)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrLibraryCollectionNotFound
	}
	return revision, err
}

func (r *LibraryCollectionRepository) CollectionOrderRevision(ctx context.Context, libraryID int) (int64, error) {
	return (libraryCollectionMutation{pool: r.pool, libraryID: libraryID}).revision(ctx, r.pool)
}
func (r *LibraryCollectionGroupRepository) CollectionOrderRevision(ctx context.Context, libraryID int) (int64, error) {
	return (libraryCollectionMutation{pool: r.pool, libraryID: libraryID}).revision(ctx, r.pool)
}

// run retries whole database-only transactions, preserving the original expected
// revision. A 40001 becomes a precondition mismatch only after a committed read
// proves that witness changed. Wildcards and unrelated SSI conflicts retry at
// most twice. Deadlocks and other database errors retain their original identity.
func (m libraryCollectionMutation) run(ctx context.Context, expected *int64, mutate func(pgx.Tx) error) error {
	for attempt := range 3 {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := m.attempt(ctx, expected, mutate)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		pgErr, ok := errors.AsType[*pgconn.PgError](err)
		if expected == nil || !ok || pgErr.Code != "40001" {
			return err
		}
		if *expected != -1 {
			current, readErr := m.revision(ctx, m.pool)
			if readErr != nil {
				return readErr
			}
			if current != *expected {
				return fmt.Errorf("%w: %w", ErrLibraryCollectionRevisionMismatch, err)
			}
		}
		if attempt == 2 {
			return err
		}
	}
	panic("unreachable library collection mutation retry")
}

func (m libraryCollectionMutation) attempt(ctx context.Context, expected *int64, mutate func(pgx.Tx) error) error {
	options := pgx.TxOptions{}
	if expected != nil {
		options.IsoLevel = pgx.Serializable
	}
	tx, err := m.pool.BeginTx(ctx, options)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if expected != nil {
		current, err := m.revision(ctx, tx)
		if err != nil {
			return err
		}
		if *expected != -1 && current != *expected {
			return ErrLibraryCollectionRevisionMismatch
		}
	}
	// Resolve the group scope before a successful delete removes the group row.
	libraryID := m.libraryID
	if expected != nil && m.groupID != "" {
		if err := tx.QueryRow(ctx, `SELECT library_id FROM library_collection_groups WHERE id=$1`, m.groupID).Scan(&libraryID); err != nil {
			return err
		}
	}
	if err := mutate(tx); err != nil {
		return err
	}
	if expected != nil {
		// Consume no-ops only after target writes: never reserve a counter before
		// acquiring rows that legacy writers acquire before their revision triggers.
		if m.collectionID != "" {
			const advance = `UPDATE library_collection_revisions SET revision=revision+1 WHERE collection_id=$1`
			if m.committedRevision != nil {
				err = tx.QueryRow(ctx, advance+" RETURNING revision", m.collectionID).Scan(m.committedRevision)
			} else {
				_, err = tx.Exec(ctx, advance, m.collectionID)
			}
		} else {
			_, err = tx.Exec(ctx, `INSERT INTO library_collection_order_revisions(library_id,revision) VALUES($1,2) ON CONFLICT(library_id) DO UPDATE SET revision=library_collection_order_revisions.revision+1`, libraryID)
		}
		if err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// DeleteIfRevision checks references under the same parent lock used by section
// writers, then deletes and consumes the caller's witness in one transaction.
func (r *LibraryCollectionRepository) DeleteIfRevision(ctx context.Context, id string, expected int64) error {
	return r.deleteCollection(ctx, id, &expected)
}

func (r *LibraryCollectionRepository) deleteCollection(ctx context.Context, id string, expected *int64) error {
	return (libraryCollectionMutation{pool: r.pool, collectionID: id}).run(ctx, expected, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT id FROM library_collections WHERE id=$1 FOR UPDATE`, id).Scan(new(string)); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrLibraryCollectionNotFound
			}
			return err
		}
		var inUse bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM page_sections WHERE `+SectionConfigReferencesCollection("config", "$1")+`)`, id).Scan(&inUse); err != nil {
			return err
		}
		if inUse {
			return ErrLibraryCollectionInUse
		}
		_, err := tx.Exec(ctx, `DELETE FROM library_collections WHERE id=$1`, id)
		return err
	})
}

// SectionLeftover is a collection the server made for a section that has been
// deleted since.
type SectionLeftover struct {
	ID, Title string
	NotedAt   time.Time
}

// leftoverUnused holds for a library_collections row lc that only its deleted
// section used: no server row, limited profile or card overlay names it.
var leftoverUnused = `lc.management_mode = 'section'
	AND NOT EXISTS (SELECT 1 FROM page_sections ps WHERE ` + SectionConfigReferencesCollection("ps.config", "lc.id") + `)
	AND NOT EXISTS (SELECT 1 FROM profile_server_collection_allowances a WHERE a.collection_id = lc.id)
	AND NOT EXISTS (SELECT 1 FROM custom_overlays o WHERE o.collection_id = lc.id)`

// ListSectionLeftovers returns the leftovers noted at least age ago that
// nothing in this database uses, out of ids or, when nil, of all. The rows
// profiles saved are for the caller to check.
func (r *LibraryCollectionRepository) ListSectionLeftovers(ctx context.Context, ids []string, age time.Duration) ([]SectionLeftover, error) {
	rows, err := r.pool.Query(ctx, `SELECT lc.id, lc.title, l.noted_at
		FROM section_collection_leftovers l JOIN library_collections lc ON lc.id = l.collection_id
		WHERE l.noted_at <= now() - make_interval(secs => $1) AND ($2::text[] IS NULL OR lc.id = ANY($2)) AND `+leftoverUnused,
		age.Seconds(), ids)
	if err != nil {
		return nil, fmt.Errorf("listing section leftovers: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[SectionLeftover])
}

// DeleteSectionLeftover deletes a listed leftover, unless something uses it or
// it was noted again since.
func (r *LibraryCollectionRepository) DeleteSectionLeftover(ctx context.Context, leftover SectionLeftover) (deleted bool, err error) {
	err = (libraryCollectionMutation{pool: r.pool, collectionID: leftover.ID}).run(ctx, nil, func(tx pgx.Tx) error {
		// Whatever starts to use the collection locks one of these two rows
		// first. The statement after them sees what committed before.
		for _, lock := range []string{
			`SELECT 1 FROM library_collections WHERE id=$1 FOR UPDATE`,
			`SELECT 1 FROM section_collection_leftovers WHERE collection_id=$1 FOR UPDATE`,
		} {
			if _, err := tx.Exec(ctx, lock, leftover.ID); err != nil {
				return err
			}
		}
		tag, err := tx.Exec(ctx, `DELETE FROM library_collections lc WHERE lc.id=$1 AND `+leftoverUnused+`
			AND EXISTS (SELECT 1 FROM section_collection_leftovers l WHERE l.collection_id = lc.id AND l.noted_at = $2)`, leftover.ID, leftover.NotedAt)
		deleted = err == nil && tag.RowsAffected() > 0
		return err
	})
	return deleted && err == nil, err
}

// KeepSectionLeftovers notes those of the collections that are leftovers again.
// A profile's save calls it before it stores rows naming them, so a cleanup
// that did not see those rows leaves the collections.
func (r *LibraryCollectionRepository) KeepSectionLeftovers(ctx context.Context, ids []string) error {
	_, err := r.pool.Exec(ctx, `UPDATE section_collection_leftovers SET noted_at = clock_timestamp() WHERE collection_id IN (
		SELECT collection_id FROM section_collection_leftovers WHERE collection_id = ANY($1) ORDER BY collection_id FOR UPDATE)`, ids)
	if err != nil {
		return fmt.Errorf("keeping section leftovers: %w", err)
	}
	return nil
}

// AddItemIfAbsent is the native add operation. Existing membership retains its
// position and timestamp; the legacy AddItem method keeps its upsert behavior.
func (r *LibraryCollectionRepository) AddItemIfAbsent(ctx context.Context, collectionID, mediaItemID string, position int) error {
	return (libraryCollectionMutation{pool: r.pool, collectionID: collectionID}).run(ctx, nil, func(tx pgx.Tx) error {
		legacyLibraryID, err := lockManualLibraryCollection(ctx, tx, collectionID)
		if err != nil {
			return err
		}
		// Resolve eligibility and insert in one statement. The parent lock protects
		// collection type and scopes from definition changes until this commits.
		// Admin edits deliberately include hidden libraries and collections.
		var eligible bool
		err = tx.QueryRow(ctx, `WITH eligible AS MATERIALIZED (
   SELECT $2::text AS media_item_id
   WHERE EXISTS (
    SELECT 1 FROM media_item_libraries mil JOIN media_items mi ON mi.content_id=mil.content_id
    WHERE mil.content_id=$2 AND (
     EXISTS(SELECT 1 FROM library_collection_libraries l WHERE l.collection_id=$1 AND l.library_id=mil.media_folder_id)
     OR (NOT EXISTS(SELECT 1 FROM library_collection_libraries l WHERE l.collection_id=$1) AND mil.media_folder_id=$4)
    )
   )
  ), inserted AS (
   INSERT INTO library_collection_items(collection_id,media_item_id,position,source_rank)
   SELECT $1,media_item_id,$3,0 FROM eligible
   ON CONFLICT(collection_id,media_item_id) DO NOTHING
   RETURNING 1
  ) SELECT EXISTS(SELECT 1 FROM eligible)`, collectionID, mediaItemID, position, legacyLibraryID).Scan(&eligible)
		if err != nil {
			return err
		}
		if !eligible {
			return ErrLibraryCollectionItemNotFound
		}
		return nil
	})
}

// Item and membership mutations acquire parent rows before their revision
// triggers can run. Definition updates already acquire parents first. This
// ordering prevents items->revision->parent and membership->revision inversions
// between these repository writers, including the legacy entry points.
// LockLibraryCollectionInTx takes a collection's parent lock, the first
// lock of every edit of an existing collection: a caller that then creates a
// group, adds items, or regroups a membership (each of which can take a
// library's order revision) takes it before any of them, as the library
// editor takes the parents before the order revision.
func LockLibraryCollectionInTx(ctx context.Context, tx pgx.Tx, id string) error {
	return lockLibraryCollectionParent(ctx, tx, id)
}

func lockLibraryCollectionParent(ctx context.Context, tx pgx.Tx, id string) error {
	var found string
	err := tx.QueryRow(ctx, `SELECT id FROM library_collections WHERE id=$1 FOR NO KEY UPDATE`, id).Scan(&found)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrLibraryCollectionNotFound
	}
	return err
}
func lockLibraryCollectionParents(ctx context.Context, tx pgx.Tx, libraryID int) error {
	// Moves compact the source and destination groups, so their affected parents
	// include more than the submitted IDs. Lock the library's parents in one
	// stable order, without materializing item IDs.
	rows, err := tx.Query(ctx, `SELECT c.id FROM library_collections c JOIN library_collection_libraries l ON l.collection_id=c.id WHERE l.library_id=$1 ORDER BY c.id FOR NO KEY UPDATE OF c`, libraryID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
	}
	return rows.Err()
}

// Membership replacement can remove one library before adding another. Lock the
// entire old/new scope before the first statement; trigger-local sorting cannot
// prevent opposite swaps from retaining opposite first counters.
func lockLibraryCollectionMembershipOrders(ctx context.Context, tx pgx.Tx, collectionID string, requested []int) error {
	rows, err := tx.Query(ctx, `SELECT library_id FROM library_collection_libraries WHERE collection_id=$1`, collectionID)
	if err != nil {
		return err
	}
	affected := slices.Clone(requested)
	for rows.Next() {
		var libraryID int
		if err := rows.Scan(&libraryID); err != nil {
			rows.Close()
			return err
		}
		affected = append(affected, libraryID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	return lockLibraryCollectionOrderRevisions(ctx, tx, affected)
}

// Call only after acquiring the transaction's collection parents. Sorting this
// lock set preserves submitted library order (including the legacy primary
// library), while establishing one transaction-wide order for aggregate locks.
func lockLibraryCollectionOrderRevisions(ctx context.Context, tx pgx.Tx, libraryIDs []int) error {
	ordered := slices.Clone(libraryIDs)
	slices.Sort(ordered)
	ordered = slices.Compact(ordered)
	if len(ordered) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `INSERT INTO library_collection_order_revisions(library_id,revision) SELECT id,1 FROM unnest($1::bigint[]) ids(id) ORDER BY id ON CONFLICT(library_id) DO NOTHING`, ordered); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT library_id FROM library_collection_order_revisions WHERE library_id=ANY($1::bigint[]) ORDER BY library_id FOR UPDATE`, ordered)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
	}
	return rows.Err()
}

// RemoveManualItem is the native removal operation. The legacy RemoveItem
// entry point retains its caller-validated behavior.
func (r *LibraryCollectionRepository) RemoveManualItem(ctx context.Context, collectionID, mediaItemID string) error {
	return (libraryCollectionMutation{pool: r.pool, collectionID: collectionID}).run(ctx, nil, func(tx pgx.Tx) error {
		if _, err := lockManualLibraryCollection(ctx, tx, collectionID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM library_collection_items WHERE collection_id=$1 AND media_item_id=$2`, collectionID, mediaItemID)
		return err
	})
}

func lockManualLibraryCollection(ctx context.Context, tx pgx.Tx, id string) (int, error) {
	var kind string
	var libraryID int
	err := tx.QueryRow(ctx, `SELECT collection_type,library_id FROM library_collections WHERE id=$1 FOR NO KEY UPDATE`, id).Scan(&kind, &libraryID)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrLibraryCollectionNotFound
	}
	if err != nil {
		return 0, err
	}
	if kind != libraryCollectionTypeManual {
		return 0, ErrLibraryCollectionNotManual
	}
	return libraryID, nil
}

// AddLibraryCollectionLibrariesInTx adds libraryIDs to a collection's library
// scope in the caller's transaction, under the parent and membership-order
// locks an edit takes, and keeps the libraries already in scope as they are.
// It returns how many it added.
func AddLibraryCollectionLibrariesInTx(ctx context.Context, tx pgx.Tx, collectionID string, libraryIDs []int) (int, error) {
	libraryIDs = normalizeCollectionLibraryIDs(0, libraryIDs)
	if len(libraryIDs) == 0 {
		return 0, nil
	}
	if err := lockLibraryCollectionParent(ctx, tx, collectionID); err != nil {
		return 0, err
	}
	if err := lockLibraryCollectionMembershipOrders(ctx, tx, collectionID, libraryIDs); err != nil {
		return 0, err
	}
	added := 0
	for _, libraryID := range libraryIDs {
		tag, err := tx.Exec(ctx, `
			INSERT INTO library_collection_libraries (collection_id, library_id, group_id, sort_order)
			SELECT $1, $2, NULL, COALESCE((
				SELECT MAX(sort_order) + 1 FROM library_collection_libraries WHERE library_id = $2 AND group_id IS NULL
			), 0)
			ON CONFLICT (collection_id, library_id) DO NOTHING`, collectionID, libraryID)
		if err != nil {
			return added, fmt.Errorf("writing collection library scope: %w", err)
		}
		added += int(tag.RowsAffected())
	}
	return added, nil
}
