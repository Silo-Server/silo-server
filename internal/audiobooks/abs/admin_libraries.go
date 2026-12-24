package abs

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/httpstream"
	"github.com/Silo-Server/silo-server/internal/models"
)

// Library administration (LibraryController create, update, delete,
// reorder, scan, matchAll, removeLibraryItemsWithIssues, narrators) mapped
// onto Silo's library editor. Silo libraries carry no ABS icon or provider
// and only one ABS library setting, disableWatcher (the library's real-time
// monitoring switch); a request may send the others only at the values the
// library reports, and one that changes them is refused with 400.

// absBookLibrarySettingKeys are the settings of an ABS book library
// (Library.getDefaultLibrarySettingsForMediaType); other keys are ignored,
// as there.
var absBookLibrarySettingKeys = []string{
	"coverAspectRatio", "disableWatcher", "autoScanCronExpression", "skipMatchingMediaWithAsin",
	"skipMatchingMediaWithIsbn", "audiobooksOnly", "epubsAllowScriptedContent", "hideSingleBookSeries",
	"onlyShowLaterBooksInContinueSeries", "metadataPrecedence", settingFinishedPercent, settingFinishedRemaining,
}

// The library settings that mark a book finished.
const (
	settingFinishedPercent   = "markAsFinishedPercentComplete"
	settingFinishedRemaining = "markAsFinishedTimeRemaining"
)

// absLibraryProvider is the metadata provider a Silo library reports.
const absLibraryProvider = "audible"

// ABS library fields the admin routes read.
const (
	libraryFieldName      = "name"
	libraryFieldIcon      = "icon"
	libraryFieldProvider  = "provider"
	libraryFieldMediaType = "mediaType"
)

// unsupportedLibraryField refuses a change Silo cannot make to a library.
func unsupportedLibraryField(w http.ResponseWriter, key string) {
	writeABSText(w, http.StatusBadRequest, fmt.Sprintf("Invalid request. Silo cannot set library %q to that value", key))
}

// librarySettingsChange validates an ABS library settings object as
// LibraryController.create (create) or update does, and returns the
// real-time monitoring switch it asks for (nil when unchanged). Any other
// setting must keep the value lib reports. It writes the 400 itself and
// returns false on a refusal.
func librarySettingsChange(w http.ResponseWriter, raw json.RawMessage, lib AudiobookLibrary, create bool) (*bool, bool) {
	if create && jsTruthy(raw) && (jsTypeOf(raw) != jsTypeObject || jsIsArray(raw)) {
		writeABSText(w, http.StatusBadRequest, "Invalid request. Settings must be an object")
		return nil, false
	}
	var settings map[string]json.RawMessage
	if !jsTruthy(raw) || json.Unmarshal(raw, &settings) != nil {
		return nil, true // update reads only an object's keys
	}
	current := map[string]json.RawMessage{}
	b, _ := json.Marshal(audiobookLibrarySettings(lib))
	_ = json.Unmarshal(b, &current)
	var watch *bool
	for _, key := range absBookLibrarySettingKeys {
		v, sent := settings[key]
		if !sent {
			continue
		}
		value := v // the value the request asks for, as JSON
		switch key {
		case "metadataPrecedence":
			if !jsIsArray(v) {
				writeABSText(w, http.StatusBadRequest, `Invalid request. Settings "metadataPrecedence" must be an array`)
				return nil, false
			}
		case "autoScanCronExpression":
			if create && !jsTruthy(v) {
				continue
			}
			if (!jsIsNull(v) || create) && jsTypeOf(v) != jsTypeString {
				writeABSText(w, http.StatusBadRequest, fmt.Sprintf("Invalid request. Settings %q must be a string", key))
				return nil, false
			}
		case settingFinishedPercent, settingFinishedRemaining:
			if jsIsNull(v) {
				break
			}
			n, ok := jsNumber(v)
			switch {
			case !ok:
				writeABSText(w, http.StatusBadRequest, fmt.Sprintf("Invalid request. Setting %q must be a number", key))
				return nil, false
			case key == settingFinishedPercent && (n < 0 || n > 100):
				writeABSText(w, http.StatusBadRequest, fmt.Sprintf("Invalid request. Setting %q must be between 0 and 100", key))
				return nil, false
			case key == settingFinishedRemaining && n < 0:
				writeABSText(w, http.StatusBadRequest, fmt.Sprintf("Invalid request. Setting %q must be greater than or equal to 0", key))
				return nil, false
			}
			value = json.RawMessage(strconv.FormatFloat(n, 'f', -1, 64))
		default:
			if want := jsTypeOf(current[key]); jsTypeOf(v) != want {
				writeABSText(w, http.StatusBadRequest, fmt.Sprintf("Invalid request. Setting %q must be of type %s", key, want))
				return nil, false
			}
		}
		if key == "disableWatcher" {
			on := !jsTruthy(v)
			if on != lib.WatcherEnabled || create {
				watch = &on
			}
			continue
		}
		if !jsonEqual(current[key], value) {
			unsupportedLibraryField(w, key)
			return nil, false
		}
	}
	return watch, true
}

