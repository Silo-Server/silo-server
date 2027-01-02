package metadata

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/catalog/reattribute"
	"github.com/Silo-Server/silo-server/internal/models"
)

const providerIDRepairDefaultBatchSize = 250

type ProviderIDIntegrityStats struct {
	Scanned                      int
	CleanInserts                 int
	ProvisionalConflictsRepaired int
	MatchedCanonicalizations     int
	SkippedUnresolved            int
	Errors                       int
	RemainingEstimate            int
}

type ProviderIDIntegrityRepairer struct {
	pool       *pgxpool.Pool
	recsStaler RecommendationStaler
}

func NewProviderIDIntegrityRepairer(pool *pgxpool.Pool) *ProviderIDIntegrityRepairer {
	return &ProviderIDIntegrityRepairer{pool: pool}
}

// WithRecommendationStaler installs what marks recommendations stale after a
// repair merges a duplicate item, and returns the repairer.
func (r *ProviderIDIntegrityRepairer) WithRecommendationStaler(staler RecommendationStaler) *ProviderIDIntegrityRepairer {
	if r != nil {
		r.recsStaler = staler
	}
	return r
}

func (r *ProviderIDIntegrityRepairer) Run(ctx context.Context, batchSize int) (ProviderIDIntegrityStats, error) {
	var stats ProviderIDIntegrityStats
	if r == nil || r.pool == nil {
		return stats, nil
	}
	if batchSize <= 0 {
		batchSize = providerIDRepairDefaultBatchSize
	}
	cursor := ""
	for {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		batch, err := r.fetchDriftBatch(ctx, cursor, batchSize)
		if err != nil {
			return stats, err
		}
		if len(batch) == 0 {
			break
		}
		for _, row := range batch {
			stats.Scanned++
			cursor = row.ContentID
			outcome, err := r.repairDriftRow(ctx, row)
			if err != nil {
				stats.Errors++
				slog.WarnContext(ctx, "metadata: provider-id drift row repair failed", "component", "metadata",
					"content_id", row.ContentID,
					"item_type", row.ItemType,
					"status", row.Status,
					"error", err,
				)
				continue
			}
			switch outcome {
			case "clean_insert":
				stats.CleanInserts++
			case "provisional_conflict":
				stats.ProvisionalConflictsRepaired++
			case "matched_canonicalization":
				stats.MatchedCanonicalizations++
			default:
				stats.SkippedUnresolved++
			}
		}
		if len(batch) < batchSize {
			break
		}
	}
	remaining, err := r.countDrift(ctx)
	if err == nil {
		stats.RemainingEstimate = remaining
	}
	return stats, nil
}

func (r *ProviderIDIntegrityRepairer) fetchDriftBatch(ctx context.Context, cursor string, batchSize int) ([]providerIDDriftRow, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT mi.content_id,
		       mi.type,
		       mi.status,
		       COALESCE(mi.imdb_id, ''),
		       COALESCE(mi.tmdb_id, ''),
		       COALESCE(mi.tvdb_id, '')
		FROM media_items mi
		WHERE mi.type IN ('movie', 'series')
		  AND mi.content_id > $2
		  AND (COALESCE(mi.imdb_id, '') <> ''
		       OR COALESCE(mi.tmdb_id, '') <> ''
		       OR COALESCE(mi.tvdb_id, '') <> '')
		  AND EXISTS (
		      SELECT 1
		      FROM (
		          VALUES
		              ('tmdb', COALESCE(mi.tmdb_id, '')),
		              ('tvdb', COALESCE(mi.tvdb_id, '')),
		              ('imdb', COALESCE(mi.imdb_id, ''))
		      ) AS legacy(provider, provider_id)
		      WHERE legacy.provider_id <> ''
		        AND NOT EXISTS (
		            SELECT 1
		            FROM media_item_provider_ids pid
		            WHERE pid.content_id = mi.content_id
		              AND pid.item_type = mi.type
		              AND pid.provider = legacy.provider
		              AND pid.provider_id = legacy.provider_id
		        )
		  )
		ORDER BY mi.content_id ASC
		LIMIT $1
	`, batchSize, cursor)
	if err != nil {
		return nil, fmt.Errorf("querying provider-id drift rows: %w", err)
	}
	defer rows.Close()

	var batch []providerIDDriftRow
	for rows.Next() {
		var row providerIDDriftRow
		if err := rows.Scan(&row.ContentID, &row.ItemType, &row.Status, &row.IMDbID, &row.TMDBID, &row.TVDBID); err != nil {
			return nil, fmt.Errorf("scanning provider-id drift row: %w", err)
		}
		batch = append(batch, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating provider-id drift rows: %w", err)
	}
	return batch, nil
}

func (r *ProviderIDIntegrityRepairer) countDrift(ctx context.Context) (int, error) {
	var count int
	err := r.pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM media_items mi
		WHERE mi.type IN ('movie', 'series')
		  AND (COALESCE(mi.imdb_id, '') <> ''
		       OR COALESCE(mi.tmdb_id, '') <> ''
		       OR COALESCE(mi.tvdb_id, '') <> '')
		  AND EXISTS (
		      SELECT 1
		      FROM (
		          VALUES
		              ('tmdb', COALESCE(mi.tmdb_id, '')),
		              ('tvdb', COALESCE(mi.tvdb_id, '')),
		              ('imdb', COALESCE(mi.imdb_id, ''))
		      ) AS legacy(provider, provider_id)
		      WHERE legacy.provider_id <> ''
		        AND NOT EXISTS (
		            SELECT 1
		            FROM media_item_provider_ids pid
		            WHERE pid.content_id = mi.content_id
		              AND pid.item_type = mi.type
		              AND pid.provider = legacy.provider
		              AND pid.provider_id = legacy.provider_id
		        )
		  )
	`).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("counting remaining provider-id drift: %w", err)
	}
	return count, nil
}

type providerIDDriftRow struct {
	ContentID string
	ItemType  string
	Status    string
	IMDbID    string
	TMDBID    string
	TVDBID    string
}

type canonicalCandidate struct {
	ContentID    string
	Status       string
	CreatedAt    time.Time
	ActiveFiles  int
	LibraryCount int
}

type providerIDEntry struct {
	Provider   string
	ProviderID string
}

type providerIDOwner struct {
	ContentID string
	Status    string
}

func (r *ProviderIDIntegrityRepairer) repairDriftRow(ctx context.Context, row providerIDDriftRow) (string, error) {
	entries := providerEntriesFromDrift(row)
	if len(entries) == 0 {
		return "unresolved", nil
	}
	owners, err := r.findProviderIDOwners(ctx, row.ContentID, row.ItemType, entries)
	if err != nil {
		return "", err
	}
	if len(owners) == 0 {
		inserted, err := r.insertProviderIDsForDriftRow(ctx, row, entries)
		if err != nil {
			return "", err
		}
		if !inserted {
			return "unresolved", nil
		}
		return "clean_insert", nil
	}
	if len(owners) != 1 {
		return "unresolved", nil
	}
	var owner providerIDOwner
	for _, candidate := range owners {
		owner = candidate
	}
	ids := make(map[string]string, len(entries))
	for _, entry := range entries {
		ids[entry.Provider] = entry.ProviderID
	}
	merge := conflictMerge{owner: providerOwnerRequest{itemType: row.ItemType, ids: ids}}
	switch {
	case isProvisionalOwnershipStatus(owner.Status) && isConfirmedOwnershipStatus(row.Status):
		moved, err := r.moveProvisionalProviderClaim(ctx, owner.ContentID, row, entries)
		if err != nil {
			return "", err
		}
		if !moved {
			return "unresolved", nil
		}
		return "provisional_conflict", nil
	case isConfirmedOwnershipStatus(owner.Status) && isProvisionalOwnershipStatus(row.Status):
		if _, err := canonicalizeProviderIDDuplicateInto(ctx, r.pool, r.recsStaler, row.ContentID, owner.ContentID, false, merge); err != nil {
			return "", err
		}
		return "matched_canonicalization", nil
	case isConfirmedOwnershipStatus(owner.Status) && isConfirmedOwnershipStatus(row.Status):
		if _, err := canonicalizeProviderIDDuplicate(ctx, r.pool, r.recsStaler, row.ContentID, owner.ContentID, true, merge); err != nil {
			return "", err
		}
		return "matched_canonicalization", nil
	default:
		return "unresolved", nil
	}
}

