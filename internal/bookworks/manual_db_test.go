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

// What an admin said about an edition holds after a provider merges it into another.
func TestDecisionsSurviveAMergeDB(t *testing.T) {
	s := newShelf(t)
	road := func(kind string) string { return s.add(book{kind: kind, title: "The Long Road", author: "Ada Marsh"}) }
	audio, ebook := road(kindAudiobook), road(kindEbook)
	work := s.ensure(audio)
	s.edited(s.service.MoveEditionOut(t.Context(), Change{BookID: work, ContentID: audio}))
	survivor := road(kindAudiobook)
	// An older word about the survivor gives way.
	s.exec(`INSERT INTO literary_work_match_decisions (source_content_id, target_content_id, decision, updated_at) VALUES ($1, $2, 'confirmed', now() - interval '1 day')`, survivor, ebook)
	merge := s.begin()
	if err := merge.merge(audio, survivor); err != nil {
		t.Fatal(err)
	}
	merge.commit()
	s.ensure(survivor)
	s.ensure(ebook)
	s.wantGroups([]string{survivor}, []string{ebook})
}

// An admin links another book. The two become one, ratings included, and stay
// one. Undone, both are back with their IDs, editions and own fields, and with
// what each person had said about each.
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
	s.exec(`UPDATE media_items SET title = 'Edited', overview = 'By hand.', locked_fields = '{0,1,5}' WHERE content_id = $1`, taleBook)
	s.exec(`DELETE FROM item_people WHERE content_id = $1`, taleBook)
	both, onlyTale, changes, removes := s.user(1), s.user(2), s.user(3), s.user(4)
	s.rate(both, roadBook, 3)
	s.rate(both, taleBook, 9)
	s.rate(onlyTale, taleBook, 7)
	s.rate(changes, taleBook, 5)
	s.rate(removes, roadBook, 6)
	fields := func() []string {
		return s.strings(`SELECT concat_ws(' ', content_id, title, overview, locked_fields, created_at,
			(SELECT count(*) FROM item_people ip WHERE ip.content_id = w.content_id)) FROM media_items w WHERE content_id = ANY($1) ORDER BY 1`, []string{roadBook, taleBook})
	}
	before, fieldsBefore := s.books(), fields()

	linked := s.edited(s.service.LinkEdition(t.Context(), Change{BookID: roadBook, ContentID: taleBook}))
	s.wantGroups([]string{road, tale, taleAudio})
	if linked.BookID != roadBook || linked.Undo == nil || linked.Undo.Action != ActionLink {
		t.Fatalf("linked book = %+v, want the one that was named and an undo", linked)
	}
	ratings := strings.Join(s.strings(`SELECT user_id || ' ' || rating FROM user_ratings WHERE media_item_id = $1 AND profile_id = $2 ORDER BY user_id`, roadBook, s.tag), ", ")
	if want := fmt.Sprintf("%d 9, %d 7, %d 5, %d 6", both, onlyTale, changes, removes); ratings != want {
		t.Fatalf("ratings of the one book = %s, want %s", ratings, want)
	}
	// A server with these lists in files could not part them again.
	files := NewService(s.pool).WithUserStoreOutsidePostgres(true)
	if _, err := files.UndoChange(t.Context(), Change{BookID: roadBook}, linked.Undo.ID); !errors.Is(err, ErrListsInFiles) {
		t.Fatalf("undo with lists in files = %v, want ErrListsInFiles", err)
	}
	if shown := s.edited(files.Editions(t.Context(), roadBook)); shown.Undo != nil {
		t.Fatalf("a server with lists in files offers %+v", shown.Undo)
	}
	// Two people change their mind before the undo. That stays.
	s.rate(changes, roadBook, 8)
	s.exec(`DELETE FROM user_ratings WHERE user_id = $1`, removes)
	undone := s.edited(s.service.UndoChange(t.Context(), Change{BookID: roadBook}, linked.Undo.ID))
	if undone.Undo != nil {
		t.Fatalf("undo after the undo = %+v, want none", undone.Undo)
	}
	want := strings.NewReplacer(
		fmt.Sprintf("rating %d %s 5", changes, taleBook), fmt.Sprintf("rating %d %s 8", changes, roadBook),
		fmt.Sprintf("\nrating %d %s 6", removes, roadBook), "").Replace(before)
	sorted := func(text string) []string { return slices.Sorted(strings.SplitSeq(text, "\n")) }
	if got := s.books(); !slices.Equal(sorted(got), sorted(want)) {
		t.Fatalf("books after the undo\n%s\nwant\n%s", got, want)
	}
	if got := fields(); !slices.Equal(got, fieldsBefore) {
		t.Fatalf("the books' own fields after the undo\n%q\nwant\n%q", got, fieldsBefore)
	}
	s.rescan(road, tale, taleAudio)

	// Once the rules gave the book the free catalog ID, the undo is refused, and
	// scans leave the link alone.
	linked = s.edited(s.service.LinkEdition(t.Context(), Change{BookID: roadBook, ContentID: taleBook}))
	if s.ensure(tale) != taleBook {
		t.Fatalf("book = %s, want it to take the free catalog ID %s", s.workOf(tale), taleBook)
	}
	if _, err := s.service.UndoChange(t.Context(), Change{BookID: taleBook}, linked.Undo.ID); !errors.Is(err, ErrChangedSince) {
		t.Fatalf("undo after the book got another ID = %v, want ErrChangedSince", err)
	}
	s.rescan(road, tale, taleAudio)
}

