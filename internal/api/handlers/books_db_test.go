package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/catalog/reattribute"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/imagesize"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
	"github.com/Silo-Server/silo-server/internal/watchlist"
)

// bookFixture is a book with a recording and an ebook in one library, and a
// second recording in a library the viewer may not see.
type bookFixture struct {
	t                                   *testing.T
	pool                                *pgxpool.Pool
	items                               *ItemsHandler
	personal                            *PersonalDataHandler
	ratings                             *BookRatings
	store                               userstore.UserStore
	user                                int
	profile                             string
	book, audiobook, ebook, away, movie string
	viewer, outsider                    catalog.AccessFilter
}

func newBookFixture(t *testing.T) *bookFixture {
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
	prefix := fmt.Sprintf("book-state-%d", time.Now().UnixNano())
	f := &bookFixture{
		t: t, pool: pool, profile: prefix,
		book: prefix + "-book", audiobook: prefix + "-1-audio", ebook: prefix + "-2-ebook", away: prefix + "-3-away", movie: prefix + "-movie",
	}
	libraries := make([]int, 3)
	for i := range libraries {
		f.scan(&libraries[i], `INSERT INTO media_folders (type, name) VALUES ('books', $1) RETURNING id`, prefix)
	}
	f.scan(&f.user, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, prefix)
	t.Cleanup(func() {
		ctx := context.Background()
		for _, sql := range []string{
			`DELETE FROM users WHERE username = $1`,
			`DELETE FROM media_items WHERE content_id LIKE $1 || '%'`,
			`DELETE FROM media_folders WHERE name = $1`,
		} {
			_, _ = pool.Exec(ctx, sql, prefix)
		}
	})
	for _, item := range []struct {
		id, kind string
		library  int
	}{{f.audiobook, itemTypeAudiobook, 0}, {f.ebook, itemTypeEbook, 0}, {f.away, itemTypeAudiobook, 1}, {f.movie, itemTypeMovie, 0}, {f.book, itemTypeBook, 0}} {
		f.exec(`INSERT INTO media_items (content_id, type, title, genres, default_metadata_language, runtime) VALUES ($1, $2, 'The Long Road', '{}', 'en', 100)`, item.id, item.kind)
		f.exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, item.id, libraries[item.library])
		if item.kind == itemTypeEbook {
			f.exec(`INSERT INTO media_files (content_id, media_folder_id, file_path, container) VALUES ($1, $2, $3, 'epub')`, item.id, libraries[item.library], "/"+prefix+"/book.epub")
		}
	}
	for i, edition := range []string{f.audiobook, f.ebook, f.away} {
		f.exec(`INSERT INTO book_editions (edition_content_id, work_content_id, link_source, created_at) VALUES ($1, $2, 'manual', now() + $3 * interval '1 second')`, edition, f.book, i)
	}
	// The book shows the edition the viewer may not see.
	f.exec(`INSERT INTO book_works (work_content_id, source_edition_id) VALUES ($1, $2)`, f.book, f.away)

	provider := pgstore.NewPostgresProvider(pool)
	if f.store, err = provider.ForUser(t.Context(), f.user); err != nil {
		t.Fatal(err)
	}
	if err := f.store.CreateProfile(t.Context(), userstore.Profile{ID: f.profile, Name: "Reader"}); err != nil {
		t.Fatal(err)
	}
	items := catalog.NewItemRepository(pool)
	books := NewBookEditions(pool)
	f.ratings = NewBookRatings(catalog.NewRatingsRepo(pool), books)
	f.items = NewItemsHandler(catalog.NewBrowseRepository(pool), items, catalog.NewEpisodeRepository(pool), catalog.NewSeasonRepository(pool),
		f.ratings, bookFiles{pool}, provider, nil, catalog.NewProviderIDRepository(pool))
	f.items.SetEbookReaderProgressStore(NewPGEbookReaderProgressStore(pool))
	f.items.SetCompletionObserver(watchlist.NewMaintainer(provider, items))
	f.personal = NewPersonalDataHandler(provider, items)
	f.personal.SetBookEditions(books)
	f.viewer = catalog.AccessFilter{AllowedLibraryIDs: []int{libraries[0]}}
	f.outsider = catalog.AccessFilter{AllowedLibraryIDs: []int{libraries[2]}}
	return f
}

