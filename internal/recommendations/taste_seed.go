package recommendations

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

const (
	tasteSeedPoolSize     = 600
	tasteSeedMinAccounts  = 3
	tasteSeedOpeningAnime = 3
)

// GetTasteSeedCandidates pages a single mixed order regardless of the page
// size requested by the client. Only IDs are shared between viewers with
// the same access rules. Hydration checks access again and adds favorites.
func (r *Repo) GetTasteSeedCandidates(ctx context.Context, filter catalog.AccessFilter, limit, offset int) ([]string, error) {
	if limit <= 0 || (filter.AllowedLibraryIDs != nil && len(filter.AllowedLibraryIDs) == 0) {
		return []string{}, nil
	}
	offset = max(offset, 0)
	query, args := tasteSeedQuery(filter)
	base, err := r.tasteSeed.Get(ctx, query, args, func(ctx context.Context) ([]string, error) {
		return r.tasteSeedLineup(ctx, query, args)
	})
	if err != nil {
		return nil, err
	}

	ids := make([]string, 0, limit)
	if offset < len(base) {
		ids = append(ids, base[offset:min(offset+limit, len(base))]...)
	}
	if len(ids) == limit || len(base) < tasteSeedPoolSize {
		return ids, nil
	}

	// The mix promotes titles from anywhere in the catalog. Exclude its
	// actual members when continuing through the rest in catalog order.
	rest, err := r.tasteSeedCatalog(ctx, query, args, base, limit-len(ids), max(0, offset-len(base)))
	if err != nil {
		return nil, err
	}
	for _, c := range rest {
		ids = append(ids, c.ID)
	}
	return ids, nil
}

// Apply the same visibility rules before taking titles from any source.
func tasteSeedQuery(filter catalog.AccessFilter) (string, []any) {
	conditions := append(recommendableItemConditions(), "mi.poster_path IS NOT NULL", "mi.poster_path <> ''")
	args := []any{recommendableMediaTypes}
	argIdx := 2
	catalog.ApplyLibraryAccessFilter("mi.content_id", filter, &conditions, &args, &argIdx)
	if filter.AllowedLibraryIDs == nil && len(filter.DisabledLibraryIDs) == 0 {
		conditions = append(conditions, catalog.InSomeLibraryWhere("mi.content_id"))
	}
	catalog.ApplySectionAccessFilter("mi", filter, &conditions, &args, &argIdx)
	catalog.AppendContentScope(&conditions, &args, &argIdx, filter)
	return "FROM media_items mi WHERE " + strings.Join(conditions, " AND "), args
}

func (r *Repo) tasteSeedLineup(ctx context.Context, query string, args []any) ([]string, error) {
	// Discovery's indexed order pulls small samples towards 6.5 with a
	// prior of 500 votes. Require at least 100 actual votes as well.
	ranked, err := r.tasteSeedCandidates(ctx, query+`
		AND mi.tmdb_vote_count >= 100 AND mi.tmdb_vote_average >= 6.5
		ORDER BY `+catalog.DiscoveryRatingOrder+fmt.Sprintf(" LIMIT %d", tasteSeedPoolSize), args)
	if err != nil {
		return nil, err
	}
	if len(ranked) < tasteSeedPoolSize {
		ids := make([]string, len(ranked))
		for i, item := range ranked {
			ids[i] = item.ID
		}
		fill, err := r.tasteSeedCatalog(ctx, query, args, ids, tasteSeedPoolSize-len(ids), 0)
		if err != nil {
			return nil, err
		}
		ranked = append(ranked, fill...)
	}

	return r.mixTasteSeedFeeds(ctx, query, args, ranked)
}

// Bound each optional read independently so one stalled source cannot use
// the entire fill deadline or prevent trying the other source.
func tasteSeedFeedContext(ctx context.Context) (context.Context, context.CancelFunc) {
	budget := 250 * time.Millisecond
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline)/2)
	}
	return context.WithTimeout(ctx, budget)
}

// Each feed is optional. Failed reads leave its slots to the catalog, but
// cancellation still stops the fill and never caches a partial result.
func (r *Repo) mixTasteSeedFeeds(ctx context.Context, query string, args []any, ranked []tasteSeedCandidate) ([]string, error) {
	// Discover refreshes this feed hourly. A failed refresh preserves
	// the last good list, which eventually ages out of the picker.
	var trending []string
	weeklyCtx, cancel := tasteSeedFeedContext(ctx)
	err := r.pool.QueryRow(weeklyCtx, `
		SELECT content_ids FROM trending_discover_snapshots
		WHERE source = 'tmdb' AND time_window = 'week'
		  AND refreshed_at > NOW() - INTERVAL '48 hours'`).Scan(&trending)
	cancel()
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		slog.WarnContext(ctx, "Skipping weekly titles in taste picker", "component", "recommendations", "error", err)
		trending = nil
	}
	// The global Popular score is the distinct login account count. No
	// profile's own watch history is read to assemble the picker.
	popularCtx, cancel := tasteSeedFeedContext(ctx)
	popular, err := r.GetRecommendationCache(popularCtx, GlobalCacheUserID, GlobalCacheProfileID, RecTypePopular, "")
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		slog.WarnContext(ctx, "Skipping popular titles in taste picker", "component", "recommendations", "error", err)
	}
	var local []string
	for _, item := range popular {
		if item.Score >= tasteSeedMinAccounts {
			local = append(local, item.MediaItemID)
		}
	}

	byID := make(map[string]tasteSeedCandidate)
	if len(trending)+len(local) > 0 {
		feedQuery := query + fmt.Sprintf(" AND mi.content_id = ANY($%d)", len(args)+1)
		eligibleCtx, cancel := tasteSeedFeedContext(ctx)
		feedItems, err := r.tasteSeedCandidates(eligibleCtx, feedQuery, append(args, append(trending, local...)))
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			slog.WarnContext(ctx, "Skipping taste picker feeds after eligibility check failed", "component", "recommendations", "error", err)
			return mixTasteSeed(ranked, nil, nil), nil
		}
		for _, item := range feedItems {
			byID[item.ID] = item
		}
	}
	eligible := func(ids []string) []tasteSeedCandidate {
		var items []tasteSeedCandidate
		for _, id := range ids {
			if item, ok := byID[id]; ok {
				items = append(items, item)
			}
		}
		return items
	}
	return mixTasteSeed(ranked, eligible(trending), eligible(local)), nil
}

