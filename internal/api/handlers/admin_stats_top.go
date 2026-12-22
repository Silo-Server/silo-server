package handlers

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/cache"
)

const (
	adminTopActivityCacheTTL    = 5 * time.Minute
	adminTopActivityCachePrefix = "days="

	adminTopActivityDefaultDays = 7
	adminTopActivityMinDays     = 1
	adminTopActivityMaxDays     = 30

	adminTopActivityDefaultLimit = 10
	adminTopActivityMinLimit     = 1
	adminTopActivityMaxLimit     = 25
)

// adminTopActivityPlayFilter keeps only history written by playback on this
// server that reached the watched threshold, so the leaderboards count what
// people actually finished here.
//
// Every playback stop writes its own row, so a title watched in ten sittings
// has ten rows and only the last is completed. Counting completed rows makes
// that one play, as the per-item play counts do; the time spent in the other
// sittings still shows in total_seconds.
//
// Playback from Silo and Jellyfin clients both writes `playback` rows.
// Marking something watched is not a play: `manual` rows (Silo clients) and
// `jellycompat` rows (Jellyfin clients) are all marks, and marking a series
// writes one row per episode. This is an allowlist rather than a denylist of
// known providers because plugin watch providers store their own arbitrary
// keys in `source` — a denylist would silently count any newly installed
// provider's imported backlog as local plays.
const adminTopActivityPlayFilter = `h.completed AND COALESCE(h.source, 'legacy') IN ('legacy', 'playback')`

// adminTopActivityQuerier is the part of a pool or transaction the
// leaderboard queries use.
type adminTopActivityQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// AdminTopTitle is one row of the most-watched-titles list. Episodes are rolled
// up to their series, so media_item_id is a series content id for TV.
type AdminTopTitle struct {
	MediaItemID string `json:"media_item_id"`
	Title       string `json:"title"`
	MediaType   string `json:"media_type"`
	Plays       int64  `json:"plays"`
	// TotalSeconds is watched time summed from finalized playback sessions, not
	// the runtime of the titles played. A title with no finalized session in
	// the window reports 0.
	TotalSeconds int64 `json:"total_seconds"`
}

// AdminTopProfile is one row of the most-active-profiles list.
type AdminTopProfile struct {
	UserID      int    `json:"user_id"`
	Username    string `json:"username"`
	ProfileID   string `json:"profile_id"`
	ProfileName string `json:"profile_name"`
	Plays       int64  `json:"plays"`
	// TotalSeconds is watched time summed from this profile's finalized
	// playback sessions, not the runtime of what it played.
	TotalSeconds int64 `json:"total_seconds"`
}

// AdminTopActivity is the GET /admin/stats/top-activity body.
type AdminTopActivity struct {
	Days     int               `json:"days"`
	Limit    int               `json:"limit"`
	Titles   []AdminTopTitle   `json:"titles"`
	Profiles []AdminTopProfile `json:"profiles"`
}

// AdminTopActivitySource returns cached or freshly queried leaderboards.
type AdminTopActivitySource interface {
	Get(ctx context.Context, days, limit int, outsidePostgres bool) (*AdminTopActivity, error)
	Invalidate()
}

// AdminTopActivityProvider serves the leaderboards with a longer TTL than the
// other dashboard aggregates: a seven-day ranking barely moves within minutes,
// and the query is the most expensive one on the page.
//
// The cached payload is a pointer because cache.TTLCache requires a comparable
// value type and this struct carries slices.
type AdminTopActivityProvider struct {
	pool  *pgxpool.Pool
	cache *cache.TTLCache[*AdminTopActivity]
	ttl   time.Duration
}

var _ AdminTopActivitySource = (*AdminTopActivityProvider)(nil)

// NewAdminTopActivityProvider creates a cached provider and subscribes it to
// the playback/admin invalidation channels when an event bus is configured.
func NewAdminTopActivityProvider(ctx context.Context, pool *pgxpool.Pool, bus cache.EventBus) (*AdminTopActivityProvider, error) {
	provider := &AdminTopActivityProvider{
		pool:  pool,
		cache: cache.NewTTLCache[*AdminTopActivity](),
		ttl:   adminTopActivityCacheTTL,
	}

	if bus == nil || ctx == nil {
		return provider, nil
	}

	handler := func(cache.Event) {
		provider.Invalidate()
	}
	for _, channel := range []string{cache.ChannelAdmin, cache.ChannelPlayback} {
		if err := bus.Subscribe(ctx, channel, handler); err != nil {
			provider.Close()
			return nil, fmt.Errorf("subscribing admin top activity provider to %s: %w", channel, err)
		}
	}

	return provider, nil
}