// libraryFolderPaths reads ABS library folders ({fullPath} or {path}). A
// folder carrying the id of one of lib's folders keeps that folder;
// others are new paths, which must be absolute. Silo checks paths as its own
// library editor does; it never creates a folder. ok is false when it wrote
// a refusal.
func libraryFolderPaths(w http.ResponseWriter, raw json.RawMessage, lib AudiobookLibrary, create bool) ([]string, bool) {
	var folders []json.RawMessage
	invalid := !jsIsArray(raw) || json.Unmarshal(raw, &folders) != nil
	type folder struct {
		ID       json.RawMessage `json:"id"`
		FullPath json.RawMessage `json:"fullPath"`
		Path     json.RawMessage `json:"path"`
	}
	parsed := make([]folder, len(folders))
	for i, f := range folders {
		if json.Unmarshal(f, &parsed[i]) != nil {
			parsed[i] = folder{}
		}
		p := parsed[i].FullPath
		if !jsTruthy(p) {
			p = parsed[i].Path
		}
		if s, ok := jsString(p); create && (!ok || s == "") {
			invalid = true
		}
	}
	if invalid {
		if create {
			writeABSText(w, http.StatusBadRequest, "Invalid request. Folders must be a non-empty array of objects with path string")
		} else {
			writeABSStatus(w, http.StatusBadRequest)
		}
		return nil, false
	}
	existing := map[string]string{}
	for _, f := range lib.Folders {
		existing[strconv.FormatInt(f.ID, 10)] = f.Path
	}
	paths := []string{}
	for _, f := range parsed {
		if !create && jsTruthy(f.ID) {
			id, _ := jsString(f.ID)
			if id == "" {
				id = strings.TrimSpace(string(f.ID))
			}
			if p, ok := existing[id]; ok && !slices.Contains(paths, p) {
				paths = append(paths, p)
			}
			continue
		}
		p := f.FullPath
		if !jsTruthy(p) {
			p = f.Path
		}
		s, _ := jsString(p)
		if !filepath.IsAbs(s) {
			if create {
				writeABSText(w, http.StatusBadRequest, `Invalid request. Invalid folder directory "`+s+`"`)
			} else {
				writeABSText(w, http.StatusBadRequest, `Invalid folder directory "`+s+`"`)
			}
			return nil, false
		}
		if s = filepath.Clean(s); !slices.Contains(paths, s) {
			paths = append(paths, s)
		}
	}
	return paths, true
}

