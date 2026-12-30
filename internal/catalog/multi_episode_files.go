package catalog

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// A multi-episode file (S01E01-E02) links to its first episode only:
// media_files.episode_id names that episode and multi_episode_start/end hold
// the range. Every other episode the range spans is served by the same file.
// These statements give such an episode the folder membership and the file a
// direct link would.

// MaxEpisodeSpan bounds how many episodes past its first one a multi-episode
// file serves, so a lookup by episode searches only a few earlier episodes.
// Watch history import expands a multi-episode play over the same bound.
const MaxEpisodeSpan = 10

// EpisodeFileSeasonSQL and EpisodeFileEpisodeSQL are episode alias e's
// numbers in the order the series' files are named in: its file numbers when
// it records them (-1 when that order lacks it), else its own. A file's range
// (S01E01-E02) is in that order, so spans compare these.
func EpisodeFileSeasonSQL(e string) string {
	return "COALESCE(" + e + ".file_season_number, " + e + ".season_number)"
}

// EpisodeFileEpisodeSQL is EpisodeFileSeasonSQL's episode number.
func EpisodeFileEpisodeSQL(e string) string {
	return "COALESCE(" + e + ".file_episode_number, " + e + ".episode_number)"
}

// spannedEpisodeJoinSQL joins episodes "covered" to the present multi-episode
// files "mf" spanning it, linked to an earlier episode "first" of its season,
// all in the numbers the files are named with: a series shown in another
// order keeps a file on the episodes its name spans. -1 file numbers fall
// outside every range. A parked (unlisted) episode that kept file numbers a
// listed episode now holds is not covered, the same rule a direct link
// follows (EpisodeNamedByFileSQL), so it gets no membership, playback or
// completion from the listed episode's file.
var spannedEpisodeJoinSQL = spannedEpisodeJoin("AND mf.missing_since IS NULL")

// spannedEpisodeJoin is spannedEpisodeJoinSQL with fileCondition, an SQL
// condition on media_files mf starting with AND, in place of its presence
// check.
func spannedEpisodeJoin(fileCondition string) string {
	return fmt.Sprintf(`
	JOIN episodes first ON first.series_id = covered.series_id
	     AND %[2]s = %[3]s
	     AND %[4]s BETWEEN %[5]s::bigint - %[1]d AND %[5]s::bigint - 1
	JOIN media_files mf ON mf.episode_id = first.content_id
	     %[6]s
	     AND mf.multi_episode_end > mf.multi_episode_start
	     AND %[5]s BETWEEN mf.multi_episode_start AND mf.multi_episode_end
	     AND (NOT covered.unlisted OR covered.metadata_source = 'scanner_fallback'
	          OR NOT EXISTS (
	              SELECT 1 FROM episodes listed
	              WHERE listed.series_id = covered.series_id
	                AND listed.content_id <> covered.content_id
	                AND NOT listed.unlisted
	                AND %[7]s = %[3]s
	                AND %[8]s = %[5]s))`, MaxEpisodeSpan,
		EpisodeFileSeasonSQL("first"), EpisodeFileSeasonSQL("covered"),
		EpisodeFileEpisodeSQL("first"), EpisodeFileEpisodeSQL("covered"), fileCondition,
		EpisodeFileSeasonSQL("listed"), EpisodeFileEpisodeSQL("listed"))
}

// SpanningFilesSQL selects the ids of the multi-episode files linked to an
// earlier episode that span the episode whose content ID is episodeExpr, by
// the same numbers as every other span reader, present or missing: trickplay
// admin lists a missing file so it can say why it has no previews.
func SpanningFilesSQL(episodeExpr string) string {
	return `SELECT mf.id
		FROM episodes covered` + spannedEpisodeJoin("") + `
		WHERE covered.content_id = ` + episodeExpr
}

