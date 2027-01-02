package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/librarykind"
	"github.com/Silo-Server/silo-server/internal/models"
)

const (
	recentTVTypeEpisode = "episode"
	recentTVTypeSeries  = "series"

	// recentTVArrivalGap is how long a show's arrivals stay one availability
	// event: an episode first seen within this gap of the show's previous
	// arrival joins that event, so a chain of imports (Sonarr sends one per
	// episode) becomes one series card instead of one card per episode.
	recentTVArrivalGap = 2 * time.Hour
)

// RecentTVTarget is one card-producing TV availability event: a run of a
// show's episode arrivals with no gap longer than recentTVArrivalGap. An event
// with one episode targets that episode; a larger event targets the series. By
// default, separate events remain separate even when two multi-episode events
// target the same show; RecentTVQuery.UniqueTargets can collapse them for keyed
// rows.
type RecentTVTarget struct {
	ContentID string
	// SeriesID is the show the event belongs to: ContentID itself on a series
	// target.
	SeriesID string
	EventID  string
	Type     string
	AddedAt  time.Time
	// PlayContentID is a profile-INDEPENDENT anchor hint: the episode this
	// availability event is about. It ignores progress and other per-profile
	// state. (Events form only from arrivals within the playback-quality
	// ceiling, so the resolved-list cache keys recently added rows by the
	// normalized ceiling.) Feed it to PlayableTargetResolver as
	// PlayableTargetInput.PreferredContentID; that post-cache, profile-aware
	// pass is the only authority on the final play target.
	PlayContentID string
}

// RecentTVQuery describes one page of Plex-style recently-added TV events.
type RecentTVQuery struct {
	LibraryIDs    []int
	Access        AccessFilter
	NamePrefix    string
	SnapshotAt    *time.Time
	Limit         int
	Offset        int
	SkipTotal     bool
	UniqueTargets bool // collapse repeated target content IDs, keeping the newest event
	CursorPaging  bool
	After         *QueryCursor
	Seek          *int // explicit zero-based jump; ordinary continuation never uses OFFSET
}

// RecentTVRepository resolves arrival-grouped episode availability into
// episode or series card targets.
type RecentTVRepository struct {
	pool *pgxpool.Pool
}

func NewRecentTVRepository(pool *pgxpool.Pool) *RecentTVRepository {
	return &RecentTVRepository{pool: pool}
}

// recentTVFilterTypeScope maps a section's configured filter_type onto TV event
// grouping. An empty filter type leaves the decision to the library types;
// "series" opts in explicitly; every other configured type ("movie",
// "episode", "season", …) must keep the plain recently-added query, which is
// the only path that applies the type filter itself.
func recentTVFilterTypeScope(filterType string) (explicitSeries bool, tvEligible bool) {
	switch strings.ToLower(strings.TrimSpace(filterType)) {
	case "":
		return false, true
	case recentTVTypeSeries:
		return true, true
	default:
		return false, false
	}
}

// ResolveRecentTVLibraryIDs decides whether a recently-added section is
// exclusively TV-targeted and returns the effective visible TV libraries.
// filterType is the section's configured filter_type: an explicit "series"
// scope may include mixed libraries and TV libraries typed with an alias such
// as "tv", an empty scope requires every requested library to be a dedicated
// series library, and any other type is not TV scoped at all because event
// grouping cannot honor it.
func ResolveRecentTVLibraryIDs(
	ctx context.Context,
	pool *pgxpool.Pool,
	requested []int,
	filterType string,
	access AccessFilter,
) ([]int, bool, error) {
	explicitSeries, tvEligible := recentTVFilterTypeScope(filterType)
	if !tvEligible {
		return nil, false, nil
	}
	if pool == nil {
		return nil, false, nil
	}
	requested = uniquePositiveInts(requested)
	if len(requested) == 0 && !explicitSeries {
		return nil, false, nil
	}

	conditions := []string{"enabled = true"}
	args := []any{}
	if len(requested) > 0 {
		conditions = append(conditions, "id = ANY($1)")
		args = append(args, requested)
	}
	rows, err := pool.Query(ctx, `
		SELECT id, type
		FROM media_folders
		WHERE `+strings.Join(conditions, " AND ")+`
		ORDER BY id ASC
	`, args...)
	if err != nil {
		return nil, false, fmt.Errorf("listing TV recent libraries: %w", err)
	}
	defer rows.Close()

	byID := make(map[int]string)
	for rows.Next() {
		var id int
		var libraryType string
		if err := rows.Scan(&id, &libraryType); err != nil {
			return nil, false, fmt.Errorf("scanning TV recent library: %w", err)
		}
		byID[id] = strings.ToLower(strings.TrimSpace(libraryType))
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("iterating TV recent libraries: %w", err)
	}

	if !explicitSeries {
		if len(byID) != len(requested) {
			return nil, false, nil
		}
		for _, id := range requested {
			if byID[id] != recentTVTypeSeries {
				return nil, false, nil
			}
		}
	}

	ids := make([]int, 0, len(byID))
	for id, libraryType := range byID {
		if libraryType == recentTVTypeSeries || (explicitSeries && (librarykind.IsTV(libraryType) || librarykind.IsMixed(libraryType))) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return []int{}, true, nil
	}
	ids, none := access.LibraryScope(ids)
	if none {
		return []int{}, true, nil
	}
	return sortedUniqueInts(ids), true, nil
}

// RecentLibrarySplit divides the libraries of a recently-added row that is not
// confined to TV. TV holds the dedicated series libraries, whose cards come
// from arrival-event grouping; Other holds every remaining library, read by the
// plain recently-added query.
type RecentLibrarySplit struct {
	TV    []int
	Other []int
}

