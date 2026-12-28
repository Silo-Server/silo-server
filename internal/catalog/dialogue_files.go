package catalog

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/Silo-Server/silo-server/internal/mediatrack"
	"github.com/Silo-Server/silo-server/internal/models"
)

// ErrDialogueTargetUnsupported means the item is one the viewer may see but
// dialogue does not cover: a season, an extra, or an item type other than
// movie and series.
var ErrDialogueTargetUnsupported = errors.New("dialogue does not cover this item")

// DialogueTitle is the files of one title that a viewer may play, with where
// each sits in the title.
type DialogueTitle struct {
	// ItemType is the target's type: movie, series or episode.
	ItemType string
	Files    []DialogueFile
}

// IsMovie reports whether the title is a movie.
func (t DialogueTitle) IsMovie() bool { return t.ItemType == playableTypeMovie }

// DialogueFile is one playable file. A movie's files have no episode.
type DialogueFile struct {
	File      *models.MediaFile
	EpisodeID string
	Season    int
	Episode   int
	// OriginalLanguage is the language the movie or series was made in, as a
	// tag its tracks can match, "" when the catalog names none.
	OriginalLanguage string
}

// batchEpisodeFiles is the optional batch read of *scanner.FileRepository.
type batchEpisodeFiles interface {
	ListByEpisodeIDs(ctx context.Context, episodeIDs []string) (map[string][]*models.MediaFile, error)
}

// DialogueFiles lists the files dialogue may read and build for contentID
// under filter: the one source of file IDs for dialogue.
//
// It resolves the target with resolveDetailTarget, so a missing or hidden
// item, a hidden presentation library and a synthetic season ID answer
// ErrItemNotFound. Only a movie, a series and an episode go on; any other
// target answers ErrDialogueTargetUnsupported before a file is read. It reads
// the files (a series' through its episodes), orders them by season, episode
// and file ID, drops a repeated file ID, then applies FilterMediaFilesByAccess
// once and drops files ffprobe rejected. It adds no other access rule.
func (s *DetailService) DialogueFiles(ctx context.Context, contentID string, filter AccessFilter) (DialogueTitle, error) {
	target, err := s.resolveDetailTarget(ctx, contentID, filter)
	if err != nil {
		return DialogueTitle{}, err
	}
	var (
		title    DialogueTitle
		all      []DialogueFile
		original string
	)
	switch {
	case target.item != nil && target.item.Type == playableTypeMovie:
		title, original = DialogueTitle{ItemType: playableTypeMovie}, target.item.OriginalLanguage
		files, err := s.fileFetcher.GetByContentID(ctx, contentID)
		if err != nil {
			return DialogueTitle{}, fmt.Errorf("fetching dialogue files: %w", err)
		}
		for _, f := range files {
			all = append(all, DialogueFile{File: f})
		}
	case target.item != nil && target.item.Type == playableTypeSeries:
		title, original = DialogueTitle{ItemType: playableTypeSeries}, target.item.OriginalLanguage
		if all, err = s.seriesDialogueFiles(ctx, contentID); err != nil {
			return DialogueTitle{}, err
		}
	case target.episode != nil:
		title = DialogueTitle{ItemType: detailTypeEpisode}
		if original, err = s.itemRepo.GetOriginalLanguage(ctx, target.episode.SeriesID); err != nil {
			return DialogueTitle{}, err
		}
		files, err := s.fileFetcher.GetByEpisodeID(ctx, contentID)
		if err != nil {
			return DialogueTitle{}, fmt.Errorf("fetching dialogue files: %w", err)
		}
		for _, f := range files {
			all = append(all, episodeDialogueFile(target.episode, f))
		}
	default:
		return DialogueTitle{}, ErrDialogueTargetUnsupported
	}

	slices.SortStableFunc(all, func(a, b DialogueFile) int {
		return cmp.Or(cmp.Compare(a.Season, b.Season), cmp.Compare(a.Episode, b.Episode), cmp.Compare(a.File.ID, b.File.ID))
	})
	original = mediatrack.ItemOriginalLanguage(original)
	seen := make(map[int]struct{}, len(all))
	files := make([]*models.MediaFile, 0, len(all))
	byID := make(map[int]DialogueFile, len(all))
	for _, f := range all {
		if _, dup := seen[f.File.ID]; dup {
			continue
		}
		seen[f.File.ID] = struct{}{}
		f.OriginalLanguage = original
		files = append(files, f.File)
		byID[f.File.ID] = f
	}
	for _, f := range FilterMediaFilesByAccess(files, filter) {
		if !f.ProbeRejected() {
			title.Files = append(title.Files, byID[f.ID])
		}
	}
	return title, nil
}

func episodeDialogueFile(e *models.Episode, f *models.MediaFile) DialogueFile {
	return DialogueFile{File: f, EpisodeID: e.ContentID, Season: e.SeasonNumber, Episode: e.EpisodeNumber}
}

// seriesDialogueFiles reads a series' episodes and their files, one batch
// when the file repository has one. Any failed read fails the whole list: a
// partial list would pass for the whole series.
func (s *DetailService) seriesDialogueFiles(ctx context.Context, seriesID string) ([]DialogueFile, error) {
	episodes, err := s.episodeRepo.ListBySeries(ctx, seriesID)
	if err != nil {
		return nil, fmt.Errorf("listing dialogue episodes: %w", err)
	}
	ids := make([]string, len(episodes))
	for i, e := range episodes {
		ids[i] = e.ContentID
	}
	var byEpisode map[string][]*models.MediaFile
	if batch, ok := s.fileFetcher.(batchEpisodeFiles); ok {
		if byEpisode, err = batch.ListByEpisodeIDs(ctx, ids); err != nil {
			return nil, fmt.Errorf("fetching dialogue files: %w", err)
		}
	} else {
		byEpisode = make(map[string][]*models.MediaFile, len(ids))
		for _, id := range ids {
			if byEpisode[id], err = s.fileFetcher.GetByEpisodeID(ctx, id); err != nil {
				return nil, fmt.Errorf("fetching dialogue files: %w", err)
			}
		}
	}
	var out []DialogueFile
	for _, e := range episodes {
		for _, f := range byEpisode[e.ContentID] {
			out = append(out, episodeDialogueFile(e, f))
		}
	}
	return out, nil
}
