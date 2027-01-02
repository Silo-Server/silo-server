package sections

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

func contentIDs(items []*models.MediaItem) []string {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.ContentID)
	}
	return ids
}

func TestContinueWatchingPrefersLaterSeasonOverDateNumberedEpisode(t *testing.T) {
	episode := func(season, number int) SectionItemMeta {
		return SectionItemMeta{ItemSource: "in_progress", SeasonNumber: &season, EpisodeNumber: &number}
	}
	if !continueWatchingCandidatePreferred(episode(2, 1), episode(1, 20160313)) {
		t.Error("S02E01 lost to S01E20160313 at the same timestamp")
	}
}
