package metadata

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// seedWrongMatch stores a movie the way a wrong title-only match leaves it:
// the wrong film's TMDB and IMDb IDs in both the item columns and the durable
// provider-ID rows.
func seedWrongMatch(t *testing.T, h *testHarness, contentID string) *fakeProviderIDRepo {
	t.Helper()
	return seedMovieIdentity(t, h, contentID, "100", "tt0000100")
}

// seedMovieIdentity stores a matched movie with the given TMDB and IMDb IDs
// (either may be empty) in the item columns and the durable provider-ID rows,
// and with home release dates the providers in these tests never send.
func seedMovieIdentity(t *testing.T, h *testHarness, contentID, tmdb, imdb string) *fakeProviderIDRepo {
	t.Helper()
	digital, physical := "2007-03-01", "2007-04-01"
	if err := h.itemRepo.Upsert(context.Background(), &models.MediaItem{
		ContentID: contentID, Type: "movie", Title: "Wrong Film", Year: 2006, Status: "matched",
		TmdbID: tmdb, ImdbID: imdb,
		DigitalReleaseDate: &digital, PhysicalReleaseDate: &physical,
		Studios: []string{}, Networks: []string{}, Countries: []string{}, Genres: []string{},
	}); err != nil {
		t.Fatalf("seed item: %v", err)
	}
	var rows []*models.MediaItemProviderID
	for provider, id := range map[string]string{"tmdb": tmdb, "imdb": imdb} {
		if id != "" {
			rows = append(rows, &models.MediaItemProviderID{ContentID: contentID, ItemType: "movie", Provider: provider, ProviderID: id})
		}
	}
	providerRepo := newFakeProviderIDRepo()
	providerRepo.set(contentID, rows...)
	h.service.providerIDRepo = providerRepo
	return providerRepo
}

func assertIdentityIDs(t *testing.T, h *testHarness, providerRepo *fakeProviderIDRepo, contentID, wantTMDB, wantIMDb string) {
	t.Helper()
	item, err := h.itemRepo.GetByID(context.Background(), contentID)
	if err != nil {
		t.Fatalf("load item: %v", err)
	}
	if item.TmdbID != wantTMDB || item.ImdbID != wantIMDb {
		t.Errorf("stored tmdb_id=%q imdb_id=%q, want %q and %q", item.TmdbID, item.ImdbID, wantTMDB, wantIMDb)
	}
	providerRepo.mu.Lock()
	persisted := providerRepo.lastReplace[contentID]
	providerRepo.mu.Unlock()
	if persisted["tmdb"] != wantTMDB || persisted["imdb"] != wantIMDb {
		t.Errorf("persisted provider IDs = %#v, want tmdb=%q imdb=%q", persisted, wantTMDB, wantIMDb)
	}
}

// assertHomeReleaseDatesKept checks the seeded home release dates: a
// correction drops the previous match's dates when the new movie has none,
// and a confirming choice keeps them.
func assertHomeReleaseDatesKept(t *testing.T, h *testHarness, contentID string, want bool) {
	t.Helper()
	item, err := h.itemRepo.GetByID(context.Background(), contentID)
	if err != nil {
		t.Fatalf("load item: %v", err)
	}
	kept := item.DigitalReleaseDate != nil && item.PhysicalReleaseDate != nil
	cleared := item.DigitalReleaseDate == nil && item.PhysicalReleaseDate == nil
	if (want && !kept) || (!want && !cleared) {
		t.Errorf("home release dates digital=%v physical=%v, want kept=%v", item.DigitalReleaseDate, item.PhysicalReleaseDate, want)
	}
}

// Identify is how an admin corrects a wrong match (#1629). The chosen TMDB ID
// replaces the stored one, and the wrong film's IMDb ID is dropped when the
// corrected film has none, so it can't pull the wrong film's files in later.
// The item is on a legacy id, which never re-anchors; moving a corrected
// provider-anchored item is covered by
// TestIdentify_CorrectedSeriesMovesWithItsChildren.
func TestProcess_IdentifyReplacesWrongMatchIDs(t *testing.T) {
	const contentID = "146000000000000100"
	h := newTestHarness()
	providerRepo := seedWrongMatch(t, h, contentID)
	provider := &capturingMetadataProvider{response: &MetadataResult{
		HasMetadata: true, Title: "Right Film", Year: 2015,
		ProviderIDs: map[string]string{"tmdb": "200"},
	}}

	result, err := h.service.ProcessWithProviders(context.Background(), ProcessRequest{
		ContentID:   contentID,
		ProviderIDs: map[string]string{"tmdb": "200"},
		Language:    "en",
		Mode:        ModeIdentify,
	}, []Provider{provider})
	if err != nil {
		t.Fatalf("ProcessWithProviders: %v", err)
	}
	if result == nil || result.ContentID != contentID {
		t.Fatalf("result = %#v, want content id %s preserved", result, contentID)
	}
	if got := provider.lastRequest().ProviderIDs["imdb"]; got != "" {
		t.Errorf("identify fetched with the wrong film's imdb id %q", got)
	}
	assertIdentityIDs(t, h, providerRepo, contentID, "200", "")
	assertHomeReleaseDatesKept(t, h, contentID, false)
}

