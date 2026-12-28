package metadata

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

// A series canonically in English, whose provider lists season 2 and its
// episode 3 in French before, or instead of, English.
func TestNewSeasonAndEpisodeBaseTextLanguage(t *testing.T) {
	const seriesID = "series-base-text"

	type pass struct {
		language, seasonTitle, episodeTitle, overview string
		mode                                          MergeMode
	}
	type base struct{ seasonTitle, episodeTitle, overview, language, poster string }

	french := pass{language: "fr", seasonTitle: "Deuxième saison", episodeTitle: "La tempête", overview: "Le port ferme."}
	english := pass{language: "en", seasonTitle: "The Return", episodeTitle: "The Storm", overview: "The harbor closes."}
	numbered := pass{language: "en", seasonTitle: "Season 2", episodeTitle: "Episode 3", mode: MergeReplaceUnlocked}
	frenchLater := pass{language: "fr", seasonTitle: "Le retour", episodeTitle: "La grande tempête", overview: "Le port rouvre.", mode: MergeReplaceUnlocked}

	titleOnly := pass{language: "en", seasonTitle: "The Return", episodeTitle: "The Storm"}
	unannounced := pass{language: "en", seasonTitle: "Season 2", episodeTitle: "TBA"}
	frenchNumbers := pass{language: "fr", seasonTitle: "Saison 2", episodeTitle: "Épisode 3"}

	placeholder := base{seasonTitle: "Season 2", episodeTitle: "Episode 3", language: "en"}
	inFrench := base{"Deuxième saison", "La tempête", "Le port ferme.", "fr", "tvdb://fr.jpg"}
	inEnglish := base{"The Return", "The Storm", "The harbor closes.", "en", "tvdb://en.jpg"}

	for _, tc := range []struct {
		name      string
		libraries []string
		lookupErr error
		fallback  string
		passes    []pass
		want      base
	}{
		{"canonical first", []string{"en", "fr"}, nil, "", []pass{english, french}, inEnglish},
		{"other language first leaves a stand-in", []string{"en", "fr"}, nil, "", []pass{french}, placeholder},
		{"unknown library languages leave a stand-in", []string{"fr"}, errors.New("connection refused"), "", []pass{french}, placeholder},
		{"canonical text later replaces the stand-in", []string{"en", "fr"}, nil, "", []pass{french, english}, inEnglish},
		{"lent text follows its own language", []string{"fr"}, nil, "", []pass{french, frenchLater},
			base{"Le retour", "La grande tempête", "Le port rouvre.", "fr", "tvdb://fr.jpg"}},
		{"canonical text later replaces lent text", []string{"fr"}, nil, "", []pass{french, english}, inEnglish},
		{"a canonical stand-in keeps lent text", []string{"fr"}, nil, "", []pass{french, numbered},
			inFrench},
		{"canonical text arriving in parts leaves no other language", []string{"fr"}, nil, "", []pass{french, titleOnly},
			base{"The Return", "The Storm", "", "en", "tvdb://en.jpg"}},
		{"canonical text arriving in parts is completed", []string{"fr"}, nil, "", []pass{french, titleOnly, english}, inEnglish},
		{"an unannounced canonical title keeps lent text", []string{"fr"}, nil, "", []pass{french, unannounced},
			inFrench},
		{"a canonical stand-in replaces another language's", []string{"fr"}, nil, "", []pass{frenchNumbers, numbered},
			base{"Season 2", "Episode 3", "", "en", "tvdb://en.jpg"}},
		{"a stand-in is lent text once no library is canonical", []string{"fr"}, nil, "", []pass{numbered, french}, inFrench},
		{"the fallback language lends its text", []string{"en", "fr"}, nil, "fr", []pass{french}, inFrench},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, itemRepo, seasonRepo, episodeRepo := newSeasonEpisodeServiceForTest(seriesID)
			libraries := newFakeLibraryRepo()
			libraries.setMetadataLanguages(seriesID, tc.libraries, tc.lookupErr)
			service.libraryRepo = libraries
			service.SetFallbackLanguage(tc.fallback)
			seasonLocalizations, episodeLocalizations := newFakeSeasonLocalizationRepo(), newFakeEpisodeLocalizationRepo()
			service.seasonLocalizationRepo, service.episodeLocalizationRepo = seasonLocalizations, episodeLocalizations

			for _, p := range tc.passes {
				if _, err := service.persistSeasonsAndEpisodes(context.Background(), itemRepo.items[seriesID], nil, "en", p.language,
					[]SeasonResult{{SeasonNumber: 2, Title: p.seasonTitle, Overview: p.overview, PosterPath: "tvdb://" + p.language + ".jpg"}},
					[]EpisodeResult{{SeasonNumber: 2, EpisodeNumber: 3, Title: p.episodeTitle, Overview: p.overview, StillPath: "tvdb://" + p.language + ".jpg"}},
					p.mode); err != nil {
					t.Fatalf("%s pass: %v", p.language, err)
				}
				if p.language != "fr" {
					continue
				}
				season := seasonRepo.seasons[seasonKey(seriesID, 2)]
				episode := episodeRepo.episodes[episodeKey(seriesID, 2, 3)]
				seasonLoc, _ := seasonLocalizations.Get(t.Context(), season.ContentID, "fr")
				episodeLoc, _ := episodeLocalizations.Get(t.Context(), episode.ContentID, "fr")
				if seasonLoc == nil || seasonLoc.Title != p.seasonTitle || seasonLoc.Overview != p.overview ||
					episodeLoc == nil || episodeLoc.Title != p.episodeTitle || episodeLoc.Overview != p.overview {
					t.Fatalf("French rows = %+v, %+v, want the fetched text", seasonLoc, episodeLoc)
				}
			}

			assertBase := func(kind, title, overview, language, artwork, wantTitle string) {
				t.Helper()
				if title != wantTitle || overview != tc.want.overview || language != tc.want.language || artwork != tc.want.poster {
					t.Errorf("%s base row = %q, %q in %q with %q; want %q, %q in %q with %q",
						kind, title, overview, language, artwork, wantTitle, tc.want.overview, tc.want.language, tc.want.poster)
				}
			}
			season := seasonRepo.seasons[seasonKey(seriesID, 2)]
			episode := episodeRepo.episodes[episodeKey(seriesID, 2, 3)]
			assertBase("season", season.Title, season.Overview, season.DefaultMetadataLanguage, season.PosterPath, tc.want.seasonTitle)
			assertBase("episode", episode.Title, episode.Overview, episode.DefaultMetadataLanguage, episode.StillPath, tc.want.episodeTitle)
		})
	}
}

