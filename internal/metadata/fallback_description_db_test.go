package metadata

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata/translation"
	"github.com/Silo-Server/silo-server/internal/models"
)

type noDetailFiles struct{}

func (noDetailFiles) GetByContentID(context.Context, string) ([]*models.MediaFile, error) {
	return nil, nil
}

func (noDetailFiles) GetByEpisodeID(context.Context, string) ([]*models.MediaFile, error) {
	return nil, nil
}

type autoTranslateRequests chan [3]string

func (r autoTranslateRequests) AutoEnqueue(_ context.Context, targetType, contentID, language string) {
	r <- [3]string{targetType, contentID, language}
}

// A Slovak library whose provider has only English descriptions stores the
// English ones (#6155). They are still missing in Slovak: a Slovak viewer is
// offered the translation, the library translates them, and the translation
// shows next to the Slovak title. The provider's own Slovak text, and then an
// admin's, takes over from the translation.
func TestFallbackDescriptionIsTranslatedDB(t *testing.T) {
	const english, slovak, native, edited = "The harbor closes.", "AI: prístav sa zatvára.", "Prístav sa zatvára.", "Vlastný popis."
	ctx := t.Context()
	pool := chainBuiltinTestPool(t)
	f := newIdentifyLockFixture(pool)
	id := "fallback-description-" + time.Now().Format("150405.000000000")
	seasonID, episodeID := id+"-s1", id+"-s1e1"
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, id)
	})
	must := func(errs ...error) {
		t.Helper()
		if err := errors.Join(errs...); err != nil {
			t.Fatal(err)
		}
	}
	folder := insertTestFolder(t, pool, "series")
	must(
		f.items.Upsert(ctx, &models.MediaItem{ContentID: id, Type: "series", Status: "matched", Title: "Prístav", DefaultMetadataLanguage: "sk"}),
		f.seasons.Upsert(ctx, &models.Season{ContentID: seasonID, SeriesID: id, SeasonNumber: 1, DefaultMetadataLanguage: "sk", MetadataSource: "provider"}),
		f.episodes.Upsert(ctx, &models.Episode{ContentID: episodeID, SeriesID: id, SeasonID: seasonID, SeasonNumber: 1, EpisodeNumber: 1, DefaultMetadataLanguage: "sk", MetadataSource: "provider"}),
	)
	if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, id, folder); err != nil {
		t.Fatal(err)
	}

	provider := &languageTextProvider{slug: "tvdb", types: []string{"series"},
		items: map[string]*MetadataResult{
			"sk": {Title: "Prístav"},
			"en": {Title: "Harbor", Overview: english, Tagline: "Last boat out."},
		},
		seasons:  map[string][]SeasonResult{"sk": {{SeasonNumber: 1, Title: "Zima"}}, "en": {{SeasonNumber: 1, Title: "Winter", Overview: english}}},
		episodes: map[string][]EpisodeResult{"sk": {{SeasonNumber: 1, EpisodeNumber: 1, Title: "Búrka"}}, "en": {{SeasonNumber: 1, EpisodeNumber: 1, Title: "The Storm", Overview: english}}},
	}
	f.service.SetFallbackLanguage("en")
	refresh := func() {
		t.Helper()
		_, err := f.service.ProcessWithProviders(ctx, ProcessRequest{ContentID: id, Language: "sk", Mode: ModeManualRefresh}, []Provider{provider})
		must(err)
	}
	details := catalog.NewDetailService(f.items, f.episodes, f.seasons, catalog.NewPersonRepository(pool), noDetailFiles{})
	content := translation.NewPgRepository(pool)
	assertShown := func(step, language, overview, pending string, missing int) {
		t.Helper()
		for contentID, title := range map[string]string{id: "Prístav", seasonID: "Zima", episodeID: "Búrka"} {
			detail, err := details.GetItemDetail(ctx, contentID, catalog.AccessFilter{ProfilePreferredLanguage: language})
			must(err)
			if detail.Title != title || detail.Overview != overview || detail.PendingTranslationLanguage != pending {
				t.Errorf("%s: %s for %q = %q, %q, pending %q, want %q, %q, pending %q", step, contentID, language,
					detail.Title, detail.Overview, detail.PendingTranslationLanguage, title, overview, pending)
			}
		}
		count, err := content.CountMissingFields(ctx, id, "sk")
		must(err)
		listed, err := content.LibraryItemsMissing(ctx, folder, "sk")
		must(err)
		if count != missing || slices.Contains(listed, id) != (missing > 0) {
			t.Errorf("%s: %d fields missing in Slovak, library lists %v, want %d missing", step, count, listed, missing)
		}
	}

	refresh()
	assertShown("after the refresh", "sk", english, "sk", 4)
	assertShown("after the refresh", "en", english, "", 4)

	// The item is in the library's language, but its descriptions are not.
	_, err := pool.Exec(ctx, `UPDATE media_folders SET metadata_language = 'sk', auto_translate_metadata = true WHERE id = $1`, folder)
	must(err)
	requests := make(autoTranslateRequests, 1)
	f.service.SetAutoTranslator(requests)
	f.service.staticProviders = []Provider{provider}
	for contentID, target := range map[string]string{id: RefreshTargetItem, seasonID: RefreshTargetSeason, episodeID: RefreshTargetEpisode} {
		must(f.service.RefreshTargetForLibrary(ctx, target, contentID, folder))
		select {
		case got := <-requests:
			if got != [3]string{target, contentID, "sk"} {
				t.Errorf("%s refresh: automatic translation of %v, want %s into sk", target, got, contentID)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("the %s refresh asked for no automatic translation", target)
		}
	}

	must(
		catalog.NewMediaItemLocalizationRepository(pool).UpsertAITranslation(ctx, id, "sk", new(slovak), new("AI: posledná loď."), english, "Last boat out.", false),
		catalog.NewSeasonLocalizationRepository(pool).UpsertAIOverview(ctx, seasonID, "sk", slovak, english, false),
		catalog.NewEpisodeLocalizationRepository(pool).UpsertAIOverview(ctx, episodeID, "sk", slovak, english, false),
	)
	assertShown("once translated", "sk", slovak, "", 0)
	refresh()
	assertShown("refreshed again", "sk", slovak, "", 0)

	provider.items["sk"].Tagline = "Posledná loď."
	provider.items["sk"].Overview, provider.seasons["sk"][0].Overview, provider.episodes["sk"][0].Overview = native, native, native
	refresh()
	assertShown("with the provider's own Slovak text", "sk", native, "", 0)

	// Back to English text, which an admin then replaces.
	provider.items["sk"].Overview, provider.seasons["sk"][0].Overview, provider.episodes["sk"][0].Overview = "", "", ""
	refresh()
	edit := &catalog.MetadataUpdate{Overview: new(edited)}
	must(f.items.UpdateMetadata(ctx, id, edit), f.seasons.UpdateMetadata(ctx, seasonID, edit), f.episodes.UpdateMetadata(ctx, episodeID, edit))
	assertShown("with the admin's text", "sk", edited, "", 0)
}

