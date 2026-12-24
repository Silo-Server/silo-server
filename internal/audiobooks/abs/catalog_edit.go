package abs

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// CatalogEditor writes the Audiobookshelf catalog edits into Silo's catalog.
// Each write takes the admin field lock of what it changes, so the next scan
// and metadata refresh keep the edit
// (docs/architecture/audiobook-metadata.md, "Edits through the
// Audiobookshelf API").
type CatalogEditor interface {
	// UpdateBook writes the fields edit sets on one audiobook, with their
	// locks, in one transaction.
	UpdateBook(ctx context.Context, contentID string, edit BookEdit) error
	// SetChapters stores the book's chapter list on its whole timeline,
	// replacing the chapters its files carry.
	SetChapters(ctx context.Context, contentID string, chapters []ChapterABS) error
	// SetCover stores image as the book's cover, with the poster lock.
	// source records where it came from: an http(s) URL, a file:// path in
	// the book's folder, or empty for an uploaded image.
	SetCover(ctx context.Context, contentID string, image []byte, source string) error
	// FetchImage downloads the image at rawURL, at most maxEditImageBytes.
	FetchImage(ctx context.Context, rawURL string) ([]byte, error)
	// MatchBook runs the book's provider step now, as an admin's Refresh
	// Metadata does after its scan: a matched book fetches its record again,
	// an unmatched one is matched under the matching rules.
	MatchBook(ctx context.Context, contentID string) error
	// ScanBook scans the book's root in its library and reports what the
	// scan changed.
	ScanBook(ctx context.Context, libraryID int, root string) (ScanOutcome, error)
	// ProbeFile is ffprobe's JSON output for one file.
	ProbeFile(ctx context.Context, path string) ([]byte, error)
	// RenameAuthor gives an author a new name on every audiobook that credits
	// them. When another audiobook author already has the name, the books
	// move to that author instead: merged is true and id is theirs.
	RenameAuthor(ctx context.Context, authorID, name string) (id string, merged bool, err error)
	// SetAuthorDescription stores an author's description.
	SetAuthorDescription(ctx context.Context, authorID, description string) error
	// SetAuthorImage stores image as the author's photo; source is its URL.
	SetAuthorImage(ctx context.Context, authorID string, image []byte, source string) error
	// RenameSeries renames a series on every book in it.
	RenameSeries(ctx context.Context, seriesID, name string) error
}

// BookEdit is an Audiobookshelf media edit as Silo stores it. A nil field is
// left as it is; an empty string or slice clears the field.
type BookEdit struct {
	Title         *string
	Subtitle      *string
	Description   *string
	Publisher     *string
	Language      *string
	PublishedYear *int
	PublishedDate *string
	Genres        *[]string
	Authors       *[]string
	Narrators     *[]string
	// Series holds the book's one series, or none; Silo stores one series
	// per book.
	Series *[]SeriesEdit
}

// SeriesEdit is a book's series and its position, nil when it has none.
type SeriesEdit struct {
	Name     string
	Sequence *float64
}

// changed reports whether the edit writes anything.
func (e BookEdit) changed() bool {
	return e != (BookEdit{})
}

// ScanOutcome is the key of Audiobookshelf's ScanResult a scan of one book
// reports.
type ScanOutcome string

// Audiobookshelf's ScanResult keys.
const (
	ScanNothing  ScanOutcome = "NOTHING"
	ScanAdded    ScanOutcome = "ADDED"
	ScanUpdated  ScanOutcome = "UPDATED"
	ScanRemoved  ScanOutcome = "REMOVED"
	ScanUpToDate ScanOutcome = "UPTODATE"
)

// ErrImageUnusable reports an image the cover cache cannot read.
var ErrImageUnusable = errors.New("abs: image is not usable")

// Keys of the edit payloads that several routes read.
const (
	fieldName        = "name"
	fieldDescription = "description"
)

// maxEditBodyBytes caps a JSON edit body, as Audiobookshelf's JSON parser
// limit does.
const maxEditBodyBytes = 10 << 20

// maxEditImageBytes caps a cover or author image, uploaded or fetched.
const maxEditImageBytes = 10 << 20

// localCoverSourcePrefix marks a cover an admin picked from the book's
// folder: its source is the file's path behind it.
const localCoverSourcePrefix = "file://"

// readEditBody decodes a JSON request body into v as Express's JSON parser
// leaves it for Audiobookshelf: an empty body is {}. A body that is not JSON
// answers 400.
func readEditBody(w http.ResponseWriter, r *http.Request, v any) bool {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxEditBodyBytes))
	if err != nil {
		writeABSStatus(w, http.StatusRequestEntityTooLarge)
		return false
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		raw = []byte("{}")
	}
	if err := json.Unmarshal(raw, v); err != nil {
		writeABSStatus(w, http.StatusBadRequest)
		return false
	}
	return true
}

// editPermission is the Audiobookshelf permission a catalog-editing route
// needs.
type editPermission int

const (
	// permRead needs none beyond seeing the item.
	permRead editPermission = iota
	// permUpdate is Audiobookshelf's update permission, the acting admin's.
	permUpdate
	// permDelete is Audiobookshelf's delete permission on a book or author,
	// which Silo refuses everyone, administrators included: it never deletes
	// media files or removes books from a library.
	permDelete
)

// editTarget is the book a catalog-editing item route acts on.
type editTarget struct {
	auth   ctxAuth
	access catalog.AccessFilter
	item   *models.MediaItem
	files  []*models.MediaFile
	lib    AudiobookLibrary
	list   folderLister
}