// Picking the same film by a provider ID the item lacks reads as a correction
// (the choice shares no key with the stored IDs), but the chosen film's
// provider returns the item's anchor again, so the item keeps its id.
func TestProcess_IdentifyAddingProviderIDKeepsAnchoredID(t *testing.T) {
	const contentID = "movie-imdb-tt0000100"
	h := newTestHarness()
	providerRepo := seedMovieIdentity(t, h, contentID, "", "tt0000100")
	provider := &capturingMetadataProvider{response: &MetadataResult{
		HasMetadata: true, Title: "Wrong Film", Year: 2006,
		ProviderIDs: map[string]string{"tmdb": "100", "imdb": "tt0000100"},
	}}

	result, err := h.service.ProcessWithProviders(context.Background(), ProcessRequest{
		ContentID:   contentID,
		ProviderIDs: map[string]string{"tmdb": "100"},
		Language:    "en",
		Mode:        ModeIdentify,
	}, []Provider{provider})
	if err != nil {
		t.Fatalf("ProcessWithProviders: %v", err)
	}
	if result == nil || result.ContentID != contentID {
		t.Fatalf("result = %#v, want content id %s preserved", result, contentID)
	}
	assertIdentityIDs(t, h, providerRepo, contentID, "100", "tt0000100")
}

// An item that only has the wrong film's IMDb ID, identified by a TMDB ID,
// drops that IMDb ID: the admin named the item's identity.
func TestProcess_IdentifyByTMDBDropsStoredIMDbOnlyMatch(t *testing.T) {
	const contentID = "movie:imdb:tt0000100"
	h := newTestHarness()
	providerRepo := seedMovieIdentity(t, h, contentID, "", "tt0000100")
	provider := &capturingMetadataProvider{response: &MetadataResult{
		HasMetadata: true, Title: "Right Film", Year: 2015,
		ProviderIDs: map[string]string{"tmdb": "200"},
	}}

	if _, err := h.service.ProcessWithProviders(context.Background(), ProcessRequest{
		ContentID:   contentID,
		ProviderIDs: map[string]string{"tmdb": "200"},
		Language:    "en",
		Mode:        ModeIdentify,
	}, []Provider{provider}); err != nil {
		t.Fatalf("ProcessWithProviders: %v", err)
	}
	if got := provider.lastRequest().ProviderIDs["imdb"]; got != "" {
		t.Errorf("identify fetched with the stored imdb id %q", got)
	}
	assertIdentityIDs(t, h, providerRepo, contentID, "200", "")
}

// A corrected NFO <uniqueid> plus a manual refresh is the documented recovery
// path. The stored IDs from the wrong match must not survive it, or the next
// refresh without the NFO would restore the wrong film.
func TestManualRefresh_CorrectedNFOReplacesStoredIDs(t *testing.T) {
	const contentID = "movie:tmdb:100"
	h := newTestHarness()
	providerRepo := seedWrongMatch(t, h, contentID)
	nfo := &localHintStubProvider{
		hints:    map[string]string{"tmdb": "200"},
		metadata: &MetadataResult{HasMetadata: true, Title: "Right Film"},
	}
	remote := &remoteStubProvider{
		slug:     "tmdb",
		metadata: &MetadataResult{HasMetadata: true, Title: "Right Film", Year: 2015, ProviderIDs: map[string]string{"tmdb": "200"}},
	}

	result, err := h.service.ProcessWithProviders(context.Background(), ProcessRequest{
		ContentID: contentID,
		Language:  "en",
		Mode:      ModeManualRefresh,
	}, []Provider{nfo, remote})
	if err != nil {
		t.Fatalf("ProcessWithProviders: %v", err)
	}
	if result == nil || result.ContentID != contentID {
		t.Fatalf("result = %#v, want content id %s", result, contentID)
	}
	if got := remote.lastMetadataIDs()["imdb"]; got != "" {
		t.Errorf("manual refresh fetched with the wrong film's imdb id %q", got)
	}
	assertIdentityIDs(t, h, providerRepo, contentID, "200", "")
	assertHomeReleaseDatesKept(t, h, contentID, false)
}

