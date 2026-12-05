package catalog

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

func TestFoldSpannedEpisodesStopsAtAnEpisodeWithItsOwnFile(t *testing.T) {
	ep := func(n int) *models.Episode {
		return &models.Episode{ContentID: "e" + string(rune('0'+n)), SeasonNumber: 1, EpisodeNumber: n}
	}
	e1, e2, e3, e4 := ep(1), ep(2), ep(3), ep(4)
	omnibus := &models.MediaFile{ID: 1, EpisodeID: "e1", MultiEpisodeStart: 1, MultiEpisodeEnd: 3}
	served := map[string][]*models.MediaFile{
		"e1": {omnibus},
		// E2 also has a copy of its own, so it keeps its row. E3 must keep
		// its row too: folding it would show "E1–E3, 2 episodes" above E2.
		"e2": {omnibus, {ID: 2, EpisodeID: "e2"}},
		"e3": {omnibus},
		"e4": {{ID: 4, EpisodeID: "e4"}},
	}
	parts, folded := FoldSpannedEpisodes([]*models.Episode{e1, e2, e3, e4}, served, AccessFilter{})
	if len(parts) != 0 || len(folded) != 0 {
		t.Fatalf("parts = %v, folded = %v; want nothing folded", parts, folded)
	}

	served["e2"] = []*models.MediaFile{omnibus}
	parts, folded = FoldSpannedEpisodes([]*models.Episode{e1, e2, e3, e4}, served, AccessFilter{})
	if got := parts["e1"]; len(got) != 2 || got[0] != e2 || got[1] != e3 || !folded["e2"] || !folded["e3"] {
		t.Fatalf("parts = %v, folded = %v; want E2 and E3 folded into E1", parts, folded)
	}
}

func TestFoldSpannedEpisodesFollowsServedFilesAcrossRenumberedOrder(t *testing.T) {
	// A series displayed in an alternate order shows file S01E01-E02 at S01E04-E05.
	// ServedEpisodeFilesSQL matches by file numbers and returns distinct MediaFile
	// structs with the same ID for both episodes; folding must follow that span.
	e4 := &models.Episode{ContentID: "e4", SeasonNumber: 1, EpisodeNumber: 4}
	e5 := &models.Episode{ContentID: "e5", SeasonNumber: 1, EpisodeNumber: 5}
	e6 := &models.Episode{ContentID: "e6", SeasonNumber: 1, EpisodeNumber: 6}
	served := map[string][]*models.MediaFile{
		"e4": {{ID: 10, EpisodeID: "e4", MultiEpisodeStart: 1, MultiEpisodeEnd: 2}},
		"e5": {{ID: 10, EpisodeID: "e4", MultiEpisodeStart: 1, MultiEpisodeEnd: 2}},
		"e6": {{ID: 11, EpisodeID: "e6"}},
	}
	parts, folded := FoldSpannedEpisodes([]*models.Episode{e4, e5, e6}, served, AccessFilter{})
	if got := parts["e4"]; len(got) != 1 || got[0] != e5 || !folded["e5"] || folded["e6"] {
		t.Fatalf("parts = %v, folded = %v; want E5 folded into E4", parts, folded)
	}

	// Two multi-episode versions with different spans (1-2 and 1-3): E5 folds
	// because both versions serve it; E6 stays because only one version reaches it.
	shortVer := &models.MediaFile{ID: 20, EpisodeID: "e4", MultiEpisodeStart: 1, MultiEpisodeEnd: 2}
	longVer := &models.MediaFile{ID: 21, EpisodeID: "e4", MultiEpisodeStart: 1, MultiEpisodeEnd: 3}
	served = map[string][]*models.MediaFile{
		"e4": {shortVer, longVer},
		"e5": {shortVer, longVer},
		"e6": {longVer},
	}
	parts, folded = FoldSpannedEpisodes([]*models.Episode{e4, e5, e6}, served, AccessFilter{})
	if got := parts["e4"]; len(got) != 1 || got[0] != e5 || !folded["e5"] || folded["e6"] {
		t.Fatalf("parts = %v, folded = %v; want only E5 folded when one version stops at E5", parts, folded)
	}
}