// handleCreateLibrary — POST /api/libraries (LibraryController.create): a new
// audiobook library through Silo's library editor, which queues its first
// scan. ABS creates missing folders; Silo never writes to media storage.
func (h *Handler) handleCreateLibrary(w http.ResponseWriter, r *http.Request) {
	a, ok := h.requireABSAdmin(w, r, http.StatusForbidden)
	if !ok || adminUnavailable(w, h.admin.Libraries != nil) {
		return
	}
	body, _, ok := readABSBody(w, r)
	if !ok {
		return
	}
	name, isString := jsString(body["name"])
	if !jsTruthy(body["name"]) || !isString {
		writeABSText(w, http.StatusBadRequest, "Invalid request. Name must be a string")
		return
	}
	if !jsIsArray(body["folders"]) {
		writeABSText(w, http.StatusBadRequest, "Invalid request. Folders must be a non-empty array of objects with path string")
		return
	}
	for _, field := range []string{libraryFieldMediaType, libraryFieldIcon, libraryFieldProvider} {
		if jsTruthy(body[field]) && jsTypeOf(body[field]) != jsTypeString {
			writeABSText(w, http.StatusBadRequest, fmt.Sprintf("Invalid request. %s must be a string", field))
			return
		}
	}
	// A new library reports the defaults of an existing one.
	fresh := AudiobookLibrary{WatcherEnabled: true}
	watch, ok := librarySettingsChange(w, body[keySettings], fresh, true)
	if !ok {
		return
	}
	paths, ok := libraryFolderPaths(w, body["folders"], fresh, true)
	if !ok || !h.libraryFieldsUnchanged(w, body) {
		return
	}
	in := LibraryCreate{Name: name, Paths: paths, Watch: true}
	if watch != nil {
		in.Watch = *watch
	}
	id, err := h.admin.Libraries.CreateLibrary(r.Context(), in)
	if err != nil {
		writeAdminError(w, r, "create library", err)
		return
	}
	lib, ok := h.adminLibraryByID(w, r, a, id)
	if !ok {
		return
	}
	out := audiobookLibraryMap(lib)
	h.emitLibrary(r.Context(), lib, "library_added", out)
	writeJSON(w, http.StatusOK, out)
}

// libraryFieldsUnchanged refuses a mediaType, icon or provider other than
// the ones a Silo library reports; falsy values are skipped, as in ABS.
func (h *Handler) libraryFieldsUnchanged(w http.ResponseWriter, body map[string]json.RawMessage) bool {
	for field, want := range map[string]string{libraryFieldMediaType: LibraryMediaType, libraryFieldIcon: absLibraryIcon, libraryFieldProvider: absLibraryProvider} {
		if v, _ := jsString(body[field]); jsTruthy(body[field]) && v != want {
			unsupportedLibraryField(w, field)
			return false
		}
	}
	return true
}

// adminLibraryByID reads library id as the caller sees it, after a write.
func (h *Handler) adminLibraryByID(w http.ResponseWriter, r *http.Request, a ctxAuth, id int64) (AudiobookLibrary, bool) {
	access, ok := h.requireAccess(w, r, a)
	if !ok {
		return AudiobookLibrary{}, false
	}
	libs, err := h.deps.MediaStore.ListAudiobookLibraries(r.Context(), access)
	if err != nil {
		writeAdminError(w, r, "list libraries", err)
		return AudiobookLibrary{}, false
	}
	for _, lib := range libs {
		if lib.ID == id {
			return lib, true
		}
	}
	writeLibraryText(w, http.StatusNotFound, "Library not found")
	return AudiobookLibrary{}, false
}

// resolveAdminLibrary resolves {libraryId} as LibraryController.middleware
// does (404 "Library not found"), then requires an administrator (403).
// The virtual library ID names no library a write can change.
func (h *Handler) resolveAdminLibrary(w http.ResponseWriter, r *http.Request) (AudiobookLibrary, catalog.AccessFilter, ctxAuth, bool) {
	if chi.URLParam(r, "libraryId") == VirtualLibraryID {
		writeLibraryText(w, http.StatusNotFound, "Library not found")
		return AudiobookLibrary{}, catalog.AccessFilter{}, ctxAuth{}, false
	}
	lib, access, ok := h.resolveLibrary(w, r)
	if !ok {
		return AudiobookLibrary{}, catalog.AccessFilter{}, ctxAuth{}, false
	}
	a, ok := h.requireABSAdmin(w, r, http.StatusForbidden)
	return lib, access, a, ok
}

