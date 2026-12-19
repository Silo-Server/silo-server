package metadata

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

func TestRefreshKeepsItemLocalizationProvenanceDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	fixture := newIdentifyLockFixture(pool)
	repo := catalog.NewMediaItemLocalizationRepository(pool)
	for _, tc := range []struct {
		name         string
		mode         RefreshMode
		providerText bool
		locked       bool
		interleaveAI bool
	}{
		{name: "scheduled without provider text", mode: ModeScheduledRefresh},
		{name: "manual without provider text", mode: ModeManualRefresh},
		{name: "scheduled with provider text", mode: ModeScheduledRefresh, providerText: true},
		{name: "manual with provider text", mode: ModeManualRefresh, providerText: true},
		{name: "locked text", mode: ModeManualRefresh, providerText: true, locked: true},
		{name: "scheduled with locked text", mode: ModeScheduledRefresh, providerText: true, locked: true},
		{name: "AI fills locked text after read", mode: ModeManualRefresh, providerText: true, locked: true, interleaveAI: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			id := "item-localization-" + time.Now().Format("20060102150405.000000000")
			t.Cleanup(func() {
				if _, err := pool.Exec(context.Background(), "DELETE FROM media_items WHERE content_id = $1", id); err != nil {
					t.Error(err)
				}
			})
			item := &models.MediaItem{ContentID: id, Type: "movie", Status: "matched", Title: "Movie",
				Overview: "English overview", Tagline: "English tagline", DefaultMetadataLanguage: "en"}
			if err := fixture.items.Upsert(ctx, item); err != nil {
				t.Fatal(err)
			}
			if tc.locked {
				lockedFields := []int{int(FieldOverview)}
				if err := fixture.items.UpdateMetadata(ctx, id, &catalog.MetadataUpdate{LockedFields: &lockedFields}); err != nil {
					t.Fatal(err)
				}
			}
			aiOverview, aiTagline := "Résumé IA", "Accroche IA"
			writeAI := func(ctx context.Context) error {
				return repo.UpsertAITranslation(ctx, id, "fr", &aiOverview, &aiTagline, item.Overview, item.Tagline, false)
			}
			fixture.service.itemLocalizationRepo = repo
			if tc.interleaveAI {
				if err := repo.Upsert(ctx, &models.MediaItemLocalization{ContentID: id, Language: "fr"}); err != nil {
					t.Fatal(err)
				}
				fixture.service.itemLocalizationRepo = &itemLocalizationAIInterleave{repo, writeAI}
			} else if err := writeAI(ctx); err != nil {
				t.Fatal(err)
			}
			fetched := &MetadataResult{HasMetadata: true, Title: "Film"}
			wantOverview, wantTagline, wantSource := aiOverview, aiTagline, models.LocalizationSourceAI
			if tc.providerText {
				fetched.Overview, fetched.Tagline = "Résumé fournisseur", "Accroche fournisseur"
				if !tc.locked {
					wantOverview, wantTagline, wantSource = fetched.Overview, fetched.Tagline, models.LocalizationSourceProvider
				}
			}
			if _, err := fixture.service.mergeAndPersist(ctx, ProcessRequest{ContentID: id, Mode: tc.mode, Language: "fr"},
				fetched, nil, nil, nil, "movie"); err != nil {
				t.Fatal(err)
			}
			got, err := repo.Get(ctx, id, "fr")
			if err != nil || got == nil {
				t.Fatalf("read refreshed localization: row=%+v, err=%v", got, err)
			}
			if got.Overview != wantOverview || got.OverviewSource != wantSource ||
				got.Tagline != wantTagline || got.TaglineSource != wantSource {
				t.Errorf("overview = %q (%s), tagline = %q (%s), want %q (%s) and %q (%s)",
					got.Overview, got.OverviewSource, got.Tagline, got.TaglineSource, wantOverview, wantSource, wantTagline, wantSource)
			}
		})
	}
}

type itemLocalizationAIInterleave struct {
	*catalog.MediaItemLocalizationRepository
	writeAI func(context.Context) error
}