// SplitRecentLibraries reads the enabled libraries among requested (every
// enabled library when requested is empty), limits them to the viewer's
// library scope, and splits them into TV and other libraries, each in ID
// order. videoOnly keeps only movie, TV, and mixed libraries, dropping
// audiobook, ebook, podcast, manga, and unknown library types.
func SplitRecentLibraries(
	ctx context.Context,
	pool *pgxpool.Pool,
	requested []int,
	videoOnly bool,
	access AccessFilter,
) (RecentLibrarySplit, error) {
	var split RecentLibrarySplit
	if pool == nil {
		return split, nil
	}
	scope, none := access.LibraryScope(uniquePositiveInts(requested))
	if none {
		return split, nil
	}

	conditions := []string{"enabled = true"}
	args := []any{}
	if scope != nil {
		args = append(args, scope)
		conditions = append(conditions, fmt.Sprintf("id = ANY($%d)", len(args)))
	} else if len(access.DisabledLibraryIDs) > 0 {
		// A nil scope is "every library"; LibraryScope leaves the disabled
		// exclusion to the caller in that case.
		args = append(args, access.DisabledLibraryIDs)
		conditions = append(conditions, fmt.Sprintf("NOT (id = ANY($%d))", len(args)))
	}
	rows, err := pool.Query(ctx, `
		SELECT id, type
		FROM media_folders
		WHERE `+strings.Join(conditions, " AND ")+`
		ORDER BY id ASC
	`, args...)
	if err != nil {
		return split, fmt.Errorf("listing recent libraries: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var id int
		var libraryType string
		if err := rows.Scan(&id, &libraryType); err != nil {
			return split, fmt.Errorf("scanning recent library: %w", err)
		}
		switch {
		case strings.ToLower(strings.TrimSpace(libraryType)) == recentTVTypeSeries:
			split.TV = append(split.TV, id)
		case !videoOnly || librarykind.IsMovie(libraryType) || librarykind.IsTV(libraryType) || librarykind.IsMixed(libraryType):
			// TV aliases such as "tv" are not event-grouped (see
			// ResolveRecentTVLibraryIDs) but still belong in a video row.
			split.Other = append(split.Other, id)
		}
	}
	if err := rows.Err(); err != nil {
		return split, fmt.Errorf("iterating recent libraries: %w", err)
	}
	return split, nil
}

// List returns one page after event grouping. UniqueTargets collapses repeated
// target content IDs before counting and pagination; otherwise each arrival
// event remains independently addressable.
func (r *RecentTVRepository) List(ctx context.Context, q RecentTVQuery) ([]RecentTVTarget, int, bool, error) {
	if r == nil || r.pool == nil || len(q.LibraryIDs) == 0 {
		return []RecentTVTarget{}, 0, false, nil
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 20
	}
	if q.Offset < 0 {
		q.Offset = 0
	}

	if q.CursorPaging {
		q.Offset = 0
		if q.Seek != nil {
			if *q.Seek < 0 || *q.Seek > 10000000 {
				return nil, 0, false, fmt.Errorf("jump index must be between 0 and 10000000")
			}
			q.After = nil
			if *q.Seek > 0 {
				boundaryQuery := q
				boundaryQuery.CursorPaging, boundaryQuery.Seek = false, nil
				boundaryQuery.Limit, boundaryQuery.Offset = 1, *q.Seek-1
				boundary, total, _, err := r.List(ctx, boundaryQuery)
				if err != nil {
					return nil, 0, false, err
				}
				if len(boundary) == 0 {
					return []RecentTVTarget{}, total, false, nil
				}
				q.After = recentTVCursor(boundary[0], *q.Seek)
			}
		}
	}

	c := buildRecentTVConditions(q, true)
	args, argIdx := c.args, c.argIdx
	episodeRowConditions, eventWhere, eventKeyFilter, seriesConditions := c.episodeRows, c.eventWhere, c.eventKeyFilter, c.series

	pageWhere := ""
	if q.CursorPaging {
		predicate, cursorArgs, err := cursorSeekSQL(recentTVCursorTerms(), q.After, argIdx)
		if err != nil {
			return nil, 0, false, err
		}
		if predicate != "" {
			pageWhere = "WHERE " + predicate
		}
		args = append(args, cursorArgs...)
		argIdx += len(cursorArgs)
	}
	fetchLimit := limit
	if q.SkipTotal || q.CursorPaging {
		fetchLimit++
	}
	limitIdx := argIdx
	offsetIdx := argIdx + 1
	args = append(args, fetchLimit, q.Offset)

	fromClause := "FROM totals\n\t\tLEFT JOIN page ON true"
	totalColumn := ", totals.total_count"
	if q.SkipTotal {
		fromClause = "FROM page"
		totalColumn = ""
	}

	// Two query shapes with identical results. The hot no-prefix path finds
	// and ranks every event from narrow (series, arrival, episode) rows, then
	// computes the expensive per-event columns (episode counts, anchor
	// episodes) for the requested page only. A name prefix filters events by
	// per-episode title, which changes which rows count toward each event and
	// cannot move past the aggregation, so that path keeps the single-pass
	// shape.
	var sqlText string
	if strings.TrimSpace(q.NamePrefix) == "" {
		if q.UniqueTargets || q.CursorPaging {
			totalsCTE := `,
			totals AS (
				SELECT COUNT(*)::int AS total_count FROM selected_target_keys
			)`
			if q.SkipTotal {
				totalsCTE = ""
			}
			sqlText = buildRecentTVNoPrefixQuery(
				recentTVKeysQuery{
					episodeConditions: episodeRowConditions,
					arrivalRowsSQL:    recentTVArrivalRowsSQL(episodeRowConditions),
					eventKeyFilter:    eventKeyFilter,
					seriesWithoutEpisodesSQL: recentTVSeriesWithoutEpisodesSQL(seriesConditions,
						c.seriesProbe("SELECT 1 FROM raw_event_keys rek WHERE rek.series_id = mi.content_id")),
					limitIdx:      limitIdx,
					offsetIdx:     offsetIdx,
					totalsCTE:     totalsCTE,
					totalColumn:   totalColumn,
					fromClause:    fromClause,
					uniqueTargets: q.UniqueTargets,
					pageWhere:     pageWhere,
				},
			)
		} else {
			totalsCTE := `,
		totals AS (
			SELECT ((SELECT COUNT(*) FROM event_keys) + (SELECT COUNT(*) FROM series_without_episode_events))::int AS total_count
		)`
			if q.SkipTotal {
				totalsCTE = ""
			}
			sqlText = fmt.Sprintf(`
		WITH raw_event_keys AS MATERIALIZED (
			-- Narrow first pass: one row per (series, arrival event) carrying
			-- only its bounds. It deliberately applies only
			-- folder/snapshot/file conditions: the
			-- series_without_episode_events anti-join must see every series
			-- with any present episode file, not only series the caller may
			-- surface. Series-level access conditions apply in event_keys.
			SELECT series_id, event_start, MAX(first_seen_at) AS added_at
			FROM (%[7]s) arrival_events
			GROUP BY series_id, event_start
		),
		event_keys AS (
			SELECT rek.series_id, rek.event_start, rek.added_at
			FROM raw_event_keys rek
			%[2]s
		),
		series_without_episode_events AS MATERIALIZED (
			SELECT mi.content_id AS series_id,
			       MAX(mil.first_seen_at) AS added_at
			FROM media_item_libraries mil
			JOIN media_items mi ON mi.content_id = mil.content_id
			WHERE %[3]s
			  AND NOT EXISTS (
				%[8]s
			  )
			GROUP BY mi.content_id
		),
		page_keys AS MATERIALIZED (
			-- rank() (not row_number) keeps added_at ties together, so the
			-- fully tiebroken ORDER BY on the page below still sees every
			-- event that could land on it.
			SELECT series_id, event_start, added_at
			FROM (
				SELECT series_id, event_start, added_at,
				       rank() OVER (ORDER BY added_at DESC) AS added_rank
				FROM (
					SELECT series_id, event_start, added_at FROM event_keys
					UNION ALL
					SELECT series_id, NULL::timestamptz, added_at FROM series_without_episode_events
				) keys
			) ranked
			WHERE added_rank <= $%[4]d::bigint + $%[5]d::bigint
		),
		episode_events AS (
			SELECT pk.series_id, pk.event_start, agg.added_at, agg.episode_count, agg.episode_id, agg.anchor_season_number
			FROM page_keys pk
			CROSS JOIN LATERAL (
				-- An event's arrivals are exactly the series' rows inside its
				-- time bounds: events of one series never overlap.
				SELECT MAX(el.first_seen_at) AS added_at,
				       COUNT(DISTINCT el.episode_id) AS episode_count,
				       (array_agg(el.episode_id ORDER BY el.first_seen_at DESC, e.season_number DESC, e.episode_number DESC, el.episode_id ASC))[1] AS episode_id,
				       (array_agg(e.season_number ORDER BY el.first_seen_at DESC, e.season_number DESC, e.episode_number DESC, el.episode_id ASC))[1] AS anchor_season_number
				FROM episodes e
				JOIN episode_libraries el
				  ON el.episode_id = e.content_id
				 AND el.first_seen_at BETWEEN pk.event_start AND pk.added_at
				WHERE e.series_id = pk.series_id
				  AND %[1]s
			) agg
			-- An aggregate over zero rows still returns one row; this keeps
			-- the series_without_episode_events keys (no availability rows)
			-- out of the episode-event branch.
			WHERE agg.episode_count > 0
		),
		all_events AS (
			SELECT CASE WHEN episode_count = 1 THEN episode_id ELSE series_id END AS target_id,
			       CASE WHEN episode_count = 1 THEN 'episode'::text ELSE 'series'::text END AS target_type,
			       added_at,
			       event_start,
			       series_id,
			       anchor_season_number,
			       CASE WHEN episode_count = 1 THEN episode_id END AS single_episode_id
			FROM episode_events
			UNION ALL
			SELECT swe.series_id, 'series'::text, swe.added_at, NULL::timestamptz, swe.series_id, NULL::integer, NULL::text
			FROM series_without_episode_events swe
			JOIN page_keys pk ON pk.series_id = swe.series_id AND pk.event_start IS NULL
		)%[6]s,
		page AS (
			SELECT target_id, target_type, added_at, event_start, series_id, anchor_season_number, single_episode_id
			FROM all_events
			ORDER BY added_at DESC, target_type ASC, target_id ASC, event_start ASC NULLS FIRST
			LIMIT $%[4]d OFFSET $%[5]d
		)
			`, episodeRowConditions, eventKeyFilter, seriesConditions, limitIdx, offsetIdx, totalsCTE,
				recentTVArrivalEventsSQL(recentTVArrivalRowsSQL(episodeRowConditions)),
				c.seriesProbe("SELECT 1 FROM raw_event_keys rek WHERE rek.series_id = mi.content_id"))
			sqlText += buildRecentTVResultQuery(totalColumn, fromClause)
		}
	} else {
		totalsCTE := `,
		totals AS (
			SELECT COUNT(*)::int AS total_count FROM filtered
		)`
		if q.SkipTotal {
			totalsCTE = ""
		}
		filteredSQL := `SELECT target_id, target_type, added_at, event_start, series_id, anchor_season_number, single_episode_id
			FROM all_events`
		if q.UniqueTargets {
			filteredSQL = `SELECT DISTINCT ON (target_id)
				target_id, target_type, added_at, event_start, series_id, anchor_season_number, single_episode_id
			FROM all_events
			ORDER BY target_id, added_at DESC, target_type ASC, event_start ASC NULLS FIRST`
		}
		sqlText = fmt.Sprintf(`
		WITH available_episode_rows AS MATERIALIZED (
			-- One shared pass over the availability rows for the requested
			-- libraries. It deliberately carries only folder/snapshot/file
			-- conditions: the series_without_episode_events anti-join below
			-- must see every series with any present episode file, not only
			-- series the caller may surface, so a series never turns into a
			-- bare "series added" event just because its episodes were
			-- filtered for this caller. Series-level access and name-prefix
			-- conditions apply in episode_events instead, after arrival
			-- events are formed, so a name prefix never splits an event.
			%s
		),
		episode_events AS (
			SELECT aer.series_id,
			       aer.event_start,
			       MAX(aer.first_seen_at) AS added_at,
			       COUNT(DISTINCT aer.episode_id) AS episode_count,
			       (array_agg(aer.episode_id ORDER BY aer.first_seen_at DESC, aer.season_number DESC, aer.episode_number DESC, aer.episode_id ASC))[1] AS episode_id,
			       (array_agg(aer.season_number ORDER BY aer.first_seen_at DESC, aer.season_number DESC, aer.episode_number DESC, aer.episode_id ASC))[1] AS anchor_season_number
			FROM available_episode_rows aer
			JOIN media_items si ON si.content_id = aer.series_id
			WHERE %s
			GROUP BY aer.series_id, aer.event_start
		),
		series_without_episode_events AS (
			SELECT mi.content_id AS series_id,
			       NULL::timestamptz AS event_start,
			       MAX(mil.first_seen_at) AS added_at,
			       0::bigint AS episode_count,
			       NULL::text AS episode_id,
			       NULL::integer AS anchor_season_number
			FROM media_item_libraries mil
			JOIN media_items mi ON mi.content_id = mil.content_id
			WHERE %s
			  AND NOT EXISTS (
				%s
			  )
			GROUP BY mi.content_id
		),
		all_events AS (
			SELECT CASE WHEN episode_count = 1 THEN episode_id ELSE series_id END AS target_id,
			       CASE WHEN episode_count = 1 THEN 'episode'::text ELSE 'series'::text END AS target_type,
			       added_at,
			       event_start,
			       series_id,
			       anchor_season_number,
			       CASE WHEN episode_count = 1 THEN episode_id END AS single_episode_id
			FROM episode_events
			UNION ALL
			SELECT series_id, 'series'::text, added_at, NULL::timestamptz, series_id, NULL::integer, NULL::text
			FROM series_without_episode_events
		),
		filtered AS (
			%s
		)%s,
		page AS (
			SELECT target_id, target_type, added_at, event_start, series_id, anchor_season_number, single_episode_id
			FROM filtered
			%s
			ORDER BY added_at DESC, target_type ASC, target_id ASC, event_start ASC NULLS FIRST
			LIMIT $%d OFFSET $%d
		)
		`, recentTVArrivalEventsSQL(`SELECT el.episode_id,
			       el.first_seen_at,
			       e.series_id,
			       e.season_number,
			       e.episode_number,
			       e.title AS episode_title
			FROM episode_libraries el
			JOIN episodes e ON e.content_id = el.episode_id
			WHERE `+episodeRowConditions),
			eventWhere, seriesConditions,
			c.seriesProbe("SELECT 1 FROM available_episode_rows aer WHERE aer.series_id = mi.content_id"),
			filteredSQL, totalsCTE, pageWhere, limitIdx, offsetIdx)
		sqlText += buildRecentTVResultQuery(totalColumn, fromClause)
	}

	targets, total, err := queryRecentTVTargets(ctx, r.pool, sqlText, args, !q.SkipTotal, limit)
	if err != nil {
		return nil, 0, false, err
	}
	if q.SkipTotal || q.CursorPaging {
		hasMore := len(targets) > limit
		if hasMore {
			targets = targets[:limit]
		}
		return targets, total, hasMore, nil
	}
	return targets, total, q.Offset+len(targets) < total, nil
}

// ListNewest returns the newest unique card targets, the home row's
// UniqueTargets page, without grouping the whole library. It reports whether
// more targets exist instead of counting them. Only LibraryIDs, Access,
// SnapshotAt, and Limit apply.
//
// It picks a cutoff, the Nth newest availability row, and groups the recent
// arrivals of every show with an arrival at or after it, reaching back far
// enough that each event touching the cutoff is whole (see
// buildRecentTVNewestQuery). Every event whose newest arrival is at or after
// the cutoff belongs to such a show, so those events are exact; older events
// of other shows are not needed to rank them.
// When a window yields too few targets the cutoff moves back. If even the
// largest window falls short, the full List query handles the remaining cases.
func (r *RecentTVRepository) ListNewest(ctx context.Context, q RecentTVQuery) ([]RecentTVTarget, bool, error) {
	if r == nil || r.pool == nil || len(q.LibraryIDs) == 0 {
		return []RecentTVTarget{}, false, nil
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 20
	}
	q = RecentTVQuery{LibraryIDs: sortedUniqueInts(q.LibraryIDs), Access: q.Access, SnapshotAt: q.SnapshotAt, Limit: limit}

	targets, found, err := r.listNewestBounded(ctx, q)
	if err != nil || found {
		if len(targets) > limit {
			return targets[:limit], true, err
		}
		return targets, false, err
	}
	q.UniqueTargets, q.SkipTotal = true, true
	targets, _, hasMore, err := r.List(ctx, q)
	return targets, hasMore, err
}

// recentTVPreallocMax caps the targets slice preallocated from a request's
// limit; a longer result grows as its rows arrive.
const recentTVPreallocMax = 256

// newRecentTVTargets returns an empty targets slice with room for capacity
// rows, never preallocating more than recentTVPreallocMax. Each make sits
// under its own bound so static analysis sees the limit on the allocation.
func newRecentTVTargets(capacity int) []RecentTVTarget {
	if capacity >= 0 && capacity <= recentTVPreallocMax {
		return make([]RecentTVTarget, 0, capacity)
	}
	return make([]RecentTVTarget, 0, recentTVPreallocMax)
}

const (
	recentTVNewestWindowGrowth = 4
	recentTVNewestMaxWindow    = 8192
)

// listNewestBounded runs the bounded windows of ListNewest. found reports
// that a window produced more than q.Limit targets (targets holds q.Limit+1);
// otherwise the caller must fall back to the full query.
//
// Both statements run with JIT off: the planner prices the per-show lateral
// lookups far above their real cost, which can cross jit_above_cost; compiling
// then costs several times more than executing the few-millisecond query.
func (r *RecentTVRepository) listNewestBounded(ctx context.Context, q RecentTVQuery) (targets []RecentTVTarget, found bool, err error) {
	window := (q.Limit + 1) * recentTVNewestWindowGrowth
	var before *time.Time
	previous := 0
	for window <= recentTVNewestMaxWindow {
		// The last query included every arrival tied at its cutoff, even
		// when a whole import shared one timestamp. Seek strictly past them
		// for the additional rows and look back another window for the floor.
		step := window - previous
		var cutoff, floor *time.Time
		err := queryWithoutJIT(ctx, r.pool, `
			SELECT newest[$2], newest[$3]
			FROM (
				SELECT array_agg(first_seen_at ORDER BY first_seen_at DESC) AS newest
				FROM (
					SELECT recent.first_seen_at
					FROM unnest($1::int[]) AS folder(id)
					CROSS JOIN LATERAL (
						SELECT el.first_seen_at
						FROM episode_libraries el
						WHERE el.media_folder_id = folder.id
						  AND el.first_seen_at < COALESCE($4::timestamptz, 'infinity')
						ORDER BY el.first_seen_at DESC
						LIMIT $3
					) recent
					ORDER BY recent.first_seen_at DESC
					LIMIT $3
				) top
			) arrivals
		`, []any{q.LibraryIDs, step, step + window*recentTVNewestLookbackWindows, before}, func(rows pgx.Rows) error {
			return rows.Scan(&cutoff, &floor)
		})
		if err != nil {
			return nil, false, fmt.Errorf("finding recently-added TV cutoff: %w", err)
		}
		if cutoff == nil {
			// Fewer arrivals than the window: grouping everything is the
			// full query's job.
			return nil, false, nil
		}
		sqlText, args := buildRecentTVNewestQuery(q, *cutoff, floor)
		page := recentTVTargetRows{targets: newRecentTVTargets(q.Limit + 1)}
		if err := queryWithoutJIT(ctx, r.pool, sqlText, args, page.scan); err != nil {
			return nil, false, fmt.Errorf("listing recently-added TV events: %w", err)
		}
		if len(page.targets) > q.Limit {
			return page.targets, true, nil
		}
		// A bulk import can fill a window with just a few shows. Use the
		// remaining budget before falling back to grouping the entire library.
		if window == recentTVNewestMaxWindow {
			break
		}
		before = cutoff
		previous = window
		window = min(window*recentTVNewestWindowGrowth, recentTVNewestMaxWindow)
	}
	return nil, false, nil
}

const (
	// recentTVNewestLookback is how far before its cutoff a ListNewest window
	// reads arrivals (see buildRecentTVNewestQuery). It must exceed
	// recentTVArrivalGap; a day settles all but day-long import chains.
	recentTVNewestLookback = 24 * time.Hour
	// recentTVNewestLookbackWindows caps that read at this many windows of
	// arrivals before the cutoff. Just after a bulk import or a first scan, a
	// day holds far more arrivals than the active shows' histories: the
	// lookback then starts at that floor, and those shows read their whole
	// history instead.
	recentTVNewestLookbackWindows = 1
)

// buildRecentTVNewestQuery renders one ListNewest window: unique targets whose
// newest arrival is at or after cutoff, grouped from the recent arrivals of
// the shows active since cutoff. The lookback starts recentTVNewestLookback
// before cutoff, or at floor when that is later (nil: no floor). floor must not
// be after cutoff, or arrivals between them would go unread.
func buildRecentTVNewestQuery(q RecentTVQuery, cutoff time.Time, floor *time.Time) (string, []any) {
	c := buildRecentTVConditions(q, false)
	args := append(c.args, cutoff, q.Limit+1, 0, floor)
	cutoffIdx, limitIdx, offsetIdx, floorIdx := c.argIdx, c.argIdx+1, c.argIdx+2, c.argIdx+3
	// GREATEST ignores a NULL floor.
	lookbackStart := fmt.Sprintf("GREATEST($%d::timestamptz - interval '%d seconds', $%d::timestamptz)", cutoffIdx, int64(recentTVNewestLookback/time.Second), floorIdx)
	// DISTINCT runs once over the few index rows past the cutoff. Shows the
	// caller cannot see are skipped here, not after grouping, so a restricted
	// profile's windows stay as cheap as an open one's.
	//
	// recent reads the libraries' arrivals since the lookback start through
	// their arrival-time index and keeps the active shows' ones, so a show
	// with years of episodes costs only its latest ones. Grouping them gives
	// every event the full history gives, except that the first event may be
	// cut short: an event is exact when it starts at least recentTVArrivalGap
	// after the lookback start, because an earlier arrival within the gap
	// would then also be read. A show whose event reaching the cutoff starts
	// sooner (an import chain running for a day, or a show active during a
	// bulk import that moved the lookback start up to the floor) reads its
	// whole history instead.
	arrivalRows := fmt.Sprintf(`WITH active AS MATERIALIZED (
			SELECT DISTINCT e.series_id
			FROM episode_libraries el
			JOIN episodes e ON e.content_id = el.episode_id
			JOIN media_items si ON si.content_id = e.series_id
			WHERE el.media_folder_id = ANY($1)
			  AND el.first_seen_at >= $%[2]d
			  AND %[3]s
		),
		recent AS MATERIALIZED (%[4]s),
		unsettled AS MATERIALIZED (
			SELECT DISTINCT series_id
			FROM (%[5]s) recent_events
			WHERE first_seen_at >= $%[2]d
			  AND event_start < %[6]s + interval '%[7]d seconds'
		)
		SELECT series_id, episode_id, first_seen_at
		FROM recent
		WHERE series_id NOT IN (SELECT series_id FROM unsettled)
		UNION ALL
		SELECT unsettled.series_id, history.episode_id, history.first_seen_at
		FROM unsettled
		CROSS JOIN LATERAL (
			SELECT el.episode_id, el.first_seen_at
			FROM episodes e
			JOIN episode_libraries el ON el.episode_id = e.content_id
			WHERE e.series_id = unsettled.series_id
			  AND %[1]s
		) history`, c.episodeRows, cutoffIdx, c.eventWhere,
		recentTVArrivalRowsSQL("el.first_seen_at >= "+lookbackStart+"\n\t\t\t  AND e.series_id IN (SELECT series_id FROM active)\n\t\t\t  AND "+c.episodeRows),
		recentTVArrivalEventsSQL("SELECT * FROM recent"), lookbackStart, int64(recentTVArrivalGap/time.Second))
	recentSeries := fmt.Sprintf(`%s
		  AND mi.content_id IN (
			SELECT mil_recent.content_id
			FROM media_item_libraries mil_recent
			WHERE mil_recent.media_folder_id = ANY($1)
			  AND mil_recent.first_seen_at >= $%d
		  )`, c.series, cutoffIdx)
	return buildRecentTVNoPrefixQuery(recentTVKeysQuery{
		episodeConditions: c.episodeRows,
		arrivalRowsSQL:    arrivalRows,
		eventKeyFilter:    c.eventKeyFilter,
		// raw_event_keys covers active shows only, so the anti-join must
		// probe availability directly.
		seriesWithoutEpisodesSQL: recentTVSeriesWithoutEpisodesSQL(recentSeries,
			c.seriesProbe(recentTVSeriesEpisodeRowsProbe(c.episodeRows))),
		limitIdx:      limitIdx,
		offsetIdx:     offsetIdx,
		fromClause:    "FROM page",
		uniqueTargets: true,
		pageWhere:     fmt.Sprintf("WHERE added_at >= $%d", cutoffIdx),
	}), args
}

// recentTVConditions are the SQL fragments and bind arguments every
// recently-added TV query shape shares. $1 is always the requested library IDs.
type recentTVConditions struct {
	args   []any
	argIdx int // next free bind placeholder
	// episodeRows scope availability rows and may only reference el/e/mf_event:
	// series-level access conditions belong in eventWhere so the
	// series_without_episode_events anti-join still sees every series that has
	// any present episode file.
	episodeRows string
	// seriesHasEpisodeRows is the anti-join probe for a series with no
	// availability rows. With a quality ceiling, episodeRows also drops rows
	// whose files exceed it, but a series must still not turn into a bare
	// "series added" card because its episodes were filtered for this caller,
	// so the probe then reads the unfiltered rows directly.
	seriesHasEpisodeRows string
	eventWhere           string // series-level conditions over si (and aer with a name prefix)
	eventKeyFilter       string // join+WHERE applying eventWhere to raw_event_keys rek, or empty
	series               string // conditions over mil/mi for series without episode events
}

// buildRecentTVConditions renders the conditions of q. wholeLibrary tells that
// the query reads every episode of its libraries, not only the newest: owned and
// shared files are then read apart, because an OR over both reads every file on
// the server.
func buildRecentTVConditions(q RecentTVQuery, wholeLibrary bool) recentTVConditions {
	eventFiles, inEventLibrary := "media_files", FileInLibrarySQL("mf_event", "el.media_folder_id")
	if wholeLibrary {
		eventFiles, inEventLibrary = FilesByLibrarySQL, "mf_event.library_id = el.media_folder_id"
	}
	args := []any{sortedUniqueInts(q.LibraryIDs)}
	argIdx := 2
	// episodeRows reads availability rows whose arrival brought a present
	// file; fileCondition narrows that file further.
	var episodeRowScope []string
	episodeRows := func(fileCondition string) string {
		return strings.Join(append([]string{"el.media_folder_id = ANY($1)", `EXISTS (
			SELECT 1 FROM ` + eventFiles + ` mf_event
			WHERE mf_event.episode_id = el.episode_id
			  AND ` + inEventLibrary + `
			  AND mf_event.missing_since IS NULL` + fileCondition + `
		)`}, episodeRowScope...), " AND ")
	}
	eventConditions := []string{}
	seriesConditions := []string{"mil.media_folder_id = ANY($1)", "mi.type = 'series'"}

	if q.SnapshotAt != nil {
		episodeRowScope = append(episodeRowScope, fmt.Sprintf("el.first_seen_at <= $%d", argIdx))
		seriesConditions = append(seriesConditions, fmt.Sprintf("mil.first_seen_at <= $%d", argIdx))
		args = append(args, *q.SnapshotAt)
		argIdx++
	}

	access := q.Access
	access.NamePrefix = ""
	appendLibraryAccessConditions("si.content_id", access, &eventConditions, &args, &argIdx)
	applyAccessFilter("si", AccessFilter{
		MaturityLimits:     access.MaturityLimits,
		ExcludedMediaTypes: access.ExcludedMediaTypes,
	}, &eventConditions, &args, &argIdx)
	appendAllowedContentCondition("si.content_id", access.AllowedContentIDs, &eventConditions, &args, &argIdx)

	appendLibraryAccessConditions("mi.content_id", access, &seriesConditions, &args, &argIdx)
	applyAccessFilter("mi", AccessFilter{
		MaturityLimits:     access.MaturityLimits,
		ExcludedMediaTypes: access.ExcludedMediaTypes,
	}, &seriesConditions, &args, &argIdx)
	appendAllowedContentCondition("mi.content_id", access.AllowedContentIDs, &seriesConditions, &args, &argIdx)

	if prefix := strings.TrimSpace(q.NamePrefix); prefix != "" {
		eventSeries, arg := namePrefixCondition(strings.ReplaceAll(sortTitleKeyExpr, "mi.", "si."), prefix, argIdx)
		eventEpisode, _ := namePrefixCondition(episodeTitleKey("aer.episode_title"), prefix, argIdx)
		eventConditions = append(eventConditions, "("+eventSeries+" OR "+eventEpisode+")")
		seriesCondition, _ := sortTitlePrefixCondition(prefix, argIdx)
		seriesConditions = append(seriesConditions, seriesCondition)
		args = append(args, arg)
		argIdx++
	}
	c := recentTVConditions{
		args:        args,
		argIdx:      argIdx,
		episodeRows: episodeRows(""),
		eventWhere:  "TRUE",
		series:      strings.Join(seriesConditions, " AND "),
	}
	// A viewer with a quality ceiling sees only arrivals they can play: an
	// episode whose files all exceed it has not arrived for them yet.
	if ceiling := MediaFileQualityCeilingSQL("mf_event", q.Access.MaxPlaybackQuality); ceiling != "" {
		c.seriesHasEpisodeRows = recentTVSeriesEpisodeRowsProbe(c.episodeRows)
		c.episodeRows = episodeRows("\n\t\t\t  AND " + ceiling)
	}
	// eventKeyFilter scopes the no-prefix event keys. Without series-level
	// conditions it skips the media_items join: episodes.series_id is a
	// foreign key, so the join could not drop a key.
	if len(eventConditions) > 0 {
		c.eventWhere = strings.Join(eventConditions, " AND ")
		c.eventKeyFilter = "JOIN media_items si ON si.content_id = rek.series_id\n\t\t\tWHERE " + c.eventWhere
	}
	return c

}

// recentTVSeriesEpisodeRowsProbe probes a series mi for availability rows
// matching episodeRows directly, without an arrival-events CTE.
func recentTVSeriesEpisodeRowsProbe(episodeRows string) string {
	return "SELECT 1 FROM episodes e JOIN episode_libraries el ON el.episode_id = e.content_id WHERE e.series_id = mi.content_id AND " + episodeRows
}

// seriesProbe returns the series_without_episode_events anti-join probe: the
// query shape's own probe over its availability rows, or under a quality
// ceiling the probe over the unfiltered rows (see seriesHasEpisodeRows).
func (c recentTVConditions) seriesProbe(shapeProbe string) string {
	if c.seriesHasEpisodeRows != "" {
		return c.seriesHasEpisodeRows
	}
	return shapeProbe
}

// queryRecentTVTargets runs one rendered recently-added TV query and scans its
// result projection.
func queryRecentTVTargets(ctx context.Context, pool *pgxpool.Pool, sqlText string, args []any, withTotal bool, capacity int) ([]RecentTVTarget, int, error) {
	rows, err := pool.Query(ctx, sqlText, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("listing recently-added TV events: %w", err)
	}
	defer rows.Close()

	page := recentTVTargetRows{withTotal: withTotal, targets: newRecentTVTargets(capacity)}
	for rows.Next() {
		if err := page.scan(rows); err != nil {
			return nil, 0, err
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterating recently-added TV events: %w", err)
	}
	return page.targets, page.total, nil
}

// recentTVTargetRows collects the rows of a rendered recently-added TV query's
// result projection (see buildRecentTVResultQuery).
type recentTVTargetRows struct {
	withTotal bool
	targets   []RecentTVTarget
	total     int
}

func (p *recentTVTargetRows) scan(rows pgx.Rows) error {
	var contentID, targetType, seriesID, playContentID, eventID *string
	var addedAt *time.Time
	scanArgs := []any{&contentID, &targetType, &addedAt, &seriesID, &playContentID, &eventID}
	if p.withTotal {
		scanArgs = append(scanArgs, &p.total)
	}
	if err := rows.Scan(scanArgs...); err != nil {
		return fmt.Errorf("scanning recently-added TV event: %w", err)
	}
	if contentID != nil && targetType != nil && addedAt != nil {
		target := RecentTVTarget{ContentID: *contentID, Type: *targetType, AddedAt: *addedAt}
		if seriesID != nil {
			target.SeriesID = *seriesID
		}
		if eventID != nil {
			target.EventID = *eventID
		}
		if playContentID != nil {
			target.PlayContentID = *playContentID
		}
		p.targets = append(p.targets, target)
	}
	return nil
}

// recentTVKeysQuery parameterizes buildRecentTVNoPrefixQuery.
type recentTVKeysQuery struct {
	episodeConditions string // availability row scope, also used by page anchors
	// arrivalRowsSQL yields the (series_id, episode_id, first_seen_at) rows
	// arrival events are grouped from.
	arrivalRowsSQL           string
	eventKeyFilter           string
	seriesWithoutEpisodesSQL string // body of series_without_episode_events
	limitIdx, offsetIdx      int
	totalsCTE                string
	totalColumn              string
	fromClause               string
	uniqueTargets            bool
	pageWhere                string
}

// buildRecentTVNoPrefixQuery keeps the no-prefix path's expensive anchor
// aggregation page-bounded while selecting and counting unique card targets.
// MIN/MAX is enough to distinguish a one-episode arrival event from a multi-
// episode event even when one episode has availability rows in several folders.
func buildRecentTVNoPrefixQuery(k recentTVKeysQuery) string {
	selection := "SELECT target_id, target_type, added_at, series_id, event_start FROM target_keys"
	if k.uniqueTargets {
		selection = `SELECT DISTINCT ON (target_id) target_id, target_type, added_at, series_id, event_start
		FROM target_keys ORDER BY target_id, added_at DESC, target_type ASC, event_start ASC NULLS FIRST`
	}
	return fmt.Sprintf(`
	WITH raw_event_keys AS MATERIALIZED (
		-- Keep this first pass narrow: target identity needs only scalar
		-- aggregates. Episode counts and playback anchors remain page-bound.
		SELECT series_id,
		       event_start,
		       MAX(first_seen_at) AS added_at,
		       MIN(episode_id) AS min_episode_id,
		       MAX(episode_id) AS max_episode_id
		FROM (%[9]s) arrival_events
		GROUP BY series_id, event_start
	),
	series_without_episode_events AS MATERIALIZED (
		%[3]s
	),
	target_keys AS (
		SELECT CASE
		         WHEN rek.min_episode_id = rek.max_episode_id THEN rek.min_episode_id
		         ELSE rek.series_id
		       END AS target_id,
		       CASE
		         WHEN rek.min_episode_id = rek.max_episode_id THEN 'episode'::text
		         ELSE 'series'::text
		       END AS target_type,
		       rek.added_at,
		       rek.series_id,
		       rek.event_start
		FROM raw_event_keys rek
		%[2]s
		UNION ALL
		SELECT series_id, 'series'::text, added_at, series_id, NULL::timestamptz
		FROM series_without_episode_events
	),
	selected_target_keys AS MATERIALIZED (
		%[7]s
	)%[6]s,
	page_keys AS MATERIALIZED (
		SELECT target_id, target_type, added_at, series_id, event_start
		FROM selected_target_keys
		%[8]s
		ORDER BY added_at DESC, target_type ASC, target_id ASC, event_start ASC NULLS FIRST
		LIMIT $%[4]d OFFSET $%[5]d
	),
	page AS (
		SELECT pk.target_id,
		       pk.target_type,
		       pk.added_at,
		       pk.event_start,
		       pk.series_id,
		       anchor.anchor_season_number,
		       CASE WHEN pk.target_type = 'episode' THEN pk.target_id END AS single_episode_id
		FROM page_keys pk
		LEFT JOIN LATERAL (
			-- An event's arrivals are exactly the series' rows inside its time
			-- bounds: events of one series never overlap.
			SELECT (array_agg(e.season_number ORDER BY el.first_seen_at DESC, e.season_number DESC, e.episode_number DESC, el.episode_id ASC))[1] AS anchor_season_number
			FROM episodes e
			JOIN episode_libraries el
			  ON el.episode_id = e.content_id
			 AND el.first_seen_at BETWEEN pk.event_start AND pk.added_at
			WHERE pk.target_type = 'series'
			  AND e.series_id = pk.series_id
			  AND %[1]s
		) anchor ON true
	)
	`, k.episodeConditions, k.eventKeyFilter, k.seriesWithoutEpisodesSQL, k.limitIdx, k.offsetIdx, k.totalsCTE, selection, k.pageWhere,
		recentTVArrivalEventsSQL(k.arrivalRowsSQL)) + buildRecentTVResultQuery(k.totalColumn, k.fromClause)
}

// recentTVSeriesWithoutEpisodesSQL selects series memberships that have no
// available episode at all, as bare series events. hasAvailableEpisodeSQL is a
// correlated subquery over mi that finds any available episode row.
func recentTVSeriesWithoutEpisodesSQL(seriesConditions, hasAvailableEpisodeSQL string) string {
	return `SELECT mi.content_id AS series_id,
		       MAX(mil.first_seen_at) AS added_at
		FROM media_item_libraries mil
		JOIN media_items mi ON mi.content_id = mil.content_id
		WHERE ` + seriesConditions + `
		  AND NOT EXISTS (` + hasAvailableEpisodeSQL + `)
		GROUP BY mi.content_id`
}

// recentTVArrivalRowsSQL selects the narrow availability rows arrival events
// are built from.
func recentTVArrivalRowsSQL(episodeConditions string) string {
	return `SELECT e.series_id, el.episode_id, el.first_seen_at
		FROM episode_libraries el
		JOIN episodes e ON e.content_id = el.episode_id
		WHERE ` + episodeConditions
}

// recentTVArrivalEventsSQL passes every column of rowsSQL through and adds
// event_start, the first arrival of the event each row belongs to. rowsSQL
// must expose series_id and first_seen_at. A row starts a new event when the
// series' previous arrival is more than recentTVArrivalGap older, so events
// are contiguous, non-overlapping time ranges per series. Both windows order
// by arrival time alone: LAG may pick any same-instant peer, but the default
// RANGE frame hands every peer the same event_start, so the result needs no
// tiebreaker (and the sort skips one text key).
// Grouping by arrival time instead of scan run keeps imports that each get
// their own scan run (one arr webhook per episode) in one event.
func recentTVArrivalEventsSQL(rowsSQL string) string {
	return fmt.Sprintf(`SELECT arrivals.*,
		       MAX(CASE WHEN arrivals.starts_event THEN arrivals.first_seen_at END) OVER (
		           PARTITION BY arrivals.series_id
		           ORDER BY arrivals.first_seen_at
		       ) AS event_start
		FROM (
			SELECT arrival_rows.*,
			       COALESCE(LAG(arrival_rows.first_seen_at) OVER (
			           PARTITION BY arrival_rows.series_id
			           ORDER BY arrival_rows.first_seen_at
			       ) < arrival_rows.first_seen_at - interval '%d seconds', true) AS starts_event
			FROM (%s) arrival_rows
		) arrivals`, int64(recentTVArrivalGap/time.Second), rowsSQL)
}

// recentTVEventIDSQL renders an arrival event's start as its stable cursor
// identity. Events without episode arrivals use the empty event ID. The
// fixed-width UTC format sorts like the timestamp, so relations order by the
// raw event_start (NULLS FIRST) and format only the rows they return.
func recentTVEventIDSQL(eventStart string) string {
	return fmt.Sprintf(`COALESCE(to_char(%s AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'), '')`, eventStart)
}

// buildRecentTVResultQuery renders the common result projection after each
// query shape has produced the same page columns.
func buildRecentTVResultQuery(totalColumn, fromClause string) string {
	return fmt.Sprintf(`
	SELECT page.target_id, page.target_type, page.added_at, page.series_id,
	       COALESCE(page.single_episode_id, play_target.content_id) AS play_content_id, %[3]s AS event_id%[1]s
	%[2]s
	-- Anchor hint only: profile-independent by design, so this page can be
	-- shared through the process-global resolved-list cache. Playback quality
	-- is enforced later by PlayableTargetResolver, which re-checks this hint
	-- before using it (see RecentTVTarget.PlayContentID).
	LEFT JOIN LATERAL (
		SELECT e_play.content_id
		FROM episodes e_play
		WHERE page.target_type = 'series'
		  AND e_play.series_id = page.series_id
		  AND e_play.season_number = page.anchor_season_number
		  AND EXISTS (
			SELECT 1
			FROM episode_libraries el_play
			WHERE el_play.episode_id = e_play.content_id
			  AND el_play.media_folder_id = ANY($1)
			  AND EXISTS (
				SELECT 1 FROM media_files mf_play
				WHERE mf_play.episode_id = el_play.episode_id
				  AND `+FileInLibrarySQL("mf_play", "el_play.media_folder_id")+`
				  AND mf_play.missing_since IS NULL
			  )
		  )
		ORDER BY e_play.episode_number ASC, e_play.content_id ASC
		LIMIT 1
	) play_target ON true
	ORDER BY page.added_at DESC, page.target_type ASC, page.target_id ASC, page.event_start ASC NULLS FIRST
	`, totalColumn, fromClause, recentTVEventIDSQL("page.event_start"))
}

// UseSeriesPoster puts the series poster on the card of a single-episode
// arrival, so it matches the series cards beside it in an arrival-grouped
// Recently Added list. An episode card's own poster is its season's first; it
// stays when the series has none. Episode-scoped rows are not grouped and keep
// it too. The thumbhash moves with the path so the placeholder matches the image.
func UseSeriesPoster(item *models.MediaItem, path, thumbhash string) {
	if path == "" {
		return
	}
	item.PosterPath, item.PosterThumbhash = path, thumbhash
}

func appendAllowedContentCondition(column string, allowed []string, conditions *[]string, args *[]any, argIdx *int) {
	if allowed == nil {
		return
	}
	if len(allowed) == 0 {
		*conditions = append(*conditions, "1 = 0")
		return
	}
	*conditions = append(*conditions, fmt.Sprintf("%s = ANY($%d)", column, *argIdx))
	*args = append(*args, allowed)
	*argIdx++
}

func uniquePositiveInts(values []int) []int {
	seen := make(map[int]struct{}, len(values))
	result := make([]int, 0, len(values))
	for _, value := range values {
		if value <= 0 {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result
}

func sortedUniqueInts(values []int) []int {
	values = uniquePositiveInts(values)
	slices.Sort(values)
	return values
}

// The tuple belongs to the final event relation, after grouping and optional
// target deduplication. A series without episode arrivals has the empty event
// ID.
func recentTVCursorTerms() []queryCursorTerm {
	return []queryCursorTerm{
		{expression: defaultSortField, kind: cursorKindTimestamp, descending: true},
		{expression: "target_type", kind: cursorKindText, nullsLast: true},
		{expression: "target_id", kind: cursorKindText, nullsLast: true},
		{expression: recentTVEventIDSQL("event_start"), kind: cursorKindText, nullsLast: true},
	}
}

func recentTVCursor(target RecentTVTarget, consumed int) *QueryCursor {
	return &QueryCursor{Consumed: consumed, Keys: []QueryCursorValue{
		{Kind: "timestamp", Value: new(target.AddedAt.UTC().Format(time.RFC3339Nano))},
		{Kind: cursorKindText, Value: new(target.Type)},
		{Kind: cursorKindText, Value: new(target.ContentID)},
		{Kind: cursorKindText, Value: new(target.EventID)},
	}}
}