func providerEntriesFromDrift(row providerIDDriftRow) []providerIDEntry {
	entries := make([]providerIDEntry, 0, 3)
	if strings.TrimSpace(row.TMDBID) != "" {
		entries = append(entries, providerIDEntry{Provider: "tmdb", ProviderID: strings.TrimSpace(row.TMDBID)})
	}
	if strings.TrimSpace(row.TVDBID) != "" {
		entries = append(entries, providerIDEntry{Provider: "tvdb", ProviderID: strings.TrimSpace(row.TVDBID)})
	}
	if strings.TrimSpace(row.IMDbID) != "" {
		entries = append(entries, providerIDEntry{Provider: "imdb", ProviderID: strings.TrimSpace(row.IMDbID)})
	}
	return entries
}

func (r *ProviderIDIntegrityRepairer) findProviderIDOwners(
	ctx context.Context,
	contentID string,
	itemType string,
	entries []providerIDEntry,
) (map[string]providerIDOwner, error) {
	owners := make(map[string]providerIDOwner)
	for _, entry := range entries {
		var owner providerIDOwner
		err := r.pool.QueryRow(ctx, `
			SELECT pid.content_id, mi.status
			FROM media_item_provider_ids pid
			JOIN media_items mi ON mi.content_id = pid.content_id
			WHERE pid.provider = $1
			  AND pid.provider_id = $2
			  AND pid.item_type = $3
			  AND pid.content_id <> $4
			LIMIT 1
		`, entry.Provider, entry.ProviderID, itemType, contentID).Scan(&owner.ContentID, &owner.Status)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			return nil, fmt.Errorf("finding owner for %s=%s: %w", entry.Provider, entry.ProviderID, err)
		}
		owners[owner.ContentID] = owner
	}
	return owners, nil
}

// lockUnchangedDriftItem locks the drift row's item and reports whether its
// type and ID columns still match what the drift batch read. A repair locks
// the item before any provider rows, as an admin's ID edit does: one that
// deleted the rows first would wait on the edit's item lock for its inserts
// while the edit waits on the deleted rows, a deadlock. A repair that waited
// for an edit skips the item rather than write back the IDs it read before
// it; the next run judges the item again. A deleted item is skipped too.
func lockUnchangedDriftItem(ctx context.Context, tx pgx.Tx, row providerIDDriftRow) (bool, error) {
	var current providerIDDriftRow
	err := tx.QueryRow(ctx, `
		SELECT type, COALESCE(imdb_id, ''), COALESCE(tmdb_id, ''), COALESCE(tvdb_id, '')
		FROM media_items WHERE content_id = $1 FOR NO KEY UPDATE`, row.ContentID).
		Scan(&current.ItemType, &current.IMDbID, &current.TMDBID, &current.TVDBID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lock item %s for provider-id repair: %w", row.ContentID, err)
	}
	return current.ItemType == row.ItemType && current.IMDbID == row.IMDbID &&
		current.TMDBID == row.TMDBID && current.TVDBID == row.TVDBID, nil
}

