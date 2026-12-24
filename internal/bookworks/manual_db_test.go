package bookworks

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
)

// books describes everything a change by hand can touch, for the editions of
// this shelf: links, decisions, choices, the books' text and libraries, and
// what people said about them.
func (s *shelf) books() string {
	s.t.Helper()
	return strings.Join(slices.Concat(
		s.strings(`SELECT concat_ws(' ', 'link', edition_content_id, work_content_id, link_source) FROM book_editions WHERE edition_content_id LIKE $1 ORDER BY 1`, s.tag+"%"),
		s.strings(`SELECT concat_ws(' ', 'decision', least(source_content_id, target_content_id), greatest(source_content_id, target_content_id), decision)
			FROM literary_work_match_decisions WHERE source_content_id LIKE $1 ORDER BY 1`, s.tag+"%"),
		s.strings(`SELECT DISTINCT concat_ws(' ', 'book', w.content_id, w.title, 'chosen', bw.chosen_edition_id, 'shown', bw.source_edition_id,
				(SELECT string_agg(mil.media_folder_id::text, ',' ORDER BY mil.media_folder_id) FROM media_item_libraries mil WHERE mil.content_id = w.content_id))
			FROM media_items w JOIN book_works bw ON bw.work_content_id = w.content_id JOIN book_editions be ON be.work_content_id = w.content_id
			WHERE be.edition_content_id LIKE $1 ORDER BY 1`, s.tag+"%"),
		s.strings(`SELECT concat_ws(' ', 'rating', user_id, media_item_id, rating) FROM user_ratings WHERE profile_id = $1 ORDER BY 1`, s.tag),
	), "\n")
}

func (s *shelf) rate(user int, work string, rating int) {
	s.t.Helper()
	s.exec(`INSERT INTO user_ratings (user_id, profile_id, media_item_id, rating, rated_at) VALUES ($1, $2, $3, $4::int, now() + $4::int * interval '1 second')
		ON CONFLICT (user_id, profile_id, media_item_id) DO UPDATE SET rating = EXCLUDED.rating, rated_at = EXCLUDED.rated_at`, user, s.tag, work, rating)
}

func (s *shelf) user(n int) (id int) {
	s.t.Helper()
	name := fmt.Sprintf("%s-%d", s.tag, n)
	s.scan(&id, `INSERT INTO users (username, email, password_hash, role) VALUES ($1, $1, '', 'user') RETURNING id`, name)
	s.t.Cleanup(func() { _, _ = s.pool.Exec(context.Background(), `DELETE FROM users WHERE username = $1`, name) })
	return id
}

// rescan does what later scans do: it must not change what an admin did.
func (s *shelf) rescan(editions ...string) {
	s.t.Helper()
	before := s.books()
	for _, id := range editions {
		s.ensure(id)
	}
	if after := s.books(); after != before {
		s.t.Fatalf("a scan changed the books from\n%s\nto\n%s", before, after)
	}
}

func (s *shelf) edited(book *BookEditions, err error) *BookEditions {
	s.t.Helper()
	if err != nil {
		s.t.Fatal(err)
	}
	return book
}

// An admin links another book, whose catalog ID the first takes over. The two
// become one, ratings included, and stay one. Undone, both are back with their
// IDs, their own editions and what each person had said about each.
func TestLinkBookAndUndoDB(t *testing.T) {
	s := newShelf(t)
	road := s.add(book{title: "The Long Road", author: "Ada Marsh"})
	tale := s.add(book{kind: kindEbook, title: "A Walker's Tale", author: "Ben Ford", openLibrary: 1})
	taleAudio := s.add(book{title: "A Walker's Tale", author: "Ben Ford"})
	other := s.addLibrary()
	s.exec(`UPDATE media_item_libraries SET media_folder_id = $2 WHERE content_id = $1`, tale, other)
	s.ensure(road)
	s.ensure(tale)
	s.ensure(taleAudio)
	roadBook, taleBook := s.workOf(road), s.workOf(tale)
	both, onlyTale, changes := s.user(1), s.user(2), s.user(3)
	s.rate(both, roadBook, 3)
	s.rate(both, taleBook, 9)
	s.rate(onlyTale, taleBook, 7)
	s.rate(changes, taleBook, 5)
	before := s.books()

	linked := s.edited(s.service.LinkEdition(t.Context(), Change{BookID: roadBook, ContentID: taleBook}))
	s.wantGroups([]string{road, tale, taleAudio})
	if linked.BookID != taleBook || linked.Undo == nil || linked.Undo.Action != ActionLink {
		t.Fatalf("linked book = %+v, want the free catalog ID %s and an undo", linked, taleBook)
	}
	s.rescan(road, tale, taleAudio)
	ratings := func() string {
		return strings.Join(s.strings(`SELECT user_id || ' ' || rating FROM user_ratings WHERE media_item_id = $1 AND profile_id = $2 ORDER BY user_id`, linked.BookID, s.tag), ", ")
	}
	if want := fmt.Sprintf("%d 9, %d 7, %d 5", both, onlyTale, changes); ratings() != want {
		t.Fatalf("ratings of the one book = %s, want %s", ratings(), want)
	}
	// Someone changes their mind before the undo. That stays.
	s.rate(changes, linked.BookID, 8)
	undone := s.edited(s.service.UndoChange(t.Context(), Change{BookID: linked.BookID}, linked.Undo.ID))
	if undone.BookID != roadBook || undone.Undo != nil {
		t.Fatalf("book after the undo = %+v, want %s and nothing more to undo", undone, roadBook)
	}
	want := before + fmt.Sprintf("\nrating %d %s 8", changes, roadBook)
	sorted := func(text string) []string { return slices.Sorted(strings.SplitSeq(text, "\n")) }
	if got := s.books(); !slices.Equal(sorted(got), sorted(want)) {
		t.Fatalf("books after the undo\n%s\nwant\n%s", got, want)
	}
	s.rescan(road, tale, taleAudio)
}

