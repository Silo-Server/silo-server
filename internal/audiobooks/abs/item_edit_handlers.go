package abs

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// ErrNoMatch reports that a book's provider step found no record for it.
var ErrNoMatch = errors.New("abs: no provider match")

// backgroundEditTimeout bounds the batch quick match and batch scan that run
// after their response, as Audiobookshelf runs them.
const backgroundEditTimeout = 2 * time.Hour

// mediaUpdateResponse is LibraryItemController.updateMedia's answer.
// updated is true when the edit changed the book, the cover URL when only
// the cover was set, and absent (undefined there) when nothing changed.
type mediaUpdateResponse struct {
	Updated     any            `json:"updated,omitempty"`
	LibraryItem oldLibraryItem `json:"libraryItem"`
}

// handleUpdateMedia — PATCH /api/items/{id}/media
// (LibraryItemController.updateMedia). A url sets the cover first, then the
// metadata edit is saved with its field locks.
func (h *Handler) handleUpdateMedia(w http.ResponseWriter, r *http.Request) {
	t, ok := h.loadBookForEdit(w, r, permUpdate)
	if !ok {
		return
	}
	var payload map[string]any
	if !readEditBody(w, r, &payload) || !h.requireCatalogEditor(w) {
		return
	}
	var updated any
	if coverURL := payload["url"]; truthy(coverURL) {
		raw, _ := coverURL.(string)
		if !h.setCoverFromURL(w, r, t, raw) {
			return
		}
		updated = coverURL
	}
	edit := bookEditFromPayload(t.item, payload)
	if edit.changed() {
		if err := h.deps.CatalogEditor.UpdateBook(r.Context(), t.item.ContentID, edit); err != nil {
			editFailed(w, r, "media", t.item.ContentID, err)
			return
		}
		updated = true
	}
	if !h.reloadBook(w, r, t) {
		return
	}
	writeJSON(w, http.StatusOK, mediaUpdateResponse{Updated: updated, LibraryItem: oldLibraryItemJSON(t.detail(h.absBaseURL(r)))})
}

// handleBatchUpdate — POST /api/items/batch/update
// (LibraryItemController.batchUpdate): one media edit per book, without the
// cover URL.
func (h *Handler) handleBatchUpdate(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	if !h.requireABSWrite(w, r, a) {
		return
	}
	var body any
	if !readEditBody(w, r, &body) {
		return
	}
	payloads, _ := body.([]any)
	ids := make([]string, 0, len(payloads))
	media := make(map[string]map[string]any, len(payloads))
	for _, p := range payloads {
		obj, _ := p.(map[string]any)
		if id, _ := obj["id"].(string); id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
			media[id], _ = obj["mediaPayload"].(map[string]any)
		}
	}
	if len(payloads) == 0 || len(ids) != len(payloads) {
		writeABSStatus(w, http.StatusBadRequest)
		return
	}
	access, ok := h.requireAccess(w, r, a)
	if !ok || !h.requireCatalogEditor(w) {
		return
	}
	items, err := h.deps.MediaStore.GetAudiobooksByIDs(r.Context(), ids, access)
	if err != nil {
		editFailed(w, r, "batch update", strings.Join(ids, ","), err)
		return
	}
	if len(items) != len(ids) {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	updates := 0
	for _, id := range ids {
		edit := bookEditFromPayload(items[id], media[id])
		if !edit.changed() {
			continue
		}
		if err := h.deps.CatalogEditor.UpdateBook(r.Context(), id, edit); err != nil {
			editFailed(w, r, "batch update", id, err)
			return
		}
		updates++
	}
	writeJSON(w, http.StatusOK, batchUpdateResponse{Success: true, Updates: updates})
}

// batchUpdateResponse is LibraryItemController.batchUpdate's answer.
type batchUpdateResponse struct {
	Success bool `json:"success"`
	Updates int  `json:"updates"`
}

// chaptersResponse is LibraryItemController.updateMediaChapters' answer.
type chaptersResponse struct {
	Success bool `json:"success"`
	Updated bool `json:"updated"`
}

