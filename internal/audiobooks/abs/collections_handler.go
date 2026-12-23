package abs

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/oklog/ulid/v2"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// Collections follow Audiobookshelf's CollectionController: a collection
// belongs to one library and every reader of that library sees it; creating
// or changing one needs Audiobookshelf's update permission and deleting one
// its delete permission (requireABSWrite). A lookup answers 404 before the
// permission check answers 403, as Audiobookshelf's middleware does.

// Socket events a collection change publishes to the user who made it.
const (
	eventCollectionAdded   = "collection_added"
	eventCollectionUpdated = "collection_updated"
	eventCollectionRemoved = "collection_removed"
)

// collectionBody is the JSON body of POST /collections.
// Fields are untyped because Audiobookshelf validates their JavaScript types
// itself rather than rejecting the body.
type collectionBody struct {
	Name        any   `json:"name"`
	Description any   `json:"description"`
	LibraryID   any   `json:"libraryId"`
	Books       []any `json:"books"`
}

// collectionBooksBody is the body of the batch routes, {books: [ids]}.
type collectionBooksBody struct {
	Books []any `json:"books"`
}

// stringIDs keeps the non-empty strings of a JSON array, as
// Audiobookshelf's `.filter((b) => !!b && typeof b == 'string')` does.
func stringIDs(values []any) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		if s, ok := v.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