// The edition that names the book's ID moves out. The book stays with the
// others, with its favorites, and no scan brings the edition back. The admin
// can link it again, and undo each step in turn.
func TestMoveEditionOutAndUndoDB(t *testing.T) {
	s := newShelf(t)
	first := s.add(book{title: "The Long Road", author: "Ada Marsh", openLibrary: 1})
	second := s.add(book{title: "The Long Road", author: "Ada Marsh"})
	third := s.add(book{kind: kindEbook, title: "The Long Road", author: "Ada Marsh"})
	all := []string{first, second, third}
	for _, id := range all {
		s.ensure(id)
	}
	bookID := s.workOf(first)
	s.exec(`UPDATE book_works SET chosen_edition_id = $2 WHERE work_content_id = $1`, bookID, first)
	s.ensure(first)
	s.favorite(bookID)
	elsewhere := s.addLibrary()
	s.exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, first, elsewhere)
	start := s.books()
	moved := s.edited(s.service.MoveEditionOut(t.Context(), Change{BookID: bookID, ContentID: first}))
	if want := []int{s.library, elsewhere}; !slices.Equal(moved.Libraries, want) {
		t.Fatalf("changed libraries = %v, want %v with the one that only the moved edition is in", moved.Libraries, want)
	}
	s.wantGroups([]string{second, third}, []string{first})
	if got := s.favorites(); moved.BookID != bookID || !slices.Equal(got, []string{bookID}) {
		t.Fatalf("the others are in %s with favorites on %q, want both on %s", moved.BookID, got, bookID)
	}
	s.rescan(all...)
	apart := s.books()

	// Naming the edition itself overrules what the move said about it.
	back := s.edited(s.service.LinkEdition(t.Context(), Change{BookID: bookID, ContentID: first}))
	s.wantGroups(all)
	s.rescan(all...)
	if _, err := s.service.UndoChange(t.Context(), Change{BookID: bookID}, moved.Undo.ID); !errors.Is(err, ErrChangedSince) {
		t.Fatalf("undoing the move before the link = %v, want ErrChangedSince", err)
	}
	undone := s.edited(s.service.UndoChange(t.Context(), Change{BookID: bookID}, back.Undo.ID))
	if got := s.books(); got != apart {
		t.Fatalf("books after undoing the link\n%s\nwant\n%s", got, apart)
	}
	if undone.Undo == nil || undone.Undo.ID != moved.Undo.ID {
		t.Fatalf("next undo = %+v, want the move", undone.Undo)
	}
	s.edited(s.service.UndoChange(t.Context(), Change{BookID: bookID}, moved.Undo.ID))
	if got := s.books(); got != start {
		t.Fatalf("books after undoing the move\n%s\nwant\n%s", got, start)
	}
	s.rescan(all...)
}

func TestChooseEditionAndUndoDB(t *testing.T) {
	s := newShelf(t)
	first := s.add(book{title: "The Long Road", author: "Ada Marsh", openLibrary: 1})
	second := s.add(book{title: "The Long Road, Illustrated", author: "Ada Marsh", openLibrary: 1})
	s.ensure(first)
	bookID := s.ensure(second)
	start := s.books()
	chosen := s.edited(s.service.ChooseEdition(t.Context(), Change{BookID: bookID, ContentID: second}))
	if chosen.Title != "The Long Road, Illustrated" || chosen.ShownID != second || chosen.ChosenID != second {
		t.Fatalf("book = %+v, want it to show the chosen edition", chosen)
	}
	s.edited(s.service.UndoChange(t.Context(), Change{BookID: bookID}, chosen.Undo.ID))
	if got := s.books(); got != start {
		t.Fatalf("books after the undo\n%s\nwant\n%s", got, start)
	}
}

