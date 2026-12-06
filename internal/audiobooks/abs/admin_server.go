package abs

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/scanner"

	"github.com/go-chi/chi/v5"
)

// Server administration routes of MiscController, FileSystemController,
// CacheController and ToolsController.

// absPatchableServerSettings are ServerSettings.patchableSettingsKeys, the
// keys PATCH /api/settings applies; it ignores any other key.
var absPatchableServerSettings = []string{
	"scannerParseSubtitle", "scannerFindCovers", "scannerCoverProvider", "scannerPreferMatchedMetadata",
	"scannerDisableWatcher", "storeCoverWithItem", "storeMetadataWithItem", "allowIframe", "allowedOrigins",
	"backupSchedule", "backupsToKeep", "maxBackupSize", "logLevel", "homeBookshelfView", "bookshelfView",
	"dateFormat", "timeFormat", settingLanguage, "chromecastEnabled", "sortingIgnorePrefix",
}

// settingLanguage is ABS's server language setting.
const settingLanguage = "language"

// keyServerSettings is the server settings object in a response.
const keyServerSettings = "serverSettings"

// realtimeMonitoringKey is Silo's server-wide real-time library monitoring
// switch, ABS's scannerDisableWatcher inverted.
const realtimeMonitoringKey = "scanner.realtime_monitoring"

// handleUpdateServerSettings — PATCH /api/settings
// (MiscController.updateServerSettings). scannerDisableWatcher sets Silo's
// server-wide real-time library monitoring through Silo's admin settings
// path. Silo has no equivalent of the other ABS settings: they may be sent at
// the values the server reports, and a request that changes one is refused
// with 400, changing nothing.
func (h *Handler) handleUpdateServerSettings(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireABSAdmin(w, r, http.StatusForbidden); !ok {
		return
	}
	body, _, ok := readABSBody(w, r)
	if !ok {
		return
	}
	if v, sent := body["allowedOrigins"]; sent && jsTruthy(v) && !jsIsArray(v) {
		writeABSText(w, http.StatusBadRequest, "allowedOrigins must be an array")
		return
	}
	settings := h.serverSettings(r.Context())
	current := map[string]json.RawMessage{}
	b, _ := json.Marshal(settings)
	_ = json.Unmarshal(b, &current)
	var watch *bool
	for _, key := range absPatchableServerSettings {
		v, sent := body[key]
		if !sent || jsonEqual(v, current[key]) {
			continue
		}
		if key == "scannerDisableWatcher" && jsTypeOf(v) == jsTypeBoolean {
			on := !jsTruthy(v)
			watch = &on
			continue
		}
		writeABSText(w, http.StatusBadRequest, fmt.Sprintf("Silo cannot change the server setting %q", key))
		return
	}
	if watch != nil {
		if adminUnavailable(w, h.admin.Settings != nil) {
			return
		}
		if err := h.admin.Settings.WriteSettings(r.Context(), map[string]string{realtimeMonitoringKey: strconv.FormatBool(*watch)}); err != nil {
			writeAdminError(w, r, "update server settings", err)
			return
		}
		// Other replicas, and this one's live config, read the change when
		// its settings event arrives; the answer reports it already.
		settings.ScannerDisableWatcher = !*watch
	}
	writeJSON(w, http.StatusOK, map[string]any{keyServerSettings: settings})
}

