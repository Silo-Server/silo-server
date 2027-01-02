package catalog

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

// A row and its description can be in different languages. The localized
// description replaces one in another language, a provider's also one in the
// same language on another language's row, and the row's own title and artwork
// give way only to another language's.
func TestLocalizationFollowsTheLanguageOfEachText(t *testing.T) {
	for _, tc := range []struct {
		name, row, overview, source string
		wantTitle, wantOverview     string
	}{
		{"fallback text on the viewer's row", "sk", "en", models.LocalizationSourceAI, "Base", "Localized"},
		{"the row's own text", "sk", "", models.LocalizationSourceProvider, "Base", "Base"},
		{"another language's row", "en", "", models.LocalizationSourceAI, "Localized", "Localized"},
		{"viewer's text on another row, machine translation", "de", "sk", models.LocalizationSourceAI, "Localized", "Base"},
		{"viewer's text on another row, provider", "de", "sk", models.LocalizationSourceProvider, "Localized", "Localized"},
		{"unknown language", "", "", models.LocalizationSourceAI, "Localized", "Localized"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := applyItemLocalization(
				&models.MediaItem{Title: "Base", PosterPath: "Base", Overview: "Base", Tagline: "Base", DefaultMetadataLanguage: tc.row, OverviewLanguage: tc.overview, TaglineLanguage: tc.overview},
				&models.MediaItemLocalization{Language: "sk", Title: "Localized", PosterPath: "Localized", Overview: "Localized", Tagline: "Localized", OverviewSource: tc.source, TaglineSource: tc.source},
			)
			season := applySeasonLocalization(
				&models.Season{Title: "Base", PosterPath: "Base", Overview: "Base", DefaultMetadataLanguage: tc.row, OverviewLanguage: tc.overview},
				&models.SeasonLocalization{Language: "sk", Title: "Localized", PosterPath: "Localized", Overview: "Localized", OverviewSource: tc.source}, false,
			)
			episode := applyEpisodeLocalization(
				&models.Episode{Title: "Base", Overview: "Base", DefaultMetadataLanguage: tc.row, OverviewLanguage: tc.overview},
				&models.EpisodeLocalization{Language: "sk", Title: "Localized", Overview: "Localized", OverviewSource: tc.source},
			)
			for field, got := range map[string][2]string{
				"item title": {item.Title, tc.wantTitle}, "item poster": {item.PosterPath, tc.wantTitle},
				"item overview": {item.Overview, tc.wantOverview}, "item tagline": {item.Tagline, tc.wantOverview},
				"season title": {season.Title, tc.wantTitle}, "season poster": {season.PosterPath, tc.wantTitle}, "season overview": {season.Overview, tc.wantOverview},
				"episode title": {episode.Title, tc.wantTitle}, "episode overview": {episode.Overview, tc.wantOverview},
			} {
				if got[0] != got[1] {
					t.Errorf("%s = %q, want %q", field, got[0], got[1])
				}
			}
		})
	}
}