// handleUpdateLibrary — PATCH /api/libraries/{id} (LibraryController.update):
// name, folders, displayOrder and the watcher switch through Silo's library
// editor.
func (h *Handler) handleUpdateLibrary(w http.ResponseWriter, r *http.Request) {
	lib, _, a, ok := h.resolveAdminLibrary(w, r)
	if !ok || adminUnavailable(w, h.admin.Libraries != nil) {
		return
	}
	body, _, ok := readABSBody(w, r)
	if !ok {
		return
	}
	for _, key := range []string{libraryFieldName, libraryFieldProvider, libraryFieldMediaType, libraryFieldIcon} {
		if jsTruthy(body[key]) && jsTypeOf(body[key]) != jsTypeString {
			writeABSText(w, http.StatusBadRequest, fmt.Sprintf("Invalid request. %s must be a string", key))
			return
		}
	}
	var displayOrder *int
	if raw, sent := body["displayOrder"]; sent && !jsIsNull(raw) {
		n, ok := jsNumber(raw)
		if !ok {
			writeABSText(w, http.StatusBadRequest, "Invalid request. displayOrder must be a number")
			return
		}
		order := int(n)
		displayOrder = &order
	}
	watch, ok := librarySettingsChange(w, body[keySettings], lib, false)
	if !ok || !h.libraryFieldsUnchanged(w, body) {
		return
	}
	var update LibraryUpdate
	if name, _ := jsString(body["name"]); name != "" && name != lib.Name {
		update.Name = &name
	}
	if jsIsArray(body["folders"]) {
		paths, ok := libraryFolderPaths(w, body["folders"], lib, false)
		if !ok {
			return
		}
		current := make([]string, 0, len(lib.Folders))
		for _, f := range lib.Folders {
			current = append(current, f.Path)
		}
		if !slices.Equal(paths, current) {
			update.Paths = &paths
		}
	}
	update.Watch = watch
	if update.Name != nil || update.Paths != nil || update.Watch != nil {
		if err := h.admin.Libraries.UpdateLibrary(r.Context(), lib.ID, actorUserID(a), update); err != nil {
			writeAdminError(w, r, "update library", err)
			return
		}
	}
	changed := update.Name != nil || update.Paths != nil || update.Watch != nil
	if displayOrder != nil && *displayOrder != lib.DisplayOrder {
		if _, ok := h.reorderAudiobookLibraries(w, r, a, map[int64]int{lib.ID: *displayOrder}); !ok {
			return
		}
		changed = true
	}
	updated, ok := h.adminLibraryByID(w, r, a, lib.ID)
	if !ok {
		return
	}
	out := audiobookLibraryMap(updated)
	if changed {
		h.emitLibrary(r.Context(), updated, "library_updated", out)
	}
	writeJSON(w, http.StatusOK, out)
}

// handleDeleteLibrary — DELETE /api/libraries/{id} (LibraryController.delete):
// Silo's library delete, which hides the library at once and removes its
// catalog rows in a job. Media files are never touched. Answers the library
// as it was.
func (h *Handler) handleDeleteLibrary(w http.ResponseWriter, r *http.Request) {
	lib, _, a, ok := h.resolveAdminLibrary(w, r)
	if !ok || adminUnavailable(w, h.admin.Libraries != nil) {
		return
	}
	if err := h.admin.Libraries.DeleteLibrary(r.Context(), lib.ID, actorUserID(a)); err != nil {
		writeAdminError(w, r, "delete library", err)
		return
	}
	out := audiobookLibraryMap(lib)
	h.emitLibrary(r.Context(), lib, "library_removed", out)
	writeJSON(w, http.StatusOK, out)
}

// handleReorderLibraries — POST /api/libraries/order (LibraryController.reorder):
// body [{id, newOrder}]. Audiobook libraries take the requested places
// among themselves; Silo's other libraries keep theirs.
func (h *Handler) handleReorderLibraries(w http.ResponseWriter, r *http.Request) {
	a, ok := h.requireABSAdmin(w, r, http.StatusForbidden)
	if !ok || adminUnavailable(w, h.admin.Libraries != nil) {
		return
	}
	_, raw, ok := readABSBody(w, r)
	if !ok {
		return
	}
	var entries []struct {
		ID       json.RawMessage `json:"id"`
		NewOrder json.RawMessage `json:"newOrder"`
	}
	if !jsIsArray(raw) || json.Unmarshal(raw, &entries) != nil {
		writeABSText(w, http.StatusBadRequest, "Invalid request. Request body must be an array of objects")
		return
	}
	for _, e := range entries {
		if jsTypeOf(e.ID) != jsTypeString || jsTypeOf(e.NewOrder) != jsTypeNumber {
			writeABSText(w, http.StatusBadRequest, "Invalid request. Request body must be an array of objects")
			return
		}
	}
	access, ok := h.requireAccess(w, r, a)
	if !ok {
		return
	}
	libs, err := h.deps.MediaStore.ListAudiobookLibraries(r.Context(), access)
	if err != nil {
		writeAdminError(w, r, "list libraries", err)
		return
	}
	wanted := map[int64]int{}
	for _, e := range entries {
		id, _ := jsString(e.ID)
		n, _ := jsNumber(e.NewOrder)
		found := false
		for _, lib := range libs {
			if audiobookLibraryID(lib) == id {
				wanted[lib.ID], found = int(n), true
			}
		}
		if !found {
			writeABSText(w, http.StatusBadRequest, "Library not found with id "+id)
			return
		}
	}
	if len(wanted) > 0 {
		if libs, ok = h.reorderAudiobookLibraries(w, r, a, wanted); !ok {
			return
		}
	}
	out := make([]map[string]any, 0, len(libs))
	for _, lib := range libs {
		out = append(out, audiobookLibraryMap(lib))
	}
	const keyLibraries = "libraries"
	writeJSON(w, http.StatusOK, map[string]any{keyLibraries: out})
}

