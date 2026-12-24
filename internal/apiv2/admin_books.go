package apiv2

import (
	"context"
	"errors"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/bookworks"
	mediacatalog "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/policy"
)

// AdminBooksService changes which audiobooks and ebooks are editions of a book
// (*handlers.AdminBooksHandler). Every method checks that the admin may edit
// each library that holds one of the editions.
type AdminBooksService interface {
	BookEditions(ctx context.Context, bookID string) (*bookworks.BookEditions, error)
	LinkBookEdition(ctx context.Context, change bookworks.Change) (*bookworks.BookEditions, error)
	MoveBookEditionOut(ctx context.Context, change bookworks.Change) (*bookworks.BookEditions, error)
	ChooseBookEdition(ctx context.Context, change bookworks.Change) (*bookworks.BookEditions, error)
	UndoBookEditionChange(ctx context.Context, change bookworks.Change, changeID int64) (*bookworks.BookEditions, error)
}

// AdminBooksCapability reports that the server groups editions into books and
// lets a curator change them.
type AdminBooksCapability struct {
	Capability
}

// AdminBooksCapabilityOutput is the getAdminBooksCapability response.
type AdminBooksCapabilityOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         AdminBooksCapability
}

// AdminBookEdition is one audiobook or ebook of a book.
type AdminBookEdition struct {
	ContentID    string   `json:"content_id" doc:"The edition's own catalog ID"`
	Type         string   `json:"type" doc:"audiobook or ebook; treat an unknown type as a book without a player" example:"audiobook"`
	Title        string   `json:"title" example:"The Long Road"`
	Year         int      `json:"year,omitempty" example:"2019"`
	Narrators    []string `json:"narrators" doc:"Empty, never null"`
	LibraryIDs   []ID     `json:"library_ids" doc:"Libraries that hold the edition, including one that hides its format. Empty while its files are missing"`
	LinkSource   string   `json:"link_source" doc:"Why it is an edition of this book: manual (linked by hand), work_id, edition_id, folder, series, title_author, or single (nothing links it to another edition). Open vocabulary" example:"work_id"`
	LinkedAt     Instant  `json:"linked_at"`
	Chosen       bool     `json:"chosen" doc:"An administrator chose it to describe the book"`
	DescribesNow bool     `json:"describes_now" doc:"The book shows this edition's text and cover, except in fields locked on the book"`
}

// AdminBookEditionChange is a change that can be undone.
type AdminBookEditionChange struct {
	ID        ID      `json:"id" doc:"Sent to undoAdminBookEditionChange"`
	Action    string  `json:"action" doc:"link, move_out or choose. Open vocabulary" example:"move_out"`
	ContentID string  `json:"content_id" doc:"The edition it was about"`
	ChangedAt Instant `json:"changed_at"`
}

// AdminBookEditions is a book with its editions.
type AdminBookEditions struct {
	BookID   string                  `json:"book_id" doc:"The book's catalog ID. Grouping can give the book another one later, as after a metadata refresh"`
	Title    string                  `json:"title" example:"The Long Road"`
	Editions []AdminBookEdition      `json:"editions" doc:"Audiobooks first, then ebooks, each the oldest first"`
	Undo     *AdminBookEditionChange `json:"undo,omitempty" doc:"The last change by hand. Absent when there is none, when it is older than an hour, or when it involves an edition in a library that the curator may not edit"`
	Change   *AdminBookEditionChange `json:"change,omitempty" doc:"What the request that this answers changed, for undoAdminBookEditionChange. Absent when it changed nothing or cannot be undone, and in the answer to a read or an undo. undo can then be an earlier change"`
}

type AdminBookEditionsInput struct {
	ID string `path:"id" minLength:"1" maxLength:"512" doc:"The book's catalog ID"`
}
type AdminBookEditionsOutput struct {
	ETag string `header:"ETag"`
	Body AdminBookEditions
}
type AdminBookEditionInput struct {
	ID          string `path:"id" minLength:"1" maxLength:"512" doc:"The book's catalog ID"`
	ContentID   string `path:"content_id" minLength:"1" maxLength:"512" doc:"An edition's catalog ID, or, for a link, another book's"`
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
}
type AdminBookChoiceInput struct {
	ID          string `path:"id" minLength:"1" maxLength:"512" doc:"The book's catalog ID"`
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        struct {
		ContentID string `json:"content_id" maxLength:"512" doc:"One of the book's editions. Empty lets Silo choose: a matched edition, else the oldest"`
	}
}
type AdminBookUndoInput struct {
	ID       string `path:"id" minLength:"1" maxLength:"512" doc:"The book's catalog ID"`
	ChangeID ID     `path:"change_id" doc:"The id in undo"`
}

