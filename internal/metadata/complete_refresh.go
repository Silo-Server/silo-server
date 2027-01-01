package metadata

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/catalog/reattribute"
	"github.com/Silo-Server/silo-server/internal/naming"
)

// completeRefreshMoves is the part of the default-order listing pass that only
// the refresh ending a Complete Refresh runs. Its scan unlinks every file and
// links it again, so after the library switches providers a file named by date
// can land on the new provider's episode while its watch state stays on the
// old provider's, which the pass then unlists: the show no longer has it.
type completeRefreshMoves struct {
	folderID   int
	roots      []string
	structures *providerStructures
}

// moveState moves the user state of each unlisted episode without a file to the
// listed episode of the same air date that has it now, and returns how many
// episodes it moved.
//
// Nothing records which file an episode had, so a retry or a later Complete
// Refresh finds state an earlier one left behind just as well. Instead the pair
// needs evidence beyond the date, one of:
//   - this refresh moved the file (relinked);
//   - both have the same title, and a provider ID shows that they come from two
//     providers and not from one that lists two uploads;
//   - a file played on the old episode is now on the new one, the only episode
//     of that date with a file.
//
// State on the wrong episode is worse than state out of sight. So an episode
// keeps its state when it matches several, when two of one provider match the
// same one, when a file played on it is now on another, and when its file is
// only missing, since that file comes back to it.
func (m *completeRefreshMoves) moveState(ctx context.Context, tx pgx.Tx, seriesID string, relinked map[string]string) (int, error) {
	if m == nil {
		return 0, nil
	}
	rows, err := tx.Query(ctx, `
		WITH old AS (
			SELECT content_id, title, air_date, tvdb_id, tmdb_id, imdb_id FROM episodes e
			WHERE series_id = $1 AND unlisted AND air_date IS NOT NULL
			  AND NOT EXISTS (SELECT 1 FROM media_files f WHERE f.episode_id = e.content_id)
			  AND NOT EXISTS (`+catalog.SpanningFilesSQL("e.content_id")+`)
		), new AS (
			SELECT content_id, title, air_date, tvdb_id, tmdb_id, imdb_id,
			       EXISTS (SELECT 1 FROM episode_libraries el WHERE el.episode_id = e.content_id) AS has_file
			FROM episodes e WHERE series_id = $1 AND NOT unlisted AND air_date IS NOT NULL
		), played AS (
			SELECT old.content_id, p.last_file_id AS file_id FROM old
			JOIN user_watch_progress p ON p.media_item_id = old.content_id
			UNION
			SELECT old.content_id, h.media_file_id FROM old
			JOIN admin_playback_history h ON h.media_item_id = old.content_id
		), plays AS (
			-- A multi-episode file is linked to its first episode only, so its
			-- link says nothing about the others.
			SELECT played.content_id, f.episode_id FROM played JOIN media_files f ON f.id = played.file_id
			WHERE (f.multi_episode_end > f.multi_episode_start) IS NOT TRUE
		)
		SELECT old.content_id, old.title, old.tvdb_id <> '', old.tmdb_id <> '', new.content_id, new.title, new.has_file,
		       CONCAT(old.tvdb_id, old.tmdb_id, new.tvdb_id, new.tmdb_id) <> '',
		       EXISTS (SELECT 1 FROM plays WHERE plays.content_id = old.content_id AND plays.episode_id = new.content_id)
		         AND (SELECT count(*) = 1 FROM new AS day WHERE day.air_date = old.air_date AND day.has_file)
		FROM old JOIN new USING (air_date)
		WHERE NOT (old.tvdb_id <> '' AND new.tvdb_id <> '')
		  AND NOT (old.tmdb_id <> '' AND new.tmdb_id <> '')
		  AND NOT (old.imdb_id <> '' AND new.imdb_id <> '')
		  AND NOT EXISTS (SELECT 1 FROM plays WHERE plays.content_id = old.content_id AND plays.episode_id <> new.content_id)
		ORDER BY old.content_id, new.content_id`, seriesID)
	if err != nil {
		return 0, fmt.Errorf("finding episodes of %s without a file: %w", seriesID, err)
	}
	type match struct {
		from, fromTitle, to, toTitle string
		tvdb, tmdb, hasFile          bool
		twoProviders, played         bool
	}
	matches, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (match, error) {
		var old match
		err := row.Scan(&old.from, &old.fromTitle, &old.tvdb, &old.tmdb, &old.to, &old.toTitle, &old.hasFile, &old.twoProviders, &old.played)
		return old, err
	})
	if err != nil {
		return 0, fmt.Errorf("finding episodes of %s without a file: %w", seriesID, err)
	}
	targets := make(map[string]int)
	sources := make(map[string][]match)
	for _, old := range matches {
		if relinked[old.from] == old.to || old.played || (old.twoProviders && sameEpisodeTitle(old.fromTitle, old.toTitle)) {
			targets[old.from]++
			sources[old.to] = append(sources[old.to], old)
		}
	}
	// TVDB and TMDB can each have left an episode for the same upload. A
	// profile can have state on both, so they move one after the other.
	var rounds [2][]reattribute.IDPair
	moved := 0
	for _, to := range slices.Sorted(maps.Keys(sources)) {
		olds := sources[to]
		tvdbAndTMDB := len(olds) == 2 && olds[0].tvdb != olds[0].tmdb &&
			olds[1].tvdb != olds[1].tmdb && olds[0].tvdb != olds[1].tvdb
		if (len(olds) > 1 && !tvdbAndTMDB) || !olds[0].hasFile || slices.ContainsFunc(olds, func(old match) bool { return targets[old.from] > 1 }) {
			continue
		}
		for i, old := range olds {
			rounds[i] = append(rounds[i], reattribute.IDPair{From: old.from, To: to})
			moved++
		}
	}
	for _, pairs := range rounds {
		if _, err := reattribute.MovePairs(ctx, tx, pairs); err != nil {
			return 0, fmt.Errorf("moving the watch state of %s: %w", seriesID, err)
		}
	}
	return moved, nil
}

