package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/database/readtx"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// ProgressSnapshot pairs a media item with the time its progress row last changed.
type ProgressSnapshot struct {
	ContentID string
	UpdatedAt time.Time
}

// ContinueWatchingProgressStore is what the superseded-episode check reads.
// userstore.UserStore satisfies it.
type ContinueWatchingProgressStore interface {
	PlayableTargetProgressStore
	ListProgressItemIDs(ctx context.Context, profileID string) ([]string, error)
}

// ContinueWatchingProgressFilter identifies in-progress entries that Continue
// Watching surfaces should hide: episodes superseded by a later-completed
// episode in the same series. The first-party sections fetcher and the
// jellycompat Resume endpoint share it so both surfaces agree on what "still
// watching" means.
type ContinueWatchingProgressFilter struct {
	pool *pgxpool.Pool
}

// NewContinueWatchingProgressFilter creates a filter. A nil pool disables the
// superseded-episode check, leaving entries unfiltered.
func NewContinueWatchingProgressFilter(pool *pgxpool.Pool) *ContinueWatchingProgressFilter {
	return &ContinueWatchingProgressFilter{pool: pool}
}

// SupersededEpisodeProgressIDs returns the content IDs of in-progress entries
// whose series has a later episode completed more recently than the entry's
// own progress. Those entries are stale: the viewer already moved past them.
// Non-episode entries never match. The length of the profile's history does
// not limit the answer.
func (f *ContinueWatchingProgressFilter) SupersededEpisodeProgressIDs(ctx context.Context, store ContinueWatchingProgressStore, profileID string, entries []userstore.WatchProgress) (map[string]struct{}, error) {
	superseded := make(map[string]struct{})
	if f == nil || f.pool == nil {
		return superseded, nil
	}
	inProgress := ProgressSnapshots(entries)
	if len(inProgress) == 0 {
		return superseded, nil
	}
	ids, updatedAts := splitProgressSnapshots(inProgress)
	collect := func(rows pgx.Rows) error {
		var mediaItemID string
		if err := rows.Scan(&mediaItemID); err != nil {
			return fmt.Errorf("scanning superseded episode progress: %w", err)
		}
		superseded[mediaItemID] = struct{}{}
		return nil
	}

	// PostgreSQL progress lives beside the catalog, so one statement answers.
	if source, ok := store.(userstore.ProgressSnapshotSource); ok {
		if pool, userID := source.ProgressSnapshotDatabase(); pool == f.pool {
			args := []any{ids, updatedAts, userID, profileID}
			if err := readtx.Query(ctx, f.pool, supersededEpisodesPostgresQuery, args, eachRow(collect),
				readtx.NoJIT, readtx.GenericPlan, readtx.NoSeqScan, readtx.NoSort); err != nil {
				return nil, fmt.Errorf("querying superseded episode progress: %w", err)
			}
			return superseded, nil
		}
	}

	since := slices.MinFunc(updatedAts, time.Time.Compare)
	completed, err := f.laterEpisodeCompletions(ctx, store, profileID, ids, since)
	if err != nil {
		return nil, err
	}
	if len(completed) == 0 {
		return superseded, nil
	}
	completedIDs, completedUpdatedAts := splitProgressSnapshots(completed)
	args := []any{ids, updatedAts, completedIDs, completedUpdatedAts}
	if err := queryWithoutJIT(ctx, f.pool, supersededEpisodesQuery, args, collect); err != nil {
		return nil, fmt.Errorf("querying superseded episode progress: %w", err)
	}
	return superseded, nil
}