// bookFiles reads the files of an item, all a mark on an ebook needs.
type bookFiles struct{ pool *pgxpool.Pool }

func (b bookFiles) GetByContentID(ctx context.Context, contentID string) ([]*models.MediaFile, error) {
	file := &models.MediaFile{ContentID: contentID, BaseType: itemTypeEbook, Container: "epub"}
	err := b.pool.QueryRow(ctx, `SELECT id, media_folder_id, file_path FROM media_files WHERE content_id = $1`, contentID).
		Scan(&file.ID, &file.MediaFolderID, &file.FilePath)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil // The recordings have no file.
	}
	return []*models.MediaFile{file}, err
}

func (b bookFiles) GetByEpisodeID(context.Context, string) ([]*models.MediaFile, error) {
	return nil, nil
}

func (b bookFiles) ListByContentIDs(context.Context, []string) (map[string][]*models.MediaFile, error) {
	return nil, nil
}

func (f *bookFixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
}

func (f *bookFixture) scan(dest any, sql string, args ...any) {
	f.t.Helper()
	if err := f.pool.QueryRow(context.Background(), sql, args...).Scan(dest); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
}

func (f *bookFixture) mark(id string, played bool) {
	f.t.Helper()
	if _, err := f.items.SetWatchedState(context.Background(), f.user, f.profile, id, played, played, f.viewer); err != nil {
		f.t.Fatalf("marking %s played = %v: %v", id, played, err)
	}
}

// finished returns the finished editions, and whether the book's card says so.
func (f *bookFixture) finished() (editions []string, card bool) {
	f.t.Helper()
	items := []*models.MediaItem{{ContentID: f.audiobook, Type: itemTypeAudiobook}, {ContentID: f.ebook, Type: itemTypeEbook}, {ContentID: f.away, Type: itemTypeAudiobook}, {ContentID: f.book, Type: itemTypeBook}}
	states := f.items.listItemUserStates(context.Background(), ItemViewer{UserID: f.user, ProfileID: f.profile, Access: f.viewer}, items)
	for _, item := range items[:3] {
		if states[item.ContentID].Played {
			editions = append(editions, item.ContentID)
		}
	}
	return editions, states[f.book].Played
}

func (f *bookFixture) wantFinished(when string, want ...string) {
	f.t.Helper()
	got, card := f.finished()
	if !slices.Equal(got, want) || card != (len(want) > 0) {
		f.t.Fatalf("%s, finished editions = %q and the book says %v; want %q", when, got, card, want)
	}
	if detail := f.page(); (detail != nil && detail.Played) != card {
		f.t.Fatalf("%s, the book's page = %+v and its card says %v", when, detail, card)
	}
}

// page is the profile's progress on the book's page.
func (f *bookFixture) page() *catalog.SeasonUserData {
	return f.items.getLeafUserData(context.Background(), ItemViewer{UserID: f.user, ProfileID: f.profile, Access: f.viewer}, f.book, itemTypeBook)
}