// insertProviderIDsForDriftRow replaces the item's provider rows with entries
// and reports whether it did; see lockUnchangedDriftItem for when it doesn't.
func (r *ProviderIDIntegrityRepairer) insertProviderIDsForDriftRow(ctx context.Context, row providerIDDriftRow, entries []providerIDEntry) (bool, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return false, fmt.Errorf("begin clean provider-id repair: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if unchanged, err := lockUnchangedDriftItem(ctx, tx, row); err != nil || !unchanged {
		return false, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM media_item_provider_ids WHERE content_id = $1`, row.ContentID); err != nil {
		return false, fmt.Errorf("clear existing provider ids for %s: %w", row.ContentID, err)
	}
	for _, entry := range entries {
		if _, err := tx.Exec(ctx, `
			INSERT INTO media_item_provider_ids (content_id, item_type, provider, provider_id, created_at, updated_at)
			VALUES ($1, $2, $3, $4, NOW(), NOW())
		`, row.ContentID, row.ItemType, entry.Provider, entry.ProviderID); err != nil {
			return false, fmt.Errorf("insert repaired provider id %s for %s: %w", entry.Provider, row.ContentID, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit clean provider-id repair: %w", err)
	}
	return true, nil
}

// moveProvisionalProviderClaim moves the drift row's IDs off a provisional
// owner onto the row's item and reports whether it did. It locks the item
// before the owner, the order an admin's ID edit takes the item and the
// holders of the IDs it chooses.
func (r *ProviderIDIntegrityRepairer) moveProvisionalProviderClaim(ctx context.Context, ownerContentID string, row providerIDDriftRow, entries []providerIDEntry) (bool, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return false, fmt.Errorf("begin provisional provider-id repair: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if unchanged, err := lockUnchangedDriftItem(ctx, tx, row); err != nil || !unchanged {
		return false, err
	}
	var ownerStatus string
	err = tx.QueryRow(ctx, `SELECT status FROM media_items WHERE content_id = $1 FOR UPDATE`, ownerContentID).Scan(&ownerStatus)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("loading status for provisional owner %s: %w", ownerContentID, err)
	}
	if isConfirmedOwnershipStatus(ownerStatus) {
		return false, fmt.Errorf("refusing to move provider IDs from %s: status is now %q", ownerContentID, ownerStatus)
	}
	// The owner was found before these locks; skip it when it no longer holds
	// any of the IDs, such as after an edit this repair waited for.
	held, err := heldProviderIDKeys(ctx, tx, ownerContentID, row.ItemType, entries)
	if err != nil || len(held) == 0 {
		return false, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM media_item_provider_ids WHERE content_id = $1`, ownerContentID); err != nil {
		return false, fmt.Errorf("clear provisional provider ids for %s: %w", ownerContentID, err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM media_item_provider_ids WHERE content_id = $1`, row.ContentID); err != nil {
		return false, fmt.Errorf("clear existing provider ids for %s: %w", row.ContentID, err)
	}
	for _, entry := range entries {
		if _, err := tx.Exec(ctx, `
			INSERT INTO media_item_provider_ids (content_id, item_type, provider, provider_id, created_at, updated_at)
			VALUES ($1, $2, $3, $4, NOW(), NOW())
		`, row.ContentID, row.ItemType, entry.Provider, entry.ProviderID); err != nil {
			return false, fmt.Errorf("insert provider id %s for %s after provisional repair: %w", entry.Provider, row.ContentID, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit provisional provider-id repair: %w", err)
	}
	return true, nil
}

func (s *MetadataService) canonicalizeProviderIDDuplicate(
	ctx context.Context,
	leftContentID string,
	rightContentID string,
	allowMatchedSource bool,
	merge conflictMerge,
) (string, error) {
	if s == nil || s.dbPool == nil {
		return "", nil
	}
	return canonicalizeProviderIDDuplicate(ctx, s.dbPool, s.recsStaler, leftContentID, rightContentID, allowMatchedSource, merge)
}

// heldProviderIDKeys rechecks the requested pairs after locking the owner.
// An edit we waited for may have replaced an ID without changing the status.
func heldProviderIDKeys(ctx context.Context, tx pgx.Tx, contentID, itemType string, entries []providerIDEntry) ([]string, error) {
	providers, providerIDs := make([]string, len(entries)), make([]string, len(entries))
	for i, entry := range entries {
		providers[i], providerIDs[i] = entry.Provider, entry.ProviderID
	}
	rows, err := tx.Query(ctx, `
		SELECT pid.provider FROM media_item_provider_ids pid
		WHERE pid.content_id = $1 AND pid.item_type = $2
		  AND (pid.provider, pid.provider_id) IN (SELECT * FROM unnest($3::text[], $4::text[]))
		FOR UPDATE`,
		contentID, itemType, providers, providerIDs)
	if err != nil {
		return nil, fmt.Errorf("rechecking provisional owner: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// providerIDHolders are the items other than the merge target that held a
// requested ID at lookup. The write retry settles them in its own transaction:
// if it is refused, they keep their IDs.
type providerIDHolders struct {
	contentIDs []string // sorted
	itemType   string
}

// release clears the provisional holders' IDs and returns the entries of
// providerIDs that stay with a holder matched by now. The caller has locked the
// item it writes: an admin's ID edit and a drift repair also lock the item
// before the holders of its IDs.
func (h providerIDHolders) release(ctx context.Context, tx pgx.Tx, providerIDs map[string]string) (map[string]string, error) {
	if len(h.contentIDs) == 0 {
		return nil, nil
	}
	var entries []providerIDEntry
	for _, entry := range catalog.NormalizeDurableProviderIDs(providerIDs) {
		entries = append(entries, providerIDEntry{Provider: entry.Provider, ProviderID: entry.ProviderID})
	}
	left := make(map[string]string)
	for _, holder := range h.contentIDs {
		kept, err := clearProvisionalProviderIDsTx(ctx, tx, holder, h.itemType, entries)
		if err != nil {
			return nil, err
		}
		for key, value := range providerIDs {
			if slices.Contains(kept, strings.TrimSpace(key)) {
				left[key] = value
			}
		}
	}
	return left, nil
}

// clearProvisionalProviderIDsTx clears IDs and their work claims only if the
// locked item still holds a requested ID and is still provisional. If it was
// matched since lookup, return the requested keys it keeps instead.
func clearProvisionalProviderIDsTx(ctx context.Context, tx pgx.Tx, contentID, itemType string, entries []providerIDEntry) ([]string, error) {
	var status string
	err := tx.QueryRow(ctx, `SELECT status FROM media_items WHERE content_id = $1 FOR UPDATE`, contentID).Scan(&status)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("loading status for provisional provider-id clear: %w", err)
	}
	held, err := heldProviderIDKeys(ctx, tx, contentID, itemType, entries)
	if err != nil || len(held) == 0 || isConfirmedOwnershipStatus(status) {
		return held, err
	}
	// Only a release changes this holder. Authorize it while the item and
	// requested IDs are still locked, before deleting either kind of claim.
	if err := catalog.GuardMetadataCurationItems(ctx, tx, contentID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM media_item_provider_ids WHERE content_id = $1`, contentID); err != nil {
		return nil, fmt.Errorf("clearing provisional provider IDs from %s: %w", contentID, err)
	}
	// The work id claims that came with a book's provider IDs go with them.
	return nil, catalog.DeleteWorkClaimsTx(ctx, tx, contentID)
}

// providerOwnerRequest records what qualified the selected owner. A durable
// lookup must not fall back to a lagging column after losing its claim.
type providerOwnerRequest struct {
	itemType       string
	ids            map[string]string
	columnFallback bool
	// selected is the owner's identity as the lookup judged it. The write
	// retry replaces all of the survivor's IDs, so an edit since then to any
	// of them refuses the merge. Drift repair, which has no retry, leaves it nil.
	selected *providerIdentitySnapshot
}

func (r providerOwnerRequest) eligible(item *models.MediaItem, stored map[string]string) bool {
	if item.Type != r.itemType || !isConfirmedOwnershipStatus(item.Status) ||
		identityProviderIDsContradict(r.itemType, r.ids, itemIdentityProviderIDs(item, stored)) {
		return false
	}
	for _, entry := range catalog.NormalizeDurableProviderIDs(r.ids) {
		if stored[entry.Provider] == entry.ProviderID {
			return true
		}
	}
	if !r.columnFallback {
		return false
	}
	// The column must still match the lookup exactly. A durable row for
	// that provider may spell the same ID differently (e.g. a TMDB slug).
	for key, value := range storedIdentityProviderIDs(item) {
		if value == "" || value != r.ids[key] {
			continue
		}
		if id := stored[key]; id == "" || catalog.SameProviderID(key, value, id) {
			return true
		}
	}
	return false
}

// providerIdentitySnapshot describes the source before the first write, the
// owner when recovery selects it, or the survivor after a merge. Either winner
// can inherit columns and provider rows from the other item. A zero snapshot
// means the source was absent.
type providerIdentitySnapshot struct {
	row struct {
		contentID, itemType, status string
		tmdb, imdb, tvdb            string
		createdAt, chosenAt         pgtype.Timestamptz
	}
	stored map[string]string
}

func (before providerIdentitySnapshot) item() *models.MediaItem {
	row := before.row
	return &models.MediaItem{ContentID: row.contentID, Type: row.itemType, Status: row.status, TmdbID: row.tmdb, ImdbID: row.imdb, TvdbID: row.tvdb}
}

// providerIdentityReader is a transaction, or the pool for a lookup that takes
// no lock.
type providerIdentityReader interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// lockProviderIdentity holds the item against every other write, including new
// rows that reference it, for a merge that may delete it.
func lockProviderIdentity(ctx context.Context, tx pgx.Tx, contentID string) (providerIdentitySnapshot, error) {
	return loadProviderIdentity(ctx, tx, contentID, "FOR UPDATE")
}

// lockProviderIdentityForWrite reads the source before its first write and
// holds it to the end of that transaction, so an ID edit lands either before
// the snapshot or after the write that replaces the item's IDs. It takes the
// lock the upsert takes anyway, on the item before its provider rows as every
// other ID writer does. exclusive takes FOR UPDATE at once, for a write that
// needs it later: raising the lock in between can deadlock with a transaction
// that added a season or episode and then updates the item.
func lockProviderIdentityForWrite(ctx context.Context, tx pgx.Tx, contentID string, exclusive bool) (providerIdentitySnapshot, error) {
	if exclusive {
		return lockProviderIdentity(ctx, tx, contentID)
	}
	return loadProviderIdentity(ctx, tx, contentID, "FOR NO KEY UPDATE")
}

// Read the durable rows in a separate statement after acquiring the item
// lock, so we see any edits committed while the lock was pending.
func loadProviderIdentity(ctx context.Context, db providerIdentityReader, contentID, lock string) (providerIdentitySnapshot, error) {
	var identity providerIdentitySnapshot
	row := &identity.row
	err := db.QueryRow(ctx, `
		SELECT content_id, type, status, COALESCE(tmdb_id, ''), COALESCE(imdb_id, ''), COALESCE(tvdb_id, ''),
		       created_at, identity_chosen_at
		FROM media_items WHERE content_id = $1 `+lock, contentID).
		Scan(&row.contentID, &row.itemType, &row.status, &row.tmdb, &row.imdb, &row.tvdb, &row.createdAt, &row.chosenAt)
	if err != nil {
		return identity, fmt.Errorf("loading provider ID owner %s: %w", contentID, err)
	}
	rows, err := db.Query(ctx, `
		SELECT provider, provider_id FROM media_item_provider_ids
		WHERE content_id = $1 AND item_type = $2 `+lock, contentID, row.itemType)
	if err != nil {
		return identity, fmt.Errorf("loading provider IDs for %s: %w", contentID, err)
	}
	defer rows.Close()
	identity.stored = make(map[string]string)
	for rows.Next() {
		var provider, id string
		if err := rows.Scan(&provider, &id); err != nil {
			return identity, err
		}
		identity.stored[provider] = id
	}
	return identity, rows.Err()
}

func (r providerOwnerRequest) checkLocked(ctx context.Context, tx pgx.Tx, contentID string) (providerIdentitySnapshot, error) {
	identity, err := lockProviderIdentity(ctx, tx, contentID)
	if err != nil {
		return identity, err
	}
	if !r.eligible(identity.item(), identity.stored) {
		return identity, fmt.Errorf("provider ID owner %s no longer qualifies for the merge", contentID)
	}
	if r.selected != nil && !r.selected.matches(identity) {
		return identity, identityChangedError(contentID)
	}
	return identity, nil
}

func identityChangedError(contentID string) error {
	return fmt.Errorf("provider identity of %s changed during conflict recovery", contentID)
}

// A merge moves provider IDs and a retry replaces the whole set. Agreement
// on the title alone would allow either to discard a secondary provider edit.
func (before providerIdentitySnapshot) matches(current providerIdentitySnapshot) bool {
	return before.row == current.row && maps.Equal(before.stored, current.stored)
}

func (before providerIdentitySnapshot) checkUnchanged(ctx context.Context, tx pgx.Tx, contentID string) error {
	current, err := lockProviderIdentity(ctx, tx, contentID)
	if err != nil {
		return err
	}
	if !before.matches(current) {
		return identityChangedError(contentID)
	}
	return nil
}

// conflictMerge is what an item write that hit a provider-ID conflict asks of
// the merge that resolves it, about the item being written (the source).
type conflictMerge struct {
	owner providerOwnerRequest
	// The first transaction captured the source before writing. A zero
	// snapshot records absence. Drift repair and legacy writes leave it nil.
	source *providerIdentitySnapshot
	// A write retry needs the survivor's identity before commit. Drift
	// repair has no retry and leaves this nil.
	survivor *providerIdentitySnapshot
	// markIdentity records an Identify's choice on the item the merge keeps
	// when that item holds the chosen IDs.
	markIdentity bool
	// clearSourceLocalizations, set for a correction, clears the source's
	// localized text and artwork (ClearLocalizedMatchTx) before the merge
	// copies them: they describe the match being corrected. The clear
	// commits or rolls back with the merge.
	clearSourceLocalizations *localizationClear
}

// Both item rows are locked. Check the original write target even when
// canonical selection keeps it and retires the owner instead.
func (m conflictMerge) checkLocked(ctx context.Context, tx pgx.Tx, sourceID, ownerID string) error {
	if m.source != nil {
		if err := m.source.checkUnchanged(ctx, tx, sourceID); err != nil {
			return err
		}
	}
	_, err := m.owner.checkLocked(ctx, tx, ownerID)
	return err
}

func (m conflictMerge) captureSurvivor(ctx context.Context, tx pgx.Tx, contentID string) error {
	if m.survivor == nil {
		return nil
	}
	identity, err := lockProviderIdentity(ctx, tx, contentID)
	if err != nil {
		return err
	}
	*m.survivor = identity
	return nil
}

// clearSource clears the source's localized rows for a correction, before
// canonicalizeMediaItemReferencesTx copies them onto the item kept.
func (m conflictMerge) clearSource(ctx context.Context, tx pgx.Tx, sourceID string) error {
	if lc := m.clearSourceLocalizations; lc != nil {
		return catalog.ClearLocalizedMatchTx(ctx, tx, sourceID, lc.keepText)
	}
	return nil
}

// canonicalizeProviderIDDuplicate merges two items that share a provider ID
// onto the one chooseCanonicalProviderOwner picks, then marks stale through
// staler the recommendations of profiles whose state moved with it. merge
// describes leftContentID, an item write that hit the conflict with
// rightContentID, the owner of the chosen IDs. With markIdentity (an Identify)
// the merge records the choice when it keeps rightContentID: that item holds
// the chosen IDs. When it keeps leftContentID, which still has its old IDs,
// the identity write that follows marks it and clears a correction's
// localized rows.
func canonicalizeProviderIDDuplicate(
	ctx context.Context,
	pool *pgxpool.Pool,
	staler RecommendationStaler,
	leftContentID string,
	rightContentID string,
	allowMatchedSource bool,
	merge conflictMerge,
) (string, error) {
	leftContentID = strings.TrimSpace(leftContentID)
	rightContentID = strings.TrimSpace(rightContentID)
	if leftContentID == "" || rightContentID == "" || leftContentID == rightContentID {
		return leftContentID, nil
	}
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return "", fmt.Errorf("begin provider-id canonicalization: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	if err := catalog.GuardMetadataCurationItems(ctx, tx, leftContentID, rightContentID); err != nil {
		return "", err
	}

	canonical, source, err := chooseCanonicalProviderOwner(ctx, tx, leftContentID, rightContentID)
	if err != nil {
		return "", err
	}
	if err := merge.checkLocked(ctx, tx, leftContentID, rightContentID); err != nil {
		return "", err
	}
	if !allowMatchedSource && isConfirmedOwnershipStatus(source.Status) {
		return "", fmt.Errorf("refusing to canonicalize matched source %s without allowMatchedSource", source.ContentID)
	}
	if isConfirmedOwnershipStatus(canonical.Status) && isConfirmedOwnershipStatus(source.Status) && bothCandidatesHaveContent(canonical, source) {
		return "", fmt.Errorf("refusing to merge matched items %s and %s: both have files or library memberships (likely separate editions)", canonical.ContentID, source.ContentID)
	}
	if source.ContentID == leftContentID {
		if err := merge.clearSource(ctx, tx, source.ContentID); err != nil {
			return "", err
		}
	}
	if err := canonicalizeMediaItemReferencesTx(ctx, tx, source.ContentID, canonical.ContentID); err != nil {
		return "", err
	}
	if err := catalog.EnqueueSearchIndexRename(ctx, tx, source.ContentID, canonical.ContentID); err != nil {
		return "", fmt.Errorf("enqueue catalog search provider-id canonicalization %s -> %s: %w", source.ContentID, canonical.ContentID, err)
	}
	if merge.markIdentity && canonical.ContentID == rightContentID {
		if err := catalog.MarkIdentityChosenTx(ctx, tx, canonical.ContentID); err != nil {
			return "", err
		}
	}
	if err := merge.captureSurvivor(ctx, tx, canonical.ContentID); err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("commit provider-id canonicalization: %w", err)
	}
	MarkRecommendationsStale(ctx, staler, canonical.ContentID)
	return canonical.ContentID, nil
}

