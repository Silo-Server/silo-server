package handlers

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

var ErrWrappedUnavailable = errors.New("wrapped unavailable")

type WrappedService struct {
	Pool   *pgxpool.Pool
	Stores userstore.UserStoreProvider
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
}

type WrappedImport struct {
	Source      string
	CompletedAt time.Time
}

// Keep a year-end burst of personal reads out of the gate used by admins.
var wrappedReadSlots = make(chan struct{}, 3)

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

func (s *WrappedService) Read(ctx context.Context, viewer PersonalListViewer, year int, tz string) (WrappedReport, error) {
	now := time.Now().UTC()
	win, err := resolveInsightsWindow(now, InsightsRangeCustom, fmt.Sprintf("%04d-01-01", year), fmt.Sprintf("%04d-12-31", year), tz)
	if err != nil || year < 1 || win.TZ == "Local" || win.From.After(now) {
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
	select {
	case wrappedReadSlots <- struct{}{}:
		defer func() { <-wrappedReadSlots }()
	case <-ctx.Done():
		return WrappedReport{}, ctx.Err()
	}

	report := WrappedReport{Year: year, TZ: win.TZ, Months: make([]float64, 12)}
	opts := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	err = pgx.BeginTxFunc(ctx, s.Pool, opts, func(tx pgx.Tx) error {
		if err := report.readViewing(ctx, tx, viewer, win); err != nil {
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
	return report, nil
}

// Keep the lifetime milestone and the year behind the same access checks.
// Removal hides past sessions; marking unwatched leaves them in History.
// Time includes every positive session. A brief start alone doesn't count
// a distinct title, but multiple sittings of the same title can qualify it.
func (r *WrappedReport) readViewing(ctx context.Context, tx pgx.Tx, viewer PersonalListViewer, win resolvedInsightsWindow) error {
	args := []any{viewer.UserID, viewer.ProfileID, win.From, win.To, win.TZ, insightsMinPlaySeconds}
	idx := len(args) + 1
	conditions := []string{"h.user_id = $1", "h.profile_id = $2"}
	catalog.ApplyListedLibraryAccessFilter("mi.content_id", viewer.Access, &conditions, &args, &idx)
	catalog.ApplySectionAccessFilter("mi", viewer.Access, &conditions, &args, &idx)
	var episode []string
	if viewer.Access.AllowedLibraryIDs == nil {
		episode = append(episode, "EXISTS (SELECT 1 FROM episode_libraries el WHERE el.episode_id = ep.content_id)")
	}
	catalog.ApplyEpisodeLibraryAccessFilter("ep.content_id", viewer.Access, &episode, &args, &idx)
	conditions = append(conditions, "(ep.content_id IS NULL OR ("+strings.Join(episode, " AND ")+"))")
	// The same query can read a handful of sessions or years of activity.
	// Plan with the actual profile and library lists, as catalog search does.
	rows, err := tx.Query(ctx, `
		WITH visible AS (
			SELECT h.started_at, h.media_item_id, h.measured, h.completed,
			    ep.content_id IS NOT NULL AS episode, `+adminPlaybackWatchTimeSQL("h")+` AS seconds
			FROM admin_playback_history h
			JOIN user_profiles p ON p.user_id = h.user_id AND p.id = h.profile_id
			LEFT JOIN episodes ep ON ep.content_id = h.media_item_id
			JOIN media_items mi ON mi.content_id = COALESCE(ep.series_id, h.media_item_id)
			WHERE `+strings.Join(conditions, " AND ")+`
			  AND h.started_at BETWEEN p.created_at AND now()
			  AND h.ended_at >= p.created_at
			  AND (mi.type = 'movie' OR (mi.type = 'series' AND ep.content_id IS NOT NULL))
			  AND NOT EXISTS (
			    SELECT 1 FROM user_history_hidden_items hi
			    WHERE hi.user_id = h.user_id AND hi.profile_id = h.profile_id
			      AND hi.media_item_id = h.media_item_id
			      AND h.started_at <= COALESCE(hi.removed_before, hi.hidden_before)
			  )
		), annual AS (
			SELECT *, (started_at AT TIME ZONE $5)::date AS day FROM visible
			WHERE started_at >= $3 AND started_at < $4 AND seconds > 0
		), items AS (
			SELECT media_item_id, episode FROM annual
			GROUP BY media_item_id, episode
			HAVING BOOL_OR(completed) OR SUM(seconds) >= $6
		), totals AS (
			SELECT COUNT(*) FILTER (WHERE NOT episode) AS movies, COUNT(*) FILTER (WHERE episode) AS episodes
			FROM items
		), daily AS (
			SELECT day, SUM(seconds) AS seconds, BOOL_OR(NOT measured) AS estimated
			FROM annual GROUP BY day
		)
		SELECT (SELECT MIN(started_at) FROM visible WHERE seconds > 0), movies, episodes,
			day, COALESCE(seconds, 0), COALESCE(estimated, false)
		FROM totals LEFT JOIN daily ON true ORDER BY day`, append([]any{pgx.QueryExecModeCacheDescribe}, args...)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var day *time.Time
		var seconds float64
		var estimated bool
		if err := rows.Scan(&r.FirstWatchedAt, &r.Movies, &r.Episodes, &day, &seconds, &estimated); err != nil {
			return err
		}
		if day == nil {
			continue
		}
		r.ActiveDays++
		r.WatchSeconds += seconds
		r.Months[day.Month()-1] += seconds
		r.Estimated = r.Estimated || estimated
		if seconds > r.BusiestDaySeconds {
			r.BusiestDay, r.BusiestDaySeconds = day.Format(time.DateOnly), seconds
		}
	}
	return rows.Err()
}
