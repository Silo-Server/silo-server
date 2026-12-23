package filesplit

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/idgen"
)

// Local series have no predictable episode IDs. Reserve scanner fallback
// rows in the split transaction so the later metadata upsert keeps the IDs
// that received the user's progress and history.
func reserveLocalEpisodes(ctx context.Context, tx pgx.Tx, seriesID string, seasons, episodes []int32) error {
	seasonIDs := make(map[int32]string)
	seasonKeys := make([]string, len(seasons))
	episodeKeys := make([]string, len(episodes))
	for i, season := range seasons {
		if seasonIDs[season] == "" {
			id, err := idgen.NextID()
			if err != nil {
				return err
			}
			seasonIDs[season] = id
		}
		seasonKeys[i] = seasonIDs[season]
		id, err := idgen.NextID()
		if err != nil {
			return err
		}
		episodeKeys[i] = id
	}

	// Never create a placeholder at the displayed number when a different
	// episode already has this file number in the target's chosen order.
	const missing = `
		FROM unnest($2::int[], $3::int[], $4::text[]) AS v(season_number, episode_number, id)
		WHERE v.episode_number > 0 AND v.season_number >= 0 AND NOT EXISTS (
			SELECT 1 FROM episodes e WHERE e.series_id=$1 AND `
	missingSlots := missing + catalog.EpisodeNamedByFileSQL("e", "v", "$1") + ")"
	if _, err := tx.Exec(ctx, `
		INSERT INTO seasons (content_id, series_id, season_number, title, metadata_source)
		SELECT DISTINCT v.id, $1::text, v.season_number,
			CASE WHEN v.season_number=0 THEN 'Specials' ELSE 'Season ' || v.season_number END,
			'scanner_fallback'`+missingSlots+`
		ON CONFLICT (series_id, season_number) DO NOTHING`, seriesID, seasons, episodes, seasonKeys); err != nil {
		return fmt.Errorf("filesplit: reserving local seasons: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title, metadata_source)
		SELECT v.id, $1, (SELECT content_id FROM seasons WHERE series_id=$1 AND season_number=v.season_number),
		       v.season_number, v.episode_number, 'Episode ' || v.episode_number, 'scanner_fallback'`+missingSlots+`
		ON CONFLICT (series_id, season_number, episode_number) DO NOTHING`, seriesID, seasons, episodes, episodeKeys); err != nil {
		return fmt.Errorf("filesplit: reserving local episodes: %w", err)
	}
	return nil
}
