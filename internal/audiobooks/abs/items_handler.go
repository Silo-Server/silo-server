package abs

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/librarykind"
	"github.com/Silo-Server/silo-server/internal/models"
)

// resolveDefaultLibrary returns the first audiobook library the caller's
// access filter allows (the canonical "default" for response embedding) or a
// virtual fallback when the store is empty or errors. The filter is required:
// an empty filter would pick the server's first library even when the
// caller's profile cannot see it.
func (h *Handler) resolveDefaultLibrary(ctx context.Context, access catalog.AccessFilter) AudiobookLibrary {
	if libs, err := h.deps.MediaStore.ListAudiobookLibraries(ctx, access); err == nil && len(libs) > 0 {
		return libs[0]
	}
	return virtualAudiobookLibrary()
}

// libraryForFiles returns the library, among those access allows, that holds
// a book's files, so the item names its own library and folder; the default
// library when none matches.
func (h *Handler) libraryForFiles(ctx context.Context, access catalog.AccessFilter, files []*models.MediaFile) AudiobookLibrary {
	libs, err := h.deps.MediaStore.ListAudiobookLibraries(ctx, access)
	if err != nil {
		return virtualAudiobookLibrary()
	}
	return pickLibrary(libs, files)
}

// pickLibrary is the library in libs that holds files, else the first, else
// the virtual library.
func pickLibrary(libs []AudiobookLibrary, files []*models.MediaFile) AudiobookLibrary {
	if len(libs) == 0 {
		return virtualAudiobookLibrary()
	}
	for _, f := range files {
		if f == nil {
			continue
		}
		for _, lib := range libs {
			if lib.ID == int64(f.MediaFolderID) {
				return lib
			}
		}
	}
	return libs[0]
}

// virtualAudiobookLibrary is the stand-in library for responses when the
// caller can see no audiobook library, so clients still get a well-formed
// (empty) library.
func virtualAudiobookLibrary() AudiobookLibrary {
	return AudiobookLibrary{ID: 0, Name: VirtualLibraryName, Type: librarykind.TypeBooks}
}

// handleItem — GET /abs/api/items/{id} (and /api/items/{id})
//
// Returns the full ABS LibraryItem with audio track details for the given
// audiobook. The ABS mobile app fetches this when the user opens the
// item-detail page; it reads media.tracks.length to decide whether to render
// the play button and uses the track metadata for offline-download decisions.
func (h *Handler) handleItem(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}

	contentID := chi.URLParam(r, "id")
	if contentID == "" {
		writeABSStatus(w, http.StatusBadRequest)
		return
	}

	access, err := h.accessFilterForAuth(r.Context(), a)
	if err != nil {
		absError(w, r, http.StatusForbidden, "resolve access", err)
		return
	}
	item, err := h.deps.MediaStore.GetAudiobookByID(r.Context(), contentID, access)
	if err != nil || item == nil {
		writeABSStatus(w, http.StatusNotFound)
		return
	}

	files, err := h.deps.MediaStore.GetMediaFiles(r.Context(), contentID, access)
	if err != nil {
		absError(w, r, http.StatusInternalServerError, "load files", err)
		return
	}

	lib := h.libraryForFiles(r.Context(), access, files)
	result := siloItemToLibraryItemDetail(item, files, lib, h.absBaseURL(r), h.bookFolders(r.Context(), access))
	// Real ABS LibraryItemController.findOne sends LibraryItem.toOldJSON
	// unless expanded=1, and reads include only for the expanded form.
	q := r.URL.Query()
	if q.Get("expanded") != "1" {
		writeJSONTagged(w, r, oldLibraryItemJSON(result))
		return
	}
	include := q.Get("include")
	withShare := includeHas(include, "share") && h.isActingAdmin(r.Context(), a)
	if !includeHas(include, "progress") && !includeHas(include, "rssfeed") && !withShare {
		writeJSONTagged(w, r, result)
		return
	}
	out := libraryItemToWireMap(result)
	if includeHas(include, "progress") {
		out["userMediaProgress"] = h.itemProgress(r, a, contentID)
	}
	if includeHas(include, "rssfeed") {
		out["rssFeed"] = h.entityFeedMinified(r.Context(), FeedEntityLibraryItem, contentID)
	}
	// An administrator's include=share adds the book's share, or null.
	if withShare {
		out["mediaItemShare"] = h.itemShareJSON(r.Context(), contentID)
	}
	writeJSONTagged(w, r, out)
}

// itemProgress is the caller's progress row for an item in the ABS shape, or
// nil when there is none. A failed read also yields nil so the book page
// still opens.
func (h *Handler) itemProgress(r *http.Request, a ctxAuth, contentID string) map[string]any {
	if h.deps.ProgressStore == nil {
		return nil
	}
	p, err := h.deps.ProgressStore.GetProgress(r.Context(), a.UserID, a.ProfileID, contentID)
	if err != nil {
		slog.WarnContext(r.Context(), "abs item detail: media progress unavailable", "component", "audiobooks",
			"user_id", a.UserID, "profile_id", a.ProfileID, "item_id", contentID, "err", err)
		return nil
	}
	if p == nil {
		return nil
	}
	return progressRowToABS(*p)
}

