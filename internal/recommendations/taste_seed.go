package recommendations

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// tasteSeedGenreRoundRobinBase is how many of the picker's best candidates
// are interleaved by genre, so its first pages show every genre's leader
// rather than the server's most-watched genres only.
const tasteSeedGenreRoundRobinBase = 600

// TasteSeedEngagementRefresh reports one RefreshTasteSeedEngagement run.
type TasteSeedEngagementRefresh struct {
	// Titles is how many titles were watched in the window.
	Titles int64 `json:"titles"`
	// Changed is how many rows were added or got a new count or rank.
	Changed int64 `json:"changed"`
	// Removed is how many titles nobody watched in the window any more.
	Removed int64 `json:"removed"`
}

// tasteSeedOrderSQL is the picker's order after engagement, over media_items
// aliased mi: catalogRatingOrderSQL, then year and content ID.
var tasteSeedOrderSQL = catalogRatingOrderSQL + `, mi.year DESC NULLS LAST, mi.content_id`

// refreshTasteSeedEngagementQuery rewrites taste_seed_engagement to the
// distinct profiles that watched each title in the last 180 days, episodes
// counted toward their series, and ranks those titles in the picker's order:
// most watchers first, then tasteSeedOrderSQL. It writes only rows whose
// count or rank changed, so a quiet server's refresh leaves the table as it
// was.
var refreshTasteSeedEngagementQuery = fmt.Sprintf(`
	WITH %s,
	counts AS (
		SELECT item_id, COUNT(DISTINCT watcher_id)::int AS watchers
		FROM   watched_activity
		WHERE  updated_at > NOW() - INTERVAL '180 days'
		GROUP  BY item_id
	),
	ranked AS (
		SELECT c.item_id, c.watchers,
		       ROW_NUMBER() OVER (ORDER BY c.watchers DESC, %s) AS rank
		FROM   counts c
		JOIN   media_items mi ON mi.content_id = c.item_id
	),
	changed AS (
		INSERT INTO taste_seed_engagement (content_id, watchers, rank)
		SELECT item_id, watchers, rank FROM ranked
		ON CONFLICT (content_id) DO UPDATE SET watchers = EXCLUDED.watchers, rank = EXCLUDED.rank
		WHERE  (taste_seed_engagement.watchers, taste_seed_engagement.rank) <> (EXCLUDED.watchers, EXCLUDED.rank)
		RETURNING 1
	),
	removed AS (
		DELETE FROM taste_seed_engagement t
		WHERE  NOT EXISTS (SELECT 1 FROM ranked r WHERE r.item_id = t.content_id)
		RETURNING 1
	)
	SELECT (SELECT COUNT(*) FROM ranked), (SELECT COUNT(*) FROM changed), (SELECT COUNT(*) FROM removed)`,
	watchedActivityCTE, tasteSeedOrderSQL)

// RefreshTasteSeedEngagement recounts the server engagement the taste-seed
// picker ranks by (see refreshTasteSeedEngagementQuery). Refreshes are
// serialized across the cluster, so a manual run that overlaps a scheduled
// one waits for it instead of racing its writes.
func (r *Repo) RefreshTasteSeedEngagement(ctx context.Context) (TasteSeedEngagementRefresh, error) {
	var res TasteSeedEngagementRefresh
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return res, fmt.Errorf("begin taste seed engagement refresh: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('taste_seed_engagement', 0))`); err != nil {
		return res, fmt.Errorf("lock taste seed engagement: %w", err)
	}
	if err := tx.QueryRow(ctx, refreshTasteSeedEngagementQuery).Scan(&res.Titles, &res.Changed, &res.Removed); err != nil {
		return res, fmt.Errorf("refresh taste seed engagement: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return res, fmt.Errorf("commit taste seed engagement refresh: %w", err)
	}
	return res, nil
}

// tasteSeedCandidateQuery builds the taste-seed picker query, which answers
// each candidate's content ID and first genre in rank order: server
// engagement, then rating reliability and rating, then recency, then content
// ID. conditions are the caller's predicates over media_items aliased mi,
// with recommendableMediaTypes bound at $1; limit and offset bind at limitArg
// and limitArg+1.
//
// Only the first limit+offset candidates are read, from two index walks.
// Engaged titles come first, walked down idx_taste_seed_engagement_rank in
// the order the last refresh stored, each checked against conditions as it
// is read. Only when they cannot fill the page do the rest follow, as
// unwatched titles in tasteSeedOrderSQL: each media type is walked down
// idx_media_items_type_catalog_rank, skipping engaged titles, and only ties
// within that index are sorted by year. Both walks read the snapshot as of
// the statement's start, so a refresh that commits meanwhile cannot place a
// title in both or neither.
func tasteSeedCandidateQuery(conditions []string, limitArg int) string {
	conditions = append([]string{
		recommendationItemEligibilityWhereClause("mi"),
		"mi.poster_path IS NOT NULL",
		"mi.poster_path <> ''",
	}, conditions...)
	where := strings.Join(conditions, " AND ")
	depth := fmt.Sprintf("($%d::bigint + $%d::bigint)", limitArg, limitArg+1)
	return fmt.Sprintf(`
		WITH engaged AS MATERIALIZED (
			SELECT e.rank, mi.content_id, COALESCE(mi.genres[1], '') AS first_genre
			FROM   taste_seed_engagement e
			JOIN   media_items mi ON mi.content_id = e.content_id
			WHERE  mi.type = ANY($1) AND %[1]s
			ORDER  BY e.rank
			LIMIT  %[2]s
		)
		SELECT c.content_id, c.first_genre
		FROM (
			SELECT 0 AS phase, rank AS pos, content_id, first_genre FROM engaged
			UNION ALL
			SELECT 1, ROW_NUMBER() OVER (ORDER BY u.notable DESC, u.tier DESC, u.imdb DESC NULLS LAST, u.tmdb DESC NULLS LAST, u.year DESC NULLS LAST, u.content_id),
			       u.content_id, u.first_genre
			FROM   unnest($1::text[]) AS t(type)
			CROSS  JOIN LATERAL (
				SELECT mi.content_id, COALESCE(mi.genres[1], '') AS first_genre,
				       %[3]s AS notable, %[4]s AS tier, %[5]s AS imdb, %[6]s AS tmdb, mi.year
				FROM   media_items mi
				WHERE  mi.type = t.type AND %[1]s
				  AND  NOT EXISTS (SELECT 1 FROM taste_seed_engagement e WHERE e.content_id = mi.content_id)
				ORDER  BY %[7]s
				LIMIT  %[2]s
			) u
			WHERE  (SELECT COUNT(*) FROM engaged) < %[2]s
		) c
		ORDER  BY c.phase, c.pos
		LIMIT  $%[8]d OFFSET $%[9]d`,
		where, depth, notableSQL, ratingTierSQL, guardedIMDbRatingSQL, guardedTMDBRatingSQL, tasteSeedOrderSQL, limitArg, limitArg+1)
}

// tasteSeedCandidate is a picker candidate and its first genre: the first
// genre its provider lists, not a true primary genre.
type tasteSeedCandidate struct {
	id, firstGenre string
}

// interleaveByGenre reorders ranked candidates genre by genre: every first
// genre's best candidate, then every genre's second, and so on, each round
// in rank order.
func interleaveByGenre(ranked []tasteSeedCandidate) []string {
	rounds := make([]int, len(ranked))
	seen := map[string]int{}
	for i, c := range ranked {
		rounds[i] = seen[c.firstGenre]
		seen[c.firstGenre]++
	}
	order := make([]int, len(ranked))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return rounds[order[a]] < rounds[order[b]] })
	ids := make([]string, len(order))
	for i, idx := range order {
		ids[i] = ranked[idx].id
	}
	return ids
}