// decodeABSBody decodes a JSON body capped at 1 MiB. An empty body decodes
// as {}.
func decodeABSBody(r *http.Request, v any) error {
	err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(v)
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

// collectionLibrary returns the library a collection is listed in among
// libs (the caller's readable libraries): its own, or the first readable
// one for a row from before collections recorded a library. ok is false when
// the caller cannot read the collection's library.
func collectionLibrary(libraryID int64, libs []AudiobookLibrary) (AudiobookLibrary, bool) {
	if libraryID == 0 {
		if len(libs) == 0 {
			return AudiobookLibrary{}, false
		}
		return libs[0], true
	}
	for _, lib := range libs {
		if lib.ID == libraryID {
			return lib, true
		}
	}
	return AudiobookLibrary{}, false
}

// collectionVisibleTo reports whether the principal may read c: every
// public collection, and a private one (from before collections were
// library-wide) only by its creator.
func collectionVisibleTo(c Collection, a ctxAuth) bool {
	return c.IsPublic || sameABSPrincipal(a, c.UserID, c.ProfileID)
}

// loadCollection resolves the {id} collection for a request, answering 404
// "Collection not found" like Audiobookshelf when it is missing, not visible
// to the caller, or in a library the caller cannot read.
func (h *Handler) loadCollection(w http.ResponseWriter, r *http.Request, a ctxAuth, access catalog.AccessFilter) (Collection, AudiobookLibrary, bool) {
	c, err := h.deps.CollectionStore.GetCollection(r.Context(), chiURLID(r))
	if err != nil && !errors.Is(err, ErrNotFound) {
		slog.ErrorContext(r.Context(), "abs collection get failed", "component", "audiobooks", "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return Collection{}, AudiobookLibrary{}, false
	}
	var lib AudiobookLibrary
	found := err == nil && collectionVisibleTo(c, a)
	if found {
		libs, lerr := h.deps.MediaStore.ListAudiobookLibraries(r.Context(), access)
		if lerr != nil {
			slog.ErrorContext(r.Context(), "abs collection libraries failed", "component", "audiobooks", "err", lerr)
			writeABSStatus(w, http.StatusInternalServerError)
			return Collection{}, AudiobookLibrary{}, false
		}
		lib, found = collectionLibrary(c.LibraryID, libs)
	}
	if !found {
		writeABSText(w, http.StatusNotFound, "Collection not found")
		return Collection{}, AudiobookLibrary{}, false
	}
	return c, lib, true
}

// collectionJSON renders c as Audiobookshelf's expanded collection: its books
// the caller may see, as expanded library items in collection order. It
// returns nil when the collection has books but the caller may see none of
// them, which Audiobookshelf hides from that user.
func (h *Handler) collectionJSON(ctx context.Context, c Collection, lib AudiobookLibrary, baseURL string, access catalog.AccessFilter) (*absCollection, error) {
	rows, err := h.deps.CollectionStore.ListCollectionItems(ctx, c.ID)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(rows))
	for i, it := range rows {
		ids[i] = it.LibraryItemID
	}
	books, err := h.orderedAudiobooks(ctx, ids, access)
	if err != nil {
		return nil, err
	}
	if len(books) == 0 && len(rows) > 0 {
		return nil, nil
	}
	expanded := h.expandedItems(ctx, books, lib, baseURL, access)
	out := make([]map[string]any, 0, len(books))
	for _, b := range books {
		out = append(out, expanded[b.ContentID])
	}
	return collectionToABS(c, audiobookLibraryID(lib), out), nil
}

// orderedAudiobooks loads the audiobooks among ids the caller may see, in the
// order of ids.
func (h *Handler) orderedAudiobooks(ctx context.Context, ids []string, access catalog.AccessFilter) ([]*models.MediaItem, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	byID, err := h.deps.MediaStore.GetAudiobooksByIDs(ctx, ids, access)
	if err != nil {
		return nil, err
	}
	out := make([]*models.MediaItem, 0, len(byID))
	for _, id := range ids {
		if it := byID[id]; it != nil {
			out = append(out, it)
		}
	}
	return out, nil
}

// visibleCollections renders collections the caller may read, in creation
// order, restricted to library when it is non-nil. When limit > 0 it slices to
// the requested page before hydrating expanded book items (and their disk
// folder listings), returning the page and total visible count.
func (h *Handler) visibleCollections(r *http.Request, a ctxAuth, access catalog.AccessFilter, library *AudiobookLibrary, limit, page int) ([]*absCollection, int, error) {
	ctx := r.Context()
	rows, err := h.deps.CollectionStore.ListVisibleCollections(ctx, a.UserID, a.ProfileID)
	if err != nil {
		return nil, 0, err
	}
	libs, err := h.deps.MediaStore.ListAudiobookLibraries(ctx, access)
	if err != nil {
		return nil, 0, err
	}
	type candidate struct {
		c     Collection
		lib   AudiobookLibrary
		items []CollectionItem
	}
	candidates := make([]candidate, 0, len(rows))
	allBookIDs := make([]string, 0)
	seenBook := map[string]bool{}
	for _, c := range rows {
		lib, ok := collectionLibrary(c.LibraryID, libs)
		if library != nil {
			if c.LibraryID != 0 && c.LibraryID != library.ID {
				continue
			}
			lib, ok = *library, true
		}
		if !ok {
			continue
		}
		items, err := h.deps.CollectionStore.ListCollectionItems(ctx, c.ID)
		if err != nil {
			return nil, 0, err
		}
		for _, it := range items {
			if !seenBook[it.LibraryItemID] {
				seenBook[it.LibraryItemID] = true
				allBookIDs = append(allBookIDs, it.LibraryItemID)
			}
		}
		candidates = append(candidates, candidate{c: c, lib: lib, items: items})
	}
	var byID map[string]*models.MediaItem
	if len(allBookIDs) > 0 {
		byID, err = h.deps.MediaStore.GetAudiobooksByIDs(ctx, allBookIDs, access)
		if err != nil {
			return nil, 0, err
		}
	}
	type visibleEntry struct {
		c     Collection
		lib   AudiobookLibrary
		books []*models.MediaItem
	}
	visible := make([]visibleEntry, 0, len(candidates))
	for _, cand := range candidates {
		books := make([]*models.MediaItem, 0, len(cand.items))
		for _, it := range cand.items {
			if b := byID[it.LibraryItemID]; b != nil {
				books = append(books, b)
			}
		}
		if len(books) == 0 && len(cand.items) > 0 {
			continue
		}
		visible = append(visible, visibleEntry{c: cand.c, lib: cand.lib, books: books})
	}
	total := len(visible)
	start, end := pageBounds(total, limit, page)
	baseURL := h.absBaseURL(r)
	out := make([]*absCollection, 0, end-start)
	for _, entry := range visible[start:end] {
		expanded := h.expandedItems(ctx, entry.books, entry.lib, baseURL, access)
		itemsOut := make([]map[string]any, 0, len(entry.books))
		for _, b := range entry.books {
			itemsOut = append(itemsOut, expanded[b.ContentID])
		}
		out = append(out, collectionToABS(entry.c, audiobookLibraryID(entry.lib), itemsOut))
	}
	return out, total, nil
}

// handleListCollections — GET /collections: every collection the caller may
// read, as {collections: [...]}.
func (h *Handler) handleListCollections(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	if h.deps.CollectionStore == nil {
		writeJSON(w, http.StatusOK, map[string]any{"collections": []any{}})
		return
	}
	access, ok := h.requireAccess(w, r, a)
	if !ok {
		return
	}
	out, _, err := h.visibleCollections(r, a, access, nil, 0, 0)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs collection list failed", "component", "audiobooks", "err", err, "user", a.UserID)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"collections": out})
}

// handleListLibraryCollections — GET /libraries/{libraryId}/collections: the
// library's collections in Audiobookshelf's paged envelope; limit 0 (or none)
// returns them all.
func (h *Handler) handleListLibraryCollections(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	lib, access, ok := h.resolveLibrary(w, r)
	if !ok {
		return
	}
	limit, page, ok := libraryPagingChecked(w, r)
	if !ok {
		return
	}
	include := splitInclude(r.URL.Query().Get("include"))
	out := []*absCollection{}
	total := 0
	if h.deps.CollectionStore != nil {
		var err error
		out, total, err = h.visibleCollections(r, a, access, &lib, limit, page)
		if err != nil {
			slog.ErrorContext(r.Context(), "abs library collection list failed", "component", "audiobooks", "err", err, "user", a.UserID)
			writeABSStatus(w, http.StatusInternalServerError)
			return
		}
	}
	if slices.Contains(include, "rssfeed") {
		for _, c := range out {
			c.RSSFeed = h.collectionFeed(r.Context(), a, access, c.ID)
		}
	}
	writeJSON(w, http.StatusOK, libraryListEnvelope(out, total, limit, page, r.URL.Query(), include))
}

// chiURLID is a tiny shim around chi.URLParam(r, "id") so handler call
// sites read uniformly.
func chiURLID(r *http.Request) string { return chi.URLParam(r, "id") }

// collectionWriteSetup runs the steps every collection write shares: auth,
// store, access, the collection lookup (404) and then the permission check
// (403), in Audiobookshelf's order.
func (h *Handler) collectionWriteSetup(w http.ResponseWriter, r *http.Request) (ctxAuth, catalog.AccessFilter, Collection, AudiobookLibrary, bool) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return ctxAuth{}, catalog.AccessFilter{}, Collection{}, AudiobookLibrary{}, false
	}
	if h.deps.CollectionStore == nil {
		writeABSText(w, http.StatusNotFound, "Collection not found")
		return ctxAuth{}, catalog.AccessFilter{}, Collection{}, AudiobookLibrary{}, false
	}
	access, ok := h.requireAccess(w, r, a)
	if !ok {
		return ctxAuth{}, catalog.AccessFilter{}, Collection{}, AudiobookLibrary{}, false
	}
	c, lib, ok := h.loadCollection(w, r, a, access)
	if !ok || !h.requireABSWrite(w, r, a) {
		return ctxAuth{}, catalog.AccessFilter{}, Collection{}, AudiobookLibrary{}, false
	}
	return a, access, c, lib, true
}

