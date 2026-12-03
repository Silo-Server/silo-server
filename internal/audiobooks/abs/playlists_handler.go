package abs

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"

	"github.com/go-chi/chi/v5"
	"github.com/oklog/ulid/v2"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// Playlists follow Audiobookshelf's PlaylistController: each belongs to one
// user (here one account profile) and one library. Only the owner reaches a
// playlist; anyone else gets 403, a missing one 404. A playlist whose last
// entry is removed is deleted.

// playlistRef is one {libraryItemId, episodeId?} element of a playlist body.
// Fields are untyped because Audiobookshelf checks their JavaScript types
// itself.
type playlistRef struct {
	LibraryItemID any `json:"libraryItemId"`
	EpisodeID     any `json:"episodeId"`
}

// entry converts a validated ref.
func (p playlistRef) entry() PlaylistEntry {
	item, _ := p.LibraryItemID.(string)
	episode, _ := p.EpisodeID.(string)
	return PlaylistEntry{LibraryItemID: item, EpisodeID: episode}
}

// valid reports whether the ref has a non-empty string libraryItemId and, if
// it has a truthy episodeId, a string one.
func (p playlistRef) valid() bool {
	item, ok := p.LibraryItemID.(string)
	if !ok || item == "" {
		return false
	}
	return !truthy(p.EpisodeID) || isString(p.EpisodeID)
}

func isString(v any) bool {
	_, ok := v.(string)
	return ok
}

// truthy is JavaScript truthiness for a decoded JSON value.
func truthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case string:
		return t != ""
	case float64:
		return t != 0
	default:
		return true
	}
}

// playlistLibrary returns the library a playlist is listed in among libs:
// its own, or the first readable one for a row from before playlists
// recorded a library.
func playlistLibrary(libraryID int64, libs []AudiobookLibrary) (AudiobookLibrary, bool) {
	return collectionLibrary(libraryID, libs)
}

// loadPlaylist resolves the {id} playlist for its owner, answering 404
// "Playlist not found" when it is missing or in a library the caller cannot
// read, and 403 when it belongs to someone else, as Audiobookshelf does.
func (h *Handler) loadPlaylist(w http.ResponseWriter, r *http.Request, a ctxAuth, access catalog.AccessFilter) (Playlist, AudiobookLibrary, bool) {
	p, err := h.deps.PlaylistStore.GetPlaylist(r.Context(), chi.URLParam(r, "id"))
	if errors.Is(err, ErrNotFound) {
		writeABSText(w, http.StatusNotFound, "Playlist not found")
		return Playlist{}, AudiobookLibrary{}, false
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "abs playlist get failed", "component", "audiobooks", "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return Playlist{}, AudiobookLibrary{}, false
	}
	if !sameABSPrincipal(a, p.UserID, p.ProfileID) {
		writeABSStatus(w, http.StatusForbidden)
		return Playlist{}, AudiobookLibrary{}, false
	}
	libs, err := h.deps.MediaStore.ListAudiobookLibraries(r.Context(), access)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs playlist libraries failed", "component", "audiobooks", "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return Playlist{}, AudiobookLibrary{}, false
	}
	lib, ok := playlistLibrary(p.LibraryID, libs)
	if !ok {
		writeABSText(w, http.StatusNotFound, "Playlist not found")
		return Playlist{}, AudiobookLibrary{}, false
	}
	return p, lib, true
}

// playlistSetup runs the steps every /playlists/{id} route shares: auth,
// store, access and the owner lookup.
func (h *Handler) playlistSetup(w http.ResponseWriter, r *http.Request) (ctxAuth, catalog.AccessFilter, Playlist, AudiobookLibrary, bool) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return ctxAuth{}, catalog.AccessFilter{}, Playlist{}, AudiobookLibrary{}, false
	}
	if h.deps.PlaylistStore == nil {
		writeABSText(w, http.StatusNotFound, "Playlist not found")
		return ctxAuth{}, catalog.AccessFilter{}, Playlist{}, AudiobookLibrary{}, false
	}
	access, ok := h.requireAccess(w, r, a)
	if !ok {
		return ctxAuth{}, catalog.AccessFilter{}, Playlist{}, AudiobookLibrary{}, false
	}
	p, lib, ok := h.loadPlaylist(w, r, a, access)
	if !ok {
		return ctxAuth{}, catalog.AccessFilter{}, Playlist{}, AudiobookLibrary{}, false
	}
	return a, access, p, lib, true
}