func registerAdminBooks(reg *Registry) {
	conflict := []int{http.StatusConflict}
	op := func(method, path, id, summary string) Operation {
		return Operation{Operation: humaOp(method, Prefix+"/admin/books"+path, id, "admin-catalog", summary), Class: ClassPermissionGated, Permission: policy.PermissionMetadataCuration,
			ServiceBacked: true, DemoRestricted: isMutatingMethod(method), Origins: grantedRefusedCatalogEdit}
	}
	capability := op(http.MethodGet, "/capabilities", "getAdminBooksCapability", "Whether the server groups audiobooks and ebooks into books whose editions can be linked, moved out and chosen.")
	capability.ServiceBacked, capability.LibraryScoped = false, true
	Register(reg, capability, func(context.Context, *CapabilityInput) (*AdminBooksCapabilityOutput, error) {
		return &AdminBooksCapabilityOutput{CacheControl: cacheControlPrivateNoCache, Body: AdminBooksCapability{Capability{State: StateAvailable}}}, nil
	})
	Register(reg, op(http.MethodGet, "/{id}/editions", "listAdminBookEditions", "List the editions of a book, why each belongs to it, and the last change that can be undone."), reg.listAdminBookEditions)

	link := op(http.MethodPut, "/{id}/editions/{content_id}", "linkAdminBookEdition", "Link an audiobook, an ebook or every edition of another book to this book, and confirm that they are the same book. Favorites and ratings of two linked books become those of this one.")
	link.Guarded, link.RetrySafety, link.Errors = true, RetrySafetyNaturalIdempotent, conflict
	Register(reg, link, reg.linkAdminBookEdition)
	move := op(http.MethodDelete, "/{id}/editions/{content_id}", "moveAdminBookEditionOut", "Give an edition a book of its own, and record that it is not the same book as the others. Favorites and ratings stay with the others.")
	move.Guarded, move.RetrySafety, move.DefaultStatus, move.Errors = true, RetrySafetyNaturalIdempotent, http.StatusNoContent, conflict
	Register(reg, move, reg.moveAdminBookEditionOut)
	choose := op(http.MethodPut, "/{id}/chosen-edition", "chooseAdminBookEdition", "Choose the edition that gives the book its text, cover, authors and series.")
	choose.Guarded, choose.RetrySafety, choose.Errors = true, RetrySafetyNaturalIdempotent, conflict
	Register(reg, choose, reg.chooseAdminBookEdition)
	undo := op(http.MethodPost, "/{id}/editions/changes/{change_id}/undo", "undoAdminBookEditionChange", "Undo the last change of a book within an hour. It puts back exactly what the change did, or answers 409 when an edition changed since. What a person said about the book since stays as they left it.")
	undo.RetrySafety, undo.Errors = RetrySafetyDomainIdentity, conflict
	Register(reg, undo, reg.undoAdminBookEditionChange)
}

func adminBookTag(book *bookworks.BookEditions) EntityTag {
	return RenderETag("admin-book-editions", book.BookID, book.Revision())
}

func adminBookEditionsOf(book *bookworks.BookEditions) *AdminBookEditionsOutput {
	out := &AdminBookEditionsOutput{ETag: adminBookTag(book).String(), Body: AdminBookEditions{BookID: book.BookID, Title: book.Title, Editions: make([]AdminBookEdition, 0, len(book.Editions))}}
	for _, e := range book.Editions {
		edition := AdminBookEdition{ContentID: e.ContentID, Type: e.Type, Title: e.Title, Year: e.Year, Narrators: append([]string{}, e.Narrators...), LibraryIDs: make([]ID, 0, len(e.LibraryIDs)),
			LinkSource: e.LinkSource, LinkedAt: NewInstant(e.LinkedAt), Chosen: e.ContentID == book.ChosenID, DescribesNow: e.ContentID == book.ShownID}
		for _, id := range e.LibraryIDs {
			edition.LibraryIDs = append(edition.LibraryIDs, IDFromInt(int64(id)))
		}
		out.Body.Editions = append(out.Body.Editions, edition)
	}
	out.Body.Undo, out.Body.Change = adminBookChangeOf(book.Undo), adminBookChangeOf(book.Change)
	return out
}

func adminBookChangeOf(change *bookworks.BookChange) *AdminBookEditionChange {
	if change == nil {
		return nil
	}
	return &AdminBookEditionChange{ID: IDFromInt(change.ID), Action: change.Action, ContentID: change.EditionID, ChangedAt: NewInstant(change.At)}
}