// ServedEpisodeFilesSQL selects (episode_id, media_file_id) for every present
// file serving an episode in $1::text[]: a file linked to it, or a
// multi-episode file spanning it.
var ServedEpisodeFilesSQL = `
	SELECT mf.episode_id, mf.id
	FROM media_files mf
	WHERE mf.episode_id = ANY($1::text[])
	  AND mf.missing_since IS NULL
	UNION
	SELECT covered.content_id, mf.id
	FROM episodes covered` + spannedEpisodeJoinSQL + `
	WHERE covered.content_id = ANY($1::text[])`

// NoServingEpisodeFileSQL holds for a membership el whose episode has no
// present file in its folder, linked or spanning it.
var NoServingEpisodeFileSQL = `NOT EXISTS (
		SELECT 1
		FROM media_files mf
		WHERE mf.media_folder_id = el.media_folder_id
		  AND mf.episode_id = el.episode_id
		  AND mf.missing_since IS NULL
	)
	AND NOT EXISTS (
		SELECT 1
		FROM episodes covered` + spannedEpisodeJoinSQL + `
		WHERE covered.content_id = el.episode_id
		  AND mf.media_folder_id = el.media_folder_id
	)`

// EpisodeHasServingFileSQL holds for an episode e with a present file, linked
// or spanning it.
var EpisodeHasServingFileSQL = `(EXISTS (
		SELECT 1 FROM media_files mf
		WHERE mf.episode_id = e.content_id AND mf.missing_since IS NULL
	) OR EXISTS (
		SELECT 1
		FROM episodes covered` + spannedEpisodeJoinSQL + `
		WHERE covered.content_id = e.content_id
	))`

// SpanningEpisodeFileExistsSQL holds when a present multi-episode file linked
// to an earlier episode spans the episode whose content ID is episodeExpr, and
// that file meets fileCondition, an SQL condition on media_files mf.
func SpanningEpisodeFileExistsSQL(episodeExpr, fileCondition string) string {
	return `EXISTS (
		SELECT 1
		FROM episodes covered` + spannedEpisodeJoinSQL + `
		WHERE covered.content_id = ` + episodeExpr + `
		  AND ` + fileCondition + `
	)`
}

// SpannedEpisodesSQL selects (content_id, file_season_number,
// file_episode_number) of the later episodes that the present multi-episode
// files matching filePredicate, an SQL condition on media_files mf, serve.
// The numbers are the ones the files are named with (EpisodeFileSeasonSQL),
// which a series shown in another order does not show.
func SpannedEpisodesSQL(filePredicate string) string {
	return `SELECT DISTINCT covered.content_id,
		       ` + EpisodeFileSeasonSQL("covered") + ` AS file_season_number,
		       ` + EpisodeFileEpisodeSQL("covered") + ` AS file_episode_number
		FROM episodes covered` + spannedEpisodeJoinSQL + `
		WHERE ` + filePredicate
}

// SpannedEpisodeIDsSQL selects the content_id of each later episode spanned by
// a present multi-episode file mf matching fileCondition. It selects the same
// episodes as SpannedEpisodesSQL, including the parked-episode check, stated as
// a top-level NOT EXISTS so PostgreSQL can plan it as an anti-join without a
// SubPlan. Multiple matching files can span the same episode, so callers use it
// in membership tests (EXISTS, IN, UNION).
func SpannedEpisodeIDsSQL(fileCondition string) string {
	return fmt.Sprintf(`SELECT covered.content_id
		FROM media_files mf
		JOIN episodes first ON first.content_id = mf.episode_id
		JOIN episodes covered ON covered.series_id = first.series_id
		     AND %[2]s = %[3]s
		     AND %[4]s BETWEEN %[5]s::bigint + 1 AND %[5]s::bigint + %[1]d
		     AND %[4]s BETWEEN mf.multi_episode_start AND mf.multi_episode_end
		WHERE mf.episode_id IS NOT NULL
		  AND mf.missing_since IS NULL
		  AND mf.multi_episode_end > mf.multi_episode_start
		  AND (%[6]s)
		  AND NOT EXISTS (
		      SELECT 1 FROM episodes listed
		      WHERE covered.unlisted
		        AND covered.metadata_source IS DISTINCT FROM 'scanner_fallback'
		        AND listed.series_id = covered.series_id
		        AND listed.content_id <> covered.content_id
		        AND NOT listed.unlisted
		        AND %[7]s = %[2]s
		        AND %[8]s = %[4]s
		  )`, MaxEpisodeSpan,
		EpisodeFileSeasonSQL("covered"), EpisodeFileSeasonSQL("first"),
		EpisodeFileEpisodeSQL("covered"), EpisodeFileEpisodeSQL("first"),
		fileCondition,
		EpisodeFileSeasonSQL("listed"), EpisodeFileEpisodeSQL("listed"))
}