// playlistJSON renders p as Audiobookshelf's expanded playlist: each book
// entry the caller may see as {libraryItemId, libraryItem}, in playlist
// order. Silo has no podcasts, so an episode entry has nothing to show.
func (h *Handler) playlistJSON(ctx context.Context, p Playlist, lib AudiobookLibrary, baseURL string, access catalog.AccessFilter) (*absPlaylist, []PlaylistItem, error) {
	rows, err := h.deps.PlaylistStore.ListPlaylistItems(ctx, p.ID)
	if err != nil {
		return nil, nil, err
	}
	ids := make([]string, 0, len(rows))
	for _, it := range rows {
		if it.EpisodeID == "" {
			ids = append(ids, it.LibraryItemID)
		}
	}
	books, err := h.orderedAudiobooks(ctx, ids, access)
	if err != nil {
		return nil, nil, err
	}
	expanded := h.expandedItems(ctx, books, lib, baseURL, access)
	items := make([]absPlaylistItem, 0, len(books))
	for _, b := range books {
		items = append(items, absPlaylistItem{LibraryItemID: b.ContentID, LibraryItem: expanded[b.ContentID]})
	}
	return playlistToABS(p, audiobookLibraryID(lib), items), rows, nil
}

// respondPlaylist re-reads p and answers with its expanded JSON, publishing
// event (when non-empty) to the owner with the same payload.
func (h *Handler) respondPlaylist(w http.ResponseWriter, r *http.Request, a ctxAuth, access catalog.AccessFilter, p Playlist, lib AudiobookLibrary, event string) {
	if persisted, err := h.deps.PlaylistStore.GetPlaylist(r.Context(), p.ID); err == nil {
		p = persisted
	}
	obj, _, err := h.playlistJSON(r.Context(), p, lib, h.absBaseURL(r), access)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs playlist render failed", "component", "audiobooks", "err", err, "id", p.ID)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	if event != "" {
		h.emitPlaylist(r.Context(), p, event, obj)
	}
	writeJSON(w, http.StatusOK, obj)
}

// userPlaylists renders the caller's playlists in libraries it may read,
// restricted to library when it is non-nil. When limit > 0, it slices to the
// requested page before hydrating playlist books and disk folder listings.
func (h *Handler) userPlaylists(r *http.Request, a ctxAuth, access catalog.AccessFilter, library *AudiobookLibrary, limit, page int) ([]*absPlaylist, int, error) {
	rows, err := h.deps.PlaylistStore.ListUserPlaylists(r.Context(), a.UserID, a.ProfileID)
	if err != nil {
		return nil, 0, err
	}
	libs, err := h.deps.MediaStore.ListAudiobookLibraries(r.Context(), access)
	if err != nil {
		return nil, 0, err
	}
	type matchedPlaylist struct {
		p   Playlist
		lib AudiobookLibrary
	}
	matched := make([]matchedPlaylist, 0, len(rows))
	for _, p := range rows {
		lib, ok := playlistLibrary(p.LibraryID, libs)
		if library != nil {
			if p.LibraryID != 0 && p.LibraryID != library.ID {
				continue
			}
			lib, ok = *library, true
		}
		if !ok {
			continue
		}
		matched = append(matched, matchedPlaylist{p: p, lib: lib})
	}
	total := len(matched)
	start, end := pageBounds(total, limit, page)
	baseURL := h.absBaseURL(r)
	out := make([]*absPlaylist, 0, end-start)
	for _, m := range matched[start:end] {
		obj, _, err := h.playlistJSON(r.Context(), m.p, m.lib, baseURL, access)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, obj)
	}
	return out, total, nil
}