// supersededEpisodesPostgresQuery answers for one profile ($3 user, $4
// profile) whose progress lives in the catalog database. It reads the
// profile's rows in each in-progress series ($1 IDs, $2 times) rather than
// looking up every later episode, most of which nobody watched.
//
// An episode ID that carries its series' anchor (episode-<provider>-<id>-…,
// contentid.ForEpisode) lies in one key range of the progress primary key.
// Every other episode comes from idx_episodes_series_unanchored, whose
// predicate is the NOT starts_with below and must stay identical to it.
// droppedSeriesStateQuery splits a series the same way.
//
// Times compare in whole seconds, the precision WatchProgress.UpdatedAt
// carries. The OFFSET 0 fences keep each read a key seek per series or per
// row: joined freely, the planner may read the profile's whole history, or all
// its hidden items, for each series.
//
// Run it on one generic plan without sequential scans or sorts. Until ANALYZE
// follows a large import, the planner takes the tables for empty and picks any
// index, or none, so each seek would read far too much. The progress reads and
// the episode lookups therefore order by the ID they seek, which only an index
// that leads with it supplies without a sort. They write one ID as a range,
// because an equality would make the ORDER BY redundant.
var supersededEpisodesPostgresQuery = `
		WITH resume AS MATERIALIZED (
			SELECT ip.content_id, ip_progress.updated_at, ip.series_id, ip.season_number, ip.episode_number
			FROM unnest($1::text[], $2::timestamptz[]) AS ip_progress(content_id, updated_at)
			CROSS JOIN LATERAL (
				SELECT e.content_id, e.series_id, e.season_number, e.episode_number
				FROM episodes e
				WHERE e.content_id >= ip_progress.content_id AND e.content_id <= ip_progress.content_id
				ORDER BY e.content_id
				LIMIT 1
			) ip
		), series AS MATERIALIZED (
			SELECT series_id, min(updated_at) AS since,
				('episode-' || substr(series_id, 8) || '-') COLLATE "C" AS id_from,
				('episode-' || substr(series_id, 8) || '.') COLLATE "C" AS id_to
			FROM resume
			GROUP BY series_id
		), done AS MATERIALIZED (
			SELECT e.series_id, e.season_number, e.episode_number, p.updated_at
			FROM series
			CROSS JOIN LATERAL (` + completedProgressSinceSQL("p.media_item_id >= series.id_from AND p.media_item_id < series.id_to") + `) p
			CROSS JOIN LATERAL (
				SELECT e.series_id, e.season_number, e.episode_number
				FROM episodes e
				WHERE e.content_id >= p.media_item_id AND e.content_id <= p.media_item_id
				ORDER BY e.content_id
				LIMIT 1
			) e
			WHERE e.series_id = series.series_id
			UNION ALL
			SELECT e.series_id, e.season_number, e.episode_number, p.updated_at
			FROM series
			CROSS JOIN LATERAL (
				SELECT e.content_id, e.series_id, e.season_number, e.episode_number
				FROM episodes e
				WHERE e.series_id = series.series_id
				  AND NOT starts_with(e.content_id, 'episode-' || substr(e.series_id, 8) || '-')
				OFFSET 0
			) e
			CROSS JOIN LATERAL (` + completedProgressSinceSQL("p.media_item_id >= e.content_id AND p.media_item_id <= e.content_id") + `) p
		)
		SELECT resume.content_id
		FROM resume
		WHERE EXISTS (
			SELECT 1 FROM done
			WHERE done.series_id = resume.series_id
			  AND (done.season_number, done.episode_number) > (resume.season_number, resume.episode_number)
			  AND (done.season_number = 0) = (resume.season_number = 0)
			  AND done.updated_at > resume.updated_at
		)`

// completedProgressSinceSQL reads the profile's visible completed rows that
// match a media item range and are newer than series.since.
func completedProgressSinceSQL(itemRange string) string {
	return `
				SELECT p.media_item_id, date_trunc('second', p.updated_at) AS updated_at
				FROM user_watch_progress p
				WHERE p.user_id = $3 AND p.profile_id = $4 AND ` + itemRange + `
				  AND p.completed AND date_trunc('second', p.updated_at) > series.since
				  AND NOT EXISTS (
					SELECT 1 FROM user_history_hidden_items hhi
					WHERE hhi.user_id = p.user_id AND hhi.profile_id = p.profile_id
					  AND hhi.media_item_id = p.media_item_id AND p.updated_at <= hhi.hidden_before
					OFFSET 0
				  )
				ORDER BY p.media_item_id
				OFFSET 0
			`
}

// laterEpisodeCompletions returns the progress of every episode after one of
// the in-progress ids in its series that was completed after since, for a
// store whose progress the catalog database cannot join.
func (f *ContinueWatchingProgressFilter) laterEpisodeCompletions(ctx context.Context, store ContinueWatchingProgressStore, profileID string, ids []string, since time.Time) ([]ProgressSnapshot, error) {
	rows, err := f.pool.Query(ctx, laterEpisodesQuery, ids)
	if err != nil {
		return nil, fmt.Errorf("querying later episodes of in-progress series: %w", err)
	}
	later, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("scanning later episodes of in-progress series: %w", err)
	}
	// Most later episodes of a long series are unwatched. One read of the
	// profile's item IDs saves looking each of them up.
	itemIDs, err := store.ListProgressItemIDs(ctx, profileID)
	if err != nil {
		return nil, fmt.Errorf("listing progress items for superseded episodes: %w", err)
	}
	hasProgress := make(map[string]struct{}, len(itemIDs))
	for _, id := range itemIDs {
		hasProgress[id] = struct{}{}
	}
	later = slices.DeleteFunc(later, func(id string) bool {
		_, ok := hasProgress[id]
		return !ok
	})
	progress, err := listPlayableTargetProgress(ctx, store, profileID, later)
	if err != nil {
		return nil, fmt.Errorf("listing completed progress for superseded episodes: %w", err)
	}
	completed := make([]userstore.WatchProgress, 0, len(progress))
	for _, entry := range progress {
		if entry.Completed {
			completed = append(completed, entry)
		}
	}
	return slices.DeleteFunc(ProgressSnapshots(completed), func(snapshot ProgressSnapshot) bool {
		return !snapshot.UpdatedAt.After(since)
	}), nil
}