// Get returns the cached leaderboards when available, otherwise queries Postgres.
func (p *AdminTopActivityProvider) Get(ctx context.Context, days, limit int, outsidePostgres bool) (*AdminTopActivity, error) {
	if p == nil || p.pool == nil {
		return nil, fmt.Errorf("admin top activity provider is not configured")
	}
	days = clampQueryInt(days, adminTopActivityMinDays, adminTopActivityMaxDays)
	limit = clampQueryInt(limit, adminTopActivityMinLimit, adminTopActivityMaxLimit)
	key := adminTopActivityCachePrefix + strconv.Itoa(days) + "&limit=" + strconv.Itoa(limit)
	if outsidePostgres {
		key += "&profiles=sqlite"
	}
	if activity, ok := p.cache.Get(key); ok {
		return activity, nil
	}

	activity, err := queryAdminTopActivity(ctx, p.pool, days, limit, outsidePostgres)
	if err != nil {
		return nil, err
	}
	p.cache.Set(key, activity, p.ttl)
	return activity, nil
}

// Invalidate drops every cached window.
func (p *AdminTopActivityProvider) Invalidate() {
	if p == nil || p.cache == nil {
		return
	}
	p.cache.InvalidatePrefix(adminTopActivityCachePrefix)
}

// Close stops the background TTL sweeper.
func (p *AdminTopActivityProvider) Close() {
	if p == nil || p.cache == nil {
		return
	}
	p.cache.Close()
}

func queryAdminTopActivity(ctx context.Context, db adminTopActivityQuerier, days, limit int, outsidePostgres bool) (*AdminTopActivity, error) {
	if db == nil {
		return nil, fmt.Errorf("database not configured")
	}

	activity := &AdminTopActivity{
		Days:   days,
		Limit:  limit,
		Titles: []AdminTopTitle{},
	}

	// Episodes roll up to their series: a season binge should read as one show,
	// not twelve one-play entries.
	//
	// Plays come from completed user_watch_history playback rows (marks and
	// unfinished sittings are excluded, see adminTopActivityPlayFilter), while
	// total_seconds is watched time summed from finalized playback sessions —
	// user_watch_history.duration_seconds is the media's full runtime, so
	// summing it would report three hours for a movie someone abandoned after
	// a minute. Sessions are windowed on ended_at
	// — the same stop instant watched_at records — so a session that started
	// before the cutoff but stopped inside the window counts toward both plays
	// and watch time rather than only the former.
	//
	// Each session contributes its measured watch time, or the capped estimate
	// for rows recorded before measurement (see adminPlaybackWatchTimeSQL).
	//
	// The ranking is computed and limited first so the title lookup and the
	// watched-seconds aggregate only run over the rows that survive.
	titleRows, err := db.Query(ctx, `
		WITH ranked AS (
			SELECT COALESCE(ep.series_id, h.media_item_id) AS item_id,
			       bool_or(ep.content_id IS NOT NULL) AS is_series,
			       COUNT(*)::bigint AS plays
			FROM user_watch_history h
			LEFT JOIN episodes ep ON ep.content_id = h.media_item_id
			WHERE h.watched_at >= now() - make_interval(days => $1)
			  AND `+adminTopActivityPlayFilter+`
			GROUP BY 1
			ORDER BY plays DESC, item_id
			LIMIT $2
		),
		watched AS (
			SELECT COALESCE(ep.series_id, p.media_item_id) AS item_id,
			       SUM(`+adminPlaybackWatchTimeSQL("p")+`) AS total_seconds
			FROM admin_playback_history p
			LEFT JOIN episodes ep ON ep.content_id = p.media_item_id
			WHERE p.ended_at >= now() - make_interval(days => $1)
			  AND COALESCE(ep.series_id, p.media_item_id) IN (SELECT item_id FROM ranked)
			GROUP BY 1
		)
		SELECT r.item_id,
		       COALESCE(mi.title, '') AS title,
		       COALESCE(CASE WHEN r.is_series THEN 'series' ELSE mi.type END, '') AS media_type,
		       r.plays,
		       COALESCE(w.total_seconds, 0)::bigint AS total_seconds
		FROM ranked r
		LEFT JOIN media_items mi ON mi.content_id = r.item_id
		LEFT JOIN watched w ON w.item_id = r.item_id
		ORDER BY r.plays DESC, total_seconds DESC, r.item_id
	`, days, limit)
	if err != nil {
		return nil, fmt.Errorf("querying top titles: %w", err)
	}
	defer titleRows.Close()

	for titleRows.Next() {
		var title AdminTopTitle
		if err := titleRows.Scan(
			&title.MediaItemID,
			&title.Title,
			&title.MediaType,
			&title.Plays,
			&title.TotalSeconds,
		); err != nil {
			return nil, fmt.Errorf("scanning top title: %w", err)
		}
		activity.Titles = append(activity.Titles, title)
	}
	if err := titleRows.Err(); err != nil {
		return nil, fmt.Errorf("iterating top titles: %w", err)
	}
	titleRows.Close()

	activity.Profiles, err = queryAdminTopProfiles(ctx, db, days, limit, outsidePostgres)
	if err != nil {
		return nil, err
	}
	return activity, nil
}