// handleListLibraryPlaylists — GET /libraries/{libraryId}/playlists: the
// caller's playlists in the library as {results, total, limit, page}; limit 0
// (or none) returns them all.
func (h *Handler) handleListLibraryPlaylists(w http.ResponseWriter, r *http.Request) {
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
	out := []*absPlaylist{}
	total := 0
	if h.deps.PlaylistStore != nil {
		var err error
		out, total, err = h.userPlaylists(r, a, access, &lib, limit, page)
		if err != nil {
			slog.ErrorContext(r.Context(), "abs library playlist list failed", "component", "audiobooks", "err", err, "user", a.UserID)
			writeABSStatus(w, http.StatusInternalServerError)
			return
		}
	}
	writeJSON(w, http.StatusOK, absPage{Results: out, Total: total, Limit: limit, Page: page})
}

// handleListPlaylists — GET /playlists: the caller's playlists in libraries it
// may read, as {playlists: [...]}.
func (h *Handler) handleListPlaylists(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	if h.deps.PlaylistStore == nil {
		writeJSON(w, http.StatusOK, map[string]any{"playlists": []any{}})
		return
	}
	access, ok := h.requireAccess(w, r, a)
	if !ok {
		return
	}
	out, _, err := h.userPlaylists(r, a, access, nil, 0, 0)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs playlist list failed", "component", "audiobooks", "err", err, "user", a.UserID)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"playlists": out})
}

// handleCreatePlaylist — POST /playlists. Body {name, libraryId,
// description?, items?: [{libraryItemId}]}: the playlist is created with its
// items, in order, in one step. Every item must be a book of the library.
func (h *Handler) handleCreatePlaylist(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	if h.deps.PlaylistStore == nil {
		writeABSStatus(w, http.StatusServiceUnavailable)
		return
	}
	access, ok := h.requireAccess(w, r, a)
	if !ok {
		return
	}
	var body struct {
		Name        any           `json:"name"`
		Description any           `json:"description"`
		LibraryID   any           `json:"libraryId"`
		Items       []playlistRef `json:"items"`
	}
	if err := decodeABSBody(r, &body); err != nil {
		writeABSStatus(w, http.StatusBadRequest)
		return
	}
	name, _ := body.Name.(string)
	name = stripAllTags(name)
	libraryID, _ := body.LibraryID.(string)
	if name == "" || libraryID == "" {
		writeABSText(w, http.StatusBadRequest, "Invalid playlist data")
		return
	}
	description, okDesc := optionalString(body.Description)
	if !okDesc {
		writeABSText(w, http.StatusBadRequest, "Invalid playlist description")
		return
	}
	lib, ok := h.readableLibrary(r.Context(), access, libraryID)
	if !ok {
		writeABSStatus(w, http.StatusForbidden)
		return
	}
	isPodcast := slices.ContainsFunc(body.Items, func(p playlistRef) bool { return truthy(p.EpisodeID) })
	entries := make([]PlaylistEntry, 0, len(body.Items))
	for _, ref := range body.Items {
		if item, ok := ref.LibraryItemID.(string); !ok || item == "" {
			writeABSText(w, http.StatusBadRequest, "Invalid playlist item")
			return
		}
		if isPodcast && (!truthy(ref.EpisodeID) || !isString(ref.EpisodeID)) {
			writeABSText(w, http.StatusBadRequest, "Invalid playlist item episodeId")
			return
		}
		entries = append(entries, ref.entry())
	}
	valid, err := h.booksInLibrary(r.Context(), lib.ID, entries, access)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs playlist create: item lookup failed", "component", "audiobooks", "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	if !valid {
		writeABSText(w, http.StatusBadRequest, "Invalid playlist data. Invalid items")
		return
	}
	p := Playlist{
		ID:          ulid.Make().String(),
		UserID:      a.UserID,
		ProfileID:   a.ProfileID,
		LibraryID:   lib.ID,
		Name:        name,
		Description: description,
		Items:       entries,
	}
	if err := h.deps.PlaylistStore.CreatePlaylist(r.Context(), p); err != nil {
		slog.ErrorContext(r.Context(), "abs playlist create failed", "component", "audiobooks", "err", err, "user", a.UserID)
		writeABSText(w, http.StatusInternalServerError, "Failed to create playlist")
		return
	}
	h.respondPlaylist(w, r, a, access, p, lib, "playlist_added")
}