// reorderAudiobookLibraries gives the audiobook libraries in wanted their
// requested display orders, keeps the rest of the audiobook libraries in
// their order around them, and leaves every other library where it is in
// Silo's order. It answers the audiobook libraries in their new order.
func (h *Handler) reorderAudiobookLibraries(w http.ResponseWriter, r *http.Request, a ctxAuth, wanted map[int64]int) ([]AudiobookLibrary, bool) {
	ctx := r.Context()
	access, ok := h.requireAccess(w, r, a)
	if !ok {
		return nil, false
	}
	libs, err := h.deps.MediaStore.ListAudiobookLibraries(ctx, access)
	if err != nil {
		writeAdminError(w, r, "list libraries", err)
		return nil, false
	}
	slots, err := h.admin.Libraries.LibrarySlots(ctx)
	if err != nil {
		writeAdminError(w, r, "list library order", err)
		return nil, false
	}
	slices.SortStableFunc(slots, func(x, y LibrarySlot) int {
		if x.SortOrder != y.SortOrder {
			return x.SortOrder - y.SortOrder
		}
		return int(x.ID - y.ID)
	})
	type ranked struct {
		lib   AudiobookLibrary
		order int
	}
	unmoved := make([]AudiobookLibrary, 0, len(libs))
	moved := make([]ranked, 0, len(wanted))
	isBook := make(map[int64]bool, len(libs))
	for _, lib := range libs {
		isBook[lib.ID] = true
		if order, ok := wanted[lib.ID]; ok {
			moved = append(moved, ranked{lib: lib, order: order})
		} else {
			unmoved = append(unmoved, lib)
		}
	}
	slices.SortStableFunc(moved, func(x, y ranked) int { return x.order - y.order })
	ordered := unmoved
	prevIdx := -1
	for i, m := range moved {
		idx := min(max(m.order-1, 0), len(ordered))
		if i > 0 && m.order == moved[i-1].order {
			idx = min(prevIdx+1, len(ordered))
		}
		ordered = slices.Insert(ordered, idx, m.lib)
		prevIdx = idx
	}
	books := make([]ranked, len(ordered))
	for i, lib := range ordered {
		books[i] = ranked{lib: lib, order: i + 1}
	}
	// The audiobook libraries fill their own places in Silo's order, in
	// their new order. Each place keeps its sort order value when those
	// values are distinct; otherwise every library is numbered in sequence.
	current := make(map[int64]int, len(slots))
	distinct := true
	for i, slot := range slots {
		current[slot.ID] = slot.SortOrder
		if i > 0 && slot.SortOrder == slots[i-1].SortOrder {
			distinct = false
		}
	}
	next := 0
	changed := []LibrarySlot{}
	for pos, slot := range slots {
		id := slot.ID
		if isBook[id] && next < len(books) {
			id = books[next].lib.ID
			next++
		}
		order := pos
		if distinct {
			order = slot.SortOrder
		}
		if current[id] != order {
			changed = append(changed, LibrarySlot{ID: id, SortOrder: order})
		}
	}
	if len(changed) > 0 {
		if err := h.admin.Libraries.ReorderLibraries(ctx, changed); err != nil {
			writeAdminError(w, r, "reorder libraries", err)
			return nil, false
		}
	}
	out := make([]AudiobookLibrary, len(books))
	for i, b := range books {
		b.lib.DisplayOrder = i + 1
		out[i] = b.lib
	}
	return out, true
}

