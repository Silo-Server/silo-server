package catalog

import (
	"context"
	"fmt"
)

// RecapEpisode is one episode a Watch Companion recap may read, in the
// numbers the series is shown in.
type RecapEpisode struct {
	ContentID string
	// SeasonID is "" for a row with no season row.
	SeasonID string
	Season   int
	Number   int
	Title    string
	// Unlisted marks a row the series' structure provider no longer lists.
	Unlisted bool
	// Synopsis is the provider's description of the episode.
	Synopsis string
}

// RecapSeasons is the episodes of the two seasons a recap reads from.
type RecapSeasons struct {
	// Current is every episode of the playing episode's season, later ones
	// included, specials and unlisted rows too when that season holds them.
	Current []RecapEpisode
	// Previous is every episode of the nearest earlier season that has any,
	// numbered above 0: the season "Last season" recaps.
	Previous []RecapEpisode
}

// RecapSeasons reads the episodes of season and of the nearest earlier season
// above 0 that lists an episode, each in a library, for a recap of an episode of
// season. A season whose every episode is unlisted is skipped, so it does not
// hide a listed season before it. It is
// bounded by those two seasons, so a long series reads two seasons and not
// its whole list, and EpisodeRepository.ListAdjacentInSeriesFor (one
// neighbor, across seasons) cannot give a season's window. The rows come as
// they are; the recap plan decides which of them count.
func (r *EpisodeRepository) RecapSeasons(ctx context.Context, seriesID string, season int) (RecapSeasons, error) {
	rows, err := r.pool.Query(ctx, `
		WITH previous AS (
			SELECT max(season_number) AS season_number
			FROM episodes
			WHERE series_id = $1
			  AND season_number > 0
			  AND season_number < $2
			  AND NOT unlisted
			  AND `+episodeAvailabilityPredicate+`
		)
		SELECT content_id, COALESCE(season_id, ''), season_number, episode_number, COALESCE(title, ''), unlisted, COALESCE(overview, '')
		FROM episodes
		WHERE series_id = $1
		  AND (season_number = $2 OR season_number = (SELECT season_number FROM previous))
		  AND `+episodeAvailabilityPredicate+`
		ORDER BY season_number ASC, episode_number ASC, content_id ASC`, seriesID, season)
	if err != nil {
		return RecapSeasons{}, fmt.Errorf("listing recap episodes: %w", err)
	}
	defer rows.Close()

	var out RecapSeasons
	for rows.Next() {
		var e RecapEpisode
		if err := rows.Scan(&e.ContentID, &e.SeasonID, &e.Season, &e.Number, &e.Title, &e.Unlisted, &e.Synopsis); err != nil {
			return RecapSeasons{}, fmt.Errorf("scanning recap episode: %w", err)
		}
		if e.Season == season {
			out.Current = append(out.Current, e)
		} else {
			out.Previous = append(out.Previous, e)
		}
	}
	if err := rows.Err(); err != nil {
		return RecapSeasons{}, fmt.Errorf("listing recap episodes: %w", err)
	}
	return out, nil
}

// EarlierSeriesEpisodes reads every episode of the series shown before episode
// number of season, from every season, in the order the series is shown in: the
// reach of a Watch Companion question, which RecapSeasons' two seasons do not
// bound. Like RecapSeasons it lists only episodes in a library, and the rows,
// specials and unlisted ones included, come as they are.
func (r *EpisodeRepository) EarlierSeriesEpisodes(ctx context.Context, seriesID string, season, number int) ([]RecapEpisode, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT content_id, COALESCE(season_id, ''), season_number, episode_number, unlisted, COALESCE(overview, '')
		FROM episodes
		WHERE series_id = $1
		  AND (season_number, episode_number) < ($2, $3)
		  AND `+episodeAvailabilityPredicate+`
		ORDER BY season_number ASC, episode_number ASC`, seriesID, season, number)
	if err != nil {
		return nil, fmt.Errorf("listing earlier episodes: %w", err)
	}
	defer rows.Close()

	var out []RecapEpisode
	for rows.Next() {
		var e RecapEpisode
		if err := rows.Scan(&e.ContentID, &e.SeasonID, &e.Season, &e.Number, &e.Unlisted, &e.Synopsis); err != nil {
			return nil, fmt.Errorf("scanning earlier episode: %w", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing earlier episodes: %w", err)
	}
	return out, nil
}

// ServedEpisodes lists, for each present file of fileIDs, every episode it
// serves: the one it is linked to and the later ones a multi-episode file
// spans (multi_episode_files.go). A missing file has no entry.
func (r *EpisodeRepository) ServedEpisodes(ctx context.Context, fileIDs []int) (map[int][]string, error) {
	served := make(map[int][]string, len(fileIDs))
	if len(fileIDs) == 0 {
		return served, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT mf.id, mf.episode_id
		FROM media_files mf
		WHERE mf.id = ANY($1::bigint[])
		  AND mf.episode_id IS NOT NULL
		  AND mf.missing_since IS NULL
		UNION
		SELECT mf.id, covered.content_id
		FROM episodes covered`+spannedEpisodeJoinSQL+`
		WHERE mf.id = ANY($1::bigint[])
		ORDER BY 1, 2`, fileIDs)
	if err != nil {
		return nil, fmt.Errorf("listing episodes served by files: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			fileID    int
			episodeID string
		)
		if err := rows.Scan(&fileID, &episodeID); err != nil {
			return nil, fmt.Errorf("scanning episode served by a file: %w", err)
		}
		served[fileID] = append(served[fileID], episodeID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing episodes served by files: %w", err)
	}
	return served, nil
}