func queryAdminTopProfiles(ctx context.Context, db adminTopActivityQuerier, days, limit int, outsidePostgres bool) ([]AdminTopProfile, error) {
	// A profile lists under its current name. One that no longer exists, or
	// whose store is not user_profiles, lists under the name on its most
	// recent admin playback-history row with a nonempty name, and under its
	// id when its rows are all unnamed or it has none.
	//
	// The ranking groups on (user_id, profile_id) alone: a profile that was
	// renamed mid-window would otherwise split into two rows. The name lookup
	// and the watched-seconds aggregate run after the limit, once per surviving
	// profile rather than once per history row. The total_seconds field is
	// watched time from finalized playback sessions.
	profileRows, err := db.Query(ctx, `
		WITH ranked AS (
			SELECT h.user_id,
			       h.profile_id,
			       COUNT(*)::bigint AS plays
			FROM user_watch_history h
			WHERE h.watched_at >= now() - make_interval(days => $1)
			  AND `+adminTopActivityPlayFilter+`
			GROUP BY 1, 2
			ORDER BY plays DESC, h.user_id, h.profile_id
			LIMIT $2
		),
		watched AS (
			SELECT p.user_id,
			       p.profile_id,
			       SUM(`+adminPlaybackWatchTimeSQL("p")+`) AS total_seconds
			FROM admin_playback_history p
			WHERE p.ended_at >= now() - make_interval(days => $1)
			  AND EXISTS (
				SELECT 1 FROM ranked r
				WHERE r.user_id = p.user_id AND r.profile_id = p.profile_id
			  )
			GROUP BY 1, 2
		)
		SELECT r.user_id,
		       COALESCE(u.username, '') AS username,
		       r.profile_id,
		       `+insightsProfileNameSQL("r")+` AS profile_name,
		       r.plays,
		       COALESCE(w.total_seconds, 0)::bigint AS total_seconds
		FROM ranked r
		LEFT JOIN users u ON u.id = r.user_id
		LEFT JOIN watched w ON w.user_id = r.user_id AND w.profile_id = r.profile_id
		`+insightsProfileJoinSQL("r", outsidePostgres)+`
		ORDER BY r.plays DESC, total_seconds DESC, r.user_id, r.profile_id
	`, days, limit)
	if err != nil {
		return nil, fmt.Errorf("querying top profiles: %w", err)
	}
	defer profileRows.Close()

	profiles := []AdminTopProfile{}
	for profileRows.Next() {
		var profile AdminTopProfile
		if err := profileRows.Scan(
			&profile.UserID,
			&profile.Username,
			&profile.ProfileID,
			&profile.ProfileName,
			&profile.Plays,
			&profile.TotalSeconds,
		); err != nil {
			return nil, fmt.Errorf("scanning top profile: %w", err)
		}
		profiles = append(profiles, profile)
	}
	if err := profileRows.Err(); err != nil {
		return nil, fmt.Errorf("iterating top profiles: %w", err)
	}

	return profiles, nil
}
