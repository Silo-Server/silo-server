package handlers

import (
	"context"
	"log/slog"

	"github.com/Silo-Server/silo-server/internal/bookworks"
	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/notifications"
)

// AdminBooksHandler changes the editions of books for a metadata curator, and
// tells caches and clients about it.
type AdminBooksHandler struct {
	Books       *bookworks.Service
	EventBus    cache.EventBus
	RealtimeHub *notifications.Hub
}

// BookEditions returns the editions of a book.
func (h *AdminBooksHandler) BookEditions(ctx context.Context, bookID string) (*bookworks.BookEditions, error) {
	return h.Books.Editions(ctx, bookID)
}

// LinkBookEdition links an edition or another book to a book.
func (h *AdminBooksHandler) LinkBookEdition(ctx context.Context, change bookworks.Change) (*bookworks.BookEditions, error) {
	book, err := h.Books.LinkEdition(ctx, change)
	return h.changed(ctx, change, book, err)
}

// MoveBookEditionOut gives an edition a book of its own.
func (h *AdminBooksHandler) MoveBookEditionOut(ctx context.Context, change bookworks.Change) (*bookworks.BookEditions, error) {
	book, err := h.Books.MoveEditionOut(ctx, change)
	return h.changed(ctx, change, book, err)
}

// ChooseBookEdition sets the edition that describes a book.
func (h *AdminBooksHandler) ChooseBookEdition(ctx context.Context, change bookworks.Change) (*bookworks.BookEditions, error) {
	book, err := h.Books.ChooseEdition(ctx, change)
	return h.changed(ctx, change, book, err)
}

// UndoBookEditionChange undoes one of the changes above.
func (h *AdminBooksHandler) UndoBookEditionChange(ctx context.Context, change bookworks.Change, changeID int64) (*bookworks.BookEditions, error) {
	book, err := h.Books.UndoChange(ctx, change, changeID)
	return h.changed(ctx, change, book, err)
}

// changed publishes a committed change. A book that appears, goes or changes
// its ID changes the lists of every library that holds one of its editions, so
// clients are told by library. The publish does not depend on the client
// staying connected.
func (h *AdminBooksHandler) changed(ctx context.Context, change bookworks.Change, book *bookworks.BookEditions, err error) (*bookworks.BookEditions, error) {
	if err != nil {
		return nil, err
	}
	publishCatalogItemChanged(ctx, h.EventBus, change.BookID, change.ContentID, book.BookID)
	if h.RealtimeHub == nil {
		return book, nil
	}
	ctx = context.WithoutCancel(ctx)
	for _, id := range book.Libraries {
		if err := h.RealtimeHub.PublishCatalogLibraryChanged(ctx, notifications.LibraryChangeEvent{LibraryID: id, Reason: "book_editions_changed"}); err != nil {
			slog.WarnContext(ctx, "publish book editions change", "component", "api", "library_id", id, "error", err)
		}
	}
	return book, nil
}
