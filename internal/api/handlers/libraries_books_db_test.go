package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/bookworks"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/downloads"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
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

	// An empty library can change its type; one that holds files cannot. A
	// library made a books library again holds both formats unless told.
	if _, err := h.UpdateLibrary(ctx, library.ID, 0, LibraryUpdateRequest{BookFormats: &[]string{"ebook"}}); err != nil {
		t.Fatal(err)
	}
	toMovies, toBooks := "movies", "books"
	if changed, err := h.UpdateLibrary(ctx, library.ID, 0, LibraryUpdateRequest{Type: &toMovies}); err != nil || changed.BookFormats != nil {
		t.Fatalf("changed library %+v, error %v; want a movie library", changed, err)
	}
	if library, err = h.UpdateLibrary(ctx, library.ID, 0, LibraryUpdateRequest{Type: &toBooks}); err != nil || len(library.BookFormats) != 2 {
		t.Fatalf("changed back: formats %v, error %v; want both", library.BookFormats, err)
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

// signalingBooks reports when a refresh that a request started is done.
type signalingBooks struct {
	*bookworks.Service
	done chan error
}

func (b signalingBooks) RefreshPending(ctx context.Context) error {
	err := b.Service.RefreshPending(ctx)
	b.done <- err
	return err
}

// Switching a format off gives a book the text, cover and narrators of the
// edition that is left. A scan skips the unchanged files when the format is
// switched on again, so the switch itself must bring back the book from before,
// with what an admin chose and locked.
func TestBookFormatRoundTripKeepsBooksDB(t *testing.T) {
	h, pool, _ := newBookLibraryHandler(t)
	ctx := t.Context()
	books := signalingBooks{bookworks.NewService(pool), make(chan error, 1)}
	h.BookWorks, h.appCtx = books, ctx
	library, err := createTestLibrary(t, h, pool, "books", nil)
	if err != nil {
		t.Fatal(err)
	}
	tag := fmt.Sprintf("round-trip-%d", time.Now().UnixNano())
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1`, tag+"%")
		_, _ = pool.Exec(context.Background(), `DELETE FROM people WHERE name LIKE $1`, tag+"%")
	})
	person := func(name string) (id int64) {
		t.Helper()
		if err := pool.QueryRow(ctx, `INSERT INTO people (id, name, sort_name) SELECT COALESCE(MAX(id), 0) + 1 + floor(random() * 1e12)::bigint, $1, $1
			FROM people RETURNING id`, tag+name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	author, narrator := person("author"), person("narrator")
	works := make(map[string]string)
	// The matched recording describes a book. In the last one nothing is matched, and an
	// admin chose the recording.
	for name, order := range map[string][]string{
		"plain": {"audiobook", "ebook"}, "locked": {"audiobook", "ebook"}, "chosen": {"ebook", "audiobook"},
	} {
		var audiobook string
		for i, format := range order {
			id := fmt.Sprintf("%s-%s-%s", tag, name, format)
			exec(`INSERT INTO media_items (content_id, type, title, overview, poster_path, status, created_at)
				VALUES ($1, $2, $3, $2, $4, CASE WHEN $6 THEN 'matched' ELSE '' END, '2020-01-01'::timestamptz + $5 * interval '1 day')`,
				id, format, name+" "+tag, "local/"+id, i, format == "audiobook" && name != "chosen")
			exec(`INSERT INTO item_people (id, content_id, person_id, kind) SELECT COALESCE(MAX(id), 0) + 1, $1, $2, 7 FROM item_people`, id, author)
			exec(`INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at)
				VALUES ($1, $2, '2021-01-01'::timestamptz + $3 * interval '1 day')`, id, library.ID, i)
			if format == "audiobook" {
				audiobook = id
				exec(`INSERT INTO item_people (id, content_id, person_id, kind) SELECT COALESCE(MAX(id), 0) + 1, $1, $2, 8 FROM item_people`, id, narrator)
				exec(`INSERT INTO audiobook_series (content_id, series_name, series_index) VALUES ($1, $2, 1)`, id, tag+name)
			}
		}
		if works[name], err = books.EnsureWork(ctx, audiobook); err != nil || works[name] == "" {
			t.Fatalf("book %q of %s, error %v", works[name], audiobook, err)
		}
	}
	exec(`UPDATE book_works SET chosen_edition_id = $2 WHERE work_content_id = $1`, works["chosen"], tag+"-chosen-audiobook")
	exec(`UPDATE media_items SET title = 'Edited', locked_fields = '{0}' WHERE content_id = $1`, works["locked"])
	if _, err := books.EnsureWork(ctx, tag+"-chosen-ebook"); err != nil {
		t.Fatal(err)
	}

	shown := func(name string) (book string) {
		t.Helper()
		if err := pool.QueryRow(ctx, `
			SELECT concat_ws(' | ', w.title, w.overview, w.poster_path, w.created_at, mil.first_seen_at, bs.series_name, bs.series_index,
			       (SELECT string_agg(ip.kind::text, ',' ORDER BY ip.kind) FROM item_people ip WHERE ip.content_id = w.content_id),
			       (SELECT count(*) FROM book_editions be WHERE be.work_content_id = w.content_id))
			FROM media_items w
			JOIN media_item_libraries mil ON mil.content_id = w.content_id AND mil.media_folder_id = $2
			LEFT JOIN book_series bs ON bs.content_id = w.content_id
			WHERE w.content_id = $1`, works[name], library.ID).Scan(&book); err != nil {
			t.Fatal(err)
		}
		return book
	}
	change := func(formats ...string) {
		t.Helper()
		if _, err := h.UpdateLibrary(ctx, library.ID, 0, LibraryUpdateRequest{BookFormats: &formats}); err != nil {
			t.Fatal(err)
		}
		if err := <-books.done; err != nil {
			t.Fatal(err)
		}
	}
	before := make(map[string]string)
	for name := range works {
		if before[name] = shown(name); !strings.Contains(before[name], "| audiobook |") || !strings.Contains(before[name], "| 7,8 |") {
			t.Fatalf("%s book %q, want the audiobook's text and its narrator", name, before[name])
		}
	}
	change("ebook")
	for name := range works {
		if got := shown(name); !strings.Contains(got, "| ebook |") || !strings.Contains(got, "| 7 |") {
			t.Errorf("%s book without audiobooks %q, want the ebook's text and no narrator", name, got)
		}
	}
	change("audiobook", "ebook")
	for name := range works {
		if got := shown(name); got != before[name] {
			t.Errorf("%s book after the round trip\n%q, want the one from before\n%q", name, got, before[name])
		}
	}
}

// A scan can store the first file of an empty library while an admin turns it
// into a books library. The change waits for the scan and is then refused.
func TestLibraryTypeChangeWaitsForScanDB(t *testing.T) {
	h, pool, _ := newBookLibraryHandler(t)
	ctx := t.Context()
	movies, err := createTestLibrary(t, h, pool, "movies", nil)
	if err != nil {
		t.Fatal(err)
	}
	scan, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = scan.Rollback(context.Background()) }()
	if _, err := scan.Exec(ctx, `INSERT INTO media_files (media_folder_id, file_path, file_size) VALUES ($1, $2, 1)`,
		movies.ID, filepath.Join(movies.Paths[0], "Film.mkv")); err != nil {
		t.Fatal(err)
	}
	changed := make(chan error, 1)
	go func() {
		toBooks := "books"
		_, err := h.UpdateLibrary(ctx, movies.ID, 0, LibraryUpdateRequest{Type: &toBooks})
		changed <- err
	}()
	for waiting := false; !waiting && len(changed) == 0; {
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1::int = ANY (pg_blocking_pids(pid)))`,
			int(scan.Conn().PgConn().PID())).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	if err := scan.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	requireLibraryFieldError(t, <-changed, http.StatusConflict, "type")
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
	bookID, err := bookworks.NewService(pool).EnsureWork(ctx, contentID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.UpdateLibrary(ctx, ids[1], 0, LibraryUpdateRequest{BookFormats: &[]string{"audiobook"}}); err != nil {
		t.Fatal(err)
	}
	route := middleware.NewPGMetadataTargetLibraryResolver(pool).ResolveMetadataTargetLibraryIDs
	for _, tc := range []struct {
		name, id string
		resolve  func(context.Context, string) ([]int, error)
	}{
		{"route", contentID, route},
		{"route of its book", bookID, route},
		{"match", contentID, (&PoolFolderLookup{Pool: pool}).GetFolderIDsForItem},
	} {
		if got, err := tc.resolve(ctx, tc.id); err != nil || !slices.Equal(got, ids) {
			t.Errorf("%s: libraries %v, error %v; want %v, the hiding one included", tc.name, got, err, ids)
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
	for _, id := range []string{contentID, bookID} {
		if err := catalog.GuardMetadataCurationItems(curator, tx, id); err != nil || !slices.Equal(guarded, ids) {
			t.Errorf("write guard of %s: libraries %v, error %v; want %v", id, guarded, err, ids)
		}
	}
}

// The provider editor lists only the formats a library holds. Saving it while
// one is switched off keeps that format's chain for when it is back, and naming
// the format reads the chain that switching it on brings.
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
	providers := func(formats ...string) map[string][]ChainLevelEntryView {
		t.Helper()
		levels, err := h.LibraryProviders(ctx, view.ID, formats)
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
	if got := providers("ebook"); len(got) != 1 || len(got["ebook"]) != 1 || !got["ebook"][0].Enabled {
		t.Fatalf("providers of ebooks while they are off %v, want their saved chain alone", got)
	}
	named := providers("audiobook", "ebook")
	setFormats("audiobook", "ebook")
	if got := providers(); len(got["audiobook"]) != 1 || len(got["ebook"]) != 1 || !got["ebook"][0].Enabled || !reflect.DeepEqual(got, named) {
		t.Fatalf("providers with ebooks back on %v, want both levels, the saved ebook chain and what naming them gave: %v", got, named)
	}

	// A format the library never held has no chain. Switching it on saves the default.
	if view, err = createTestLibrary(t, h, pool, "books", []string{"audiobook"}); err != nil {
		t.Fatal(err)
	}
	named = providers("ebook")
	if !slices.ContainsFunc(named["ebook"], func(e ChainLevelEntryView) bool { return e.PluginInstallationID == plugin && !e.Enabled }) {
		t.Fatalf("providers of a format without a chain %v, want the default, which has this provider disabled", named)
	}
	setFormats("audiobook", "ebook")
	if got := providers(); !reflect.DeepEqual(got["ebook"], named["ebook"]) {
		t.Fatalf("ebook providers after switching them on %v, want %v", got["ebook"], named["ebook"])
	}
}

// TestFilesOfHiddenBooksDB asks every native place that hands out a book's
// file for a book whose files lie in two libraries, one of which hides its
// format: only the other library's file may be offered, streamed, read or
// downloaded.
func TestFilesOfHiddenBooksDB(t *testing.T) {
	h, pool, _ := newBookLibraryHandler(t)
	ctx := t.Context()
	files, items := scanner.NewFileRepository(pool), catalog.NewItemRepository(pool)
	authorizer := &MediaFileAuthorizer{FileResolver: files, ItemAccess: items}
	playback := &PlaybackHandler{fileResolver: files, ItemAccess: items}
	allowed := true
	direct := downloads.NewService(nil, nil, nil, files, items, nil,
		singleUserRepo{user: &models.User{ID: 7, Enabled: true, DownloadAllowed: &allowed}}, items, nil, &config.DownloadConfig{Enabled: true})

	for _, tc := range []struct{ format, other, extension string }{
		{"audiobook", "ebook", ".m4b"},
		{"ebook", "audiobook", ".epub"},
	} {
		t.Run(tc.format, func(t *testing.T) {
			id := fmt.Sprintf("hidden-files-%s-%d", tc.format, time.Now().UnixNano())
			if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title) VALUES ($1, $2, 'Shared')`, id, tc.format); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, id) })
			addFile := func() (library, file int) {
				view, err := createTestLibrary(t, h, pool, "books", nil)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, id, view.ID); err != nil {
					t.Fatal(err)
				}
				if err := pool.QueryRow(ctx, `INSERT INTO media_files (media_folder_id, content_id, file_path, file_size) VALUES ($1, $2, $3, 1) RETURNING id`,
					view.ID, id, filepath.Join(view.Paths[0], "Shared"+tc.extension)).Scan(&file); err != nil {
					t.Fatal(err)
				}
				return view.ID, file
			}
			hiding, hidden := addFile()
			_, shown := addFile()
			if _, err := h.UpdateLibrary(ctx, hiding, 0, LibraryUpdateRequest{BookFormats: &[]string{tc.other}}); err != nil {
				t.Fatal(err)
			}

			var all catalog.AccessFilter
			hands := map[string]func(file int) error{
				"stream": func(file int) error {
					_, err := playback.loadAuthorizedFile(httptest.NewRequest(http.MethodGet, "/", nil), file)
					return err
				},
				"read": func(file int) error {
					_, err := authorizer.AuthorizeContext(ctx, file, all)
					return err
				},
				"download": func(file int) error {
					_, err := direct.ResolveDirectFile(ctx, 7, file, "", all)
					return err
				},
			}
			for place, hand := range hands {
				if err := hand(shown); err != nil {
					t.Errorf("%s of the shown file: %v", place, err)
				}
				if err := hand(hidden); !errors.Is(err, catalog.ErrItemNotFound) {
					t.Errorf("%s of the hidden file: %v, want ErrItemNotFound", place, err)
				}
			}
			if _, err := direct.Create(ctx, 7, downloads.CreateRequest{ContentID: id, FileID: hidden}, all); !errors.Is(err, catalog.ErrItemNotFound) {
				t.Errorf("a new download of the hidden file: %v, want ErrItemNotFound", err)
			}

			byItem, err := files.GetByContentID(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			overlay, err := files.ListOverlayFilesByContentIDs(ctx, []string{id})
			if err != nil {
				t.Fatal(err)
			}
			detail, err := files.ListDetailFilesByContentIDs(ctx, []string{id}, catalog.DetailFileProjection{})
			if err != nil {
				t.Fatal(err)
			}
			conditions, args := catalog.MediaFileAccessSQL("mf", all, []any{id})
			var inSQL int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM media_files mf WHERE mf.content_id = $1 AND `+
				strings.Join(conditions, " AND "), args...).Scan(&inSQL); err != nil {
				t.Fatal(err)
			}
			offered := map[string]int{
				"versions":      len(catalog.FilterMediaFilesByAccess(byItem, all)),
				"overlay files": len(catalog.FilterMediaFilesByAccess(overlay[id], all)),
				"detail files":  len(catalog.FilterMediaFilesByAccess(detail[id], all)),
				"files in SQL":  inSQL,
			}
			for place, n := range offered {
				if n != 1 {
					t.Errorf("%s offer %d files, want only the shown one", place, n)
				}
			}
		})
	}
}