// canonicalizeProviderIDDuplicateInto merges sourceID onto canonicalID, the
// item that owns the shared provider IDs, then marks stale through staler the
// recommendations of profiles whose state moved with it. With markIdentity
// (an Identify that hit the conflict) the merge also records the choice on
// canonicalID, so the mark commits with the chosen IDs even if the identity
// write after it fails; a correction's clear of sourceID's localized rows
// commits with the merge the same way.
func canonicalizeProviderIDDuplicateInto(
	ctx context.Context,
	pool *pgxpool.Pool,
	staler RecommendationStaler,
	sourceID string,
	canonicalID string,
	allowMatchedSource bool,
	merge conflictMerge,
) (string, error) {
	sourceID = strings.TrimSpace(sourceID)
	canonicalID = strings.TrimSpace(canonicalID)
	if sourceID == "" || canonicalID == "" {
		return "", fmt.Errorf("source and canonical content IDs are required")
	}
	if sourceID == canonicalID {
		return canonicalID, nil
	}
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return "", fmt.Errorf("begin provider-id canonicalization: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	if err := catalog.GuardMetadataCurationItems(ctx, tx, sourceID, canonicalID); err != nil {
		return "", err
	}

	source, canonical, err := lockCanonicalCandidates(ctx, tx, sourceID, canonicalID)
	if err != nil {
		return "", err
	}
	if err := merge.checkLocked(ctx, tx, sourceID, canonicalID); err != nil {
		return "", err
	}
	if !allowMatchedSource && isConfirmedOwnershipStatus(source.Status) {
		return "", fmt.Errorf("refusing to canonicalize matched source %s without allowMatchedSource", sourceID)
	}
	// Scanner-created provisional rows can already own local files/library
	// memberships. If the matched owner also has content, merging here would
	// collapse separate editions before the source is confirmed.
	if bothCandidatesHaveContent(canonical, source) {
		return "", fmt.Errorf("refusing to merge items %s and %s: both have files or library memberships (likely separate editions)", canonical.ContentID, source.ContentID)
	}
	if err := merge.clearSource(ctx, tx, sourceID); err != nil {
		return "", err
	}
	if err := canonicalizeMediaItemReferencesTx(ctx, tx, sourceID, canonicalID); err != nil {
		return "", err
	}
	if err := catalog.EnqueueSearchIndexRename(ctx, tx, sourceID, canonicalID); err != nil {
		return "", fmt.Errorf("enqueue catalog search provider-id canonicalization %s -> %s: %w", sourceID, canonicalID, err)
	}
	if merge.markIdentity {
		if err := catalog.MarkIdentityChosenTx(ctx, tx, canonicalID); err != nil {
			return "", err
		}
	}
	if err := merge.captureSurvivor(ctx, tx, canonicalID); err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("commit provider-id canonicalization: %w", err)
	}
	MarkRecommendationsStale(ctx, staler, canonicalID)
	return canonicalID, nil
}

func chooseCanonicalProviderOwner(ctx context.Context, tx pgx.Tx, leftContentID, rightContentID string) (canonical canonicalCandidate, source canonicalCandidate, err error) {
	best, other, err := lockCanonicalCandidates(ctx, tx, leftContentID, rightContentID)
	if err != nil {
		return canonicalCandidate{}, canonicalCandidate{}, err
	}
	if betterCanonicalCandidate(other, best) {
		best, other = other, best
	}
	return best, other, nil
}