// Marking a book marks the edition its play button opens. Unmarking it clears
// every finished edition, and names none that the viewer may not see.
func TestMarkingABookMarksItsEditionsDB(t *testing.T) {
	f := newBookFixture(t)
	ctx := t.Context()
	var refused *APIError
	if _, err := f.items.SetWatchedState(ctx, f.user, f.profile, f.book, true, true, f.outsider); !errors.As(err, &refused) || refused.Status != http.StatusNotFound {
		t.Fatalf("marking a book without a visible edition = %v, want 404", err)
	}

	f.mark(f.book, true)
	f.wantFinished("with nothing used and the shown edition out of reach", f.audiobook)
	f.mark(f.book, false)
	f.wantFinished("after unmarking")

	if err := f.store.SetProgressAt(ctx, f.profile, f.audiobook, 60, 6000, false, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO ebook_reader_progress (user_id, profile_id, content_id, file_id, location, progress, updated_at)
		SELECT $1, $2, $3, id, 'here', 0.4, now() FROM media_files WHERE content_id = $3`, f.user, f.profile, f.ebook)
	// The recording out of reach was used after both, for another version.
	if err := f.store.SetProgressAt(ctx, f.profile, f.away, 456, 1234, false, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE user_watch_progress SET last_edition_key = 'hidden' WHERE user_id = $1 AND media_item_id = $2`, f.user, f.away)
	if detail := f.page(); detail == nil || !detail.IsInProgress || detail.PositionSeconds != 0.4 || detail.LastEditionKey != nil {
		t.Fatalf("the book's page = %+v, want the position in the ebook, the last visible edition used", detail)
	}
	f.mark(f.book, true)
	f.wantFinished("with the ebook used last", f.ebook)

	f.mark(f.audiobook, true)
	if err := f.store.MarkWatched(ctx, f.profile, f.away, 6000); err != nil {
		t.Fatal(err)
	}
	f.wantFinished("with every edition finished", f.audiobook, f.ebook, f.away)
	var told []string
	f.items.EventsHub = evt.NewHub("test", &cache.NoopEventBus{})
	events, stop := f.items.EventsHub.Subscribe()
	view, err := f.items.SetWatchedState(ctx, f.user, f.profile, f.book, false, false, f.viewer)
	if err != nil || view.AffectedCount != 2 {
		t.Fatalf("unmarking = %+v, %v; want the two visible editions counted", view, err)
	}
	stop()
	for event := range events {
		told = append(told, event.Data.String())
	}
	if len(told) != 3 || strings.Contains(strings.Join(told, ""), f.away) {
		t.Fatalf("events = %q, want the book and its two visible editions", told)
	}
	f.wantFinished("after unmarking a book with an edition out of reach")
	if err := f.store.MarkWatched(ctx, f.profile, f.away, 6000); err != nil {
		t.Fatal(err)
	}
	f.wantFinished("with only an edition out of reach finished", f.away)
	if detail := f.page(); detail.DurationSeconds != 0 || detail.IsInProgress {
		t.Fatalf("the book's page = %+v, want nothing but that it is finished", detail)
	}
	f.mark(f.book, false)
	f.wantFinished("after unmarking that")
}

// The batch does the same beside other titles.
func TestWatchedBatchTakesBooksDB(t *testing.T) {
	f := newBookFixture(t)
	batch := func(watched, unwatched []string) {
		t.Helper()
		if err := f.items.ApplyWatchedBatch(t.Context(), f.user, f.profile, watched, unwatched, f.viewer); err != nil {
			t.Fatal(err)
		}
	}
	batch([]string{f.book, f.movie}, nil)
	f.wantFinished("after a batch", f.audiobook)
	f.mark(f.ebook, true)
	batch([]string{f.movie}, []string{f.book})
	f.wantFinished("after a batch cleared the book")
	f.exec(`INSERT INTO ebook_reader_progress (user_id, profile_id, content_id, file_id, location, progress, updated_at)
		SELECT $1, $2, $3, id, 'here', 0.4, now() FROM media_files WHERE content_id = $3`, f.user, f.profile, f.ebook)
	batch([]string{f.book}, nil)
	f.wantFinished("after a batch with the ebook used last", f.ebook)
	var refused *APIError
	if err := f.items.ApplyWatchedBatch(t.Context(), f.user, f.profile, []string{f.movie, f.book}, nil, f.outsider); !errors.As(err, &refused) || refused.Status != http.StatusNotFound {
		t.Fatalf("a batch with a book out of reach = %v, want 404", err)
	}

	// The ebook the book would mark has no file left, so nothing is written.
	batch(nil, []string{f.book, f.movie})
	f.exec(`DELETE FROM ebook_reader_progress WHERE user_id = $1`, f.user)
	f.exec(`UPDATE book_works SET source_edition_id = $1 WHERE work_content_id = $2`, f.ebook, f.book)
	f.exec(`DELETE FROM media_files WHERE content_id = $1`, f.ebook)
	if err := f.items.ApplyWatchedBatch(t.Context(), f.user, f.profile, []string{f.movie, f.book}, nil, f.viewer); err == nil {
		t.Fatal("a batch marked an ebook without a file")
	}
	if progress, err := f.store.GetProgress(t.Context(), f.profile, f.movie); err != nil || progress != nil {
		t.Fatalf("the movie of a refused batch = %+v, %v; want it unmarked", progress, err)
	}
}

