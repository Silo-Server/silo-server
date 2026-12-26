package requests

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/contentid"
)

// WithdrawLibraryWatchlistRequests cancels only requests this profile made
// from its watchlist. A library add never follows another request, so removing
// the item leaves the profile's independent follows alone.
//
// After removal, snapshot the request IDs before checking membership. Even
// when an add commits just after that check, its new request cannot be in the
// snapshot. SetOutcome checks each original request under its row lock.
func (s *Service) WithdrawLibraryWatchlistRequests(ctx context.Context, viewer Viewer, itemID string, stillListed func() (bool, error), titleIDs ...int) error {
	if err := validateViewer(viewer); err != nil {
		return err
	}
	ids, err := s.store.LibraryWatchlistRequestIDs(ctx, viewer, itemID, titleIDs)
	if err != nil {
		return err
	}
	if stillListed != nil {
		listed, err := stillListed()
		if err != nil || listed {
			return err
		}
	}
	for _, id := range ids {
		if _, err := s.store.SetOutcome(ctx, id, guardWithdrawable, OutcomeCancelled, viewer, withdrawnFromWatchlist); err != nil &&
			!errors.Is(err, ErrInvalidState) && !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	return nil
}

// LibraryWatchlistRequestIDs preserves direct TMDB matches (including former
// IDs). When a request matches only by IMDb or TVDB, apply the same provider
// precedence as the add so a conflicting movie ID cannot cancel another title.
func (r *Repository) LibraryWatchlistRequestIDs(ctx context.Context, viewer Viewer, itemID string, titleIDs []int) ([]string, error) {
	kind, aliases, err := catalog.ItemProviderAliasesOn(ctx, r.pool, itemID)
	if err != nil || len(aliases) == 0 {
		return nil, err
	}
	var tmdb, imdb, tvdb []string
	// A shared title can remember a remap the catalog has not learned.
	for _, id := range titleIDs {
		if id > 0 {
			tmdb = append(tmdb, strconv.Itoa(id))
		}
	}
	for _, a := range aliases {
		switch a.Provider {
		case contentid.ProviderTMDB:
			tmdb = append(tmdb, a.ProviderID)
		case contentid.ProviderIMDB:
			imdb = append(imdb, a.ProviderID)
		case contentid.ProviderTVDB:
			tvdb = append(tvdb, a.ProviderID)
		}
	}
	rows, err := r.pool.Query(ctx, `
		SELECT id, tmdb_id::text, imdb_id, COALESCE(tvdb_id::text,'')
		FROM media_requests r
		WHERE requested_by_user_id = $1 AND requested_by_profile_id = $2
		  AND media_type = $3 AND source = 'watchlist' AND outcome = 'active'
		  AND status IN ('pending','approved')
		  -- With two visible matches the watchlist keeps a separate title.
		  -- Removing one library item does not remove that title's request.
		  AND NOT EXISTS (
			SELECT 1 FROM watchlist_title_aliases a
			JOIN user_watchlist_titles e ON e.title_id = a.title_id
			WHERE e.user_id = $1 AND e.profile_id = $2 AND a.media_type = r.media_type
			  AND a.provider = 'tmdb' AND a.provider_id = r.tmdb_id::text
		  )
		  AND (tmdb_id::text = ANY($4) OR imdb_id = ANY($5) OR tvdb_id::text = ANY($6))`,
		viewer.UserID, viewer.ProfileID, kind, tmdb, imdb, tvdb)
	if err != nil {
		return nil, fmt.Errorf("find library watchlist requests: %w", err)
	}
	type candidate struct{ ID, TMDB, IMDb, TVDB string }
	candidates, err := pgx.CollectRows(rows, pgx.RowToStructByPos[candidate])
	if err != nil {
		return nil, err
	}
	var ids []string
	var fallback []catalog.ProviderAlias
	for i, c := range candidates {
		if slices.Contains(tmdb, c.TMDB) {
			ids = append(ids, c.ID)
			continue
		}
		for provider, value := range map[string]string{contentid.ProviderTMDB: c.TMDB, contentid.ProviderIMDB: c.IMDb, contentid.ProviderTVDB: c.TVDB} {
			if value != "" {
				fallback = append(fallback, catalog.ProviderAlias{Key: int64(i), MediaType: kind, Provider: provider, ProviderID: value})
			}
		}
	}
	matches, err := catalog.MatchItemProviderAliasesOn(ctx, r.pool, fallback, itemID)
	if err != nil {
		return nil, err
	}
	for i, items := range matches {
		if slices.Contains(items, itemID) {
			ids = append(ids, candidates[i].ID)
		}
	}
	return ids, nil
}