// Every refusal has its own reason, and leaves the books as they are.
func TestEditionChangesAreRefusedDB(t *testing.T) {
	s := newShelf(t)
	road := s.add(book{title: "The Long Road", author: "Ada Marsh"})
	tale := s.add(book{title: "A Walker's Tale", author: "Ben Ford", openLibrary: 1})
	taleEbook := s.add(book{kind: kindEbook, title: "A Walker's Tale", author: "Ben Ford", openLibrary: 1})
	chapter := s.add(book{kind: kindEbook, title: "Chapter 1", author: "Cleo Hart"})
	away := s.add(book{title: "Lanterns", author: "Cleo Hart"})
	for _, id := range []string{road, tale, taleEbook} {
		s.ensure(id)
	}
	series, film := s.tag+"-manga", s.tag+"-film"
	s.exec(`INSERT INTO media_items (content_id, type, title) VALUES ($1, 'manga', 'Manga'), ($2, 'movie', 'Film')`, series, film)
	s.exec(`INSERT INTO manga_chapters (chapter_content_id, series_content_id) VALUES ($1, $2)`, chapter, series)
	s.exec(`DELETE FROM media_item_libraries WHERE content_id = $1`, away)
	s.exec(`INSERT INTO literary_work_match_decisions (source_content_id, target_content_id, decision) VALUES ($1, $2, 'ignored')`, road, taleEbook)
	elsewhere := s.addLibrary()
	s.exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, taleEbook, elsewhere)
	roadBook, taleBook := s.workOf(road), s.workOf(tale)
	before := s.books()

	link := func(id string) error {
		_, err := s.service.LinkEdition(t.Context(), Change{BookID: roadBook, ContentID: id})
		return err
	}
	var separated *SeparatedError
	if err := link(taleBook); !errors.As(err, &separated) || separated.Edition != taleEbook || separated.Other != road {
		t.Errorf("linking a book an admin separated = %v, want the two editions named", err)
	}
	stale := int64(1)
	_, staleErr := s.service.ChooseEdition(t.Context(), Change{BookID: roadBook, ContentID: road, Revision: &stale})
	_, onlyErr := s.service.MoveEditionOut(t.Context(), Change{BookID: roadBook, ContentID: road})
	_, foreignErr := s.service.MoveEditionOut(t.Context(), Change{BookID: roadBook, ContentID: tale})
	// This curator has the first library only, and the other book is in two.
	scope := access.MetadataCurationScope{LibraryIDs: []int{s.library}}
	_, scopeErr := s.service.LinkEdition(access.WithMetadataCurationAuthorizer(t.Context(), scope.Authorizer()), Change{BookID: roadBook, ContentID: taleBook})
	for _, tt := range []struct {
		name      string
		got, want error
	}{
		{"a book to itself", link(roadBook), ErrSameBook},
		{"a manga chapter", link(chapter), ErrMangaChapter},
		{"a film", link(film), ErrNotABook},
		{"an edition in no library", link(away), ErrNoLibrary},
		{"an unknown item", link(s.tag + "-none"), catalog.ErrItemNotFound},
		{"a state the admin did not see", staleErr, ErrStale},
		{"the only edition", onlyErr, ErrOnlyEdition},
		{"an edition of another book", foreignErr, catalog.ErrItemNotFound},
		{"a library the curator lacks", scopeErr, access.ErrMetadataCurationScope},
	} {
		if !errors.Is(tt.got, tt.want) {
			t.Errorf("%s: error %v, want %v", tt.name, tt.got, tt.want)
		}
	}
	if after := s.books(); after != before {
		t.Fatalf("a refused change left\n%s\nwant\n%s", after, before)
	}
	// Named itself, the other of the pair is joined.
	if err := link(taleEbook); err != nil {
		t.Fatal(err)
	}
	s.wantTogether(road, taleEbook)
}

// The user store in files follows a book by the moves noted for it. The lists
// stay with the book when an edition leaves it, also when the file reads them in
// between, and are what they were when the edition is back.
func TestMoveEditionOutKeepsFileStateDB(t *testing.T) {
	s := newShelf(t)
	dir := t.TempDir()
	v := s.server(dir)
	shelf := v.collection()
	first := s.add(book{title: "The Long Road", author: "Ada Marsh", openLibrary: 1})
	second := s.add(book{kind: kindEbook, title: "The Long Road", author: "Ada Marsh"})
	s.ensure(first)
	bookID := s.ensure(second)
	v.says(shelf, bookID, 5, 3)
	read := func(when string) {
		t.Helper()
		v = s.server(dir)
		v.must(v.ListFavorites(t.Context(), fileProfile, 10, 0))
		v.wantStored(when, inFile(bookID, 5, 3))
	}
	moved := s.edited(s.service.MoveEditionOut(t.Context(), Change{BookID: bookID, ContentID: first}))
	read("after the move")
	if entry, err := v.GetFavorite(t.Context(), fileProfile, first); err != nil || entry != nil {
		t.Fatalf("favorite of the edition that left = %+v, %v; want none", entry, err)
	}
	s.edited(s.service.UndoChange(t.Context(), Change{BookID: bookID}, moved.Undo.ID))
	read("after the undo")
	for _, id := range []string{first, second} {
		if entry, err := v.GetFavorite(t.Context(), fileProfile, id); err != nil || entry == nil {
			t.Fatalf("favorite by edition %s = %+v, %v; want the book's", id, entry, err)
		}
	}
}