// Finishing any edition takes the book off the watchlist, whichever edition
// put it there.
func TestFinishingAnEditionClearsTheWatchlistDB(t *testing.T) {
	f := newBookFixture(t)
	for finished, listed := range map[string]string{f.audiobook: f.ebook, f.ebook: f.book} {
		if _, err := f.store.AddToWatchlist(t.Context(), f.profile, listed); err != nil {
			t.Fatal(err)
		}
		f.mark(finished, true)
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) { //nolint:forbidigo // the removal runs in the background and reports to nobody
			on, err := f.store.InWatchlist(t.Context(), f.profile, f.book)
			if err != nil {
				t.Fatal(err)
			}
			if !on {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the book is still on the watchlist after %s was finished", finished)
			}
		}
	}
}

// Removing a book from history removes the plays of the editions the viewer may
// see.
func TestRemovingABookFromHistoryDB(t *testing.T) {
	f := newBookFixture(t)
	for _, id := range []string{f.audiobook, f.away} {
		if err := f.store.AddHistory(t.Context(), userstore.WatchHistoryEntry{ID: id, ProfileID: f.profile, MediaItemID: id, WatchedAt: time.Now().UTC().Format(time.RFC3339), Completed: true}); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.personal.RemoveHistory(t.Context(), f.user, f.profile, f.viewer, []HistoryRemovalTarget{{ContentID: f.book}}); err != nil {
		t.Fatal(err)
	}
	entries, err := f.store.ListHistory(t.Context(), f.profile, 10, 0)
	if err != nil || len(entries) != 1 || entries[0].MediaItemID != f.away {
		t.Fatalf("history = %+v, %v; want only the edition out of reach", entries, err)
	}
	if err := f.personal.RemoveHistory(t.Context(), f.user, f.profile, f.outsider, []HistoryRemovalTarget{{ContentID: f.book}}); err == nil {
		t.Fatal("a viewer without access removed the book from history")
	}
}

// A rating is the book's whichever edition a client names.
func TestRatingAnEditionRatesTheBookDB(t *testing.T) {
	f := newBookFixture(t)
	ctx := t.Context()
	want := func(when string, score int) {
		t.Helper()
		for _, id := range []string{f.audiobook, f.ebook, f.book} {
			got, err := f.ratings.Get(ctx, f.user, f.profile, id)
			if err != nil || (got == nil) != (score == 0) || got != nil && (got.Score != score || got.MediaItemID != id) {
				t.Fatalf("%s, the rating by %s = %+v, %v; want %d", when, id, got, err, score)
			}
		}
	}
	if err := f.ratings.Set(ctx, f.user, f.profile, f.audiobook, 6); err != nil {
		t.Fatal(err)
	}
	want("after rating an edition", 6)
	if err := f.ratings.PatchBatch(ctx, f.user, f.profile, []catalog.RatingBatchEntry{{MediaItemID: f.audiobook, Score: 2}, {MediaItemID: f.ebook, Score: 9}}, nil); err != nil {
		t.Fatal(err)
	}
	want("after a batch that rates two editions", 9)
	if err := f.ratings.Delete(ctx, f.user, f.profile, f.ebook); err != nil {
		t.Fatal(err)
	}
	want("after a delete by the other edition", 0)

	// While a delete by the ebook waits for the rating, someone moves the ebook to
	// another book. That waits for the delete, which takes one of the two ratings.
	other := f.profile + "-other-book"
	f.exec(`INSERT INTO media_items (content_id, type, title) VALUES ($1, 'book', 'Another Road')`, other)
	for _, book := range []string{f.book, other} {
		if err := f.ratings.Set(ctx, f.user, f.profile, book, 7); err != nil {
			t.Fatal(err)
		}
	}
	gate, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gate.Rollback(context.Background()) }()
	if _, err := gate.Exec(ctx, `SELECT 1 FROM user_ratings WHERE user_id = $1 AND media_item_id = $2 FOR UPDATE`, f.user, f.book); err != nil {
		t.Fatal(err)
	}
	deleted, moved := make(chan error, 1), make(chan error, 1)
	go func() { deleted <- f.ratings.Delete(ctx, f.user, f.profile, f.ebook) }()
	deleter := f.waitingFor(gate.Conn().PgConn().PID())
	go func() {
		moved <- pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SELECT 1 FROM media_items WHERE content_id = $1 FOR UPDATE`, f.ebook); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE book_editions SET work_content_id = $2 WHERE edition_content_id = $1`, f.ebook, other)
			return err
		})
	}()
	f.waitingFor(deleter)
	if err := gate.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(<-deleted, <-moved); err != nil {
		t.Fatal(err)
	}
	var left int
	f.scan(&left, `SELECT count(*) FROM user_ratings WHERE user_id = $1`, f.user)
	if left != 1 {
		t.Fatalf("%d ratings are left after one delete, want 1", left)
	}
}