// handleScanLibrary — POST /api/libraries/{id}/scan (LibraryController.scan).
// A plain scan is Silo's library scan, which reads new and changed books;
// ?force=1, which in ABS reads every book again, is Silo's full library
// metadata refresh (every book's tags read again, unmatched books queued
// for matching). ABS answers 200 before it scans, whether or not a scan of
// the library was already running; so does Silo.
func (h *Handler) handleScanLibrary(w http.ResponseWriter, r *http.Request) {
	lib, _, a, ok := h.resolveAdminLibrary(w, r)
	if !ok || adminUnavailable(w, h.admin.Libraries != nil) {
		return
	}
	var err error
	if r.URL.Query().Get("force") == "1" {
		err = h.admin.Libraries.RefreshLibrary(r.Context(), lib.ID, actorUserID(a))
	} else {
		err = h.admin.Libraries.ScanLibrary(r.Context(), lib.ID, "")
	}
	if !alreadyRunning(err) {
		writeAdminError(w, r, "scan library", err)
		return
	}
	writeABSOK(w)
}

// handleMatchAllLibrary — GET /api/libraries/{id}/matchall
// (LibraryController.matchAll): ABS quick-matches every book. Silo's
// equivalent is the library's full metadata refresh, after which Silo's
// enrichment matches every unmatched book; matched books keep their match.
func (h *Handler) handleMatchAllLibrary(w http.ResponseWriter, r *http.Request) {
	lib, _, a, ok := h.resolveAdminLibrary(w, r)
	if !ok || adminUnavailable(w, h.admin.Libraries != nil) {
		return
	}
	if err := h.admin.Libraries.RefreshLibrary(r.Context(), lib.ID, actorUserID(a)); !alreadyRunning(err) {
		writeAdminError(w, r, "match library", err)
		return
	}
	writeABSOK(w)
}

// alreadyRunning reports success, or a refusal because the same work is
// already queued or running (409), which ABS answers 200 as well.
func alreadyRunning(err error) bool {
	if err == nil {
		return true
	}
	status, _, ok := adminErrorStatus(err)
	return ok && status == http.StatusConflict
}

// handleRemoveLibraryIssues — DELETE /api/libraries/{id}/issues
// (LibraryController.removeLibraryItemsWithIssues): the library's books
// that list as issues (no present file) leave the library, as Silo's
// missing-file reconciliation removes them. Catalog rows only.
func (h *Handler) handleRemoveLibraryIssues(w http.ResponseWriter, r *http.Request) {
	lib, _, _, ok := h.resolveAdminLibrary(w, r)
	if !ok || adminUnavailable(w, h.admin.Catalog != nil) {
		return
	}
	if _, err := h.admin.Catalog.RemoveIssueBooks(r.Context(), lib.ID); err != nil {
		writeAdminError(w, r, "remove library issues", err)
		return
	}
	writeABSOK(w)
}

// handleUpdateNarrator — PATCH /api/libraries/{id}/narrators/{narratorId}
// (LibraryController.updateNarrator): renames a narrator, its ID the
// base64 name, on every book of the library that credits them, through
// Silo's metadata editor. Each book's credits get the admin credit lock
// (which also holds its authors), so a scan does not undo the edit.
func (h *Handler) handleUpdateNarrator(w http.ResponseWriter, r *http.Request) {
	h.editNarrator(w, r, true)
}

// handleRemoveNarrator — DELETE /api/libraries/{id}/narrators/{narratorId}
// (LibraryController.removeNarrator): the narrator's credit is removed from
// the library's books, as updateNarrator edits them.
func (h *Handler) handleRemoveNarrator(w http.ResponseWriter, r *http.Request) {
	h.editNarrator(w, r, false)
}

func (h *Handler) editNarrator(w http.ResponseWriter, r *http.Request, rename bool) {
	lib, _, _, ok := h.resolveAdminLibrary(w, r)
	if !ok || adminUnavailable(w, h.admin.Catalog != nil && h.admin.Metadata != nil) {
		return
	}
	name := decodeFilterValue(chi.URLParam(r, "narratorId"))
	newName := ""
	if rename {
		body, _, ok := readABSBody(w, r)
		if !ok {
			return
		}
		if !jsTruthy(body["name"]) {
			writeABSText(w, http.StatusBadRequest, "Invalid request payload. Name not specified.")
			return
		}
		newName = jsText(body["name"])
	}
	books, err := h.admin.Catalog.BooksWithNarrator(r.Context(), lib.ID, name)
	if err != nil {
		writeAdminError(w, r, "list narrator books", err)
		return
	}
	updated := 0
	for _, b := range books {
		narrators := slices.DeleteFunc(slices.Clone(b.Narrators), func(n string) bool { return n == name })
		if rename && !slices.Contains(narrators, newName) {
			narrators = append(narrators, newName)
		}
		if err := h.admin.Metadata.SetNarrators(r.Context(), b.ContentID, narrators, withLock(b.Locked, lockCredits)); err != nil {
			writeAdminError(w, r, "edit narrator", err)
			return
		}
		updated++
	}
	writeJSON(w, http.StatusOK, map[string]int{"updated": updated})
}