func adminBookProblem(err error) *Problem {
	const linked = "path.content_id"
	refuse := func(code, detail string) *Problem {
		return NewProblem(TypeConflict, detail).WithErrors(ProblemError{Location: linked, Code: code, Detail: detail})
	}
	if separated, ok := errors.AsType[*bookworks.SeparatedError](err); ok {
		return refuse("separated", "An administrator recorded that \""+separated.EditionTitle+"\" and \""+separated.OtherTitle+"\" are different books. To join them anyway, link \""+separated.EditionTitle+"\" itself.")
	}
	switch {
	case errors.Is(err, mediacatalog.ErrItemNotFound):
		return NewProblem(TypeNotFound, "Book or edition not found.")
	case errors.Is(err, access.ErrMetadataCurationScope):
		return NewProblem(TypePermissionDenied, "This change needs access to every library that holds one of the editions.")
	case errors.Is(err, bookworks.ErrNotABook):
		return validationProblem(linked, codeInvalid, "Only an audiobook, an ebook or another book can be linked.")
	case errors.Is(err, bookworks.ErrMangaChapter):
		return validationProblem(linked, codeInvalid, "A manga chapter cannot be an edition of a book.")
	case errors.Is(err, bookworks.ErrSameBook):
		return validationProblem(linked, codeInvalid, "A book cannot be linked to itself.")
	case errors.Is(err, bookworks.ErrNoLibrary):
		return refuse("not_in_library", "This edition is in no library now, so it cannot be linked.")
	case errors.Is(err, bookworks.ErrOnlyEdition):
		return refuse("only_edition", "This is the book's only edition.")
	case errors.Is(err, bookworks.ErrChangedSince):
		return NewProblem(TypeConflict, "An edition changed since, so this change can no longer be undone.").
			WithErrors(ProblemError{Location: "path.change_id", Code: "changed_since", Detail: "An edition changed since, so this change can no longer be undone."})
	case errors.Is(err, bookworks.ErrListsInFiles):
		const detail = "This change joined two books, and this server cannot part their favorites and other lists again. Move the edition out instead."
		return NewProblem(TypeConflict, detail).WithErrors(ProblemError{Location: "path.change_id", Code: "sqlite_user_store", Detail: detail})
	case errors.Is(err, bookworks.ErrBusy):
		return NewProblem(TypeConflict, "Silo is changing this book right now. Try again in a moment.")
	}
	return serviceProblem(err)
}

func (reg *Registry) listAdminBookEditions(ctx context.Context, in *AdminBookEditionsInput) (*AdminBookEditionsOutput, error) {
	if reg.deps.AdminBooks == nil {
		return nil, unavailable("books")
	}
	book, err := reg.deps.AdminBooks.BookEditions(ctx, in.ID)
	if err != nil {
		return nil, adminBookProblem(err)
	}
	return adminBookEditionsOf(book), nil
}

// changeAdminBook runs a guarded change of the book's editions.
func (reg *Registry) changeAdminBook(ctx context.Context, bookID, contentID, ifMatch, ifNoneMatch string, apply func(AdminBooksService, context.Context, bookworks.Change) (*bookworks.BookEditions, error)) (*AdminBookEditionsOutput, error) {
	service := reg.deps.AdminBooks
	if service == nil {
		return nil, unavailable("books")
	}
	current, err := service.BookEditions(ctx, bookID)
	if err != nil {
		return nil, adminBookProblem(err)
	}
	if p := EvaluateGuardedPreconditions(ifMatch, ifNoneMatch, adminBookTag(current)); p != nil {
		return nil, p
	}
	change := bookworks.Change{BookID: bookID, ContentID: contentID, UserID: claimsFrom(ctx).UserID}
	if ifMatch != "*" {
		revision := current.Revision()
		change.Revision = &revision
	}
	book, err := apply(service, ctx, change)
	if errors.Is(err, bookworks.ErrStale) {
		if current, err = service.BookEditions(ctx, bookID); err != nil {
			return nil, adminBookProblem(err)
		}
		return nil, StaleVersionProblem(adminBookTag(current))
	}
	if err != nil {
		return nil, adminBookProblem(err)
	}
	return adminBookEditionsOf(book), nil
}

func (reg *Registry) linkAdminBookEdition(ctx context.Context, in *AdminBookEditionInput) (*AdminBookEditionsOutput, error) {
	return reg.changeAdminBook(ctx, in.ID, in.ContentID, in.IfMatch, in.IfNoneMatch, AdminBooksService.LinkBookEdition)
}

func (reg *Registry) moveAdminBookEditionOut(ctx context.Context, in *AdminBookEditionInput) (*struct{}, error) {
	_, err := reg.changeAdminBook(ctx, in.ID, in.ContentID, in.IfMatch, in.IfNoneMatch, AdminBooksService.MoveBookEditionOut)
	return nil, err
}

func (reg *Registry) chooseAdminBookEdition(ctx context.Context, in *AdminBookChoiceInput) (*AdminBookEditionsOutput, error) {
	return reg.changeAdminBook(ctx, in.ID, in.Body.ContentID, in.IfMatch, in.IfNoneMatch, AdminBooksService.ChooseBookEdition)
}

func (reg *Registry) undoAdminBookEditionChange(ctx context.Context, in *AdminBookUndoInput) (*AdminBookEditionsOutput, error) {
	if reg.deps.AdminBooks == nil {
		return nil, unavailable("books")
	}
	changeID, p := in.ChangeID.positive("path.change_id")
	if p != nil {
		return nil, p
	}
	book, err := reg.deps.AdminBooks.UndoBookEditionChange(ctx, bookworks.Change{BookID: in.ID, UserID: claimsFrom(ctx).UserID}, int64(changeID))
	if err != nil {
		return nil, adminBookProblem(err)
	}
	return adminBookEditionsOf(book), nil
}