// booksInLibrary reports whether every entry names a book of the library
// the caller may see. Silo serves no podcast library, so an episode entry
// never does.
func (h *Handler) booksInLibrary(ctx context.Context, libraryID int64, entries []PlaylistEntry, access catalog.AccessFilter) (bool, error) {
	if slices.ContainsFunc(entries, func(e PlaylistEntry) bool { return e.EpisodeID != "" }) {
		return false, nil
	}
	ids := uniqueItemIDs(entries)
	if len(ids) == 0 {
		return true, nil
	}
	found, err := h.deps.MediaStore.AudiobooksInLibrary(ctx, libraryID, ids, access)
	return len(found) == len(ids), err
}

// uniqueItemIDs returns the distinct library item IDs of entries in order.
func uniqueItemIDs(entries []PlaylistEntry) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		if !slices.Contains(out, e.LibraryItemID) {
			out = append(out, e.LibraryItemID)
		}
	}
	return out
}

// handleCreatePlaylistFromCollection — POST /playlists/collection/{collectionId}:
// a new playlist of the caller's with the collection's name, description and
// the books of it the caller may see, in collection order. No permission
// beyond reading the collection is needed, as in Audiobookshelf.
func (h *Handler) handleCreatePlaylistFromCollection(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	if h.deps.PlaylistStore == nil || h.deps.CollectionStore == nil {
		writeABSText(w, http.StatusNotFound, "Collection not found")
		return
	}
	access, ok := h.requireAccess(w, r, a)
	if !ok {
		return
	}
	c, err := h.deps.CollectionStore.GetCollection(r.Context(), chi.URLParam(r, "collectionId"))
	if err != nil && !errors.Is(err, ErrNotFound) {
		slog.ErrorContext(r.Context(), "abs playlist from collection: get failed", "component", "audiobooks", "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	var lib AudiobookLibrary
	found := err == nil && collectionVisibleTo(c, a)
	if found {
		libs, lerr := h.deps.MediaStore.ListAudiobookLibraries(r.Context(), access)
		if lerr != nil {
			slog.ErrorContext(r.Context(), "abs playlist from collection: libraries failed", "component", "audiobooks", "err", lerr)
			writeABSStatus(w, http.StatusInternalServerError)
			return
		}
		lib, found = collectionLibrary(c.LibraryID, libs)
	}
	var books []string
	if found {
		rows, err := h.deps.CollectionStore.ListCollectionItems(r.Context(), c.ID)
		if err != nil {
			slog.ErrorContext(r.Context(), "abs playlist from collection: items failed", "component", "audiobooks", "err", err)
			writeABSStatus(w, http.StatusInternalServerError)
			return
		}
		ids := make([]string, len(rows))
		for i, it := range rows {
			ids[i] = it.LibraryItemID
		}
		visible, err := h.orderedAudiobooks(r.Context(), ids, access)
		if err != nil {
			slog.ErrorContext(r.Context(), "abs playlist from collection: books failed", "component", "audiobooks", "err", err)
			writeABSStatus(w, http.StatusInternalServerError)
			return
		}
		for _, b := range visible {
			books = append(books, b.ContentID)
		}
		// A collection with books the caller may see none of is hidden.
		found = len(books) > 0 || len(rows) == 0
	}
	if !found {
		writeABSText(w, http.StatusNotFound, "Collection not found")
		return
	}
	if len(books) == 0 {
		writeABSText(w, http.StatusBadRequest, "Collection has no books")
		return
	}
	entries := make([]PlaylistEntry, len(books))
	for i, id := range books {
		entries[i] = PlaylistEntry{LibraryItemID: id}
	}
	p := Playlist{
		ID:          ulid.Make().String(),
		UserID:      a.UserID,
		ProfileID:   a.ProfileID,
		LibraryID:   lib.ID,
		Name:        c.Name,
		Description: c.Description,
		Items:       entries,
	}
	if err := h.deps.PlaylistStore.CreatePlaylist(r.Context(), p); err != nil {
		slog.ErrorContext(r.Context(), "abs playlist from collection failed", "component", "audiobooks", "err", err, "user", a.UserID)
		writeABSText(w, http.StatusInternalServerError, "Failed to create playlist")
		return
	}
	h.respondPlaylist(w, r, a, access, p, lib, "playlist_added")
}

// handleGetPlaylist — GET /playlists/{id}.
func (h *Handler) handleGetPlaylist(w http.ResponseWriter, r *http.Request) {
	a, access, p, lib, ok := h.playlistSetup(w, r)
	if !ok {
		return
	}
	h.respondPlaylist(w, r, a, access, p, lib, "")
}

// handleUpdatePlaylist — PATCH /playlists/{id}. Updates a non-empty name or
// description and, given items, reorders the playlist to match them; the
// list must name every entry.
func (h *Handler) handleUpdatePlaylist(w http.ResponseWriter, r *http.Request) {
	a, access, p, lib, ok := h.playlistSetup(w, r)
	if !ok {
		return
	}
	var body struct {
		Name        any             `json:"name"`
		Description any             `json:"description"`
		LibraryID   any             `json:"libraryId"`
		UserID      any             `json:"userId"`
		Items       json.RawMessage `json:"items"`
	}
	if err := decodeABSBody(r, &body); err != nil {
		writeABSStatus(w, http.StatusBadRequest)
		return
	}
	if truthy(body.LibraryID) || truthy(body.UserID) {
		writeABSText(w, http.StatusBadRequest, "Invalid playlist data. Cannot update libraryId or userId")
		return
	}
	if truthy(body.Name) && !isString(body.Name) {
		writeABSText(w, http.StatusBadRequest, "Invalid playlist name")
		return
	}
	if truthy(body.Description) && !isString(body.Description) {
		writeABSText(w, http.StatusBadRequest, "Invalid playlist description")
		return
	}
	var rawItems any
	if len(body.Items) > 0 {
		_ = json.Unmarshal(body.Items, &rawItems)
	}
	var refs []playlistRef
	if truthy(rawItems) {
		if _, isList := rawItems.([]any); !isList || json.Unmarshal(body.Items, &refs) != nil ||
			slices.ContainsFunc(refs, func(p playlistRef) bool { return !p.valid() }) {
			writeABSText(w, http.StatusBadRequest, "Invalid playlist items")
			return
		}
	}

	var reorderEntries []PlaylistEntry
	if len(refs) > 0 {
		var okReorder bool
		reorderEntries, okReorder = h.validatePlaylistReorder(w, r, p, refs, access)
		if !okReorder {
			return
		}
	}

	updated := false
	next := p
	name, _ := body.Name.(string)
	if cleaned := stripAllTags(name); cleaned != "" && cleaned != p.Name {
		next.Name = cleaned
		updated = true
	}
	if description, _ := body.Description.(string); description != "" && description != p.Description {
		next.Description = description
		updated = true
	}
	if updated {
		if err := h.deps.PlaylistStore.UpdatePlaylist(r.Context(), next); err != nil {
			slog.ErrorContext(r.Context(), "abs playlist update failed", "component", "audiobooks", "err", err, "id", p.ID)
			writeABSStatus(w, http.StatusInternalServerError)
			return
		}
	}

	if len(reorderEntries) > 0 {
		reordered, err := h.deps.PlaylistStore.ReorderPlaylistItems(r.Context(), p.ID, reorderEntries)
		if err != nil {
			slog.ErrorContext(r.Context(), "abs playlist reorder failed", "component", "audiobooks", "err", err, "id", p.ID)
			writeABSStatus(w, http.StatusInternalServerError)
			return
		}
		updated = updated || reordered
	}
	event := ""
	if updated {
		event = "playlist_updated"
	}
	h.respondPlaylist(w, r, a, access, next, lib, event)
}

// validatePlaylistReorder validates a PATCH items list before any metadata is
// persisted: every item must exist and the list must name as many entries as
// the playlist has.
func (h *Handler) validatePlaylistReorder(w http.ResponseWriter, r *http.Request, p Playlist, refs []playlistRef, access catalog.AccessFilter) ([]PlaylistEntry, bool) {
	entries := make([]PlaylistEntry, len(refs))
	for i, ref := range refs {
		entries[i] = ref.entry()
	}
	ids := uniqueItemIDs(entries)
	known, err := h.deps.MediaStore.GetAudiobooksByIDs(r.Context(), ids, access)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs playlist reorder: lookup failed", "component", "audiobooks", "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return nil, false
	}
	if len(known) != len(ids) {
		writeABSText(w, http.StatusBadRequest, "Invalid playlist items. Items not found")
		return nil, false
	}
	existing, err := h.deps.PlaylistStore.ListPlaylistItems(r.Context(), p.ID)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs playlist reorder: list failed", "component", "audiobooks", "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return nil, false
	}
	if len(existing) != len(entries) {
		writeABSText(w, http.StatusBadRequest, "Invalid playlist items. Length mismatch")
		return nil, false
	}
	return entries, true
}