// waitingFor returns a backend that waits for a lock pid holds, once there is one.
func (f *bookFixture) waitingFor(pid uint32) (waiting uint32) {
	f.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); waiting == 0; time.Sleep(2 * time.Millisecond) { //nolint:forbidigo // polls pg_blocking_pids, which cannot be waited on
		f.scan(&waiting, `SELECT COALESCE((SELECT pid FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)) LIMIT 1), 0)`, pid)
		if time.Now().After(deadline) {
			f.t.Fatal("nothing waits for the lock")
		}
	}
	return waiting
}

// rename gives the book another ID, as one that took its catalog ID has.
func (f *bookFixture) rename() (now string) {
	f.t.Helper()
	ctx := context.Background()
	now = f.book + "-new"
	if err := pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
		if err := reattribute.MoveRenamedBook(ctx, tx, f.book, now); err != nil {
			return err
		}
		_, err := catalog.RenameContentIDsTx(ctx, tx, []string{f.book}, []string{now})
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
	return now
}

// A person's collections take a book by the ID it had when they read it, and
// tell nothing about an edition they may not see.
func TestCollectionsFollowOldBookIDsDB(t *testing.T) {
	f := newBookFixture(t)
	ctx := t.Context()
	h := NewCollectionHandler(pgstore.NewPostgresProvider(f.pool))
	h.Executor = &catalog.QueryExecutor{Pool: f.pool}
	shelf, err := f.store.CreateCollection(ctx, userstore.CreateCollectionInput{CreatorProfileID: f.profile, Name: "Shelf"})
	if err != nil {
		t.Fatal(err)
	}
	now := f.rename()
	want := func(when string, err error, members ...string) {
		t.Helper()
		items, listErr := f.store.ListCollectionItems(ctx, shelf.ID)
		var got []string
		for _, item := range items {
			got = append(got, item.MediaItemID)
		}
		if err != nil || listErr != nil || !slices.Equal(got, members) {
			t.Fatalf("%s = %v; members = %q, %v; want %q", when, err, got, listErr, members)
		}
	}
	want("adding by the old ID", h.AddPersonalCollectionItemWithAccess(ctx, f.user, f.profile, shelf.ID, f.book, 0, f.viewer), now)
	want("removing by it", h.RemovePersonalCollectionItemWithAccess(ctx, f.user, f.profile, shelf.ID, f.book, f.viewer))
	added, err := h.AddPersonalCollectionItemsWithAccess(ctx, f.user, f.profile, shelf.ID, []string{f.movie, f.book, f.away, f.profile + "-none"}, f.viewer)
	want("adding several", err, f.movie, now)
	if !slices.Equal(added.Added, []string{f.movie, f.book}) || len(added.Skipped) != 2 {
		t.Fatalf("adding several = %+v, want the movie and the book added, the rest not found", added)
	}
	want("reordering", h.ReorderPersonalCollectionItemsWithAccess(ctx, f.user, f.profile, shelf.ID, []string{f.book, f.movie}, f.viewer), now, f.movie)
	want("taking it out", h.PatchPersonalCollectionItemsWithAccess(ctx, f.user, f.profile, shelf.ID, nil, []string{f.book}, f.viewer), f.movie)
	want("putting it back", h.PatchPersonalCollectionItemsWithAccess(ctx, f.user, f.profile, shelf.ID, []string{f.book}, []string{f.movie}, f.viewer), now)
	for _, viewer := range []struct {
		id     string
		access catalog.AccessFilter
	}{{f.away, f.viewer}, {f.book, f.outsider}} {
		err := h.AddPersonalCollectionItemWithAccess(ctx, f.user, f.profile, shelf.ID, viewer.id, 0, viewer.access)
		if problem, ok := errors.AsType[*APIError](err); !ok || problem.Status != http.StatusNotFound {
			t.Fatalf("adding %s out of reach = %v, want not found", viewer.id, err)
		}
	}
}

