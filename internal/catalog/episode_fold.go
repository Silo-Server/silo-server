package catalog

import "github.com/Silo-Server/silo-server/internal/models"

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