// ServedEpisodeIDsSQL selects the content_id of every episode served by a
// present file mf matching fileCondition: directly linked episodes UNION ALL
// later episodes spanned by multi-episode files (SpannedEpisodeIDsSQL).
// Multiple matching files can serve the same episode, so callers use it in
// membership tests (EXISTS, IN, UNION).
func ServedEpisodeIDsSQL(fileCondition string) string {
	return `SELECT mf.episode_id AS content_id
		FROM media_files mf
		WHERE mf.episode_id IS NOT NULL
		  AND mf.missing_since IS NULL
		  AND (` + fileCondition + `)
		UNION ALL
		` + SpannedEpisodeIDsSQL(fileCondition)
}

// episodeFileRuleSQL separates direct links from spanned IDs under OR or
// negation. A nested-loop anti-join against all matching files can rescan
// that list for every title skipped at the start of a page.
func episodeFileRuleSQL(episodeID, condition string, negate, inDisjunction, probeFiles bool) string {
	if negate || inDisjunction {
		direct := fmt.Sprintf(`EXISTS (
			SELECT 1 FROM media_files mf
			WHERE mf.episode_id = %s
			  AND mf.missing_since IS NULL
			  AND %s
		)`, episodeID, condition)
		if negate {
			covered := fmt.Sprintf(`EXISTS (
				SELECT 1 FROM (%s) covered_ids WHERE covered_ids.content_id = %s
			)`, SpannedEpisodeIDsSQL(condition), episodeID)
			// IS FALSE keeps both checks out of nested-loop anti-joins.
			// A page can hash the matches or probe by episode, even when
			// the planner underestimates how many episodes share files.
			// Leave totals free to use bulk anti-joins.
			if probeFiles {
				return "(" + direct + " IS FALSE AND " + covered + " IS FALSE)"
			}
			return "(NOT " + direct + " AND NOT " + covered + ")"
		}
		// Under OR, an IN subplan that cannot hash would rescan every
		// shared ID for each title. Look back from this episode instead
		// so PostgreSQL can probe the file-position index for anchors.
		return "(" + direct + " OR " + SpanningEpisodeFileExistsSQL(episodeID, condition) + ")"
	}
	// Keep the WITH inside the derived table so the outer EXISTS can
	// become a semi-join without repeating the file scans.
	return fmt.Sprintf(`EXISTS (
		SELECT 1
		FROM (
			WITH qualifying AS MATERIALIZED (
				%s
			)
			SELECT content_id FROM qualifying
		) served
		WHERE served.content_id = %s
	)`, ServedEpisodeIDsSQL(condition), episodeID)
}

// SpanReachSQL selects the episodes in the text[] parameter param and the ones
// a multi-episode file linked to one of them could span. Membership cleanup
// after a file changes checks them all.
func SpanReachSQL(param string) string {
	return fmt.Sprintf(`(
		SELECT later.content_id
		FROM episodes listed
		JOIN episodes later ON later.series_id = listed.series_id
		     AND %[3]s = %[4]s
		     AND %[5]s BETWEEN %[6]s AND %[6]s::bigint + %[1]d
		WHERE listed.content_id = ANY(%[2]s)
		UNION
		SELECT unnest(%[2]s)
	)`, MaxEpisodeSpan, param,
		EpisodeFileSeasonSQL("later"), EpisodeFileSeasonSQL("listed"),
		EpisodeFileEpisodeSQL("later"), EpisodeFileEpisodeSQL("listed"))
}

