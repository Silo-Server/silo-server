package catalog

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

func baseItem() *models.MediaItem {
	return &models.MediaItem{
		ContentID:         "c1",
		Title:             "Base Title",
		SortTitle:         "Base Title, The",
		Overview:          "Base overview.",
		Tagline:           "Base tagline.",
		PosterPath:        "posters/base.jpg",
		PosterThumbhash:   "hash-poster",
		BackdropPath:      "backdrops/base.jpg",
		BackdropThumbhash: "hash-backdrop",
		LogoPath:          "logos/base.png",
	}
}

// A locked slot shows the admin's image in every language; the images lock
// covers every slot, a slot lock its own slot only.
func TestApplyItemLocalizationKeepsManuallySelectedArtwork(t *testing.T) {
	for _, tc := range []struct {
		name                               string
		locks                              []int
		keepPoster, keepBackdrop, keepLogo bool
	}{
		{"images lock", []int{fieldImagesLocked}, true, true, true},
		{"poster lock", []int{fieldPosterLocked}, true, false, false},
		{"backdrop and logo locks", []int{fieldBackdropLocked, fieldLogoLocked}, false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := baseItem()
			item.LockedFields = tc.locks
			loc := &models.MediaItemLocalization{
				Language:           "fr",
				Title:              "Titre",
				PosterPath:         "posters/fr.jpg",
				BackdropPath:       "backdrops/fr.jpg",
				LogoPath:           "logos/fr.png",
				PosterSourcePath:   "poster-provider",
				BackdropSourcePath: "backdrop-provider",
				LogoSourcePath:     "logo-provider",
			}
			got := applyItemLocalization(item, loc)
			if got.Title != "Titre" {
				t.Errorf("localized title lost: %q", got.Title)
			}
			for _, slot := range []struct {
				name                 string
				keep                 bool
				got, gotSource, base string
			}{
				{"poster", tc.keepPoster, got.PosterPath, got.PosterSourcePath, item.PosterPath},
				{"backdrop", tc.keepBackdrop, got.BackdropPath, got.BackdropSourcePath, item.BackdropPath},
				{"logo", tc.keepLogo, got.LogoPath, got.LogoSourcePath, item.LogoPath},
			} {
				if kept := slot.got == slot.base && slot.gotSource == ""; kept != slot.keep {
					t.Errorf("%s = %q from %q, kept %v, want kept %v", slot.name, slot.got, slot.gotSource, kept, slot.keep)
				}
			}
		})
	}
}

func TestApplySeasonLocalizationKeepsManuallySelectedPoster(t *testing.T) {
	for _, tc := range []struct {
		name         string
		seriesLocked bool
		locks        []int
	}{
		{"series images lock", true, nil},
		{"season poster lock", false, []int{fieldPosterLocked}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			season := &models.Season{ContentID: "s1", Title: "Season 1", PosterPath: "manual.jpg", PosterSourcePath: "manual-source", PosterThumbhash: "manual-hash", LockedFields: tc.locks}
			loc := &models.SeasonLocalization{Language: "fr", Title: "Saison 1", PosterPath: "provider.jpg", PosterSourcePath: "provider-source", PosterThumbhash: "provider-hash"}
			got := applySeasonLocalization(season, loc, tc.seriesLocked)
			if got.Title != "Saison 1" {
				t.Errorf("localized title lost: %q", got.Title)
			}
			if got.PosterPath != season.PosterPath || got.PosterSourcePath != season.PosterSourcePath || got.PosterThumbhash != season.PosterThumbhash {
				t.Errorf("localized poster replaced a manual selection: %+v", got)
			}
		})
	}
}

// A locked title or overview is what every viewer sees: a provider's localized
// text doesn't cover it, but a translation of the edit by hand or by AI does.
func TestSeasonEpisodeLocalizationRespectsLocks(t *testing.T) {
	locked := []int{fieldNameLocked, fieldOverviewLocked}
	for _, tc := range []struct {
		name         string
		locks        []int
		source       string
		wantTitle    string
		wantOverview string
	}{
		{"unlocked takes the localization", nil, models.LocalizationSourceProvider, "Titre", "Résumé"},
		{"locked ignores provider text", locked, models.LocalizationSourceProvider, "Edited", "Edited overview"},
		{"locked keeps a manual translation", locked, models.LocalizationSourceManual, "Edited", "Résumé"},
		{"locked keeps an AI translation", locked, models.LocalizationSourceAI, "Edited", "Résumé"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			episode := applyEpisodeLocalization(
				&models.Episode{Title: "Edited", Overview: "Edited overview", LockedFields: tc.locks},
				&models.EpisodeLocalization{Language: "fr", Title: "Titre", Overview: "Résumé", OverviewSource: tc.source},
			)
			if episode.Title != tc.wantTitle || episode.Overview != tc.wantOverview {
				t.Errorf("episode = %q, %q, want %q, %q", episode.Title, episode.Overview, tc.wantTitle, tc.wantOverview)
			}
			season := applySeasonLocalization(
				&models.Season{Title: "Edited", Overview: "Edited overview", LockedFields: tc.locks},
				&models.SeasonLocalization{Language: "fr", Title: "Titre", Overview: "Résumé", OverviewSource: tc.source}, false,
			)
			if season.Title != tc.wantTitle || season.Overview != tc.wantOverview {
				t.Errorf("season = %q, %q, want %q, %q", season.Title, season.Overview, tc.wantTitle, tc.wantOverview)
			}
		})
	}
}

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
