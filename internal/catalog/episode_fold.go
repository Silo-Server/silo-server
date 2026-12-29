package catalog

import (
	"context"
	"fmt"

	"github.com/Silo-Server/silo-server/internal/models"
)

// SeasonSpanRows returns the later episodes of multi-episode files that
// keep a row of their own. Only episodes involved in a span need their
// versions loaded. Ordinary seasons return no rows from the query.
// As in the season list, a version in a switched-off library still counts.
// Callers check that a version can play.
func SeasonSpanRows(ctx context.Context, db rowQuerier, seriesID string, season int, filter AccessFilter) ([]string, error) {
	rows, err := db.Query(ctx, `
		WITH spans AS MATERIALIZED (
			SELECT covered.content_id, covered.episode_number, mf.id, mf.episode_id, mf.media_folder_id,
			       mf.shared_library_ids, mf.resolution, mf.multi_episode_start, mf.multi_episode_end
			FROM episodes covered`+spannedEpisodeJoinSQL+`
			WHERE covered.series_id = $1 AND covered.season_number = $2
		), served AS (
			SELECT * FROM spans
			UNION ALL
			SELECT e.content_id, e.episode_number, mf.id, mf.episode_id, mf.media_folder_id,
			       mf.shared_library_ids, mf.resolution, mf.multi_episode_start, mf.multi_episode_end
			FROM episodes e
			JOIN media_files mf ON mf.episode_id = e.content_id AND mf.missing_since IS NULL
			WHERE e.series_id = $1 AND e.season_number = $2
			  AND e.content_id IN (SELECT episode_id FROM spans UNION ALL SELECT content_id FROM spans)
		)
		SELECT content_id, episode_number, id, episode_id, media_folder_id, shared_library_ids,
		       COALESCE(resolution, ''), COALESCE(multi_episode_start, 0), COALESCE(multi_episode_end, 0)
		FROM served
		ORDER BY episode_number, content_id`, seriesID, season)
	if err != nil {
		return nil, fmt.Errorf("reading multi-episode season rows: %w", err)
	}
	defer rows.Close()
	var episodes []*models.Episode
	served := make(map[string][]*models.MediaFile)
	for rows.Next() {
		ep := &models.Episode{SeasonNumber: season}
		file := &models.MediaFile{}
		if err := rows.Scan(&ep.ContentID, &ep.EpisodeNumber, &file.ID, &file.EpisodeID, &file.MediaFolderID,
			&file.SharedLibraryIDs, &file.Resolution, &file.MultiEpisodeStart, &file.MultiEpisodeEnd); err != nil {
			return nil, err
		}
		if !FileAllowedByAccess(file, filter) {
			continue
		}
		if served[ep.ContentID] == nil {
			episodes = append(episodes, ep)
		}
		served[ep.ContentID] = append(served[ep.ContentID], file)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	_, folded := FoldSpannedEpisodes(episodes, served, filter)
	var ids []string
	for _, ep := range episodes {
		if folded[ep.ContentID] {
			continue
		}
		for _, file := range served[ep.ContentID] {
			if file.EpisodeID != ep.ContentID {
				ids = append(ids, ep.ContentID)
				break
			}
		}
	}
	return ids, nil
}

// FoldSpannedEpisodes finds the episodes a season list shows inside the row of
// a multi-episode file (S01E02-E03) rather than as rows of their own. It maps
// each such file's first episode to the later episodes folded into it, in
// list order, and reports every folded episode ID.
//
// An episode folds into an earlier one only when the two always play the same
// video: every present file serving it is a multi-episode file linked to that
// earlier episode, and every file of the earlier episode spans it. An episode
// with a file of its own, or whose first episode also has a version that does
// not reach it, keeps its row. served holds every present file per episode,
// before access filtering. Only the files filter lets the viewer play count
// (FileAllowedByAccess), since those are the versions the row plays for them;
// the presentation library scope does not apply, because playback reaches
// every allowed version. Folding stops at the first episode in the range that
// keeps its row, so a row's range and its folded episodes always agree.
// episodes is in episode order.
func FoldSpannedEpisodes(episodes []*models.Episode, served map[string][]*models.MediaFile, filter AccessFilter) (map[string][]*models.Episode, map[string]bool) {
	playable := func(episodeID string) []*models.MediaFile {
		files := served[episodeID]
		allowed := files[:0:0]
		for _, f := range files {
			if FileAllowedByAccess(f, filter) {
				allowed = append(allowed, f)
			}
		}
		return allowed
	}
	byID := make(map[string]*models.Episode, len(episodes))
	for _, ep := range episodes {
		if ep != nil {
			byID[ep.ContentID] = ep
		}
	}
	var parts map[string][]*models.Episode
	folded := map[string]bool{}
	reached := map[string]int{} // the last episode number each row plays so far
	for _, ep := range episodes {
		if ep == nil {
			continue
		}
		epFiles := playable(ep.ContentID)
		first := byID[spanningFirstEpisode(ep.ContentID, epFiles)]
		if first == nil || folded[first.ContentID] || first.SeasonNumber != ep.SeasonNumber ||
			!sameMultiEpisodeFiles(first.ContentID, playable(first.ContentID), epFiles) {
			continue
		}
		last, ok := reached[first.ContentID]
		if !ok {
			last = first.EpisodeNumber
		}
		if ep.EpisodeNumber != last+1 {
			continue
		}
		reached[first.ContentID] = ep.EpisodeNumber
		if parts == nil {
			parts = map[string][]*models.Episode{}
		}
		parts[first.ContentID] = append(parts[first.ContentID], ep)
		folded[ep.ContentID] = true
	}
	return parts, folded
}

// spanningFirstEpisode returns the episode every one of files is linked to
// when every file is a multi-episode file linked to an episode other than
// episodeID, or "".
func spanningFirstEpisode(episodeID string, files []*models.MediaFile) string {
	first := ""
	for _, f := range files {
		if f == nil || f.EpisodeID == "" || f.EpisodeID == episodeID ||
			f.MultiEpisodeEnd <= f.MultiEpisodeStart ||
			(first != "" && f.EpisodeID != first) {
			return ""
		}
		first = f.EpisodeID
	}
	return first
}

// sameMultiEpisodeFiles reports whether firstFiles is non-empty and every file
// in it is a multi-episode file linked to firstID that also serves ep. Because
// ServedEpisodeFilesSQL already resolves each file's span in file-number order
// (including alternate episode orders and parked episodes), matching by file
// identity keeps folding aligned with playback even when a series is renumbered.
func sameMultiEpisodeFiles(firstID string, firstFiles, epFiles []*models.MediaFile) bool {
	if len(firstFiles) == 0 || len(epFiles) == 0 {
		return false
	}
	for _, f := range firstFiles {
		if f == nil || f.EpisodeID != firstID || f.MultiEpisodeEnd <= f.MultiEpisodeStart ||
			!containsMediaFile(epFiles, f) {
			return false
		}
	}
	return true
}

func containsMediaFile(files []*models.MediaFile, target *models.MediaFile) bool {
	for _, f := range files {
		if f == nil {
			continue
		}
		if target.ID > 0 {
			if f.ID == target.ID {
				return true
			}
		} else if f == target {
			return true
		}
	}
	return false
}
