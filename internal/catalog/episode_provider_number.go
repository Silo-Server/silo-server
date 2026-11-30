package catalog

import "strings"

// EpisodeProviderNumberSQL is the SQL predicate that listed episode row e is
// the one its provider numbers season s, episode ep in its default order
// (models.Episode.ProviderNumbers), the numbers watch services, history
// imports and restore sets address episodes by: the row whose provider
// numbers are those (a series shown in another order), else the row shown at
// those numbers with no provider numbers of its own, unless a listed row of
// the series has them as its provider numbers. That is the lookup
// GetBySeriesAndProviderNumber makes for one episode.
func EpisodeProviderNumberSQL(e, s, ep string) string {
	return strings.NewReplacer("{e}", e, "{s}", s, "{ep}", ep).Replace(`(
		NOT {e}.unlisted
		AND (
			({e}.provider_season_number = {s} AND {e}.provider_episode_number = {ep})
			OR ({e}.provider_season_number IS NULL
				AND {e}.season_number = {s} AND {e}.episode_number = {ep}
				AND NOT EXISTS (
					SELECT 1 FROM episodes numbered
					WHERE numbered.series_id = {e}.series_id
					  AND numbered.provider_season_number = {s}
					  AND numbered.provider_episode_number = {ep}
					  AND NOT numbered.unlisted
				))
		))`)
}
