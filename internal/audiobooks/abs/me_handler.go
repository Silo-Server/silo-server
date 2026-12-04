package abs

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
)

// handleMe — GET /abs/api/me (and /api/me), real ABS
// MeController.getCurrentUser: the bearer's user object
// (User.toOldJSONForBrowser), the same one the login payload carries.
func (h *Handler) handleMe(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		unauthorized(w)
		return
	}
	writeJSON(w, http.StatusOK, h.userObject(r.Context(), a, "", h.resolveUserScope(r.Context(), a)))
}

// audiobookLibraryID returns the ABS-wire library ID string for an
// AudiobookLibrary. Numeric IDs are formatted as decimal strings; when
// the ID is 0 we fall back to the virtual constant.
func audiobookLibraryID(lib AudiobookLibrary) string {
	if lib.ID > 0 {
		return strconv.FormatInt(lib.ID, 10)
	}
	return VirtualLibraryID
}

// absLibraryIcon is the icon ABS gives a library by default.
const absLibraryIcon = "audiobookshelf"

// absLibrary is ABS Library.toOldJSON.
type absLibrary struct {
	ID              string             `json:"id"`
	Name            string             `json:"name"`
	Folders         []absLibraryDir    `json:"folders"`
	DisplayOrder    int                `json:"displayOrder"`
	Icon            string             `json:"icon"`
	MediaType       string             `json:"mediaType"`
	Provider        string             `json:"provider"`
	Settings        absLibrarySettings `json:"settings"`
	LastScan        *int64             `json:"lastScan"`
	LastScanVersion *string            `json:"lastScanVersion"`
	CreatedAt       int64              `json:"createdAt"`
	LastUpdate      int64              `json:"lastUpdate"`
}

// absLibraryDir is ABS LibraryFolder.toOldJSON.
type absLibraryDir struct {
	ID        string `json:"id"`
	FullPath  string `json:"fullPath"`
	LibraryID string `json:"libraryId"`
	AddedAt   int64  `json:"addedAt"`
}

// audiobookLibraryMap is ABS Library.toOldJSON, shared by /libraries, the
// library detail, and the login envelope, as a map so envelopes can embed
// it. Each folder is one of the library's folder paths with its stable row
// ID, the ID items name as their folderId.
func audiobookLibraryMap(lib AudiobookLibrary) map[string]any {
	out := absLibrary{
		ID:           audiobookLibraryID(lib),
		Name:         strings.TrimSpace(lib.Name),
		Folders:      make([]absLibraryDir, 0, len(lib.Folders)),
		DisplayOrder: max(lib.DisplayOrder, 1),
		Icon:         absLibraryIcon,
		MediaType:    LibraryMediaType,
		Provider:     absLibraryProvider,
		Settings:     audiobookLibrarySettings(lib),
	}
	if out.Name == "" {
		out.Name = VirtualLibraryName
	}
	if lib.CreatedAt != nil {
		out.CreatedAt = lib.CreatedAt.UnixMilli()
	}
	out.LastUpdate = out.CreatedAt
	if lib.LastScannedAt != nil {
		scanned := lib.LastScannedAt.UnixMilli()
		out.LastScan = &scanned
		// ABS records the version of the scan; a library never scanned has
		// none.
		version := ServerVersion
		out.LastScanVersion = &version
		out.LastUpdate = max(out.LastUpdate, scanned)
	}
	for _, f := range lib.Folders {
		out.Folders = append(out.Folders, absLibraryDir{
			ID: strconv.FormatInt(f.ID, 10), FullPath: f.Path, LibraryID: out.ID, AddedAt: out.CreatedAt,
		})
	}
	b, _ := json.Marshal(out)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	return m
}

// absLibrarySettings is the ABS library settings object.
type absLibrarySettings struct {
	CoverAspectRatio                   int      `json:"coverAspectRatio"`
	DisableWatcher                     bool     `json:"disableWatcher"`
	AutoScanCronExpression             *string  `json:"autoScanCronExpression"`
	SkipMatchingMediaWithAsin          bool     `json:"skipMatchingMediaWithAsin"`
	SkipMatchingMediaWithIsbn          bool     `json:"skipMatchingMediaWithIsbn"`
	AudiobooksOnly                     bool     `json:"audiobooksOnly"`
	EpubsAllowScriptedContent          bool     `json:"epubsAllowScriptedContent"`
	HideSingleBookSeries               bool     `json:"hideSingleBookSeries"`
	OnlyShowLaterBooksInContinueSeries bool     `json:"onlyShowLaterBooksInContinueSeries"`
	MetadataPrecedence                 []string `json:"metadataPrecedence"`
	MarkAsFinishedPercentComplete      *int     `json:"markAsFinishedPercentComplete"`
	MarkAsFinishedTimeRemaining        int      `json:"markAsFinishedTimeRemaining"`
}

// audiobookLibrarySettings is the library's ABS settings, truthful to Silo
// where Silo has the setting: the watcher follows the library's real-time
// monitoring switch, and metadata precedence lists what the scanner reads,
// lowest priority first (folder names, then audio tags). coverAspectRatio 1
// is square, the audiobook cover shape.
func audiobookLibrarySettings(lib AudiobookLibrary) absLibrarySettings {
	return absLibrarySettings{
		CoverAspectRatio:            1,
		DisableWatcher:              !lib.WatcherEnabled,
		MetadataPrecedence:          []string{"folderStructure", "audioMetatags"},
		MarkAsFinishedTimeRemaining: 10,
	}
}
