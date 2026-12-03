package abs

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// authorEdit is the author an author route acts on.
type authorEdit struct {
	auth   ctxAuth
	access catalog.AccessFilter
	author Author
}

// loadAuthorForEdit loads the author an author route names and checks perm,
// as Audiobookshelf's AuthorController.middleware does: 404 for an author
// the caller cannot see (no audiobook of theirs in reach), then 403.
func (h *Handler) loadAuthorForEdit(w http.ResponseWriter, r *http.Request, perm editPermission) (*authorEdit, bool) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return nil, false
	}
	access, ok := h.requireAccess(w, r, a)
	if !ok {
		return nil, false
	}
	author, ok := h.loadAuthor(w, r, access, chi.URLParam(r, "id"))
	if !ok || !h.requireEditPermission(w, r, a, perm) {
		return nil, false
	}
	return &authorEdit{auth: a, access: access, author: author}, true
}

// loadAuthor loads one author the caller may see; 404 when there is none.
func (h *Handler) loadAuthor(w http.ResponseWriter, r *http.Request, access catalog.AccessFilter, id string) (Author, bool) {
	author, err := h.deps.MediaStore.GetAuthorByID(r.Context(), id, access)
	if errors.Is(err, ErrNotFound) {
		writeABSStatus(w, http.StatusNotFound)
		return Author{}, false
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "abs author edit: load failed", "component", "audiobooks", "id", id, "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return Author{}, false
	}
	return author, true
}

// authorObject is the author as Author.toOldJSON renders it.
func (h *Handler) authorObject(r *http.Request, e *authorEdit) *absAuthor {
	lib := h.resolveDefaultLibrary(r.Context(), e.access)
	return authorJSON(e.author.ID, e.author.Name, e.author.Description, e.author.PosterPath != "", audiobookLibraryID(lib), e.author.AddedAt, e.author.UpdatedAt)
}

// authorUpdateResponse is AuthorController.update's answer: updated, or
// merged when the new name joined the author to another.
type authorUpdateResponse struct {
	Author  *absAuthor `json:"author"`
	Updated *bool      `json:"updated,omitempty"`
	Merged  bool       `json:"merged,omitempty"`
}

// authorPayload reads the keys AuthorController.update takes: name,
// description and asin, each a string or null. sent is false when the body
// holds none of them.
func authorPayload(body map[string]any) (name, description *string, descriptionSent, sent bool) {
	for _, key := range []string{fieldName, fieldDescription, "asin"} {
		raw, present := body[key]
		v, isString := raw.(string)
		if !present || (!isString && raw != nil) {
			continue
		}
		sent = true
		switch key {
		case fieldName:
			if isString {
				name = &v
			}
		case fieldDescription:
			descriptionSent = true
			if isString {
				description = &v
			}
		}
	}
	return name, description, descriptionSent, sent
}

// atomicAuthorUpdater is optionally implemented by CatalogEditor backends that
// can rename/merge an author and update its description in one transaction.
type atomicAuthorUpdater interface {
	UpdateAuthor(ctx context.Context, authorID string, name, description *string) (string, bool, error)
}

// handleUpdateAuthor — PATCH /api/authors/{id} (AuthorController.update).
// A new name renames the author on every audiobook that credits them; when
// another audiobook author already has that name, the books move to them
// and the answer is that author with merged true, as Audiobookshelf merges.
// Either way the books' credits take the crew lock, so a rescan keeps them.
// Silo stores no ASIN for a person, so asin is accepted and not kept.
func (h *Handler) handleUpdateAuthor(w http.ResponseWriter, r *http.Request) {
	e, ok := h.loadAuthorForEdit(w, r, permUpdate)
	if !ok {
		return
	}
	var body map[string]any
	if !readEditBody(w, r, &body) {
		return
	}
	name, description, descriptionSent, sent := authorPayload(body)
	if !sent {
		writeABSText(w, http.StatusBadRequest, "Invalid request payload. No valid keys found")
		return
	}
	if !h.requireCatalogEditor(w) {
		return
	}
	var newName *string
	if name != nil && strings.TrimSpace(*name) != "" && *name != e.author.Name {
		trimmed := strings.TrimSpace(*name)
		newName = &trimmed
	}
	value := ""
	if description != nil {
		value = *description
	}
	targetID, merged, updated, ok := h.applyAuthorUpdate(w, r, e, newName, value, descriptionSent)
	if !ok {
		return
	}
	if merged {
		h.writeAuthorUpdate(w, r, e, targetID, authorUpdateResponse{Merged: true})
		return
	}
	h.writeAuthorUpdate(w, r, e, targetID, authorUpdateResponse{Updated: &updated})
}

func (h *Handler) applyAuthorUpdate(w http.ResponseWriter, r *http.Request, e *authorEdit, newName *string, description string, descriptionSent bool) (targetID string, merged, updated, ok bool) {
	if atomicEditor, hasAtomic := h.deps.CatalogEditor.(atomicAuthorUpdater); hasAtomic && newName != nil && descriptionSent {
		id, wasMerged, err := atomicEditor.UpdateAuthor(r.Context(), e.author.ID, newName, &description)
		if err != nil {
			editFailed(w, r, "author update", e.author.ID, err)
			return "", false, false, false
		}
		return id, wasMerged, true, true
	}
	targetID = e.author.ID
	if newName != nil {
		id, wasMerged, err := h.deps.CatalogEditor.RenameAuthor(r.Context(), e.author.ID, *newName)
		if err != nil {
			editFailed(w, r, "author name", e.author.ID, err)
			return "", false, false, false
		}
		targetID = id
		merged = wasMerged
		updated = true
	}
	if descriptionSent && (merged || description != e.author.Description) {
		if err := h.deps.CatalogEditor.SetAuthorDescription(r.Context(), targetID, description); err != nil {
			editFailed(w, r, "author description", targetID, err)
			return "", false, false, false
		}
		updated = true
	}
	return targetID, merged, updated, true
}

