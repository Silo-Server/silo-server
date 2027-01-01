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

// refreshedEpisode is an unlisted episode no file serves, or a listed one of the
// same series. hasFile is set only on the latter.
type refreshedEpisode struct {
	id, title, date   string
	tvdb, tmdb, imdb  string
	unlisted, hasFile bool
}

// moveState moves the user state of each unlisted episode without a file to the
// listed episode of the same air date that has it now, and returns how many
// episodes it moved.
//
// Nothing records which file an episode had, so a retry or a later Complete
// Refresh finds state an earlier one left behind just as well. Instead the pair
// needs evidence beyond the date, one of:
//   - this refresh moved the file (relinked);
//   - both have the same title, and the old one has a TVDB or TMDB ID and the
//     new one neither, so two providers named it and not one that lists two
//     uploads. Two IDs of different providers don't show that: a renumbered
//     upload's new row can take just one of the old row's two;
//   - a file played or downloaded as the old episode is now on the new one, the
//     only episode of that date with a file.
//
// State on the wrong episode is worse than state out of sight. So an episode
// keeps its state when it matches several, when two of one provider match the
// same one, when a file played or downloaded as it is anywhere else now, and
// when its file is only missing, since that file comes back to it.
func (m *completeRefreshMoves) moveState(ctx context.Context, tx pgx.Tx, seriesID string, relinked map[string]string) (int, error) {
	if m == nil {
		return 0, nil
	}
	rows, err := tx.Query(ctx, `
		SELECT content_id, title, air_date::text, tvdb_id, tmdb_id, imdb_id, unlisted, false
		FROM episodes e
		WHERE series_id = $1 AND unlisted AND air_date IS NOT NULL
		  AND NOT EXISTS (SELECT 1 FROM media_files f WHERE f.episode_id = e.content_id)
		  -- Few shows have a multi-episode file, and looking for one per episode
		  -- is slow.
		  AND (NOT EXISTS (SELECT 1 FROM media_files f WHERE f.content_id = $1 AND f.multi_episode_end > f.multi_episode_start)
		       OR NOT EXISTS (`+catalog.SpanningFilesSQL("e.content_id")+`))
		UNION ALL
		SELECT content_id, title, air_date::text, tvdb_id, tmdb_id, imdb_id, unlisted,
		       EXISTS (SELECT 1 FROM episode_libraries el WHERE el.episode_id = e.content_id)
		FROM episodes e
		WHERE series_id = $1 AND NOT unlisted AND air_date IS NOT NULL
		ORDER BY content_id`, seriesID)
	if err != nil {
		return 0, fmt.Errorf("finding episodes of %s without a file: %w", seriesID, err)
	}
	episodes, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (refreshedEpisode, error) {
		var e refreshedEpisode
		err := row.Scan(&e.id, &e.title, &e.date, &e.tvdb, &e.tmdb, &e.imdb, &e.unlisted, &e.hasFile)
		return e, err
	})
	if err != nil {
		return 0, fmt.Errorf("finding episodes of %s without a file: %w", seriesID, err)
	}
	listed := make(map[string][]refreshedEpisode)
	withFile := make(map[string]int)
	var oldIDs []string
	for _, e := range episodes {
		if e.unlisted {
			oldIDs = append(oldIDs, e.id)
			continue
		}
		listed[e.date] = append(listed[e.date], e)
		if e.hasFile {
			withFile[e.date]++
		}
	}
	if len(oldIDs) == 0 {
		return 0, nil
	}
	usedOn, err := usedFileEpisodes(ctx, tx, oldIDs)
	if err != nil {
		return 0, fmt.Errorf("reading what was played of %s: %w", seriesID, err)
	}
	targets := make(map[string]int)
	sources := make(map[string][]refreshedEpisode)
	hasFile := make(map[string]bool)
	for _, old := range episodes {
		if !old.unlisted {
			continue
		}
		onlyFile := withFile[old.date] == 1
		for _, e := range listed[old.date] {
			if (old.tvdb != "" && e.tvdb != "") || (old.tmdb != "" && e.tmdb != "") || (old.imdb != "" && e.imdb != "") ||
				slices.ContainsFunc(usedOn[old.id], func(id string) bool { return id != e.id }) {
				continue
			}
			sameTitle := (old.tvdb != "" || old.tmdb != "") && e.tvdb == "" && e.tmdb == "" &&
				sameEpisodeTitle(old.title, e.title)
			if relinked[old.id] == e.id || sameTitle || (len(usedOn[old.id]) > 0 && onlyFile) {
				targets[old.id]++
				sources[e.id] = append(sources[e.id], old)
				hasFile[e.id] = e.hasFile
			}
		}
	}
	// TVDB and TMDB can each have left an episode for the same upload. A
	// profile can have state on both, so they move one after the other.
	var rounds [2][]reattribute.IDPair
	moved := 0
	for _, to := range slices.Sorted(maps.Keys(sources)) {
		olds := sources[to]
		if len(olds) > 2 || (len(olds) == 2 && !tvdbAndTMDB(olds[0], olds[1])) ||
			slices.ContainsFunc(olds, func(old refreshedEpisode) bool { return targets[old.id] > 1 }) {
			// Only the one whose file this refresh moved is certain.
			olds = slices.DeleteFunc(olds, func(old refreshedEpisode) bool { return relinked[old.id] != to })
		}
		if !hasFile[to] {
			continue
		}
		for i, old := range olds {
			rounds[i] = append(rounds[i], reattribute.IDPair{From: old.id, To: to})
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

// tvdbAndTMDB reports whether one episode has only a TVDB ID and the other
// only a TMDB ID.
func tvdbAndTMDB(a, b refreshedEpisode) bool {
	onlyTVDB := func(e refreshedEpisode) bool { return e.tvdb != "" && e.tmdb == "" }
	onlyTMDB := func(e refreshedEpisode) bool { return e.tmdb != "" && e.tvdb == "" }
	return (onlyTVDB(a) && onlyTMDB(b)) || (onlyTMDB(a) && onlyTVDB(b))
}

// usedFileEpisodes returns, for each of the episodes, where the files played or
// downloaded as it are linked now, "" for one without an episode. It leaves out
// multi-episode files: they are linked to their first episode only, which says
// nothing about the others.
func usedFileEpisodes(ctx context.Context, tx pgx.Tx, episodeIDs []string) (map[string][]string, error) {
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT used.episode_id, COALESCE(f.episode_id, '')
		FROM (
			SELECT media_item_id, last_file_id FROM user_watch_progress WHERE media_item_id = ANY($1::text[])
			UNION SELECT media_item_id, media_file_id FROM admin_playback_history WHERE media_item_id = ANY($1::text[])
			UNION SELECT episode_id, media_file_id FROM downloads WHERE episode_id = ANY($1::text[])
			UNION SELECT media_item_id, media_file_id FROM user_downloads WHERE media_item_id = ANY($1::text[])
		) AS used(episode_id, file_id)
		JOIN media_files f ON f.id = used.file_id
		WHERE (f.multi_episode_end > f.multi_episode_start) IS NOT TRUE
		ORDER BY 1, 2`, episodeIDs)
	if err != nil {
		return nil, err
	}
	links, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) ([2]string, error) {
		var link [2]string
		err := row.Scan(&link[0], &link[1])
		return link, err
	})
	if err != nil {
		return nil, err
	}
	usedOn := make(map[string][]string)
	for _, link := range links {
		usedOn[link[0]] = append(usedOn[link[0]], link[1])
	}
	return usedOn, nil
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
// title. The old episode must have that title too, or the file must have been
// played or downloaded as it, since its state goes along. Otherwise the file
// and its watch state stay together where they are.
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
		SELECT f.id, f.file_path, src.content_id, src.title, src.season_number, src.episode_number,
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
	sameTitle := make(map[string]bool)
	var relinks []fileRelink
	for rows.Next() {
		var link fileRelink
		var old episodeSlot
		var path, oldTitle, date, title string
		if err := rows.Scan(&link.FileID, &path, &link.From, &oldTitle, &old.season, &old.episode,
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
		sameTitle[link.From] = sameEpisodeTitle(title, oldTitle)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("finding files on switched-off episodes of %s: %w", seriesID, err)
	}
	if len(relinks) == 0 {
		return nil, nil
	}
	// The state must be this file's, not one's that is elsewhere now.
	usedOn, err := usedFileEpisodes(ctx, tx, slices.Collect(maps.Keys(relinked)))
	if err != nil {
		return nil, fmt.Errorf("reading what was played of %s: %w", seriesID, err)
	}
	relinks = slices.DeleteFunc(relinks, func(link fileRelink) bool {
		used := usedOn[link.From]
		stays := (len(used) == 0 && !sameTitle[link.From]) ||
			slices.ContainsFunc(used, func(id string) bool { return id != link.From })
		if stays {
			delete(relinked, link.From)
		}
		return stays
	})
	// The relink locks the series row, which every episode writer locks after
	// its episodes.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM episodes WHERE series_id = $1 ORDER BY content_id FOR NO KEY UPDATE`, seriesID); err != nil {
		return nil, fmt.Errorf("locking the episodes of %s: %w", seriesID, err)
	}
	return relinked, applyFileRelinks(ctx, tx, seriesID, relinks)
}
