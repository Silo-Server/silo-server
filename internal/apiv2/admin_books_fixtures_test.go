package apiv2

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/bookworks"
	mediacatalog "github.com/Silo-Server/silo-server/internal/catalog"
)

const fakeBookID, fakeEditionID = "book-ol-27448", "1840000000000000001"

// fakeAdminBooks holds one book of an audiobook and an ebook.
type fakeAdminBooks struct{}

func (fakeAdminBooks) book() *bookworks.BookEditions {
	return &bookworks.BookEditions{BookID: fakeBookID, Title: "The Long Road", ChosenID: fakeEditionID, ShownID: fakeEditionID,
		Editions: []bookworks.BookEdition{
			{ContentID: fakeEditionID, Type: "audiobook", Title: "The Long Road", Year: 2019, Narrators: []string{"Nell Reed"}, LibraryIDs: []int{2}, LinkSource: "work_id", LinkedAt: fixedTime()},
			{ContentID: "1840000000000000002", Type: "ebook", Title: "The Long Road", LibraryIDs: []int{3}, LinkSource: "manual", LinkedAt: fixedTime()},
		},
		Undo: &bookworks.BookChange{ID: 12, Action: bookworks.ActionLink, EditionID: "1840000000000000002", At: fixedTime()}}
}

// changed is the book in the answer to the change that undo names.
func (f fakeAdminBooks) changed() *bookworks.BookEditions {
	book := f.book()
	book.Change = book.Undo
	return book
}

func (f fakeAdminBooks) BookEditions(_ context.Context, id string) (*bookworks.BookEditions, error) {
	if id != fakeBookID {
		return nil, mediacatalog.ErrItemNotFound
	}
	return f.book(), nil
}

func (f fakeAdminBooks) LinkBookEdition(_ context.Context, change bookworks.Change) (*bookworks.BookEditions, error) {
	switch change.ContentID {
	case "book-ol-99":
		return nil, &bookworks.SeparatedError{Edition: "1840000000000000009", EditionTitle: "The Long Road: Stories", Other: fakeEditionID, OtherTitle: "The Long Road"}
	case "manga-chapter-1":
		return nil, bookworks.ErrMangaChapter
	}
	return f.changed(), nil
}

func (f fakeAdminBooks) MoveBookEditionOut(_ context.Context, change bookworks.Change) (*bookworks.BookEditions, error) {
	return f.book(), nil
}

func (f fakeAdminBooks) ChooseBookEdition(_ context.Context, change bookworks.Change) (*bookworks.BookEditions, error) {
	if change.ContentID == "1840000000000000002" {
		return nil, bookworks.ErrStale
	}
	return f.book(), nil // chosen already
}

func (f fakeAdminBooks) UndoBookEditionChange(_ context.Context, _ bookworks.Change, id int64) (*bookworks.BookEditions, error) {
	if id == 11 {
		return nil, bookworks.ErrChangedSince
	}
	book := f.book()
	book.Undo = nil
	return book, nil
}

func adminBooksFixtureCases() []fixtureCase {
	const editions = Prefix + "/admin/books/" + fakeBookID + "/editions"
	const schema, problem = "#/components/schemas/AdminBookEditions", "#/components/schemas/Problem"
	content, tagged := []string{"Content-Type"}, []string{"Content-Type", "ETag"}
	anyState := with(bearer(memberToken), "If-Match", "*")
	seen := with(bearer(memberToken), "If-Match", adminBookTag(fakeAdminBooks{}.book()).String())
	return []fixtureCase{
		{name: "admin_books_capability", operationID: "getAdminBooksCapability", method: "GET", path: Prefix + "/admin/books/capabilities", headers: bearer(memberToken), status: 200, assertHeaders: content, schema: "#/components/schemas/AdminBooksCapability", scenario: "The server groups editions into books and lets a curator change them."},
		{name: "admin_book_editions", operationID: "listAdminBookEditions", method: "GET", path: editions, headers: bearer(memberToken), status: 200, assertHeaders: tagged, schema: schema, scenario: "A book with a chosen audiobook and an ebook linked by hand, and the change that can be undone."},
		{name: "admin_book_editions_not_found", operationID: "listAdminBookEditions", method: "GET", path: Prefix + "/admin/books/" + fakeEditionID + "/editions", headers: bearer(memberToken), status: 404, assertHeaders: content, schema: problem, scenario: "The ID of an edition, or of no item, is not a book's."},
		{name: "admin_book_link", operationID: "linkAdminBookEdition", method: "PUT", path: editions + "/1840000000000000002", headers: seen, status: 200, assertHeaders: tagged, schema: schema, scenario: "Linking an edition answers the book as it is now, and names the change to undo."},
		{name: "admin_book_link_unguarded", operationID: "linkAdminBookEdition", method: "PUT", path: editions + "/1840000000000000002", headers: bearer(memberToken), status: 428, assertHeaders: content, schema: problem, scenario: "A change needs the ETag of the editions the curator saw."},
		{name: "admin_book_link_separated", operationID: "linkAdminBookEdition", method: "PUT", path: editions + "/book-ol-99", headers: anyState, status: 409, assertHeaders: content, schema: problem, scenario: "Two books that an administrator separated are joined only by linking the edition itself."},
		{name: "admin_book_link_manga_chapter", operationID: "linkAdminBookEdition", method: "PUT", path: editions + "/manga-chapter-1", headers: anyState, status: 422, assertHeaders: content, schema: problem, scenario: "A manga chapter cannot be linked."},
		{name: "admin_book_move_out", operationID: "moveAdminBookEditionOut", method: "DELETE", path: editions + "/1840000000000000002", headers: seen, status: 204, scenario: "Moving an edition out has no response body; read the editions again for the undo."},
		{name: "admin_book_choose", operationID: "chooseAdminBookEdition", method: "PUT", path: Prefix + "/admin/books/" + fakeBookID + "/chosen-edition", headers: seen, body: `{"content_id":"1840000000000000001"}`, status: 200, assertHeaders: tagged, schema: schema, scenario: "The edition was chosen already. Nothing changed, so there is no change to undo, and undo is an earlier one."},
		{name: "admin_book_choose_stale", operationID: "chooseAdminBookEdition", method: "PUT", path: Prefix + "/admin/books/" + fakeBookID + "/chosen-edition", headers: seen, body: `{"content_id":"1840000000000000002"}`, status: 412, assertHeaders: tagged, schema: problem, scenario: "The editions changed between the check and the write."},
		{name: "admin_book_undo", operationID: "undoAdminBookEditionChange", method: "POST", path: editions + "/changes/12/undo", headers: bearer(memberToken), status: 200, assertHeaders: tagged, schema: schema, scenario: "Undoing the last change answers the book as it was."},
		{name: "admin_book_undo_changed_since", operationID: "undoAdminBookEditionChange", method: "POST", path: editions + "/changes/11/undo", headers: bearer(memberToken), status: 409, assertHeaders: content, schema: problem, scenario: "An edition was linked, moved, renamed or deleted since, so the change can no longer be undone exactly."},
	}
}
