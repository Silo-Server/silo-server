package apiv2

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

// presentingCatalogAccess resolves every viewer to one library allowlist (nil
// is unrestricted) and keeps the request's presentation options, as the
// production access seam does.
type presentingCatalogAccess struct {
	allowed           []int
	preferredLanguage string
	languageOverrides map[string]string
}

func (a *presentingCatalogAccess) ContextAccessFilter(ctx context.Context, opts handlers.AccessFilterOptions) (catalogpkg.AccessFilter, error) {
	return catalogpkg.AccessFilter{UserID: claimsFrom(ctx).UserID, ProfileID: "p-owner", AllowedLibraryIDs: a.allowed,
		ProfilePreferredLanguage: a.preferredLanguage, MetadataLanguageOverrides: a.languageOverrides,
		PresentationLibraryID: opts.PresentationLibraryID, ScopeFilesToLibrary: opts.ScopeFilesToLibrary,
		SeriesLibraryCoversEpisodes: opts.SeriesLibraryCoversEpisodes, SelectedFileID: opts.SelectedFileID, DeviceID: opts.DeviceID}, nil
}

func TestCatalogBrowseUsesLibraryMetadataLanguageDB(t *testing.T) {
	pool := viewerAccessTestPool(t)
	ctx := context.Background()
	id := fmt.Sprintf("shared-film-%d", time.Now().UnixNano())
	german := seedLibrary(t, pool, id+"-de")
	english := seedLibrary(t, pool, id+"-en")
	mustExec(t, pool, `UPDATE media_folders SET metadata_language = 'de' WHERE id = $1`, german)
	mustExec(t, pool, `UPDATE media_folders SET metadata_language = 'en' WHERE id = $1`, english)
	t.Cleanup(func() { mustExec(t, pool, `DELETE FROM media_items WHERE content_id = $1`, id) })

	type cardMetadata struct {
		Title     string `json:"title"`
		Overview  string `json:"overview"`
		PosterURL string `json:"poster_url"`
	}
	base := cardMetadata{"Das Nordlicht", "Eine Reise durch den Norden.", "https://example.test/artwork/de/poster.jpg"}
	localized := cardMetadata{"The Northern Lights", "A journey through the north.", "https://example.test/artwork/en/poster.jpg"}
	mustExec(t, pool, `INSERT INTO media_items
		(content_id, type, status, title, overview, poster_path, original_language, default_metadata_language)
		VALUES ($1, 'movie', 'matched', $2, $3, $4, 'en', 'de')`, id, base.Title, base.Overview, base.PosterURL)
	mustExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2), ($1, $3)`, id, german, english)
	if err := catalogpkg.NewMediaItemLocalizationRepository(pool).Upsert(ctx, &models.MediaItemLocalization{
		ContentID: id, Language: "en", Title: localized.Title, Overview: localized.Overview, PosterPath: localized.PosterURL,
	}); err != nil {
		t.Fatalf("seed English localization: %v", err)
	}

	browseRepo, itemRepo := catalogpkg.NewBrowseRepository(pool), catalogpkg.NewItemRepository(pool)
	seasonRepo, episodeRepo := catalogpkg.NewSeasonRepository(pool), catalogpkg.NewEpisodeRepository(pool)
	detailSvc := catalogpkg.NewDetailService(itemRepo, episodeRepo, seasonRepo, catalogpkg.NewPersonRepository(pool), scanner.NewFileRepository(pool))
	detailSvc.SetFolderRepository(catalogpkg.NewFolderRepository(pool))
	itemsH := handlers.NewItemsHandler(browseRepo, itemRepo, episodeRepo, seasonRepo, nil, nil, nil, detailSvc, nil)
	access := &presentingCatalogAccess{allowed: []int{german, english}}
	deps, _ := catalogDeps(t)
	deps.CatalogAccess = access
	deps.CatalogBrowse = handlers.NewCatalogHandler(catalogpkg.NewCatalogResolver(browseRepo, itemRepo), itemsH)
	deps.CatalogItems = handlers.NewCatalogResourceHandler(itemsH)
	h := newTestHandler(t, deps)

	getCard := func(t *testing.T, method, path, body string) cardMetadata {
		t.Helper()
		rec := do(t, h, method, path, body, viewerHeaders())
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body.String())
		}
		var page struct {
			Items []cardMetadata
		}
		decodeJSON(t, rec.Body, &page)
		if len(page.Items) != 1 {
			t.Fatalf("%s %s: got %d cards, want one", method, path, len(page.Items))
		}
		return page.Items[0]
	}
	detailResponse := do(t, h, http.MethodGet, fmt.Sprintf("/api/v2/catalog/items/%s?library_id=%d", id, english), "", viewerHeaders())
	if detailResponse.Code != http.StatusOK {
		t.Fatalf("English detail: %d %s", detailResponse.Code, detailResponse.Body.String())
	}
	var detail cardMetadata
	decodeJSON(t, detailResponse.Body, &detail)
	if detail != localized {
		t.Fatalf("English detail: got %+v, want %+v", detail, localized)
	}

	const browse = "/api/v2/catalog"
	englishBrowse := fmt.Sprintf("%s?library_id=%d", browse, english)
	for _, tc := range []struct {
		name, method, path, body string
		preferredLanguage        string
		languageOverrides        map[string]string
		want                     cardMetadata
	}{
		{name: "English grid matches detail", method: http.MethodPost, path: browse + "/query", body: fmt.Sprintf(`{"library_id":"%d"}`, english), want: detail},
		{name: "English GET browse", method: http.MethodGet, path: englishBrowse, want: detail},
		{name: "grouped English browse", method: http.MethodGet, path: englishBrowse + "&group=work", want: detail},
		{name: "German library", method: http.MethodGet, path: fmt.Sprintf("%s?library_id=%d", browse, german), want: base},
		{name: "unscoped browse", method: http.MethodGet, path: browse, want: base},
		{name: "profile preference", method: http.MethodGet, path: englishBrowse, preferredLanguage: "de", want: base},
		{name: "profile exception", method: http.MethodGet, path: englishBrowse, languageOverrides: map[string]string{"en": "de"}, want: base},
	} {
		t.Run(tc.name, func(t *testing.T) {
			access.preferredLanguage = tc.preferredLanguage
			access.languageOverrides = tc.languageOverrides
			if got := getCard(t, tc.method, tc.path, tc.body); got != tc.want {
				t.Errorf("card metadata: got %+v, want %+v", got, tc.want)
			}
		})
	}
}

// presentingWatch is the real watch seam behind presentingCatalogAccess.
type presentingWatch struct {
	*handlers.ItemsHandler
	access *presentingCatalogAccess
}

func (w presentingWatch) ContextAccessFilter(ctx context.Context, opts handlers.AccessFilterOptions) (catalogpkg.AccessFilter, error) {
	return w.access.ContextAccessFilter(ctx, opts)
}

// TestItemReadsIgnoreLibraryWithoutTheItemDB: library_id picks a title's
// presentation and is not an access check. A server collection can hold
// titles from several libraries and clients send the library they are
// browsing, so a library that does not hold the title answers the read as if
// no library were named. The viewer's own library access still decides: a
// title outside the viewer's libraries stays not found under any library_id.
func TestItemReadsIgnoreLibraryWithoutTheItemDB(t *testing.T) {
	pool := viewerAccessTestPool(t)
	ctx := context.Background()
	sfx := strconv.FormatInt(time.Now().UnixNano(), 10)
	movieLib := seedLibrary(t, pool, "cross-movies-"+sfx)
	tvLib := seedLibrary(t, pool, "cross-tv-"+sfx)
	movie, series, season, episode := "cross-movie-"+sfx, "cross-series-"+sfx, "cross-season-"+sfx, "cross-episode-"+sfx
	t.Cleanup(func() {
		mustExec(t, pool, `DELETE FROM media_files WHERE content_id = $1 OR episode_id = $2`, movie, episode)
		mustExec(t, pool, `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{movie, series})
	})
	mustExec(t, pool, `INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'movie', 'Cross Movie', 'matched'), ($2, 'series', 'Cross Series', 'matched')`, movie, series)
	mustExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $3), ($2, $4)`, movie, series, movieLib, tvLib)
	seasonRepo, episodeRepo := catalogpkg.NewSeasonRepository(pool), catalogpkg.NewEpisodeRepository(pool)
	if err := seasonRepo.Upsert(ctx, &models.Season{ContentID: season, SeriesID: series, SeasonNumber: 1, Title: "Season 1"}); err != nil {
		t.Fatalf("seed season: %v", err)
	}
	mustExec(t, pool, `INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title) VALUES ($1, $2, $3, 1, 1, 'Pilot')`, episode, series, season)
	mustExec(t, pool, `INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, episode, tvLib)
	mustExec(t, pool, `INSERT INTO media_files (media_folder_id, file_path, content_id, container, resolution, duration, file_size) VALUES ($1, $2, $3, 'mkv', '1080p', 600, 1024)`, movieLib, "/media/cross/"+movie+".mkv", movie)
	mustExec(t, pool, `INSERT INTO media_files (media_folder_id, file_path, episode_id, container, resolution, duration, file_size) VALUES ($1, $2, $3, 'mkv', '1080p', 600, 1024)`, tvLib, "/media/cross/"+episode+".mkv", episode)

	browseRepo, itemRepo := catalogpkg.NewBrowseRepository(pool), catalogpkg.NewItemRepository(pool)
	detailSvc := catalogpkg.NewDetailService(itemRepo, episodeRepo, seasonRepo, catalogpkg.NewPersonRepository(pool), scanner.NewFileRepository(pool))
	itemsH := handlers.NewItemsHandler(browseRepo, itemRepo, episodeRepo, seasonRepo, nil, nil, nil, detailSvc, nil)
	access := &presentingCatalogAccess{}
	deps, _ := catalogDeps(t)
	deps.CatalogAccess = access
	deps.CatalogItems = handlers.NewCatalogResourceHandler(itemsH)
	deps.Watch = presentingWatch{ItemsHandler: itemsH, access: access}
	h := newTestHandler(t, deps)

	reads := []string{
		"/api/v2/catalog/items/" + movie,
		"/api/v2/catalog/items/" + movie + "/versions",
		"/api/v2/watch/" + movie,
		"/api/v2/catalog/items/" + series,
		"/api/v2/catalog/items/" + season,
		"/api/v2/catalog/items/" + season + "/episodes",
		"/api/v2/catalog/items/" + episode,
		"/api/v2/catalog/items/" + episode + "/versions",
		"/api/v2/catalog/series/" + series + "/seasons",
		"/api/v2/catalog/series/" + series + "/seasons/1",
		"/api/v2/catalog/series/" + series + "/seasons/1/episodes",
		"/api/v2/watch/" + episode,
	}
	status := func(path string, library int) int {
		t.Helper()
		if library != 0 {
			path += fmt.Sprintf("?library_id=%d", library)
		}
		return do(t, h, http.MethodGet, path, "", viewerHeaders()).Code
	}
	for _, path := range reads {
		for _, library := range []int{0, movieLib, tvLib} {
			if got := status(path, library); got != http.StatusOK {
				t.Errorf("unrestricted viewer, %s in library %d: status %d, want 200", path, library, got)
			}
		}
	}

	// A viewer who may open only the movie library sees the movie under
	// either library and the series under none.
	access.allowed = []int{movieLib}
	for _, path := range reads[:3] {
		if got := status(path, tvLib); got != http.StatusOK {
			t.Errorf("movie-library viewer, %s in the TV library: status %d, want 200", path, got)
		}
	}
	for _, path := range reads[3:] {
		for _, library := range []int{0, movieLib, tvLib} {
			if got := status(path, library); got != http.StatusNotFound {
				t.Errorf("movie-library viewer, %s in library %d: status %d, want 404", path, library, got)
			}
		}
	}
}
