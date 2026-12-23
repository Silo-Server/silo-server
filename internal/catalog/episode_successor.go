package catalog

import (
	"context"
	"fmt"
	"strings"
)

// SuccessorsAfterFiles walks forward from the video the viewers actually
// watched. A profile's solo history cannot skip an episode for the party.
// Resolve the immediate successor before checking its files and access, so
// a gap or an unavailable episode stops the walk instead of jumping ahead.
// The caller must also check the parent series and the final selected file.
func (r *EpisodeRepository) SuccessorsAfterFiles(ctx context.Context, anchors map[string]int, filter AccessFilter) (map[string]string, error) {
	if len(anchors) == 0 {
		return nil, nil
	}
	ids := make([]string, 0, len(anchors))
	files := make([]int, 0, len(anchors))
	for id, file := range anchors {
		ids = append(ids, id)
		files = append(files, file)
	}
	conditions, args := MediaFileAccessSQL("mf", filter, []any{ids, files})
	conditions = append(conditions, "mf.episode_id = successor.content_id", "mf.missing_since IS NULL",
		"COALESCE(mf.presentation_part_index, 1) <= 1")
	// The unique series/season/episode index supplies the order. Use actual
	// covered IDs instead of adding the size of a range to the episode number:
	// the series' file numbering and display numbering can differ.
	rows, err := r.pool.Query(ctx, `
		WITH anchors AS MATERIALIZED (
			SELECT e.content_id, e.series_id, e.season_number, e.episode_number,
				mi.episode_labels = 'air_date' AS dated,
				CASE WHEN f.multi_episode_end > f.multi_episode_start THEN
					ARRAY(SELECT content_id FROM (`+SpannedEpisodesSQL("mf.id = f.id")+`) span)
					ELSE ARRAY[]::text[] END AS covered
			FROM unnest($1::text[], $2::int[]) a(item_id, file_id)
			JOIN episodes e ON e.content_id = a.item_id
			JOIN media_items mi ON mi.content_id = e.series_id
			LEFT JOIN media_files f ON f.id = a.file_id
			WHERE COALESCE(f.presentation_part_index,1) >= COALESCE(f.presentation_part_total,1)
		)
		SELECT a.content_id, successor.content_id
		FROM anchors a
		CROSS JOIN LATERAL (
			SELECT n.content_id, n.season_number, n.episode_number
			FROM episodes n
			WHERE n.series_id = a.series_id
			  AND (n.season_number, n.episode_number) > (a.season_number, a.episode_number)
			  AND (n.season_number = 0) = (a.season_number = 0)
			  AND `+episodeShownSQL("n")+`
			  AND NOT (n.content_id = ANY(a.covered))
			ORDER BY n.season_number, n.episode_number
			LIMIT 1
		) successor
		WHERE (a.dated OR
			(successor.season_number = a.season_number AND
			 successor.episode_number = a.episode_number + 1 + (
				SELECT count(*) FROM episodes spanned
				WHERE spanned.content_id = ANY(a.covered)
				  AND spanned.series_id = a.series_id
				  AND spanned.season_number = a.season_number
				  AND spanned.episode_number > a.episode_number
				  AND spanned.episode_number < successor.episode_number
			 ))
			OR (successor.season_number = a.season_number + 1 AND successor.episode_number = 1))
		AND EXISTS (SELECT 1 FROM media_files mf WHERE `+strings.Join(conditions, " AND ")+`)`, args...)
	if err != nil {
		return nil, fmt.Errorf("finding successors of completed videos: %w", err)
	}
	defer rows.Close()
	result := make(map[string]string, len(anchors))
	for rows.Next() {
		var from, to string
		if err := rows.Scan(&from, &to); err != nil {
			return nil, err
		}
		result[from] = to
	}
	return result, rows.Err()
}