// ffMetadata is Audiobookshelf's ffmpegHelpers.getFFMetadataObject: the tags
// it would embed in the book's files, each left out when empty.
type ffMetadata struct {
	Title       string `json:"title,omitempty"`
	Artist      string `json:"artist,omitempty"`
	AlbumArtist string `json:"album_artist,omitempty"`
	Album       string `json:"album,omitempty"`
	TIT3        string `json:"TIT3,omitempty"`
	Genre       string `json:"genre,omitempty"`
	Date        string `json:"date,omitempty"`
	Comment     string `json:"comment,omitempty"`
	Description string `json:"description,omitempty"`
	Composer    string `json:"composer,omitempty"`
	Copyright   string `json:"copyright,omitempty"`
	Publisher   string `json:"publisher,omitempty"`
	TrackTotal  string `json:"TRACKTOTAL,omitempty"`
	Grouping    string `json:"grouping,omitempty"`
}

// handleMetadataObject — GET /api/items/{id}/metadata-object
// (LibraryItemController.getMetadataObject), admin only. Silo writes nothing
// into media files; this only reports what Audiobookshelf would embed.
func (h *Handler) handleMetadataObject(w http.ResponseWriter, r *http.Request) {
	t, ok := h.loadBookForEdit(w, r, permRead)
	if !ok || !h.requireABSWrite(w, r, t.auth) {
		return
	}
	li := t.detail(h.absBaseURL(r))
	if li.IsMissing || len(li.Media.AudioFiles) == 0 {
		writeABSStatus(w, http.StatusBadRequest)
		return
	}
	m := li.Media.Metadata
	text := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	album := m.Title
	if sub := text(m.Subtitle); sub != "" {
		album += ": " + sub
	}
	groups := make([]string, 0, len(m.Series))
	for _, s := range m.Series {
		g := s.Name
		if s.Sequence != "" {
			g += " #" + s.Sequence
		}
		groups = append(groups, g)
	}
	authors := make([]string, 0, len(m.Authors))
	for _, au := range m.Authors {
		authors = append(authors, au.Name)
	}
	writeJSON(w, http.StatusOK, ffMetadata{
		Title:       m.Title,
		Artist:      strings.Join(authors, ", "),
		AlbumArtist: strings.Join(authors, ", "),
		Album:       album,
		TIT3:        text(m.Subtitle),
		Genre:       strings.Join(m.Genres, "; "),
		Date:        text(m.PublishedYear),
		Comment:     text(m.Description),
		Description: text(m.Description),
		Composer:    strings.Join(m.Narrators, ", "),
		Copyright:   text(m.Publisher),
		Publisher:   text(m.Publisher),
		TrackTotal:  strconv.Itoa(len(li.Media.AudioFiles)),
		Grouping:    strings.Join(groups, "; "),
	})
}