// runNFOCorrection runs a manual refresh whose NFO names TMDB 200 and whose
// provider returns only that ID.
func runNFOCorrection(t *testing.T, h *testHarness, contentID string) *remoteStubProvider {
	t.Helper()
	nfo := &localHintStubProvider{
		hints:    map[string]string{"tmdb": "200"},
		metadata: &MetadataResult{HasMetadata: true, Title: "Right Film"},
	}
	remote := &remoteStubProvider{
		slug:     "tmdb",
		metadata: &MetadataResult{HasMetadata: true, Title: "Right Film", Year: 2015, ProviderIDs: map[string]string{"tmdb": "200"}},
	}
	if _, err := h.service.ProcessWithProviders(context.Background(), ProcessRequest{
		ContentID: contentID,
		Language:  "en",
		Mode:      ModeManualRefresh,
	}, []Provider{nfo, remote}); err != nil {
		t.Fatalf("ProcessWithProviders: %v", err)
	}
	return remote
}

// A TMDB ID stored only in the durable rows still counts as the item's match
// when a corrected NFO names a different one.
func TestManualRefresh_CorrectedNFOReplacesDurableOnlyIDs(t *testing.T) {
	const contentID = "movie:durable:100"
	h := newTestHarness()
	providerRepo := seedMovieIdentity(t, h, contentID, "100", "tt0000100")
	h.itemRepo.items[contentID].TmdbID = ""
	h.itemRepo.items[contentID].ImdbID = ""

	remote := runNFOCorrection(t, h, contentID)
	if got := remote.lastMetadataIDs()["imdb"]; got != "" {
		t.Errorf("manual refresh fetched with the wrong film's imdb id %q", got)
	}
	assertIdentityIDs(t, h, providerRepo, contentID, "200", "")
	assertHomeReleaseDatesKept(t, h, contentID, false)
}

func TestProcess_IdentifyReplacesDivergentStoredIDs(t *testing.T) {
	for _, chosenIMDb := range []string{"", "tt0000200"} {
		t.Run("chosen IMDb="+chosenIMDb, func(t *testing.T) {
			const contentID = "146000000000000100"
			h := newTestHarness()
			providerRepo := seedWrongMatch(t, h, contentID)
			providerRepo.set(contentID,
				&models.MediaItemProviderID{ContentID: contentID, ItemType: "movie", Provider: "tmdb", ProviderID: "100"},
				&models.MediaItemProviderID{ContentID: contentID, ItemType: "movie", Provider: "imdb", ProviderID: "tt0000200"})
			chosen := map[string]string{"tmdb": "200"}
			if chosenIMDb != "" {
				chosen["imdb"] = chosenIMDb
			}
			provider := &capturingMetadataProvider{response: &MetadataResult{
				HasMetadata: true, Title: "Right Film", ProviderIDs: map[string]string{"tmdb": "200"},
			}}
			if _, err := h.service.ProcessWithProviders(t.Context(), ProcessRequest{
				ContentID: contentID, ProviderIDs: chosen, Language: "en", Mode: ModeIdentify,
			}, []Provider{provider}); err != nil {
				t.Fatal(err)
			}
			if got := provider.lastRequest().ProviderIDs["imdb"]; got != chosenIMDb {
				t.Errorf("requested IMDb = %q, want %q", got, chosenIMDb)
			}
			assertIdentityIDs(t, h, providerRepo, contentID, "200", chosenIMDb)
		})
	}
}

// A malformed legacy ID from the wrong match is rejected as it is stored, so
// the merge can't restore it after a correction.
func TestRejectIdentityProviderIDsIncludesMalformedStoredValues(t *testing.T) {
	rejected := make(providerIDValueSet)
	rejectIdentityProviderIDs(rejected, map[string]string{"tmdb": "200"},
		map[string]string{"TMDB": "100", "imdb": "nm0000100"})

	stored := map[string]string{"tmdb": "100", "imdb": "nm0000100"}
	suppressProviderIDValues(stored, rejected)
	if len(stored) != 0 {
		t.Fatalf("stored IDs after suppression = %#v, want the malformed IMDb value rejected too", stored)
	}
}

// runIdentify applies an Identify to tmdb, whose provider returns only a title
// and that ID.
func runIdentify(t *testing.T, h *testHarness, contentID, tmdb, language string) {
	t.Helper()
	provider := &capturingMetadataProvider{response: &MetadataResult{
		HasMetadata: true, Title: "A Film", ProviderIDs: map[string]string{"tmdb": tmdb},
	}}
	if _, err := h.service.ProcessWithProviders(t.Context(), ProcessRequest{
		ContentID: contentID, ProviderIDs: map[string]string{"tmdb": tmdb}, Language: language, Mode: ModeIdentify,
	}, []Provider{provider}); err != nil {
		t.Fatalf("ProcessWithProviders: %v", err)
	}
}