func (r *itemLocalizationAIInterleave) Get(ctx context.Context, contentID, language string) (*models.MediaItemLocalization, error) {
	row, err := r.MediaItemLocalizationRepository.Get(ctx, contentID, language)
	if err != nil {
		return nil, err
	}
	if row == nil || row.Overview != "" || row.Tagline != "" {
		return nil, errors.New("expected refresh to read empty localized text")
	}
	// The refresh gets the original snapshot, but the AI job commits before its upsert.
	return row, r.writeAI(ctx)
}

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

func (r *fakeItemLocalizationRepo) UpsertForIdentity(_ context.Context, loc *models.MediaItemLocalization, _ catalog.ItemIdentity, _ bool) (bool, error) {
	cp := *loc
	r.rows[loc.ContentID+"/"+loc.Language] = &cp
	return true, nil
}

func (r *fakeItemLocalizationRepo) ClearMatchText(_ context.Context, contentID string, keepTitle, keepText bool) error {
	if r.clearErr != nil {
		return r.clearErr
	}
	for _, row := range r.rows {
		if row.ContentID != contentID {
			continue
		}
		if !keepTitle {
			row.Title, row.SortTitle = "", ""
		}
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

// A localization row an earlier release filled with a copy of the canonical
// text is repaired by a refresh in either merge mode. With no translation from
// the provider, the copied overview goes out empty so the upsert clears it.
func TestRefreshRepairsLocalizationHoldingCanonicalCopy(t *testing.T) {
	for _, mode := range []RefreshMode{ModeScheduledRefresh, ModeManualRefresh} {
		for _, translated := range []bool{true, false} {
			h, locs := sharedItemHarness(t, "en", "The Show", "An English overview.", "English tagline")
			locs.rows["series-shared/fr"] = &models.MediaItemLocalization{
				ContentID: "series-shared", Language: "fr",
				Title: "The Show", SortTitle: "Show, The", Overview: "An English overview.", Tagline: "English tagline",
				OverviewSource: models.LocalizationSourceProvider, TaglineSource: models.LocalizationSourceProvider,
			}
			fetched := MetadataResult{Title: "La Série"}
			if translated {
				fetched.Overview, fetched.Tagline = "Un résumé en français.", "Accroche"
			}
			refreshShared(t, h, mode, "fr", &fetched)

			loc := locs.rows["series-shared/fr"]
			// The copied sort title goes too; "La Série" derives none of its own.
			if loc.Title != "La Série" || loc.SortTitle != "" || loc.Overview != fetched.Overview || loc.Tagline != fetched.Tagline {
				t.Errorf("mode %d translated=%v: localization = %q/%q/%q/%q, want %q/%q/%q/%q", mode, translated,
					loc.Title, loc.SortTitle, loc.Overview, loc.Tagline, "La Série", "", fetched.Overview, fetched.Tagline)
			}
		}
	}
}

// Provider and manual text can be carried forward. AI text is omitted from
// the provider write so the repository can keep it with its original source.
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
		if loc.Overview != "Résumé fournisseur." || loc.Tagline != "" {
			t.Errorf("mode %d: provider write = %q/%q, want the stored provider overview and no tagline", mode, loc.Overview, loc.Tagline)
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

// A fallback title is the original title, not a translation: the copied
// canonical title is cleared and the row falls back to the base title rather
// than showing the original-script one.
func TestLocalizationIgnoresFallbackTitle(t *testing.T) {
	for _, mode := range []RefreshMode{ModeScheduledRefresh, ModeManualRefresh} {
		h, locs := sharedItemHarness(t, "en", "Spirited Away", "An English overview.", "")
		locs.rows["series-shared/fr"] = &models.MediaItemLocalization{
			ContentID: "series-shared", Language: "fr", Title: "Spirited Away",
			Overview: "An English overview.", OverviewSource: models.LocalizationSourceProvider,
		}
		refreshShared(t, h, mode, "fr", &MetadataResult{
			Title: "千と千尋の神隠し", TitleIsFallback: true, Overview: "Un résumé en français.",
		})
		loc := locs.rows["series-shared/fr"]
		if loc.Title != "" || loc.Overview != "Un résumé en français." {
			t.Errorf("mode %d: localization = %q/%q, want no title and the French overview", mode, loc.Title, loc.Overview)
		}

		// A real stored translation stays when the refresh only has a fallback.
		locs.rows["series-shared/fr"].Title = "Le Voyage de Chihiro"
		refreshShared(t, h, mode, "fr", &MetadataResult{Title: "千と千尋の神隠し", TitleIsFallback: true})
		if got := locs.rows["series-shared/fr"].Title; got != "Le Voyage de Chihiro" {
			t.Errorf("mode %d: title = %q, want the stored translation kept", mode, got)
		}
	}
}

// With a fallback language on, text a provider marks as another language is
// no translation: the second library's localization row stays empty and shows
// the base text, and AI translation still sees it as missing. With the
// fallback off the original language is wanted and the row keeps it.
func TestLocalizationDropsTextInAnotherLanguage(t *testing.T) {
	for _, fallback := range []string{"en", ""} {
		for _, mode := range []RefreshMode{ModeScheduledRefresh, ModeManualRefresh} {
			h, locs := sharedItemHarness(t, "en", "Mob Psycho 100", "An English overview.", "")
			h.service.SetFallbackLanguage(fallback)
			refreshShared(t, h, mode, "ru", &MetadataResult{
				Title: "Моб Психо 100", Overview: "日本語のあらすじ", OverviewLanguage: "ja", Tagline: "日本語",
			})
			wantOverview := ""
			if fallback == "" {
				wantOverview = "日本語のあらすじ"
			}
			loc := locs.rows["series-shared/ru"]
			if loc == nil || loc.Title != "Моб Психо 100" || loc.Overview != wantOverview {
				t.Errorf("fallback %q mode %d: localization = %+v, want the Russian title and overview %q", fallback, mode, loc, wantOverview)
			}

			// A title marked as another language is no translation either.
			refreshShared(t, h, mode, "ru", &MetadataResult{Title: "モブサイコ100", TitleLanguage: "ja"})
			wantTitle := "Моб Психо 100"
			if fallback == "" && mode == ModeManualRefresh {
				wantTitle = "モブサイコ100"
			}
			if got := locs.rows["series-shared/ru"].Title; got != wantTitle {
				t.Errorf("fallback %q mode %d: title = %q, want %q", fallback, mode, got, wantTitle)
			}
		}
	}
}

// A fill-empty pass that could not read the NFO keeps the stored values the
// NFO set, even where they match the canonical ones: remote text must not
// replace them while the sidecar is unreadable.
func TestLocalizationKeepsNFOTextWhenSidecarUnreadable(t *testing.T) {
	h, locs := sharedItemHarness(t, "en", "Curated Title", "Curated overview.", "")
	locs.rows["series-shared/fr"] = &models.MediaItemLocalization{
		ContentID: "series-shared", Language: "fr", Title: "Curated Title",
		Overview: "Curated overview.", OverviewSource: models.LocalizationSourceProvider,
	}
	ctx := withLocalMetadataUnreadable(context.Background(), localArtworkItem)
	fetched := &MetadataResult{Title: "La Série", Overview: "Un résumé en français.", HasMetadata: true, Year: 2008, ProviderIDs: map[string]string{}}
	if _, err := h.service.mergeAndPersist(ctx, ProcessRequest{ContentID: "series-shared", Mode: ModeScheduledRefresh, Language: "fr"},
		fetched, nil, nil, nil, "series"); err != nil {
		t.Fatalf("mergeAndPersist: %v", err)
	}
	if loc := locs.rows["series-shared/fr"]; loc.Title != "Curated Title" || loc.Overview != "Curated overview." {
		t.Errorf("localization = %q/%q, want the stored NFO values kept", loc.Title, loc.Overview)
	}
}
