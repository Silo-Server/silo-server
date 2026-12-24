package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata"
)

type bookScanQueue struct {
	libraryScanQueuer
	triggers []string
}

func (q *bookScanQueue) EnqueueLibraryScan(_ context.Context, _ int, trigger string) (bool, error) {
	q.triggers = append(q.triggers, trigger)
	return true, nil
}

func newBookLibraryHandler(t *testing.T) (*LibraryHandler, *pgxpool.Pool, *bookScanQueue) {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	queue := &bookScanQueue{}
	return &LibraryHandler{folderRepo: catalog.NewFolderRepository(pool), ScanQueue: queue}, pool, queue
}

func createTestLibrary(t *testing.T, h *LibraryHandler, pool *pgxpool.Pool, libraryType string, formats []string) (LibraryView, error) {
	t.Helper()
	view, err := h.CreateLibrary(t.Context(), LibraryCreateRequest{
		Name: "Book API test", Type: libraryType, BookFormats: formats, Paths: []string{t.TempDir()},
	})
	if err == nil {
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, view.ID) })
	}
	return view, err
}

func requireLibraryFieldError(t *testing.T, err error, status int, field string) {
	t.Helper()
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok || apiErr.Status != status || apiErr.Field != field {
		t.Fatalf("error %+v, want status %d on field %q", err, status, field)
	}
}

