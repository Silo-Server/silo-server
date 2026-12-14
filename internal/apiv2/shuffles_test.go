package apiv2

import (
	"context"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
)

type shuffleEpisodeCatalog struct {
	fakeCatalog
	detail catalogpkg.ItemDetail
}

func (f *shuffleEpisodeCatalog) ItemDetail(context.Context, handlers.ItemViewer, string) (*catalogpkg.ItemDetail, error) {
	return &f.detail, nil
}

func TestShuffleEpisodeResumePosition(t *testing.T) {
	items := &shuffleEpisodeCatalog{}
	reg := Registry{deps: Dependencies{CatalogItems: items}}
	started := &catalogpkg.SeasonUserData{PositionSeconds: 42.5, DurationSeconds: 900}
	for _, tc := range []struct {
		name, kind         string
		progress           *catalogpkg.SeasonUserData
		played, wantResume bool
	}{
		{"unstarted", themeOwnerEpisode, nil, false, false},
		{"in progress", themeOwnerEpisode, started, false, true},
		{"cleared", themeOwnerEpisode, &catalogpkg.SeasonUserData{DurationSeconds: 900}, false, false},
		{"unknown duration", themeOwnerEpisode, &catalogpkg.SeasonUserData{PositionSeconds: 42.5}, false, false},
		{"completed", themeOwnerEpisode, &catalogpkg.SeasonUserData{PositionSeconds: 42.5, DurationSeconds: 900, Played: true}, false, false},
		{"marked watched", themeOwnerEpisode, started, true, false},
		{"movie", "movie", started, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items.detail = catalogpkg.ItemDetail{Type: tc.kind, SeasonUserData: tc.progress, UserState: &catalogpkg.ItemUserState{Played: tc.played}}
			card, problem := reg.shuffleCard(t.Context(), handlers.ItemViewer{}, "next")
			if problem != nil {
				t.Fatal(problem)
			}
			if !tc.wantResume {
				if card.PositionSeconds != nil || card.DurationSeconds != nil {
					t.Fatal("unexpected shuffle progress")
				}
				return
			}
			if card.PositionSeconds == nil || *card.PositionSeconds != 42.5 || card.DurationSeconds == nil || *card.DurationSeconds != 900 {
				t.Fatal("shuffle lost the episode's resume position or duration")
			}
		})
	}
}