// A base row that changes language leaves its old text in that language's
// localization row, also where the new language has no answer for a field, which
// stays free for the text a later refresh brings.
func TestBaseTextChangingLanguageKeepsTheOldText(t *testing.T) {
	const seriesID = "series-base-changing"
	type pass struct{ canonical, language, title, overview string }
	for _, tc := range []struct {
		name                       string
		passes                     []pass
		title, overview            string
		oldLanguage, old, oldAbout string
	}{
		// The library's language was changed, so no localization row exists.
		{"the series' own language changed", []pass{{"en", "en", "The Storm", "The harbor closes."}, {"fr", "fr", "La tempête", ""}},
			"La tempête", "", "en", "The Storm", "The harbor closes."},
		{"the overview comes later", []pass{{"en", "en", "The Storm", "The harbor closes."}, {"fr", "fr", "La tempête", ""}, {"fr", "fr", "La tempête", "Le port ferme."}},
			"La tempête", "Le port ferme.", "en", "The Storm", "The harbor closes."},
		{"the localization row is behind", []pass{{"en", "fr", "Épisode 3", ""}, {"en", "fr", "La tempête", ""}, {"en", "en", "", "The harbor closes."}},
			"Episode 3", "The harbor closes.", "fr", "La tempête", ""},
		// A stand-in is no text to keep: it would hide the English title from
		// French viewers and block the French one.
		{"the old title is a stand-in", []pass{{"en", "fr", "", "Le port ferme."}, {"en", "en", "The Storm", ""}},
			"The Storm", "", "fr", "", "Le port ferme."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, itemRepo, seasonRepo, episodeRepo := newSeasonEpisodeServiceForTest(seriesID)
			seasonLocalizations, localizations := newFakeSeasonLocalizationRepo(), newFakeEpisodeLocalizationRepo()
			service.seasonLocalizationRepo, service.episodeLocalizationRepo = seasonLocalizations, localizations
			for _, p := range tc.passes {
				if _, err := service.persistSeasonsAndEpisodes(t.Context(), itemRepo.items[seriesID], nil, p.canonical, p.language,
					[]SeasonResult{{SeasonNumber: 3, Title: strings.ReplaceAll(p.title, "Épisode", "Saison"), Overview: p.overview}},
					[]EpisodeResult{{SeasonNumber: 3, EpisodeNumber: 3, Title: p.title, Overview: p.overview}}, MergeFillEmpty); err != nil {
					t.Fatal(err)
				}
			}
			episode := episodeRepo.episodes[episodeKey(seriesID, 3, 3)]
			if episode.Title != tc.title || episode.Overview != tc.overview {
				t.Errorf("base row = %q, %q, want %q, %q", episode.Title, episode.Overview, tc.title, tc.overview)
			}
			if old, _ := localizations.Get(t.Context(), episode.ContentID, tc.oldLanguage); old == nil || old.Title != tc.old || old.Overview != tc.oldAbout {
				t.Errorf("%s row = %+v, want %q, %q", tc.oldLanguage, old, tc.old, tc.oldAbout)
			}
			season := seasonRepo.seasons[seasonKey(seriesID, 3)]
			if old, _ := seasonLocalizations.Get(t.Context(), season.ContentID, tc.oldLanguage); old == nil || old.Title != tc.old || old.Overview != tc.oldAbout {
				t.Errorf("season's %s row = %+v, want %q, %q", tc.oldLanguage, old, tc.old, tc.oldAbout)
			}
		})
	}
}

