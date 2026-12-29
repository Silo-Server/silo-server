package abs

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"
)

// Tags and genres (MiscController getAllTags, renameTag, deleteTag,
// getAllGenres, renameGenre, deleteGenre; admin only). Silo audiobooks have
// no tags, so the tag routes list none and change no book, which is what
// they report. Genres are the books' Silo genres, edited through Silo's item
// metadata editor with the admin genre lock set, so a scan or a provider
// match does not undo the edit. They cover audiobooks only: the
// Audiobookshelf listener never changes a movie or series.

// keyNumItemsUpdated counts the books a tag or genre edit changed.
const keyNumItemsUpdated = "numItemsUpdated"

// handleListTags — GET /api/tags.
func (h *Handler) handleListTags(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireABSAdmin(w, r, http.StatusForbidden); !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tags": []string{}})
}

// handleRenameTag — POST /api/tags/rename {tag, newTag}: no book has a tag.
func (h *Handler) handleRenameTag(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireABSAdmin(w, r, http.StatusForbidden); !ok {
		return
	}
	body, _, ok := readABSBody(w, r)
	if !ok {
		return
	}
	if !jsTruthy(body["tag"]) || !jsTruthy(body["newTag"]) {
		writeABSStatus(w, http.StatusBadRequest)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tagMerged": false, keyNumItemsUpdated: 0})
}

// handleDeleteTag — DELETE /api/tags/{tag}: no book has a tag.
func (h *Handler) handleDeleteTag(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireABSAdmin(w, r, http.StatusForbidden); !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{keyNumItemsUpdated: 0})
}

// handleListGenres — GET /api/genres: every audiobook genre, each once.
func (h *Handler) handleListGenres(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireABSAdmin(w, r, http.StatusForbidden); !ok || adminUnavailable(w, h.admin.Catalog != nil) {
		return
	}
	genres, err := h.admin.Catalog.ListBookGenres(r.Context())
	if err != nil {
		writeAdminError(w, r, "list genres", err)
		return
	}
	if genres == nil {
		genres = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"genres": genres})
}

// handleRenameGenre — POST /api/genres/rename {genre, newGenre}: each
// audiobook with genre gets newGenre in its place (once); genreMerged reports
// that newGenre already existed on a book.
func (h *Handler) handleRenameGenre(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireABSAdmin(w, r, http.StatusForbidden); !ok {
		return
	}
	body, _, ok := readABSBody(w, r)
	if !ok {
		return
	}
	if !jsTruthy(body["genre"]) || !jsTruthy(body["newGenre"]) {
		writeABSStatus(w, http.StatusBadRequest)
		return
	}
	if adminUnavailable(w, h.admin.Catalog != nil && h.admin.Metadata != nil) {
		return
	}
	genre, newGenre := jsText(body["genre"]), jsText(body["newGenre"])
	books, err := h.admin.Catalog.BooksWithGenres(r.Context(), []string{genre, newGenre})
	if err != nil {
		writeAdminError(w, r, "list genre books", err)
		return
	}
	merged, updated := false, 0
	for _, b := range books {
		if slices.Contains(b.Genres, newGenre) {
			merged = true
		}
		if !slices.Contains(b.Genres, genre) {
			continue
		}
		genres := slices.DeleteFunc(slices.Clone(b.Genres), func(g string) bool { return g == genre })
		if !slices.Contains(genres, newGenre) {
			genres = append(genres, newGenre)
		}
		if err := h.admin.Metadata.SetGenres(r.Context(), b.ContentID, genres, withLock(b.Locked, lockGenres)); err != nil {
			writeAdminError(w, r, "rename genre", err)
			return
		}
		updated++
	}
	writeJSON(w, http.StatusOK, map[string]any{"genreMerged": merged, keyNumItemsUpdated: updated})
}

// handleDeleteGenre — DELETE /api/genres/{genre} (base64 name): the genre is
// removed from every audiobook that has it.
func (h *Handler) handleDeleteGenre(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireABSAdmin(w, r, http.StatusForbidden); !ok || adminUnavailable(w, h.admin.Catalog != nil && h.admin.Metadata != nil) {
		return
	}
	genre := decodeFilterValue(chi.URLParam(r, "genre"))
	books, err := h.admin.Catalog.BooksWithGenres(r.Context(), []string{genre})
	if err != nil {
		writeAdminError(w, r, "list genre books", err)
		return
	}
	updated := 0
	for _, b := range books {
		genres := slices.DeleteFunc(slices.Clone(b.Genres), func(g string) bool { return g == genre })
		if err := h.admin.Metadata.SetGenres(r.Context(), b.ContentID, genres, withLock(b.Locked, lockGenres)); err != nil {
			writeAdminError(w, r, "delete genre", err)
			return
		}
		updated++
	}
	writeJSON(w, http.StatusOK, map[string]int{keyNumItemsUpdated: updated})
}

// jsText is a JSON value as JavaScript would print it in a string: a
// string's own text, any other value's JSON.
func jsText(raw json.RawMessage) string {
	if s, ok := jsString(raw); ok {
		return s
	}
	return strings.TrimSpace(string(raw))
}