// A season or episode refresh of a series shown in another order refreshes the
// whole series, whose translation request covers the target too. A second
// request would translate the same text twice.
func TestReorderedChildRefreshAsksForOneTranslationDB(t *testing.T) {
	ctx := t.Context()
	pool := chainBuiltinTestPool(t)
	f := newIdentifyLockFixture(pool)
	series, tvdbID, _ := insertRenumberTestSeries(t, pool, 740_000_000, "Reordered show")
	if err := f.providerIDs.ReplaceByContentID(ctx, series, map[string]string{"tvdb": tvdbID}); err != nil {
		t.Fatal(err)
	}
	episodeID := seedEpisodeRows(t, f, series, "a"+tvdbID)[0]
	episode, err := f.episodes.GetByID(ctx, episodeID)
	if err != nil {
		t.Fatal(err)
	}
	folder := insertTestFolder(t, pool, "series")
	for _, statement := range []string{
		`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`,
		`WITH ordered AS (INSERT INTO series_episode_orders (series_id, provider, order_id, layout) VALUES ($1, 'tvdb', 'dvd', 'seasons'))
			UPDATE media_folders SET metadata_language = 'en', auto_translate_metadata = true WHERE id = $2`,
	} {
		if _, err := pool.Exec(ctx, statement, series, folder); err != nil {
			t.Fatal(err)
		}
	}
	cacheSeriesChains(t, pool, f, series, &languageTextProvider{slug: "tvdb", types: []string{"series"},
		items:   map[string]*MetadataResult{"en": {Title: "Reordered show", ProviderIDs: map[string]string{"tvdb": tvdbID}}},
		seasons: map[string][]SeasonResult{"en": {{SeasonNumber: 1, Title: "Season 1"}}},
		episodes: map[string][]EpisodeResult{"en": {{SeasonNumber: 1, EpisodeNumber: 1, Title: "A",
			ProviderIDs: map[string]string{"tvdb": "a" + tvdbID}, DefaultSeasonNumber: intRef(1), DefaultEpisodeNumber: intRef(1)}}},
	})
	requests := make(autoTranslateRequests, 4)
	f.service.SetAutoTranslator(requests)

	for target, contentID := range map[string]string{RefreshTargetSeason: episode.SeasonID, RefreshTargetEpisode: episodeID} {
		if err := f.service.RefreshTargetForLibrary(ctx, target, contentID, folder); err != nil {
			t.Fatalf("%s refresh: %v", target, err)
		}
		var got [][3]string
		for wait := 5 * time.Second; ; wait = 300 * time.Millisecond {
			select {
			case request := <-requests:
				got = append(got, request)
				continue
			case <-time.After(wait):
			}
			break
		}
		if want := [][3]string{{RefreshTargetItem, series, "en"}}; !slices.Equal(got, want) {
			t.Errorf("%s refresh asked for translations %v, want only the series: %v", target, got, want)
		}
	}
}
