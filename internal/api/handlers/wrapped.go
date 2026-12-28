package handlers

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/imagesize"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

var ErrWrappedUnavailable = errors.New("wrapped unavailable")

type WrappedService struct {
	Pool    *pgxpool.Pool
	Stores  userstore.UserStoreProvider
	Details *catalog.DetailService
}

type WrappedReport struct {
	Year              int
	TZ                string
	WatchSeconds      float64
	Estimated         bool
	ActiveDays        int
	BusiestDay        string
	BusiestDaySeconds float64
	Months            []float64
	Movies            int
	Episodes          int
	FirstWatchedAt    *time.Time
	Imports           []WrappedImport
	FirstTitle        *WrappedTitle
	LatestTitle       *WrappedTitle
	EpisodeRun        *WrappedTitle
	Rewatch           *WrappedTitle
	TopMovies         []WrappedTitle
	TopSeries         []WrappedTitle
	MonthlyWinners    []WrappedTitle
	OriginTitle       *WrappedTitle
	Actor             string
	ActorPhotoURL     string
	ActorTitles       int
	ActorWorks        []WrappedTitle
	GenreTitle        *WrappedTitle
	DecadeTitle       *WrappedTitle
	StreakTitle       *WrappedTitle
	PremiereTitle     *WrappedTitle
	PremiereEpisodes  int
	SeasonTitle       *WrappedTitle
	SeasonNumber      int
	SeasonDays        int
	Series            int
	SeriesSampled     int
	Weekday           int
	WeekdaySeconds    float64
	Genre             string
	Decade            int
	LongestStreak     int
	StreakStart       string
	UsualHour         *int

	actorPhotoPath string
}

type WrappedTitle struct {
	Title        string
	Kind         string
	Year         int
	PosterURL    string
	BackdropURL  string
	WatchSeconds float64
	Episodes     int
	Day          string
	Month        int
	Watches      int
}

type WrappedImport struct {
	Source      string
	CompletedAt time.Time
}

// Keep a year-end burst of personal reads out of the gate used by admins.
var wrappedReadSlots = make(chan struct{}, 3)

