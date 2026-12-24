package metadata

import (
	"context"
	"errors"
	"slices"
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
	debts := newFakeRefreshDebtRepo()
	h.service.refreshDebtRepo = debts
	debts.debts[contentID] = &models.MetadataRefreshDebt{
		TargetType: RefreshTargetItem, ContentID: contentID, Priority: refreshDebtTerminalPriority,
		ReasonMask: RefreshDebtReasonCoreMetadataIncomplete, AttemptCount: refreshDebtFruitlessAttempts,
	}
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
	// The wrong film's refresh attempts don't park the right one.
	if delay := time.Until(debts.debts[contentID].NextRefreshAt).Round(time.Hour); delay != 24*time.Hour {
		t.Errorf("next refresh in %s after the new match, want a day", delay)
	}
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
		{name: "provider logo, caching off", logoPath: oldLogo},
		{name: "library logo with no recorded source stays", cacheOn: true, logoPath: "local/movie/146000000000000100/ab12/logo/original.webp", noSource: true, wantLogo: "local/movie/146000000000000100/ab12/logo/original.webp"},
		{name: "locked logo stays", cacheOn: true, logoPath: oldLogo, locked: []MetadataField{FieldLogo}, wantLogo: oldLogo},
		{name: "new match's logo applies", cacheOn: true, logoPath: oldLogo, newLogo: "tmdb://logo/new.png", wantLogo: "tmdb://logo/new.png"},
		// Only a write in the item's own language picks the base row's
		// artwork, so a correction in another language leaves it as stored,
		// sources included.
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
			if got.PosterSourcePath != sidecar {
				t.Errorf("poster_source_path = %q, want the folder's %q", got.PosterSourcePath, sidecar)
			}
			if tc.language != "" && got.LogoSourcePath != oldLogo {
				t.Errorf("logo_source_path = %q, want the stored %q", got.LogoSourcePath, oldLogo)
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
		{name: "cast lock", tmdb: "200", locked: []MetadataField{FieldCast}, stored: stored, wantReplaced: true, wantPeople: []string{"Wrong Actor"}},
		{name: "crew lock", tmdb: "200", locked: []MetadataField{FieldCrew}, stored: stored, wantReplaced: true, wantPeople: []string{"Wrong Director"}},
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