// seedDescribedWrongMatch gives the wrong-match movie a value in every field a
// provider supplies, each of which the providers in these tests never send.
func seedDescribedWrongMatch(t *testing.T, h *testHarness, contentID string, locked ...MetadataField) {
	t.Helper()
	seedWrongMatch(t, h, contentID)
	item := h.itemRepo.items[contentID]
	imdbRating, tmdbRating, rtRating := 7.5, 7.1, 80
	advisoryAge, seasonCount := 16, 3
	date, airTime, airTimezone := "2006-01-01", "20:00", "UTC"
	item.SortTitle, item.OriginalTitle, item.Overview, item.Tagline = "Wrong Sort", "Wrong Original", "Wrong overview.", "Wrong tagline."
	item.Runtime, item.ContentRating = 90, "TV-MA"
	item.AdvisoryAge, item.AdvisorySource = &advisoryAge, AdvisorySourceCommonSense
	item.RatingIMDB, item.RatingTMDB, item.RatingRTCritic, item.RatingRTAudience = &imdbRating, &tmdbRating, &rtRating, &rtRating
	item.ReleaseDate, item.FirstAirDate, item.LastAirDate = &date, &date, &date
	item.OriginalLanguage, item.ShowStatus, item.SeasonCount = "fr", "ended", &seasonCount
	item.AirTime, item.AirTimezone = &airTime, &airTimezone
	item.Genres, item.Studios, item.Networks = []string{"Wrong Genre"}, []string{"Wrong Studio"}, []string{"Wrong Network"}
	item.Countries, item.Keywords = []string{"fr"}, []string{"wrong"}
	item.LockedFields = lockFields(locked...)
}

// describedFieldsKept names the seeded fields still holding a value.
func describedFieldsKept(item *models.MediaItem) []string {
	var kept []string
	for _, field := range []struct {
		name    string
		present bool
	}{
		{"sort title", item.SortTitle == "Wrong Sort"},
		{"original title", item.OriginalTitle != ""},
		{"overview", item.Overview != ""},
		{"tagline", item.Tagline != ""},
		{"runtime", item.Runtime != 0},
		{"content rating", item.ContentRating != ""},
		{"advisory", item.AdvisoryAge != nil || item.AdvisorySource != ""},
		{"ratings", item.RatingIMDB != nil || item.RatingTMDB != nil || item.RatingRTCritic != nil || item.RatingRTAudience != nil},
		{"release date", item.ReleaseDate != nil},
		{"air dates", item.FirstAirDate != nil || item.LastAirDate != nil},
		{"original language", item.OriginalLanguage != ""},
		{"show status", item.ShowStatus != ""},
		{"season count", item.SeasonCount != nil},
		{"air schedule", item.AirTime != nil || item.AirTimezone != nil},
		{"genres", len(item.Genres) > 0},
		{"studios", len(item.Studios) > 0 || len(item.Networks) > 0},
		{"tags", len(item.Countries) > 0 || len(item.Keywords) > 0},
	} {
		if field.present {
			kept = append(kept, field.name)
		}
	}
	return kept
}