// GetTasteSeedCandidates returns a page of content IDs of
// recommendableMediaTypes for the taste-seeding picker. Candidates rank by
// server engagement (profiles that watched them in the last 180 days, as of
// the last RefreshTasteSeedEngagement), then rating reliability and rating
// score, then recency. This keeps fresh servers from front-loading
// single-vote TMDB 10.0 obscurities while established servers prioritize
// what users actually watch. The best tasteSeedGenreRoundRobinBase
// candidates come first, interleaved by genre (see interleaveByGenre); the
// rest follow in rank order, so paging continues through the whole catalog.
// Items without a poster are excluded, and so are those filter does not
// admit, so a restricted profile gets full pages of titles it can pick.
func (r *Repo) GetTasteSeedCandidates(ctx context.Context, filter catalog.AccessFilter, limit, offset int) ([]string, error) {
	if limit <= 0 || (filter.AllowedLibraryIDs != nil && len(filter.AllowedLibraryIDs) == 0) {
		return []string{}, nil
	}
	offset = max(offset, 0)
	ids := make([]string, 0, limit)
	if offset < tasteSeedGenreRoundRobinBase {
		base, err := r.tasteSeedCandidates(ctx, filter, tasteSeedGenreRoundRobinBase, 0)
		if err != nil {
			return nil, err
		}
		interleaved := interleaveByGenre(base)
		ids = append(ids, interleaved[min(offset, len(interleaved)):min(offset+limit, len(interleaved))]...)
		if len(base) < tasteSeedGenreRoundRobinBase {
			return ids, nil
		}
	}
	// Past the base, positions match rank order.
	if from := max(offset, tasteSeedGenreRoundRobinBase); offset+limit > from {
		rest, err := r.tasteSeedCandidates(ctx, filter, offset+limit-from, from)
		if err != nil {
			return nil, err
		}
		for _, c := range rest {
			ids = append(ids, c.id)
		}
	}
	return ids, nil
}

// tasteSeedCandidates reads limit picker candidates in rank order from offset.
func (r *Repo) tasteSeedCandidates(ctx context.Context, filter catalog.AccessFilter, limit, offset int) ([]tasteSeedCandidate, error) {
	var conditions []string
	args := []any{recommendableMediaTypes}
	argIdx := 2
	catalog.ApplyLibraryAccessFilter("mi.content_id", filter, &conditions, &args, &argIdx)
	catalog.ApplyMaturityLimits("mi", filter, &conditions, &args, &argIdx)
	args = append(args, limit, offset)

	rows, err := r.pool.Query(ctx, tasteSeedCandidateQuery(conditions, argIdx), args...)
	if err != nil {
		return nil, fmt.Errorf("get taste seed candidates: %w", err)
	}
	defer rows.Close()

	candidates := make([]tasteSeedCandidate, 0, limit)
	for rows.Next() {
		var c tasteSeedCandidate
		if err := rows.Scan(&c.id, &c.firstGenre); err != nil {
			return nil, fmt.Errorf("scan taste seed candidate: %w", err)
		}
		candidates = append(candidates, c)
	}
	return candidates, rows.Err()
}