// lockCanonicalCandidates locks both items in content ID order, then counts
// their files and library memberships in a second statement. Counts taken by
// the locking statement would keep its snapshot from before any lock wait and
// miss a membership committed meanwhile, so the merge could delete an edition.
func lockCanonicalCandidates(ctx context.Context, tx pgx.Tx, leftContentID, rightContentID string) (left, right canonicalCandidate, err error) {
	ids := []string{leftContentID, rightContentID}
	if _, err := tx.Exec(ctx, `
		SELECT 1 FROM media_items mi
		WHERE mi.content_id = ANY($1::text[])
		ORDER BY mi.content_id
		FOR UPDATE
	`, ids); err != nil {
		return left, right, fmt.Errorf("locking duplicate provider owners: %w", err)
	}
	rows, err := tx.Query(ctx, `
		SELECT mi.content_id,
		       mi.status,
		       mi.created_at,
		       (SELECT COUNT(*) FROM media_files mf WHERE mf.content_id = mi.content_id AND mf.missing_since IS NULL) AS active_files,
		       (SELECT COUNT(*) FROM media_item_libraries mil WHERE mil.content_id = mi.content_id) AS library_count
		FROM media_items mi
		WHERE mi.content_id = ANY($1::text[])
	`, ids)
	if err != nil {
		return left, right, fmt.Errorf("loading duplicate provider owners: %w", err)
	}
	candidates, err := pgx.CollectRows(rows, pgx.RowToStructByPos[canonicalCandidate])
	if err != nil {
		return left, right, fmt.Errorf("reading duplicate provider owners: %w", err)
	}
	if len(candidates) != 2 {
		return left, right, fmt.Errorf("expected two duplicate provider owners, got %d", len(candidates))
	}
	if candidates[0].ContentID == leftContentID {
		return candidates[0], candidates[1], nil
	}
	return candidates[1], candidates[0], nil
}

// bothCandidatesHaveContent reports whether both items appear to hold real
// user-curated content (active files or library memberships). When that is
// true for two matched items, they are likely intentional separate entries
// (e.g. director's vs. theatrical cut sharing an external ID) and we refuse
// to silently destroy one by merging.
func bothCandidatesHaveContent(left, right canonicalCandidate) bool {
	leftHasContent := left.ActiveFiles > 0 || left.LibraryCount > 0
	rightHasContent := right.ActiveFiles > 0 || right.LibraryCount > 0
	return leftHasContent && rightHasContent
}

func betterCanonicalCandidate(left, right canonicalCandidate) bool {
	if (left.ActiveFiles > 0) != (right.ActiveFiles > 0) {
		return left.ActiveFiles > 0
	}
	if left.LibraryCount != right.LibraryCount {
		return left.LibraryCount > right.LibraryCount
	}
	if !left.CreatedAt.Equal(right.CreatedAt) {
		return left.CreatedAt.Before(right.CreatedAt)
	}
	return left.ContentID < right.ContentID
}

// mediaItemMergeStep is one statement in the ordered media-item merge sequence
// run by canonicalizeMediaItemReferencesTx. Every step references $1 (the
// source content ID); steps that move data onto the canonical row also
// reference $2 (the canonical content ID).
type mediaItemMergeStep struct {
	name string
	sql  string
}

// mergeStepPlaceholderRe matches positional query placeholders ($1, $2, …).
var mergeStepPlaceholderRe = regexp.MustCompile(`\$(\d+)`)

// maxPlaceholder returns the highest positional placeholder number referenced
// in sql (0 if none). It reads the full placeholder number, so "$20" is 20 and
// is never confused with "$2" — unlike a substring check.
func maxPlaceholder(sql string) int {
	highest := 0
	for _, m := range mergeStepPlaceholderRe.FindAllStringSubmatch(sql, -1) {
		if n, err := strconv.Atoi(m[1]); err == nil && n > highest {
			highest = n
		}
	}
	return highest
}

// mergeStepArgs returns the positional arguments for a merge step, sized to the
// placeholders the SQL actually binds. Passing too many args (e.g. an unused
// $2) makes pgx reject the Exec with "mismatched param and argument count"
// under the default QueryExecModeCacheStatement, aborting the whole merge
// transaction. Every merge step binds $1 (source) and optionally $2
// (canonical), so the default branch is unreachable for the defined steps and
// fails loud if a future step binds more.
func mergeStepArgs(sql, sourceID, canonicalID string) []any {
	switch n := maxPlaceholder(sql); n {
	case 1:
		return []any{sourceID}
	case 2:
		return []any{sourceID, canonicalID}
	default:
		panic(fmt.Sprintf("merge step binds unsupported placeholder count %d: %q", n, sql))
	}
}

// mergedCustomTagsSQL is the custom tags of the rows dest and src together:
// dest's, then src's that dest lacks. Tags are stored normalized, so they
// compare exactly. A merge keeps both rows' tags so a tag that hides the
// title from a profile survives it.
const mergedCustomTagsSQL = `dest.custom_tags || ARRAY(SELECT unnest(src.custom_tags) EXCEPT SELECT unnest(dest.custom_tags))`

