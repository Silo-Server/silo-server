package catalog

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/metadata/showstatus"
)

// CalendarEvent represents a single calendar entry — a movie release,
// episode air date, or season premiere.
type CalendarEvent struct {
	ContentID       string
	Type            string // "movie" | "episode" | "season_premiere"
	Title           string // movie title or series title
	EpisodeTitle    *string
	SeriesID        *string
	SeasonNumber    *int
	EpisodeNumber   *int
	AirDate         time.Time
	AirTime         *string
	AirTimezone     *string
	PosterPath      string
	PosterThumbhash string
	IsPremiere      bool
	IsFinale        bool
	// HomeRelease names the release a movie is listed on: HomeReleaseDigital
	// or HomeReleasePhysical. Empty for episodes and seasons.
	HomeRelease string
}

// The home releases a movie can be listed on.
const (
	HomeReleaseDigital  = "digital"
	HomeReleasePhysical = "physical"
)

// CalendarFilter holds the parameters for a calendar query.
type CalendarFilter struct {
	Start              time.Time
	End                time.Time
	LibraryID          *int
	AllowedLibraryIDs  []int
	DisabledLibraryIDs []int
	// MaturityLimits mirrors AccessFilter.MaturityLimits.
	access.MaturityLimits

	// RestrictByIDs limits results to items whose movie content_id (movies) or
	// series_id (episodes / season premieres) is in RestrictToIDs. When
	// RestrictByIDs is true and RestrictToIDs is empty, no rows match. Callers
	// resolve the id-set (Following / Popular / Trending) before querying.
	RestrictByIDs bool
	RestrictToIDs []string
}

// CalendarRepository provides calendar queries across movies, episodes, and seasons.
type CalendarRepository struct {
	pool *pgxpool.Pool
}

const calendarEventsOrderByClause = `ORDER BY air_date ASC, air_time ASC NULLS LAST, title ASC, season_number ASC NULLS FIRST, episode_number ASC NULLS FIRST`

// NewCalendarRepository creates a new CalendarRepository.
func NewCalendarRepository(pool *pgxpool.Pool) *CalendarRepository {
	return &CalendarRepository{pool: pool}
}

// ListEvents returns all calendar events within the given date range,
// ordered by air_date ascending.
func (r *CalendarRepository) ListEvents(ctx context.Context, f CalendarFilter) ([]CalendarEvent, error) {
	query, args := r.buildListEventsQuery(f)

	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("calendar query: %w", err)
	}
	defer rows.Close()

	var events []CalendarEvent
	for rows.Next() {
		var ev CalendarEvent
		var episodeTitle, seriesID *string
		var seasonNum, episodeNum *int
		if err := rows.Scan(
			&ev.ContentID, &ev.Type, &ev.Title, &episodeTitle, &seriesID,
			&seasonNum, &episodeNum, &ev.AirDate, &ev.AirTime, &ev.AirTimezone,
			&ev.PosterPath, &ev.PosterThumbhash,
			&ev.IsPremiere, &ev.IsFinale, &ev.HomeRelease,
		); err != nil {
			return nil, fmt.Errorf("scanning calendar row: %w", err)
		}
		ev.EpisodeTitle = episodeTitle
		ev.SeriesID = seriesID
		ev.SeasonNumber = seasonNum
		ev.EpisodeNumber = episodeNum
		events = append(events, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating calendar rows: %w", err)
	}

	return events, nil
}