// Silo admin field locks (metadata.LockedField) the admin edits set.
const (
	lockGenres  = 2
	lockCredits = 5 // crew: an audiobook's authors and narrators
)

// withLock returns locked with lock added.
func withLock(locked []int, lock int) []int {
	if slices.Contains(locked, lock) {
		return slices.Clone(locked)
	}
	return append(slices.Clone(locked), lock)
}

// handlePodcastTitles — GET /api/libraries/{id}/podcast-titles
// (LibraryController.getPodcastTitles, admin): a book library has none.
func (h *Handler) handlePodcastTitles(w http.ResponseWriter, r *http.Request) {
	if _, _, _, ok := h.resolveAdminLibrary(w, r); !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{keyPodcasts: []any{}})
}

// absEmptyOPML is LibraryController.getOPMLFile for a library without
// podcasts (PodcastManager.generateOPMLFileText).
const absEmptyOPML = `<?xml version="1.0" encoding="UTF-8"?>
<opml version="1.0">
    <head>
        <title>Audiobookshelf Podcast Subscriptions</title>
    </head>
    <body>
    </body>
</opml>`

// handleLibraryOPML — GET /api/libraries/{id}/opml: the podcast OPML of a
// book library, which lists no podcast.
func (h *Handler) handleLibraryOPML(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := h.resolveLibrary(w, r); !ok {
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(absEmptyOPML))
}

// handleRemoveMetadataFiles — POST /api/libraries/{id}/remove-metadata
// (LibraryController.removeAllMetadataFiles) deletes metadata.json or
// metadata.abs files inside the media folders. Silo never changes media
// files (docs/non-goals.md), so an administrator is refused with 403.
func (h *Handler) handleRemoveMetadataFiles(w http.ResponseWriter, r *http.Request) {
	if _, _, _, ok := h.resolveAdminLibrary(w, r); !ok {
		return
	}
	writeABSText(w, http.StatusForbidden, msgMediaFilesReadOnly)
}

type libraryDownloadEntry struct {
	root        string
	listing     []folderEntry
	firstFileID int
}

const maxLibraryDownloadItems = 200

func parseLibraryDownloadIDs(rawParam string) ([]string, bool) {
	rawIDs := strings.Split(rawParam, ",")
	ids := make([]string, 0, len(rawIDs))
	seen := make(map[string]bool, len(rawIDs))
	for _, raw := range rawIDs {
		id := strings.TrimSpace(raw)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
		if len(ids) > maxLibraryDownloadItems {
			return nil, false
		}
	}
	return ids, true
}