var mediaItemMergeSteps = []mediaItemMergeStep{
	// A provider ID is unique per (provider, provider_id, item_type), so the
	// source row itself blocks inserting a copy for the canonical item. Move
	// the rows for providers the canonical item has no ID for instead; the
	// canonical item keeps its own ID for the rest.
	{"merge provider ids", `
			UPDATE media_item_provider_ids
			SET content_id = $2, updated_at = NOW()
			WHERE content_id = $1
			  AND provider NOT IN (SELECT provider FROM media_item_provider_ids WHERE content_id = $2)`},
	{"drop source provider ids", `DELETE FROM media_item_provider_ids WHERE content_id = $1`},
	// Work id claims are not unique across items; move those for works the
	// canonical item claims nothing for, as with provider IDs. A claim read
	// from the source's files comes with those files and replaces a provider's.
	{"drop provider work ids a source file names", catalog.DeleteOutrankedWorkClaimsSQL},
	{"merge work ids", `
			UPDATE media_item_work_ids
			SET content_id = $2, updated_at = NOW()
			WHERE content_id = $1
			  AND provider NOT IN (SELECT provider FROM media_item_work_ids WHERE content_id = $2)`},
	{"drop source work ids", `DELETE FROM media_item_work_ids WHERE content_id = $1`},
	{"merge legacy provider columns", `
			UPDATE media_items dest
			SET imdb_id = COALESCE(NULLIF(dest.imdb_id, ''), src.imdb_id),
			    tmdb_id = COALESCE(NULLIF(dest.tmdb_id, ''), src.tmdb_id),
			    tvdb_id = COALESCE(NULLIF(dest.tvdb_id, ''), src.tvdb_id),
			    identity_chosen_at = GREATEST(dest.identity_chosen_at, src.identity_chosen_at),
			    custom_tags = ` + mergedCustomTagsSQL + `,
			    updated_at = NOW()
			FROM media_items src
			WHERE dest.content_id = $2 AND src.content_id = $1`},
	{"move media files", `UPDATE media_files SET content_id = $2, updated_at = NOW() WHERE content_id = $1`},
	{"move book info files", `UPDATE book_info_files SET content_id = $2 WHERE content_id = $1`},
	{"move seasons", `UPDATE seasons SET series_id = $2, updated_at = NOW() WHERE series_id = $1`},
	{"move episodes", `UPDATE episodes SET series_id = $2, updated_at = NOW() WHERE series_id = $1`},
	{"merge library memberships", `
			INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at)
			SELECT $2, media_folder_id, MIN(first_seen_at)
			FROM media_item_libraries
			WHERE content_id = $1
			GROUP BY media_folder_id
			ON CONFLICT (content_id, media_folder_id) DO UPDATE
			SET first_seen_at = LEAST(media_item_libraries.first_seen_at, EXCLUDED.first_seen_at)`},
	{"delete source library memberships", `DELETE FROM media_item_libraries WHERE content_id = $1`},
	{"move root claims", `UPDATE media_item_roots SET content_id = $2, last_seen_at = NOW() WHERE content_id = $1`},
	{"move group claims", `UPDATE media_item_groups SET content_id = $2, last_seen_at = NOW() WHERE content_id = $1`},
	{"merge collection items", `
			INSERT INTO library_collection_items (collection_id, media_item_id, position, source_rank, created_at, updated_at)
			SELECT collection_id, $2, MIN(position), MIN(source_rank), MIN(created_at), NOW()
			FROM library_collection_items
			WHERE media_item_id = $1
			GROUP BY collection_id
			ON CONFLICT (collection_id, media_item_id) DO UPDATE
			SET position = LEAST(library_collection_items.position, EXCLUDED.position),
			    source_rank = LEAST(library_collection_items.source_rank, EXCLUDED.source_rank),
			    updated_at = NOW()`},
	{"delete source collection items", `DELETE FROM library_collection_items WHERE media_item_id = $1`},
	{"merge custom overlay items", `
			INSERT INTO custom_overlay_items (content_id, overlay_id, value, rank)
			SELECT $2, overlay_id, value, rank
			FROM custom_overlay_items
			WHERE content_id = $1
			ON CONFLICT (content_id, overlay_id) DO UPDATE
			SET value = COALESCE(custom_overlay_items.value, EXCLUDED.value),
			    rank  = LEAST(custom_overlay_items.rank, EXCLUDED.rank)`},
	{"delete source custom overlay items", `DELETE FROM custom_overlay_items WHERE content_id = $1`},
	{"merge personal collection items", `
			INSERT INTO user_personal_collection_items (user_id, collection_id, media_item_id, sub_item_id, position, added_at)
			SELECT user_id, collection_id, $2, sub_item_id, MIN(position), MIN(added_at)
			FROM user_personal_collection_items
			WHERE media_item_id = $1
			GROUP BY user_id, collection_id, sub_item_id
			ON CONFLICT (user_id, collection_id, media_item_id, sub_item_id) DO UPDATE
			SET position = LEAST(user_personal_collection_items.position, EXCLUDED.position),
			    added_at = LEAST(user_personal_collection_items.added_at, EXCLUDED.added_at)`},
	{"delete source personal collection items", `DELETE FROM user_personal_collection_items WHERE media_item_id = $1`},
	{"merge favorites", `
			INSERT INTO user_favorites (user_id, profile_id, media_item_id, added_at)
			SELECT user_id, profile_id, $2, MIN(added_at)
			FROM user_favorites
			WHERE media_item_id = $1
			GROUP BY user_id, profile_id
			ON CONFLICT (user_id, profile_id, media_item_id) DO UPDATE
			SET added_at = LEAST(user_favorites.added_at, EXCLUDED.added_at)`},
	{"delete source favorites", `DELETE FROM user_favorites WHERE media_item_id = $1`},
	{"merge watchlist", `
			INSERT INTO user_watchlist (user_id, profile_id, media_item_id, added_at)
			SELECT user_id, profile_id, $2, MIN(added_at)
			FROM user_watchlist
			WHERE media_item_id = $1
			GROUP BY user_id, profile_id
			ON CONFLICT (user_id, profile_id, media_item_id) DO UPDATE
			SET added_at = LEAST(user_watchlist.added_at, EXCLUDED.added_at)`},
	{"delete source watchlist", `DELETE FROM user_watchlist WHERE media_item_id = $1`},
	{"merge not interested", `
			INSERT INTO user_not_interested (user_id, profile_id, media_item_id, added_at)
			SELECT user_id, profile_id, $2, MIN(added_at)
			FROM user_not_interested
			WHERE media_item_id = $1
			GROUP BY user_id, profile_id
			ON CONFLICT (user_id, profile_id, media_item_id) DO UPDATE
			SET added_at = LEAST(user_not_interested.added_at, EXCLUDED.added_at)`},
	{"delete source not interested", `DELETE FROM user_not_interested WHERE media_item_id = $1`},
	{"merge title allowances", `
			INSERT INTO profile_title_allowances (user_id, profile_id, content_id, created_at)
			SELECT user_id, profile_id, $2, MIN(created_at)
			FROM profile_title_allowances
			WHERE content_id = $1
			GROUP BY user_id, profile_id
			ON CONFLICT (user_id, profile_id, content_id) DO NOTHING`},
	{"delete source title allowances", `DELETE FROM profile_title_allowances WHERE content_id = $1`},
	{"merge ratings", `
			INSERT INTO user_ratings (user_id, profile_id, media_item_id, rating, rated_at)
			SELECT DISTINCT ON (user_id, profile_id) user_id, profile_id, $2, rating, rated_at
			FROM user_ratings
			WHERE media_item_id = $1
			ORDER BY user_id, profile_id, rated_at DESC
			ON CONFLICT (user_id, profile_id, media_item_id) DO UPDATE
			SET rating = CASE WHEN EXCLUDED.rated_at >= user_ratings.rated_at THEN EXCLUDED.rating ELSE user_ratings.rating END,
			    rated_at = GREATEST(user_ratings.rated_at, EXCLUDED.rated_at)`},
	{"delete source ratings", `DELETE FROM user_ratings WHERE media_item_id = $1`},
	{"merge ebook reader progress", `
			INSERT INTO ebook_reader_progress (
				user_id, profile_id, content_id, file_id, location, progress, updated_at
			)
			SELECT user_id, profile_id, $2, file_id, location, progress, updated_at
			FROM ebook_reader_progress
			WHERE content_id = $1
			ON CONFLICT (user_id, profile_id, content_id) DO UPDATE
			SET file_id = CASE WHEN EXCLUDED.updated_at >= ebook_reader_progress.updated_at THEN EXCLUDED.file_id ELSE ebook_reader_progress.file_id END,
			    location = CASE WHEN EXCLUDED.updated_at >= ebook_reader_progress.updated_at THEN EXCLUDED.location ELSE ebook_reader_progress.location END,
			    progress = CASE WHEN EXCLUDED.updated_at >= ebook_reader_progress.updated_at THEN EXCLUDED.progress ELSE ebook_reader_progress.progress END,
			    updated_at = GREATEST(ebook_reader_progress.updated_at, EXCLUDED.updated_at)`},
	{"delete source ebook reader progress", `DELETE FROM ebook_reader_progress WHERE content_id = $1`},
	{"move ebook reader annotations", `UPDATE ebook_reader_annotations SET content_id = $2 WHERE content_id = $1`},
	{"delete duplicate home item dismissals", `
			DELETE FROM user_home_item_dismissals src
			USING user_home_item_dismissals dest
			WHERE src.media_item_id = $1
			  AND dest.media_item_id = $2
			  AND dest.user_id = src.user_id
			  AND dest.profile_id = src.profile_id
			  AND dest.surface = src.surface`},
	{"move home item dismissals", `UPDATE user_home_item_dismissals SET media_item_id = $2 WHERE media_item_id = $1`},
	{"remap home item dismissals series", `UPDATE user_home_item_dismissals SET series_id = $2 WHERE series_id = $1`},
	{"delete duplicate audio preferences", `
			DELETE FROM user_audio_preferences src
			USING user_audio_preferences dest
			WHERE src.series_id = $1
			  AND dest.series_id = $2
			  AND dest.user_id = src.user_id
			  AND dest.profile_id = src.profile_id`},
	{"move audio preferences", `UPDATE user_audio_preferences SET series_id = $2 WHERE series_id = $1`},
	{"delete duplicate subtitle preferences", `
			DELETE FROM user_subtitle_preferences src
			USING user_subtitle_preferences dest
			WHERE src.series_id = $1
			  AND dest.series_id = $2
			  AND dest.user_id = src.user_id
			  AND dest.profile_id = src.profile_id`},
	{"move subtitle preferences", `UPDATE user_subtitle_preferences SET series_id = $2 WHERE series_id = $1`},
	{"delete duplicate series playback preferences", `
			DELETE FROM user_series_playback_preferences src
			USING user_series_playback_preferences dest
			WHERE src.series_id = $1
			  AND dest.series_id = $2
			  AND dest.user_id = src.user_id
			  AND dest.profile_id = src.profile_id`},
	{"move series playback preferences", `UPDATE user_series_playback_preferences SET series_id = $2 WHERE series_id = $1`},
	{"move webhook sync item state", `UPDATE webhook_sync_item_state SET media_item_id = $2, updated_at = NOW() WHERE media_item_id = $1`},
	{"move watch together rooms selected", `UPDATE watch_together_rooms SET selected_content_id = $2 WHERE selected_content_id = $1`},
	{"move watch together suggestions", `UPDATE watch_together_suggestions SET content_id = $2 WHERE content_id = $1`},
	{"move user downloads", `UPDATE user_downloads SET media_item_id = $2 WHERE media_item_id = $1`},
	{"merge embeddings", `
			INSERT INTO media_item_embeddings (media_item_id, embedding, model, canonical_text, created_at, updated_at)
			SELECT $2, embedding, model, canonical_text, created_at, updated_at
			FROM media_item_embeddings
			WHERE media_item_id = $1
			ON CONFLICT (media_item_id) DO NOTHING`},
	{"delete source embeddings", `DELETE FROM media_item_embeddings WHERE media_item_id = $1`},
	{"merge item localizations", `
			INSERT INTO media_item_localizations (
				content_id, language, title, sort_title, overview, overview_source, tagline, tagline_source,
				poster_path, poster_source_path, poster_thumbhash,
				backdrop_path, backdrop_source_path, backdrop_thumbhash,
				logo_path, logo_source_path, created_at, updated_at
			)
			SELECT $2, language, title, sort_title, overview, overview_source, tagline, tagline_source,
			       poster_path, poster_source_path, poster_thumbhash,
				backdrop_path, backdrop_source_path, backdrop_thumbhash,
				logo_path, logo_source_path, created_at, NOW()
			FROM media_item_localizations
			WHERE content_id = $1
			-- A refresh stores titles in every language, so the target usually has
			-- a row that holds nothing else. It takes what it lacks from the source.
			ON CONFLICT (content_id, language) DO UPDATE SET
				title = COALESCE(NULLIF(media_item_localizations.title, ''), EXCLUDED.title),
				sort_title = CASE WHEN COALESCE(media_item_localizations.title, '') = ''
					THEN EXCLUDED.sort_title ELSE media_item_localizations.sort_title END,
				overview = COALESCE(NULLIF(media_item_localizations.overview, ''), EXCLUDED.overview),
				overview_source = CASE WHEN COALESCE(media_item_localizations.overview, '') = ''
					THEN EXCLUDED.overview_source ELSE media_item_localizations.overview_source END,
				tagline = COALESCE(NULLIF(media_item_localizations.tagline, ''), EXCLUDED.tagline),
				tagline_source = CASE WHEN COALESCE(media_item_localizations.tagline, '') = ''
					THEN EXCLUDED.tagline_source ELSE media_item_localizations.tagline_source END,
				poster_path = COALESCE(NULLIF(media_item_localizations.poster_path, ''), EXCLUDED.poster_path),
				poster_source_path = CASE WHEN COALESCE(media_item_localizations.poster_path, '') = ''
					THEN EXCLUDED.poster_source_path ELSE media_item_localizations.poster_source_path END,
				poster_thumbhash = CASE WHEN COALESCE(media_item_localizations.poster_path, '') = ''
					THEN EXCLUDED.poster_thumbhash ELSE media_item_localizations.poster_thumbhash END,
				backdrop_path = COALESCE(NULLIF(media_item_localizations.backdrop_path, ''), EXCLUDED.backdrop_path),
				backdrop_source_path = CASE WHEN COALESCE(media_item_localizations.backdrop_path, '') = ''
					THEN EXCLUDED.backdrop_source_path ELSE media_item_localizations.backdrop_source_path END,
				backdrop_thumbhash = CASE WHEN COALESCE(media_item_localizations.backdrop_path, '') = ''
					THEN EXCLUDED.backdrop_thumbhash ELSE media_item_localizations.backdrop_thumbhash END,
				logo_path = COALESCE(NULLIF(media_item_localizations.logo_path, ''), EXCLUDED.logo_path),
				logo_source_path = CASE WHEN COALESCE(media_item_localizations.logo_path, '') = ''
					THEN EXCLUDED.logo_source_path ELSE media_item_localizations.logo_source_path END`},
	{"delete source localizations", `DELETE FROM media_item_localizations WHERE content_id = $1`},
	{"dedupe people", `
			DELETE FROM item_people src
			USING item_people dest
			WHERE src.content_id = $1
			  AND dest.content_id = $2
			  AND dest.person_id = src.person_id
			  AND dest.kind = src.kind
			  AND dest.character = src.character`},
	{"move people", `UPDATE item_people SET content_id = $2 WHERE content_id = $1`},
	{"merge refresh debt", `
			INSERT INTO metadata_refresh_debt (
				target_type, content_id, priority, reason_mask, next_refresh_at,
				claimed_at, lease_expires_at, last_attempt_at, last_success_at,
				attempt_count, last_error, updated_at, match_folder_id, match_request_id
			)
			SELECT target_type, $2, priority, reason_mask, next_refresh_at,
			       claimed_at, lease_expires_at, last_attempt_at, last_success_at,
			       attempt_count, last_error, updated_at, match_folder_id, match_request_id
			FROM metadata_refresh_debt
			WHERE target_type = 'item' AND content_id = $1
			ON CONFLICT (target_type, content_id) DO UPDATE
			SET match_folder_id = COALESCE(EXCLUDED.match_folder_id, metadata_refresh_debt.match_folder_id),
			    match_request_id = COALESCE(EXCLUDED.match_request_id, metadata_refresh_debt.match_request_id),
			    priority = GREATEST(metadata_refresh_debt.priority, EXCLUDED.priority),
			    reason_mask = metadata_refresh_debt.reason_mask | EXCLUDED.reason_mask,
			    next_refresh_at = LEAST(metadata_refresh_debt.next_refresh_at, EXCLUDED.next_refresh_at),
			    attempt_count = GREATEST(metadata_refresh_debt.attempt_count, EXCLUDED.attempt_count),
			    last_error = COALESCE(NULLIF(metadata_refresh_debt.last_error, ''), EXCLUDED.last_error),
			    updated_at = NOW()`},
	{"delete source refresh debt", `DELETE FROM metadata_refresh_debt WHERE target_type = 'item' AND content_id = $1`},
	{"merge stale media ids", `
			INSERT INTO stale_media_ids (content_id, provider, provider_id, first_seen_at, last_seen_at)
			SELECT $2, provider, provider_id, first_seen_at, last_seen_at
			FROM stale_media_ids
			WHERE content_id = $1
			ON CONFLICT (content_id, provider, provider_id) DO UPDATE
			SET first_seen_at = LEAST(stale_media_ids.first_seen_at, EXCLUDED.first_seen_at),
			    last_seen_at = GREATEST(stale_media_ids.last_seen_at, EXCLUDED.last_seen_at)`},
	{"delete source stale media ids", `DELETE FROM stale_media_ids WHERE content_id = $1`},
	// Locked in the order a provider sync locks them, so the two cannot deadlock,
	// and in one statement, so a play added meanwhile is not locked out of order.
	{"move watch provider history exports", `
			WITH locked AS (
				SELECT id FROM watch_provider_history_exports
				WHERE media_item_id = $1
				ORDER BY connection_id, history_id
				FOR NO KEY UPDATE
			)
			UPDATE watch_provider_history_exports e SET media_item_id = $2, updated_at = NOW()
			FROM locked WHERE e.id = locked.id`},
	// updated_at stays: it dates the play, and it is a delivery's lease token.
	{"move watch provider scrobble sessions", `UPDATE watch_provider_scrobble_sessions SET media_item_id = $2 WHERE media_item_id = $1`},
	{"merge watch provider list items by provider key", `
			UPDATE watch_provider_list_items dest
			SET remote_present = dest.remote_present OR src.remote_present,
			    local_present = dest.local_present OR src.local_present,
			    last_seen_remote_at = GREATEST(dest.last_seen_remote_at, src.last_seen_remote_at),
			    last_seen_local_at = GREATEST(dest.last_seen_local_at, src.last_seen_local_at),
			    last_exported_at = GREATEST(dest.last_exported_at, src.last_exported_at),
			    last_error = COALESCE(NULLIF(dest.last_error, ''), src.last_error),
			    updated_at = NOW()
			FROM watch_provider_list_items src
			WHERE src.media_item_id = $1
			  AND dest.media_item_id = $2
			  AND src.connection_id = dest.connection_id
			  AND src.list_kind = dest.list_kind
			  AND src.provider_item_key <> ''
			  AND src.provider_item_key = dest.provider_item_key`},
	{"merge watch provider list items by connection", `
			UPDATE watch_provider_list_items dest
			SET provider_item_key = CASE
			        WHEN dest.provider_item_key = '' THEN src.provider_item_key
			        ELSE dest.provider_item_key
			    END,
			    kind = COALESCE(NULLIF(dest.kind, ''), src.kind),
			    title = COALESCE(NULLIF(dest.title, ''), src.title),
			    year = CASE WHEN dest.year = 0 THEN src.year ELSE dest.year END,
			    remote_present = dest.remote_present OR src.remote_present,
			    local_present = dest.local_present OR src.local_present,
			    last_seen_remote_at = GREATEST(dest.last_seen_remote_at, src.last_seen_remote_at),
			    last_seen_local_at = GREATEST(dest.last_seen_local_at, src.last_seen_local_at),
			    last_exported_at = GREATEST(dest.last_exported_at, src.last_exported_at),
			    last_error = COALESCE(NULLIF(dest.last_error, ''), src.last_error),
			    updated_at = NOW()
			FROM watch_provider_list_items src
			WHERE src.media_item_id = $1
			  AND dest.media_item_id = $2
			  AND src.connection_id = dest.connection_id
			  AND src.list_kind = dest.list_kind`},
	{"delete duplicate watch provider list items", `
			DELETE FROM watch_provider_list_items src
			USING watch_provider_list_items dest
			WHERE src.media_item_id = $1
			  AND dest.media_item_id = $2
			  AND src.connection_id = dest.connection_id
			  AND src.list_kind = dest.list_kind
			  AND (src.provider_item_key = dest.provider_item_key OR dest.media_item_id = $2)`},
	{"move remaining watch provider list items", `UPDATE watch_provider_list_items SET media_item_id = $2, updated_at = NOW() WHERE media_item_id = $1`},
	// The agreed rating follows the ratings it describes. When both items carry
	// one, the canonical row wins. A moved row is unconfirmed until the next read
	// finds the rating again, so the move can never read as a provider removal.
	{"merge watch provider rating items", `
			INSERT INTO watch_provider_rating_items (connection_id, provider_account_id, media_item_id, kind, provider_item_key, synced_rating, remote_seen, updated_at)
			SELECT connection_id, provider_account_id, $2, kind, '', synced_rating, false, NOW()
			FROM watch_provider_rating_items
			WHERE media_item_id = $1
			ON CONFLICT (connection_id, media_item_id) DO NOTHING`},
	{"delete source watch provider rating items", `DELETE FROM watch_provider_rating_items WHERE media_item_id = $1`},
	// A drop follows its series; the later drop wins when both carry one.
	{"merge dropped series", `
			INSERT INTO user_dropped_series (user_id, profile_id, series_id, dropped_at)
			SELECT user_id, profile_id, $2, dropped_at
			FROM user_dropped_series
			WHERE series_id = $1
			ON CONFLICT (user_id, profile_id, series_id) DO UPDATE
			SET dropped_at = GREATEST(user_dropped_series.dropped_at, EXCLUDED.dropped_at)`},
	{"delete source dropped series", `DELETE FROM user_dropped_series WHERE series_id = $1`},
	// A notification mute follows its series; the earlier mute's time is kept.
	{"merge notification mutes", `
			INSERT INTO profile_series_notification_mutes (user_id, profile_id, series_id, muted_at)
			SELECT user_id, profile_id, $2, muted_at
			FROM profile_series_notification_mutes
			WHERE series_id = $1
			ON CONFLICT (user_id, profile_id, series_id) DO UPDATE
			SET muted_at = LEAST(profile_series_notification_mutes.muted_at, EXCLUDED.muted_at)`},
	{"delete source notification mutes", `DELETE FROM profile_series_notification_mutes WHERE series_id = $1`},
	{"merge watch provider dropped items", `
			INSERT INTO watch_provider_dropped_items (connection_id, provider_account_id, series_id, provider_item_key, remote_seen, updated_at)
			SELECT connection_id, provider_account_id, $2, '', false, NOW()
			FROM watch_provider_dropped_items
			WHERE series_id = $1
			ON CONFLICT (connection_id, series_id) DO NOTHING`},
	{"delete source watch provider dropped items", `DELETE FROM watch_provider_dropped_items WHERE series_id = $1`},
}

