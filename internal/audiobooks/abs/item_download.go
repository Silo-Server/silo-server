package abs

import (
	"archive/zip"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/httpstream"
)

// handleItemDownload — GET /api/items/{id}/download
//
// Real ABS LibraryItemController.download: a loose single-file book is sent
// as its file; any other book as a zip of its folder named after its title,
// streamed as it is written. Downloading needs the download permission
// (403 otherwise). Silo zips the files libraryFiles lists (dot files and
// partial downloads left out) and stores them uncompressed, as ABS does
// (zlib level 0): audio does not compress.
func (h *Handler) handleItemDownload(w http.ResponseWriter, r *http.Request) {
	setABSMediaNoStore(w.Header(), absMediaCacheControl, "Authorization")
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	contentID := chi.URLParam(r, "id")
	access, err := h.accessFilterForAuth(r.Context(), a)
	if err != nil {
		writeABSStatus(w, http.StatusForbidden)
		return
	}
	item, err := h.deps.MediaStore.GetAudiobookByID(r.Context(), contentID, access)
	if err != nil || item == nil {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	files, err := h.deps.MediaStore.GetMediaFiles(r.Context(), contentID, access)
	if err != nil || len(files) == 0 {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	if err := h.checkDownload(r.Context(), a.UserID); err != nil {
		if !downloadRefused(err) {
			slog.WarnContext(r.Context(), "abs item download: permission check failed", "component", "audiobooks", "err", err, "user", a.UserID)
		}
		writeABSStatus(w, http.StatusForbidden)
		return
	}
	root := itemRootPath(files)
	if len(files) == 1 && files[0].FilePath == root {
		h.serveFileDownload(w, r, a, files[0].ID, access)
		return
	}
	listing, err := h.bookFolders(r.Context(), access)(root, files)
	if errors.Is(err, errItemFolderTooLarge) {
		writeABSStatus(w, http.StatusRequestEntityTooLarge)
		return
	}
	if err != nil || len(listing) == 0 {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	attachABSTransfer(r.Context(), a.UserID, a.ProfileID, files[0].ID)

	title := strings.TrimSpace(item.Title)
	if title == "" {
		title = fspath.Display(filepath.Base(root))
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{dispositionFilename: title + ".zip"}))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	if err := writeItemZip(httpstream.NewRollingDeadlineWriter(w), root, listing); err != nil {
		// The body has started; an error now can only cut it short.
		slog.WarnContext(r.Context(), "abs item download cut short", "component", "audiobooks", "item", contentID, "err", err)
	}
}

// writeItemZip writes the listed files under root to out as a zip, each
// folder entry before the files in it, as ABS's archiver lists them.
func writeItemZip(out io.Writer, root string, listing []folderEntry) error {
	zw := zip.NewWriter(out)
	if err := addZipTree(zw, map[string]bool{}, "", root, listing); err != nil {
		return err
	}
	return zw.Close()
}

// addZipTree adds the listed files under root to zw below prefix (empty, or
// a folder name ending in "/"), writing each folder entry not yet in dirs
// before the files in it.
func addZipTree(zw *zip.Writer, dirs map[string]bool, prefix, root string, listing []folderEntry) error {
	for _, e := range listing {
		rel := prefix + relToRoot(root, e.Path)
		parts := strings.Split(rel, "/")
		for i := 1; i < len(parts); i++ {
			dir := strings.Join(parts[:i], "/") + "/"
			if dirs[dir] {
				continue
			}
			dirs[dir] = true
			if _, err := zw.CreateHeader(&zip.FileHeader{Name: dir, Method: zip.Store, Modified: e.ModTime}); err != nil {
				return err
			}
		}
		if err := addZipFile(zw, rel, e); err != nil {
			return err
		}
	}
	return nil
}

func addZipFile(zw *zip.Writer, name string, e folderEntry) error {
	f, err := fspath.Open(e.Path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	dst, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store, Modified: e.ModTime})
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, f)
	return err
}

// handleBatchGet — POST /api/items/batch/get
//
// Real ABS LibraryItemController.batchGet: {libraryItemIds: [...]} answers
// {libraryItems: [...]} with each item expanded (as GET /api/items/{id}
// ?expanded=1), and 403 "Invalid payload" for an empty list. IDs that name
// no book are left out, as ABS leaves out IDs it cannot find; so are books
// outside the caller's libraries, which ABS answers with 403 instead.
func (h *Handler) handleBatchGet(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	var body struct {
		LibraryItemIDs []string `json:"libraryItemIds"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body)
	if len(body.LibraryItemIDs) == 0 {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, "Invalid payload")
		return
	}
	access, err := h.accessFilterForAuth(r.Context(), a)
	if err != nil {
		writeABSStatus(w, http.StatusForbidden)
		return
	}
	byID, err := h.deps.MediaStore.GetAudiobooksByIDs(r.Context(), body.LibraryItemIDs, access)
	if err != nil {
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	libs, err := h.deps.MediaStore.ListAudiobookLibraries(r.Context(), access)
	if err != nil {
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	baseURL := h.absBaseURL(r)
	orderedIDs := make([]string, 0, len(byID))
	seen := make(map[string]bool, len(byID))
	for _, id := range body.LibraryItemIDs {
		if byID[id] == nil || seen[id] {
			continue
		}
		seen[id] = true
		orderedIDs = append(orderedIDs, id)
	}
	filesByID, err := h.deps.MediaStore.GetMediaFilesForAudiobooks(r.Context(), orderedIDs, access)
	if err != nil {
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	items := make([]LibraryItem, 0, len(orderedIDs))
	list := h.bookFolders(r.Context(), access)
	for _, id := range orderedIDs {
		files := filesByID[id]
		items = append(items, siloItemToLibraryItemDetail(byID[id], files, pickLibrary(libs, files), baseURL, list))
	}
	writeJSON(w, http.StatusOK, struct {
		LibraryItems []LibraryItem `json:"libraryItems"`
	}{items})
}
