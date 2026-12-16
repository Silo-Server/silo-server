package catalog

import "strings"

// EpisodeNamedByFileSQL is the SQL predicate that episode row e of the series
// seriesExpr is the episode file row mf's numbers name. A file's numbers are
// in the order the series' files are named in, which an episode records in
// file_season_number/file_episode_number when it is not its own numbering
// (-1 when that order lacks the episode, which no file name carries). An
// episode without file numbers of its own is named by its shown numbers, unless
// another listed episode of the series carries those numbers as its file
// numbers.
//
// An episode the series' order no longer lists (unlisted) keeps the file
// numbers an earlier order gave it, so it names no file: a listed episode
// takes the file. A scanner placeholder is the exception, since its file is
// what it stands in for.
func EpisodeNamedByFileSQL(e, mf, seriesExpr string) string {
	return strings.NewReplacer("{e}", e, "{mf}", mf, "{series}", seriesExpr).Replace(`
		{mf}.season_number = COALESCE({e}.file_season_number, {e}.season_number)
		AND {mf}.episode_number = COALESCE({e}.file_episode_number, {e}.episode_number)
		AND (NOT {e}.unlisted OR {e}.metadata_source = 'scanner_fallback')
		AND NOT EXISTS (
			SELECT 1 FROM episodes named
			WHERE named.series_id = {series} AND named.content_id <> {e}.content_id
			  AND {e}.file_season_number IS NULL
			  AND named.file_season_number = {mf}.season_number
			  AND named.file_episode_number = {mf}.episode_number
			  AND NOT named.unlisted
		)`)
}