// These rows have no foreign key to the item. Move them after the session
// log, in the same lock order as a profile removing the title from History.
var mediaItemHistoryMergeSteps = []mediaItemMergeStep{
	{"merge hidden history", `
			INSERT INTO user_history_hidden_items (user_id, profile_id, media_item_id, hidden_before, removed_before, updated_at)
			SELECT user_id, profile_id, $2, MAX(hidden_before), '-infinity', MAX(updated_at)
			FROM user_history_hidden_items
			WHERE media_item_id = $1
			GROUP BY user_id, profile_id
			ON CONFLICT (user_id, profile_id, media_item_id) DO UPDATE
			SET hidden_before = GREATEST(user_history_hidden_items.hidden_before, EXCLUDED.hidden_before),
			    removed_before = COALESCE(user_history_hidden_items.removed_before, user_history_hidden_items.hidden_before),
			    updated_at = GREATEST(user_history_hidden_items.updated_at, EXCLUDED.updated_at)`},
	{"delete source hidden history", `DELETE FROM user_history_hidden_items WHERE media_item_id = $1`},
	{"move history", `UPDATE user_watch_history SET media_item_id = $2 WHERE media_item_id = $1`},
	{"merge progress", `
			INSERT INTO user_watch_progress (
				user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed,
				updated_at, last_file_id, last_resolution, last_hdr, last_codec_video, last_edition_key, last_file_position_seconds
			)
			SELECT user_id, profile_id, $2, position_seconds, duration_seconds, completed,
			       updated_at, last_file_id, last_resolution, last_hdr, last_codec_video, last_edition_key, last_file_position_seconds
			FROM user_watch_progress
			WHERE media_item_id = $1
			ON CONFLICT (user_id, profile_id, media_item_id) DO UPDATE
			SET position_seconds = CASE WHEN EXCLUDED.updated_at >= user_watch_progress.updated_at THEN EXCLUDED.position_seconds ELSE user_watch_progress.position_seconds END,
			    duration_seconds = GREATEST(user_watch_progress.duration_seconds, EXCLUDED.duration_seconds),
			    completed = user_watch_progress.completed OR EXCLUDED.completed,
			    updated_at = GREATEST(user_watch_progress.updated_at, EXCLUDED.updated_at),
			    last_file_id = CASE WHEN EXCLUDED.updated_at >= user_watch_progress.updated_at THEN EXCLUDED.last_file_id ELSE user_watch_progress.last_file_id END,
			    last_resolution = CASE WHEN EXCLUDED.updated_at >= user_watch_progress.updated_at THEN EXCLUDED.last_resolution ELSE user_watch_progress.last_resolution END,
			    last_hdr = CASE WHEN EXCLUDED.updated_at >= user_watch_progress.updated_at THEN EXCLUDED.last_hdr ELSE user_watch_progress.last_hdr END,
			    last_codec_video = CASE WHEN EXCLUDED.updated_at >= user_watch_progress.updated_at THEN EXCLUDED.last_codec_video ELSE user_watch_progress.last_codec_video END,
			    last_edition_key = CASE WHEN EXCLUDED.updated_at >= user_watch_progress.updated_at THEN EXCLUDED.last_edition_key ELSE user_watch_progress.last_edition_key END,
			    last_file_position_seconds = CASE WHEN EXCLUDED.updated_at >= user_watch_progress.updated_at THEN EXCLUDED.last_file_position_seconds ELSE user_watch_progress.last_file_position_seconds END`},
	{"delete source progress", `DELETE FROM user_watch_progress WHERE media_item_id = $1`},
}

