package abs

import (
	"cmp"
	"errors"
	"io"
	"mime"
	"net/http"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

// invalidImageType is Audiobookshelf's refusal of an image of a type other
// than its cover types (absImageTypes, globals.SupportedImageTypes).
func invalidImageType(ext string) string {
	return "Invalid image type " + ext + " (Supported: " + strings.Join(absImageTypes, ",") + ")"
}

// sniffImageType names the type of an image's bytes as Audiobookshelf's
// image-type check does; "" when they are not an image it knows.
func sniffImageType(data []byte) string {
	switch http.DetectContentType(data) {
	case "image/jpeg":
		return "jpg"
	case "image/png":
		return "png"
	case "image/webp":
		return "webp"
	case "image/gif":
		return "gif"
	case "image/bmp":
		return "bmp"
	}
	return ""
}

// checkCoverImage answers Audiobookshelf's text for bytes it would not take
// as a cover; "" when it would.
func checkCoverImage(data []byte) string {
	switch ext := sniffImageType(data); {
	case ext == "":
		return "Invalid image"
	case !slices.Contains(absImageTypes, ext):
		return invalidImageType(ext)
	}
	return ""
}

// storeCover saves image as the book's cover and answers what
// CoverManager would: 400 with its text for an image it refuses, 500 for a
// failed save.
func (h *Handler) storeCover(w http.ResponseWriter, r *http.Request, t *editTarget, image []byte, source string) bool {
	if msg := checkCoverImage(image); msg != "" {
		writeABSText(w, http.StatusBadRequest, msg)
		return false
	}
	err := h.deps.CatalogEditor.SetCover(r.Context(), t.item.ContentID, image, source)
	if errors.Is(err, ErrImageUnusable) {
		writeABSText(w, http.StatusBadRequest, "Invalid image")
		return false
	}
	if err != nil {
		editFailed(w, r, "cover", t.item.ContentID, err)
		return false
	}
	return true
}

// setCoverFromURL downloads the image at raw and stores it as the book's
// cover (CoverManager.downloadCoverFromUrlNew).
func (h *Handler) setCoverFromURL(w http.ResponseWriter, r *http.Request, t *editTarget, raw string) bool {
	image, err := h.deps.CatalogEditor.FetchImage(r.Context(), raw)
	if err != nil {
		writeABSText(w, http.StatusBadRequest, "Failed to download image from url")
		return false
	}
	return h.storeCover(w, r, t, image, raw)
}

// coverResponse is the answer of the cover routes: the cover the book shows
// now, as its media.coverPath names it.
type coverResponse struct {
	Success bool    `json:"success"`
	Cover   *string `json:"cover"`
}

// writeCover reloads the book and answers with its cover.
func (h *Handler) writeCover(w http.ResponseWriter, r *http.Request, t *editTarget) {
	if !h.reloadBook(w, r, t) {
		return
	}
	writeJSON(w, http.StatusOK, coverResponse{Success: true, Cover: t.detail(h.absBaseURL(r)).Media.CoverPath})
}

// handleUploadCover — POST /api/items/{id}/cover
// (LibraryItemController.uploadCover): a url, or an uploaded cover file. The
// cover goes to Silo's artwork storage, never into the book's folder.
func (h *Handler) handleUploadCover(w http.ResponseWriter, r *http.Request) {
	t, ok := h.loadBookForEdit(w, r, permUpdate)
	if !ok || !h.requireCatalogEditor(w) {
		return
	}
	coverURL, upload, uploadName, ok := readCoverRequest(w, r)
	if !ok {
		return
	}
	switch {
	case coverURL != "":
		if !h.setCoverFromURL(w, r, t, coverURL) {
			return
		}
	case upload != nil:
		ext := strings.ToLower(path.Ext(uploadName))
		if ext == "" || !slices.Contains(absImageTypes, ext[1:]) {
			writeABSText(w, http.StatusBadRequest, invalidImageType(ext))
			return
		}
		if !h.storeCover(w, r, t, upload, "") {
			return
		}
	default:
		writeABSText(w, http.StatusBadRequest, "Invalid request no file or url")
		return
	}
	h.writeCover(w, r, t)
}

// readCoverRequest reads POST /api/items/{id}/cover: a url field, as JSON
// or a form field, else an uploaded cover file and its name. A url that is
// not a string is kept as "-", which no fetch reaches.
func readCoverRequest(w http.ResponseWriter, r *http.Request) (coverURL string, upload []byte, uploadName string, ok bool) {
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "multipart/form-data" {
		var body map[string]any
		if !readEditBody(w, r, &body) {
			return "", nil, "", false
		}
		if truthy(body["url"]) {
			coverURL, _ = body["url"].(string)
			coverURL = cmp.Or(coverURL, "-")
		}
		return coverURL, nil, "", true
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxEditImageBytes+1<<20)
	if err := r.ParseMultipartForm(maxEditImageBytes); err != nil {
		writeABSStatus(w, http.StatusBadRequest)
		return "", nil, "", false
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()
	f, hdr, err := r.FormFile("cover")
	if err != nil {
		return r.FormValue("url"), nil, "", true
	}
	defer func() { _ = f.Close() }()
	upload, err = io.ReadAll(io.LimitReader(f, maxEditImageBytes+1))
	if err != nil || len(upload) > maxEditImageBytes {
		writeABSText(w, http.StatusBadRequest, "Invalid image")
		return "", nil, "", false
	}
	return r.FormValue("url"), upload, hdr.Filename, true
}

// handleSetLocalCover — PATCH /api/items/{id}/cover
// (LibraryItemController.updateCover, CoverManager.validateCoverPath): the
// cover becomes an image file of the book's folder, named by its path. The
// file is read, never moved or copied within the media folders.
func (h *Handler) handleSetLocalCover(w http.ResponseWriter, r *http.Request) {
	t, ok := h.loadBookForEdit(w, r, permUpdate)
	if !ok {
		return
	}
	var body map[string]any
	if !readEditBody(w, r, &body) {
		return
	}
	cover, _ := body["cover"].(string)
	if cover == "" {
		writeABSText(w, http.StatusBadRequest, "Invalid request no cover path")
		return
	}
	if strings.HasPrefix(cover, "http:") || strings.HasPrefix(cover, "https:") {
		writeABSText(w, http.StatusInternalServerError, "Invalid cover path")
		return
	}
	cover = filepath.ToSlash(cover)
	li := t.detail(h.absBaseURL(r))
	if !slices.ContainsFunc(li.LibraryFiles, func(f LibraryFile) bool { return f.Metadata.Path == cover }) {
		writeABSText(w, http.StatusInternalServerError, "Invalid cover path")
		return
	}
	if li.Media.CoverPath != nil && *li.Media.CoverPath == cover {
		writeJSON(w, http.StatusOK, coverResponse{Success: true, Cover: &cover})
		return
	}
	localPath := filepath.FromSlash(cover)
	info, err := fspath.Stat(localPath)
	if err != nil {
		writeABSText(w, http.StatusInternalServerError, "Cover path does not exist")
		return
	}
	if !info.Mode().IsRegular() {
		writeABSText(w, http.StatusInternalServerError, "Cover path is not a file")
		return
	}
	if info.Size() > maxEditImageBytes {
		writeABSText(w, http.StatusInternalServerError, "Invalid image")
		return
	}
	image, err := fspath.ReadFile(localPath)
	if err != nil {
		writeABSText(w, http.StatusInternalServerError, "Cover path does not exist")
		return
	}
	if msg := checkCoverImage(image); msg != "" {
		writeABSText(w, http.StatusInternalServerError, msg)
		return
	}
	if !h.requireCatalogEditor(w) || !h.storeCover(w, r, t, image, localCoverSourcePrefix+cover) {
		return
	}
	h.writeCover(w, r, t)
}