// respondCollection re-reads c and answers with its expanded JSON, publishing
// event (when non-empty) with the same payload.
func (h *Handler) respondCollection(w http.ResponseWriter, r *http.Request, a ctxAuth, access catalog.AccessFilter, c Collection, lib AudiobookLibrary, event string) {
	if persisted, err := h.deps.CollectionStore.GetCollection(r.Context(), c.ID); err == nil {
		c = persisted
	}
	baseURL := h.absBaseURL(r)
	obj, err := h.collectionJSON(r.Context(), c, lib, baseURL, access)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs collection render failed", "component", "audiobooks", "err", err, "id", c.ID)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	if event != "" && obj != nil {
		eventObj := obj
		if c.IsPublic && h.deps.Publisher != nil {
			if full, ferr := h.collectionJSON(r.Context(), c, lib, baseURL, emptyAccessFilter()); ferr == nil && full != nil {
				eventObj = full
			}
		}
		h.emitCollectionEvent(r.Context(), a, c, lib, event, eventObj)
	}
	writeJSON(w, http.StatusOK, obj)
}

// emitCollectionEvent publishes a collection lifecycle event: public
// collections go to every reader of lib (filtered per recipient for book
// visibility); legacy private collections go to the actor alone.
func (h *Handler) emitCollectionEvent(ctx context.Context, a ctxAuth, c Collection, lib AudiobookLibrary, event string, obj *absCollection) {
	if h.deps.Publisher == nil || event == "" || obj == nil {
		return
	}
	if !c.IsPublic {
		h.emit(ctx, principalAudience(a.UserID, a.ProfileID), event, obj)
		return
	}
	data, err := json.Marshal(obj)
	if err != nil {
		slog.WarnContext(ctx, "abs socket: encode collection event failed", "component", "audiobooks", "event", event, "err", err)
		return
	}
	bookIDs := make([]string, 0, len(obj.Books))
	for _, b := range obj.Books {
		if id, _ := b["id"].(string); id != "" {
			bookIDs = append(bookIDs, id)
		}
	}
	h.deps.Publisher.PublishSocket(context.WithoutCancel(ctx), SocketMessage{
		Event:      event,
		To:         SocketAudience{Kind: SocketToLibrary, LibraryID: audiobookLibraryID(lib)},
		Data:       data,
		ContentIDs: bookIDs,
	})
}

