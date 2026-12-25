package sections

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/catalog/shelftest"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// bookUse is what a profile did with the editions on a shelf.
type bookUse struct {
	minute   map[string]int // when it used each one, 0 for never
	finished map[string]bool
	shown    map[string]string // the edition each book has its title and cover from
}

// continueCards is the rule for a Continue row, apart from the SQL: an edition in
// progress has a card when no edition of its book that the viewer may see in the
// row's libraries was used later in the same format, or finished later in any. The
// card has the title of the book, unless that comes from an edition the viewer may
// not see at all.
func (u bookUse) continueCards(shelf *shelftest.Shelf, kind string, viewer, row shelftest.Viewer) []string {
	cards := []string{}
	add := func(id, bookID, title string) {
		cards = append(cards, fmt.Sprintf("%s of %q as %s", id, bookID, title))
	}
	for name, item := range shelf.Others {
		if id := shelf.ID(name); item.Kind == kind && u.minute[id] > 0 && !u.finished[id] && row.Sees(item) {
			add(id, "", id)
		}
	}
	for name, editions := range shelf.Books {
		last := ""
		shownVisible := false
		for i, edition := range editions {
			id := shelf.Edition(name, i)
			if row.Sees(edition) && (edition.Kind == kind || u.finished[id]) && u.minute[id] > u.minute[last] {
				last = id
			}
			shownVisible = shownVisible || u.shown[name] == id && viewer.Sees(edition)
		}
		if last == "" || u.finished[last] {
			continue
		}
		title := last
		if shownVisible {
			title = shelf.ID(name)
		}
		add(last, shelf.ID(name), title)
	}
	slices.Sort(cards)
	return cards
}

// Continue Listening and Continue Reading each show a book once, for the edition of
// their format used last, whatever limits the viewer has. Skips unless SILO_TEST_DATABASE_URL is
// set.
//
// It takes seconds: every viewer reads both rows after each of a few histories.
func TestContinueRowsShowEachBookOnceDB(t *testing.T) {
	shelf := shelftest.New(t)
	ctx := context.Background()
	f := NewFetcher(shelf.Pool)
	f.StoreProvider = pgstore.NewPostgresProvider(shelf.Pool)
	shelf.Exec(t, `INSERT INTO media_files (content_id, media_folder_id, file_path) SELECT content_id, $2, content_id FROM media_items WHERE content_id LIKE $1 || '%' AND type = 'ebook'`, shelf.Prefix, shelf.Libraries["a"])
	for name, editions := range shelf.Books {
		shelf.Exec(t, `INSERT INTO book_works (work_content_id, source_edition_id) VALUES ($1, $2)`, shelf.ID(name), shelf.Edition(name, len(editions)-1))
	}
	start := time.Now().Add(-24 * time.Hour).Truncate(time.Second)

	for seed := range uint64(3) {
		rng := rand.New(rand.NewPCG(seed, 2026))
		use := bookUse{minute: map[string]int{}, finished: map[string]bool{}, shown: map[string]string{}}
		for name, editions := range shelf.Books {
			use.shown[name] = shelf.Edition(name, len(editions)-1)
		}
		played := shelf.Played()
		slices.Sort(played)
		shelf.Exec(t, `DELETE FROM user_watch_progress WHERE user_id = $1`, shelf.UserID)
		shelf.Exec(t, `DELETE FROM ebook_reader_progress WHERE user_id = $1`, shelf.UserID)
		for i, minute := range rng.Perm(len(played)) {
			id := played[i]
			if rng.IntN(6) == 0 {
				continue // never opened
			}
			use.minute[id], use.finished[id] = minute+1, rng.IntN(5) == 0
			at := start.Add(time.Duration(minute+1) * time.Minute)
			shelf.Exec(t, `INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at)
				SELECT $1, $2, content_id, CASE WHEN $4 THEN 0 ELSE 60 END, 600, $4, $5 FROM media_items WHERE content_id = $3 AND type <> 'ebook'`, shelf.UserID, shelf.ProfileID, id, use.finished[id], at)
			shelf.Exec(t, `INSERT INTO ebook_reader_progress (user_id, profile_id, content_id, file_id, location, progress, updated_at)
				SELECT $1, $2, content_id, id, '', CASE WHEN $4 THEN 1 ELSE 0.3 END, $5 FROM media_files WHERE content_id = $3 AND media_folder_id = $6`, shelf.UserID, shelf.ProfileID, id, use.finished[id], at, shelf.Libraries["a"])
		}
		for _, viewer := range shelf.Viewers {
			for typ, kind := range map[ContinueType]string{ContinueTypeListening: shelftest.Audiobook, ContinueTypeReading: shelftest.Ebook} {
				for page, row := range map[string]shelftest.Viewer{"Home": viewer, "library a": viewer.Within("a")} {
					var library *int
					if page != "Home" {
						library = new(shelf.Libraries["a"])
					}
					filter := shelf.Filter(viewer)
					got, err := f.FetchOne(ctx, ResolvedSection{SectionType: SectionContinueWatching, ItemLimit: 100, Config: ContinueTypeConfig(typ)}, library, filter.AllowedLibraryIDs, shelf.UserID, shelf.ProfileID, filter)
					if err != nil {
						t.Fatal(err)
					}
					cards := []string{}
					for _, item := range got.Items {
						cards = append(cards, fmt.Sprintf("%s of %q as %s", item.ContentID, got.ItemMeta[item.ContentID].WorkID, item.Title))
						if item.PosterPath != item.Title+"/poster" {
							t.Errorf("%s has the title %q and the cover %q", item.ContentID, item.Title, item.PosterPath)
						}
					}
					if !slices.IsSortedFunc(got.Items, func(a, b *models.MediaItem) int { return use.minute[b.ContentID] - use.minute[a.ContentID] }) {
						t.Errorf("seed %d, %s, %s on %s is not in the order of use", seed, viewer.Name, typ, page)
					}
					slices.Sort(cards)
					if want := use.continueCards(shelf, kind, viewer, row); !slices.Equal(cards, want) {
						t.Fatalf("seed %d, %s, %s on %s:\n%q\nwant\n%q", seed, viewer.Name, typ, page, cards, want)
					}
				}
			}
		}
	}
}