func (r *CalendarRepository) buildListEventsQuery(f CalendarFilter) (string, []any) {
	var args []any
	argIdx := 1

	// Shared date range args.
	startArg := argIdx
	args = append(args, f.Start)
	argIdx++
	endArg := argIdx
	args = append(args, f.End)
	argIdx++

	// Optional id-set restriction, appended once and shared by all branches.
	// restrictArg stays 0 when the set is empty so branches short-circuit.
	restrictArg := 0
	if f.RestrictByIDs && len(f.RestrictToIDs) > 0 {
		restrictArg = argIdx
		args = append(args, f.RestrictToIDs)
		argIdx++
	}

	movieBranch := r.buildMovieBranch(startArg, endArg, restrictArg, f, &args, &argIdx)
	filteredEpisodes := r.buildFilteredEpisodesCTE(startArg, endArg, restrictArg, f, &args, &argIdx)
	filteredSeasons := r.buildFilteredSeasonsCTE(startArg, endArg, restrictArg, f, &args, &argIdx)
	episodeBranch := r.buildEpisodeBranch()
	seasonBranch := r.buildSeasonBranch()

	// A renewal can show up before the current season is over. Check visible
	// aired episodes directly so synthetic seasons without a seasons row still
	// qualify, and fall back to a later season's premiere date only while it
	// has no episode rows.
	query := fmt.Sprintf(`WITH filtered_episodes AS (%s),
     finished_seasons AS (
       SELECT es.series_id, es.season_number
       FROM (SELECT DISTINCT series_id, season_number FROM filtered_episodes) es
       JOIN media_items mi ON mi.content_id = es.series_id
       WHERE mi.show_status IN ('`+showstatus.Ended+`', '`+showstatus.Canceled+`')
          OR EXISTS (
            SELECT 1 FROM episodes le
            WHERE le.series_id = es.series_id
              AND le.season_number > es.season_number
              AND le.air_date <= CURRENT_DATE
              AND `+episodeShownSQL("le")+`
          )
          OR EXISTS (
            SELECT 1 FROM seasons later
            WHERE later.series_id = es.series_id
              AND later.season_number > es.season_number
              AND later.air_date <= CURRENT_DATE
              AND NOT EXISTS (
                SELECT 1 FROM episodes le
                WHERE le.series_id = later.series_id
                  AND le.season_number = later.season_number
              )
          )
     ),
     season_finales AS (
       SELECT e.series_id, e.season_number, MAX(e.episode_number) AS max_episode_number
       FROM episodes e
       JOIN finished_seasons fin ON fin.series_id = e.series_id AND fin.season_number = e.season_number
       WHERE NOT e.unlisted
       GROUP BY e.series_id, e.season_number
     ),
     filtered_seasons AS (%s),
     episode_one_with_air_date AS (
       SELECT DISTINCT e.series_id, e.season_number
       FROM episodes e
       JOIN filtered_seasons fs ON fs.series_id = e.series_id AND fs.season_number = e.season_number
       WHERE e.episode_number = 1 AND e.air_date IS NOT NULL AND `+episodeShownSQL("e")+`
     )
SELECT content_id, type, title, episode_title, series_id,
       season_number, episode_number, air_date, air_time, air_timezone,
       poster_path, poster_thumbhash,
       is_premiere, is_finale, home_release
FROM (
%s UNION ALL %s UNION ALL %s
) combined
%s`,
		filteredEpisodes, filteredSeasons, movieBranch, episodeBranch, seasonBranch, calendarEventsOrderByClause)

	return query, args
}

// movieCalendarDateExpr is the day a movie is listed on: its first home
// release, digital or physical. A theatrical release never reaches a media
// server, so release_date is not a candidate, and a movie with no home
// release yet is not listed. LEAST skips a NULL, so a movie with only one of
// the two dates is listed on that one. The expression matches
// idx_media_items_movie_home_release_date.
const movieCalendarDateExpr = "LEAST(mi.digital_release_date, mi.physical_release_date)"

