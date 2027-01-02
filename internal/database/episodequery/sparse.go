// Package episodequery shares PostgreSQL episode lookups between catalog and watch state.
package episodequery

// SparseSeries returns CTEs for a unique set of series_key values. A long
// local series may have thousands of scheduled episodes but only a few
// files or library links. Seek the ends of its actual ID range in
// idx_episodes_series_unanchored_id, then read at most 129 links in that range.
// Other series' IDs can interleave and a single ID can have multiple links.
// Callers must recheck ownership and use the full lookup on overflow.
//
// Both arguments are fixed SQL fragments. links selects episode_id from
// the appropriate availability source between bounds.lo and bounds.hi.
func SparseSeries(series, links string) string {
	return `candidates AS MATERIALIZED (
		SELECT src.series_key, ARRAY(` + links + `
			LIMIT 129
		) AS ids
		FROM ` + series + ` src
		CROSS JOIN LATERAL (
			SELECT min(e.content_id) AS lo, max(e.content_id) AS hi
			FROM episodes e
			WHERE e.series_id = src.series_key AND NOT starts_with(e.series_id, 'series-')
		) bounds
		WHERE NOT starts_with(src.series_key, 'series-')
		  AND EXISTS (
			SELECT 1 FROM episodes e
			WHERE e.series_id = src.series_key AND NOT starts_with(e.series_id, 'series-')
			OFFSET 255
		  )
	), sparse AS MATERIALIZED (
		SELECT series_key, ids FROM candidates WHERE cardinality(ids) <= 128
	)`
}