func (r *Repo) tasteSeedCatalog(ctx context.Context, query string, args []any, exclude []string, limit, offset int) ([]tasteSeedCandidate, error) {
	// Read each type in index order, then merge. Separate branches let
	// Postgres plan for a library containing only movies or only series.
	n := len(args)
	const order = " ORDER BY " + catalogRatingOrderSQL + ", mi.content_id"
	branches := make([]string, len(recommendableMediaTypes))
	for i := range branches {
		branches[i] = fmt.Sprintf(`(SELECT mi.* %s AND mi.type = ($1::text[])[%d]
			AND mi.content_id <> ALL($%d) %s LIMIT $%d)`, query, i+1, n+1, order, n+2)
	}
	query = "FROM (" + strings.Join(branches, " UNION ALL ") + ") mi" + order +
		fmt.Sprintf(" LIMIT $%d OFFSET $%d", n+3, n+4)
	return r.tasteSeedCandidates(ctx, query, append(args, exclude, offset+limit, limit, offset))
}

type tasteSeedCandidate struct {
	ID, MediaType, FirstGenre string
	Decade                    int
	Anime                     bool
}

func (r *Repo) tasteSeedCandidates(ctx context.Context, query string, args []any) ([]tasteSeedCandidate, error) {
	// Anime is often a secondary genre. Movies may only have Animation
	// and the original language. Use the same signals as the web picker.
	const columns = `SELECT mi.content_id, mi.type, COALESCE(mi.genres[1], ''), COALESCE(mi.year, 0) / 10,
		EXISTS (SELECT 1 FROM unnest(mi.genres) genre
			WHERE lower(trim(genre)) = 'anime'
			   OR (lower(mi.original_language) IN ('ja', 'jpn') AND lower(trim(genre)) = 'animation')) `
	// Plan for the viewer's library filters and the length of the exclusion list.
	rows, err := r.pool.Query(ctx, columns+query, append([]any{pgx.QueryExecModeCacheDescribe}, args...)...)
	if err != nil {
		return nil, fmt.Errorf("get taste seed candidates: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[tasteSeedCandidate])
}

// Interleave the catalog by first genre, preserving rank within a round.
func interleaveByGenre(ranked []tasteSeedCandidate) {
	rounds := make(map[string]int, len(ranked))
	seen := map[string]int{}
	for _, c := range ranked {
		rounds[c.ID] = seen[c.FirstGenre]
		seen[c.FirstGenre]++
	}
	sort.SliceStable(ranked, func(i, j int) bool { return rounds[ranked[i].ID] < rounds[ranked[j].ID] })
}

// Each six slots have two weekly titles and one local hit. Reserve these
// before filling the rest from the catalog so overlaps and missing feeds
// cannot cause duplicate cards or gaps. Diversity limits are preferences,
// so even a library of one genre or media type can fill the page.
func mixTasteSeed(ranked, trending, local []tasteSeedCandidate) []string {
	interleaveByGenre(ranked)
	seen := make(map[string]bool)
	var ids []string
	for len(ids) < tasteSeedPoolSize {
		genres, types, decades := map[string]int{}, map[string]int{}, map[int]int{}
		// Only the opening grid precedes any picks. Leave later candidate
		// pools broad so viewers who choose anime can get more of it.
		opening := len(ids) == 0
		anime := 0
		pick := func(pool []tasteSeedCandidate, allowFallback bool) string {
			var best tasteSeedCandidate
			bestCost := 16
			for _, item := range pool {
				if seen[item.ID] {
					continue
				}
				cost := 0
				if opening && item.Anime && anime >= tasteSeedOpeningAnime {
					if !allowFallback {
						continue
					}
					cost += 8
				}
				if types[item.MediaType] >= 17 {
					cost += 4
				}
				if genres[item.FirstGenre] >= 3 {
					cost += 2
				}
				if decades[item.Decade] >= 12 {
					cost++
				}
				if cost < bestCost {
					best, bestCost = item, cost
				}
				if cost == 0 {
					break
				}
			}
			if best.ID != "" {
				seen[best.ID] = true
				if best.Anime {
					anime++
				}
				genres[best.FirstGenre]++
				types[best.MediaType]++
				decades[best.Decade]++
			}
			return best.ID
		}
		var page [30]string
		// Reserve the weekly matches before local hits compete for the
		// same titles or the opening grid's discovery slots.
		for i := range page {
			if i%3 == 1 {
				page[i] = pick(trending, false)
			}
		}
		for i := range page {
			if i%6 == 3 {
				page[i] = pick(local, false)
			}
		}
		before := len(ids)
		for _, id := range page {
			if id == "" {
				id = pick(ranked, true)
			}
			if id != "" {
				ids = append(ids, id)
			}
		}
		if len(ids)-before < len(page) {
			break
		}
	}
	return ids
}