func (r *CalendarRepository) buildMovieBranch(startArg, endArg, restrictArg int, f CalendarFilter, args *[]any, argIdx *int) string {
	conditions := []string{
		"mi.type = 'movie'",
		fmt.Sprintf("%s BETWEEN $%d::date AND $%d::date", movieCalendarDateExpr, startArg, endArg),
	}
	r.appendLibraryExistsClauses("mi.content_id", f, &conditions, args, argIdx)
	r.appendContentRatingClause("mi", f, &conditions, args, argIdx)
	r.appendRestrictClause("mi.content_id", restrictArg, f, &conditions)

	return fmt.Sprintf(`SELECT mi.content_id, 'movie'::text AS type,
       mi.title, NULL::text AS episode_title, NULL::text AS series_id,
       NULL::int AS season_number, NULL::int AS episode_number,
       %[1]s AS air_date, NULL::text AS air_time, NULL::text AS air_timezone,
       mi.poster_path, mi.poster_thumbhash,
       FALSE AS is_premiere, FALSE AS is_finale,
       CASE WHEN mi.digital_release_date = %[1]s THEN '%[3]s' ELSE '%[4]s' END AS home_release
FROM media_items mi
WHERE %[2]s`, movieCalendarDateExpr, strings.Join(conditions, " AND "), HomeReleaseDigital, HomeReleasePhysical)
}

func (r *CalendarRepository) buildFilteredEpisodesCTE(startArg, endArg, restrictArg int, f CalendarFilter, args *[]any, argIdx *int) string {
	conditions := []string{
		fmt.Sprintf("e.air_date BETWEEN $%d::date AND $%d::date", startArg, endArg),
		"e.season_number > 0", // exclude specials
		episodeShownSQL("e"),
	}
	r.appendLibraryExistsClauses("e.series_id", f, &conditions, args, argIdx)
	r.appendContentRatingClause("mi", f, &conditions, args, argIdx)
	r.appendRestrictClause("e.series_id", restrictArg, f, &conditions)

	return fmt.Sprintf(`SELECT e.content_id, e.series_id, e.season_number,
       e.episode_number, e.title AS episode_title, e.air_date,
       mi.title AS title, mi.air_time, mi.air_timezone,
       mi.poster_path, mi.poster_thumbhash
FROM episodes e
JOIN media_items mi ON mi.content_id = e.series_id
WHERE %s`, strings.Join(conditions, " AND "))
}

func (r *CalendarRepository) buildEpisodeBranch() string {
	return `SELECT fe.content_id, 'episode'::text AS type,
       fe.title, fe.episode_title, fe.series_id,
       fe.season_number, fe.episode_number,
       fe.air_date, fe.air_time, fe.air_timezone,
       fe.poster_path, fe.poster_thumbhash,
       (fe.episode_number = 1) AS is_premiere,
       COALESCE(fe.episode_number = sf.max_episode_number, FALSE) AS is_finale,
       ''::text AS home_release
FROM filtered_episodes fe
LEFT JOIN season_finales sf ON sf.series_id = fe.series_id AND sf.season_number = fe.season_number`
}

func (r *CalendarRepository) buildFilteredSeasonsCTE(startArg, endArg, restrictArg int, f CalendarFilter, args *[]any, argIdx *int) string {
	conditions := []string{
		fmt.Sprintf("s.air_date BETWEEN $%d::date AND $%d::date", startArg, endArg),
		"s.season_number > 0", // exclude specials
		"(NOT EXISTS (SELECT 1 FROM episodes e WHERE e.series_id = s.series_id AND e.season_number = s.season_number) OR EXISTS (SELECT 1 FROM episodes e WHERE e.series_id = s.series_id AND e.season_number = s.season_number AND " + episodeShownSQL("e") + "))",
	}
	r.appendLibraryExistsClauses("s.series_id", f, &conditions, args, argIdx)
	r.appendContentRatingClause("mi", f, &conditions, args, argIdx)
	r.appendRestrictClause("s.series_id", restrictArg, f, &conditions)

	return fmt.Sprintf(`SELECT s.content_id, s.series_id, s.season_number,
       s.title AS episode_title, s.air_date, mi.title AS title, mi.air_time, mi.air_timezone,
       COALESCE(NULLIF(s.poster_path, ''), mi.poster_path) AS poster_path,
       COALESCE(NULLIF(s.poster_thumbhash, ''), mi.poster_thumbhash) AS poster_thumbhash
FROM seasons s
JOIN media_items mi ON mi.content_id = s.series_id
WHERE %s`, strings.Join(conditions, " AND "))
}