// handleSimilarItems — GET /abs/api/items/{id}/similar
//
// Returns similar audiobooks in the canonical ABS paged envelope so
// mobile clients can render the "Similar" rail. Sort metadata is
// "relevance" desc to match continuum-plugin-audiobooks; the envelope
// is emitted even when empty so clients that iterate
// `results`/`total` don't crash.
func (h *Handler) handleSimilarItems(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}

	contentID := chi.URLParam(r, "id")
	if contentID == "" {
		writeABSStatus(w, http.StatusBadRequest)
		return
	}

	const limit = 10
	emptyEnvelope := pagedEnvelope([]any{}, 0, limit, 0, "relevance", true, "", false, "")

	if h.deps.Recommender == nil {
		writeJSON(w, http.StatusOK, emptyEnvelope)
		return
	}

	access, err := h.accessFilterForAuth(r.Context(), a)
	if err != nil {
		absError(w, r, http.StatusForbidden, "resolve access", err)
		return
	}
	ids, err := h.deps.Recommender.Similar(r.Context(), contentID, limit, access)
	if err != nil || len(ids) == 0 {
		writeJSON(w, http.StatusOK, emptyEnvelope)
		return
	}
	lib := h.resolveDefaultLibrary(r.Context(), access)
	baseURL := h.absBaseURL(r)
	byID, err := h.deps.MediaStore.GetAudiobooksByIDs(r.Context(), append(slices.Clone(ids), contentID), access)
	if err != nil {
		absError(w, r, http.StatusInternalServerError, "request failed", err)
		return
	}
	if byID[contentID] == nil {
		// The list would tell what an item the user may not see is like.
		writeJSON(w, http.StatusOK, emptyEnvelope)
		return
	}
	out := make([]LibraryItem, 0, len(ids))
	for _, id := range ids { // preserve recommender order
		si := byID[id]
		if si == nil {
			continue
		}
		out = append(out, siloItemToLibraryItem(si, lib, baseURL))
	}
	writeJSON(w, http.StatusOK, pagedEnvelope(out, len(out), limit, 0, "relevance", true, "", false, ""))
}

const (
	// itemsInProgressLimit is real ABS's default number of listed items.
	itemsInProgressLimit = 25
	// itemsInProgressReadLimit bounds the progress rows read to fill the list.
	// The rows include finished and inaccessible books, which aren't listed.
	itemsInProgressReadLimit = 10000
)

// handleItemsInProgress — GET /abs/api/me/items-in-progress
//
// Matches server/controllers/MeController.js `getAllLibraryItemsInProgress`:
// the envelope is `{ libraryItems: [...] }` and each entry is the item's
// `toOldJSONMinified()` shape spread with a flat `progressLastUpdate` (ms)
// field — real ABS does NOT wrap progress in a nested `userMediaProgress`
// object for this endpoint (that shape belongs to other responses, e.g.
// item-detail). Queries the ProgressStore for in-progress rows, then
// hydrates each with a minified LibraryItem from the catalog. Items
// without a matching catalog entry are skipped silently. The limit applies
// to the items left after that, newest first.
func (h *Handler) handleItemsInProgress(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}

	if h.deps.ProgressStore == nil {
		writeJSONTagged(w, r, map[string]any{"libraryItems": []any{}})
		return
	}

	rows, err := h.deps.ProgressStore.ListProgressForAudiobooks(r.Context(), a.UserID, a.ProfileID, itemsInProgressReadLimit)
	if err != nil {
		absError(w, r, http.StatusInternalServerError, "request failed", err)
		return
	}

	access, err := h.accessFilterForAuth(r.Context(), a)
	if err != nil {
		absError(w, r, http.StatusForbidden, "resolve access", err)
		return
	}
	lib := h.resolveDefaultLibrary(r.Context(), access)
	baseURL := h.absBaseURL(r)
	unfinished := make([]ProgressRow, 0, len(rows))
	for _, p := range rows {
		if !p.IsFinished && p.CurrentSeconds > 0 {
			unfinished = append(unfinished, p)
		}
	}
	items := make([]any, 0, itemsInProgressLimit)
	// Load books in groups and stop once the list is full, so that a long
	// history doesn't load every unfinished book.
	for page := range slices.Chunk(unfinished, itemsInProgressLimit) {
		ids := make([]string, len(page))
		for i, p := range page {
			ids[i] = p.ContentID
		}
		byID, err := h.deps.MediaStore.GetAudiobooksByIDs(r.Context(), ids, access)
		if err != nil {
			absError(w, r, http.StatusInternalServerError, "request failed", err)
			return
		}
		for _, p := range page {
			si := byID[p.ContentID]
			if si == nil || len(items) == itemsInProgressLimit {
				continue
			}
			mli := Minify(siloItemToLibraryItem(si, lib, baseURL))
			wire := minifiedItemToWireMap(mli)
			wire["progressLastUpdate"] = p.UpdatedAt.UnixMilli()
			items = append(items, wire)
		}
		if len(items) == itemsInProgressLimit {
			break
		}
	}
	writeJSONTagged(w, r, map[string]any{"libraryItems": items})
}

// minifiedItemToWireMap reuses the json tags on MinifiedLibraryItem so a
// caller can merge extra keys (e.g. progressLastUpdate) into it inside a
// heterogeneous map[string]any envelope, mirroring the spread-operator
// pattern real ABS uses (`{ ...libraryItem.toOldJSONMinified(), ... }`).
func minifiedItemToWireMap(mli MinifiedLibraryItem) map[string]any {
	b, _ := json.Marshal(mli)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	return m
}

// libraryItemToWireMap is a LibraryItem as its JSON object, for responses
// that add keys to it (include=progress,rssfeed).
func libraryItemToWireMap(li LibraryItem) map[string]any {
	m := map[string]any{}
	if b, err := json.Marshal(li); err == nil {
		_ = json.Unmarshal(b, &m)
	}
	return m
}