// canonicalizeMediaItemReferencesTx requires READ COMMITTED so the final
// playback update sees stops recorded since the two items were locked.
func canonicalizeMediaItemReferencesTx(ctx context.Context, tx pgx.Tx, sourceID, canonicalID string) error {
	if sourceID == "" || canonicalID == "" || sourceID == canonicalID {
		return nil
	}
	if err := ensureSeriesCanMove(ctx, tx, sourceID, canonicalID); err != nil {
		return err
	}
	run := func(steps []mediaItemMergeStep) error {
		for _, step := range steps {
			if _, err := tx.Exec(ctx, step.sql, mergeStepArgs(step.sql, sourceID, canonicalID)...); err != nil {
				return fmt.Errorf("%s: %w", step.name, err)
			}
		}
		return nil
	}
	if err := run(mediaItemMergeSteps); err != nil {
		return err
	}
	if _, err := reattribute.MoveDownloadTitles(ctx, tx, []string{sourceID}, []string{canonicalID}); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM media_items WHERE content_id = $1`, sourceID); err != nil {
		return fmt.Errorf("delete duplicate media item %s: %w", sourceID, err)
	}
	// Neither the session log nor the cutoff references the item by foreign
	// key. A fresh statement after the delete also sees stops committed during
	// the merge. Keep the source cutoff until those sessions have moved.
	if _, err := reattribute.MovePlaybackHistory(ctx, tx, []string{sourceID}, []string{canonicalID}, nil); err != nil {
		return err
	}
	return run(mediaItemHistoryMergeSteps)
}

func ensureSeriesCanMove(ctx context.Context, tx pgx.Tx, sourceID, canonicalID string) error {
	var sourceType string
	if err := tx.QueryRow(ctx, `SELECT type FROM media_items WHERE content_id = $1`, sourceID).Scan(&sourceType); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("source media item %s not found", sourceID)
		}
		return fmt.Errorf("loading source item type: %w", err)
	}
	if sourceType != "series" {
		return nil
	}
	var conflictCount int
	if err := tx.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM seasons src
		JOIN seasons dest
		  ON dest.series_id = $2
		 AND dest.season_number = src.season_number
		WHERE src.series_id = $1
	`, sourceID, canonicalID).Scan(&conflictCount); err != nil {
		return fmt.Errorf("checking duplicate season conflicts: %w", err)
	}
	if conflictCount > 0 {
		return fmt.Errorf("series %s has %d season conflicts with canonical series %s", sourceID, conflictCount, canonicalID)
	}
	return nil
}
