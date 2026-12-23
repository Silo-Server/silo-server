package metadata

import (
	"context"
	"errors"
	"slices"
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

// "Specials" is what providers call season 0 in English, so it replaces the
// French name although it is also Silo's own stand-in, and the next French pass
// leaves it.
func TestCanonicalSpecialsReplaceLentName(t *testing.T) {
	const seriesID = "series-base-specials"
	service, itemRepo, seasonRepo, _ := newSeasonEpisodeServiceForTest(seriesID)
	libraries := newFakeLibraryRepo()
	libraries.setMetadataLanguages(seriesID, []string{"fr"}, nil)
	service.libraryRepo = libraries
	service.seasonLocalizationRepo = newFakeSeasonLocalizationRepo()

	french := SeasonResult{Title: "Épisodes spéciaux", PosterPath: "tvdb://fr.jpg"}
	for _, pass := range []struct {
		language string
		season   SeasonResult
	}{{"fr", french}, {"en", SeasonResult{Title: "Specials", PosterPath: "tvdb://en.jpg"}}, {"fr", french}} {
		if _, err := service.persistSeasonsAndEpisodes(t.Context(), itemRepo.items[seriesID], nil, "en", pass.language,
			[]SeasonResult{pass.season}, nil, MergeReplaceUnlocked); err != nil {
			t.Fatal(err)
		}
	}
	if season := seasonRepo.seasons[seasonKey(seriesID, 0)]; season.Title != "Specials" || season.DefaultMetadataLanguage != "en" || season.PosterPath != "tvdb://en.jpg" {
		t.Errorf("season 0 = %q in %q with %q, want Specials in en with the English poster", season.Title, season.DefaultMetadataLanguage, season.PosterPath)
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

// failingLocalizationRepo refuses writes while down.
type failingLocalizationRepo struct {
	*fakeEpisodeLocalizationRepo
	down bool
}

func (r *failingLocalizationRepo) Upsert(ctx context.Context, loc *models.EpisodeLocalization) error {
	if r.down {
		return errors.New("connection refused")
	}
	return r.fakeEpisodeLocalizationRepo.Upsert(ctx, loc)
}

// Until the old text is saved, the row keeps it and its language, so the next
// refresh can try again.
func TestBaseTextWaitsForTheOldTextToBeSaved(t *testing.T) {
	const seriesID = "series-base-unsaved"
	service, itemRepo, _, episodeRepo := newSeasonEpisodeServiceForTest(seriesID)
	localizations := &failingLocalizationRepo{fakeEpisodeLocalizationRepo: newFakeEpisodeLocalizationRepo()}
	service.episodeLocalizationRepo = localizations
	persist := func(language, title, overview string) *models.Episode {
		t.Helper()
		if _, err := service.persistSeasonsAndEpisodes(t.Context(), itemRepo.items[seriesID], nil, language, language,
			[]SeasonResult{{SeasonNumber: 1, Title: "Harbor"}},
			[]EpisodeResult{{SeasonNumber: 1, EpisodeNumber: 3, Title: title, Overview: overview}}, MergeReplaceUnlocked); err != nil {
			t.Fatal(err)
		}
		return episodeRepo.episodes[episodeKey(seriesID, 1, 3)]
	}

	persist("en", "The Storm", "The harbor closes.")
	localizations.down = true
	if episode := persist("fr", "La tempête", ""); episode.Title != "The Storm" || episode.Overview != "The harbor closes." || episode.DefaultMetadataLanguage != "en" {
		t.Errorf("unsaved row = %q, %q in %q, want the English text in en", episode.Title, episode.Overview, episode.DefaultMetadataLanguage)
	}
	localizations.down = false
	if episode := persist("fr", "La tempête", ""); episode.Title != "La tempête" || episode.Overview != "" || episode.DefaultMetadataLanguage != "fr" {
		t.Errorf("saved row = %q, %q in %q, want the French text in fr", episode.Title, episode.Overview, episode.DefaultMetadataLanguage)
	}
}

// When the series' own language takes over a row, the fallback language fills
// what it leaves out, also on a scheduled refresh, which doesn't look for text a
// row already has. Text in the show's original language is no answer, so on its
// own it takes no row that has text. While the fallback is down, old text in
// that language still fills the gap, and old text in any other is saved.
func TestFallbackLanguageFillsRowThatChangesLanguage(t *testing.T) {
	type row struct{ title, overview, language string }
	english := []EpisodeResult{{Title: "The Storm", Overview: "The harbor closes."}}
	title := EpisodeResult{Title: "La tempête"}
	foreignTitle := EpisodeResult{Title: "嵐", TitleLanguage: "ja"}
	foreignTitleOnly := EpisodeResult{Title: "嵐", TitleLanguage: "ja", Overview: "Le port ferme."}
	foreign := EpisodeResult{Title: "嵐", TitleLanguage: "ja", Overview: "港が閉まる。", OverviewLanguage: "ja"}
	otherEpisode := EpisodeResult{Title: "La tempête", ProviderIDs: map[string]string{"tvdb": "2"}}
	for _, tc := range []struct {
		name string
		// full refreshes the series rather than the episode.
		full       bool
		old        row
		french     EpisodeResult
		english    []EpisodeResult
		want       row
		savedTitle string
	}{
		{"fallback up", false, row{"Old title", "Old overview.", "de"}, title, english, row{"La tempête", "The harbor closes.", "fr"}, ""},
		{"fallback down, old text in it", false, row{"Old title", "Old overview.", "en"}, title, nil, row{"La tempête", "Old overview.", "fr"}, ""},
		{"fallback down, original title, old text in it", false, row{"Old title", "Old overview.", "en"}, foreignTitleOnly, nil, row{"Old title", "Le port ferme.", "fr"}, ""},
		{"fallback down, original title", false, row{"Old title", "Old overview.", "de"}, foreignTitleOnly, nil, row{"Episode 3", "Le port ferme.", "fr"}, "Old title"},
		{"fallback down, only original text, old title", false, row{"Old title", "", "en"}, foreign, nil, row{"Old title", "", "en"}, ""},
		{"series refresh, only an original title, old overview", true, row{"Episode 3", "Old overview.", "en"}, foreignTitle, english, row{"Episode 3", "Old overview.", "en"}, ""},
		{"series refresh, unannounced title", true, row{"Old title", "Old overview.", "de"}, EpisodeResult{Title: "TBA"}, english, row{"Old title", "Old overview.", "de"}, ""},
		{"fallback down, old text of another episode", false, row{"Old title", "Old overview.", "en"}, otherEpisode, nil, row{"La tempête", "", "fr"}, "Old title"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := &languageTextProvider{slug: "tvdb", types: []string{"series"},
				items:    map[string]*MetadataResult{"fr": {Title: "Le port", Overview: "Une série."}},
				seasons:  map[string][]SeasonResult{"fr": {{SeasonNumber: 5, Title: "Harbor", Overview: "A season."}}},
				episodes: map[string][]EpisodeResult{"fr": {tc.french}, "en": tc.english},
			}
			if tc.english == nil {
				provider.failIn = "en"
			}
			for _, episodes := range provider.episodes {
				for i := range episodes {
					episodes[i].SeasonNumber, episodes[i].EpisodeNumber = 5, 3
				}
			}
			h, seriesID, _, _ := seedTargetRefreshHarness(&targetRefreshProvider{})
			localizations := newFakeEpisodeLocalizationRepo()
			h.service.staticProviders = []Provider{provider}
			h.service.episodeLocalizationRepo = localizations
			h.service.SetFallbackLanguage("en")
			h.itemRepo.items[seriesID].DefaultMetadataLanguage = "fr"
			read := func() *models.Episode {
				t.Helper()
				episode, err := h.service.episodeRepo.GetBySeriesAndNumber(t.Context(), seriesID, 5, 3)
				if err != nil {
					t.Fatal(err)
				}
				return episode
			}
			stored := read()
			stored.Title, stored.Overview, stored.DefaultMetadataLanguage, stored.TvdbID = tc.old.title, tc.old.overview, tc.old.language, "1"
			if err := h.service.episodeRepo.Upsert(t.Context(), stored); err != nil {
				t.Fatal(err)
			}

			var err error
			if tc.full {
				_, err = h.service.ProcessWithProviders(t.Context(), ProcessRequest{ContentID: seriesID, Language: "fr", Mode: ModeScheduledRefresh}, []Provider{provider})
			} else {
				err = h.service.RefreshScheduledTargetForLibrary(t.Context(), RefreshTargetEpisode, stored.ContentID, 0, "")
			}
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(provider.requested, "fr") {
				t.Fatal("the refresh asked for no French text")
			}
			if episode := read(); (row{episode.Title, episode.Overview, episode.DefaultMetadataLanguage}) != tc.want {
				t.Errorf("episode = %q, %q in %q, want %+v", episode.Title, episode.Overview, episode.DefaultMetadataLanguage, tc.want)
			}
			if tc.savedTitle == "" {
				return
			}
			if saved, _ := localizations.Get(t.Context(), stored.ContentID, tc.old.language); saved == nil || saved.Title != tc.savedTitle {
				t.Errorf("%s row = %+v, want %q saved", tc.old.language, saved, tc.savedTitle)
			}
		})
	}
}

// With English as both the series' language and the fallback, no other language
// is asked for what English lacks, and original-language text still takes no
// row that has text.
func TestOriginalLanguageTextTakesNoRow(t *testing.T) {
	for _, mode := range []RefreshMode{ModeScheduledRefresh, ModeManualRefresh} {
		provider := &languageTextProvider{slug: "tvdb", types: []string{"series"},
			items:    map[string]*MetadataResult{"en": {Title: "Harbor Lights", Overview: "A series."}},
			seasons:  map[string][]SeasonResult{"en": {{SeasonNumber: 5, Title: "港", TitleLanguage: "ja"}}},
			episodes: map[string][]EpisodeResult{"en": {{SeasonNumber: 5, EpisodeNumber: 3, Title: "嵐", TitleLanguage: "ja"}}},
		}
		h, seriesID, _, episodeID := seedTargetRefreshHarness(&targetRefreshProvider{})
		h.service.staticProviders = []Provider{provider}
		h.service.SetFallbackLanguage("en")
		season, err := h.service.seasonRepo.GetBySeriesAndNumber(t.Context(), seriesID, 5)
		if err != nil {
			t.Fatal(err)
		}
		season.Title, season.Overview, season.DefaultMetadataLanguage = "Le port", "Une saison.", "fr"
		if err := h.service.seasonRepo.Upsert(t.Context(), season); err != nil {
			t.Fatal(err)
		}
		episode, err := h.service.episodeRepo.GetBySeriesAndNumber(t.Context(), seriesID, 5, 3)
		if err != nil {
			t.Fatal(err)
		}
		episode.Title, episode.Overview, episode.DefaultMetadataLanguage = "La tempête", "Le port ferme.", "fr"
		if err := h.service.episodeRepo.Upsert(t.Context(), episode); err != nil {
			t.Fatal(err)
		}

		check := func(refresh string, err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
			season, seasonErr := h.service.seasonRepo.GetBySeriesAndNumber(t.Context(), seriesID, 5)
			episode, episodeErr := h.service.episodeRepo.GetBySeriesAndNumber(t.Context(), seriesID, 5, 3)
			if seasonErr != nil || episodeErr != nil {
				t.Fatal(seasonErr, episodeErr)
			}
			if season.Title != "Le port" || season.Overview != "Une saison." || season.DefaultMetadataLanguage != "fr" {
				t.Errorf("%s, mode %v: season = %q, %q in %q, want the French text", refresh, mode, season.Title, season.Overview, season.DefaultMetadataLanguage)
			}
			if episode.Title != "La tempête" || episode.Overview != "Le port ferme." || episode.DefaultMetadataLanguage != "fr" {
				t.Errorf("%s, mode %v: episode = %q, %q in %q, want the French text", refresh, mode, episode.Title, episode.Overview, episode.DefaultMetadataLanguage)
			}
		}
		_, err = h.service.ProcessWithProviders(t.Context(), ProcessRequest{ContentID: seriesID, Language: "en", Mode: mode}, []Provider{provider})
		check("series refresh", err)
		if mode == ModeScheduledRefresh {
			check("episode refresh", h.service.RefreshScheduledTargetForLibrary(t.Context(), RefreshTargetEpisode, episodeID, 0, ""))
		}
	}
}

// A numbered season name is no answer either, so what the row becomes does not
// hang on whether another season's gap had the fallback language fetched.
func TestNumberedSeasonNameLeavesFallbackName(t *testing.T) {
	provider := &languageTextProvider{slug: "tvdb", types: []string{"series"},
		items: map[string]*MetadataResult{"fr": {Title: "Le port", Overview: "Une série."}},
		seasons: map[string][]SeasonResult{
			"fr": {{SeasonNumber: 5, Title: "Saison 5"}, {SeasonNumber: 6, Title: "Saison 6"}},
			"en": {{SeasonNumber: 5, Title: "Harbor", Overview: "A season."}, {SeasonNumber: 6, Title: "Season 6", Overview: "Another."}},
		},
	}
	h, seriesID, _, _ := seedTargetRefreshHarness(&targetRefreshProvider{})
	h.service.SetFallbackLanguage("en")
	h.itemRepo.items[seriesID].DefaultMetadataLanguage = "fr"
	season, err := h.service.seasonRepo.GetBySeriesAndNumber(t.Context(), seriesID, 5)
	if err != nil {
		t.Fatal(err)
	}
	season.Title, season.Overview, season.DefaultMetadataLanguage = "Harbor", "A season.", "en"
	if err := h.service.seasonRepo.Upsert(t.Context(), season); err != nil {
		t.Fatal(err)
	}
	if _, err := h.service.ProcessWithProviders(t.Context(), ProcessRequest{ContentID: seriesID, Language: "fr", Mode: ModeScheduledRefresh}, []Provider{provider}); err != nil {
		t.Fatal(err)
	}
	if season, err = h.service.seasonRepo.GetBySeriesAndNumber(t.Context(), seriesID, 5); err != nil || season.Title != "Harbor" || season.Overview != "A season." {
		t.Errorf("season = %+v, %v, want Harbor kept", season, err)
	}
}

// The series' language is now English, for which the provider only has the
// original Japanese.
func TestOriginalLanguageTextAndTheRowItMeets(t *testing.T) {
	type row struct{ title, overview, language string }
	overview := EpisodeResult{Title: "嵐", TitleLanguage: "ja", Overview: "港が閉まる。", OverviewLanguage: "ja"}
	numbered := EpisodeResult{Title: "Episode 3", Overview: "港が閉まる。", OverviewLanguage: "ja"}
	for _, tc := range []struct {
		name    string
		target  string
		fetched EpisodeResult
		stored  row
		want    row
	}{
		{"a season reset leaves its episodes' text", RefreshTargetSeason, overview, row{"La tempête", "Le port ferme.", "fr"}, row{"La tempête", "Le port ferme.", "fr"}},
		{"an episode reset takes what there is", RefreshTargetEpisode, overview, row{"La tempête", "Le port ferme.", "fr"}, row{"嵐", "港が閉まる。", "en"}},
		{"a Japanese row follows its own language", "", overview, row{"あらし", "", "ja"}, row{"嵐", "港が閉まる。", "ja"}},
		{"a Japanese row keeps its title over a number", "", numbered, row{"嵐", "", "ja"}, row{"嵐", "港が閉まる。", "ja"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.fetched.SeasonNumber, tc.fetched.EpisodeNumber = 5, 3
			provider := &languageTextProvider{slug: "tvdb", types: []string{"series"},
				seasons:  map[string][]SeasonResult{"en": {{SeasonNumber: 5, Title: "Harbor", Overview: "A season."}}},
				episodes: map[string][]EpisodeResult{"en": {tc.fetched}, "fr": {tc.fetched}},
			}
			h, seriesID, seasonID, episodeID := childResetHarness(t, provider)
			h.service.SetFallbackLanguage("en")
			h.itemRepo.items[seriesID].DefaultMetadataLanguage = "en"
			episode, err := h.service.episodeRepo.GetBySeriesAndNumber(t.Context(), seriesID, 5, 3)
			if err != nil {
				t.Fatal(err)
			}
			episode.Title, episode.Overview, episode.DefaultMetadataLanguage, episode.LockedFields = tc.stored.title, tc.stored.overview, tc.stored.language, nil
			if err := h.service.episodeRepo.Upsert(t.Context(), episode); err != nil {
				t.Fatal(err)
			}
			switch tc.target {
			case RefreshTargetSeason:
				err = h.service.ResetTargetForLibrary(t.Context(), tc.target, seasonID, 0)
			case RefreshTargetEpisode:
				err = h.service.ResetTargetForLibrary(t.Context(), tc.target, episodeID, 0)
			default:
				err = h.service.RefreshTargetForLibrary(t.Context(), RefreshTargetEpisode, episodeID, 0)
			}
			if err != nil {
				t.Fatal(err)
			}
			if episode, err = h.service.episodeRepo.GetBySeriesAndNumber(t.Context(), seriesID, 5, 3); err != nil {
				t.Fatal(err)
			}
			if got := (row{episode.Title, episode.Overview, episode.DefaultMetadataLanguage}); got != tc.want {
				t.Errorf("episode = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// A title from the library's own files stands even when it is only a number.
func TestLocalNumberedTitleStandsOverFallbackTitle(t *testing.T) {
	fallback := &languageTextProvider{slug: "tvdb", types: []string{"series"},
		episodes: map[string][]EpisodeResult{"en": {{SeasonNumber: 5, EpisodeNumber: 3, Title: "The Storm", Overview: "The harbor closes."}}},
	}
	h, seriesID, _, episodeID := childResetHarness(t, fallback)
	h.service.staticProviders = []Provider{&localEpisodeStubProvider{episodes: []EpisodeResult{{SeasonNumber: 5, EpisodeNumber: 3, Title: "Épisode 3"}}}, fallback}
	h.service.SetFallbackLanguage("en")
	h.itemRepo.items[seriesID].DefaultMetadataLanguage = "fr"
	episode, err := h.service.episodeRepo.GetBySeriesAndNumber(t.Context(), seriesID, 5, 3)
	if err != nil {
		t.Fatal(err)
	}
	episode.Title, episode.Overview, episode.DefaultMetadataLanguage, episode.LockedFields = "Old title", "Old overview.", "en", nil
	if err := h.service.episodeRepo.Upsert(t.Context(), episode); err != nil {
		t.Fatal(err)
	}
	if err := h.service.RefreshTargetForLibrary(t.Context(), RefreshTargetEpisode, episodeID, 0); err != nil {
		t.Fatal(err)
	}
	if episode, err = h.service.episodeRepo.GetBySeriesAndNumber(t.Context(), seriesID, 5, 3); err != nil || episode.Title != "Épisode 3" || episode.Overview != "The harbor closes." {
		t.Errorf("episode = %+v, %v, want the file's title with the English overview", episode, err)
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
