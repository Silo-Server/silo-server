package catalog

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/bookid"
	"github.com/Silo-Server/silo-server/internal/models"
)

var (
	// ErrMediaItemProviderIDNotFound is returned when no provider IDs exist for
	// a given content item.
	ErrMediaItemProviderIDNotFound = errors.New("media item provider ids not found")
)

// ProviderIDRepository persists durable provider IDs for media items.
type ProviderIDRepository struct {
	pool *pgxpool.Pool
}

// NewProviderIDRepository creates a new provider ID repository backed by the
// given pool.
func NewProviderIDRepository(pool *pgxpool.Pool) *ProviderIDRepository {
	return &ProviderIDRepository{pool: pool}
}

// sameTMDBID reports whether a stored TMDB identifier denotes the same title as
// the numeric id we are attaching.
//
// TMDB's own URLs carry the id in "id-slug" form (/tv/1931-disney-s-adventures-
// of-the-gummi-bears), and enough of that form has reached media_items.tmdb_id
// that a plain string comparison rejects perfectly good matches — the presence
// lookup then fails to backfill, and the client cannot tell that a title is
// already in the library, so it offers to request something you own.
//
// The numeric prefix IS the id, so compare on that. Anything without one is not
// a TMDB id and is left to fail the comparison as before.
func sameTMDBID(stored, want string) bool {
	return NormalizeTMDBID(stored) == NormalizeTMDBID(want)
}

// NormalizeTMDBID reduces "1931-some-slug" to "1931" and leaves anything that
// does not start with digits untouched. Exported because every surface that
// hands a stored TMDB id to a client has to strip the slug first.
func NormalizeTMDBID(value string) string {
	trimmed := strings.TrimSpace(value)
	end := 0
	for end < len(trimmed) && trimmed[end] >= '0' && trimmed[end] <= '9' {
		end++
	}
	if end == 0 {
		return trimmed
	}
	// Only "digits" or "digits-anything" are an id; "12ab" is not.
	if end < len(trimmed) && trimmed[end] != '-' {
		return trimmed
	}
	return trimmed[:end]
}