// laterEpisodesQuery lists the episodes that could supersede one of the
// in-progress episodes in $1: same series, a later (season, episode), and the
// same specials side, as in supersededEpisodesQuery. For each series it starts
// from that series' earliest in-progress episode, so the result holds each
// candidate once. The lateral subquery reads each series as one range of
// episodes_series_season_episode_key; OFFSET 0 keeps the planner from
// flattening it into a hash join over the whole episodes table, which it picks
// when the in-progress series hold a large share of a small catalog.
const laterEpisodesQuery = `
		WITH first_in_progress AS (
			SELECT DISTINCT ON (ip.series_id, ip.season_number = 0)
			       ip.series_id, ip.season_number, ip.episode_number
			FROM episodes ip
			WHERE ip.content_id = ANY($1::text[])
			ORDER BY ip.series_id, ip.season_number = 0, ip.season_number, ip.episode_number
		)
		SELECT done.content_id
		FROM first_in_progress ip
		CROSS JOIN LATERAL (
			SELECT d.content_id
			FROM episodes d
			WHERE d.series_id = ip.series_id
			  AND (d.season_number, d.episode_number) > (ip.season_number, ip.episode_number)
			  AND (d.season_number = 0) = (ip.season_number = 0)
			OFFSET 0
		) done`

// ProgressSnapshots converts progress rows to snapshots, dropping rows with a
// blank media item ID or an unparseable timestamp.
func ProgressSnapshots(entries []userstore.WatchProgress) []ProgressSnapshot {
	snapshots := make([]ProgressSnapshot, 0, len(entries))
	for _, entry := range entries {
		contentID := strings.TrimSpace(entry.MediaItemID)
		if contentID == "" {
			continue
		}
		updatedAt, err := time.Parse(time.RFC3339, entry.UpdatedAt)
		if err != nil || updatedAt.IsZero() {
			continue
		}
		snapshots = append(snapshots, ProgressSnapshot{
			ContentID: contentID,
			UpdatedAt: updatedAt.UTC(),
		})
	}
	return snapshots
}

func splitProgressSnapshots(snapshots []ProgressSnapshot) ([]string, []time.Time) {
	contentIDs := make([]string, len(snapshots))
	updatedAts := make([]time.Time, len(snapshots))
	for i, snapshot := range snapshots {
		contentIDs[i] = snapshot.ContentID
		updatedAts[i] = snapshot.UpdatedAt
	}
	return contentIDs, updatedAts
}

// supersededEpisodesQuery takes the snapshots as unnest arrays instead of
// joining user_watch_progress because per-user progress may live in a SQLite
// store rather than this Postgres database. Specials (season 0) have no airing
// position, so only a later special supersedes a special, and a special never
// supersedes a regular episode.
const supersededEpisodesQuery = `
		WITH in_progress(content_id, updated_at) AS (
			SELECT * FROM unnest($1::text[], $2::timestamptz[])
		),
		completed(content_id, updated_at) AS (
			SELECT * FROM unnest($3::text[], $4::timestamptz[])
		)
		SELECT DISTINCT ip.content_id
		FROM in_progress ip_progress
		JOIN episodes ip ON ip.content_id = ip_progress.content_id
		JOIN episodes done
		  ON done.series_id = ip.series_id
		 AND (done.season_number, done.episode_number) > (ip.season_number, ip.episode_number)
		 AND (done.season_number = 0) = (ip.season_number = 0)
		JOIN completed done_progress
		  ON done_progress.content_id = done.content_id
		WHERE done_progress.updated_at > ip_progress.updated_at`

// FilterSupersededProgress drops entries whose media item ID is in the
// superseded set.
func FilterSupersededProgress(entries []userstore.WatchProgress, superseded map[string]struct{}) []userstore.WatchProgress {
	if len(entries) == 0 || len(superseded) == 0 {
		return entries
	}

	filtered := make([]userstore.WatchProgress, 0, len(entries))
	for _, entry := range entries {
		if _, ok := superseded[entry.MediaItemID]; ok {
			continue
		}
		filtered = append(filtered, entry)
	}
	return filtered
}

// HomeDismissalIndex maps media item ID to its dismissal row for one home surface.
type HomeDismissalIndex map[string]userstore.HomeItemDismissal

// NewHomeDismissalIndex builds an index from dismissal rows.
func NewHomeDismissalIndex(dismissals []userstore.HomeItemDismissal) HomeDismissalIndex {
	index := make(HomeDismissalIndex, len(dismissals))
	for _, dismissal := range dismissals {
		index[dismissal.MediaItemID] = dismissal
	}
	return index
}

// FilterProgress drops entries still covered by a dismissal. A dismissal only
// holds while the entry's progress timestamp matches the one captured when the
// user dismissed it; resuming playback re-surfaces the item.
func (idx HomeDismissalIndex) FilterProgress(entries []userstore.WatchProgress) []userstore.WatchProgress {
	if len(entries) == 0 || len(idx) == 0 {
		return entries
	}

	filtered := make([]userstore.WatchProgress, 0, len(entries))
	for _, entry := range entries {
		dismissal, ok := idx[entry.MediaItemID]
		if !ok || dismissal.ProgressUpdatedAt == nil || *dismissal.ProgressUpdatedAt != entry.UpdatedAt {
			filtered = append(filtered, entry)
		}
	}
	return filtered
}