// A correction names a different title, so a value the new match lacks must not
// stay behind from the wrong one (#3363). Locks still hold, and a refresh or a
// confirmed match can't tell a missing value from an unsent one, so they keep
// what is stored.
func TestCorrectionClearsWhatTheNewMatchLacks(t *testing.T) {
	const contentID = "146000000000000100"
	for _, tc := range []struct {
		name     string
		locked   []MetadataField
		run      func(*testing.T, *testHarness)
		keepsAll bool
		wantKept []string
	}{
		{name: "identify correction", run: func(t *testing.T, h *testHarness) {
			t.Helper()
			runIdentify(t, h, contentID, "200", "en")
		}},
		{name: "corrected NFO on a manual refresh", run: func(t *testing.T, h *testHarness) {
			t.Helper()
			runNFOCorrection(t, h, contentID)
		}},
		{
			name:   "locks hold through a correction",
			locked: []MetadataField{FieldOverview, FieldContentRating, FieldGenres},
			run: func(t *testing.T, h *testHarness) {
				t.Helper()
				runIdentify(t, h, contentID, "200", "en")
			},
			wantKept: []string{"overview", "tagline", "content rating", "genres"},
		},
		{name: "a confirmed match keeps stored values", keepsAll: true, run: func(t *testing.T, h *testHarness) {
			t.Helper()
			runIdentify(t, h, contentID, "100", "en")
		}},
		{name: "a manual refresh keeps stored values", keepsAll: true, run: func(t *testing.T, h *testHarness) {
			t.Helper()
			provider := &capturingMetadataProvider{response: &MetadataResult{
				HasMetadata: true, Title: "Wrong Film", ProviderIDs: map[string]string{"tmdb": "100"},
			}}
			if _, err := h.service.ProcessWithProviders(t.Context(), ProcessRequest{
				ContentID: contentID, Language: "en", Mode: ModeManualRefresh,
			}, []Provider{provider}); err != nil {
				t.Fatalf("ProcessWithProviders: %v", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHarness()
			seedDescribedWrongMatch(t, h, contentID, tc.locked...)
			want := tc.wantKept
			if tc.keepsAll {
				want = describedFieldsKept(h.itemRepo.items[contentID])
			}
			tc.run(t, h)
			item, err := h.itemRepo.GetByID(t.Context(), contentID)
			if err != nil {
				t.Fatalf("load item: %v", err)
			}
			if got := describedFieldsKept(item); !slices.Equal(got, want) {
				t.Errorf("fields kept = %v, want %v", got, want)
			}
		})
	}
}

// A correction drops the previous title's artwork where the new match has
// none, cached or not, so the item page shows no logo instead of the wrong
// show's. A locked slot and art from the item's own folder stay, and artwork the
// new match sends applies.
func TestCorrectionClearsArtworkTheNewMatchLacks(t *testing.T) {
	const (
		contentID = "146000000000000100"
		oldLogo   = "tmdb://logo/old.png"
		sidecar   = "file:///media/Film/poster.jpg"
	)
	for _, tc := range []struct {
		name     string
		cacheOn  bool
		logoPath string
		noSource bool // a row cached before sources were recorded
		locked   []MetadataField
		newLogo  string // in the new match's metadata response
		language string
		wantLogo string
	}{
		{name: "cached logo, caching on", cacheOn: true, logoPath: "tmdb/movie/100/logo/original.webp"},
		{name: "cached logo, caching off", logoPath: "tmdb/movie/100/logo/original.webp"},
		{name: "provider logo, caching on", cacheOn: true, logoPath: oldLogo},
		{name: "provider logo, caching off", logoPath: oldLogo},
		{name: "cached logo with no recorded source", cacheOn: true, logoPath: "tmdb/movie/100/logo/original.webp", noSource: true},
		{name: "library logo with no recorded source stays", cacheOn: true, logoPath: "local/movie/146000000000000100/ab12/logo/original.webp", noSource: true, wantLogo: "local/movie/146000000000000100/ab12/logo/original.webp"},
		{name: "locked logo stays", cacheOn: true, logoPath: oldLogo, locked: []MetadataField{FieldLogo}, wantLogo: oldLogo},
		{name: "new match's logo applies", cacheOn: true, logoPath: oldLogo, newLogo: "tmdb://logo/new.png", wantLogo: "tmdb://logo/new.png"},
		// A write in another language picks no base row artwork: the
		// Identify's pass in the item's own language does (see
		// TestFolderIdentifyWritesTheItemsLanguageFirst).
		{name: "a write in another language leaves the base row's artwork", cacheOn: true, logoPath: oldLogo, language: "fr", wantLogo: oldLogo},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHarness()
			h.service.autoCacheImages.Store(tc.cacheOn)
			seedWrongMatch(t, h, contentID)
			item := h.itemRepo.items[contentID]
			item.LogoPath, item.LogoSourcePath = tc.logoPath, oldLogo
			if tc.noSource {
				item.LogoSourcePath = ""
			}
			// The folder's own poster, still waiting for its cache job.
			item.PosterSourcePath = sidecar
			item.LockedFields = lockFields(tc.locked...)
			item.DefaultMetadataLanguage = "en"
			language := tc.language
			if language == "" {
				language = "en"
			}
			provider := &imageArtProvider{slug: "capture", metadata: &MetadataResult{
				HasMetadata: true, Title: "A Film", ProviderIDs: map[string]string{"tmdb": "200"}, LogoPath: tc.newLogo,
			}}
			if _, err := h.service.ProcessWithProviders(t.Context(), ProcessRequest{
				ContentID: contentID, ProviderIDs: map[string]string{"tmdb": "200"}, Language: language, Mode: ModeIdentify,
			}, []Provider{provider}); err != nil {
				t.Fatalf("ProcessWithProviders: %v", err)
			}
			got, err := h.itemRepo.GetByID(t.Context(), contentID)
			if err != nil {
				t.Fatalf("load item: %v", err)
			}
			if got.LogoPath != tc.wantLogo {
				t.Errorf("logo_path = %q, want %q", got.LogoPath, tc.wantLogo)
			}
			if tc.wantLogo == "" && got.LogoSourcePath != "" {
				t.Errorf("logo_source_path = %q, want empty", got.LogoSourcePath)
			}
			if tc.language == "" && got.PosterSourcePath != sidecar {
				t.Errorf("poster_source_path = %q, want the folder's %q", got.PosterSourcePath, sidecar)
			}
		})
	}
}

