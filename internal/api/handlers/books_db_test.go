package handlers

import (
	"context"
	"encoding/json"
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

	"github.com/Silo-Server/silo-server/internal/access"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/bookworks"
	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/catalog/reattribute"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/imagesize"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/metadata/translation"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
	"github.com/Silo-Server/silo-server/internal/watchlist"
	"github.com/Silo-Server/silo-server/internal/watchstate"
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
	f.exec(`UPDATE book_editions SET shown_order = array_position($2::text[], edition_content_id) WHERE work_content_id = $1`, f.book, []string{f.away, f.ebook, f.audiobook})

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

// addRecordings gives the recordings the files that the fixture leaves out.
func (f *bookFixture) addRecordings() {
	f.t.Helper()
	f.exec(`INSERT INTO media_files (content_id, media_folder_id, file_path, container)
		SELECT content_id, media_folder_id, '/' || content_id || '.m4b', 'm4b' FROM media_item_libraries WHERE content_id = ANY($1)`, []string{f.audiobook, f.away})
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
	f.addRecordings()
	ctx := t.Context()
	var refused *APIError
	if _, err := f.items.SetWatchedState(ctx, f.user, f.profile, f.book, true, true, f.outsider); !errors.As(err, &refused) || refused.Status != http.StatusNotFound {
		t.Fatalf("marking a book without a visible edition = %v, want 404", err)
	}

	f.mark(f.book, true)
	f.wantFinished("with nothing used and the shown edition out of reach", f.audiobook)
	f.mark(f.book, false)
	f.wantFinished("after unmarking")
	inEbooks := f.viewer
	inEbooks.BookFormat = itemTypeEbook
	var finished [2]time.Time
	for i := range finished {
		if _, err := f.items.SetWatchedState(ctx, f.user, f.profile, f.book, true, true, inEbooks); err != nil {
			t.Fatal(err)
		}
		f.scan(&finished[i], `SELECT updated_at FROM ebook_reader_progress WHERE user_id = $1 AND content_id = $2`, f.user, f.ebook)
	}
	f.wantFinished("from a card in a list of ebooks", f.ebook)
	if !finished[0].Equal(finished[1]) {
		t.Errorf("a second mark moved the day it was finished from %v to %v", finished[0], finished[1])
	}
	f.mark(f.book, false)
	f.wantFinished("after unmarking the ebook")
	f.exec(`DELETE FROM ebook_reader_progress WHERE user_id = $1`, f.user)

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
	if detail := f.page(); detail == nil || !detail.IsInProgress || detail.PositionSeconds != 0 || detail.DurationSeconds != 0 || detail.LastEditionKey != nil {
		t.Fatalf("the book's page = %+v, want no time: the last visible edition used is the ebook", detail)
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

	// The play button opens the ebook once the recording's file is gone.
	if err := f.store.SetProgressAt(ctx, f.profile, f.audiobook, 60, 6000, false, time.Now().Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE media_files SET missing_since = now() WHERE content_id = $1`, f.audiobook)
	if detail := f.page(); detail == nil || detail.PositionSeconds != 0 {
		t.Fatalf("the book's page = %+v, want no position in a recording that is gone", detail)
	}
	f.mark(f.book, true)
	f.wantFinished("with the recording used last gone", f.ebook)
}

// The batch does the same beside other titles.
func TestWatchedBatchTakesBooksDB(t *testing.T) {
	f := newBookFixture(t)
	f.addRecordings()
	batch := func(watched, unwatched []string) {
		t.Helper()
		if err := f.items.ApplyWatchedBatch(t.Context(), f.user, f.profile, watched, unwatched, f.viewer); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.store.SetProgressAt(t.Context(), f.profile, f.audiobook, 60, 6000, false, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	batch([]string{f.book, f.movie}, nil)
	f.wantFinished("after a batch with the recording used last", f.audiobook)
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

	// Only the ebook is left in reach, without a file. It cannot be marked like that, so
	// nothing is written.
	batch(nil, []string{f.book, f.movie})
	f.exec(`DELETE FROM ebook_reader_progress WHERE user_id = $1`, f.user)
	f.exec(`DELETE FROM media_item_libraries WHERE content_id = $1`, f.audiobook)
	f.exec(`DELETE FROM media_files WHERE content_id = $1`, f.ebook)
	if err := f.items.ApplyWatchedBatch(t.Context(), f.user, f.profile, []string{f.movie, f.book}, nil, f.viewer); err == nil {
		t.Fatal("a batch marked an ebook without a file")
	}
	if progress, err := f.store.GetProgress(t.Context(), f.profile, f.movie); err != nil || progress != nil {
		t.Fatalf("the movie of a refused batch = %+v, %v; want it unmarked", progress, err)
	}
}

// Marking a book finished in a library that keeps versions to itself marks the edition
// its page opens there, one by one and in a batch.
func TestBookMarkFollowsItsLibraryDB(t *testing.T) {
	f := newBookFixture(t)
	f.addRecordings()
	library, elsewhere := f.viewer.AllowedLibraryIDs[0], 0
	f.scan(&elsewhere, `SELECT media_folder_id FROM media_item_libraries WHERE content_id = $1`, f.away)
	f.exec(`UPDATE media_item_libraries SET media_folder_id = $1 WHERE content_id = $2`, elsewhere, f.audiobook)
	f.exec(`UPDATE media_files SET media_folder_id = $1 WHERE content_id = $2`, elsewhere, f.audiobook)
	open := catalog.AccessFilter{PresentationLibraryID: &library}
	scoped, nowhere := open, open
	scoped.ScopeFilesToLibrary = true
	nowhere.ScopeFilesToLibrary, nowhere.PresentationLibraryID = true, &f.outsider.AllowedLibraryIDs[0]
	marks := map[string]func(played bool, filter catalog.AccessFilter) error{
		"one": func(played bool, filter catalog.AccessFilter) error {
			_, err := f.items.SetWatchedState(t.Context(), f.user, f.profile, f.book, played, played, filter)
			return err
		},
		"a batch": func(played bool, filter catalog.AccessFilter) error {
			watched, unwatched := []string{f.book, f.movie}, []string(nil)
			if !played {
				watched, unwatched = unwatched, watched
			}
			return f.items.ApplyWatchedBatch(t.Context(), f.user, f.profile, watched, unwatched, filter)
		},
	}
	for name, mark := range marks {
		for _, opened := range []struct {
			when   string
			filter catalog.AccessFilter
			want   string
		}{
			{"in the library of the ebook", scoped, f.ebook},
			{"there, with versions of all libraries", open, f.away},
			{"in a library without the book", nowhere, f.away},
		} {
			if err := mark(true, opened.filter); err != nil {
				t.Fatalf("%s, opened %s: %v", name, opened.when, err)
			}
			f.wantFinished(name+", opened "+opened.when, opened.want)
			if err := mark(false, opened.filter); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// A batch is refused when it marks a book one way and an edition the other, finished
// or not.
func TestBatchRefusesABookAgainstItsEditionDB(t *testing.T) {
	f := newBookFixture(t)
	f.addRecordings()
	for _, finished := range []bool{false, true} {
		f.mark(f.audiobook, finished)
		before, _ := f.finished()
		for _, lists := range [][2]string{{f.audiobook, f.book}, {f.book, f.audiobook}} {
			var refused *APIError
			err := f.items.ApplyWatchedBatch(t.Context(), f.user, f.profile, []string{lists[0]}, []string{lists[1]}, f.viewer)
			if !errors.As(err, &refused) || refused.Status != http.StatusUnprocessableEntity {
				t.Errorf("watched %s and unwatched %s = %v, want 422", lists[0], lists[1], err)
			}
		}
		f.wantFinished("after refused batches", before...)
	}
}

// completions records the items that a completion observer hears about.
type completions struct{ ids []string }

func (c *completions) HandleWatchedCompleted(_ context.Context, _ int, _ string, ids []string) {
	c.ids = append(c.ids, ids...)
}

// The ebook of a book is part of the batch: it counts toward the limit, a batch that
// fails leaves it as it was, and one sent again does not finish it again.
func TestBatchWritesEbooksWithTheRestDB(t *testing.T) {
	f := newBookFixture(t)
	ctx := t.Context()
	heard := &completions{}
	batch := func(pool *pgxpool.Pool, watched, unwatched []string) error {
		provider := pgstore.NewPostgresProvider(pool)
		items := *f.items
		items.watchState = watchstate.NewService(provider).WithCompletionObserver(heard)
		return items.ApplyWatchedBatch(ctx, f.user, f.profile, watched, unwatched, f.viewer)
	}

	series := f.profile + "-series"
	f.exec(`INSERT INTO media_items (content_id, type, title, genres, default_metadata_language) VALUES ($1, 'series', 'The Long Show', '{}', 'en')`, series)
	f.exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, series, f.viewer.AllowedLibraryIDs[0])
	f.exec(`INSERT INTO seasons (content_id, series_id, season_number, title, default_metadata_language) VALUES ($1 || '-1', $1, 1, 'Season 1', 'en')`, series)
	f.exec(`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title, default_metadata_language)
		SELECT $1 || '-1-' || n, $1, $1 || '-1', 1, n, 'Episode', 'en' FROM generate_series(1, $2::int) n`, series, MaxWatchedBatchExpandedLeaves)
	// The triggers for so many rows take half a minute, and nothing here reads what they
	// write.
	if err := pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`)
		if err == nil {
			_, err = tx.Exec(ctx, `INSERT INTO episode_libraries (episode_id, media_folder_id) SELECT content_id, $2 FROM episodes WHERE series_id = $1`, series, f.viewer.AllowedLibraryIDs[0])
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	refusedByLimit := func(when string, err error) {
		t.Helper()
		var refused *APIError
		if !errors.As(err, &refused) || refused.Status != http.StatusUnprocessableEntity {
			t.Errorf("%s, the batch = %v, want 422", when, err)
		}
		f.wantFinished(when)
	}
	refusedByLimit("with an ebook and as many episodes as the limit", batch(f.pool, []string{f.book}, []string{series}))

	// Two episodes without a file count only once they are watched, which happens right
	// before the transaction.
	f.exec(`DELETE FROM episode_libraries WHERE episode_id IN ($1 || '-1-1', $1 || '-1-2')`, series)
	refusedByLimit("with two episodes watched meanwhile", batch(interleavedBatchPool(t, f.pool, func() {
		for _, episode := range []string{series + "-1-1", series + "-1-2"} {
			if err := f.store.MarkWatched(ctx, f.profile, episode, 60); err != nil {
				t.Fatal(err)
			}
		}
	}), []string{f.book}, []string{series}))

	// The ebook cannot be finished once its file is gone.
	if err := batch(interleavedBatchPool(t, f.pool, func() { f.exec(`DELETE FROM media_files WHERE content_id = $1`, f.ebook) }), []string{f.book, f.movie}, nil); err == nil {
		t.Error("a batch finished an ebook without a file")
	}
	if progress, err := f.store.GetProgress(ctx, f.profile, f.movie); err != nil || progress != nil {
		t.Errorf("the movie of a failed batch = %+v, %v; want it unmarked", progress, err)
	}
	f.exec(`INSERT INTO media_files (content_id, media_folder_id, file_path, container) VALUES ($1, $2, $1 || '.epub', 'epub')`, f.ebook, f.viewer.AllowedLibraryIDs[0])
	if len(heard.ids) != 0 {
		t.Errorf("failed batches finished %q", heard.ids)
	}

	var first, again time.Time
	for _, at := range []*time.Time{&first, &again} {
		if err := batch(f.pool, []string{f.book, f.movie}, nil); err != nil {
			t.Fatal(err)
		}
		f.scan(at, `SELECT updated_at FROM ebook_reader_progress WHERE content_id = $1`, f.ebook)
	}
	if !again.Equal(first) || !slices.Equal(slices.Sorted(slices.Values(heard.ids)), []string{f.ebook, f.movie}) {
		t.Errorf("the ebook was finished at %v, then at %v; observers heard of %q, want each title once", first, again, heard.ids)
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

// Removing a book from history removes the plays of all its editions, also of one the
// viewer may not see now: its card showed that play too. No event names that edition.
func TestRemovingABookFromHistoryDB(t *testing.T) {
	f := newBookFixture(t)
	f.played(f.away, time.Hour)
	if card := f.history(f.viewer); len(card) != 1 || card[0].Item.ContentID != f.book {
		t.Fatalf("history = %+v, want the book", card)
	}
	f.played(f.audiobook, 2*time.Hour)
	remove := func(viewer catalog.AccessFilter) error {
		return f.personal.RemoveHistory(t.Context(), f.user, f.profile, viewer, []HistoryRemovalTarget{{ContentID: f.book}})
	}
	if err := remove(f.outsider); err == nil {
		t.Fatal("a viewer without access removed the book from history")
	}
	f.personal.EventsHub = evt.NewHub("test", &cache.NoopEventBus{})
	events, stop := f.personal.EventsHub.Subscribe()
	if err := remove(f.viewer); err != nil {
		t.Fatal(err)
	}
	stop()
	for event := range events {
		if strings.Contains(event.Data.String(), f.away) {
			t.Errorf("event %s names an edition out of reach", event.Data)
		}
	}
	if cards := f.history(f.viewer); len(cards) != 0 {
		t.Fatalf("after removing the book, history = %+v", cards)
	}
}

// The collections of an edition are those that hold its book.
func TestEditionIsInTheCollectionsOfItsBookDB(t *testing.T) {
	f := newBookFixture(t)
	ctx := t.Context()
	items := catalog.NewItemRepository(f.pool)
	library := NewLibraryCollectionHandler(catalog.NewLibraryCollectionRepository(f.pool), nil, items, nil)
	library.FolderRepo = catalog.NewFolderRepository(f.pool)
	library.Executor = &catalog.QueryExecutor{Pool: f.pool}
	id := f.profile + "-shelf"
	f.exec(`INSERT INTO library_collections (id, slug, library_id, title, collection_type) VALUES ($1, $1, $2, 'Shelf', 'manual')`, id, f.viewer.AllowedLibraryIDs[0])
	for i, member := range []string{f.audiobook, f.movie} {
		if err := library.AddAdminCollectionItem(ctx, id, member, i); err != nil {
			t.Fatal(err)
		}
	}
	resolver := catalog.NewCatalogResolver(catalog.NewBrowseRepository(f.pool), items).WithUserStoreProvider(f.items.storeProvider)
	service := &ItemCollections{Cards: &CollectionRowCards{Library: library}, Items: items, Books: f.items.books, Browser: NewCatalogHandler(resolver, f.items)}
	viewer := ItemViewer{UserID: f.user, ProfileID: f.profile, Access: f.viewer}
	for _, item := range []string{f.book, f.audiobook, f.ebook} {
		got, err := service.ItemCollections(ctx, viewer, f.user, item)
		if err != nil || len(got.Cards) != 1 || got.Cards[0].ID != id || len(got.Preview) != 1 || got.Preview[0].ContentID != f.movie {
			t.Errorf("collections of %s = %+v, %v; want the shelf with the movie", item, got, err)
		}
	}
	if _, err := service.ItemCollections(ctx, viewer, f.user, f.away); err == nil {
		t.Error("an edition out of reach has collections")
	}
}

// A position on a book is refused, and the rest of the upload is kept: no edition could
// resume there.
func TestSyncRefusesProgressOnABookDB(t *testing.T) {
	f := newBookFixture(t)
	h := NewProgressHandler(f.items.storeProvider)
	h.LibraryLookup = catalog.NewLibraryItemRepository(f.pool)
	h.Books = f.items.books
	update := func(id string) ProgressSyncUpdate {
		return ProgressSyncUpdate{MediaItemID: id, Position: 450, Duration: 6000, CheckAccess: true}
	}
	sync := func(viewer catalog.AccessFilter) []ProgressSyncResultView {
		t.Helper()
		ctx := access.SetScope(t.Context(), access.Scope{AllowedLibraryIDs: viewer.AllowedLibraryIDs})
		results, err := h.SyncProgress(ctx, f.user, f.profile, []ProgressSyncUpdate{update(f.book), update(f.audiobook)})
		if err != nil || len(results) != 2 {
			t.Fatalf("results = %+v, %v; want two", results, err)
		}
		return results
	}
	if got := sync(f.viewer); got[0].FailureStatus != http.StatusUnprocessableEntity || got[1].Status != "ok" {
		t.Errorf("results = %+v, want the book refused and the recording saved", got)
	}
	if progress, err := f.store.GetProgress(t.Context(), f.profile, f.book); err != nil || progress != nil {
		t.Errorf("progress on the book = %+v, %v; want none", progress, err)
	}
	if got := sync(f.outsider); got[0].FailureStatus != http.StatusNotFound {
		t.Errorf("results out of reach = %+v, want a book that is not found", got)
	}
}

// The reader's writes on a book are refused too, as what they are.
func TestReaderRefusesABookDB(t *testing.T) {
	f := newBookFixture(t)
	ctx := t.Context()
	h := NewEbookReaderHandler(&MediaFileAuthorizer{FileResolver: scanner.NewFileRepository(f.pool), ItemAccess: catalog.NewItemRepository(f.pool)})
	h.Books, h.ProgressStore, h.AnnotationStore = f.items.books, NewPGEbookReaderProgressStore(f.pool), NewPGEbookReaderAnnotationStore(f.pool)
	var file int
	f.scan(&file, `UPDATE media_files SET file_size = 1, base_type = 'ebook' WHERE content_id = $1 RETURNING id`, f.ebook)
	write := func(id string, viewer catalog.AccessFilter) (progress, annotation error) {
		_, progress = h.SaveReaderProgress(ctx, EbookReaderProgress{UserID: f.user, ProfileID: f.profile, ContentID: id, FileID: file, Location: "here", Progress: 0.4}, viewer)
		_, _, annotation = h.CreateReaderAnnotation(ctx, EbookAnnotationScope{UserID: f.user, ProfileID: f.profile, ContentID: id, Access: viewer}, "", EbookAnnotationCreate{Kind: "bookmark", Location: "here"})
		return progress, annotation
	}
	if progress, annotation := write(f.ebook, f.viewer); progress != nil || annotation != nil {
		t.Errorf("on the ebook: %v, %v", progress, annotation)
	}
	if progress, annotation := write(f.book, f.viewer); !errors.Is(progress, ErrBookNotEdition) || !errors.Is(annotation, ErrBookNotEdition) {
		t.Errorf("on the book: %v, %v; want both refused", progress, annotation)
	}
	if progress, annotation := write(f.book, f.outsider); !errors.Is(progress, catalog.ErrItemNotFound) || !errors.Is(annotation, catalog.ErrItemNotFound) {
		t.Errorf("on a book out of reach: %v, %v; want it not found", progress, annotation)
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
		f.exec(`UPDATE book_editions SET shown_order = CASE edition_content_id WHEN $2 THEN 1 ELSE 2 END WHERE work_content_id = $1`, f.book, shown)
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
			page := catalogBrowseView(&catalog.CatalogResult{SectionCardProgress: sectionRowItems(sections.SectionContinueWatching, row, sections.SectionWithItems{}, 10).Progress},
				[]itemListResponse{{ContentID: f.audiobook}})
			if page.Items[0].WorkID != f.book {
				t.Fatalf("on the full page of the row, the recording is of book %q, want %q", page.Items[0].WorkID, f.book)
			}
		}
	}
}

// A book is matched through its editions. Its own type is one no provider
// knows, so a search would find nothing and a match would write to the wrong
// item.
func TestMatchRefusesBooksDB(t *testing.T) {
	f := newBookFixture(t)
	ctx := t.Context()
	provider := &fakeMatchMetadataService{processResult: &metadata.ProcessResult{ContentID: f.ebook, Updated: true}}
	h := NewAdminMatchHandler(catalog.NewItemRepository(f.pool), &PoolFolderLookup{Pool: f.pool}, provider)
	actions := map[string]func(id string) error{
		"hints": func(id string) error { _, err := h.AdminItemMatchHints(ctx, id, nil); return err },
		"search": func(id string) error {
			_, err := h.SearchAdminItemMatches(ctx, id, AdminMatchSearchRequest{})
			return err
		},
		"apply": func(id string) error {
			_, err := h.ApplyAdminItemMatch(ctx, id, AdminMatchApplyRequest{ProviderIDs: map[string]string{"isbn": "9780441172719"}})
			return err
		},
	}
	for action, run := range actions {
		var refused *APIError
		if err := run(f.book); !errors.As(err, &refused) || refused.Status != http.StatusBadRequest || !strings.Contains(refused.Message, "ebook") {
			t.Errorf("%s of a book answered %v, want a refusal that names its editions", action, err)
		}
		if err := run(f.ebook); err != nil {
			t.Errorf("%s of an edition: %v", action, err)
		}
	}
	if provider.lastProcess.ContentID != f.ebook {
		t.Errorf("the match went to %q, want the edition", provider.lastProcess.ContentID)
	}
}

// expectedLinks is a linker that counts the links it was asked for and that are
// recorded as pending, as they have to be when the server stops before the link.
type expectedLinks struct {
	*bookworks.Service
	f        *bookFixture
	recorded int
}

func (l *expectedLinks) EnsureWork(ctx context.Context, id string) (string, error) {
	var recorded int
	l.f.scan(&recorded, `SELECT COUNT(*) FROM book_link_retries WHERE edition_content_id = $1`, id)
	l.recorded += recorded
	return l.Service.EnsureWork(ctx, id)
}

// Editing an edition's credits or text changes its book, which shows them. Both
// are announced, so that cached rows drop the book's card.
func TestEditingAnEditionUpdatesItsBookDB(t *testing.T) {
	f := newBookFixture(t)
	ctx := t.Context()
	f.exec(`UPDATE book_works SET chosen_edition_id = $2 WHERE work_content_id = $1`, f.book, f.audiobook)
	bus := &changedItemsBus{}
	h := &AdminHandler{pool: f.pool, EventBus: bus}
	h.DetailSvc = catalog.NewDetailService(catalog.NewItemRepository(f.pool), nil, nil, nil, bookFiles{f.pool})
	links := &expectedLinks{Service: bookworks.NewService(f.pool), f: f}
	h.DetailSvc.SetLiteraryWorkLinker(links)
	want := []string{f.audiobook, f.book}

	narrator := f.profile + " Narrator"
	f.t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM people WHERE name = $1`, narrator) })
	if err := h.ReplaceItemCredits(ctx, f.audiobook, models.PersonKindNarrator, []string{narrator}, nil); err != nil {
		t.Fatal(err)
	}
	var credited int
	f.scan(&credited, `SELECT COUNT(*) FROM item_people ip JOIN people p ON p.id = ip.person_id WHERE ip.content_id = $1 AND p.name = $2`, f.book, narrator)
	if credited != 1 || !slices.Equal(bus.changed, want) {
		t.Fatalf("after its edition's narrator was replaced, the book credits them %d times and %q changed; want once and %q", credited, bus.changed, want)
	}

	bus.changed = nil
	title := "The Longer Road"
	if _, err := h.UpdateCatalogItemMetadata(ctx, f.audiobook, UpdateItemMetadataRequest{Title: &title}, nil); err != nil {
		t.Fatal(err)
	}
	var shown string
	f.scan(&shown, `SELECT title FROM media_items WHERE content_id = $1`, f.book)
	if shown != title || !slices.Equal(bus.changed, want) {
		t.Fatalf("after its edition's title was edited, the book is %q and %q changed; want %q and %q", shown, bus.changed, title, want)
	}
	var pending int
	f.scan(&pending, `SELECT COUNT(*) FROM book_link_retries WHERE edition_content_id = $1`, f.audiobook)
	if links.recorded != 1 || pending != 0 {
		t.Fatalf("the link was recorded %d times before it was made and %d times after; want 1 and 0", links.recorded, pending)
	}
}

// The card of a book says which formats the viewer can open and describes the
// edition the profile used last, the same on a browse page, in a row, in a
// personal list and in a server collection. Beside an ebook it names the audiobook, for a device that cannot
// open the ebook. It says nothing of an edition the viewer may not see.
func TestBookCardsDescribeTheEditionUsedLastDB(t *testing.T) {
	f := newBookFixture(t)
	ctx := t.Context()
	f.personal.SetEbookReaderProgressStore(f.items.ebookProgressStore)
	f.addRecordings()
	f.exec(`UPDATE media_files SET duration = 474 WHERE content_id = $1`, f.ebook)
	f.exec(`UPDATE media_files SET duration = 36720 WHERE content_id = $1`, f.audiobook)
	used := time.Now().Add(-time.Hour)
	listen := func(id string, position float64) {
		t.Helper()
		used = used.Add(time.Minute)
		if err := f.store.SetProgressAt(ctx, f.profile, id, position, 36720, false, used); err != nil {
			t.Fatal(err)
		}
	}
	read := func(progress float64) {
		t.Helper()
		used = used.Add(time.Minute)
		f.exec(`INSERT INTO ebook_reader_progress (user_id, profile_id, content_id, file_id, location, progress, updated_at)
			SELECT $1, $2, content_id, id, 'here', $4, $5 FROM media_files WHERE content_id = $3
			ON CONFLICT (user_id, profile_id, content_id) DO UPDATE SET progress = EXCLUDED.progress, updated_at = EXCLUDED.updated_at`,
			f.user, f.profile, f.ebook, progress, used)
	}

	rows := NewSectionHandler(nil, sections.NewFetcher(f.pool))
	rows.StoreProvider, rows.EbookProgress, rows.Books = pgstore.NewPostgresProvider(f.pool), f.items.ebookProgressStore, f.items.books
	browse := &CatalogHandler{itemsH: f.items}
	collections := &LibraryCollectionHandler{Books: f.items.books, StoreProvider: rows.StoreProvider, EbookProgress: f.items.ebookProgressStore}
	member := f.viewer
	member.UserID, member.ProfileID = f.user, f.profile
	f.items.detailSvc = catalog.NewDetailService(catalog.NewItemRepository(f.pool), catalog.NewEpisodeRepository(f.pool), catalog.NewSeasonRepository(f.pool),
		catalog.NewPersonRepository(f.pool), bookFiles{f.pool})
	asProfile := apimw.SetProfileID(apimw.SetClaims(ctx, &auth.Claims{UserID: f.user}), f.profile)
	check := func(when, want string) {
		t.Helper()
		describe := func(card *BookCardView, position, duration *float64) string {
			if card == nil {
				return "nothing"
			}
			out := fmt.Sprintf("%v %s %ds %dp", card.Formats, card.Format, card.DurationSeconds, card.PageCount)
			if card.ProgressRatio != nil {
				out += fmt.Sprintf(" at %.0f%%", *card.ProgressRatio*100)
			}
			if position != nil {
				out += fmt.Sprintf(" %.0f of %.0f", *position, *duration)
			}
			if other := card.Audiobook; other != nil {
				out += fmt.Sprintf(", or %s %ds", strings.TrimPrefix(other.ContentID, strings.TrimSuffix(f.book, "book")), other.DurationSeconds)
				if other.ProgressRatio != nil {
					out += fmt.Sprintf(" at %.0f%%", *other.ProgressRatio*100)
				}
			}
			return out
		}
		got := map[string]string{}
		for _, card := range browse.catalogItemResponses(ctx, ItemViewer{UserID: f.user, ProfileID: f.profile, Access: f.viewer}, []*models.MediaItem{{ContentID: f.book, Type: itemTypeBook}}, "", "", nil, f.viewer) {
			got["browse"] = describe(card.Book, card.PositionSeconds, card.DurationSeconds)
		}
		row := sections.SectionWithItems{Items: []*models.MediaItem{{ContentID: f.movie, Type: itemTypeMovie}, {ContentID: f.book, Type: itemTypeBook}}}
		for _, card := range rows.buildSections(asProfile, []sections.SectionWithItems{row}, nil, f.viewer, imagesize.Request{}, false).Sections[0].Items {
			if card.ContentID == f.book {
				got["row"] = describe(card.Book, card.PositionSeconds, card.DurationSeconds)
			} else if card.Book != nil {
				t.Errorf("%s, the card of a movie has editions: %+v", when, card.Book)
			}
		}
		list, err := resolveItemsByIDs(f.personal, ctx, PersonalListViewer{UserID: f.user, ProfileID: f.profile, Access: f.viewer}, []string{f.book})
		if err != nil || len(list) != 1 {
			t.Fatalf("%s, the list = %+v, %v", when, list, err)
		}
		got["list"] = describe(list[0].Book, list[0].PositionSeconds, list[0].DurationSeconds)
		member := collections.itemListResponsesOf(ctx, []*models.MediaItem{f.item(f.book)}, member)[0]
		got["collection"] = describe(member.Book, member.PositionSeconds, member.DurationSeconds)
		batch, err := NewCatalogResourceHandler(f.items).ItemCardsBatch(asProfile, ItemViewer{UserID: f.user, ProfileID: f.profile, Access: f.viewer}, []string{f.book})
		if err != nil || len(batch.Items) != 1 {
			t.Fatalf("%s, the batch = %+v, %v", when, batch, err)
		}
		card := batch.Items[0].Book
		got["batch"] = describe(card, card.PositionSeconds, card.PositionOfSeconds)
		if opens := map[string]string{itemTypeAudiobook: f.audiobook, itemTypeEbook: f.ebook}[card.Format]; batch.Items[0].Detail.PlayContentID != opens {
			t.Errorf("%s, the batch card opens %q, want the %s it describes", when, batch.Items[0].Detail.PlayContentID, card.Format)
		}
		for _, where := range []string{"browse", "row", "list", "collection", "batch"} {
			if got[where] != want {
				t.Errorf("%s, the %s card says %q, want %q", when, where, got[where], want)
			}
		}
	}

	check("before it is opened", "[audiobook ebook] audiobook 36720s 0p")
	read(0.71)
	check("after reading", "[audiobook ebook] ebook 0s 474p at 71%, or 1-audio 36720s")
	listen(f.audiobook, 14688)
	check("after listening", "[audiobook ebook] audiobook 36720s 0p at 40% 14688 of 36720")
	listen(f.away, 30000)
	check("after listening to a hidden recording", "[audiobook ebook] audiobook 36720s 0p at 40% 14688 of 36720")
	read(1)
	check("after finishing the ebook", "[audiobook ebook] ebook 0s 474p, or 1-audio 36720s")
	listen(f.audiobook, 20000)
	check("after listening to a finished book", "[audiobook ebook] audiobook 36720s 0p")
	read(0.3)
	check("after reading it again", "[audiobook ebook] ebook 0s 474p at 30%, or 1-audio 36720s at 54%")
	// A list of one format is about that one.
	for format, opens := range map[string]string{itemTypeAudiobook: f.audiobook, itemTypeEbook: f.ebook} {
		narrowed := f.viewer.InBookFormat(format)
		row := []sections.SectionWithItems{{Items: []*models.MediaItem{{ContentID: f.book, Type: itemTypeBook}}}}
		card := rows.buildSections(asProfile, row, nil, narrowed, imagesize.Request{}, false).Sections[0].Items[0]
		listed := browse.catalogItemResponses(ctx, ItemViewer{UserID: f.user, ProfileID: f.profile, Access: f.viewer}, []*models.MediaItem{{ContentID: f.book, Type: itemTypeBook}}, "", format, nil, f.viewer)[0]
		if card.Book == nil || card.Book.Format != format || card.PlayContentID != opens || listed.Book.Format != format || listed.PlayContentID != opens || len(listed.Book.Formats) != 2 {
			t.Errorf("in a list of the format %s, the row card opens %q as %+v and the browse card %q as %+v", format, card.PlayContentID, card.Book, listed.PlayContentID, listed.Book)
		}
	}
	listen(f.audiobook, 25000)
	f.exec(`UPDATE media_files SET missing_since = now() WHERE content_id = $1`, f.audiobook)
	check("once the recording's file is gone", "[audiobook ebook] ebook 0s 474p at 30%")
	card := browse.catalogItemResponses(ctx, ItemViewer{UserID: f.user, ProfileID: f.profile, Access: f.viewer}, []*models.MediaItem{{ContentID: f.book, Type: itemTypeBook}}, "", itemTypeAudiobook, nil, f.viewer)[0]
	if card.Book.Format != itemTypeAudiobook || card.PlayContentID != "" {
		t.Errorf("in a list of audiobooks, the card of the book whose recording is gone opens %q as %+v", card.PlayContentID, card.Book)
	}
}

// A client opens the cards of a Home row in the one library that the row names. When
// versions are kept to that library, the card shows a book as its page then does.
func TestRowCardsKeepToTheLibraryOfTheRowDB(t *testing.T) {
	f := newBookFixture(t)
	f.addRecordings()
	var elsewhere int
	f.scan(&elsewhere, `SELECT media_folder_id FROM media_item_libraries WHERE content_id = $1`, f.away)
	f.exec(`INSERT INTO ebook_reader_progress (user_id, profile_id, content_id, file_id, location, progress) SELECT $1, $2, content_id, id, 'here', 0.4 FROM media_files WHERE content_id = $3`,
		f.user, f.profile, f.ebook)
	rows := NewSectionHandler(nil, sections.NewFetcher(f.pool))
	rows.StoreProvider, rows.EbookProgress, rows.Books = pgstore.NewPostgresProvider(f.pool), f.items.ebookProgressStore, f.items.books
	asProfile := apimw.SetProfileID(apimw.SetClaims(t.Context(), &auth.Claims{UserID: f.user}), f.profile)
	for scoped, want := range map[bool]string{false: f.ebook, true: f.away} {
		viewer := catalog.AccessFilter{UserID: f.user, ProfileID: f.profile, ScopeFilesToLibrary: scoped}
		everywhere := sections.SectionWithItems{ResolvedSection: sections.ResolvedSection{ID: "everywhere"}, Items: []*models.MediaItem{{ContentID: f.book, Type: itemTypeBook}}}
		inLibrary := everywhere
		inLibrary.ID, inLibrary.Config = "in library", json.RawMessage(fmt.Sprintf(`{"filter_library_id":%d}`, elsewhere))
		built := rows.buildSections(asProfile, []sections.SectionWithItems{everywhere, inLibrary}, nil, viewer, imagesize.Request{}, false).Sections
		if got := []string{built[0].Items[0].PlayContentID, built[1].Items[0].PlayContentID}; !slices.Equal(got, []string{f.ebook, want}) {
			t.Errorf("versions kept to the library %t: the rows open %q, want the ebook read last and %q", scoped, got, want)
		}
	}
}

// A book whose title and cover come from an edition the viewer may not see is
// shown to them as the best one they may see, in every list of cards. That is also
// the edition its card describes and a mark finishes.
func TestCardsSayNothingOfAHiddenEditionDB(t *testing.T) {
	f := newBookFixture(t)
	ctx := t.Context()
	f.exec(`UPDATE media_items SET title = CASE content_id WHEN $1 THEN 'The Ebook' WHEN $2 THEN 'The Recording' ELSE 'Hidden' END,
		poster_path = 'local/' || content_id WHERE type <> 'movie' AND content_id LIKE $3 || '%'`, f.ebook, f.audiobook, f.profile)
	f.exec(`UPDATE media_items SET status = 'unmatched' WHERE content_id = $1`, f.audiobook)

	fetcher := sections.NewFetcher(f.pool)
	posters := &fakeItemPosters{}
	rows := NewSectionHandler(nil, fetcher)
	rows.Books = f.items.books
	recommended := &RecommendationsHandler{Fetcher: fetcher, Books: f.items.books}
	server := &LibraryCollectionHandler{Books: f.items.books}
	personal := NewCollectionHandler(pgstore.NewPostgresProvider(f.pool))
	personal.Executor, personal.ItemPosters, personal.Books = &catalog.QueryExecutor{Pool: f.pool}, posters, f.items.books
	f.items.detailSvc = f.items.books.details
	browse := &CatalogHandler{itemsH: f.items}
	f.played(f.audiobook, time.Hour)
	library := f.viewer.AllowedLibraryIDs[0]
	definition := json.RawMessage(fmt.Sprintf(`{"library_ids":[%d],"match":"all","groups":[]}`, library))
	titles := map[string]func(viewer catalog.AccessFilter) (title string, card *BookCardView){
		"row": func(viewer catalog.AccessFilter) (string, *BookCardView) {
			row := sections.SectionWithItems{Items: []*models.MediaItem{f.item(f.book)}}
			card := rows.buildSections(ctx, []sections.SectionWithItems{row}, nil, viewer, imagesize.Request{}, false).Sections[0].Items[0]
			return card.Title, card.Book
		},
		"personal list": func(viewer catalog.AccessFilter) (string, *BookCardView) {
			list, err := resolveItemsByIDs(f.personal, ctx, PersonalListViewer{UserID: f.user, ProfileID: f.profile, Access: viewer}, []string{f.book})
			if err != nil || len(list) != 1 {
				t.Fatalf("the list = %+v, %v", list, err)
			}
			return list[0].Title, list[0].Book
		},
		"server collection": func(viewer catalog.AccessFilter) (string, *BookCardView) {
			card := server.itemListResponsesOf(ctx, []*models.MediaItem{f.item(f.book)}, viewer)[0]
			return card.Title, card.Book
		},
		"recommendation": func(viewer catalog.AccessFilter) (string, *BookCardView) {
			found, err := recommended.loadItemEnrichment(ctx, f.user, f.profile, viewer, []string{f.book})
			if err != nil || found.items[f.book] == nil {
				t.Fatalf("the recommendation = %+v, %v", found, err)
			}
			return found.items[f.book].Title, found.books[f.book]
		},
		"preview of a personal collection": func(viewer catalog.AccessFilter) (string, *BookCardView) {
			preview, err := personal.PreviewPersonalCollection(ctx, PersonalCollectionPreviewRequest{QueryDefinition: definition, WithPosters: true}, viewer)
			if err != nil {
				t.Fatal(err)
			}
			for _, item := range preview.Items {
				if item.ContentID == f.book {
					return item.Title, nil
				}
			}
			return "no book", nil
		},
		"browse": func(viewer catalog.AccessFilter) (string, *BookCardView) {
			card := browse.catalogItemResponses(ctx, ItemViewer{UserID: f.user, ProfileID: f.profile, Access: viewer}, []*models.MediaItem{f.item(f.book)}, "", "", nil, viewer)[0]
			return card.Title, card.Book
		},
		"history": func(viewer catalog.AccessFilter) (string, *BookCardView) {
			card := f.history(viewer)[0]
			return card.Item.Title, card.Item.Book
		},
	}
	for _, kind := range []string{"manual", "smart"} {
		shelf, err := f.store.CreateCollection(ctx, userstore.CreateCollectionInput{CreatorProfileID: f.profile, Name: kind, CollectionType: kind, QueryDefinition: string(definition)})
		if err != nil {
			t.Fatal(err)
		}
		if kind == "manual" {
			if err := f.store.AddCollectionItem(ctx, shelf.ID, f.book, 0); err != nil {
				t.Fatal(err)
			}
		}
		titles[kind+" personal collection"] = func(viewer catalog.AccessFilter) (string, *BookCardView) {
			page, err := personal.PersonalCollectionItemsPage(ctx, f.user, f.profile, shelf.ID, viewer, userstore.CollectionItemsPageOptions{Limit: 10}, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, item := range page.Items {
				if item.MediaItemID == f.book {
					return item.Title, nil
				}
			}
			return "no book", nil
		}
	}
	for where, read := range titles {
		if title, _ := read(catalog.AccessFilter{}); title != "Hidden" {
			t.Errorf("%s: a viewer without limits reads %q", where, title)
		}
		posters.asked = nil
		title, card := read(f.viewer)
		if title != "The Ebook" || card != nil && (card.Format != itemTypeEbook || len(card.Formats) != 2) {
			t.Errorf("%s: a viewer of one library reads %q with the card %+v, want the matched ebook", where, title, card)
		}
		if slices.Contains(posters.asked, "local/"+f.book) {
			t.Errorf("%s: the cover of the hidden recording was signed", where)
		}
	}

	f.mark(f.book, true)
	f.wantFinished("after a play of the recording, marking the book, which opens the ebook", f.audiobook, f.ebook)
}

// A play of any edition is on the history page once, as the book at its newest play.
// The page does not name an edition that the viewer may not see.
func TestHistoryShowsABookOnceDB(t *testing.T) {
	f := newBookFixture(t)
	f.played(f.movie, 3*time.Hour)
	f.played(f.audiobook, 2*time.Hour)
	want := func(when string, viewer catalog.AccessFilter, book string) {
		t.Helper()
		got := f.history(viewer)
		if len(got) != 2 || got[0].Item.ContentID != f.book || got[0].Entry.MediaItemID != book || got[1].Item.ContentID != f.movie {
			t.Errorf("%s, the history is %+v, want the book by %s and the movie", when, got, book)
		}
	}
	want("after listening", f.viewer, f.audiobook)
	f.played(f.away, time.Hour)
	want("after a play out of reach", f.viewer, f.book)
	want("without limits", catalog.AccessFilter{}, f.away)
}

// played puts a finished play of an item in the history, that long ago.
func (f *bookFixture) played(id string, ago time.Duration) {
	f.t.Helper()
	if err := f.store.AddHistory(context.Background(), userstore.WatchHistoryEntry{
		ID: id, ProfileID: f.profile, MediaItemID: id, WatchedAt: time.Now().Add(-ago).UTC().Format(time.RFC3339), Completed: true,
	}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *bookFixture) history(viewer catalog.AccessFilter) []HistoryCardView {
	f.t.Helper()
	ctx := context.Background()
	f.personal.SetEpisodeRepo(catalog.NewEpisodeRepository(f.pool))
	entries, err := f.personal.HistoryPage(ctx, f.user, f.profile, nil, 20)
	if err != nil {
		f.t.Fatal(err)
	}
	viewer.UserID, viewer.ProfileID = f.user, f.profile
	cards, err := f.personal.HistoryPageCards(ctx, SectionViewer{Access: viewer}, entries)
	if err != nil {
		f.t.Fatal(err)
	}
	return cards
}

// The list of dismissals has a dismissed ebook until it is read again, as Continue
// Reading leaves it out until then.
func TestDismissedEbookIsListedDB(t *testing.T) {
	f := newBookFixture(t)
	ctx := t.Context()
	h := NewHomeDismissalHandler(pgstore.NewPostgresProvider(f.pool))
	h.SetEbookReaderProgressStore(f.items.ebookProgressStore)
	read := func(at time.Time) {
		f.exec(`INSERT INTO ebook_reader_progress (user_id, profile_id, content_id, file_id, location, progress, updated_at)
			SELECT $1, $2, content_id, id, 'here', 0.4, $4 FROM media_files WHERE content_id = $3
			ON CONFLICT (user_id, profile_id, content_id) DO UPDATE SET updated_at = EXCLUDED.updated_at`, f.user, f.profile, f.ebook, at)
	}
	at := time.Now().Add(-time.Hour)
	read(at)
	if err := h.DismissHomeItem(ctx, HomeDismissalCommand{
		UserID: f.user, ProfileID: f.profile, Surface: userstore.HomeSurfaceContinueWatching, ItemID: f.ebook, ProgressUpdatedAt: at.UTC().Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := h.ListHomeDismissals(ctx, f.user, f.profile); err != nil || len(got) != 1 || got[0].ItemID != f.ebook {
		t.Fatalf("dismissals = %+v, %v; want the ebook", got, err)
	}
	read(at.Add(time.Minute))
	if got, err := h.ListHomeDismissals(ctx, f.user, f.profile); err != nil || len(got) != 0 {
		t.Fatalf("after reading on, dismissals = %+v, %v; want none", got, err)
	}
}

// A curator whose request was let in may not write to the book once it has an
// edition in a library outside their scope.
func TestCuratorLosesABookWithItsNewEditionDB(t *testing.T) {
	for name, write := range map[string]func(f *bookFixture, ctx context.Context) error{
		"a title": func(f *bookFixture, ctx context.Context) error {
			h := &AdminHandler{pool: f.pool, DetailSvc: catalog.NewDetailService(catalog.NewItemRepository(f.pool), nil, nil, nil, bookFiles{f.pool})}
			_, err := h.UpdateCatalogItemMetadata(ctx, f.book, UpdateItemMetadataRequest{Title: new("Changed")}, nil)
			return err
		},
		"credits": func(f *bookFixture, ctx context.Context) error {
			return (&AdminHandler{pool: f.pool}).ReplaceItemCredits(ctx, f.book, models.PersonKindAuthor, []string{f.profile}, []int{1})
		},
		"a cover": func(f *bookFixture, ctx context.Context) error {
			h := &AdminImageHandler{items: catalog.NewItemRepository(f.pool), detailSvc: f.items.books.details}
			_, err := h.publishItemImage(ctx, f.book, &resolvedItem{contentType: itemTypeBook, parentItem: f.item(f.book)}, metadata.ImagePoster, &metadata.ApplyItemImageResult{StoredPath: "local/changed"}, "")
			return err
		},
		"a translation": func(f *bookFixture, ctx context.Context) error {
			return translation.NewPgRepository(f.pool).InsertJob(ctx, &translation.Job{TargetKind: translation.TargetItem, ContentID: f.book, TargetLanguage: "de", IdempotencyKey: f.book})
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newBookFixture(t)
			t.Cleanup(func() {
				_, _ = f.pool.Exec(context.Background(), `DELETE FROM metadata_translation_jobs WHERE content_id = $1`, f.book)
			})
			f.exec(`DELETE FROM book_editions WHERE edition_content_id = $1`, f.away)
			scope := access.MetadataCurationScope{LibraryIDs: f.viewer.AllowedLibraryIDs}
			ctx := access.WithMetadataCurationAuthorizer(access.WithMetadataCurationScope(t.Context(), scope), scope.Authorizer())
			state := func() (text string) {
				f.scan(&text, `SELECT concat_ws(' ', title, poster_path, locked_fields::text, (SELECT count(*) FROM item_people WHERE content_id = $1),
					(SELECT count(*) FROM metadata_translation_jobs WHERE content_id = $1)) FROM media_items WHERE content_id = $1`, f.book)
				return text
			}
			before := state()
			f.exec(`INSERT INTO book_editions (edition_content_id, work_content_id, link_source) VALUES ($1, $2, 'manual')`, f.away, f.book)
			err := write(f, ctx)
			if refused, ok := errors.AsType[*APIError](err); !errors.Is(err, access.ErrMetadataCurationScope) && (!ok || refused.Status != http.StatusForbidden) {
				t.Errorf("writing %s = %v, want it refused", name, err)
			}
			if after := state(); after != before {
				t.Errorf("the refused write changed the book from %q to %q", before, after)
			}
			f.exec(`DELETE FROM book_editions WHERE edition_content_id = $1`, f.away)
			if err := write(f, ctx); err != nil || state() == before {
				t.Errorf("writing %s to a book in scope = %v and the book is %q", name, err, state())
			}
		})
	}
}

// fakeItemPosters records the posters it is asked for.
type fakeItemPosters struct{ asked []string }

func (p *fakeItemPosters) PresignImageURLs(_ context.Context, paths []string, _, _ string) map[string]string {
	p.asked = append(p.asked, paths...)
	return nil
}

func (f *bookFixture) item(id string) *models.MediaItem {
	f.t.Helper()
	item, err := catalog.NewItemRepository(f.pool).GetByID(context.Background(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	return item
}

// changedItemsBus records the items announced as changed.
type changedItemsBus struct{ changed []string }

func (b *changedItemsBus) Publish(_ context.Context, _ string, event cache.Event) error {
	if event.Type == cache.EventCatalogItemChanged {
		b.changed = append(b.changed, event.Payload)
	}
	return nil
}

func (*changedItemsBus) Subscribe(context.Context, string, cache.EventHandler) error { return nil }

func (*changedItemsBus) Close() error { return nil }

// The dashboard counts a book once, not its editions too.
func TestAdminCountsABookOnceDB(t *testing.T) {
	f := newBookFixture(t)
	ctx := t.Context()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, `SET TRANSACTION ISOLATION LEVEL REPEATABLE READ`); err != nil {
		t.Fatal(err)
	}
	before, err := queryAdminCountStats(ctx, tx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM media_items WHERE content_id = $1`, f.audiobook); err != nil {
		t.Fatal(err)
	}
	if after, err := queryAdminCountStats(ctx, tx); err != nil || after.TotalItems != before.TotalItems {
		t.Fatalf("without one of the book's editions, items = %d, %v; want %d still", after.TotalItems, err, before.TotalItems)
	}
}
