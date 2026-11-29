package catalog

import "strings"

// EpisodeNamedByFileSQL is the SQL predicate that episode row e of the series
// seriesExpr is the episode file row mf's numbers name. A file's numbers are
// in the order the series' files are named in, which an episode records in
// file_season_number/file_episode_number when it is not its own numbering
// (-1 when that order lacks the episode, which no file name carries). An
// episode without file numbers of its own is named by its shown numbers, unless
// another episode of the series carries those numbers as its file numbers.
func EpisodeNamedByFileSQL(e, mf, seriesExpr string) string {
	return strings.NewReplacer("{e}", e, "{mf}", mf, "{series}", seriesExpr).Replace(`
		{mf}.season_number = COALESCE({e}.file_season_number, {e}.season_number)
		AND {mf}.episode_number = COALESCE({e}.file_episode_number, {e}.episode_number)
		AND NOT EXISTS (
			SELECT 1 FROM episodes named
			WHERE named.series_id = {series} AND named.content_id <> {e}.content_id
			  AND {e}.file_season_number IS NULL
			  AND named.file_season_number = {mf}.season_number
			  AND named.file_episode_number = {mf}.episode_number
		)`)
}