// A correction to a title with no listed credits drops the wrong title's, except
// a group a lock holds. A confirmed match leaves them alone.
func TestCorrectionClearsCreditsTheNewMatchLacks(t *testing.T) {
	const contentID = "146000000000000100"
	cast, crew := actor("Wrong Actor", "Lead"), crewMember("Wrong Director", models.PersonKindDirector)
	stored := []models.ItemPerson{cast, crew}
	for _, tc := range []struct {
		name         string
		tmdb         string
		locked       []MetadataField
		stored       []models.ItemPerson
		wantReplaced bool
		wantPeople   []string
	}{
		{name: "no lock", tmdb: "200", stored: stored, wantReplaced: true},
		{name: "cast lock", tmdb: "200", locked: []MetadataField{FieldCast}, stored: stored, wantReplaced: true, wantPeople: []string{"Wrong Actor"}},
		{name: "crew lock", tmdb: "200", locked: []MetadataField{FieldCrew}, stored: stored, wantReplaced: true, wantPeople: []string{"Wrong Director"}},
		{name: "a lock on an empty group", tmdb: "200", locked: []MetadataField{FieldCrew}, stored: []models.ItemPerson{cast}, wantReplaced: true},
		{name: "both locked", tmdb: "200", locked: []MetadataField{FieldCast, FieldCrew}, stored: stored},
		{name: "confirmed match", tmdb: "100", stored: stored},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, repo := newLocalPipelineHarness()
			h.service.personRepo = stubPersonRepo{ids: []int64{1, 2}}
			seedDescribedWrongMatch(t, h, contentID, tc.locked...)
			repo.people[contentID] = tc.stored
			runIdentify(t, h, contentID, tc.tmdb, "en")
			people, replaced := h.itemRepo.replacedPeople[contentID]
			if replaced != tc.wantReplaced {
				t.Fatalf("ReplacePeople called = %v, want %v", replaced, tc.wantReplaced)
			}
			if got := personNames(people); len(got)+len(tc.wantPeople) > 0 && !slices.Equal(got, tc.wantPeople) {
				t.Errorf("people = %v, want %v", got, tc.wantPeople)
			}
		})
	}
}

// Localization rows hold the wrong title's text too, and the serving layer
// prefers them over the base row. A correction empties them in every language,
// whichever one the write fetched, so each falls back or takes the new match's
// text. A lock keeps its field, and a confirmed match keeps the rows.
func TestCorrectionClearsLocalizedTextTheNewMatchLacks(t *testing.T) {
	const contentID = "146000000000000100"
	for _, tc := range []struct {
		name        string
		language    string
		tmdb        string
		locked      []MetadataField
		wantTitle   string
		wantTagline string
	}{
		{name: "another language's row", language: "en", tmdb: "200"},
		{name: "the fetched language's row", language: "fr", tmdb: "200", wantTitle: "A Film"},
		{name: "locks keep their fields", language: "en", tmdb: "200", locked: []MetadataField{FieldName, FieldOverview},
			wantTitle: "Mauvais Film", wantTagline: "Mauvaise accroche."},
		{name: "a confirmed match keeps the row", language: "en", tmdb: "100",
			wantTitle: "Mauvais Film", wantTagline: "Mauvaise accroche."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHarness()
			seedDescribedWrongMatch(t, h, contentID, tc.locked...)
			h.itemRepo.items[contentID].DefaultMetadataLanguage = "en"
			locs := newFakeItemLocalizationRepo()
			h.service.itemLocalizationRepo = locs
			locs.rows[contentID+"/fr"] = &models.MediaItemLocalization{
				ContentID: contentID, Language: "fr", Title: "Mauvais Film", Overview: "Mauvais résumé.", Tagline: "Mauvaise accroche.",
			}
			runIdentify(t, h, contentID, tc.tmdb, tc.language)
			row := locs.rows[contentID+"/fr"]
			if row.Title != tc.wantTitle || row.Tagline != tc.wantTagline {
				t.Errorf("fr row title=%q tagline=%q, want %q and %q", row.Title, row.Tagline, tc.wantTitle, tc.wantTagline)
			}
		})
	}
}