// handleCreateCollection — POST /collections. Body {name, libraryId, books,
// description?}: the collection is created with its books, in order, in one
// step. Audiobookshelf refuses a collection without books.
func (h *Handler) handleCreateCollection(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	if !h.requireABSWrite(w, r, a) {
		return
	}
	if h.deps.CollectionStore == nil {
		writeABSStatus(w, http.StatusServiceUnavailable)
		return
	}
	access, ok := h.requireAccess(w, r, a)
	if !ok {
		return
	}
	var body collectionBody
	if err := decodeABSBody(r, &body); err != nil {
		writeABSStatus(w, http.StatusBadRequest)
		return
	}
	name, _ := body.Name.(string)
	name = stripAllTags(name)
	libraryID, _ := body.LibraryID.(string)
	if name == "" || libraryID == "" {
		writeABSText(w, http.StatusBadRequest, "Invalid collection data")
		return
	}
	description, okDesc := optionalString(body.Description)
	if !okDesc {
		writeABSText(w, http.StatusBadRequest, "Invalid collection description")
		return
	}
	lib, ok := h.readableLibrary(r.Context(), access, libraryID)
	if !ok {
		writeABSStatus(w, http.StatusForbidden)
		return
	}
	books := stringIDs(body.Books)
	if len(books) == 0 {
		writeABSText(w, http.StatusBadRequest, "Invalid collection data. No books")
		return
	}
	found, err := h.deps.MediaStore.AudiobooksInLibrary(r.Context(), lib.ID, books, access)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs collection create: book lookup failed", "component", "audiobooks", "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	if !allFound(books, found) {
		writeABSText(w, http.StatusBadRequest, "Invalid collection data. Invalid books")
		return
	}
	c := Collection{
		ID:          ulid.Make().String(),
		UserID:      a.UserID,
		ProfileID:   a.ProfileID,
		LibraryID:   lib.ID,
		Name:        name,
		Description: description,
		IsPublic:    true,
		Books:       books,
	}
	if err := h.deps.CollectionStore.CreateCollection(r.Context(), c); err != nil {
		slog.ErrorContext(r.Context(), "abs collection create failed", "component", "audiobooks", "err", err, "user", a.UserID)
		writeABSText(w, http.StatusInternalServerError, "Failed to create collection")
		return
	}
	h.respondCollection(w, r, a, access, c, lib, eventCollectionAdded)
}