// A dismissed card does not come back as another recording of its book. The ebook,
// which the profile reads too, keeps its own card.
func TestDismissedBookStaysAwayDB(t *testing.T) {
	shelf := shelftest.New(t)
	ctx := t.Context()
	f := NewFetcher(shelf.Pool)
	f.StoreProvider = pgstore.NewPostgresProvider(shelf.Pool)
	store, err := f.StoreProvider.ForUser(ctx, shelf.UserID)
	if err != nil {
		t.Fatal(err)
	}
	audiobook, ebook, other := shelf.Edition("two recordings", 0), shelf.Edition("two recordings", 1), shelf.Edition("two recordings", 2)
	for id, at := range map[string]time.Time{audiobook: time.Now(), other: time.Now().Add(-2 * time.Hour)} {
		if err := store.SetProgressAt(ctx, shelf.ProfileID, id, 60, 600, false, at); err != nil {
			t.Fatal(err)
		}
	}
	shelf.Exec(t, `WITH f AS (INSERT INTO media_files (content_id, media_folder_id, file_path) VALUES ($3, $4, $3) RETURNING id)
		INSERT INTO ebook_reader_progress (user_id, profile_id, content_id, file_id, location, progress, updated_at) SELECT $1, $2, $3, id, '', 0.3, now() - interval '1 hour' FROM f`,
		shelf.UserID, shelf.ProfileID, ebook, shelf.Libraries["a"])
	row := func(typ ContinueType, want ...string) SectionWithItems {
		t.Helper()
		row, err := f.FetchOne(ctx, ResolvedSection{SectionType: SectionContinueWatching, ItemLimit: 100, Config: ContinueTypeConfig(typ)}, nil, nil, shelf.UserID, shelf.ProfileID, catalog.AccessFilter{})
		if got := contentIDs(row.Items); err != nil || !slices.Equal(got, want) {
			t.Fatalf("Continue %s = %q, %v; want %q", typ, got, err, want)
		}
		return row
	}
	used := row(ContinueTypeListening, audiobook).ItemMeta[audiobook].ProgressUpdatedAt
	if err := store.UpsertHomeDismissal(ctx, userstore.HomeItemDismissal{ProfileID: shelf.ProfileID, Surface: userstore.HomeSurfaceContinueWatching, MediaItemID: audiobook, ProgressUpdatedAt: used, DismissedAt: *used}); err != nil {
		t.Fatal(err)
	}
	row(ContinueTypeListening)
	row(ContinueTypeReading, ebook)
}