// A correction that can't clear what the new match lacks fails before it stores
// the new identity, so retrying is still a correction and clears it.
func TestCorrectionFailingToClearCanBeRetried(t *testing.T) {
	const contentID = "146000000000000100"
	cleared := errors.New("connection lost")
	type failures struct {
		h    *testHarness
		repo *localPipelineItemRepo
		locs *fakeItemLocalizationRepo
	}
	for _, tc := range []struct {
		name   string
		locked []MetadataField
		fail   func(failures, error)
	}{
		{name: "localized text", fail: func(f failures, err error) { f.locs.clearErr = err }},
		{name: "credits", fail: func(f failures, err error) { f.h.itemRepo.replacePeopleErr = err }},
		// With one group locked, the stored credits must be read to drop the other.
		{name: "credit read", locked: []MetadataField{FieldCast}, fail: func(f failures, err error) { f.repo.peopleErr = err }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, repo := newLocalPipelineHarness()
			h.service.personRepo = stubPersonRepo{ids: []int64{1, 2}}
			seedDescribedWrongMatch(t, h, contentID, tc.locked...)
			repo.people[contentID] = []models.ItemPerson{actor("Wrong Actor", "Lead"), crewMember("Wrong Director", models.PersonKindDirector)}
			locs := newFakeItemLocalizationRepo()
			h.service.itemLocalizationRepo = locs
			locs.rows[contentID+"/fr"] = &models.MediaItemLocalization{ContentID: contentID, Language: "fr", Tagline: "Mauvaise accroche."}
			provider := &capturingMetadataProvider{response: &MetadataResult{
				HasMetadata: true, Title: "A Film", ProviderIDs: map[string]string{"tmdb": "200"},
			}}
			request := ProcessRequest{ContentID: contentID, ProviderIDs: map[string]string{"tmdb": "200"}, Language: "en", Mode: ModeIdentify}

			f := failures{h: h, repo: repo, locs: locs}
			tc.fail(f, cleared)
			if _, err := h.service.ProcessWithProviders(t.Context(), request, []Provider{provider}); !errors.Is(err, cleared) {
				t.Fatalf("ProcessWithProviders = %v, want the clear's error", err)
			}
			if got := h.itemRepo.items[contentID].TmdbID; got != "100" {
				t.Fatalf("stored tmdb id = %q, want the old match until the clear succeeds", got)
			}

			tc.fail(f, nil)
			if _, err := h.service.ProcessWithProviders(t.Context(), request, []Provider{provider}); err != nil {
				t.Fatalf("retry: %v", err)
			}
			if got := locs.rows[contentID+"/fr"].Tagline; got != "" {
				t.Errorf("fr tagline after the retry = %q, want it cleared", got)
			}
			people, replaced := h.itemRepo.replacedPeople[contentID]
			if !replaced {
				t.Error("retry did not clear the credits")
			}
			if slices.Contains(personNames(people), "Wrong Director") {
				t.Errorf("credits after the retry = %v, want the wrong title's crew gone", personNames(people))
			}
		})
	}
}

// The first ID both sides carry decides, in the series order TVDB, TMDB, IMDb,
// and a correction sharing no ID has nothing showing it is the same show.
func TestCorrectionNamesDifferentShow(t *testing.T) {
	for _, tc := range []struct {
		name             string
		stored, resolved map[string]string
		want             bool
	}{
		{"a corrected lower-priority id", map[string]string{"tvdb": "1", "imdb": "tt1"}, map[string]string{"tvdb": "1", "imdb": "tt2"}, false},
		{"a corrected anchor with the first shared id agreeing", map[string]string{"tvdb": "1", "tmdb": "2"}, map[string]string{"tvdb": "1", "tmdb": "3"}, false},
		{"a different first id despite a shared later one", map[string]string{"tvdb": "1", "tmdb": "2"}, map[string]string{"tvdb": "9", "tmdb": "2"}, true},
		{"the same show by another provider's id", map[string]string{"tvdb": "1"}, map[string]string{"tvdb": "1", "tmdb": "2"}, false},
		{"no shared id", map[string]string{"tvdb": "1"}, map[string]string{"tmdb": "2"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := correctionNamesDifferentShow("series", tc.stored, tc.resolved); got != tc.want {
				t.Errorf("correctionNamesDifferentShow = %v, want %v", got, tc.want)
			}
		})
	}
}

// A league Sportarr matched carries only its sportarr ID, so an Identify to a
// numbered TVDB show names no trusted ID to differ from and is no correction.
// The date labels belong to the old match all the same and must go.
func TestIdentifyDropsEpisodeLabelsTheNewMatchLacks(t *testing.T) {
	h := newTestHarness()
	const contentID = "153160435388976946"
	if err := h.itemRepo.Upsert(context.Background(), &models.MediaItem{
		ContentID: contentID, Type: "series", Title: "NBA", Status: "matched",
		EpisodeLabels: models.EpisodeLabelsAirDate,
		Studios:       []string{}, Networks: []string{}, Countries: []string{}, Genres: []string{},
	}); err != nil {
		t.Fatalf("seed series: %v", err)
	}
	provider := &capturingMetadataProvider{response: &MetadataResult{
		HasMetadata: true, Title: "A Show", ProviderIDs: map[string]string{"tvdb": "81189"},
	}}
	if _, err := h.service.ProcessWithProviders(t.Context(), ProcessRequest{
		ContentID: contentID, ProviderIDs: map[string]string{"tvdb": "81189"}, Mode: ModeIdentify,
	}, []Provider{provider}); err != nil {
		t.Fatalf("ProcessWithProviders: %v", err)
	}
	if got := h.itemRepo.items[contentID].EpisodeLabels; got != "" {
		t.Fatalf("EpisodeLabels = %q after Identify to a numbered show, want empty", got)
	}
}