// allFound reports whether every id is in found, which holds only requested
// IDs. A repeated id fails, as Audiobookshelf compares the counts.
func allFound(ids []string, found map[string]bool) bool {
	return len(found) == len(ids)
}

// optionalString reads an optional description: a missing or falsy value is
// "", a string is itself, and any other truthy value is invalid.
func optionalString(v any) (string, bool) {
	switch d := v.(type) {
	case nil:
		return "", true
	case string:
		return d, true
	case bool:
		return "", !d
	case float64:
		return "", d == 0
	default:
		return "", false
	}
}

// readableLibrary finds the audiobook library with the given wire ID among
// those the caller may read.
func (h *Handler) readableLibrary(ctx context.Context, access catalog.AccessFilter, id string) (AudiobookLibrary, bool) {
	libs, err := h.deps.MediaStore.ListAudiobookLibraries(ctx, access)
	if err != nil || len(libs) == 0 {
		return AudiobookLibrary{}, false
	}
	if id == VirtualLibraryID {
		return libs[0], true
	}
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return AudiobookLibrary{}, false
	}
	for _, lib := range libs {
		if lib.ID == n {
			return lib, true
		}
	}
	return AudiobookLibrary{}, false
}

// handleGetCollection — GET /collections/{id}. 404 when the caller may not
// read the collection or may see none of its books.
func (h *Handler) handleGetCollection(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	if h.deps.CollectionStore == nil {
		writeABSText(w, http.StatusNotFound, "Collection not found")
		return
	}
	access, ok := h.requireAccess(w, r, a)
	if !ok {
		return
	}
	c, lib, ok := h.loadCollection(w, r, a, access)
	if !ok {
		return
	}
	obj, err := h.collectionJSON(r.Context(), c, lib, h.absBaseURL(r), access)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs collection render failed", "component", "audiobooks", "err", err, "id", c.ID)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	if obj == nil {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	if slices.Contains(splitInclude(r.URL.Query().Get("include")), "rssfeed") {
		obj.RSSFeed = h.collectionFeed(r.Context(), a, access, c.ID)
	}
	writeJSON(w, http.StatusOK, obj)
}

// handleUpdateCollection — PATCH /collections/{id}. Updates name and
// description when sent and, given books, reorders the collection to match.
func (h *Handler) handleUpdateCollection(w http.ResponseWriter, r *http.Request) {
	a, access, c, lib, ok := h.collectionWriteSetup(w, r)
	if !ok {
		return
	}
	var body struct {
		Name any `json:"name"`
		// Description stays raw so a sent null is told from an absent key.
		Description json.RawMessage `json:"description"`
		Books       []any           `json:"books"`
	}
	if err := decodeABSBody(r, &body); err != nil {
		writeABSStatus(w, http.StatusBadRequest)
		return
	}
	updated := false
	next := c
	if body.Description != nil {
		var v any
		_ = json.Unmarshal(body.Description, &v)
		description, _ := v.(string)
		if description != c.Description {
			next.Description = description
			updated = true
		}
	}
	if name, ok := body.Name.(string); ok {
		cleaned := stripAllTags(name)
		if strings.TrimSpace(cleaned) == "" {
			writeABSText(w, http.StatusBadRequest, "Invalid collection data")
			return
		}
		if cleaned != c.Name {
			next.Name = cleaned
			updated = true
		}
	}
	if updated {
		if err := h.deps.CollectionStore.UpdateCollection(r.Context(), next); err != nil {
			slog.ErrorContext(r.Context(), "abs collection update failed", "component", "audiobooks", "err", err, "id", c.ID)
			writeABSStatus(w, http.StatusInternalServerError)
			return
		}
	}
	if order := stringIDsKeepEmpty(body.Books); len(body.Books) > 0 {
		reordered, err := h.deps.CollectionStore.ReorderCollectionItems(r.Context(), c.ID, order)
		if err != nil {
			slog.ErrorContext(r.Context(), "abs collection reorder failed", "component", "audiobooks", "err", err, "id", c.ID)
			writeABSStatus(w, http.StatusInternalServerError)
			return
		}
		updated = updated || reordered
	}
	event := ""
	if updated {
		event = eventCollectionUpdated
	}
	h.respondCollection(w, r, a, access, next, lib, event)
}