func (r *ProviderIDRepository) AttachTMDBID(ctx context.Context, contentID, itemType string, tmdbID int) error {
	contentID = strings.TrimSpace(contentID)
	itemType = strings.TrimSpace(itemType)
	if contentID == "" {
		return fmt.Errorf("content_id is required")
	}
	if itemType == "" {
		return fmt.Errorf("item_type is required")
	}
	if tmdbID <= 0 {
		return fmt.Errorf("tmdb_id must be positive")
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin attach tmdb transaction: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	tmdbText := strconv.Itoa(tmdbID)
	var existingType, existingTMDBID string
	if err := tx.QueryRow(ctx, `
		SELECT type, COALESCE(tmdb_id, '')
		FROM media_items
		WHERE content_id = $1
		FOR UPDATE
	`, contentID).Scan(&existingType, &existingTMDBID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("loading media item for tmdb attach: content not found")
		}
		return fmt.Errorf("loading media item for tmdb attach: %w", err)
	}
	if existingType != itemType {
		return fmt.Errorf("media item type mismatch: got %q, want %q", existingType, itemType)
	}
	if existingTMDBID != "" && !sameTMDBID(existingTMDBID, tmdbText) {
		return fmt.Errorf("media item tmdb id conflict: got %q, want %q", existingTMDBID, tmdbText)
	}

	var existingProviderTMDBID string
	err = tx.QueryRow(ctx, `
		SELECT provider_id
		FROM media_item_provider_ids
		WHERE content_id = $1 AND provider = 'tmdb'
		FOR UPDATE
	`, contentID).Scan(&existingProviderTMDBID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("loading media item tmdb provider id: %w", err)
	}
	if existingProviderTMDBID != "" && !sameTMDBID(existingProviderTMDBID, tmdbText) {
		return fmt.Errorf("media item tmdb provider id conflict: got %q, want %q", existingProviderTMDBID, tmdbText)
	}

	var existingOwnerContentID string
	ownerQuery := `
		SELECT content_id
		FROM media_items
		WHERE tmdb_id >= $2
		  AND type = $1
		  AND content_id <> $3
		  AND (tmdb_id = $2 OR tmdb_id LIKE $2 || '-%')
		LIMIT 1
	`
	ownerArgs := []any{itemType, tmdbText, contentID}
	// Bound ordinary slug candidates with the existing tmdb_id index. A run of
	// nines has no same-width numeric successor, so that rare boundary uses the
	// lower-bounded predicate above rather than an empty lexical range.
	tmdbUpper := strconv.FormatUint(uint64(tmdbID)+1, 10)
	if len(tmdbUpper) == len(tmdbText) {
		ownerQuery = `
			SELECT content_id
			FROM media_items
			WHERE tmdb_id >= $1
			  AND tmdb_id < $2
			  AND type = $3
			  AND content_id <> $4
			  AND (tmdb_id = $1 OR tmdb_id LIKE $1 || '-%')
			LIMIT 1
		`
		ownerArgs = []any{tmdbText, tmdbUpper, itemType, contentID}
	}
	err = tx.QueryRow(ctx, ownerQuery, ownerArgs...).Scan(&existingOwnerContentID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("checking tmdb id owner: %w", err)
	}
	if existingOwnerContentID != "" {
		return fmt.Errorf("tmdb id %q already belongs to content_id %q", tmdbText, existingOwnerContentID)
	}

	if _, err := tx.Exec(ctx, `
		UPDATE media_items
		SET tmdb_id = $1,
		    updated_at = NOW()
		WHERE content_id = $2
		  AND type = $3
	`, tmdbText, contentID, itemType); err != nil {
		return fmt.Errorf("updating media item tmdb id: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO media_item_provider_ids (content_id, item_type, provider, provider_id, created_at, updated_at)
		VALUES ($1, $2, 'tmdb', $3, NOW(), NOW())
		ON CONFLICT (content_id, provider) DO UPDATE
		SET item_type = EXCLUDED.item_type,
		    provider_id = EXCLUDED.provider_id,
		    updated_at = NOW()
	`, contentID, itemType, tmdbText); err != nil {
		return fmt.Errorf("upserting media item tmdb provider id: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit attach tmdb transaction: %w", err)
	}
	return nil
}

const providerIDColumns = `content_id, item_type, provider, provider_id, created_at, updated_at`

// excludedProviderIDs lists providers that ReplaceByContentID does NOT manage:
// it neither persists nor deletes them. Two kinds live here:
//   - ephemeral, query-only inputs (metadb, _filepath, oshash) that must never
//     be written as durable rows; and
//   - Silo-internal identity anchors (manga_series) stamped directly by the
//     scanner to keep manga re-scans idempotent. Replace must leave these rows
//     intact — otherwise the first manga enrichment (which calls
//     ReplaceByContentID with only the external IDs) would delete the
//     manga_series anchor, and the next scan would mint a duplicate series and
//     lose the enriched metadata.
var excludedProviderIDs = map[string]struct{}{
	"metadb":       {},
	"_filepath":    {},
	"oshash":       {},
	"manga_series": {},
}

// unmanagedProviderIDList returns excludedProviderIDs as a lowercased, sorted
// slice for binding into the Replace DELETE so those rows are preserved.
func unmanagedProviderIDList() []string {
	out := make([]string, 0, len(excludedProviderIDs))
	for p := range excludedProviderIDs {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

var preferredProviderIDOrder = map[string]int{
	"tmdb": 0,
	"tvdb": 1,
	"imdb": 2,
}

// NormalizeDurableProviderIDs returns the exact pairs used by owner lookup,
// including canonical ISBNs and excluding query inputs and scanner anchors.
func NormalizeDurableProviderIDs(providerIDs map[string]string) []models.MediaItemProviderID {
	if len(providerIDs) == 0 {
		return nil
	}

	entries := make([]models.MediaItemProviderID, 0, len(providerIDs))
	for provider, providerID := range providerIDs {
		provider = strings.TrimSpace(provider)
		providerID = strings.TrimSpace(providerID)
		if provider == "" || providerID == "" {
			continue
		}
		if _, excluded := excludedProviderIDs[strings.ToLower(provider)]; excluded {
			continue
		}
		entries = append(entries, models.MediaItemProviderID{
			Provider:   provider,
			ProviderID: bookid.CanonicalProviderID(provider, providerID),
		})
	}

	sort.Slice(entries, func(i, j int) bool {
		left, right := strings.ToLower(entries[i].Provider), strings.ToLower(entries[j].Provider)
		leftRank, leftOK := preferredProviderIDOrder[left]
		rightRank, rightOK := preferredProviderIDOrder[right]
		switch {
		case leftOK && rightOK && leftRank != rightRank:
			return leftRank < rightRank
		case leftOK != rightOK:
			return leftOK
		case left != right:
			return left < right
		default:
			return entries[i].ProviderID < entries[j].ProviderID
		}
	})

	return entries
}

func scanProviderID(row pgx.Row) (*models.MediaItemProviderID, error) {
	var id models.MediaItemProviderID
	if err := row.Scan(
		&id.ContentID,
		&id.ItemType,
		&id.Provider,
		&id.ProviderID,
		&id.CreatedAt,
		&id.UpdatedAt,
	); err != nil {
		return nil, fmt.Errorf("scanning media item provider id: %w", err)
	}
	return &id, nil
}

func scanProviderIDs(rows pgx.Rows) ([]*models.MediaItemProviderID, error) {
	var ids []*models.MediaItemProviderID
	for rows.Next() {
		var id models.MediaItemProviderID
		if err := rows.Scan(
			&id.ContentID,
			&id.ItemType,
			&id.Provider,
			&id.ProviderID,
			&id.CreatedAt,
			&id.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scanning media item provider id row: %w", err)
		}
		ids = append(ids, &id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating media item provider id rows: %w", err)
	}
	if ids == nil {
		ids = []*models.MediaItemProviderID{}
	}
	return ids, nil
}

// GetByContentID loads all durable provider IDs for the given media item.
func (r *ProviderIDRepository) GetByContentID(ctx context.Context, contentID string) ([]*models.MediaItemProviderID, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT `+providerIDColumns+`
		FROM media_item_provider_ids
		WHERE content_id = $1
		ORDER BY
			CASE LOWER(provider)
				WHEN 'tmdb' THEN 0
				WHEN 'tvdb' THEN 1
				WHEN 'imdb' THEN 2
				ELSE 3
			END,
			LOWER(provider) ASC,
			provider_id ASC
	`, contentID)
	if err != nil {
		return nil, fmt.Errorf("getting provider IDs by content_id: %w", err)
	}
	defer rows.Close()
	return scanProviderIDs(rows)
}

// ExternalProviderIDs returns the item's durable IDs that providers can use
// for lookup. Scanner anchors, query inputs and book work claims stay local.
func ExternalProviderIDs(itemType string, rows []*models.MediaItemProviderID) map[string]string {
	ids := make(map[string]string, len(rows))
	for _, row := range rows {
		if row == nil || row.ItemType != itemType {
			continue
		}
		provider, value := strings.TrimSpace(row.Provider), strings.TrimSpace(row.ProviderID)
		key := strings.ToLower(provider)
		if _, excluded := excludedProviderIDs[key]; excluded || key == "" || key == "manga-series" || value == "" {
			continue
		}
		if (itemType == detailTypeEbook || itemType == mediaScopeManga) && bookid.IsASINProvider(key) {
			continue
		}
		// Lookup keys are lowercase, but a plugin reads its own capability ID
		// with its original spelling. An exact key wins over a folded alias.
		if _, canonical := preferredProviderIDOrder[key]; !canonical {
			ids[provider] = value
		}
		if provider == key || ids[key] == "" {
			ids[key] = value
		}
	}
	editionIDs, _ := bookid.SplitWorkIDs(itemType, ids)
	return editionIDs
}

// GetByContentIDs fetches provider IDs for many content items in one query,
// grouped by content_id (IDs with no rows are absent). Replaces per-item
// GetByContentID loops on the enrichment claim path.
func (r *ProviderIDRepository) GetByContentIDs(ctx context.Context, contentIDs []string) (map[string][]*models.MediaItemProviderID, error) {
	out := make(map[string][]*models.MediaItemProviderID, len(contentIDs))
	if len(contentIDs) == 0 {
		return out, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT `+providerIDColumns+`
		FROM media_item_provider_ids
		WHERE content_id = ANY($1)
		ORDER BY content_id,
			CASE LOWER(provider)
				WHEN 'tmdb' THEN 0
				WHEN 'tvdb' THEN 1
				WHEN 'imdb' THEN 2
				ELSE 3
			END,
			LOWER(provider) ASC,
			provider_id ASC
	`, contentIDs)
	if err != nil {
		return nil, fmt.Errorf("getting provider IDs by content_ids: %w", err)
	}
	defer rows.Close()
	all, err := scanProviderIDs(rows)
	if err != nil {
		return nil, err
	}
	for _, pid := range all {
		out[pid.ContentID] = append(out[pid.ContentID], pid)
	}
	return out, nil
}

// ReplaceByContentID replaces the durable provider IDs it manages for a content
// item, leaving unmanaged providers (excludedProviderIDs, e.g. the scanner's
// manga_series identity anchor) intact.
func (r *ProviderIDRepository) ReplaceByContentID(ctx context.Context, contentID string, providerIDs map[string]string) error {
	return r.inItemLockedTx(ctx, contentID, func(tx pgx.Tx, itemType string) error {
		return r.ReplaceByContentIDTx(ctx, tx, contentID, itemType, providerIDs)
	})
}

// inItemLockedTx runs write in a transaction holding the item's row lock and
// commits it. write gets the item's type.
func (r *ProviderIDRepository) inItemLockedTx(ctx context.Context, contentID string, write func(tx pgx.Tx, itemType string) error) error {
	if strings.TrimSpace(contentID) == "" {
		return fmt.Errorf("content_id is required")
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin provider id replace transaction: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	// Lock the item before its provider rows, as an admin's ID edit does. A
	// replace that deleted the rows first would wait on the edit's item lock
	// for its inserts while the edit waits on the deleted rows: a deadlock.
	var itemType string
	if err := tx.QueryRow(ctx, `SELECT type FROM media_items WHERE content_id = $1 FOR NO KEY UPDATE`, contentID).Scan(&itemType); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("loading item type for %s: content not found", contentID)
		}
		return fmt.Errorf("loading item type for %s: %w", contentID, err)
	}

	if err := write(tx, itemType); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit provider id replace transaction: %w", err)
	}
	return nil
}

// ReplaceByContentIDTx replaces durable provider IDs using the caller's transaction.
func (r *ProviderIDRepository) ReplaceByContentIDTx(
	ctx context.Context,
	tx pgx.Tx,
	contentID string,
	itemType string,
	providerIDs map[string]string,
) error {
	if strings.TrimSpace(contentID) == "" {
		return fmt.Errorf("content_id is required")
	}
	itemType = strings.TrimSpace(itemType)
	if itemType == "" {
		return fmt.Errorf("item_type is required")
	}
	return replaceDurableProviderIDsTx(ctx, tx, contentID, itemType, durableEditionIDs(itemType, providerIDs))
}

// durableEditionIDs returns the entries of providerIDs that ReplaceByContentIDTx
// stores for an item of itemType. A book's work-level keys are claims
// (media_item_work_ids), never durable IDs; the table's CHECK rejects them.
func durableEditionIDs(itemType string, providerIDs map[string]string) []models.MediaItemProviderID {
	editionIDs, _ := bookid.SplitWorkIDs(itemType, providerIDs)
	return NormalizeDurableProviderIDs(editionIDs)
}

// replaceDurableProviderIDsTx replaces the item's managed provider ID rows with
// entries in one statement (replaceDurableProviderIDsSQL).
func replaceDurableProviderIDsTx(
	ctx context.Context,
	tx pgx.Tx,
	contentID string,
	itemType string,
	entries []models.MediaItemProviderID,
) error {
	providers := make([]string, len(entries))
	values := make([]string, len(entries))
	for i, entry := range entries {
		providers[i] = entry.Provider
		values[i] = entry.ProviderID
	}
	if _, err := tx.Exec(ctx, replaceDurableProviderIDsSQL,
		contentID, itemType, providers, values, unmanagedProviderIDList()); err != nil {
		return fmt.Errorf("replacing provider IDs for %s: %w", contentID, err)
	}
	return nil
}

// replaceDurableProviderIDsSQL replaces an item's managed provider IDs: removed
// deletes the managed rows whose provider the new set does not name, and a
// provider it still names keeps its row (and created_at), rewritten only when
// its value or item type changed. Providers Replace does not manage
// (excludedProviderIDs: query-only inputs and the scanner's manga_series
// identity anchor) are never touched. The deleted and upserted providers are
// disjoint, so the two never touch the same row, and an ID another item of the
// type holds still fails the unique key.
const replaceDurableProviderIDsSQL = `
	WITH incoming AS (
		SELECT * FROM unnest($3::text[], $4::text[]) AS t(provider, provider_id)
	), removed AS (
		DELETE FROM media_item_provider_ids mip
		WHERE mip.content_id = $1
		  AND lower(mip.provider) <> ALL($5::text[])
		  AND NOT EXISTS (SELECT 1 FROM incoming i WHERE i.provider = mip.provider)
	)
	INSERT INTO media_item_provider_ids (content_id, item_type, provider, provider_id, created_at, updated_at)
	SELECT $1, $2, i.provider, i.provider_id, NOW(), NOW()
	FROM incoming i
	ON CONFLICT (content_id, provider) DO UPDATE SET
		item_type = EXCLUDED.item_type,
		provider_id = EXCLUDED.provider_id,
		updated_at = NOW()
	WHERE (media_item_provider_ids.item_type, media_item_provider_ids.provider_id)
		IS DISTINCT FROM (EXCLUDED.item_type, EXCLUDED.provider_id)`

// FindContentIDByProviderIDs looks up the first item matching any durable
// provider ID in priority order. Empty provider maps return no match.
func (r *ProviderIDRepository) FindContentIDByProviderIDs(
	ctx context.Context,
	providerIDs map[string]string,
	itemType string,
	excludeContentID string,
) (string, error) {
	entries := NormalizeDurableProviderIDs(providerIDs)
	if len(entries) == 0 {
		return "", nil
	}

	providers := make([]string, len(entries))
	values := make([]string, len(entries))
	ordinals := make([]int32, len(entries))
	for i, entry := range entries {
		providers[i] = entry.Provider
		values[i] = entry.ProviderID
		ordinals[i] = int32(i)
	}

	query := `
		WITH requested(provider, provider_id, ord) AS (
			SELECT * FROM unnest($1::text[], $2::text[], $3::int[])
		)
		SELECT mi.content_id
		FROM requested r
		JOIN media_item_provider_ids mip
		  ON mip.provider = r.provider
		 AND mip.provider_id = r.provider_id
		JOIN media_items mi
		  ON mi.content_id = mip.content_id
		WHERE ($4 = '' OR mip.item_type = $4)
		  AND ($5 = '' OR mi.content_id <> $5)
		ORDER BY
			r.ord ASC,
			CASE lower(trim(mi.status))
				WHEN 'matched' THEN 0
				WHEN 'pending' THEN 1
				WHEN 'unmatched' THEN 2
				ELSE 3
			END,
			mi.updated_at DESC,
			mi.content_id ASC
		LIMIT 1`

	var contentID string
	err := r.pool.QueryRow(ctx, query, providers, values, ordinals, strings.TrimSpace(itemType), strings.TrimSpace(excludeContentID)).Scan(&contentID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil
		}
		return "", fmt.Errorf("finding content_id by provider IDs: %w", err)
	}

	return contentID, nil
}
