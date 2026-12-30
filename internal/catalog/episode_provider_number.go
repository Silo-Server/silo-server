package catalog

import "strings"

// EpisodesByProviderNumberSQL returns the listed episodes at a provider's
// default numbers (models.Episode.ProviderNumbers). Use it as a LATERAL
// subquery for batches so each branch can probe its own three-column index.
// Keep all provider matches so callers can detect ambiguity. Only fall back
// to displayed numbers when no listed provider match exists for this series.
func EpisodesByProviderNumberSQL(series, season, episode string) string {
	return strings.NewReplacer("{series}", series, "{season}", season, "{episode}", episode).Replace(`(
		WITH numbered AS (
			SELECT content_id, series_id, title FROM episodes
			WHERE series_id = {series} AND NOT unlisted
			  AND provider_season_number = {season} AND provider_episode_number = {episode}
		)
		SELECT content_id, series_id, title FROM numbered
		UNION ALL
		SELECT content_id, series_id, title FROM episodes
		WHERE series_id = {series} AND NOT unlisted
		  AND season_number = {season} AND episode_number = {episode}
		  AND provider_season_number IS NULL
		  AND NOT EXISTS (SELECT 1 FROM numbered)
	)`)
}