// The edition that names the book's ID moves out. The book stays with the
// others, with its favorites, and no scan brings the edition back. The admin
// can link it again. Only the last change can be undone, for an hour.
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
	s.edited(s.service.UndoChange(t.Context(), Change{BookID: bookID}, moved.Undo.ID))
	if got := s.books(); got != start {
		t.Fatalf("books after undoing the move\n%s\nwant\n%s", got, start)
	}
	s.rescan(all...)

	moved = s.edited(s.service.MoveEditionOut(t.Context(), Change{BookID: bookID, ContentID: first}))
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
	if _, err := s.service.UndoChange(t.Context(), Change{BookID: bookID}, moved.Undo.ID); !errors.Is(err, catalog.ErrItemNotFound) {
		t.Fatalf("undoing the change before the last = %v, want ErrItemNotFound", err)
	}
	s.edited(s.service.UndoChange(t.Context(), Change{BookID: bookID}, back.Undo.ID))
	if got := s.books(); got != apart {
		t.Fatalf("books after undoing the link\n%s\nwant\n%s", got, apart)
	}
	last := s.edited(s.service.ChooseEdition(t.Context(), Change{BookID: bookID, ContentID: third}))
	s.exec(`UPDATE book_edition_changes SET created_at = now() - interval '61 minutes' WHERE id = $1`, last.Undo.ID)
	if _, err := s.service.UndoChange(t.Context(), Change{BookID: bookID}, last.Undo.ID); !errors.Is(err, catalog.ErrItemNotFound) || s.edited(s.service.Editions(t.Context(), bookID)).Undo != nil {
		t.Fatalf("undoing after an hour = %v, want it refused and not offered", err)
	}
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
	// Choosing it again changes nothing, so an undo of that request would take
	// back the first one.
	again := s.edited(s.service.ChooseEdition(t.Context(), Change{BookID: bookID, ContentID: second}))
	if chosen.Change == nil || again.Change != nil || again.Undo == nil || *again.Undo != *chosen.Change {
		t.Fatalf("changes = %+v and then %+v with undo %+v, want only the first", chosen.Change, again.Change, again.Undo)
	}
	s.edited(s.service.UndoChange(t.Context(), Change{BookID: bookID}, chosen.Undo.ID))
	if got := s.books(); got != start {
		t.Fatalf("books after the undo\n%s\nwant\n%s", got, start)
	}

	// Once it leaves, it is no longer the book's choice. The undo brings back both.
	other := s.ensure(s.add(book{title: "Lanterns", author: "Ben Ford"}))
	s.edited(s.service.ChooseEdition(t.Context(), Change{BookID: bookID, ContentID: second}))
	start = s.books()
	linked := s.edited(s.service.LinkEdition(t.Context(), Change{BookID: other, ContentID: second}))
	if left := s.edited(s.service.Editions(t.Context(), bookID)); left.ChosenID != "" || left.ShownID != first {
		t.Fatalf("the book that the chosen edition left = %+v, want none chosen", left)
	}
	s.edited(s.service.UndoChange(t.Context(), Change{BookID: other}, linked.Undo.ID))
	if got := s.books(); got != start {
		t.Fatalf("books after undoing the link\n%s\nwant\n%s", got, start)
	}
}

