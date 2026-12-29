package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/access"
)

// ErrCustomTagsBoundExceeded reports that applying a tag delta would leave at
// least one target item with more than access.MaxCustomTags tags.
var ErrCustomTagsBoundExceeded = errors.New("custom tags bound exceeded")

type customTagUpdateRow struct {
	ContentID string   `json:"content_id"`
	Tags      []string `json:"tags"`
}

// PatchCustomTagsBatch atomically adds addTags and removes removeTags on every
// item in contentIDs inside a single curation-authorized transaction. Rows are
// locked in sorted content_id order via LockMetadataCurationItems. Every item
// must exist, be a movie or series, and remain within access.MaxCustomTags
// after merging; otherwise nothing is written. Returns the changed content IDs
// (in sorted order) and the count of unchanged items.
func (r *ItemRepository) PatchCustomTagsBatch(
	ctx context.Context,
	contentIDs, addTags, removeTags []string,
) ([]string, int, error) {
	if len(contentIDs) == 0 {
		return nil, 0, nil
	}
	sortedIDs := slices.Clone(contentIDs)
	slices.Sort(sortedIDs)

	tx, err := r.pool.BeginTx(ctx, MetadataCurationTxOptions(ctx))
	if err != nil {
		return nil, 0, fmt.Errorf("begin custom tags batch tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	typesByID, err := LockMetadataCurationItems(ctx, tx, sortedIDs...)
	if err != nil {
		return nil, 0, err
	}
	for _, id := range sortedIDs {
		itemType, ok := typesByID[id]
		if !ok {
			return nil, 0, ErrItemNotFound
		}
		if itemType != AdminCatalogTypeMovie && itemType != AdminCatalogTypeSeries {
			return nil, 0, ErrCustomTagsUnsupported
		}
	}

	currentByID, err := loadCustomTagsInTx(ctx, tx, sortedIDs)
	if err != nil {
		return nil, 0, err
	}

	updates, changedIDs, unchanged, err := computeCustomTagUpdates(sortedIDs, currentByID, addTags, removeTags)
	if err != nil {
		return nil, 0, err
	}

	if len(updates) > 0 {
		payload, _ := json.Marshal(updates)
		if _, err := tx.Exec(ctx, `
			WITH payload AS (
				SELECT u.content_id,
				       COALESCE(ARRAY(SELECT jsonb_array_elements_text(u.tags)), '{}'::text[]) AS tags
				FROM jsonb_to_recordset($1::jsonb) AS u(content_id text, tags jsonb)
			)
			UPDATE media_items mi
			SET custom_tags = p.tags, updated_at = NOW()
			FROM payload p
			WHERE mi.content_id = p.content_id`, string(payload)); err != nil {
			return nil, 0, fmt.Errorf("updating custom tags batch: %w", err)
		}
		if err := r.searchIndexEvents.EnqueueUpserts(ctx, tx, changedIDs); err != nil {
			return nil, 0, fmt.Errorf("enqueueing catalog search metadata updates: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, 0, fmt.Errorf("commit custom tags batch tx: %w", err)
	}
	return changedIDs, unchanged, nil
}

func loadCustomTagsInTx(ctx context.Context, tx pgx.Tx, sortedIDs []string) (map[string][]string, error) {
	rows, err := tx.Query(ctx, `
		SELECT content_id, COALESCE(custom_tags, '{}')
		FROM media_items
		WHERE content_id = ANY($1::text[])
		ORDER BY content_id`, sortedIDs)
	if err != nil {
		return nil, fmt.Errorf("reading custom tags batch: %w", err)
	}
	currentByID := make(map[string][]string, len(sortedIDs))
	for rows.Next() {
		var id string
		var tags []string
		if err := rows.Scan(&id, &tags); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scanning custom tags row: %w", err)
		}
		currentByID[id] = tags
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating custom tags rows: %w", err)
	}
	return currentByID, nil
}

func computeCustomTagUpdates(sortedIDs []string, currentByID map[string][]string, addTags, removeTags []string) ([]customTagUpdateRow, []string, int, error) {
	removeSet := make(map[string]struct{}, len(removeTags))
	for _, tag := range removeTags {
		removeSet[tag] = struct{}{}
	}
	updates := make([]customTagUpdateRow, 0, len(sortedIDs))
	changedIDs := make([]string, 0, len(sortedIDs))
	unchanged := 0
	for _, id := range sortedIDs {
		current := currentByID[id]
		next := mergeCustomTagDelta(current, addTags, removeSet)
		if !access.TagsWithinBounds(next) {
			return nil, nil, 0, ErrCustomTagsBoundExceeded
		}
		if slices.Equal(current, next) {
			unchanged++
			continue
		}
		if next == nil {
			next = []string{}
		}
		updates = append(updates, customTagUpdateRow{ContentID: id, Tags: next})
		changedIDs = append(changedIDs, id)
	}
	return updates, changedIDs, unchanged, nil
}

func mergeCustomTagDelta(current, addTags []string, removeSet map[string]struct{}) []string {
	merged := make([]string, 0, len(current)+len(addTags))
	for _, tag := range current {
		if _, drop := removeSet[tag]; drop {
			continue
		}
		merged = append(merged, tag)
	}
	merged = append(merged, addTags...)
	return access.NormalizeTags(merged)
}

// PatchMediaItemsCustomTags applies a normalized custom-tag delta to movies
// and series in one transaction, returning ErrCustomTagsUnsupported when any
// missing ID names a season or episode.
func (s *DetailService) PatchMediaItemsCustomTags(
	ctx context.Context,
	contentIDs, addTags, removeTags []string,
) ([]string, int, error) {
	changedIDs, unchanged, err := s.itemRepo.PatchCustomTagsBatch(ctx, contentIDs, addTags, removeTags)
	if errors.Is(err, ErrItemNotFound) {
		for _, id := range contentIDs {
			if _, lookupErr := s.itemRepo.GetByID(ctx, id); errors.Is(lookupErr, ErrItemNotFound) {
				if targetErr := s.customTagsTargetMissing(ctx, id); errors.Is(targetErr, ErrCustomTagsUnsupported) {
					return nil, 0, ErrCustomTagsUnsupported
				}
			}
		}
	}
	return changedIDs, unchanged, err
}
