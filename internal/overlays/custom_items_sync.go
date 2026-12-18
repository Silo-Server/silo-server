package overlays

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	maxConcurrentCatalogWriteAttempts = 8
	unmatchedNotFound                 = "not_found"
	unmatchedAmbiguous                = "ambiguous"
)

type resolvedAssignment struct {
	contentID string
	value     *string
	rank      *int
}

// isTransientCatalogWriteErr reports PostgreSQL errors caused by a concurrent
// media_items delete or lock-order conflict (deadlock 40P01, serialization
// 40001, or foreign-key 23503 on a title deleted mid-write).
func isTransientCatalogWriteErr(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (pgErr.Code == "40P01" || pgErr.Code == "40001" || pgErr.Code == "23503")
}

func retryOverlayWriteTx(ctx context.Context, fn func() error) error {
	var err error
	for attempt := 1; attempt <= maxConcurrentCatalogWriteAttempts; attempt++ {
		err = fn()
		if err == nil || !isTransientCatalogWriteErr(err) || attempt == maxConcurrentCatalogWriteAttempts {
			return err
		}
		timer := time.NewTimer(min(time.Duration(attempt)*15*time.Millisecond, 100*time.Millisecond))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return err
}

// ReplaceItems declaratively replaces every item on a source='items' overlay
// using diff-only SQL under the overlay row lock. Unmatched or ambiguous
// external IDs are reported without failing matched items.
func (s *CustomStore) ReplaceItems(ctx context.Context, slug string, assignments []ItemAssignment) (ItemsSyncResult, error) {
	slug = strings.TrimSpace(strings.ToLower(slug))
	if !IsValidSlug(slug) {
		return ItemsSyncResult{}, ErrCustomOverlayNotFound
	}
	if len(assignments) > MaxItemsPerReplaceRequest {
		return ItemsSyncResult{}, validationErr("body.items", fmt.Sprintf("at most %d items per replace request", MaxItemsPerReplaceRequest))
	}

	resolved, unmatched, sample, err := s.resolveAssignments(ctx, assignments, "body.items")
	if err != nil {
		return ItemsSyncResult{}, err
	}

	var count, removed, survived int
	if err := retryOverlayWriteTx(ctx, func() error {
		c, r, sCount, txErr := s.writeExplicitItemsTx(ctx, slug, resolved, nil, true)
		if txErr != nil {
			return txErr
		}
		count, removed, survived = c, r, sCount
		return nil
	}); err != nil {
		return ItemsSyncResult{}, err
	}

	// Any resolved title deleted concurrently from media_items before commit is
	// skipped by locked_live; report actual surviving matches accurately.
	dropped := max(0, len(resolved)-survived)
	return ItemsSyncResult{
		ItemCount:       count,
		Matched:         survived,
		Unmatched:       unmatched + dropped,
		Removed:         removed,
		UnmatchedSample: sample,
	}, nil
}

// PatchItems incrementally upserts and removes assignments on a source='items' overlay.
func (s *CustomStore) PatchItems(ctx context.Context, slug string, upserts []ItemAssignment, removals []ItemRef) (ItemsSyncResult, error) {
	slug = strings.TrimSpace(strings.ToLower(slug))
	if !IsValidSlug(slug) {
		return ItemsSyncResult{}, ErrCustomOverlayNotFound
	}
	if len(upserts)+len(removals) > MaxItemsPerPatchRequest {
		return ItemsSyncResult{}, validationErr("body", fmt.Sprintf("at most %d combined upsert and remove entries per patch request", MaxItemsPerPatchRequest))
	}

	resolvedUpserts, unmatched, sample, err := s.resolveAssignments(ctx, upserts, "body.upsert")
	if err != nil {
		return ItemsSyncResult{}, err
	}
	removeAssignments := make([]ItemAssignment, len(removals))
	for i, ref := range removals {
		removeAssignments[i] = ItemAssignment{Ref: ref}
	}
	resolvedRemovals, removeUnmatched, removeSample, err := s.resolveAssignments(ctx, removeAssignments, "body.remove")
	if err != nil {
		return ItemsSyncResult{}, err
	}
	unmatched += removeUnmatched
	for _, u := range removeSample {
		if len(sample) < MaxUnmatchedSample {
			sample = append(sample, u)
		}
	}

	removeIDs := make([]string, len(resolvedRemovals))
	for i, r := range resolvedRemovals {
		removeIDs[i] = r.contentID
	}
	var count, removedCount, survivedUpserts int
	if err := retryOverlayWriteTx(ctx, func() error {
		c, r, survived, txErr := s.writeExplicitItemsTx(ctx, slug, resolvedUpserts, removeIDs, false)
		if txErr != nil {
			return txErr
		}
		count, removedCount, survivedUpserts = c, r, survived
		return nil
	}); err != nil {
		return ItemsSyncResult{}, err
	}

	dropped := max(0, len(resolvedUpserts)-survivedUpserts)
	return ItemsSyncResult{
		ItemCount:       count,
		Matched:         survivedUpserts,
		Unmatched:       unmatched + dropped,
		Removed:         removedCount,
		UnmatchedSample: sample,
	}, nil
}

func (s *CustomStore) writeExplicitItemsTx(ctx context.Context, slug string, desired []resolvedAssignment, removals []string, deleteMissing bool) (count, removed, survived int, err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("beginning overlay items write: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	overlayID, err := lockItemsOverlayTx(ctx, tx, slug)
	if err != nil {
		return 0, 0, 0, err
	}
	if len(removals) > 0 {
		tag, err := tx.Exec(ctx, `DELETE FROM custom_overlay_items WHERE overlay_id = $1 AND content_id = ANY($2::text[])`, overlayID, removals)
		if err != nil {
			return 0, 0, 0, fmt.Errorf("removing overlay items: %w", err)
		}
		removed = int(tag.RowsAffected())
	}

	ids, values, ranks := splitResolvedAssignments(desired)
	count, delMissing, err := syncItemsTx(
		ctx, tx, overlayID,
		`unnest($2::text[], $3::text[], $4::int[]) AS d(content_id, value, rank)`,
		[]any{overlayID, ids, values, ranks},
		deleteMissing, len(ids) > 0,
	)
	if err != nil {
		return 0, 0, 0, err
	}
	removed += delMissing
	if count > MaxExplicitItemsPerOverlay {
		return 0, 0, 0, ErrExplicitItemLimitExceeded
	}
	if deleteMissing {
		survived = count
	} else if len(ids) > 0 {
		if err := tx.QueryRow(ctx, `SELECT count(*)::int FROM custom_overlay_items WHERE overlay_id = $1 AND content_id = ANY($2::text[])`, overlayID, ids).Scan(&survived); err != nil {
			return 0, 0, 0, fmt.Errorf("counting surviving overlay items: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, 0, 0, fmt.Errorf("committing overlay items write: %w", err)
	}
	return count, removed, survived, nil
}

// syncItemsTx reconciles custom_overlay_items for overlayID against desiredFrom
// (a FROM-clause table or unnest expression exposing content_id, value, rank)
// using diff-only writes and deterministic FOR KEY SHARE locks on newly inserted
// media_items rows. Shared by ReplaceItems, PatchItems, and RuleRefresher.
func syncItemsTx(ctx context.Context, tx pgx.Tx, overlayID int64, desiredFrom string, args []any, deleteMissing, hasDesired bool) (count, removed int, err error) {
	if deleteMissing {
		delArgs := args
		delSQL := fmt.Sprintf(`
			DELETE FROM custom_overlay_items t
			WHERE t.overlay_id = $1
			  AND NOT EXISTS (SELECT 1 FROM %s WHERE d.content_id = t.content_id)
		`, desiredFrom)
		tag, err := tx.Exec(ctx, delSQL, delArgs...)
		if err != nil {
			return 0, 0, fmt.Errorf("deleting removed overlay items: %w", err)
		}
		removed = int(tag.RowsAffected())
	}

	if hasDesired {
		updSQL := fmt.Sprintf(`
			UPDATE custom_overlay_items t
			SET value = d.value, rank = d.rank
			FROM %s
			WHERE t.overlay_id = $1
			  AND t.content_id = d.content_id
			  AND (t.value, t.rank) IS DISTINCT FROM (d.value, d.rank)
		`, desiredFrom)
		if _, err := tx.Exec(ctx, updSQL, args...); err != nil {
			return 0, 0, fmt.Errorf("updating changed overlay items: %w", err)
		}

		// Lock only newly inserted media_items rows in deterministic PK order
		// (FOR KEY SHARE) so concurrent deletes either finish first and drop
		// out of locked_live or wait until commit instead of tripping FK 23503.
		insSQL := fmt.Sprintf(`
			WITH desired AS MATERIALIZED (
				SELECT d.content_id, d.value, d.rank FROM %s
			),
			locked_live AS MATERIALIZED (
				SELECT mi.content_id
				FROM media_items mi
				JOIN desired d ON d.content_id = mi.content_id
				WHERE NOT EXISTS (
					SELECT 1 FROM custom_overlay_items t
					WHERE t.overlay_id = $1 AND t.content_id = mi.content_id
				)
				ORDER BY mi.content_id
				FOR KEY SHARE OF mi
			)
			INSERT INTO custom_overlay_items (content_id, overlay_id, value, rank)
			SELECT d.content_id, $1, d.value, d.rank
			FROM desired d
			JOIN locked_live ll ON ll.content_id = d.content_id
			ON CONFLICT (content_id, overlay_id) DO NOTHING
		`, desiredFrom)
		if _, err := tx.Exec(ctx, insSQL, args...); err != nil {
			return 0, 0, fmt.Errorf("inserting new overlay items: %w", err)
		}
	}

	if err := tx.QueryRow(ctx, `SELECT count(*)::int FROM custom_overlay_items WHERE overlay_id = $1`, overlayID).Scan(&count); err != nil {
		return 0, 0, fmt.Errorf("counting overlay items: %w", err)
	}
	return count, removed, nil
}

func lockItemsOverlayTx(ctx context.Context, tx pgx.Tx, slug string) (int64, error) {
	var id int64
	var source string
	err := tx.QueryRow(ctx, `SELECT id, source FROM custom_overlays WHERE slug = $1 FOR UPDATE`, slug).Scan(&id, &source)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrCustomOverlayNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("locking custom overlay: %w", err)
	}
	if source != SourceItems {
		return 0, ErrCustomOverlaySourceConflict
	}
	return id, nil
}

func splitResolvedAssignments(resolved []resolvedAssignment) ([]string, []*string, []*int) {
	ids := make([]string, len(resolved))
	values := make([]*string, len(resolved))
	ranks := make([]*int, len(resolved))
	for i, r := range resolved {
		ids[i], values[i], ranks[i] = r.contentID, r.value, r.rank
	}
	return ids, values, ranks
}

func (s *CustomStore) resolveAssignments(ctx context.Context, assignments []ItemAssignment, locationPrefix string) ([]resolvedAssignment, int, []UnmatchedItem, error) {
	if len(assignments) == 0 {
		return nil, 0, []UnmatchedItem{}, nil
	}

	var contentIDs, imdbIDs, tvdbIDs, tmdbMovies, tmdbSeries []string
	cleanedValues := make([]*string, len(assignments))
	for i, a := range assignments {
		itemLoc := fmt.Sprintf("%s[%d]", locationPrefix, i)
		if err := validateItemRef(a.Ref, itemLoc); err != nil {
			return nil, 0, nil, err
		}
		val, err := ValidateItemValue(a.Value, itemLoc+".value")
		if err != nil {
			return nil, 0, nil, err
		}
		cleanedValues[i] = val
		if a.Rank != nil && (*a.Rank <= 0 || *a.Rank > MaxRank) {
			return nil, 0, nil, validationErr(itemLoc+".rank", fmt.Sprintf("rank must be between 1 and %d", MaxRank))
		}
		switch {
		case strings.TrimSpace(a.Ref.ContentID) != "":
			contentIDs = append(contentIDs, strings.TrimSpace(a.Ref.ContentID))
		case strings.TrimSpace(a.Ref.ImdbID) != "":
			imdbIDs = append(imdbIDs, strings.ToLower(strings.TrimSpace(a.Ref.ImdbID)))
		case strings.TrimSpace(a.Ref.TvdbID) != "":
			tvdbIDs = append(tvdbIDs, strings.TrimSpace(a.Ref.TvdbID))
		case strings.TrimSpace(a.Ref.TmdbID) != "":
			norm := normalizeTMDBID(a.Ref.TmdbID)
			if strings.EqualFold(strings.TrimSpace(a.Ref.MediaType), mediaTypeMovie) {
				tmdbMovies = append(tmdbMovies, norm)
			} else {
				tmdbSeries = append(tmdbSeries, norm)
			}
		}
	}

	contentFound, err := s.batchCheckContentIDs(ctx, dedupeStrings(contentIDs))
	if err != nil {
		return nil, 0, nil, err
	}
	var ext ExternalRefMatches
	if s.compiler != nil && (len(imdbIDs) > 0 || len(tvdbIDs) > 0 || len(tmdbMovies) > 0 || len(tmdbSeries) > 0) {
		ext, err = s.compiler.ResolveExternalRefs(ctx, ExternalRefBatch{
			IMDbIDs:       dedupeStrings(imdbIDs),
			TVDBIDs:       dedupeStrings(tvdbIDs),
			TMDBMovieIDs:  dedupeStrings(tmdbMovies),
			TMDBSeriesIDs: dedupeStrings(tmdbSeries),
		})
		if err != nil {
			return nil, 0, nil, fmt.Errorf("resolving external overlay refs: %w", err)
		}
	}

	byContentID := make(map[string]resolvedAssignment, len(assignments))
	unmatched := 0
	sample := []UnmatchedItem{}
	for i, a := range assignments {
		cid, reason, refLabel := matchResolvedRef(a.Ref, contentFound, ext)
		if reason != "" {
			unmatched++
			if len(sample) < MaxUnmatchedSample {
				sample = append(sample, UnmatchedItem{Index: i, Reason: reason, Ref: refLabel})
			}
			continue
		}
		// Last occurrence wins when the same item is listed twice.
		byContentID[cid] = resolvedAssignment{contentID: cid, value: cleanedValues[i], rank: a.Rank}
	}

	resolved := make([]resolvedAssignment, 0, len(byContentID))
	for _, r := range byContentID {
		resolved = append(resolved, r)
	}
	slices.SortFunc(resolved, func(a, b resolvedAssignment) int { return cmp.Compare(a.contentID, b.contentID) })
	return resolved, unmatched, sample, nil
}

func validateItemRef(ref ItemRef, loc string) error {
	count := 0
	for _, v := range []string{ref.ContentID, ref.ImdbID, ref.TvdbID, ref.TmdbID} {
		if strings.TrimSpace(v) != "" {
			count++
		}
	}
	if count != 1 {
		return validationErr(loc, "specify exactly one of content_id, imdb_id, tvdb_id, or tmdb_id")
	}
	if strings.TrimSpace(ref.TmdbID) != "" {
		mt := strings.ToLower(strings.TrimSpace(ref.MediaType))
		if mt != mediaTypeMovie && mt != mediaTypeSeries {
			return validationErr(loc+".type", "type must be movie or series when matching by tmdb_id")
		}
	} else if strings.TrimSpace(ref.MediaType) != "" {
		return validationErr(loc+".type", "type is only allowed with tmdb_id")
	}
	return nil
}

func matchResolvedRef(ref ItemRef, contentFound map[string]struct{}, ext ExternalRefMatches) (cid, reason, label string) {
	switch {
	case strings.TrimSpace(ref.ContentID) != "":
		k := strings.TrimSpace(ref.ContentID)
		if _, ok := contentFound[k]; ok {
			return k, "", ""
		}
		return "", unmatchedNotFound, k
	case strings.TrimSpace(ref.ImdbID) != "":
		k := strings.ToLower(strings.TrimSpace(ref.ImdbID))
		if ext.AmbiguousIMDb[k] {
			return "", unmatchedAmbiguous, "imdb:" + k
		}
		if id, ok := ext.ByIMDb[k]; ok {
			return id, "", ""
		}
		return "", unmatchedNotFound, "imdb:" + k
	case strings.TrimSpace(ref.TvdbID) != "":
		k := strings.TrimSpace(ref.TvdbID)
		if ext.AmbiguousTVDB[k] {
			return "", unmatchedAmbiguous, "tvdb:" + k
		}
		if id, ok := ext.ByTVDB[k]; ok {
			return id, "", ""
		}
		return "", unmatchedNotFound, "tvdb:" + k
	default:
		k := normalizeTMDBID(ref.TmdbID)
		mt := strings.ToLower(strings.TrimSpace(ref.MediaType))
		by, amb := ext.ByTMDBSeries, ext.AmbiguousTMDBSeries
		if mt == mediaTypeMovie {
			by, amb = ext.ByTMDBMovie, ext.AmbiguousTMDBMovie
		}
		if amb[k] {
			return "", unmatchedAmbiguous, "tmdb:" + mt + ":" + k
		}
		if id, ok := by[k]; ok {
			return id, "", ""
		}
		return "", unmatchedNotFound, "tmdb:" + mt + ":" + k
	}
}

func (s *CustomStore) batchCheckContentIDs(ctx context.Context, ids []string) (map[string]struct{}, error) {
	found := make(map[string]struct{}, len(ids))
	if len(ids) == 0 {
		return found, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT content_id FROM media_items WHERE content_id = ANY($1::text[]) AND type IN ('movie', 'series')`, ids)
	if err != nil {
		return nil, fmt.Errorf("checking overlay content_ids: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var cid string
		if err := rows.Scan(&cid); err != nil {
			return nil, fmt.Errorf("scanning content_id: %w", err)
		}
		found[cid] = struct{}{}
	}
	return found, rows.Err()
}

// normalizeTMDBID strips a legacy trailing "-slug" suffix from numeric TMDB IDs.
func normalizeTMDBID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	end := 0
	for end < len(trimmed) && trimmed[end] >= '0' && trimmed[end] <= '9' {
		end++
	}
	if end > 0 && (end == len(trimmed) || trimmed[end] == '-') {
		return trimmed[:end]
	}
	return trimmed
}