// An Identify from a library in another language writes the item's own
// language first, so the corrected base row gets the new match's artwork and
// text, then the library's language for its localization row.
func TestFolderIdentifyWritesTheItemsLanguageFirst(t *testing.T) {
	const contentID, folderID = "146000000000000100", 7
	for _, tc := range []struct {
		name   string
		mode   RefreshMode
		folder string
		want   []string
	}{
		{name: "identify in another language", mode: ModeIdentify, folder: "fr", want: []string{"en", "fr"}},
		{name: "identify in the item's language", mode: ModeIdentify, folder: "en", want: []string{"en"}},
		{name: "a manual refresh keeps the library's language", mode: ModeManualRefresh, folder: "fr", want: []string{"fr"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHarness()
			seedWrongMatch(t, h, contentID)
			h.itemRepo.items[contentID].DefaultMetadataLanguage = "en"
			h.service.folderRepo = &fakeMetadataFolderRepo{folders: map[int]*models.MediaFolder{
				folderID: {ID: folderID, Type: "movies", Enabled: true, MetadataLanguage: tc.folder},
			}}
			got, err := h.service.resolveProcessLanguages(t.Context(), ProcessRequest{ContentID: contentID, Mode: tc.mode}, folderID)
			if err != nil {
				t.Fatalf("resolveProcessLanguages: %v", err)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("languages = %v, want %v", got, tc.want)
			}
		})
	}
}

// requestRecordingProvider answers every metadata request with one movie and
// records the language and provider IDs of each request.
type requestRecordingProvider struct {
	mu       sync.Mutex
	requests []MetadataRequest
}

func (p *requestRecordingProvider) Slug() string       { return "capture" }
func (p *requestRecordingProvider) Name() string       { return "capture" }
func (p *requestRecordingProvider) ForTypes() []string { return []string{"movie"} }

func (p *requestRecordingProvider) GetMetadata(_ context.Context, req MetadataRequest) (*MetadataResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	req.ProviderIDs = maps.Clone(req.ProviderIDs)
	p.requests = append(p.requests, req)
	return &MetadataResult{HasMetadata: true, Title: "A Film", ProviderIDs: map[string]string{"tmdb": "200"}}, nil
}

// storingProviderIDRepo stores what ReplaceByContentID writes, so a later read
// sees it, as the database does.
type storingProviderIDRepo struct{ *fakeProviderIDRepo }

func (r storingProviderIDRepo) ReplaceByContentID(ctx context.Context, contentID string, providerIDs map[string]string) error {
	if err := r.fakeProviderIDRepo.ReplaceByContentID(ctx, contentID, providerIDs); err != nil {
		return err
	}
	var rows []*models.MediaItemProviderID
	for provider, id := range providerIDs {
		rows = append(rows, &models.MediaItemProviderID{ContentID: contentID, ItemType: "movie", Provider: provider, ProviderID: id})
	}
	r.set(contentID, rows...)
	return nil
}

// An Identify from a library in another language corrects the match in the
// item's language pass; the library's pass after it must fetch with the
// corrected IDs, not put the previous match's back.
func TestFolderIdentifyKeepsTheCorrectionInTheLibrarysPass(t *testing.T) {
	const contentID, folderID = "146000000000000100", 7
	h := newTestHarness()
	providerRepo := seedWrongMatch(t, h, contentID)
	h.service.providerIDRepo = storingProviderIDRepo{providerRepo}
	h.itemRepo.items[contentID].DefaultMetadataLanguage = "en"
	h.service.folderRepo = &fakeMetadataFolderRepo{folders: map[int]*models.MediaFolder{
		folderID: {ID: folderID, Type: "movies", Enabled: true, MetadataLanguage: "fr"},
	}}
	provider := &requestRecordingProvider{}
	h.service.chainCache = map[string]chainCacheEntry{}
	for _, level := range []string{"series", "movie"} {
		h.service.chainCache[chainCacheKeyForTest(folderID, level)] = chainCacheEntry{providers: []Provider{provider}, expiresAt: time.Now().Add(time.Hour)}
	}
	if _, err := h.service.Process(t.Context(), ProcessRequest{
		ContentID: contentID, ProviderIDs: map[string]string{"tmdb": "200"}, FolderID: "7", Mode: ModeIdentify,
	}); err != nil {
		t.Fatalf("Process: %v", err)
	}
	var languages []string
	for _, req := range provider.requests {
		languages = append(languages, req.Language)
		if req.ProviderIDs["imdb"] != "" {
			t.Errorf("%s pass fetched with the previous match's IMDb ID %q", req.Language, req.ProviderIDs["imdb"])
		}
	}
	if !slices.Equal(languages, []string{"en", "fr"}) {
		t.Errorf("fetched languages = %v, want [en fr]", languages)
	}
	assertIdentityIDs(t, h, providerRepo, contentID, "200", "")
}