// A server collection holds the book, whichever edition an admin names, and by
// the ID it had before.
func TestServerCollectionsHoldBooksDB(t *testing.T) {
	f := newBookFixture(t)
	ctx := t.Context()
	repo := catalog.NewLibraryCollectionRepository(f.pool)
	h := NewLibraryCollectionHandler(repo, nil, catalog.NewItemRepository(f.pool), nil)
	id := f.profile + "-shelf"
	f.exec(`INSERT INTO library_collections (id, slug, library_id, title, collection_type) VALUES ($1, $1, $2, 'Shelf', 'manual')`, id, f.viewer.AllowedLibraryIDs[0])
	want := func(when string, members ...string) {
		t.Helper()
		var got []string
		f.scan(&got, `SELECT COALESCE(array_agg(media_item_id ORDER BY position), '{}') FROM library_collection_items WHERE collection_id = $1`, id)
		if !slices.Equal(got, members) {
			t.Fatalf("%s, members = %q, want %q", when, got, members)
		}
	}
	if err := h.AddAdminCollectionItem(ctx, id, f.audiobook, 0); err != nil {
		t.Fatal(err)
	}
	if err := h.AddAdminCollectionItem(ctx, id, f.movie, 1); err != nil {
		t.Fatal(err)
	}
	want("after adding a recording", f.book, f.movie)
	if err := h.ReorderAdminCollectionItems(ctx, id, []string{f.movie, f.ebook}); err != nil {
		t.Fatal(err)
	}
	want("after a reorder by the ebook", f.movie, f.book)
	if _, err := h.PatchAdminCollectionItems(ctx, id, nil, []AdminCollectionItemRef{{ContentID: f.audiobook}}); err != nil {
		t.Fatal(err)
	}
	want("after a patch removed a recording", f.movie)
	if _, err := h.ReplaceAdminCollectionItems(ctx, id, []AdminCollectionItemRef{{ContentID: f.ebook}}); err != nil {
		t.Fatal(err)
	}
	want("after a replacement", f.book)
	if err := h.RemoveAdminCollectionItem(ctx, id, f.ebook); err != nil {
		t.Fatal(err)
	}
	want("after removing the ebook")

	now := f.rename()
	refs := func(ids ...string) (out []AdminCollectionItemRef) {
		for _, id := range ids {
			out = append(out, AdminCollectionItemRef{ContentID: id})
		}
		return out
	}
	if err := h.AddAdminCollectionItem(ctx, id, f.book, 0); err != nil {
		t.Fatal(err)
	}
	want("after adding the book by its old ID", now)
	got, err := h.ReplaceAdminCollectionItems(ctx, id, refs(f.book, f.movie, f.ebook))
	if err != nil || got.Matched != 2 || got.Unmatched != 0 {
		t.Fatalf("a replacement by the old ID = %+v, %v; want both titles matched", got, err)
	}
	want("after a replacement by the old ID", now, f.movie)
	if err := h.ReorderAdminCollectionItems(ctx, id, []string{f.movie, f.book}); err != nil {
		t.Fatal(err)
	}
	want("after a reorder by the old ID", f.movie, now)
	if _, err := h.PatchAdminCollectionItems(ctx, id, refs(f.audiobook), refs(f.book)); err == nil {
		t.Fatal("a patch added and removed the same book")
	}
	if _, err := h.PatchAdminCollectionItems(ctx, id, nil, refs(f.book)); err != nil {
		t.Fatal(err)
	}
	want("after a patch removed the old ID", f.movie)
	if _, err := h.PatchAdminCollectionItems(ctx, id, refs(f.book), nil); err != nil {
		t.Fatal(err)
	}
	want("after a patch added the old ID", f.movie, now)
}