// handleUpdateSortingPrefixes — PATCH /api/sorting-prefixes
// (MiscController.updateSortingPrefixes). Silo sorts with fixed prefixes,
// so only the prefixes the server reports are accepted.
func (h *Handler) handleUpdateSortingPrefixes(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireABSAdmin(w, r, http.StatusForbidden); !ok {
		return
	}
	body, _, ok := readABSBody(w, r)
	if !ok {
		return
	}
	var raw []json.RawMessage
	if !jsIsArray(body["sortingPrefixes"]) || json.Unmarshal(body["sortingPrefixes"], &raw) != nil || len(raw) == 0 {
		writeABSText(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	prefixes := []string{}
	for _, v := range raw {
		s, ok := jsString(v)
		if s = strings.ToLower(strings.TrimSpace(s)); ok && s != "" && !slices.Contains(prefixes, s) {
			prefixes = append(prefixes, s)
		}
	}
	if len(prefixes) == 0 {
		writeABSText(w, http.StatusBadRequest, "Invalid sortingPrefixes in request body")
		return
	}
	if !slices.Equal(prefixes, absSortingPrefixes) {
		writeABSText(w, http.StatusBadRequest, "Silo cannot change the sorting prefixes")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rowsUpdated": 0, keyServerSettings: h.serverSettings(r.Context())})
}

// absTask is ABS Task.toJSON.
type absTask struct {
	ID              string         `json:"id"`
	Action          string         `json:"action"`
	Data            map[string]any `json:"data"`
	Title           string         `json:"title"`
	TitleKey        *string        `json:"titleKey"`
	TitleSubs       []string       `json:"titleSubs"`
	Description     *string        `json:"description"`
	DescriptionKey  *string        `json:"descriptionKey"`
	DescriptionSubs []string       `json:"descriptionSubs"`
	Error           *string        `json:"error"`
	ErrorKey        *string        `json:"errorKey"`
	ErrorSubs       []string       `json:"errorSubs"`
	ShowSuccess     bool           `json:"showSuccess"`
	IsFailed        bool           `json:"isFailed"`
	IsFinished      bool           `json:"isFinished"`
	StartedAt       int64          `json:"startedAt"`
	FinishedAt      *int64         `json:"finishedAt"`
}

// handleTasks — GET /api/tasks (MiscController.getTasks): ABS lists the
// tasks still running. Silo's are its accepted and running scans of the
// audiobook libraries the caller may open (a metadata refresh scans too),
// each a library-scan task. Provider matching runs in Silo's scheduled
// enrichment and is not listed. ?include=queue adds the embed-metadata
// queue, always empty since Silo never writes tags into files.
func (h *Handler) handleTasks(w http.ResponseWriter, r *http.Request) {
	tasks, ok := h.scanTasks(w, r)
	if !ok {
		return
	}
	out := map[string]any{"tasks": tasks}
	if slices.Contains(strings.Split(r.URL.Query().Get("include"), ","), "queue") {
		out["queuedTaskData"] = map[string]any{"embedMetadata": []any{}}
	}
	writeJSON(w, http.StatusOK, out)
}

// scanTasks lists the running scans of the libraries the caller may open as
// ABS library-scan tasks. It writes the error and returns false on failure.
func (h *Handler) scanTasks(w http.ResponseWriter, r *http.Request) ([]absTask, bool) {
	tasks := []absTask{}
	if h.admin.Catalog == nil {
		return tasks, true
	}
	a, _ := absAuthFrom(r)
	access, ok := h.requireAccess(w, r, a)
	if !ok {
		return nil, false
	}
	libs, err := h.deps.MediaStore.ListAudiobookLibraries(r.Context(), access)
	if err != nil {
		writeAdminError(w, r, "list libraries", err)
		return nil, false
	}
	scans, err := h.admin.Catalog.ListActiveScans(r.Context())
	if err != nil {
		writeAdminError(w, r, "list scans", err)
		return nil, false
	}
	for _, s := range scans {
		i := slices.IndexFunc(libs, func(l AudiobookLibrary) bool { return l.ID == s.LibraryID })
		if i < 0 {
			continue
		}
		lib := libs[i]
		key := "MessageTaskScanningLibrary"
		tasks = append(tasks, absTask{
			ID:     s.ID,
			Action: "library-scan",
			Data: map[string]any{
				"libraryId": audiobookLibraryID(lib), "libraryName": lib.Name, "libraryMediaType": LibraryMediaType,
			},
			Title:       `Scanning "` + lib.Name + `" library`,
			TitleKey:    &key,
			TitleSubs:   []string{lib.Name},
			ShowSuccess: true,
			StartedAt:   s.StartedAt.UnixMilli(),
		})
	}
	return tasks, true
}

// handleFilesystemPaths — GET /api/filesystem?path=&level=
// (FileSystemController.getPaths): the directories directly inside path
// ("/" when absent), by Silo's admin folder browser rules, so it shows no
// more than Silo's own library editor does.
func (h *Handler) handleFilesystemPaths(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireABSAdmin(w, r, http.StatusForbidden); !ok || adminUnavailable(w, h.admin.Directories != nil) {
		return
	}
	q := r.URL.Query()
	dir := q.Get("path")
	if _, sent := q["path"]; sent && dir != "" && !filepath.IsAbs(dir) {
		writeABSText(w, http.StatusBadRequest, `Invalid "path" query string`)
		return
	}
	if dir == "" {
		dir = "/"
	}
	level := 0.0
	if n, ok := jsNumber(json.RawMessage(strconv.Quote(q.Get("level")))); ok {
		level = n
	}
	paths, err := h.admin.Directories.ListDirectories(r.Context(), dir)
	if errors.Is(err, ErrNotFound) {
		writeABSText(w, http.StatusBadRequest, `Invalid "path" query string`)
		return
	}
	if err != nil {
		writeAdminError(w, r, "browse folders", err)
		return
	}
	type directory struct {
		Path    string  `json:"path"`
		Dirname string  `json:"dirname"`
		Level   float64 `json:"level"`
	}
	dirs := make([]directory, 0, len(paths))
	for _, p := range paths {
		dirs = append(dirs, directory{Path: p, Dirname: path.Base(p), Level: level})
	}
	writeJSON(w, http.StatusOK, map[string]any{"posix": true, "directories": dirs})
}

// handlePathExists — POST /api/filesystem/pathexists
// (FileSystemController.checkPathExists) checks an upload destination. It
// answers 403 to everyone, administrators included: Silo takes no uploads
// into media folders.
func (h *Handler) handlePathExists(w http.ResponseWriter, _ *http.Request) {
	writeABSStatus(w, http.StatusForbidden)
}

// handleValidateCron — POST /api/validate-cron {expression}
// (MiscController.validateCronExpression), for any user.
func (h *Handler) handleValidateCron(w http.ResponseWriter, r *http.Request) {
	body, _, ok := readABSBody(w, r)
	if !ok {
		return
	}
	if !jsTruthy(body["expression"]) {
		writeABSStatus(w, http.StatusBadRequest)
		return
	}
	expr, isString := jsString(body["expression"])
	if !isString || !validABSCron(expr) {
		writeABSText(w, http.StatusBadRequest, "Invalid cron expression")
		return
	}
	writeABSOK(w)
}

// absLogLevels are ABS's log levels (constants.LogLevel).
var absLogLevels = map[string]int{"TRACE": 0, "DEBUG": 1, "INFO": 2, "WARN": 3, "ERROR": 4, "FATAL": 5}

// handleLoggerData — GET /api/logger-data (MiscController.getLoggerData):
// the day's log, at most its last 5000 lines, from Silo's operational log,
// which Silo's admin log viewer also shows. Times are UTC, the time zone
// the server settings report.
func (h *Handler) handleLoggerData(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireABSAdmin(w, r, http.StatusForbidden); !ok || adminUnavailable(w, h.admin.Logs != nil) {
		return
	}
	now := time.Now().UTC()
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	entries, err := h.admin.Logs.RecentLogs(r.Context(), day, 5000)
	if err != nil {
		writeAdminError(w, r, "read logs", err)
		return
	}
	type logLine struct {
		Timestamp string `json:"timestamp"`
		Source    string `json:"source"`
		Message   string `json:"message"`
		LevelName string `json:"levelName"`
		Level     int    `json:"level"`
	}
	out := make([]logLine, 0, len(entries))
	for _, e := range entries {
		name := strings.ToUpper(e.Level)
		if name == "WARNING" {
			name = "WARN"
		}
		level, known := absLogLevels[name]
		if !known {
			name, level = "INFO", absLogLevels["INFO"]
		}
		out = append(out, logLine{
			Timestamp: e.Time.UTC().Format("2006-01-02 15:04:05.000"),
			Source:    e.Component,
			Message:   e.Message,
			LevelName: name,
			Level:     level,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"currentDailyLogs": out})
}

// handlePurgeCache — POST /api/cache/purge and /api/cache/items/purge
// (CacheController): ABS clears its resized-cover and item caches. Silo
// keeps neither for this listener (covers are resized per request), so
// there is nothing to clear and it answers ABS's 200.
func (h *Handler) handlePurgeCache(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireABSAdmin(w, r, http.StatusForbidden); !ok {
		return
	}
	writeABSOK(w)
}

// handleWatcherUpdate — POST /api/watcher/update {libraryId, path, type,
// oldPath} (MiscController.updateWatchedPath): a file event from outside.
// Silo answers it as its real-time monitor would, with a scan of the path
// (both paths for a rename) in the library.
func (h *Handler) handleWatcherUpdate(w http.ResponseWriter, r *http.Request) {
	a, ok := h.requireABSAdmin(w, r, http.StatusForbidden)
	if !ok {
		return
	}
	body, _, ok := readABSBody(w, r)
	if !ok {
		return
	}
	if !jsTruthy(body["libraryId"]) || !jsTruthy(body["path"]) || !jsTruthy(body["type"]) {
		writeABSStatus(w, http.StatusBadRequest)
		return
	}
	type watcherScan struct {
		path     string
		vanished bool
	}
	var scans []watcherScan
	switch jsText(body["type"]) {
	case "add":
		scans = []watcherScan{{path: jsText(body["path"])}}
	case "unlink":
		scans = []watcherScan{{path: jsText(body["path"]), vanished: true}}
	case "rename":
		if !jsTruthy(body["oldPath"]) {
			writeABSStatus(w, http.StatusBadRequest)
			return
		}
		scans = []watcherScan{
			{path: jsText(body["oldPath"]), vanished: true},
			{path: jsText(body["path"])},
		}
	default:
		writeABSStatus(w, http.StatusBadRequest)
		return
	}
	if adminUnavailable(w, h.admin.Libraries != nil) {
		return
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
	id := jsText(body["libraryId"])
	i := slices.IndexFunc(libs, func(l AudiobookLibrary) bool { return audiobookLibraryID(l) == id })
	if i < 0 {
		writeABSStatus(w, http.StatusBadRequest)
		return
	}
	var firstErr error
	for _, s := range scans {
		if scanner.HiddenFile(s.path) && !isDir(s.path) {
			// Scans skip hidden files, such as the "._" file macOS writes
			// beside each copy, so its change needs no scan. A directory is
			// still scanned: a library root may start with a dot.
			continue
		}
		var err error
		if s.vanished {
			err = h.admin.Libraries.ScanVanishedPath(r.Context(), libs[i].ID, s.path)
		} else {
			err = h.admin.Libraries.ScanLibrary(r.Context(), libs[i].ID, s.path)
		}
		if !alreadyRunning(err) && firstErr == nil {
			firstErr = err
		}
	}
	if firstErr != nil {
		writeAdminError(w, r, "scan watched path", firstErr)
		return
	}
	writeABSOK(w)
}

// resolveToolsItem is ToolsController.middleware: administrators only
// (403), then the book (404).
func (h *Handler) resolveToolsItem(w http.ResponseWriter, r *http.Request) bool {
	a, ok := h.requireABSAdmin(w, r, http.StatusForbidden)
	if !ok {
		return false
	}
	access, ok := h.requireAccess(w, r, a)
	if !ok {
		return false
	}
	if item, err := h.deps.MediaStore.GetAudiobookByID(r.Context(), chi.URLParam(r, "id"), access); err != nil || item == nil {
		writeABSStatus(w, http.StatusNotFound)
		return false
	}
	return true
}

// handleToolsRefused — POST /api/tools/item/{id}/encode-m4b and
// /embed-metadata (ToolsController): both rewrite the book's audio files,
// which Silo never does (docs/non-goals.md); refused with 403.
func (h *Handler) handleToolsRefused(w http.ResponseWriter, r *http.Request) {
	if h.resolveToolsItem(w, r) {
		writeABSText(w, http.StatusForbidden, msgMediaFilesReadOnly)
	}
}

// handleCancelEncode — DELETE /api/tools/item/{id}/encode-m4b: no encode
// ever runs on Silo, so there is none to cancel (ABS's 404).
func (h *Handler) handleCancelEncode(w http.ResponseWriter, r *http.Request) {
	if h.resolveToolsItem(w, r) {
		writeABSStatus(w, http.StatusNotFound)
	}
}

// handleBatchEmbedRefused — POST /api/tools/batch/embed-metadata
// {libraryItemIds}: refused like the single-book embed.
func (h *Handler) handleBatchEmbedRefused(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireABSAdmin(w, r, http.StatusForbidden); !ok {
		return
	}
	body, _, ok := readABSBody(w, r)
	if !ok {
		return
	}
	var ids []json.RawMessage
	if json.Unmarshal(body["libraryItemIds"], &ids) != nil || len(ids) == 0 {
		writeABSText(w, http.StatusBadRequest, "Invalid request payload")
		return
	}
	writeABSText(w, http.StatusForbidden, msgMediaFilesReadOnly)
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}