func (r *CalendarRepository) buildSeasonBranch() string {
	return `SELECT fs.content_id, 'season_premiere'::text AS type,
       fs.title, fs.episode_title, fs.series_id,
       fs.season_number, NULL::int AS episode_number,
       fs.air_date, fs.air_time, fs.air_timezone,
       fs.poster_path, fs.poster_thumbhash,
       TRUE AS is_premiere, FALSE AS is_finale, ''::text AS home_release
FROM filtered_seasons fs
LEFT JOIN episode_one_with_air_date e1
       ON e1.series_id = fs.series_id AND e1.season_number = fs.season_number
WHERE e1.series_id IS NULL`
}

// appendContentRatingClause adds the viewer's maturity limits: the content
// rating ceiling and the advisory-age limit.
func (r *CalendarRepository) appendContentRatingClause(miAlias string, f CalendarFilter, conditions *[]string, args *[]any, argIdx *int) {
	if f.Active() {
		applyAccessFilter(miAlias, AccessFilter{MaturityLimits: f.MaturityLimits}, conditions, args, argIdx)
	}
}

// appendLibraryExistsClauses adds library-scoping via EXISTS subqueries.
// Using EXISTS instead of JOIN avoids row multiplication when an item
// belongs to multiple libraries, eliminating the need for DISTINCT.
func (r *CalendarRepository) appendLibraryExistsClauses(contentIDExpr string, f CalendarFilter, conditions *[]string, args *[]any, argIdx *int) {
	if f.LibraryID != nil {
		libraryAccess := AccessFilter{AllowedLibraryIDs: f.AllowedLibraryIDs, DisabledLibraryIDs: f.DisabledLibraryIDs}
		if _, none := libraryAccess.LibraryScope([]int{*f.LibraryID}); none {
			*conditions = append(*conditions, "1 = 0")
			return
		}

		*conditions = append(*conditions, fmt.Sprintf(
			"EXISTS (SELECT 1 FROM media_item_libraries mil WHERE mil.content_id = %s AND mil.media_folder_id = $%d)",
			contentIDExpr, *argIdx,
		))
		*args = append(*args, *f.LibraryID)
		*argIdx++
	} else if f.AllowedLibraryIDs != nil {
		if len(f.AllowedLibraryIDs) == 0 {
			*conditions = append(*conditions, "1 = 0")
			return
		}
		*conditions = append(*conditions, fmt.Sprintf(
			"EXISTS (SELECT 1 FROM media_item_libraries mil WHERE mil.content_id = %s AND mil.media_folder_id = ANY($%d))",
			contentIDExpr, *argIdx,
		))
		*args = append(*args, f.AllowedLibraryIDs)
		*argIdx++
	} else {
		// No library restrictions but still need to verify the item is in at least one library.
		*conditions = append(*conditions, fmt.Sprintf(
			"EXISTS (SELECT 1 FROM media_item_libraries mil WHERE mil.content_id = %s)",
			contentIDExpr,
		))
	}

	if len(f.DisabledLibraryIDs) == 0 {
		return
	}

	*conditions = append(*conditions, fmt.Sprintf(
		"NOT EXISTS (SELECT 1 FROM media_item_libraries mil_disabled WHERE mil_disabled.content_id = %s AND mil_disabled.media_folder_id = ANY($%d))",
		contentIDExpr, *argIdx,
	))
	*args = append(*args, f.DisabledLibraryIDs)
	*argIdx++
}

// appendRestrictClause limits a branch to the id-set in CalendarFilter. restrictArg
// is the positional parameter holding the id array (0 when the set is empty). An
// empty restriction matches nothing.
func (r *CalendarRepository) appendRestrictClause(itemIDExpr string, restrictArg int, f CalendarFilter, conditions *[]string) {
	if !f.RestrictByIDs {
		return
	}
	if restrictArg == 0 {
		*conditions = append(*conditions, "1 = 0")
		return
	}
	*conditions = append(*conditions, fmt.Sprintf("%s = ANY($%d)", itemIDExpr, restrictArg))
}