// A Continue card is an edition with its book's title, in the profile's language
// when the book has it. When that title comes from an edition the viewer may not
// see, the card has its own, and says nothing of the other.
func TestContinueCardShowsItsBookDB(t *testing.T) {
	f := newBookFixture(t)
	ctx := t.Context()
	f.exec(`UPDATE media_items SET title = CASE content_id WHEN $1 THEN 'The Book' ELSE 'A Recording' END WHERE content_id IN ($1, $2)`, f.book, f.audiobook)
	for id, title := range map[string]string{f.book: "Das Buch", f.audiobook: "Eine Aufnahme"} {
		if err := catalog.NewMediaItemLocalizationRepository(f.pool).Upsert(ctx, &models.MediaItemLocalization{ContentID: id, Language: "de", Title: title}); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.store.SetProgressAt(ctx, f.profile, f.audiobook, 60, 600, false, time.Now()); err != nil {
		t.Fatal(err)
	}
	fetcher := sections.NewFetcher(f.pool)
	fetcher.StoreProvider = pgstore.NewPostgresProvider(f.pool)
	h := NewSectionHandler(nil, fetcher)
	h.DetailSvc = catalog.NewDetailService(catalog.NewItemRepository(f.pool), nil, nil, nil, nil)
	for shown, want := range map[string]struct{ english, german string }{
		f.ebook: {"The Book", "Das Buch"},
		f.away:  {"A Recording", "Eine Aufnahme"},
	} {
		f.exec(`UPDATE book_works SET source_edition_id = $2 WHERE work_content_id = $1`, f.book, shown)
		for language, title := range map[string]string{"en": want.english, "de": want.german} {
			viewer := f.viewer
			viewer.ProfilePreferredLanguage = language
			row, err := fetcher.FetchOne(ctx, sections.ResolvedSection{ID: "row", SectionType: sections.SectionContinueWatching, ItemLimit: 10, Config: sections.ContinueTypeConfig(sections.ContinueTypeListening)},
				nil, viewer.AllowedLibraryIDs, f.user, f.profile, viewer)
			if err != nil {
				t.Fatal(err)
			}
			cards := h.buildSections(ctx, []sections.SectionWithItems{row}, nil, viewer, imagesize.Request{}, false).Sections[0].Items
			if len(cards) != 1 || cards[0].ContentID != f.audiobook || cards[0].WorkID != f.book || cards[0].Title != title {
				t.Fatalf("with the title of %s in %s, cards = %+v; want the recording as %q", shown, language, cards, title)
			}
		}
	}
}
