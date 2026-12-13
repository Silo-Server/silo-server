package handlers

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/sections"
)

// A row whose titles all sit in a library the viewer cannot open has nothing
// to show, so the v2 aggregate Home and library reads leave it out rather than
// answering it with no items. Asked for by ID, the row still answers empty.
func TestAggregateSectionsOmitRowsWithNoAccessibleItemsDB(t *testing.T) {
	f := newPagingIntegrationFixture(t)
	ctx := t.Context()
	insertRow := func(scope string, library *int, title, contentID string) string {
		t.Helper()
		id := fmt.Sprintf("empty-rows-%s-%s", f.ids[0], title)
		config := fmt.Sprintf(`{"item_ids":["%s"]}`, contentID)
		f.exec(t, `INSERT INTO page_sections (id, scope, library_id, position, section_type, title, item_limit, config, enabled)
			VALUES ($1, $2, $3, 0, 'admin_curated_list', $4, 20, $5::jsonb, true)`, id, scope, library, title, config)
		t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM page_sections WHERE id = $1`, id) })
		return id
	}
	hiddenOnly := f.ids[0] // the fixture puts its first title in the hidden library
	visible := f.ids[1]

	homeVisible := insertRow("home", nil, "home-visible", visible)
	homeEmpty := insertRow("home", nil, "home-empty", hiddenOnly)
	libraryVisible := insertRow("library", &f.library, "library-visible", visible)
	libraryEmpty := insertRow("library", &f.library, "library-empty", hiddenOnly)

	h := NewSectionHandler(sections.NewRepository(f.pool), sections.NewFetcher(f.pool))
	h.FolderRepo = catalog.NewFolderRepository(f.pool)
	viewerCtx := apimw.SetClaims(ctx, &auth.Claims{UserID: f.account})
	viewerCtx = apimw.SetProfileID(viewerCtx, "")
	viewerCtx = access.SetScope(viewerCtx, access.Scope{UserID: f.account, AllowedLibraryIDs: []int{f.library}, LibrariesRestricted: true})
	viewer := SectionViewer{Access: catalog.AccessFilter{UserID: f.account, AllowedLibraryIDs: []int{f.library}}}

	rowIDs := func(view SectionsView) []string {
		ids := make([]string, 0, len(view.Sections))
		for _, s := range view.Sections {
			ids = append(ids, s.ID)
		}
		return ids
	}

	home, err := h.HomeSections(viewerCtx, viewer)
	if err != nil {
		t.Fatal(err)
	}
	if got := rowIDs(home); !slices.Contains(got, homeVisible) || slices.Contains(got, homeEmpty) {
		t.Fatalf("home rows = %v, want %s and not %s", got, homeVisible, homeEmpty)
	}

	library, err := h.LibrarySections(viewerCtx, f.library, viewer)
	if err != nil {
		t.Fatal(err)
	}
	if got := rowIDs(library); !slices.Contains(got, libraryVisible) || slices.Contains(got, libraryEmpty) {
		t.Fatalf("library rows = %v, want %s and not %s", got, libraryVisible, libraryEmpty)
	}

	direct, err := h.HomeSectionItems(viewerCtx, homeEmpty, viewer)
	if err != nil {
		t.Fatal(err)
	}
	if direct.ID != homeEmpty || len(direct.Items) != 0 {
		t.Fatalf("direct read = %+v, want the row with no items", direct)
	}
}

// Both libraries share a movie. Reading its English localization must leave
// the original German artwork available to the next viewer of the same row.
func TestLibrarySectionArtworkFollowsViewerDB(t *testing.T) {
	f := newPagingIntegrationFixture(t)
	id := f.ids[0]
	f.exec(t, "UPDATE media_folders SET metadata_language='en' WHERE id=$1", f.library)
	f.exec(t, "UPDATE media_folders SET metadata_language='de' WHERE id=$1", f.hidden)
	f.exec(t, "INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)", id, f.library)
	f.exec(t, `UPDATE media_items SET title='Der Mond', default_metadata_language='de',
		poster_path='https://art.test/de/poster', poster_thumbhash='de-poster',
		backdrop_path='https://art.test/de/backdrop', backdrop_thumbhash='de-backdrop',
		logo_path='https://art.test/de/logo' WHERE content_id=$1`, id)
	ctx := apimw.SetClaims(t.Context(), &auth.Claims{UserID: f.account})
	if err := catalog.NewMediaItemLocalizationRepository(f.pool).Upsert(ctx, &models.MediaItemLocalization{
		ContentID: id, Language: "en", Title: "The Moon",
		PosterPath: "https://art.test/en/poster", PosterThumbhash: "en-poster",
		BackdropPath: "https://art.test/en/backdrop", BackdropThumbhash: "en-backdrop",
		LogoPath: "https://art.test/en/logo",
	}); err != nil {
		t.Fatal(err)
	}

	locked := f.ids[1]
	f.exec(t, `UPDATE media_items SET default_metadata_language='de', locked_fields='{14}',
		poster_path='https://art.test/manual', poster_thumbhash='manual' WHERE content_id=$1`, locked)
	if err := catalog.NewMediaItemLocalizationRepository(f.pool).Upsert(ctx, &models.MediaItemLocalization{
		ContentID: locked, Language: "en", PosterPath: "https://art.test/en/poster", LogoPath: "https://art.test/en/logo",
	}); err != nil {
		t.Fatal(err)
	}

	h := NewSectionHandler(sections.NewRepository(f.pool), sections.NewFetcher(f.pool))
	h.FolderRepo = catalog.NewFolderRepository(f.pool)
	h.DetailSvc = catalog.NewDetailService(catalog.NewItemRepository(f.pool), nil, nil, nil, nil)
	h.DetailSvc.SetFolderRepository(h.FolderRepo)
	for _, tc := range []struct {
		library                 int
		preference, lang, title string
	}{
		{f.library, "", "en", "The Moon"},
		{f.library, "de", "de", "Der Mond"},
		{f.hidden, "", "de", "Der Mond"},
	} {
		viewer := SectionViewer{Access: catalog.AccessFilter{UserID: f.account, ProfilePreferredLanguage: tc.preference}}
		row, err := h.LibrarySectionItems(ctx, tc.library, "default-recently-added-movies", viewer)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(row.Items, func(item SectionItemView) bool { return item.ContentID == id })
		if i < 0 {
			t.Fatal("shared movie missing from Recently Added")
		}
		if tc.lang == "en" {
			j := slices.IndexFunc(row.Items, func(item SectionItemView) bool { return item.ContentID == locked })
			if j < 0 || row.Items[j].PosterURL != "https://art.test/manual" || row.Items[j].PosterThumbhash != "manual" || row.Items[j].LogoURL != "https://art.test/en/logo" {
				t.Error("expected the manually selected poster alongside the localized logo")
			}
		}
		card := row.Items[i]
		base := "https://art.test/" + tc.lang + "/"
		if card.Title != tc.title || card.PosterURL != base+"poster" || card.BackdropURL != base+"backdrop" || card.LogoURL != base+"logo" ||
			card.PosterThumbhash != tc.lang+"-poster" || card.BackdropThumbhash != tc.lang+"-backdrop" {
			t.Errorf("library %d, preference %q: want %s artwork for %q, got %q %s %s %s %s %s", tc.library, tc.preference, tc.lang, tc.title, card.Title, card.PosterURL, card.PosterThumbhash, card.BackdropURL, card.BackdropThumbhash, card.LogoURL)
		}
	}
}