// Text for a locked field is not written, so it doesn't take the row over: an
// answer that has nothing else leaves the row's text and language alone. An
// admin's edit of a stand-in keeps the row from being lent text, and local art
// outlives a refresh in the row's own language.
func TestLockedAndLocalValuesHoldTheBaseRow(t *testing.T) {
	const seriesID = "series-base-locked"
	type row struct{ title, overview, language, still string }
	french := EpisodeResult{Title: "La tempête", Overview: "Le port ferme.", StillPath: "tvdb://fr.jpg"}
	for _, tc := range []struct {
		name     string
		stored   row
		locks    []int
		language string
		provider EpisodeResult
		want     row
	}{
		{"title locked, only a title arrives", row{"Ma tempête", "Le port ferme.", "fr", ""}, []int{int(FieldName)}, "en",
			EpisodeResult{Title: "The Storm"}, row{"Ma tempête", "Le port ferme.", "fr", ""}},
		{"title locked, all text arrives", row{"Ma tempête", "Le port ferme.", "fr", ""}, []int{int(FieldName)}, "en",
			EpisodeResult{Title: "The Storm", Overview: "The harbor closes."}, row{"Ma tempête", "The harbor closes.", "en", ""}},
		{"both locked", row{"Ma tempête", "Mon résumé.", "fr", ""}, []int{int(FieldName), int(FieldOverview)}, "en",
			EpisodeResult{Title: "The Storm", Overview: "The harbor closes."}, row{"Ma tempête", "Mon résumé.", "fr", ""}},
		{"locked stand-in", row{"Episode 3", "", "en", ""}, []int{int(FieldName)}, "fr", french, row{"Episode 3", "", "en", ""}},
		{"local still", row{"La tempête", "Le port ferme.", "fr", "file:///media/e3.jpg"}, nil, "fr", french,
			row{"La tempête", "Le port ferme.", "fr", "file:///media/e3.jpg"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, itemRepo, _, episodeRepo := newSeasonEpisodeServiceForTest(seriesID)
			libraries := newFakeLibraryRepo()
			libraries.setMetadataLanguages(seriesID, []string{"fr"}, nil)
			service.libraryRepo = libraries
			localizations := newFakeEpisodeLocalizationRepo()
			service.episodeLocalizationRepo = localizations
			persist := func(language string, episode EpisodeResult) *models.Episode {
				t.Helper()
				episode.SeasonNumber, episode.EpisodeNumber = 1, 3
				if _, err := service.persistSeasonsAndEpisodes(t.Context(), itemRepo.items[seriesID], nil, "en", language,
					[]SeasonResult{{SeasonNumber: 1, Title: "Harbor"}}, []EpisodeResult{episode}, MergeReplaceUnlocked); err != nil {
					t.Fatal(err)
				}
				return episodeRepo.episodes[episodeKey(seriesID, 1, 3)]
			}
			stored := persist("en", EpisodeResult{Title: "Episode 3"})
			stored.Title, stored.Overview, stored.DefaultMetadataLanguage = tc.stored.title, tc.stored.overview, tc.stored.language
			stored.StillSourcePath, stored.LockedFields = tc.stored.still, tc.locks

			got := persist(tc.language, tc.provider)
			if (row{got.Title, got.Overview, got.DefaultMetadataLanguage, got.StillSourcePath}) != tc.want {
				t.Errorf("episode = %q, %q in %q with %q, want %+v", got.Title, got.Overview, got.DefaultMetadataLanguage, got.StillSourcePath, tc.want)
			}
			// Saved as a translation, an admin's edit would outlive a reset.
			if loc, _ := localizations.Get(t.Context(), got.ContentID, tc.stored.language); len(tc.locks) > 0 && loc != nil && loc.Title == tc.stored.title {
				t.Errorf("%s row = %+v, want the locked title left out", tc.stored.language, loc)
			}
		})
	}
}