func acquireWrappedSlot(ctx context.Context) (release func(), err error) {
	select {
	case wrappedReadSlots <- struct{}{}:
		return func() { <-wrappedReadSlots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Available requires the profile and its history cutoffs to live alongside
// the playback log. An external user store may reuse a profile ID in that log.
func (s *WrappedService) Available(ctx context.Context, userID int) (bool, error) {
	if s.Pool == nil || s.Stores == nil {
		return false, nil
	}
	store, err := s.Stores.ForUser(ctx, userID)
	if err != nil {
		return false, err
	}
	return userstore.HasCatalogSQLState(store), nil
}

func wrappedYear(now time.Time, year int, tz string) (resolvedInsightsWindow, error) {
	win, err := resolveInsightsWindow(now, InsightsRangeCustom, fmt.Sprintf("%04d-01-01", year), fmt.Sprintf("%04d-12-31", year), tz)
	if err != nil || year < 1 || win.TZ == "Local" {
		return resolvedInsightsWindow{}, ErrInvalidInsightsQuery
	}
	return win, nil
}

func (s *WrappedService) Read(ctx context.Context, viewer PersonalListViewer, year int, tz string) (WrappedReport, error) {
	now := time.Now().UTC()
	win, err := wrappedYear(now, year, tz)
	if err != nil || win.From.After(now) {
		return WrappedReport{}, ErrInvalidInsightsQuery
	}
	available, err := s.Available(ctx, viewer.UserID)
	if err != nil {
		return WrappedReport{}, err
	}
	if !available {
		return WrappedReport{}, ErrWrappedUnavailable
	}

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	release, err := acquireWrappedSlot(ctx)
	if err != nil {
		return WrappedReport{}, err
	}
	defer release()

	report := WrappedReport{Year: year, TZ: win.TZ, Months: make([]float64, 12)}
	var picks []wrappedPick
	opts := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	err = pgx.BeginTxFunc(ctx, s.Pool, opts, func(tx pgx.Tx) error {
		var err error
		picks, err = report.readViewing(ctx, tx, viewer, win)
		if err != nil {
			return fmt.Errorf("reading wrapped viewing: %w", err)
		}
		rows, err := tx.Query(ctx, `
			SELECT i.source_type, MIN(i.completed_at)
			FROM history_import_runs i
			JOIN user_profiles p ON p.user_id = i.user_id AND p.id = i.profile_id
			WHERE i.user_id = $1 AND i.profile_id = $2
			  AND i.status = 'completed' AND i.history_created > 0
			  AND i.completed_at BETWEEN p.created_at AND now()
			  AND i.source_type IN ('plex', 'emby', 'jellyfin')
			GROUP BY i.source_type ORDER BY MIN(i.completed_at), i.source_type`, viewer.UserID, viewer.ProfileID)
		if err != nil {
			return fmt.Errorf("reading wrapped imports: %w", err)
		}
		report.Imports, err = pgx.CollectRows(rows, pgx.RowToStructByPos[WrappedImport])
		return err
	})
	if err != nil {
		return WrappedReport{}, err
	}
	if err := s.present(ctx, viewer.Access, picks, &report); err != nil {
		return WrappedReport{}, err
	}
	return report, nil
}

// wrappedVisibleSessionsSQL keeps yearly totals, lifetime milestones and
// invitation eligibility behind the same profile, removal and catalog checks.
// The first two arguments are always the account and profile IDs.
func wrappedVisibleSessionsSQL(access catalog.AccessFilter, args *[]any) string {
	idx := len(*args) + 1
	conditions := []string{"h.user_id = $1", "h.profile_id = $2"}
	catalog.ApplyListedLibraryAccessFilter("mi.content_id", access, &conditions, args, &idx)
	catalog.ApplySectionAccessFilter("mi", access, &conditions, args, &idx)
	var episode []string
	if access.AllowedLibraryIDs == nil {
		episode = append(episode, "EXISTS (SELECT 1 FROM episode_libraries el WHERE el.episode_id = ep.content_id)")
	}
	catalog.ApplyEpisodeLibraryAccessFilter("ep.content_id", access, &episode, args, &idx)
	conditions = append(conditions, "(ep.content_id IS NULL OR ("+strings.Join(episode, " AND ")+"))")
	return `
		FROM admin_playback_history h
		JOIN user_profiles p ON p.user_id = h.user_id AND p.id = h.profile_id
		LEFT JOIN episodes recorded ON recorded.content_id = h.media_item_id
		JOIN media_items mi ON mi.content_id = COALESCE(recorded.series_id, h.media_item_id)
		-- A split can leave the requested file on its new series until a
		-- metadata refresh links the episode. OFFSET 0 keeps the lookup
		-- shared by the access checks and the projection. Only series rows
		-- without a recorded episode need the file and its episode cutoff.
		CROSS JOIN LATERAL (
		    SELECT COALESCE(recorded.content_id, CASE WHEN mi.type = 'series' THEN (
		        SELECT e.content_id FROM media_files f
		        JOIN episodes e ON e.content_id = f.episode_id AND e.series_id = mi.content_id
		        WHERE f.id = h.media_file_id AND f.content_id = mi.content_id AND f.extra_id IS NULL
		          AND NOT EXISTS (
		            SELECT 1 FROM user_history_hidden_items hi
		            WHERE hi.user_id = h.user_id AND hi.profile_id = h.profile_id
		              AND hi.media_item_id = e.content_id
		              AND h.started_at <= COALESCE(hi.removed_before, hi.hidden_before)
		          )
		    ) END) AS content_id OFFSET 0
		) ep
		WHERE ` + strings.Join(conditions, " AND ") + `
		  AND NOT h.history_removed
		  AND h.started_at BETWEEN p.created_at AND now()
		  AND h.ended_at >= p.created_at
		  AND (mi.type = 'movie' OR (mi.type = 'series' AND ep.content_id IS NOT NULL))
		  AND NOT EXISTS (
		    SELECT 1 FROM user_history_removed_files rf
		    WHERE rf.user_id = h.user_id AND rf.profile_id = h.profile_id
		      AND rf.media_file_id = h.media_file_id AND h.started_at <= rf.removed_before
		  )
		  AND NOT EXISTS (
		    SELECT 1 FROM user_history_hidden_items hi
		    WHERE hi.user_id = h.user_id AND hi.profile_id = h.profile_id
		      AND hi.media_item_id = h.media_item_id
		      AND h.started_at <= COALESCE(hi.removed_before, hi.hidden_before)
		  )`
}

// Removal hides past sessions. Marking unwatched leaves them in History.
// Time includes every positive session. A brief start alone doesn't count
// a distinct title, but multiple sittings of the same title can qualify it.
func (r *WrappedReport) readViewing(ctx context.Context, tx pgx.Tx, viewer PersonalListViewer, win resolvedInsightsWindow) ([]wrappedPick, error) {
	args := []any{viewer.UserID, viewer.ProfileID, win.From, win.To, win.TZ, insightsMinPlaySeconds, models.PersonKindActor}
	visible := wrappedVisibleSessionsSQL(viewer.Access, &args)
	known, idx := []string{"TRUE"}, len(args)+1
	catalog.ApplyEpisodeLibraryAccessFilter("known.content_id", viewer.Access, &known, &args, &idx)
	// The same query can read a handful of sessions or years of activity.
	// Plan with the actual profile and library lists, as catalog search does.
	var days []time.Time
	var times []float64
	var picks []wrappedPick
	err := tx.QueryRow(ctx, `
		WITH visible AS (
			SELECT h.started_at, h.ended_at, h.session_id, COALESCE(ep.content_id, h.media_item_id) AS media_item_id,
			    mi.content_id AS title_id, h.measured, h.completed,
			    COALESCE(h.effective_media_file_id, h.media_file_id) AS file_id,
			    (ep.content_id IS NULL AND h.measured AND h.completed AND h.end_reason IS DISTINCT FROM 'replaced'
			        AND h.duration_seconds > 0 AND h.start_position_seconds <= h.duration_seconds * 0.1
			        AND h.played_seconds >= h.duration_seconds * 0.9 AND h.ended_at > h.started_at) AS full_watch,
			    ep.content_id IS NOT NULL AS episode, `+adminPlaybackWatchTimeSQL("h")+` AS seconds
			`+visible+`
		), annual AS (
			SELECT *, (started_at AT TIME ZONE $5)::date AS day,
			    EXTRACT(MONTH FROM started_at AT TIME ZONE $5)::int AS month,
			    EXTRACT(HOUR FROM started_at AT TIME ZONE $5)::int AS hour
			FROM visible WHERE started_at >= $3 AND started_at < $4 AND seconds > 0
		), daily AS (
			SELECT day, SUM(seconds) AS seconds, BOOL_OR(NOT measured) AS estimated
			FROM annual GROUP BY day
		), items AS (
			-- Both day and month are NULL on the whole-year rows.
			SELECT title_id, media_item_id, episode, day, month, SUM(seconds) AS seconds,
			    BOOL_OR(completed) OR SUM(seconds) >= $6 AS qualifies,
			    MIN(started_at) AS first_at, MAX(started_at) AS last_at
			FROM annual
			GROUP BY title_id, media_item_id, episode, GROUPING SETS ((), (month), (day))
		), titles AS (
			-- A qualifying series gets all its viewing time. Brief starts on
			-- other episodes change neither the episode count nor the dates.
			SELECT title_id, episode, day, month, SUM(seconds) AS seconds,
			    COUNT(*) FILTER (WHERE episode AND qualifies) AS episodes,
			    MIN(first_at) FILTER (WHERE qualifies) AS first_at,
			    MAX(last_at) FILTER (WHERE qualifies) AS last_at
			FROM items GROUP BY title_id, episode, day, month
			HAVING BOOL_OR(qualifies)
		), yearly AS (
			SELECT * FROM titles WHERE month IS NULL AND day IS NULL
		), full_watches AS (
			-- A multipart session can finish just one file. Only count
			-- completions whose delivered file still identifies a whole movie.
			SELECT title_id, started_at,
			    MAX(ended_at) OVER (PARTITION BY title_id ORDER BY started_at, ended_at, session_id
			        ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING) AS prior_end
			FROM annual a WHERE full_watch AND EXISTS (
			    SELECT 1 FROM media_files f WHERE f.id = a.file_id AND f.content_id = a.title_id
			      AND f.presentation_kind NOT IN ('multipart_movie', 'split_episode')
			      AND COALESCE(f.presentation_part_total, 1) <= 1
			)
		), revisited AS (
			SELECT title_id, COUNT(*) AS watches, MIN(started_at) AS first_full_at
			FROM full_watches WHERE prior_end IS NULL OR started_at >= prior_end
			GROUP BY title_id HAVING COUNT(*) >= 2
		), credits AS (
			-- Several roles in one title are a single credit for the actor.
			SELECT ip.person_id, COUNT(DISTINCT y.title_id) AS titles, MIN(y.first_at) AS first_at
			FROM yearly y JOIN item_people ip ON ip.content_id = y.title_id AND ip.kind = $7
			GROUP BY ip.person_id HAVING COUNT(DISTINCT y.title_id) >= 2
		), actor AS (
			SELECT p.id, p.name, p.photo_path, c.titles FROM credits c JOIN people p ON p.id = c.person_id
			WHERE TRIM(p.name) <> '' ORDER BY c.titles DESC, c.first_at, p.id LIMIT 1
		), genre AS (
			SELECT g.name FROM yearly y JOIN media_items m ON m.content_id = y.title_id
			CROSS JOIN LATERAL (SELECT DISTINCT TRIM(v) AS name FROM unnest(m.genres) v WHERE TRIM(v) <> '') g
			GROUP BY g.name ORDER BY SUM(y.seconds) DESC, MIN(y.first_at), g.name LIMIT 1
		), era AS (
			SELECT (m.year / 10) * 10 AS decade FROM yearly y JOIN media_items m ON m.content_id = y.title_id
			WHERE m.year BETWEEN 1000 AND 9999
			GROUP BY 1 ORDER BY SUM(y.seconds) DESC, MIN(y.first_at), decade LIMIT 1
		), streak AS (
			SELECT MIN(day) AS first_day, MAX(day) AS last_day
			FROM (SELECT day, day - (ROW_NUMBER() OVER (ORDER BY day))::int AS run FROM daily) d
			GROUP BY run ORDER BY COUNT(*) DESC, MIN(day) LIMIT 1
		), seen_before AS (
			-- A rewatch from an earlier year is neither a premiere nor a finish.
			SELECT media_item_id FROM visible WHERE episode AND started_at < $3 AND seconds > 0
			GROUP BY media_item_id HAVING BOOL_OR(completed) OR SUM(seconds) >= $6
		), premieres AS (
			SELECT title_id, COUNT(*) AS episodes FROM (
			    SELECT title_id, media_item_id, MIN(day) AS day FROM items
			    WHERE episode AND qualifies AND day IS NOT NULL GROUP BY title_id, media_item_id
			) f JOIN episodes e ON e.content_id = f.media_item_id AND e.air_date = f.day
			WHERE NOT EXISTS (SELECT 1 FROM seen_before b WHERE b.media_item_id = f.media_item_id)
			GROUP BY title_id
		), season AS (
			-- The biggest season finished within a week. Every known episode must
			-- be completed, except those this viewer has no library access to.
			SELECT f.title_id, e.season_number, COUNT(*) AS episodes, MAX(f.day) - MIN(f.day) + 1 AS days, MIN(f.day) AS first_day
			FROM (
			    SELECT title_id, media_item_id, MIN(day) AS day FROM annual
			    WHERE episode AND completed GROUP BY title_id, media_item_id
			) f JOIN episodes e ON e.content_id = f.media_item_id AND e.season_number > 0
			WHERE NOT EXISTS (SELECT 1 FROM seen_before b WHERE b.media_item_id = f.media_item_id)
			GROUP BY f.title_id, e.season_number
			HAVING COUNT(*) >= 6 AND MAX(f.day) - MIN(f.day) < 7 AND COUNT(*) = (
			    SELECT COUNT(*) FROM episodes known WHERE known.series_id = f.title_id AND known.season_number = e.season_number
			      AND (NOT EXISTS (SELECT 1 FROM episode_libraries l WHERE l.episode_id = known.content_id)
			        OR (`+strings.Join(known, " AND ")+`)))
			ORDER BY episodes DESC, days, first_day, title_id LIMIT 1
		), weekday AS (
			SELECT EXTRACT(ISODOW FROM day)::int AS iso, SUM(seconds) AS seconds FROM daily GROUP BY 1 ORDER BY 2 DESC, 1 LIMIT 1
		), picks AS (
			(SELECT 'first' AS slot, 0 AS watches, y.* FROM yearly y ORDER BY first_at, title_id LIMIT 1)
			UNION ALL
			(SELECT 'latest', 0, y.* FROM yearly y ORDER BY last_at DESC, first_at, title_id LIMIT 1)
			UNION ALL
			(SELECT 'movie', 0, y.* FROM yearly y WHERE NOT episode ORDER BY seconds DESC, first_at, title_id LIMIT 3)
			UNION ALL
			(SELECT 'series', 0, y.* FROM yearly y WHERE episode ORDER BY seconds DESC, first_at, title_id LIMIT 3)
			UNION ALL
			(SELECT 'rewatch', watches, y.* FROM yearly y JOIN revisited USING (title_id)
			    ORDER BY watches DESC, first_full_at, title_id LIMIT 1)
			UNION ALL
			(SELECT 'run', 0, t.* FROM titles t WHERE day IS NOT NULL AND episodes >= 3
			    ORDER BY episodes DESC, first_at, title_id LIMIT 1)
			UNION ALL
			(SELECT DISTINCT ON (month) 'month', 0, t.* FROM titles t WHERE month IS NOT NULL
			    ORDER BY month, seconds DESC, first_at, title_id LIMIT 12)
			UNION ALL
			-- The titles behind each remaining fact, so its artwork is about it.
			(SELECT 'origin', 0, title_id, episode, NULL::date, NULL::int, seconds, 0, started_at, started_at
			    FROM visible WHERE seconds > 0 ORDER BY started_at, title_id LIMIT 1)
			UNION ALL
			(SELECT 'actor', 0, y.* FROM yearly y WHERE EXISTS (
			        SELECT 1 FROM item_people ip JOIN actor a ON a.id = ip.person_id
			        WHERE ip.content_id = y.title_id AND ip.kind = $7)
			    ORDER BY seconds DESC, first_at, title_id LIMIT 4)
			UNION ALL
			(SELECT 'genre', 0, y.* FROM yearly y JOIN media_items m ON m.content_id = y.title_id
			    JOIN genre g ON g.name IN (SELECT TRIM(v) FROM unnest(m.genres) v)
			    ORDER BY y.seconds DESC, y.first_at, y.title_id LIMIT 1)
			UNION ALL
			(SELECT 'decade', 0, y.* FROM yearly y JOIN media_items m ON m.content_id = y.title_id
			    JOIN era ON m.year BETWEEN era.decade AND era.decade + 9
			    ORDER BY y.seconds DESC, y.first_at, y.title_id LIMIT 1)
			UNION ALL
			(SELECT 'streak', 0, title_id, episode, NULL::date, NULL::int, SUM(seconds),
			        COUNT(*) FILTER (WHERE episode AND qualifies), MIN(first_at), MAX(last_at)
			    FROM (
			        SELECT title_id, episode, SUM(seconds) AS seconds, MIN(started_at) AS first_at, MAX(started_at) AS last_at,
			            BOOL_OR(completed) OR SUM(seconds) >= $6 AS qualifies
			        FROM annual JOIN streak ON day BETWEEN streak.first_day AND streak.last_day
			        GROUP BY title_id, media_item_id, episode
			    ) s GROUP BY title_id, episode HAVING BOOL_OR(qualifies)
			    ORDER BY SUM(seconds) DESC, MIN(first_at), title_id LIMIT 1)
			UNION ALL
			(SELECT 'premiere', 0, title_id, true, NULL::date, NULL::int, 0, episodes, NULL::timestamptz, NULL::timestamptz
			    FROM premieres ORDER BY episodes DESC, title_id LIMIT 1)
			UNION ALL
			(SELECT 'season', 0, title_id, true, NULL::date, NULL::int, 0, episodes, NULL::timestamptz, NULL::timestamptz FROM season)
		), cards AS (
			SELECT p.slot, p.watches, p.seconds, p.episodes, p.month,
			    CASE p.slot WHEN 'first' THEN (p.first_at AT TIME ZONE $5)::date
			              WHEN 'latest' THEN (p.last_at AT TIME ZONE $5)::date
			              ELSE p.day END AS day,
			    jsonb_build_object('ContentID', m.content_id, 'Type', m.type, 'Title', m.title, 'Year', m.year,
			        'DefaultMetadataLanguage', m.default_metadata_language, 'OriginalLanguage', m.original_language,
			        'locked_fields', m.locked_fields, 'PosterPath', m.poster_path, 'PosterSourcePath', m.poster_source_path,
			        'BackdropPath', m.backdrop_path, 'BackdropSourcePath', m.backdrop_source_path) AS item
			FROM picks p JOIN media_items m ON m.content_id = p.title_id
			ORDER BY p.month, p.seconds DESC, p.first_at, p.title_id
		)
		SELECT (SELECT MIN(started_at) FROM visible WHERE seconds > 0),
		    (SELECT COUNT(*) FROM yearly WHERE NOT episode), (SELECT COALESCE(SUM(episodes), 0)::bigint FROM yearly),
		    ARRAY_AGG(day ORDER BY day), ARRAY_AGG(seconds ORDER BY day), COALESCE(BOOL_OR(estimated), false),
		    (SELECT hour FROM annual GROUP BY hour ORDER BY COUNT(*) DESC, hour LIMIT 1),
		    COALESCE((SELECT name FROM actor), ''), COALESCE((SELECT photo_path FROM actor), ''),
		    COALESCE((SELECT titles FROM actor), 0),
		    COALESCE((SELECT name FROM genre), ''), COALESCE((SELECT decade FROM era), 0),
		    (SELECT COALESCE(SUM(episodes), 0)::int FROM premieres),
		    COALESCE((SELECT season_number FROM season), 0), COALESCE((SELECT days FROM season), 0),
		    (SELECT COUNT(*) FROM yearly WHERE episode), (SELECT COUNT(*) FROM yearly WHERE episode AND episodes = 1),
		    COALESCE((SELECT iso FROM weekday), 0), COALESCE((SELECT seconds FROM weekday), 0),
		    (SELECT jsonb_agg(cards) FROM cards)
		FROM daily
		`, append([]any{pgx.QueryExecModeCacheDescribe}, args...)...).Scan(
		&r.FirstWatchedAt, &r.Movies, &r.Episodes, &days, &times, &r.Estimated, &r.UsualHour,
		&r.Actor, &r.actorPhotoPath, &r.ActorTitles, &r.Genre, &r.Decade,
		&r.PremiereEpisodes, &r.SeasonNumber, &r.SeasonDays, &r.Series, &r.SeriesSampled, &r.Weekday, &r.WeekdaySeconds, &picks)
	if err != nil {
		return nil, err
	}
	r.ActiveDays = len(days)
	streak := 0
	for i, day := range days {
		seconds := times[i]
		r.WatchSeconds += seconds
		r.Months[day.Month()-1] += seconds
		if seconds > r.BusiestDaySeconds {
			r.BusiestDay, r.BusiestDaySeconds = day.Format(time.DateOnly), seconds
		}
		if i == 0 || !day.Equal(days[i-1].AddDate(0, 0, 1)) {
			streak = 0
		}
		streak++
		if streak > r.LongestStreak {
			r.LongestStreak, r.StreakStart = streak, days[i-streak+1].Format(time.DateOnly)
		}
	}
	return picks, nil
}

type wrappedPick struct {
	Slot     string
	Watches  int
	Seconds  float64
	Episodes int
	Month    int
	Day      string
	Item     models.MediaItem
}

// Localize only the winners, after releasing the snapshot's connection.
// Artwork resolves like a library card's, so a server that keeps provider
// images uncached shows the same posters here as everywhere else.
func (s *WrappedService) present(ctx context.Context, access catalog.AccessFilter, picks []wrappedPick, report *WrappedReport) error {
	items := make([]*models.MediaItem, len(picks))
	for i := range picks {
		items[i] = &picks[i].Item
	}
	if s.Details != nil {
		localized, err := s.Details.LocalizeItemModels(ctx, items, withProfileMetadataLanguage(ctx, access))
		if err != nil {
			return fmt.Errorf("localizing wrapped titles: %w", err)
		}
		items = localized
	}
	var posters, backdrops map[string]string
	if s.Details != nil {
		posterPaths, backdropPaths := make([]string, len(items)), make([]string, len(items))
		for i, item := range items {
			posterPaths[i], backdropPaths[i] = item.PosterPath, item.BackdropPath
		}
		posters = s.Details.PresignImageURLs(ctx, posterPaths, artworkkey.ImagePoster, string(imagesize.Large))
		report.ActorPhotoURL = s.Details.PresignImageURL(ctx, report.actorPhotoPath, artworkkey.ImageProfile, string(imagesize.Large))
		backdrops = s.Details.PresignImageURLs(ctx, backdropPaths, artworkkey.ImageBackdrop, string(imagesize.Large))
	}
	for i, p := range picks {
		item := items[i]
		title := WrappedTitle{
			Title: item.Title, Kind: item.Type, Year: item.Year, WatchSeconds: p.Seconds,
			Day: p.Day, Month: p.Month, Episodes: p.Episodes, Watches: p.Watches,
			PosterURL: posters[item.PosterPath], BackdropURL: backdrops[item.BackdropPath],
		}
		switch p.Slot {
		case "first":
			report.FirstTitle = &title
		case "latest":
			report.LatestTitle = &title
		case "run":
			report.EpisodeRun = &title
		case "rewatch":
			report.Rewatch = &title
		case "origin":
			report.OriginTitle = &title
		case "actor":
			report.ActorWorks = append(report.ActorWorks, title)
		case "genre":
			report.GenreTitle = &title
		case "decade":
			report.DecadeTitle = &title
		case "streak":
			report.StreakTitle = &title
		case "premiere":
			report.PremiereTitle = &title
		case "season":
			report.SeasonTitle = &title
		case "movie":
			report.TopMovies = append(report.TopMovies, title)
		case "series":
			report.TopSeries = append(report.TopSeries, title)
		case "month":
			report.MonthlyWinners = append(report.MonthlyWinners, title)
		}
	}
	return nil
}