// sameEpisodeTitle compares titles as the by-date file link does. A title such
// as "Episode 5" or "TBA" matches nothing.
func sameEpisodeTitle(a, b string) bool {
	return airDateTitleIsEvidence(a) && normalizeTitleForScoring(a) == normalizeTitleForScoring(b)
}

// uploadID is the video ID channel downloaders put at the end of a name. Other
// brackets and release details can be part of the title.
var uploadID = regexp.MustCompile(` +\[[a-zA-Z0-9_-]{11}\]$`)

// relinkFiles moves by-date files the scan linked back to an episode of a
// switched-off TVDB or TMDB, which a show matched by that provider's ID still
// prefers, and returns the episodes it moved a file between. Moving a file
// needs more than moving state: an admin switched the provider off in the only
// library with the show (an outage or an uninstalled plugin is not a switch),
// one remote provider other than those two is left, and the file and that
// provider's upload are each the only one of their date and have the same
// title. Otherwise the file and its watch state stay together where they are.
func (m *completeRefreshMoves) relinkFiles(ctx context.Context, tx pgx.Tx, seriesID string, listing defaultOrderListing) (map[string]string, error) {
	if m == nil || listing.shownSeasons == nil || isEpisodeOrderProvider(listing.provider) {
		return nil, nil
	}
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
			SELECT id, file_path, episode_id, missing_since, media_folder_id, multi_episode_start, multi_episode_end
			FROM media_files WHERE extra_id IS NULL AND content_id = $1
			ORDER BY id FOR UPDATE
		), held AS (
			SELECT e.air_date FROM files f JOIN episodes e ON e.content_id = f.episode_id
			GROUP BY e.air_date HAVING count(*) = 1
		)
		SELECT f.id, f.file_path, src.content_id, src.season_number, src.episode_number,
		       dst.content_id, dst.season_number, dst.episode_number, dst.air_date::text, dst.title
		FROM files f
		JOIN episodes src ON src.content_id = f.episode_id AND src.series_id = $1
		JOIN held ON held.air_date = src.air_date
		JOIN episodes dst ON dst.series_id = $1 AND dst.air_date = src.air_date AND dst.content_id <> src.content_id
		WHERE f.missing_since IS NULL
		  AND (f.multi_episode_end > f.multi_episode_start) IS NOT TRUE
		  AND (src.tvdb_id <> '' OR src.tmdb_id <> '')
		  AND (src.tvdb_id = '' OR 'tvdb' IN (SELECT capability_id FROM disabled))
		  AND (src.tmdb_id = '' OR 'tmdb' IN (SELECT capability_id FROM disabled))
		  AND dst.tvdb_id = '' AND dst.tmdb_id = '' AND dst.imdb_id = ''
		  AND (SELECT count(*) = 1 AND bool_and(capability_id = $3 AND installed)
		       FROM chain WHERE enabled AND kind <> 'builtin')
		  AND (SELECT bool_and(media_folder_id = $2) FROM media_item_libraries WHERE content_id = $1)
		  AND (SELECT bool_and(media_folder_id = $2) FROM files)
		  AND NOT EXISTS (`+catalog.SpanningFilesSQL("src.content_id")+`)
		  AND NOT EXISTS (`+catalog.SpanningFilesSQL("dst.content_id")+`)
		FOR UPDATE OF src, dst`, seriesID, m.folderID, listing.provider)
	if err != nil {
		return nil, fmt.Errorf("finding files on switched-off episodes of %s: %w", seriesID, err)
	}
	defer rows.Close()

	listed := make(map[episodeSlot]bool, len(listing.listed))
	for _, ep := range listing.listed {
		listed[episodeSlot{ep.SeasonNumber, ep.EpisodeNumber}] = true
	}
	// The provider's own uploads: an NFO answers at the numbers the file is
	// linked at now.
	uploads := make(map[string][]EpisodeResult)
	if i, ok := m.structures.index[listing.provider]; ok {
		for _, ep := range m.structures.list[i].episodes {
			uploads[ep.AirDate] = append(uploads[ep.AirDate], ep)
		}
	}
	relinked := make(map[string]string)
	var relinks []fileRelink
	for rows.Next() {
		var link fileRelink
		var old episodeSlot
		var path, date, title string
		if err := rows.Scan(&link.FileID, &path, &link.From, &old.season, &old.episode,
			&link.To, &link.Season, &link.Episode, &date, &title); err != nil {
			return nil, fmt.Errorf("finding files on switched-off episodes of %s: %w", seriesID, err)
		}
		day := uploads[date]
		if listed[old] || len(day) != 1 || day[0].SeasonNumber != link.Season || day[0].EpisodeNumber != link.Episode {
			continue
		}
		hint := naming.ParseFilename(path, "series", m.roots...)
		if hint == nil || hint.EpisodeNum != 0 || hint.AirDate != date {
			continue
		}
		fileTitle := uploadID.ReplaceAllString(naming.AirDateTitleSuffix(path), "")
		if !sameEpisodeTitle(day[0].Title, fileTitle) || !sameEpisodeTitle(day[0].Title, title) {
			continue
		}
		relinks = append(relinks, link)
		relinked[link.From] = link.To
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("finding files on switched-off episodes of %s: %w", seriesID, err)
	}
	if len(relinks) == 0 {
		return nil, nil
	}
	// The relink locks the series row, which every episode writer locks after
	// its episodes.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM episodes WHERE series_id = $1 ORDER BY content_id FOR NO KEY UPDATE`, seriesID); err != nil {
		return nil, fmt.Errorf("locking the episodes of %s: %w", seriesID, err)
	}
	return relinked, applyFileRelinks(ctx, tx, seriesID, relinks)
}
