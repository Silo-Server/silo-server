package catalog

import (
	"testing"
	"time"
)

// The shared picker needs an exact episode in addition to series cards.
// A series visible in both libraries must never expose a restricted episode.
func TestSharedHistoryEpisodeCardsRespectMembershipPostgres(t *testing.T) {
	f := newNextUpSpecialsFixture(t)
	series := f.prefix + "-series"
	f.seedSeries(t, series, []nextUpTestEpisode{{1, 1, false}, {1, 2, false}}, nil, time.Time{})
	first, second := series+"-s01e01", series+"-s01e02"
	f.exec(t, `INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES ($1,$2)`, series, f.folder)
	f.exec(t, `INSERT INTO episode_libraries(episode_id,media_folder_id) VALUES ($1,$2)`, first, f.folder)
	s := NewDetailService(NewItemRepository(f.pool), NewEpisodeRepository(f.pool), nil, nil, nil)
	cards, err := s.GetItemCardsByIDs(t.Context(), []string{first, second}, AccessFilter{AllowedLibraryIDs: []int{f.folder}})
	if err != nil {
		t.Fatal(err)
	}
	got := cards[first]
	if len(cards) != 1 || got == nil || got.Type != "episode" || got.SeriesID != series || got.EpisodeNumber == nil || *got.EpisodeNumber != 1 {
		t.Fatalf("expected only the accessible episode with its parent metadata, got %+v", cards)
	}
}
