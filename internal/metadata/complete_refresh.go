package metadata

import (
	"context"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/catalog/reattribute"
	"github.com/Silo-Server/silo-server/internal/naming"
)

// datedEpisodeRebuild belongs to one Complete Refresh of the same series.
// The scan may already have linked the file to the plugin episode, or reused
// the old, still listed TVDB/TMDB episode before the plugin was asked.
type datedEpisodeRebuild struct {
	jobID    string
	folderID int
	seriesID string
	roots    []string
	episodes []EpisodeResult
}

// A bracketed title or a release suffix can be part of the actual title.
// Strip only the trailing video ID used by channel downloaders.
var uploadID = regexp.MustCompile(` +\[[a-zA-Z0-9_-]{11}\]$`)

// relink runs under the episode order lock before the listing is marked.
// Only an explicit switch in a single library can retire a provider's link.
// Neither a lookup failure nor an unavailable installation is a switch.
func (r *datedEpisodeRebuild) relink(ctx context.Context, tx pgx.Tx, listing defaultOrderListing) (bool, error) {
	rows, err := tx.Query(ctx, `
		WITH chain AS (
			SELECT c.capability_id, c.enabled, p.enabled AS installed, p.kind
			FROM library_provider_chains c JOIN plugin_installations p ON p.id = c.plugin_installation_id
			WHERE c.media_folder_id = $2 AND c.content_level = 'episode'
			  AND c.capability_type = 'metadata_provider.v1'
			FOR SHARE OF c, p
		), disabled AS (
			SELECT capability_id FROM chain GROUP BY capability_id HAVING bool_and(installed AND NOT enabled)
		), files AS (
			SELECT id, file_path, episode_id, missing_since, media_folder_id, multi_episode_start, multi_episode_end,
			       CASE WHEN refresh_unlink_job_id = $3 THEN refresh_unlink_episode_id END AS original
			FROM media_files WHERE extra_id IS NULL AND (content_id = $1 OR
				(media_folder_id = $2 AND content_id IS NULL AND refresh_unlink_job_id = $3))
			ORDER BY id FOR UPDATE
		), held AS (
			SELECT e.air_date FROM files f
			CROSS JOIN unnest(ARRAY[f.original, f.episode_id]) AS link(episode)
			JOIN episodes e ON e.content_id = link.episode
			GROUP BY e.air_date HAVING count(DISTINCT f.id) = 1
		)
		SELECT f.id, f.file_path, f.episode_id, src.content_id, src.season_number, src.episode_number,
		       dst.content_id, dst.season_number, dst.episode_number, dst.air_date::text, dst.title
		FROM files f
		JOIN episodes src ON src.content_id = f.original AND src.series_id = $1
		JOIN episodes dst ON dst.series_id = $1 AND dst.air_date = src.air_date
		JOIN held ON held.air_date = src.air_date
		WHERE f.media_folder_id = $2 AND f.missing_since IS NULL
		  AND f.episode_id IN (src.content_id, dst.content_id)
		  AND (f.multi_episode_end > f.multi_episode_start) IS NOT TRUE
		  AND (src.tvdb_id <> '' OR src.tmdb_id <> '')
		  AND (src.tvdb_id = '' OR 'tvdb' IN (SELECT capability_id FROM disabled))
		  AND (src.tmdb_id = '' OR 'tmdb' IN (SELECT capability_id FROM disabled))
		  AND dst.title <> '' AND dst.tvdb_id = '' AND dst.tmdb_id = '' AND dst.imdb_id = ''
		  AND (SELECT count(*) = 1 AND bool_and(capability_id = $4 AND installed)
		       FROM chain WHERE enabled AND kind <> 'builtin')
		  AND (SELECT bool_and(media_folder_id = $2) FROM media_item_libraries WHERE content_id = $1)
		  AND (SELECT bool_and(media_folder_id = $2) FROM files)
		  AND NOT EXISTS (`+catalog.SpanningFilesSQL("src.content_id")+`)
		  AND NOT EXISTS (`+catalog.SpanningFilesSQL("dst.content_id")+`)
		FOR UPDATE OF src, dst`, r.seriesID, r.folderID, r.jobID, listing.provider)
	if err != nil {
		return false, err
	}
	defer rows.Close()

	listed := make(map[episodeSlot]bool, len(listing.listed))
	for _, ep := range listing.listed {
		listed[episodeSlot{ep.SeasonNumber, ep.EpisodeNumber}] = true
	}
	// One upload per date and one file per episode, both before and after
	// the scan. Never split watch history or combine two files' histories.
	byDate := make(map[string]*EpisodeResult, len(r.episodes))
	for i := range r.episodes {
		ep := &r.episodes[i]
		if _, seen := byDate[ep.AirDate]; seen {
			byDate[ep.AirDate] = nil
		} else {
			byDate[ep.AirDate] = ep
		}
	}
	var pairs []reattribute.IDPair
	var relinks []fileRelink
	var resolved []int
	for rows.Next() {
		var link fileRelink
		var old episodeSlot
		var path, current, date, title string
		if err := rows.Scan(&link.FileID, &path, &current, &link.From, &old.season, &old.episode,
			&link.To, &link.Season, &link.Episode, &date, &title); err != nil {
			return false, err
		}
		target := byDate[date]
		if listed[old] || target == nil || target.SeasonNumber != link.Season || target.EpisodeNumber != link.Episode {
			continue
		}
		hint := naming.ParseFilename(path, "series", r.roots...)
		if hint == nil || hint.EpisodeNum != 0 || hint.AirDate != date || !airDateTitleIsEvidence(target.Title) {
			continue
		}
		fileTitle := uploadID.ReplaceAllString(naming.AirDateTitleSuffix(path), "")
		if !strings.EqualFold(fileTitle, target.Title) || !strings.EqualFold(title, target.Title) {
			continue
		}
		pairs = append(pairs, reattribute.IDPair{From: link.From, To: link.To})
		resolved = append(resolved, link.FileID)
		if current != link.To {
			relinks = append(relinks, link)
		}
	}
	if err := rows.Err(); err != nil || len(pairs) == 0 {
		return false, err
	}
	if err := applyFileRelinks(ctx, tx, r.seriesID, relinks); err != nil {
		return false, err
	}
	if _, err := reattribute.MovePairs(ctx, tx, pairs); err != nil {
		return false, err
	}
	_, err = tx.Exec(ctx, `UPDATE media_files SET refresh_unlink_episode_id = NULL WHERE id = ANY($1)`, resolved)
	return true, err
}