// writeAuthorUpdate reloads the author id and answers resp with it.
func (h *Handler) writeAuthorUpdate(w http.ResponseWriter, r *http.Request, e *authorEdit, id string, resp authorUpdateResponse) {
	author, ok := h.loadAuthor(w, r, e.access, id)
	if !ok {
		return
	}
	e.author = author
	resp.Author = h.authorObject(r, e)
	writeJSON(w, http.StatusOK, resp)
}

// handleUploadAuthorImage — POST /api/authors/{id}/image
// (AuthorController.uploadImage): the image at url becomes the author's
// photo, kept in Silo's artwork storage.
func (h *Handler) handleUploadAuthorImage(w http.ResponseWriter, r *http.Request) {
	e, ok := h.loadAuthorForEdit(w, r, permUpdate)
	if !ok {
		return
	}
	var body map[string]any
	if !readEditBody(w, r, &body) {
		return
	}
	if !truthy(body["url"]) {
		writeABSText(w, http.StatusBadRequest, "Invalid request payload. 'url' not in request body")
		return
	}
	raw, _ := body["url"].(string)
	if !strings.HasPrefix(raw, "http:") && !strings.HasPrefix(raw, "https:") {
		writeABSText(w, http.StatusBadRequest, `Invalid request payload. Invalid url "`+jsDisplayString(body["url"])+`"`)
		return
	}
	if !h.requireCatalogEditor(w) {
		return
	}
	image, err := h.deps.CatalogEditor.FetchImage(r.Context(), raw)
	if err != nil {
		writeABSText(w, http.StatusBadRequest, err.Error())
		return
	}
	switch err := h.deps.CatalogEditor.SetAuthorImage(r.Context(), e.author.ID, image, raw); {
	case errors.Is(err, ErrImageUnusable):
		writeABSText(w, http.StatusBadRequest, "Invalid image")
		return
	case err != nil:
		slog.ErrorContext(r.Context(), "abs author image failed", "component", "audiobooks", "id", e.author.ID, "err", err)
		writeABSText(w, http.StatusInternalServerError, "Unknown error occurred")
		return
	}
	h.writeAuthorUpdate(w, r, e, e.author.ID, authorUpdateResponse{})
}

// jsDisplayString renders a JSON value as JavaScript's string conversion would, for
// a message that quotes it.
func jsDisplayString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	case nil:
		return "null"
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	default:
		return "[object Object]"
	}
}

// handleMatchAuthor — POST /api/authors/{id}/match (AuthorController.match).
// Silo looks up no audiobook author records, so every lookup answers as one
// that found nothing: 404 "Author not found".
func (h *Handler) handleMatchAuthor(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.loadAuthorForEdit(w, r, permUpdate); !ok {
		return
	}
	writeABSText(w, http.StatusNotFound, "Author not found")
}

// handleDeleteAuthorRefused answers DELETE /api/authors/{id} and DELETE
// /api/authors/{id}/image, which need Audiobookshelf's delete permission:
// 404 for an author the caller cannot see, else 403.
func (h *Handler) handleDeleteAuthorRefused(w http.ResponseWriter, r *http.Request) {
	h.loadAuthorForEdit(w, r, permDelete)
}

// handleUpdateSeries — PATCH /api/series/{id} (SeriesController.update). A
// series ID is its lowercased name, so a rename gives the series the ID of
// its new name, and a name another series has joins the two. The books take
// the series lock, so a rescan keeps the name. Silo stores no series
// description; it is accepted and not kept.
func (h *Handler) handleUpdateSeries(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	access, ok := h.requireAccess(w, r, a)
	if !ok {
		return
	}
	id := seriesURLID(r, "id")
	series, err := h.deps.MediaStore.GetSeriesByName(r.Context(), id, access)
	if errors.Is(err, ErrNotFound) {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	if err != nil {
		editFailed(w, r, "series", id, err)
		return
	}
	if !h.requireABSWrite(w, r, a) {
		return
	}
	var body map[string]any
	if !readEditBody(w, r, &body) {
		return
	}
	name, hasName := body[fieldName].(string)
	_, hasDescription := body[fieldDescription].(string)
	if !hasName && !hasDescription {
		writeABSText(w, http.StatusBadRequest, "No valid fields to update")
		return
	}
	if name = strings.TrimSpace(name); hasName && name != "" && name != series.Name {
		if !h.requireCatalogEditor(w) {
			return
		}
		if err := h.deps.CatalogEditor.RenameSeries(r.Context(), series.ID, name); err != nil {
			editFailed(w, r, "series name", series.ID, err)
			return
		}
		if series, err = h.deps.MediaStore.GetSeriesByName(r.Context(), SeriesID(name), access); err != nil {
			editFailed(w, r, "series reload", SeriesID(name), err)
			return
		}
	}
	lib := h.resolveDefaultLibrary(r.Context(), access)
	writeJSON(w, http.StatusOK, seriesJSON(series.ID, series.Name, audiobookLibraryID(lib), series.AddedAt, series.UpdatedAt))
}
