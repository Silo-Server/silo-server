package metadata

import (
	"context"
	"testing"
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
		fallback  string
		passes    []pass
		want      base
	}{
		{"canonical first", []string{"en", "fr"}, "", []pass{english, french}, inEnglish},
		{"other language first leaves a stand-in", []string{"en", "fr"}, "", []pass{french}, placeholder},
		{"canonical text later replaces the stand-in", []string{"en", "fr"}, "", []pass{french, english}, inEnglish},
		{"lent text follows its own language", []string{"fr"}, "", []pass{french, frenchLater},
			base{"Le retour", "La grande tempête", "Le port rouvre.", "fr", "tvdb://fr.jpg"}},
		{"canonical text later replaces lent text", []string{"fr"}, "", []pass{french, english}, inEnglish},
		{"a canonical stand-in keeps lent text", []string{"fr"}, "", []pass{french, numbered},
			inFrench},
		{"canonical text arriving in parts leaves no other language", []string{"fr"}, "", []pass{french, titleOnly},
			base{"The Return", "The Storm", "", "en", "tvdb://en.jpg"}},
		{"canonical text arriving in parts is completed", []string{"fr"}, "", []pass{french, titleOnly, english}, inEnglish},
		{"an unannounced canonical title keeps lent text", []string{"fr"}, "", []pass{french, unannounced},
			inFrench},
		{"a canonical stand-in replaces another language's", []string{"fr"}, "", []pass{frenchNumbers, numbered},
			base{"Season 2", "Episode 3", "", "en", "tvdb://en.jpg"}},
		{"a stand-in is lent text once no library is canonical", []string{"fr"}, "", []pass{numbered, french}, inFrench},
		{"the fallback language lends its text", []string{"en", "fr"}, "fr", []pass{french}, inFrench},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, itemRepo, seasonRepo, episodeRepo := newSeasonEpisodeServiceForTest(seriesID)
			libraries := newFakeLibraryRepo()
			libraries.setMetadataLanguages(seriesID, tc.libraries, nil)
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

// "Specials" is what providers call season 0 in English, so it replaces the
// French name although it is also Silo's own stand-in.
func TestCanonicalSpecialsReplaceLentName(t *testing.T) {
	const seriesID = "series-base-specials"
	service, itemRepo, seasonRepo, _ := newSeasonEpisodeServiceForTest(seriesID)
	libraries := newFakeLibraryRepo()
	libraries.setMetadataLanguages(seriesID, []string{"fr"}, nil)
	service.libraryRepo = libraries
	service.seasonLocalizationRepo = newFakeSeasonLocalizationRepo()

	for _, pass := range [][2]string{{"fr", "Épisodes spéciaux"}, {"en", "Specials"}} {
		if _, err := service.persistSeasonsAndEpisodes(t.Context(), itemRepo.items[seriesID], nil, "en", pass[0],
			[]SeasonResult{{SeasonNumber: 0, Title: pass[1]}}, nil, MergeFillEmpty); err != nil {
			t.Fatal(err)
		}
	}
	if season := seasonRepo.seasons[seasonKey(seriesID, 0)]; season.Title != "Specials" || season.DefaultMetadataLanguage != "en" {
		t.Errorf("season 0 = %q in %q, want Specials in en", season.Title, season.DefaultMetadataLanguage)
	}
}

// A series whose own language changes has no other copy of its old text, so an
// answer without an overview must not empty the stored one.
func TestNewCanonicalLanguageKeepsUnansweredText(t *testing.T) {
	const seriesID = "series-base-adopted"
	service, itemRepo, _, episodeRepo := newSeasonEpisodeServiceForTest(seriesID)
	service.episodeLocalizationRepo = newFakeEpisodeLocalizationRepo()

	for _, pass := range []struct{ language, title, overview string }{{"en", "The Storm", "The harbor closes."}, {"fr", "La tempête", ""}} {
		if _, err := service.persistSeasonsAndEpisodes(t.Context(), itemRepo.items[seriesID], nil, pass.language, pass.language,
			[]SeasonResult{{SeasonNumber: 1, Title: "Harbor"}},
			[]EpisodeResult{{SeasonNumber: 1, EpisodeNumber: 3, Title: pass.title, Overview: pass.overview}}, MergeReplaceUnlocked); err != nil {
			t.Fatal(err)
		}
	}
	if episode := episodeRepo.episodes[episodeKey(seriesID, 1, 3)]; episode.Title != "La tempête" || episode.Overview != "The harbor closes." {
		t.Errorf("episode = %q, %q, want the French title and the kept overview", episode.Title, episode.Overview)
	}
}