// Fallback text belongs to neither the language a row leaves nor the one it
// moves to: it is not saved as the old language's, and it stays, still marked,
// until the new language has a description.
func TestFallbackDescriptionOnARowChangingLanguage(t *testing.T) {
	const seriesID = "series-fallback-changing"
	service, itemRepo, _, episodeRepo := newSeasonEpisodeServiceForTest(seriesID)
	localizations := newFakeEpisodeLocalizationRepo()
	service.episodeLocalizationRepo = localizations
	for _, tc := range []struct{ language, title, overview, overviewLanguage, want, wantLanguage string }{
		{"sk", "Búrka", "The harbor closes.", "en", "The harbor closes.", "en"},
		{"fr", "La tempête", "", "", "The harbor closes.", "en"},
		{"fr", "La tempête", "Le port ferme.", "", "Le port ferme.", ""},
		// Bokmål text is a Norwegian library's own.
		{"no", "Stormen", "Havnen stenger.", "nb", "Havnen stenger.", ""},
	} {
		if _, err := service.persistSeasonsAndEpisodes(t.Context(), itemRepo.items[seriesID], nil, tc.language, tc.language, nil,
			[]EpisodeResult{{SeasonNumber: 3, EpisodeNumber: 3, Title: tc.title, Overview: tc.overview, OverviewLanguage: tc.overviewLanguage}}, MergeReplaceUnlocked); err != nil {
			t.Fatal(err)
		}
		episode := episodeRepo.episodes[episodeKey(seriesID, 3, 3)]
		if episode.Overview != tc.want || episode.OverviewLanguage != tc.wantLanguage {
			t.Errorf("%s: overview = %q in %q, want %q in %q", tc.language, episode.Overview, episode.OverviewLanguage, tc.want, tc.wantLanguage)
		}
		if saved, _ := localizations.Get(t.Context(), episode.ContentID, "sk"); saved != nil && saved.Overview != "" {
			t.Errorf("Slovak row = %+v, want no English description", saved)
		}
	}
}

// A new row a library in another language writes first takes that library's
// language, so a description marked as the series' own language stays marked.
func TestNewRowInTheLibrarysLanguageMarksOtherText(t *testing.T) {
	const seriesID = "series-lent-marked"
	service, itemRepo, seasonRepo, episodeRepo := newSeasonEpisodeServiceForTest(seriesID)
	libraries := newFakeLibraryRepo()
	libraries.setMetadataLanguages(seriesID, []string{"de"}, nil)
	service.libraryRepo = libraries
	if _, err := service.persistSeasonsAndEpisodes(t.Context(), itemRepo.items[seriesID], nil, "en", "de",
		[]SeasonResult{{SeasonNumber: 2, Title: "Die Rückkehr", Overview: "The harbor closes.", OverviewLanguage: "en"}},
		[]EpisodeResult{{SeasonNumber: 2, EpisodeNumber: 3, Title: "Der Sturm", Overview: "The harbor closes.", OverviewLanguage: "en"}}, MergeFillEmpty); err != nil {
		t.Fatal(err)
	}
	season, episode := seasonRepo.seasons[seasonKey(seriesID, 2)], episodeRepo.episodes[episodeKey(seriesID, 2, 3)]
	if season.DefaultMetadataLanguage != "de" || season.OverviewLanguage != "en" {
		t.Errorf("season = %q with text in %q, want de with text in en", season.DefaultMetadataLanguage, season.OverviewLanguage)
	}
	if episode.DefaultMetadataLanguage != "de" || episode.OverviewLanguage != "en" {
		t.Errorf("episode = %q with text in %q, want de with text in en", episode.DefaultMetadataLanguage, episode.OverviewLanguage)
	}
}