// handleDeletePlaylist — DELETE /playlists/{id}. Answers 200 "OK" and
// publishes playlist_removed with the playlist as it was.
func (h *Handler) handleDeletePlaylist(w http.ResponseWriter, r *http.Request) {
	_, access, p, lib, ok := h.playlistSetup(w, r)
	if !ok {
		return
	}
	obj, _, err := h.playlistJSON(r.Context(), p, lib, h.absBaseURL(r), access)
	if err != nil {
		slog.WarnContext(r.Context(), "abs playlist delete: render failed", "component", "audiobooks", "err", err, "id", p.ID)
	}
	if err := h.deps.PlaylistStore.DeletePlaylist(r.Context(), p.ID); err != nil {
		slog.ErrorContext(r.Context(), "abs playlist delete failed", "component", "audiobooks", "err", err, "id", p.ID)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	if obj != nil {
		h.emitPlaylist(r.Context(), p, socketPlaylistRemoved, obj)
	}
	writeABSOK(w)
}

// handleAddPlaylistItem — POST /playlists/{id}/item with body
// {libraryItemId, episodeId?}: appends one book of the playlist's library.
func (h *Handler) handleAddPlaylistItem(w http.ResponseWriter, r *http.Request) {
	a, access, p, lib, ok := h.playlistSetup(w, r)
	if !ok {
		return
	}
	var body playlistRef
	if err := decodeABSBody(r, &body); err != nil {
		writeABSStatus(w, http.StatusBadRequest)
		return
	}
	if !truthy(body.LibraryItemID) {
		writeABSText(w, http.StatusBadRequest, "Request body has no libraryItemId")
		return
	}
	entry := body.entry()
	item, err := h.deps.MediaStore.GetAudiobookByID(r.Context(), entry.LibraryItemID, access)
	if entry.LibraryItemID == "" || err != nil || item == nil {
		writeABSText(w, http.StatusBadRequest, "Library item not found")
		return
	}
	inLib, err := h.deps.MediaStore.AudiobooksInLibrary(r.Context(), lib.ID, []string{entry.LibraryItemID}, access)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs playlist add: library lookup failed", "component", "audiobooks", "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	if !inLib[entry.LibraryItemID] {
		writeABSText(w, http.StatusBadRequest, "Library item in different library")
		return
	}
	if truthy(body.EpisodeID) {
		writeABSText(w, http.StatusBadRequest, "Invalid item to add for this library type")
		return
	}
	existing, err := h.deps.PlaylistStore.ListPlaylistItems(r.Context(), p.ID)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs playlist add: list failed", "component", "audiobooks", "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	if slices.ContainsFunc(existing, func(it PlaylistItem) bool { return it.LibraryItemID == entry.LibraryItemID && it.EpisodeID == "" }) {
		writeABSText(w, http.StatusBadRequest, "Item already in playlist")
		return
	}
	if err := h.deps.PlaylistStore.AddPlaylistItems(r.Context(), p.ID, []PlaylistEntry{entry}); err != nil {
		slog.ErrorContext(r.Context(), "abs playlist add-item failed", "component", "audiobooks", "err", err, "id", p.ID)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	h.respondPlaylist(w, r, a, access, p, lib, "playlist_updated")
}

// batchItemsBody is the shared body shape for batch add/remove.
type batchItemsBody struct {
	Items []playlistRef `json:"items"`
}

// decodeBatchItems reads {items: [...]} and answers 400 "Invalid request body
// items" unless it is a non-empty list of valid refs.
func decodeBatchItems(w http.ResponseWriter, r *http.Request) ([]PlaylistEntry, bool) {
	var body batchItemsBody
	if err := decodeABSBody(r, &body); err != nil || len(body.Items) == 0 ||
		slices.ContainsFunc(body.Items, func(p playlistRef) bool { return !p.valid() }) {
		writeABSText(w, http.StatusBadRequest, "Invalid request body items")
		return nil, false
	}
	entries := make([]PlaylistEntry, len(body.Items))
	for i, ref := range body.Items {
		entries[i] = ref.entry()
	}
	return entries, true
}

// handleBatchAddPlaylistItems — POST /playlists/{id}/batch/add with body
// {items: [{libraryItemId}]}. Every item must exist; the ones already in the
// playlist are skipped.
func (h *Handler) handleBatchAddPlaylistItems(w http.ResponseWriter, r *http.Request) {
	a, access, p, lib, ok := h.playlistSetup(w, r)
	if !ok {
		return
	}
	entries, ok := decodeBatchItems(w, r)
	if !ok {
		return
	}
	ids := uniqueItemIDs(entries)
	known, err := h.deps.MediaStore.GetAudiobooksByIDs(r.Context(), ids, access)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs playlist batch add: lookup failed", "component", "audiobooks", "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	// Silo has no podcasts, so an episode entry names no item.
	if len(known) != len(ids) || slices.ContainsFunc(entries, func(e PlaylistEntry) bool { return e.EpisodeID != "" }) {
		writeABSText(w, http.StatusBadRequest, "Invalid request body items")
		return
	}
	inLib, err := h.deps.MediaStore.AudiobooksInLibrary(r.Context(), lib.ID, ids, access)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs playlist batch add: library lookup failed", "component", "audiobooks", "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	if !allFound(ids, inLib) {
		writeABSText(w, http.StatusBadRequest, "Library item in different library")
		return
	}
	existing, err := h.deps.PlaylistStore.ListPlaylistItems(r.Context(), p.ID)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs playlist batch add: list failed", "component", "audiobooks", "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	added := slices.ContainsFunc(entries, func(e PlaylistEntry) bool {
		return !slices.ContainsFunc(existing, func(it PlaylistItem) bool { return it.LibraryItemID == e.LibraryItemID && it.EpisodeID == "" })
	})
	event := ""
	if added {
		if err := h.deps.PlaylistStore.AddPlaylistItems(r.Context(), p.ID, entries); err != nil {
			slog.ErrorContext(r.Context(), "abs playlist batch add failed", "component", "audiobooks", "err", err, "id", p.ID)
			writeABSStatus(w, http.StatusInternalServerError)
			return
		}
		event = "playlist_updated"
	}
	h.respondPlaylist(w, r, a, access, p, lib, event)
}

// handleBatchRemovePlaylistItems — POST /playlists/{id}/batch/remove with
// body {items: [{libraryItemId, episodeId?}]}. Entries not in the playlist
// are skipped; removing the last one deletes the playlist.
func (h *Handler) handleBatchRemovePlaylistItems(w http.ResponseWriter, r *http.Request) {
	a, access, p, lib, ok := h.playlistSetup(w, r)
	if !ok {
		return
	}
	entries, ok := decodeBatchItems(w, r)
	if !ok {
		return
	}
	existing, err := h.deps.PlaylistStore.ListPlaylistItems(r.Context(), p.ID)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs playlist batch remove: list failed", "component", "audiobooks", "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	removed := 0
	for _, e := range entries {
		if !slices.ContainsFunc(existing, func(it PlaylistItem) bool {
			return it.LibraryItemID == e.LibraryItemID && it.EpisodeID == e.EpisodeID
		}) {
			continue
		}
		if err := h.deps.PlaylistStore.RemovePlaylistItem(r.Context(), p.ID, e.LibraryItemID, e.EpisodeID); err != nil {
			slog.ErrorContext(r.Context(), "abs playlist batch remove failed", "component", "audiobooks", "err", err, "id", p.ID)
			writeABSStatus(w, http.StatusInternalServerError)
			return
		}
		removed++
	}
	if removed == 0 {
		h.respondPlaylist(w, r, a, access, p, lib, "")
		return
	}
	h.finishPlaylistRemoval(w, r, a, access, p, lib)
}

// handleRemovePlaylistItem — DELETE /playlists/{id}/item/{libraryItemId}.
func (h *Handler) handleRemovePlaylistItem(w http.ResponseWriter, r *http.Request) {
	h.removePlaylistItemImpl(w, r, "")
}

// handleRemovePlaylistEpisode — DELETE /playlists/{id}/item/{libraryItemId}/{episodeId}.
func (h *Handler) handleRemovePlaylistEpisode(w http.ResponseWriter, r *http.Request) {
	h.removePlaylistItemImpl(w, r, chi.URLParam(r, "episodeId"))
}

// removePlaylistItemImpl removes one entry, answering 404 "Media item not
// found in playlist" when it is not there. Removing the last entry deletes
// the playlist.
func (h *Handler) removePlaylistItemImpl(w http.ResponseWriter, r *http.Request, episodeID string) {
	a, access, p, lib, ok := h.playlistSetup(w, r)
	if !ok {
		return
	}
	itemID := chi.URLParam(r, "libraryItemId")
	existing, err := h.deps.PlaylistStore.ListPlaylistItems(r.Context(), p.ID)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs playlist remove: list failed", "component", "audiobooks", "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	if !slices.ContainsFunc(existing, func(it PlaylistItem) bool { return it.LibraryItemID == itemID && it.EpisodeID == episodeID }) {
		writeABSText(w, http.StatusNotFound, "Media item not found in playlist")
		return
	}
	if err := h.deps.PlaylistStore.RemovePlaylistItem(r.Context(), p.ID, itemID, episodeID); err != nil {
		slog.ErrorContext(r.Context(), "abs playlist remove-item failed", "component", "audiobooks", "err", err, "id", p.ID)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	h.finishPlaylistRemoval(w, r, a, access, p, lib)
}

// finishPlaylistRemoval answers after entries were removed: a playlist left
// empty is deleted and playlist_removed published, otherwise
// playlist_updated. Either way the response is the playlist as it now is.
func (h *Handler) finishPlaylistRemoval(w http.ResponseWriter, r *http.Request, a ctxAuth, access catalog.AccessFilter, p Playlist, lib AudiobookLibrary) {
	obj, rows, err := h.playlistJSON(r.Context(), p, lib, h.absBaseURL(r), access)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs playlist render failed", "component", "audiobooks", "err", err, "id", p.ID)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	if len(rows) > 0 {
		h.emitPlaylist(r.Context(), p, socketPlaylistUpdated, obj)
		writeJSON(w, http.StatusOK, obj)
		return
	}
	if err := h.deps.PlaylistStore.DeletePlaylist(r.Context(), p.ID); err != nil {
		slog.ErrorContext(r.Context(), "abs playlist auto-delete failed", "component", "audiobooks", "err", err, "id", p.ID)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	h.emitPlaylist(r.Context(), p, socketPlaylistRemoved, obj)
	writeJSON(w, http.StatusOK, obj)
}