// stringIDsKeepEmpty is stringIDs for a reorder list, where any value is a
// position and a non-string simply matches no book.
func stringIDsKeepEmpty(values []any) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		s, _ := v.(string)
		out = append(out, s)
	}
	return out
}

// handleAddCollectionBook — POST /collections/{id}/book with body {id}
// (Audiobookshelf), or POST /collections/{id}/book/{bookId} (Silo's earlier
// path form, kept as an alias). Adds one book of the collection's library.
func (h *Handler) handleAddCollectionBook(w http.ResponseWriter, r *http.Request) {
	a, access, c, lib, ok := h.collectionWriteSetup(w, r)
	if !ok {
		return
	}
	bookID := chi.URLParam(r, "bookId")
	if bookID == "" {
		var body struct {
			ID any `json:"id"`
		}
		if err := decodeABSBody(r, &body); err != nil {
			writeABSStatus(w, http.StatusBadRequest)
			return
		}
		bookID, _ = body.ID.(string)
	}
	item, err := h.deps.MediaStore.GetAudiobookByID(r.Context(), bookID, access)
	if bookID == "" || err != nil || item == nil {
		writeABSText(w, http.StatusNotFound, "Book not found")
		return
	}
	inLib, err := h.deps.MediaStore.AudiobooksInLibrary(r.Context(), lib.ID, []string{bookID}, access)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs collection add: library lookup failed", "component", "audiobooks", "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	if !inLib[bookID] {
		writeABSText(w, http.StatusBadRequest, "Book in different library")
		return
	}
	rows, err := h.deps.CollectionStore.ListCollectionItems(r.Context(), c.ID)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs collection add: list items failed", "component", "audiobooks", "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	if slices.ContainsFunc(rows, func(it CollectionItem) bool { return it.LibraryItemID == bookID }) {
		writeABSText(w, http.StatusBadRequest, "Book already in collection")
		return
	}
	if err := h.deps.CollectionStore.AddCollectionItems(r.Context(), c.ID, []string{bookID}); err != nil {
		slog.ErrorContext(r.Context(), "abs collection add-item failed", "component", "audiobooks", "err", err, "id", c.ID, "book", bookID)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	h.respondCollection(w, r, a, access, c, lib, eventCollectionUpdated)
}

// handleRemoveCollectionBook — DELETE /collections/{id}/book/{bookId}. A book
// not in the collection leaves it unchanged; an unknown book is 404.
func (h *Handler) handleRemoveCollectionBook(w http.ResponseWriter, r *http.Request) {
	a, access, c, lib, ok := h.collectionWriteSetup(w, r)
	if !ok {
		return
	}
	bookID := chi.URLParam(r, "bookId")
	rows, err := h.deps.CollectionStore.ListCollectionItems(r.Context(), c.ID)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs collection remove: list items failed", "component", "audiobooks", "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	if !slices.ContainsFunc(rows, func(it CollectionItem) bool { return it.LibraryItemID == bookID }) {
		if item, err := h.deps.MediaStore.GetAudiobookByID(r.Context(), bookID, access); err != nil || item == nil {
			writeABSStatus(w, http.StatusNotFound)
			return
		}
		h.respondCollection(w, r, a, access, c, lib, "")
		return
	}
	if err := h.deps.CollectionStore.RemoveCollectionItems(r.Context(), c.ID, []string{bookID}); err != nil {
		slog.ErrorContext(r.Context(), "abs collection remove-item failed", "component", "audiobooks", "err", err, "id", c.ID, "book", bookID)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	h.respondCollection(w, r, a, access, c, lib, eventCollectionUpdated)
}

// handleBatchAddCollectionBooks — POST /collections/{id}/batch/add with body
// {books: [ids]}. Adds the listed books of the collection's library that are
// not in it yet; unknown IDs are skipped, but at least one must be valid.
func (h *Handler) handleBatchAddCollectionBooks(w http.ResponseWriter, r *http.Request) {
	a, access, c, lib, ok := h.collectionWriteSetup(w, r)
	if !ok {
		return
	}
	var body collectionBooksBody
	if err := decodeABSBody(r, &body); err != nil {
		writeABSStatus(w, http.StatusBadRequest)
		return
	}
	books := stringIDs(body.Books)
	if len(books) == 0 {
		writeABSText(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	found, err := h.deps.MediaStore.AudiobooksInLibrary(r.Context(), lib.ID, books, access)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs collection batch add: lookup failed", "component", "audiobooks", "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	valid := slices.DeleteFunc(slices.Clone(books), func(id string) bool { return !found[id] })
	if len(valid) == 0 {
		writeABSText(w, http.StatusBadRequest, "Invalid request body. No valid books")
		return
	}
	rows, err := h.deps.CollectionStore.ListCollectionItems(r.Context(), c.ID)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs collection batch add: list items failed", "component", "audiobooks", "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	added := slices.ContainsFunc(valid, func(id string) bool {
		return !slices.ContainsFunc(rows, func(it CollectionItem) bool { return it.LibraryItemID == id })
	})
	event := ""
	if added {
		if err := h.deps.CollectionStore.AddCollectionItems(r.Context(), c.ID, valid); err != nil {
			slog.ErrorContext(r.Context(), "abs collection batch add failed", "component", "audiobooks", "err", err, "id", c.ID)
			writeABSStatus(w, http.StatusInternalServerError)
			return
		}
		event = eventCollectionUpdated
	}
	h.respondCollection(w, r, a, access, c, lib, event)
}

// handleBatchRemoveCollectionBooks — POST /collections/{id}/batch/remove
// with body {books: [ids]}. An empty list is answered 500, as
// Audiobookshelf does.
func (h *Handler) handleBatchRemoveCollectionBooks(w http.ResponseWriter, r *http.Request) {
	a, access, c, lib, ok := h.collectionWriteSetup(w, r)
	if !ok {
		return
	}
	var body collectionBooksBody
	if err := decodeABSBody(r, &body); err != nil {
		writeABSStatus(w, http.StatusBadRequest)
		return
	}
	books := stringIDs(body.Books)
	if len(books) == 0 {
		writeABSText(w, http.StatusInternalServerError, "Invalid request body")
		return
	}
	rows, err := h.deps.CollectionStore.ListCollectionItems(r.Context(), c.ID)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs collection batch remove: list items failed", "component", "audiobooks", "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	removed := slices.ContainsFunc(rows, func(it CollectionItem) bool { return slices.Contains(books, it.LibraryItemID) })
	event := ""
	if removed {
		if err := h.deps.CollectionStore.RemoveCollectionItems(r.Context(), c.ID, books); err != nil {
			slog.ErrorContext(r.Context(), "abs collection batch remove failed", "component", "audiobooks", "err", err, "id", c.ID)
			writeABSStatus(w, http.StatusInternalServerError)
			return
		}
		event = eventCollectionUpdated
	}
	h.respondCollection(w, r, a, access, c, lib, event)
}

// handleDeleteCollection — DELETE /collections/{id}. Answers 200 "OK" and
// publishes collection_removed with the collection as it was.
func (h *Handler) handleDeleteCollection(w http.ResponseWriter, r *http.Request) {
	a, access, c, lib, ok := h.collectionWriteSetup(w, r)
	if !ok {
		return
	}
	renderAccess := access
	if c.IsPublic {
		renderAccess = emptyAccessFilter()
	}
	obj, err := h.collectionJSON(r.Context(), c, lib, h.absBaseURL(r), renderAccess)
	if err != nil {
		slog.WarnContext(r.Context(), "abs collection delete: render failed", "component", "audiobooks", "err", err, "id", c.ID)
	}
	if err := h.deps.CollectionStore.DeleteCollection(r.Context(), c.ID); err != nil {
		slog.ErrorContext(r.Context(), "abs collection delete failed", "component", "audiobooks", "err", err, "id", c.ID)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	if obj != nil {
		h.emitCollectionEvent(r.Context(), a, c, lib, eventCollectionRemoved, obj)
	}
	writeABSOK(w)
}