// detail is the book as GET /api/items/{id}?expanded=1 renders it.
func (t *editTarget) detail(baseURL string) LibraryItem {
	return siloItemToLibraryItemDetail(t.item, t.files, t.lib, baseURL, t.list)
}

// loadBookForEdit loads the book an item route names and checks perm, in the
// order Audiobookshelf's LibraryItemController.middleware does: 404 for a book
// the caller cannot see, then 403 for a missing permission.
func (h *Handler) loadBookForEdit(w http.ResponseWriter, r *http.Request, perm editPermission) (*editTarget, bool) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return nil, false
	}
	access, ok := h.requireAccess(w, r, a)
	if !ok {
		return nil, false
	}
	t, ok := h.loadBook(w, r, a, access, cmp.Or(chi.URLParam(r, "id"), chi.URLParam(r, "libraryItemId")))
	if !ok {
		return nil, false
	}
	return t, h.requireEditPermission(w, r, a, perm)
}

// loadBook loads one book the caller may see, with its files; 404 when there
// is none.
func (h *Handler) loadBook(w http.ResponseWriter, r *http.Request, a ctxAuth, access catalog.AccessFilter, contentID string) (*editTarget, bool) {
	item, err := h.deps.MediaStore.GetAudiobookByID(r.Context(), contentID, access)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs edit: load item failed", "component", "audiobooks", "item", contentID, "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return nil, false
	}
	if item == nil {
		writeABSStatus(w, http.StatusNotFound)
		return nil, false
	}
	files, err := h.deps.MediaStore.GetMediaFiles(r.Context(), contentID, access)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs edit: load files failed", "component", "audiobooks", "item", contentID, "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return nil, false
	}
	return &editTarget{auth: a, access: access, item: item, files: files, lib: h.libraryForFiles(r.Context(), access, files),
		list: h.bookFolders(r.Context(), access)}, true
}

// reloadBook loads the book again after an edit, for the response.
func (h *Handler) reloadBook(w http.ResponseWriter, r *http.Request, t *editTarget) bool {
	fresh, ok := h.loadBook(w, r, t.auth, t.access, t.item.ContentID)
	if !ok {
		return false
	}
	*t = *fresh
	return true
}

// requireEditPermission answers 403 unless the caller holds perm, and 500
// when that cannot be told.
func (h *Handler) requireEditPermission(w http.ResponseWriter, r *http.Request, a ctxAuth, perm editPermission) bool {
	switch perm {
	case permUpdate:
		return h.requireABSWrite(w, r, a)
	case permDelete:
		writeABSStatus(w, http.StatusForbidden)
		return false
	default:
		return true
	}
}

// requireCatalogEditor answers 500 when catalog edits are not wired, as a
// server that cannot save them.
func (h *Handler) requireCatalogEditor(w http.ResponseWriter) bool {
	if h.deps.CatalogEditor == nil {
		writeABSStatus(w, http.StatusInternalServerError)
		return false
	}
	return true
}

// editFailed answers a failed catalog write with 500, as Audiobookshelf
// answers a failed save.
func editFailed(w http.ResponseWriter, r *http.Request, what, id string, err error) {
	slog.ErrorContext(r.Context(), "abs edit failed", "component", "audiobooks", "edit", what, "id", id, "err", err)
	writeABSStatus(w, http.StatusInternalServerError)
}

// mountCatalogEditRoutes registers Audiobookshelf's catalog-editing routes
// (LibraryItemController, AuthorController, SeriesController) under prefix,
// behind bearer auth, with their writes audited. The routes that delete or
// upload media files, or delete a book, cover or author, answer 403 to
// everyone, administrators included.
func (h *Handler) mountCatalogEditRoutes(r chi.Router, prefix string) {
	r = r.With(h.auditAdminWrites)
	r.Patch(prefix+"/items/{id}/media", h.handleUpdateMedia)
	r.Post(prefix+"/items/batch/update", h.handleBatchUpdate)
	r.Post(prefix+"/items/batch/quickmatch", h.handleBatchQuickMatch)
	r.Post(prefix+"/items/batch/scan", h.handleBatchScan)
	r.Post(prefix+"/items/batch/delete", h.handleBatchDeleteRefused)
	r.Delete(prefix+"/items/{id}", h.handleDeleteItemRefused)
	r.Get(prefix+"/items/{id}/metadata-object", h.handleMetadataObject)
	r.Post(prefix+"/items/{id}/chapters", h.handleUpdateChapters)
	r.Patch(prefix+"/items/{id}/tracks", h.handleUpdateTracks)
	r.Get(prefix+"/items/{id}/ffprobe/{fileid}", h.handleFFprobe)
	r.Post(prefix+"/items/{id}/scan", h.handleScanItem)
	r.Post(prefix+"/items/{id}/match", h.handleMatchItem)
	r.Post(prefix+"/items/{id}/cover", h.handleUploadCover)
	r.Patch(prefix+"/items/{id}/cover", h.handleSetLocalCover)
	r.Delete(prefix+"/items/{id}/cover", h.handleDeleteItemRefused)
	r.Delete(prefix+"/items/{libraryItemId}/file/{ino}", h.handleDeleteItemRefused)
	r.Post(prefix+"/upload", h.handleUploadRefused)
	r.Patch(prefix+"/authors/{id}", h.handleUpdateAuthor)
	r.Delete(prefix+"/authors/{id}", h.handleDeleteAuthorRefused)
	r.Post(prefix+"/authors/{id}/match", h.handleMatchAuthor)
	r.Post(prefix+"/authors/{id}/image", h.handleUploadAuthorImage)
	r.Delete(prefix+"/authors/{id}/image", h.handleDeleteAuthorRefused)
	r.Patch(prefix+"/series/{id}", h.handleUpdateSeries)
}