func TestLibraryBookFormatsDB(t *testing.T) {
	h, pool, queue := newBookLibraryHandler(t)
	ctx := t.Context()

	for _, tc := range []struct {
		libraryType string
		formats     []string
		field       string
	}{
		{"audiobooks", nil, "type"},
		{" Ebook ", nil, "type"},
		{"movies", []string{"ebook"}, "book_formats"},
		{"books", []string{}, "book_formats"},
		{"books", []string{"ebook", "comic"}, "book_formats"},
	} {
		t.Run(fmt.Sprintf("create %q %v", tc.libraryType, tc.formats), func(t *testing.T) {
			_, err := createTestLibrary(t, h, pool, tc.libraryType, tc.formats)
			requireLibraryFieldError(t, err, http.StatusBadRequest, tc.field)
		})
	}

	library, err := createTestLibrary(t, h, pool, "Books", nil)
	if err != nil || library.Type != "books" || !slices.Equal(library.BookFormats, []string{"audiobook", "ebook"}) {
		t.Fatalf("created %q %v, error %v; want books with both formats", library.Type, library.BookFormats, err)
	}
	movies, err := createTestLibrary(t, h, pool, "movies", nil)
	if err != nil || movies.BookFormats != nil {
		t.Fatalf("movie library formats %v, error %v; want none", movies.BookFormats, err)
	}

	// Switching a format off needs no scan; switching it on does.
	queue.triggers = nil
	for _, formats := range [][]string{{"audiobook"}, {"ebook", "audiobook"}} {
		if library, err = h.UpdateLibrary(ctx, library.ID, 0, LibraryUpdateRequest{BookFormats: &formats}); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(library.BookFormats, []string{"audiobook", "ebook"}) || !slices.Equal(queue.triggers, []string{"library_formats_changed"}) {
		t.Fatalf("formats %v, scans %v; want both formats and one scan", library.BookFormats, queue.triggers)
	}

	// An empty library can change its type; one that holds files cannot.
	toMovies, toBooks := "movies", "books"
	if changed, err := h.UpdateLibrary(ctx, library.ID, 0, LibraryUpdateRequest{Type: &toMovies}); err != nil || changed.BookFormats != nil {
		t.Fatalf("changed library %+v, error %v; want a movie library", changed, err)
	}
	if _, err := h.UpdateLibrary(ctx, library.ID, 0, LibraryUpdateRequest{Type: &toBooks}); err != nil {
		t.Fatal(err)
	}
	for _, target := range []struct {
		id   int
		kind *string
	}{{library.ID, &toMovies}, {movies.ID, &toBooks}} {
		if _, err := pool.Exec(ctx, `INSERT INTO media_files (media_folder_id, file_path, file_size) VALUES ($1, $2, 1)`,
			target.id, fmt.Sprintf("/book-type-%d", target.id)); err != nil {
			t.Fatal(err)
		}
		_, err := h.UpdateLibrary(ctx, target.id, 0, LibraryUpdateRequest{Type: target.kind})
		requireLibraryFieldError(t, err, http.StatusConflict, "type")
	}
}

// A library that hides a book still holds it, so a curator limited to another
// library that lists the same book must not gain the right to edit it: not at
// the route, and not at the checks repeated when the edit is written.
func TestHiddenBookStillCountsForCurationDB(t *testing.T) {
	h, pool, _ := newBookLibraryHandler(t)
	ctx := t.Context()
	contentID := fmt.Sprintf("curated-book-%d", time.Now().UnixNano())
	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title) VALUES ($1, 'ebook', 'Shared')`, contentID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, contentID)
	})
	var ids []int
	for range 2 {
		library, err := createTestLibrary(t, h, pool, "books", nil)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, library.ID)
		if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, contentID, library.ID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.UpdateLibrary(ctx, ids[1], 0, LibraryUpdateRequest{BookFormats: &[]string{"audiobook"}}); err != nil {
		t.Fatal(err)
	}
	for name, resolve := range map[string]func(context.Context, string) ([]int, error){
		"route": middleware.NewPGMetadataTargetLibraryResolver(pool).ResolveMetadataTargetLibraryIDs,
		"match": (&PoolFolderLookup{Pool: pool}).GetFolderIDsForItem,
	} {
		if got, err := resolve(ctx, contentID); err != nil || !slices.Equal(got, ids) {
			t.Errorf("%s: libraries %v, error %v; want %v, the hiding one included", name, got, err, ids)
		}
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var guarded []int
	curator := access.WithMetadataCurationAuthorizer(ctx, func(_ context.Context, libraries []int) error {
		guarded = libraries
		return nil
	})
	if err := catalog.GuardMetadataCurationItems(curator, tx, contentID); err != nil || !slices.Equal(guarded, ids) {
		t.Errorf("write guard: libraries %v, error %v; want %v", guarded, err, ids)
	}
}

// The provider editor lists only the formats a library holds. Saving it while
// one is switched off keeps that format's chain for when it is back.
func TestHiddenBookFormatKeepsProviderChainDB(t *testing.T) {
	h, pool, _ := newBookLibraryHandler(t)
	ctx := t.Context()
	h.ChainRepo = metadata.NewChainRepository(pool)
	plugin := insertMetadataProvider(t, pool, fmt.Sprintf("test.books.%d", time.Now().UnixNano()))
	chain := []ProviderChainEntryInput{{PluginInstallationID: plugin, CapabilityID: "meta", Enabled: true}}
	view, err := h.CreateLibrary(ctx, LibraryCreateRequest{Name: "Book chains", Type: "books", Paths: []string{t.TempDir()},
		// The provider declares no levels, so a default chain lists it disabled.
		Providers: map[string][]ProviderChainEntryInput{"audiobook": chain, "ebook": chain}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, view.ID) })
	providers := func() map[string][]ChainLevelEntryView {
		t.Helper()
		levels, err := h.LibraryProviders(ctx, view.ID)
		if err != nil {
			t.Fatal(err)
		}
		return levels
	}
	setFormats := func(formats ...string) {
		t.Helper()
		if _, err := h.UpdateLibrary(ctx, view.ID, 0, LibraryUpdateRequest{BookFormats: &formats}); err != nil {
			t.Fatal(err)
		}
	}
	setFormats("audiobook")
	if got := providers(); len(got) != 1 || len(got["audiobook"]) != 1 {
		t.Fatalf("providers with ebooks off %v, want the audiobook level only", got)
	}
	if err := h.SetLibraryProviders(ctx, view.ID, map[string][]ProviderChainEntryInput{"audiobook": chain}); err != nil {
		t.Fatal(err)
	}
	setFormats("audiobook", "ebook")
	if got := providers(); len(got["audiobook"]) != 1 || len(got["ebook"]) != 1 || !got["ebook"][0].Enabled {
		t.Fatalf("providers with ebooks back on %v, want both levels and the saved ebook chain", got)
	}
}
