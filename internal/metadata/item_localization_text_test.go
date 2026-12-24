package metadata

import (
	"context"
	"maps"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// fakeItemLocalizationRepo records the rows a refresh upserts. It stores them
// as written; the provenance rules of the real upsert are covered in catalog.
type fakeItemLocalizationRepo struct {
	rows     map[string]*models.MediaItemLocalization
	clearErr error
}

func newFakeItemLocalizationRepo() *fakeItemLocalizationRepo {
	return &fakeItemLocalizationRepo{rows: map[string]*models.MediaItemLocalization{}}
}

func (r *fakeItemLocalizationRepo) Get(_ context.Context, contentID, language string) (*models.MediaItemLocalization, error) {
	row, ok := r.rows[contentID+"/"+language]
	if !ok {
		return nil, nil
	}
	cp := *row
	return &cp, nil
}

func (r *fakeItemLocalizationRepo) UpsertForIdentity(_ context.Context, loc *models.MediaItemLocalization, _ catalog.ItemIdentity) (bool, error) {
	cp := *loc
	// Like the real upsert, an empty field keeps an AI translation.
	if stored := r.rows[loc.ContentID+"/"+loc.Language]; stored != nil {
		if cp.Overview == "" && stored.OverviewSource == models.LocalizationSourceAI {
			cp.Overview = stored.Overview
		}
		if cp.Tagline == "" && stored.TaglineSource == models.LocalizationSourceAI {
			cp.Tagline = stored.Tagline
		}
	}
	r.rows[loc.ContentID+"/"+loc.Language] = &cp
	return true, nil
}

func (r *fakeItemLocalizationRepo) UpsertTitlesForIdentity(_ context.Context, contentID string, titles []catalog.LocalizedTitle, _ catalog.ItemIdentity) error {
	for _, title := range titles {
		key := contentID + "/" + title.Language
		row := r.rows[key]
		if row == nil {
			row = &models.MediaItemLocalization{ContentID: contentID, Language: title.Language}
			r.rows[key] = row
		}
		if title.Replace || row.Title == "" {
			row.Title, row.SortTitle = title.Title, title.SortTitle
		}
	}
	return nil
}

func (r *fakeItemLocalizationRepo) UpsertDescriptionsForIdentity(_ context.Context, contentID string, descriptions []catalog.LocalizedDescription, _ catalog.ItemIdentity) error {
	for _, description := range descriptions {
		key := contentID + "/" + description.Language
		row := r.rows[key]
		if row == nil {
			row = &models.MediaItemLocalization{ContentID: contentID, Language: description.Language}
			r.rows[key] = row
		}
		if in := description.Overview; in.Sent && (in.Replace || row.Overview == "") {
			row.Overview, row.OverviewSource = in.Text, models.LocalizationSourceProvider
		}
		if in := description.Tagline; in.Sent && (in.Replace || row.Tagline == "") {
			row.Tagline, row.TaglineSource = in.Text, models.LocalizationSourceProvider
		}
	}
	return nil
}

func (r *fakeItemLocalizationRepo) ClearMatchText(_ context.Context, contentID string, keepText bool) error {
	if r.clearErr != nil {
		return r.clearErr
	}
	for _, row := range r.rows {
		if row.ContentID != contentID {
			continue
		}
		row.Title, row.SortTitle = "", ""
		if !keepText {
			row.Overview, row.Tagline = "", ""
		}
		row.PosterPath, row.PosterSourcePath, row.PosterThumbhash = "", "", ""
		row.BackdropPath, row.BackdropSourcePath, row.BackdropThumbhash = "", "", ""
		row.LogoPath, row.LogoSourcePath = "", ""
	}
	return nil
}

// sharedItemHarness stores an item matched in canonicalLanguage, as the first
// of two libraries in different languages leaves it.
func sharedItemHarness(t *testing.T, canonicalLanguage, title, overview, tagline string, locked ...MetadataField) (*testHarness, *fakeItemLocalizationRepo) {
	t.Helper()
	h := newTestHarness()
	locs := newFakeItemLocalizationRepo()
	h.service.itemLocalizationRepo = locs
	lockedFields := make([]int, len(locked))
	for i, field := range locked {
		lockedFields[i] = int(field)
	}
	if err := h.itemRepo.Upsert(context.Background(), &models.MediaItem{
		ContentID: "series-shared", Type: "series", Status: "matched",
		Title: title, Overview: overview, Tagline: tagline, Year: 2008,
		DefaultMetadataLanguage: canonicalLanguage, LockedFields: lockedFields,
		Studios: []string{}, Networks: []string{}, Countries: []string{}, Genres: []string{},
	}); err != nil {
		t.Fatal(err)
	}
	return h, locs
}

func refreshShared(t *testing.T, h *testHarness, mode RefreshMode, language string, fetched *MetadataResult) {
	t.Helper()
	fetched.HasMetadata = true
	fetched.Year = 2008
	fetched.ProviderIDs = map[string]string{}
	if _, err := h.service.mergeAndPersist(context.Background(), ProcessRequest{ContentID: "series-shared", Mode: mode, Language: language},
		fetched, nil, nil, nil, "series"); err != nil {
		t.Fatalf("mergeAndPersist: %v", err)
	}
}

// The second library to see a shared title stores its own language's provider
// text in the localization row and leaves the canonical item alone, whichever
// language was scanned first.
func TestSecondLibraryStoresItsOwnLanguageText(t *testing.T) {
	cases := []struct {
		name                 string
		canonical, requested string
		base, fetched        MetadataResult
	}{
		{
			name: "english first", canonical: "en", requested: "fr",
			base:    MetadataResult{Title: "The Show", Overview: "An English overview.", Tagline: "English tagline"},
			fetched: MetadataResult{Title: "La Série", Overview: "Un résumé en français.", Tagline: "Accroche"},
		},
		{
			name: "french first", canonical: "fr", requested: "en",
			base:    MetadataResult{Title: "La Série", Overview: "Un résumé en français.", Tagline: "Accroche"},
			fetched: MetadataResult{Title: "The Show", Overview: "An English overview.", Tagline: "English tagline"},
		},
	}
	for _, tc := range cases {
		for _, mode := range []RefreshMode{ModeInitialMatch, ModeScheduledRefresh, ModeManualRefresh} {
			h, locs := sharedItemHarness(t, tc.canonical, tc.base.Title, tc.base.Overview, tc.base.Tagline)
			fetched := tc.fetched
			refreshShared(t, h, mode, tc.requested, &fetched)

			loc := locs.rows["series-shared/"+tc.requested]
			if loc == nil {
				t.Fatalf("%s mode %d: no %s localization written", tc.name, mode, tc.requested)
			}
			if loc.Title != tc.fetched.Title || loc.Overview != tc.fetched.Overview || loc.Tagline != tc.fetched.Tagline {
				t.Errorf("%s mode %d: localization = %q/%q/%q, want the %s provider text",
					tc.name, mode, loc.Title, loc.Overview, loc.Tagline, tc.requested)
			}
			item, err := h.itemRepo.GetByID(context.Background(), "series-shared")
			if err != nil {
				t.Fatal(err)
			}
			if item.Title != tc.base.Title || item.Overview != tc.base.Overview || item.DefaultMetadataLanguage != tc.canonical {
				t.Errorf("%s mode %d: item = %q/%q/%s, want the canonical item unchanged",
					tc.name, mode, item.Title, item.Overview, item.DefaultMetadataLanguage)
			}
		}
	}
}

// A provider, AI, or manual translation is kept when a refresh brings no text
// for it, and a field lock keeps the canonical value in the localization row.
func TestLocalizationRefreshKeepsTranslationsAndLocks(t *testing.T) {
	for _, mode := range []RefreshMode{ModeScheduledRefresh, ModeManualRefresh} {
		h, locs := sharedItemHarness(t, "en", "The Show", "An English overview.", "English tagline")
		locs.rows["series-shared/fr"] = &models.MediaItemLocalization{
			ContentID: "series-shared", Language: "fr", Title: "La Série",
			Overview: "Résumé fournisseur.", OverviewSource: models.LocalizationSourceProvider,
			Tagline: "Accroche IA", TaglineSource: models.LocalizationSourceAI,
		}
		refreshShared(t, h, mode, "fr", &MetadataResult{Title: "La Série"})
		loc := locs.rows["series-shared/fr"]
		if loc.Overview != "Résumé fournisseur." || loc.Tagline != "Accroche IA" {
			t.Errorf("mode %d: localization = %q/%q, want the stored translations kept", mode, loc.Overview, loc.Tagline)
		}

		// Text in another language, which comes through with the fallback language
		// off, is no better than the translation.
		refreshShared(t, h, mode, "fr", &MetadataResult{Title: "La Série", Tagline: "日本語", OverviewLanguage: "ja", taglineLanguage: "ja"})
		if loc = locs.rows["series-shared/fr"]; loc.Tagline != "Accroche IA" {
			t.Errorf("mode %d: tagline = %q, want the AI translation over Japanese text", mode, loc.Tagline)
		}
		// Once the provider has the text, it takes the AI translation's place.
		refreshShared(t, h, mode, "fr", &MetadataResult{Title: "La Série", Tagline: "Accroche"})
		if loc = locs.rows["series-shared/fr"]; loc.Tagline != "Accroche" {
			t.Errorf("mode %d: tagline = %q, want the provider's over the AI translation", mode, loc.Tagline)
		}

		// Manual text equal to the canonical text is an admin's choice, not a
		// copy, so it is never cleared.
		manual := buildItemLocalizationRecord(&models.MediaItemLocalization{
			Overview: "An English overview.", OverviewSource: models.LocalizationSourceManual,
		}, "series-shared", "fr", "series", &MetadataResult{}, &MetadataResult{Overview: "An English overview."},
			nil, modeMergeMode(mode), "fr", "", false, true, false)
		if manual.Overview != "An English overview." {
			t.Errorf("mode %d: manual overview = %q, want it kept", mode, manual.Overview)
		}

		h, locs = sharedItemHarness(t, "en", "The Show", "An English overview.", "English tagline", FieldOverview)
		locs.rows["series-shared/fr"] = &models.MediaItemLocalization{
			ContentID: "series-shared", Language: "fr", Overview: "Traduction IA.", OverviewSource: models.LocalizationSourceAI,
		}
		refreshShared(t, h, mode, "fr", &MetadataResult{Title: "La Série", Overview: "Un résumé en français."})
		if loc = locs.rows["series-shared/fr"]; loc.Overview != "Traduction IA." {
			t.Errorf("mode %d: overview = %q, want the locked one's AI translation kept", mode, loc.Overview)
		}

		h, locs = sharedItemHarness(t, "en", "The Show", "An English overview.", "English tagline", FieldName, FieldOverview)
		refreshShared(t, h, mode, "fr", &MetadataResult{Title: "La Série", Overview: "Un résumé en français."})
		loc = locs.rows["series-shared/fr"]
		if loc.Title != "The Show" || loc.Overview != "An English overview." {
			t.Errorf("mode %d: locked localization = %q/%q, want the locked canonical values", mode, loc.Title, loc.Overview)
		}
	}
}

func modeMergeMode(mode RefreshMode) MergeMode {
	if mode == ModeManualRefresh {
		return MergeReplaceUnlocked
	}
	return MergeFillEmpty
}

// A refresh in the item's own language also stores the titles the providers
// sent in other languages. A library in one of those languages still sets its
// own title there, which an NFO can supply, and a later refresh elsewhere
// leaves that alone.
func TestRefreshStoresTitlesInOtherLanguages(t *testing.T) {
	h, locs := sharedItemHarness(t, "en", "The Show", "English overview.", "")
	h.libraryRepo.setMetadataLanguages("series-shared", []string{"en", "fr"}, nil)
	refresh := func(mode RefreshMode, language, title string) {
		t.Helper()
		// Through the fold, which is where two regions' shared title was lost.
		result := &MetadataResult{ProviderIDs: map[string]string{}}
		foldProviderResult(result, &MetadataResult{
			HasMetadata: true, Title: title, TitleLanguage: language, Overview: "Text.",
			LocalizedTitles: []TitleAlias{
				{Title: "La Série", Language: "fr-FR"}, {Title: "劇集", Language: "zh-CN"}, {Title: "劇集", Language: "zh-TW"},
			},
		}, language, "tmdb", false, nil)
		refreshShared(t, h, mode, language, result)
	}
	check := func(step string, want map[string]string) {
		t.Helper()
		for language, title := range want {
			row, err := locs.Get(t.Context(), "series-shared", language)
			if err != nil {
				t.Fatal(err)
			}
			if row == nil || row.Title != title {
				t.Errorf("%s: %s row = %+v, want the title %s", step, language, row, title)
			}
		}
	}
	refresh(ModeManualRefresh, "en", "The Show")
	if len(locs.rows) != 0 {
		t.Fatalf("rows with metadata.saved_languages empty = %v, want none", locs.rows)
	}
	h.service.SetSavedLanguages("de,zh-Hant")
	refresh(ModeManualRefresh, "en", "The Show")
	if len(locs.rows) != 1 {
		t.Fatalf("rows = %v, want only the chosen language the providers have", locs.rows)
	}
	h.service.SetSavedLanguages("all")
	refresh(ModeManualRefresh, "en", "The Show")
	check("English refresh", map[string]string{"fr": "La Série", "zh-Hans": "劇集", "zh-Hant": "劇集"})
	refresh(ModeInitialMatch, "fr", "Titre NFO")
	check("French library's match", map[string]string{"fr": "Titre NFO"})
	refresh(ModeManualRefresh, "en", "The Show")
	check("English refresh after it", map[string]string{"fr": "Titre NFO"})
	// Another French library, which has no NFO.
	refresh(ModeScheduledRefresh, "fr", "La Série")
	check("second French library's scheduled refresh", map[string]string{"fr": "Titre NFO"})
	// Every library reads French now, so the item's own title is the French one.
	h.libraryRepo.setMetadataLanguages("series-shared", []string{"fr"}, nil)
	if err := h.service.persistLocalizedTitles(t.Context(), &models.MediaItem{ContentID: "series-shared", DefaultMetadataLanguage: "fr"},
		[]TitleAlias{{Title: "La Série", Language: "fr-FR"}}, "fr", true); err != nil {
		t.Fatal(err)
	}
	check("item now in French", map[string]string{"fr": ""})
}

// Descriptions the providers sent are kept in the chosen languages. A library in such a language still sets its own, which an NFO
// can supply, and a later refresh elsewhere leaves that alone.
func TestRefreshStoresDescriptionsInSavedLanguages(t *testing.T) {
	h, locs := sharedItemHarness(t, "en", "The Show", "English overview.", "English tagline")
	h.libraryRepo.setMetadataLanguages("series-shared", []string{"en", "fr"}, nil)
	refresh := func(mode RefreshMode, language, overview, tagline string) {
		t.Helper()
		result := &MetadataResult{ProviderIDs: map[string]string{}}
		foldProviderResult(result, &MetadataResult{
			HasMetadata: true, Title: "The Show", TitleLanguage: language, OriginalLanguage: "ja", Overview: overview, Tagline: tagline,
			LocalizedDescriptions: []LocalizedDescription{
				{Overview: "English overview.", Language: "en-US"}, {Overview: "Résumé.", Tagline: "Accroche.", Language: "fr-FR"},
				{Overview: "Zusammenfassung.", Language: "de-DE"}, {Overview: "Resumo.", Language: "pt-PT"}, {Overview: "概要。", Language: "ja-JP"},
			},
		}, language, "tmdb", false, nil)
		refreshShared(t, h, mode, language, result)
	}
	check := func(step string, want map[string]string) {
		t.Helper()
		got := map[string]string{}
		for _, row := range locs.rows {
			if row.Overview != "" || row.Tagline != "" {
				got[row.Language] = row.Overview + "|" + row.Tagline
			}
		}
		if !maps.Equal(got, want) {
			t.Errorf("%s: descriptions = %v, want %v", step, got, want)
		}
	}
	refresh(ModeManualRefresh, "en", "English overview.", "English tagline")
	check("setting off", map[string]string{})
	h.service.SetSavedLanguages("en,fr,ja,pt-BR")
	refresh(ModeManualRefresh, "en", "English overview.", "English tagline")
	// Brazilian falls back to Portuguese.
	check("English refresh", map[string]string{"fr": "Résumé.|Accroche.", "pt-BR": "Resumo.|", "ja": "概要。|"})
	refresh(ModeInitialMatch, "fr", "Résumé NFO.", "Accroche NFO.")
	refresh(ModeManualRefresh, "en", "English overview.", "English tagline")
	check("French library's NFO", map[string]string{"fr": "Résumé NFO.|Accroche NFO.", "pt-BR": "Resumo.|", "ja": "概要。|"})
	h.service.SetSavedLanguages("all")
	refresh(ModeManualRefresh, "en", "English overview.", "English tagline")
	if row := locs.rows["series-shared/de"]; row == nil || row.Overview != "Zusammenfassung." {
		t.Errorf("German row with every language saved = %+v, want the provider's overview", row)
	}
}