// handleUpdateChapters — POST /api/items/{id}/chapters
// (LibraryItemController.updateMediaChapters). The chapter list is stored in
// the catalog, never in the files, and replaces the files' chapters wherever
// the book's chapters are shown.
func (h *Handler) handleUpdateChapters(w http.ResponseWriter, r *http.Request) {
	t, ok := h.loadBookForEdit(w, r, permUpdate)
	if !ok {
		return
	}
	li := t.detail(h.absBaseURL(r))
	if li.IsMissing || len(li.Media.Tracks) == 0 {
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	var body struct {
		Chapters []map[string]any `json:"chapters"`
	}
	raw := map[string]json.RawMessage{}
	if !readEditBody(w, r, &raw) {
		return
	}
	if err := json.Unmarshal(raw["chapters"], &body.Chapters); err != nil || raw["chapters"] == nil || body.Chapters == nil {
		writeABSStatus(w, http.StatusBadRequest)
		return
	}
	chapters, ok := parseEditChapters(body.Chapters)
	if !ok {
		writeABSStatus(w, http.StatusBadRequest)
		return
	}
	updated := len(chapters) != len(li.Media.Chapters)
	for i := 0; !updated && i < len(chapters); i++ {
		cur, c := li.Media.Chapters[i], chapters[i]
		updated = cur.Title != c.Title || cur.Start != c.Start || cur.End != c.End
	}
	if updated {
		if !h.requireCatalogEditor(w) {
			return
		}
		if err := h.deps.CatalogEditor.SetChapters(r.Context(), t.item.ContentID, chapters); err != nil {
			editFailed(w, r, "chapters", t.item.ContentID, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, chaptersResponse{Success: true, Updated: updated})
}

func parseEditChapters(raw []map[string]any) ([]ChapterABS, bool) {
	chapters := make([]ChapterABS, 0, len(raw))
	for _, c := range raw {
		title, okTitle := c["title"].(string)
		start, okStart := c["start"].(float64)
		end, okEnd := c["end"].(float64)
		if !okTitle || title == "" || !okStart || !okEnd ||
			math.IsNaN(start) || math.IsInf(start, 0) ||
			math.IsNaN(end) || math.IsInf(end, 0) ||
			start < 0 || end < start {
			return nil, false
		}
		chapters = append(chapters, ChapterABS{Start: start, End: end, Title: title})
	}
	slices.SortStableFunc(chapters, func(a, b ChapterABS) int {
		if a.Start != b.Start {
			if a.Start < b.Start {
				return -1
			}
			return 1
		}
		if a.End < b.End {
			return -1
		}
		if a.End > b.End {
			return 1
		}
		return 0
	})
	for i := range chapters {
		chapters[i].ID = i
	}
	return chapters, true
}

// handleUpdateTracks — PATCH /api/items/{id}/tracks
// (LibraryItemController.updateTracks). Silo plays a book's files in their
// path order and cannot reorder or leave out one of them, so it accepts
// only the order the book already has and refuses any other with 403, the
// answer for an action the server does not allow.
func (h *Handler) handleUpdateTracks(w http.ResponseWriter, r *http.Request) {
	t, ok := h.loadBookForEdit(w, r, permUpdate)
	if !ok {
		return
	}
	var body map[string]any
	if !readEditBody(w, r, &body) {
		return
	}
	ordered, _ := body["orderedFileData"].([]any)
	li := t.detail(h.absBaseURL(r))
	inos := make([]string, 0, len(li.Media.AudioFiles))
	for _, af := range li.Media.AudioFiles {
		inos = append(inos, af.Ino)
	}
	if len(ordered) == 0 {
		writeABSStatus(w, http.StatusBadRequest)
		return
	}
	same := len(ordered) == len(inos)
	for i, e := range ordered {
		obj, _ := e.(map[string]any)
		ino, _ := obj["ino"].(string)
		if ino == "" || !slices.Contains(inos, ino) {
			writeABSStatus(w, http.StatusBadRequest)
			return
		}
		same = same && inos[i] == ino && !truthy(obj["exclude"])
	}
	if !same {
		writeABSStatus(w, http.StatusForbidden)
		return
	}
	writeJSON(w, http.StatusOK, oldLibraryItemJSON(li))
}

// handleFFprobe — GET /api/items/{id}/ffprobe/{fileid}
// (LibraryItemController.getFFprobeData), admin only: ffprobe's JSON for one
// of the book's audio files. A probe that fails answers {"error":{}}, as
// Audiobookshelf serializes the error.
func (h *Handler) handleFFprobe(w http.ResponseWriter, r *http.Request) {
	t, ok := h.loadBookForEdit(w, r, permRead)
	if !ok {
		return
	}
	fileID := chi.URLParam(r, "fileid")
	li := t.detail(h.absBaseURL(r))
	if !slices.ContainsFunc(li.LibraryFiles, func(f LibraryFile) bool { return f.Ino == fileID }) {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	if !h.requireABSWrite(w, r, t.auth) {
		return
	}
	i := slices.IndexFunc(li.Media.AudioFiles, func(af AudioFile) bool { return af.Ino == fileID })
	if i < 0 {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	if !h.requireCatalogEditor(w) {
		return
	}
	out, err := h.deps.CatalogEditor.ProbeFile(r.Context(), li.Media.AudioFiles[i].Metadata.Path)
	if err != nil {
		slog.WarnContext(r.Context(), "abs ffprobe failed", "component", "audiobooks", "item", t.item.ContentID, "err", err)
		out = []byte(`{"error":{}}`)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)
}

// scanTarget is where a book's scan looks: its library and root.
type scanTarget struct {
	contentID string
	libraryID int
	root      string
	isFile    bool
}

// bookScanTarget is the book's scan scope, from its file summary.
func bookScanTarget(item *models.MediaItem, files []*models.MediaFile) scanTarget {
	t := scanTarget{contentID: item.ContentID}
	if item.AudiobookFiles != nil {
		t.libraryID, t.root, t.isFile = item.AudiobookFiles.MediaFolderID, item.AudiobookFiles.RootPath, item.AudiobookFiles.RootIsFile
	}
	if root := itemRootPath(files); root != "" {
		t.root = root
		t.isFile = len(files) == 1 && files[0] != nil && files[0].FilePath == root
	}
	if len(files) > 0 && files[0] != nil && files[0].MediaFolderID > 0 {
		t.libraryID = files[0].MediaFolderID
	}
	return t
}

// handleScanItem — POST /api/items/{id}/scan (LibraryItemController.scan),
// admin only: a scan of the book's folder, answered with what it changed.
// Audiobookshelf cannot rescan a book that is a single file in the library
// folder and answers 500; so does Silo.
func (h *Handler) handleScanItem(w http.ResponseWriter, r *http.Request) {
	t, ok := h.loadBookForEdit(w, r, permUpdate)
	if !ok {
		return
	}
	target := bookScanTarget(t.item, t.files)
	if target.isFile || target.root == "" || target.libraryID == 0 {
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	if !h.requireCatalogEditor(w) {
		return
	}
	outcome, err := h.deps.CatalogEditor.ScanBook(r.Context(), target.libraryID, target.root)
	if err != nil {
		editFailed(w, r, "scan", t.item.ContentID, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"result": outcome})
}

// readItemIDs reads a {libraryItemIds: [...]} body; nil when it holds none.
func readItemIDs(w http.ResponseWriter, r *http.Request) ([]string, bool) {
	var body map[string]any
	if !readEditBody(w, r, &body) {
		return nil, false
	}
	list, _ := body["libraryItemIds"].([]any)
	ids := make([]string, 0, len(list))
	for _, v := range list {
		if id, ok := v.(string); ok && id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids, true
}

// batchBooks loads the books of a batch admin route: 403 for a caller who is
// not an admin, 400 for a body that names no visible book, as
// Audiobookshelf's batch quick match and batch scan answer.
func (h *Handler) batchBooks(w http.ResponseWriter, r *http.Request) (ctxAuth, map[string]*models.MediaItem, catalog.AccessFilter, bool) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return a, nil, catalog.AccessFilter{}, false
	}
	if !h.requireABSWrite(w, r, a) {
		return a, nil, catalog.AccessFilter{}, false
	}
	ids, ok := readItemIDs(w, r)
	if !ok {
		return a, nil, catalog.AccessFilter{}, false
	}
	if len(ids) == 0 {
		writeABSStatus(w, http.StatusBadRequest)
		return a, nil, catalog.AccessFilter{}, false
	}
	access, ok := h.requireAccess(w, r, a)
	if !ok {
		return a, nil, catalog.AccessFilter{}, false
	}
	items, err := h.deps.MediaStore.GetAudiobooksByIDs(r.Context(), ids, access)
	if err != nil {
		editFailed(w, r, "batch", strings.Join(ids, ","), err)
		return a, nil, catalog.AccessFilter{}, false
	}
	if len(items) == 0 {
		writeABSStatus(w, http.StatusBadRequest)
		return a, nil, catalog.AccessFilter{}, false
	}
	return a, items, access, h.requireCatalogEditor(w)
}

// handleBatchScan — POST /api/items/batch/scan
// (LibraryItemController.batchScan), admin only: answers 200 and scans the
// books after, skipping single-file books as Audiobookshelf does.
func (h *Handler) handleBatchScan(w http.ResponseWriter, r *http.Request) {
	_, items, access, ok := h.batchBooks(w, r)
	if !ok {
		return
	}
	ids := make([]string, 0, len(items))
	for id := range items {
		ids = append(ids, id)
	}
	files, err := h.deps.MediaStore.GetMediaFilesForAudiobooks(r.Context(), ids, access)
	if err != nil {
		editFailed(w, r, "batch scan", strings.Join(ids, ","), err)
		return
	}
	targets := make([]scanTarget, 0, len(items))
	for _, id := range ids {
		if t := bookScanTarget(items[id], files[id]); !t.isFile && t.root != "" && t.libraryID != 0 {
			targets = append(targets, t)
		}
	}
	if !h.tryStartBatchTask(w, func(ctx context.Context) {
		editor := h.deps.CatalogEditor
		for _, t := range targets {
			if ctx.Err() != nil {
				return
			}
			if _, err := editor.ScanBook(ctx, t.libraryID, t.root); err != nil {
				slog.WarnContext(ctx, "abs batch scan: book scan failed", "component", "audiobooks", "item", t.contentID, "err", err)
			}
		}
	}) {
		return
	}
	writeABSOK(w)
}

// tryStartBatchTask reserves one concurrency slot and launches fn tracked by
// batchWG with a context canceled on Handler.Close or backgroundEditTimeout.
// batchMu synchronizes the closing check and batchWG.Add(1) against Close() so
// WaitGroup.Add can never race with WaitGroup.Wait.
func (h *Handler) tryStartBatchTask(w http.ResponseWriter, fn func(context.Context)) bool {
	h.batchMu.Lock()
	if h.batchClosing {
		h.batchMu.Unlock()
		writeABSStatus(w, http.StatusServiceUnavailable)
		return false
	}
	if h.batchSem != nil {
		select {
		case h.batchSem <- struct{}{}:
		default:
			h.batchMu.Unlock()
			writeABSText(w, http.StatusTooManyRequests, "Too many batch operations running")
			return false
		}
	}
	h.batchWG.Add(1)
	h.batchMu.Unlock()
	go func() {
		defer h.batchWG.Done()
		if h.batchSem != nil {
			defer func() { <-h.batchSem }()
		}
		ctx, cancel := h.batchContext(backgroundEditTimeout)
		defer cancel()
		fn(ctx)
	}()
	return true
}

// matchResponse is Scanner.quickMatchLibraryItem's answer: the expanded item
// and whether the match changed it, or a warning when no record was found.
type matchResponse struct {
	Warning     string      `json:"warning,omitempty"`
	Updated     *bool       `json:"updated,omitempty"`
	LibraryItem LibraryItem `json:"libraryItem"`
}

// handleMatchItem — POST /api/items/{id}/match (LibraryItemController.match).
// Silo matches a book through the provider chain of its library under the
// audiobook matching rules, as an admin's Refresh Metadata does: provider,
// title, author, isbn and asin do not steer it, and which fields the match
// may change is the field ownership rule's to decide, not overrideCover or
// overrideDetails.
func (h *Handler) handleMatchItem(w http.ResponseWriter, r *http.Request) {
	t, ok := h.loadBookForEdit(w, r, permUpdate)
	if !ok {
		return
	}
	var body map[string]any
	if !readEditBody(w, r, &body) || !h.requireCatalogEditor(w) {
		return
	}
	baseURL := h.absBaseURL(r)
	before := matchSnapshot(t.item, t.detail(baseURL))
	err := h.deps.CatalogEditor.MatchBook(r.Context(), t.item.ContentID)
	if errors.Is(err, ErrNoMatch) {
		writeJSON(w, http.StatusOK, map[string]any{"warning": "No " + matchProvider(body) + " match found"})
		return
	}
	if err != nil {
		editFailed(w, r, "match", t.item.ContentID, err)
		return
	}
	if !h.reloadBook(w, r, t) {
		return
	}
	li := t.detail(baseURL)
	updated := matchSnapshot(t.item, li) != before
	writeJSON(w, http.StatusOK, matchResponse{Updated: &updated, LibraryItem: li})
}

// matchProvider is the provider a match request names, Audiobookshelf's
// default when it names none.
func matchProvider(body map[string]any) string {
	if p, ok := body["provider"].(string); ok && p != "" {
		return p
	}
	return "google"
}

// matchSnapshot is what a match can change on a book: its metadata and
// cover.
func matchSnapshot(item *models.MediaItem, li LibraryItem) string {
	b, _ := json.Marshal(struct {
		Metadata Metadata `json:"metadata"`
		Cover    string   `json:"cover"`
	}{li.Media.Metadata, item.PosterPath})
	return string(b)
}

// handleBatchQuickMatch — POST /api/items/batch/quickmatch
// (LibraryItemController.batchQuickMatch), admin only: answers 200, matches
// the books after, and tells the caller's sockets the outcome with
// batch_quickmatch_complete.
func (h *Handler) handleBatchQuickMatch(w http.ResponseWriter, r *http.Request) {
	a, items, _, ok := h.batchBooks(w, r)
	if !ok {
		return
	}
	if !h.tryStartBatchTask(w, func(ctx context.Context) {
		editor := h.deps.CatalogEditor
		updates, unmatched := 0, 0
		for id := range items {
			if ctx.Err() != nil {
				return
			}
			switch err := editor.MatchBook(ctx, id); {
			case err == nil:
				updates++
			case errors.Is(err, ErrNoMatch):
				unmatched++
			default:
				slog.WarnContext(ctx, "abs batch quick match: book match failed", "component", "audiobooks", "item", id, "err", err)
			}
		}
		h.emit(ctx, principalAudience(a.UserID, a.ProfileID), "batch_quickmatch_complete", map[string]any{"success": updates > 0, "updates": updates, "unmatched": unmatched})
	}) {
		return
	}
	writeABSOK(w)
}

// handleDeleteItemRefused answers the routes that need Audiobookshelf's
// delete permission, which Silo refuses on a book to everyone,
// administrators included: DELETE /api/items/{id} (with
// or without hard=1; Silo neither deletes a book's files nor drops a book a
// rescan would add back), DELETE /api/items/{id}/cover and DELETE
// /api/items/{id}/file/{fileid}. As Audiobookshelf's item middleware does,
// a book the caller cannot see is 404 and any other request 403.
func (h *Handler) handleDeleteItemRefused(w http.ResponseWriter, r *http.Request) {
	t, ok := h.loadBookForEdit(w, r, permRead)
	if !ok {
		return
	}
	if fileID := chi.URLParam(r, "ino"); fileID != "" {
		li := t.detail(h.absBaseURL(r))
		if !slices.ContainsFunc(li.LibraryFiles, func(f LibraryFile) bool { return f.Ino == fileID }) {
			writeABSStatus(w, http.StatusNotFound)
			return
		}
	}
	h.requireEditPermission(w, r, t.auth, permDelete)
}

// handleBatchDeleteRefused — POST /api/items/batch/delete: 403, as
// Audiobookshelf answers without the delete permission, which Silo refuses
// for books (permDelete).
func (h *Handler) handleBatchDeleteRefused(w http.ResponseWriter, r *http.Request) {
	if a, ok := absAuthFrom(r); !ok || a.UserID == "" {
		writeABSStatus(w, http.StatusUnauthorized)
		return
	}
	writeABSStatus(w, http.StatusForbidden)
}

// handleUploadRefused — POST /api/upload (MiscController.handleUpload): 403
// for everyone. It adds media files to a library folder, which Silo never
// does (docs/non-goals.md).
func (h *Handler) handleUploadRefused(w http.ResponseWriter, r *http.Request) {
	h.handleBatchDeleteRefused(w, r)
}