// handleLibraryDownload — GET /api/libraries/{id}/download?ids=a,b
// (LibraryController.downloadMultiple): the listed books of the library in
// one uncompressed zip, each book's folder (or single file) at the top
// level under its own name. Needs the download permission.
func (h *Handler) handleLibraryDownload(w http.ResponseWriter, r *http.Request) {
	setABSMediaNoStore(w.Header(), absMediaCacheControl, "Authorization")
	lib, access, ok := h.resolveLibrary(w, r)
	if !ok {
		return
	}
	a, _ := absAuthFrom(r)
	if err := h.checkDownload(r.Context(), a.UserID); err != nil {
		if !downloadRefused(err) {
			slog.WarnContext(r.Context(), "abs library download: permission check failed", "component", "audiobooks", "err", err, "user", a.UserID)
		}
		writeABSStatus(w, http.StatusForbidden)
		return
	}
	idsParam, sent := r.URL.Query()["ids"]
	if !sent || len(idsParam) != 1 {
		writeABSText(w, http.StatusBadRequest, "Invalid request. ids must be a string")
		return
	}
	ids, withinLimit := parseLibraryDownloadIDs(idsParam[0])
	if !withinLimit {
		writeABSText(w, http.StatusBadRequest, "Too many items requested")
		return
	}
	inLib, err := h.deps.MediaStore.AudiobooksInLibrary(r.Context(), lib.ID, ids, access)
	if err != nil {
		writeAdminError(w, r, "library download", err)
		return
	}
	matchedIDs := make([]string, 0, len(inLib))
	for _, id := range ids {
		if inLib[id] {
			matchedIDs = append(matchedIDs, id)
		}
	}
	filesByID, err := h.deps.MediaStore.GetMediaFilesForAudiobooks(r.Context(), matchedIDs, access)
	if err != nil {
		writeAdminError(w, r, "library download", err)
		return
	}
	entries, tooLarge := collectLibraryDownloadEntries(matchedIDs, filesByID, h.bookFolders(r.Context(), access))
	if tooLarge {
		writeABSStatus(w, http.StatusRequestEntityTooLarge)
		return
	}
	if len(entries) == 0 {
		writeABSText(w, http.StatusNotFound, "Library items not found")
		return
	}
	attachABSTransfer(r.Context(), a.UserID, a.ProfileID, entries[0].firstFileID)
	filename := fmt.Sprintf("LibraryItems-%d.zip", time.Now().UnixMilli())
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{dispositionFilename: filename}))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	writeLibraryDownloadZip(w, r, lib.ID, entries)
}

func collectLibraryDownloadEntries(matchedIDs []string, filesByID map[string][]*models.MediaFile, list folderLister) ([]libraryDownloadEntry, bool) {
	var entries []libraryDownloadEntry
	for _, id := range matchedIDs {
		files := filesByID[id]
		if len(files) == 0 {
			continue
		}
		root := itemRootPath(files)
		listing, err := list(root, files)
		if errors.Is(err, errItemFolderTooLarge) {
			return nil, true
		}
		if err != nil || len(listing) == 0 {
			continue
		}
		entries = append(entries, libraryDownloadEntry{root: root, listing: listing, firstFileID: files[0].ID})
	}
	return entries, false
}

func writeLibraryDownloadZip(w http.ResponseWriter, r *http.Request, libID int64, entries []libraryDownloadEntry) {
	zw := zip.NewWriter(httpstream.NewRollingDeadlineWriter(w))
	dirs := map[string]bool{}
	usedNames := map[string]int{}
	for _, e := range entries {
		isSingle := len(e.listing) == 1 && e.listing[0].Path == e.root
		if isSingle {
			name := uniqueZipEntryName(usedNames, fspath.Display(filepath.Base(e.root)), false)
			if err := addZipFile(zw, name, e.listing[0]); err != nil {
				slog.WarnContext(r.Context(), "abs library download cut short", "component", "audiobooks", "library", libID, "err", err)
				return
			}
			continue
		}
		folderName := uniqueZipEntryName(usedNames, fspath.Display(filepath.Base(e.root)), true)
		if err := addZipTree(zw, dirs, folderName+"/", e.root, e.listing); err != nil {
			slog.WarnContext(r.Context(), "abs library download cut short", "component", "audiobooks", "library", libID, "err", err)
			return
		}
	}
	if err := zw.Close(); err != nil {
		slog.WarnContext(r.Context(), "abs library download cut short", "component", "audiobooks", "library", libID, "err", err)
	}
}

func uniqueZipEntryName(used map[string]int, base string, isDir bool) string {
	if base == "" || base == "." || base == "/" {
		base = "book"
	}
	stem, ext := base, ""
	if !isDir {
		ext = filepath.Ext(base)
		stem = strings.TrimSuffix(base, ext)
	}
	candidate := base
	for n := 2; ; n++ {
		key := strings.ToLower(candidate)
		if used[key] == 0 {
			used[key] = 1
			return candidate
		}
		candidate = fmt.Sprintf("%s (%d)%s", stem, n, ext)
	}
}

// emitLibrary sends a library event to the users who may open the library, as
// LibraryController does with its checkCanAccessLibrary filter.
func (h *Handler) emitLibrary(ctx context.Context, lib AudiobookLibrary, event string, payload any) {
	h.emit(ctx, SocketAudience{Kind: SocketToLibrary, LibraryID: audiobookLibraryID(lib)}, event, payload)
}