// SpannedEpisodeIDs lists the later episodes the present multi-episode file
// fileID serves (SpannedEpisodesSQL), in the order the file's range names
// them.
func (r *EpisodeRepository) SpannedEpisodeIDs(ctx context.Context, fileID int) ([]string, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT content_id FROM (`+SpannedEpisodesSQL("mf.id = $1")+`) spanned
		ORDER BY file_season_number, file_episode_number`, fileID)
	if err != nil {
		return nil, fmt.Errorf("episodes spanned by file %d: %w", fileID, err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("episodes spanned by file %d: %w", fileID, err)
	}
	return ids, nil
}

// InsertSpannedEpisodeMemberships adds the missing memberships of episodes
// spanned by present multi-episode files, after each file's first episode, and
// returns the series of the added rows. filePredicate is an SQL condition on
// media_files mf that selects the files to consider, with args as its
// parameters from $1. Callers recompute the series' membership denorms.
//
// Curated rebind and split lock a series row before changing its memberships,
// so this locks the candidate series first, in content ID order, and inserts in
// a later statement.
func InsertSpannedEpisodeMemberships(ctx context.Context, tx pgx.Tx, filePredicate string, args ...any) ([]string, error) {
	candidateSeriesIDs, err := spannedMembershipCandidateSeries(ctx, tx, filePredicate, args...)
	if err != nil {
		return nil, err
	}
	if len(candidateSeriesIDs) == 0 {
		return nil, nil
	}
	if _, err := tx.Exec(ctx, lockSeriesAirDatesSQL, candidateSeriesIDs); err != nil {
		return nil, fmt.Errorf("locking series for spanned episode library membership: %w", err)
	}

	var seriesIDs []string
	if err := tx.QueryRow(ctx, `
		WITH inserted AS (
			INSERT INTO episode_libraries (
				episode_id, media_folder_id, first_seen_at, first_seen_scan_run_id
			)
			SELECT covered.content_id,
			       mf.media_folder_id,
			       MIN(mf.created_at),
			       (array_agg(mf.first_seen_scan_run_id ORDER BY mf.created_at ASC, mf.id ASC))[1]`+missingSpannedMembershipSQL(filePredicate)+`
			GROUP BY covered.content_id, mf.media_folder_id
			ON CONFLICT (episode_id, media_folder_id) DO NOTHING
			RETURNING episode_id
		)
		SELECT COALESCE(array_agg(DISTINCT e.series_id), ARRAY[]::text[])
		FROM inserted i
		JOIN episodes e ON e.content_id = i.episode_id
	`, args...).Scan(&seriesIDs); err != nil {
		return nil, fmt.Errorf("adding spanned episode library membership: %w", err)
	}
	return seriesIDs, nil
}

// missingSpannedMembershipSQL is the FROM and WHERE clauses selecting the
// spanned episodes of the files matching filePredicate that have no
// membership in the file's folder yet.
func missingSpannedMembershipSQL(filePredicate string) string {
	return `
		FROM episodes covered` + spannedEpisodeJoinSQL + `
		WHERE ` + filePredicate + `
		  AND NOT EXISTS (
			SELECT 1 FROM episode_libraries el
			WHERE el.episode_id = covered.content_id
			  AND el.media_folder_id = mf.media_folder_id
		  )`
}

// spannedMembershipCandidateSeries returns the series that
// InsertSpannedEpisodeMemberships would add memberships to.
func spannedMembershipCandidateSeries(ctx context.Context, tx pgx.Tx, filePredicate string, args ...any) ([]string, error) {
	var seriesIDs []string
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(array_agg(DISTINCT covered.series_id), ARRAY[]::text[])`+missingSpannedMembershipSQL(filePredicate), args...).Scan(&seriesIDs); err != nil {
		return nil, fmt.Errorf("finding spanned episode library membership: %w", err)
	}
	return seriesIDs, nil
}