// Another admin moves the named edition while the link waits for its book. The
// link then concerns the book it is in now, with the rights that takes, and the
// book it left stays whole.
func TestLinkFollowsAnEditionThatMovedDB(t *testing.T) {
	s := newShelf(t)
	road := s.add(book{title: "The Long Road", author: "Ada Marsh"})
	tale := s.add(book{title: "A Walker's Tale", author: "Ben Ford"})
	taleTwo := s.add(book{title: "A Walker's Tale", author: "Ben Ford"})
	secret := s.add(book{title: "Lanterns", author: "Cleo Hart"})
	roadBook, taleBook, secretBook := s.ensure(road), s.ensure(tale), s.ensure(secret)
	s.ensure(taleTwo)
	s.exec(`UPDATE media_item_libraries SET media_folder_id = $2 WHERE content_id = $1`, secret, s.addLibrary())

	tx, err := s.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	for _, sql := range []string{
		`SELECT 1 FROM media_items WHERE content_id = $1 AND $2 <> '' AND $3 <> '' FOR UPDATE`,
		`UPDATE book_editions SET work_content_id = $2, link_source = 'manual' WHERE work_content_id = $1 AND edition_content_id = $3`,
	} {
		if _, err := tx.Exec(t.Context(), sql, taleBook, secretBook, tale); err != nil {
			t.Fatal(err)
		}
	}
	curator := access.WithMetadataCurationAuthorizer(t.Context(), access.MetadataCurationScope{LibraryIDs: []int{s.library}}.Authorizer())
	done := make(chan error, 1)
	go func() {
		_, err := s.service.LinkEdition(curator, Change{BookID: roadBook, ContentID: tale})
		done <- err
	}()
	for waiting := false; !waiting; {
		s.scan(&waiting, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1::int = ANY(pg_blocking_pids(pid)))`, int(tx.Conn().PgConn().PID()))
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, access.ErrMetadataCurationScope) {
		t.Errorf("linking an edition that moved beside one the curator lacks = %v, want %v", err, access.ErrMetadataCurationScope)
	}
	s.wantGroups([]string{road}, []string{taleTwo}, []string{tale, secret})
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
	// An edition in another library must not come along by the rules, nor show
	// what it is.
	secret := s.add(book{title: "The Long Road", author: "Ada Marsh"})
	s.exec(`UPDATE media_item_libraries SET media_folder_id = $2 WHERE content_id = $1`, secret, elsewhere)
	curator := access.WithMetadataCurationAuthorizer(t.Context(), access.MetadataCurationScope{LibraryIDs: []int{s.library}}.Authorizer())
	if _, err := s.service.ChooseEdition(curator, Change{BookID: roadBook, ContentID: road}); err != nil || s.workOf(secret) != "" {
		t.Errorf("choosing an edition: error %v, and an edition of another library is in book %q", err, s.workOf(secret))
	}
	s.edited(s.service.ChooseEdition(t.Context(), Change{BookID: roadBook}))
	if after := s.books(); after != before {
		t.Errorf("choosing an edition and taking that back left\n%s\nwant\n%s", after, before)
	}
	var separated *SeparatedError
	if err := link(taleBook); !errors.As(err, &separated) || separated.Edition != taleEbook || separated.Other != road {
		t.Errorf("linking a book an admin separated = %v, want the two editions named", err)
	}
	stale := int64(1)
	_, staleErr := s.service.ChooseEdition(t.Context(), Change{BookID: roadBook, ContentID: road, Revision: &stale})
	_, onlyErr := s.service.MoveEditionOut(t.Context(), Change{BookID: roadBook, ContentID: road})
	_, foreignErr := s.service.MoveEditionOut(t.Context(), Change{BookID: roadBook, ContentID: tale})
	// The curator has the first library only, and the other book is in two.
	_, scopeErr := s.service.LinkEdition(curator, Change{BookID: roadBook, ContentID: taleBook})
	_, hiddenErr := s.service.LinkEdition(curator, Change{BookID: roadBook, ContentID: secret})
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
		{"an edition in a library the curator lacks", hiddenErr, access.ErrMetadataCurationScope},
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

	// Undone, it goes back to the book it was taken from. That one has got an
	// edition in the other library since.
	s.exec(`DELETE FROM media_item_libraries WHERE content_id = $1 AND media_folder_id = $2`, taleEbook, elsewhere)
	late := s.add(book{title: "A Walker's Tale", author: "Ben Ford"})
	s.exec(`UPDATE media_item_libraries SET media_folder_id = $2 WHERE content_id = $1`, late, elsewhere)
	s.exec(`INSERT INTO book_editions (edition_content_id, work_content_id, link_source) VALUES ($1, $2, 'title_author')`, late, taleBook)
	taken := s.edited(s.service.Editions(t.Context(), roadBook))
	if _, err := s.service.UndoChange(curator, Change{BookID: roadBook}, taken.Undo.ID); !errors.Is(err, access.ErrMetadataCurationScope) {
		t.Errorf("undoing into a book with an edition the curator lacks = %v, want %v", err, access.ErrMetadataCurationScope)
	}
	if shown := s.edited(s.service.Editions(curator, roadBook)); shown.Undo != nil {
		t.Error("the curator is offered an undo that is refused")
	}
	s.edited(s.service.UndoChange(t.Context(), Change{BookID: roadBook}, taken.Undo.ID))
	s.wantTogether(tale, taleEbook)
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
