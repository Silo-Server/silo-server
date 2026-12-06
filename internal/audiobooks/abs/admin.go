package abs

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
)

// AdminServices are the Silo services behind Audiobookshelf's admin routes
// (libraries, server settings, metadata clean-up, backups, email, logs).
// Each route answers 503 while the service it needs is nil. ABS's admin and
// root users are Silo's acting administrators (absActingAdmin).
type AdminServices struct {
	// Catalog reads and cleans the audiobook catalog for the admin routes.
	Catalog AdminCatalog
	// Libraries is Silo's library editor.
	Libraries LibraryAdmin
	// Settings reads and writes server settings through Silo's admin
	// settings path.
	Settings SettingsAdmin
	// Metadata is Silo's item metadata editor.
	Metadata MetadataEditor
	// Email sends Silo's admin test email.
	Email EmailSender
	// Directories is Silo's admin folder browser.
	Directories DirectoryBrowser
	// Backups is Silo's backup service.
	Backups BackupAdmin
	// Logs reads Silo's operational log.
	Logs LogReader
}

// SetAdmin wires the admin services. Call before serving requests.
func (h *Handler) SetAdmin(s AdminServices) {
	h.admin = s
}

// AdminError is a refusal from a Silo admin service: the status and the
// message the ABS route answers with.
type AdminError struct {
	Status  int
	Message string
	// Ignored marks a scan refused because scans skip the path, such as a
	// hidden file.
	Ignored bool
}

func (e *AdminError) Error() string { return e.Message }

// adminErrorStatus returns err's status when it is an AdminError.
func adminErrorStatus(err error) (int, string, bool) {
	var ae *AdminError
	if errors.As(err, &ae) {
		return ae.Status, ae.Message, true
	}
	return 0, "", false
}

// AdminCatalog is the audiobook catalog as the admin routes read and clean
// it.
type AdminCatalog interface {
	// ListBookGenres returns every genre of an audiobook in an audiobook
	// library, each once, in the order the books were added.
	ListBookGenres(ctx context.Context) ([]string, error)
	// BooksWithGenres returns the audiobooks in audiobook libraries that
	// carry any of genres (exact match).
	BooksWithGenres(ctx context.Context, genres []string) ([]BookFields, error)
	// BooksWithNarrator returns the library's audiobooks that credit a
	// narrator named name (exact match).
	BooksWithNarrator(ctx context.Context, libraryID int64, name string) ([]BookFields, error)
	// RemoveIssueBooks takes the library's books that have no present file
	// out of it (catalog rows only; files are never touched) and returns how
	// many it removed.
	RemoveIssueBooks(ctx context.Context, libraryID int64) (int, error)
	// ListActiveScans returns the accepted and running library scans.
	ListActiveScans(ctx context.Context) ([]ActiveScan, error)
}

// BookFields are the editable fields of one audiobook the admin routes
// rewrite.
type BookFields struct {
	ContentID string
	Genres    []string
	// Narrators are the narrator credits' names in credit order.
	Narrators []string
	// Locked are the item's admin field locks.
	Locked []int
}

// ActiveScan is one accepted or running library scan.
type ActiveScan struct {
	ID        string
	LibraryID int64
	StartedAt time.Time
}

// LibraryCreate is a new audiobook library.
type LibraryCreate struct {
	Name  string
	Paths []string
	// Watch is the library's real-time monitoring switch.
	Watch bool
}

// LibraryUpdate changes a library; nil members stay as they are.
type LibraryUpdate struct {
	Name  *string
	Paths *[]string
	Watch *bool
}

// LibrarySlot is a library's place in Silo's library order.
type LibrarySlot struct {
	ID        int64
	SortOrder int
}

// LibraryAdmin is Silo's library editor. Errors a caller should see carry
// an AdminError.
type LibraryAdmin interface {
	// CreateLibrary creates an audiobook library and queues its first scan.
	CreateLibrary(ctx context.Context, in LibraryCreate) (int64, error)
	UpdateLibrary(ctx context.Context, id int64, actorUserID int, in LibraryUpdate) error
	// DeleteLibrary disables the library at once and queues the removal of
	// its catalog rows. Files are never touched.
	DeleteLibrary(ctx context.Context, id int64, actorUserID int) error
	// LibrarySlots lists every library, of every type, with its sort order.
	LibrarySlots(ctx context.Context) ([]LibrarySlot, error)
	ReorderLibraries(ctx context.Context, slots []LibrarySlot) error
	// ScanLibrary queues a scan of the library, or of path inside it.
	ScanLibrary(ctx context.Context, id int64, path string) error
	// ScanVanishedPath reconciles a path reported as removed or renamed away.
	ScanVanishedPath(ctx context.Context, id int64, path string) error
	// RefreshLibrary queues a full metadata refresh: every book's tags are
	// read again and unmatched books are queued for provider matching.
	RefreshLibrary(ctx context.Context, id int64, actorUserID int) error
}

// SettingsAdmin reads stored server settings and writes them through Silo's
// validated admin settings path.
type SettingsAdmin interface {
	ReadSettings(ctx context.Context, keys ...string) (map[string]string, error)
	WriteSettings(ctx context.Context, values map[string]string) error
}

// MetadataEditor is Silo's item metadata editor. Each call replaces the
// item's field locks with locked.
type MetadataEditor interface {
	SetGenres(ctx context.Context, contentID string, genres []string, locked []int) error
	SetNarrators(ctx context.Context, contentID string, narrators []string, locked []int) error
}

// EmailSender sends Silo's admin test email. A failed send is an
// AdminError carrying Silo's message.
type EmailSender interface {
	SendTestEmail(ctx context.Context, to string) error
}

// DirectoryBrowser lists the directories directly inside an absolute path,
// by Silo's admin folder browser rules. It returns ErrNotFound when the path
// is not a directory.
type DirectoryBrowser interface {
	ListDirectories(ctx context.Context, path string) ([]string, error)
}

// BackupAdmin is Silo's backup service.
type BackupAdmin interface {
	ListBackups(ctx context.Context) (BackupListing, error)
	// StartBackup starts a backup and returns its ID. A backup or restore
	// already running is an AdminError.
	StartBackup(ctx context.Context) (string, error)
	// DeleteBackup returns ErrNotFound for an unknown backup.
	DeleteBackup(ctx context.Context, id string) error
	// BackupObjects names the stored files of a complete backup; ErrNotFound
	// when there is none with that ID.
	BackupObjects(ctx context.Context, id string) ([]string, error)
	OpenBackupObject(ctx context.Context, id, name string) (io.ReadCloser, error)
}

// BackupListing is the backup destination and its backups, newest first.
type BackupListing struct {
	// Location names the destination: a path on a local store, or an
	// s3://bucket URL.
	Location string
	Backups  []BackupSummary
	// Active is the ID of the backup being written now, on any server;
	// empty when none is.
	Active string
	// LastRun is the latest backup run's outcome, including one that
	// died; nil before the first.
	LastRun *BackupRun
}

// BackupRun is the outcome of one backup run.
type BackupRun struct {
	ID        string
	Succeeded bool
}

// BackupSummary is one backup.
type BackupSummary struct {
	ID        string
	CreatedAt time.Time
	SizeBytes int64
	// Location is the backup's folder.
	Location string
	// Version is the Silo version that wrote it; empty when unknown.
	Version string
	// Finished reports that the backup run ended; Failed that it did not
	// produce a usable backup.
	Finished bool
	Failed   bool
}

// LogReader reads Silo's operational log.
type LogReader interface {
	// RecentLogs returns up to limit entries logged since since, oldest
	// first, ending with the newest.
	RecentLogs(ctx context.Context, since time.Time, limit int) ([]LogEntry, error)
}

// LogEntry is one operational log line.
type LogEntry struct {
	Time      time.Time
	Level     string
	Component string
	Message   string
}

// requireABSAdmin answers refuse (ABS's 403, or 404 on the email routes)
// unless the caller is ABS's admin or root user, Silo's acting
// administrator, and 500 when that cannot be told.
func (h *Handler) requireABSAdmin(w http.ResponseWriter, r *http.Request, refuse int) (ctxAuth, bool) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		unauthorized(w)
		return ctxAuth{}, false
	}
	admin, err := h.absActingAdmin(r.Context(), a)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs admin check failed", "component", "audiobooks", "user", a.UserID, "path", r.URL.Path, "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return ctxAuth{}, false
	}
	if !admin {
		writeABSStatus(w, refuse)
		return ctxAuth{}, false
	}
	return a, true
}

// adminUnavailable answers 503 for a route whose Silo service is not wired
// on this server, and reports whether it did.
func adminUnavailable(w http.ResponseWriter, wired bool) bool {
	if wired {
		return false
	}
	writeABSStatus(w, http.StatusServiceUnavailable)
	return true
}

// writeAdminError answers err: an AdminError with its status and message, a
// missing record with 404, anything else with 500.
func writeAdminError(w http.ResponseWriter, r *http.Request, what string, err error) {
	if status, msg, ok := adminErrorStatus(err); ok {
		writeABSText(w, status, msg)
		return
	}
	if errors.Is(err, ErrNotFound) {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	slog.ErrorContext(r.Context(), "abs admin request failed", "component", "audiobooks", "op", what, "path", r.URL.Path, "err", err)
	writeABSStatus(w, http.StatusInternalServerError)
}

// actorUserID is the Silo account ID behind an ABS principal, which admin
// jobs record as their creator.
func actorUserID(a ctxAuth) int {
	id, _ := strconv.Atoi(a.UserID)
	return id
}

// msgMediaFilesReadOnly refuses a route that would change media files, which
// Silo never does (docs/non-goals.md).
const msgMediaFilesReadOnly = "Silo does not change media files"

// mountAdminRoutes registers the admin routes under prefix, behind
// bearerAuth.
func (h *Handler) mountAdminRoutes(r chi.Router, prefix string) {
	// Libraries.
	r.Post(prefix+"/libraries", h.handleCreateLibrary)
	r.Post(prefix+"/libraries/order", h.handleReorderLibraries)
	r.Patch(prefix+"/libraries/{libraryId}", h.handleUpdateLibrary)
	r.Delete(prefix+"/libraries/{libraryId}", h.handleDeleteLibrary)
	r.Post(prefix+"/libraries/{libraryId}/scan", h.handleScanLibrary)
	r.Get(prefix+"/libraries/{libraryId}/matchall", h.handleMatchAllLibrary)
	r.Delete(prefix+"/libraries/{libraryId}/issues", h.handleRemoveLibraryIssues)
	r.Patch(prefix+"/libraries/{libraryId}/narrators/{narratorId}", h.handleUpdateNarrator)
	r.Delete(prefix+"/libraries/{libraryId}/narrators/{narratorId}", h.handleRemoveNarrator)
	r.Get(prefix+"/libraries/{libraryId}/podcast-titles", h.handlePodcastTitles)
	r.Get(prefix+"/libraries/{libraryId}/opml", h.handleLibraryOPML)
	r.Post(prefix+"/libraries/{libraryId}/remove-metadata", h.handleRemoveMetadataFiles)
	libDownload := prefix + "/libraries/{libraryId}/download"
	r.Get(libDownload, observeABS(h.telemetry, http.MethodGet, libDownload, h.handleLibraryDownload))
	r.Head(libDownload, observeABS(h.telemetry, http.MethodHead, libDownload, h.handleLibraryDownload))
	// Tags and genres.
	r.Get(prefix+"/tags", h.handleListTags)
	r.Post(prefix+"/tags/rename", h.handleRenameTag)
	r.Delete(prefix+"/tags/{tag}", h.handleDeleteTag)
	r.Get(prefix+"/genres", h.handleListGenres)
	r.Post(prefix+"/genres/rename", h.handleRenameGenre)
	r.Delete(prefix+"/genres/{genre}", h.handleDeleteGenre)
	// Server.
	r.Patch(prefix+"/settings", h.handleUpdateServerSettings)
	r.Patch(prefix+"/sorting-prefixes", h.handleUpdateSortingPrefixes)
	r.Get(prefix+"/tasks", h.handleTasks)
	r.Get(prefix+"/filesystem", h.handleFilesystemPaths)
	r.Post(prefix+"/filesystem/pathexists", h.handlePathExists)
	r.Post(prefix+"/validate-cron", h.handleValidateCron)
	r.Get(prefix+"/logger-data", h.handleLoggerData)
	r.Post(prefix+"/cache/purge", h.handlePurgeCache)
	r.Post(prefix+"/cache/items/purge", h.handlePurgeCache)
	r.Post(prefix+"/watcher/update", h.handleWatcherUpdate)
	r.Post(prefix+"/tools/item/{id}/encode-m4b", h.handleToolsRefused)
	r.Delete(prefix+"/tools/item/{id}/encode-m4b", h.handleCancelEncode)
	r.Post(prefix+"/tools/item/{id}/embed-metadata", h.handleToolsRefused)
	r.Post(prefix+"/tools/batch/embed-metadata", h.handleBatchEmbedRefused)
	// Backups.
	r.Get(prefix+"/backups", h.handleListBackups)
	r.Post(prefix+"/backups", h.handleCreateBackup)
	r.Post(prefix+"/backups/upload", h.handleUploadBackup)
	r.Patch(prefix+"/backups/path", h.handleUpdateBackupPath)
	r.Delete(prefix+"/backups/{id}", h.handleDeleteBackup)
	r.Get(prefix+"/backups/{id}/download", h.handleDownloadBackup)
	r.Head(prefix+"/backups/{id}/download", h.handleDownloadBackup)
	r.Get(prefix+"/backups/{id}/apply", h.handleApplyBackup)
	// Notifications and email.
	r.Get(prefix+"/notifications", h.handleGetNotifications)
	r.Patch(prefix+"/notifications", h.handleUpdateNotificationSettings)
	r.Post(prefix+"/notifications", h.handleCreateNotification)
	r.Get(prefix+"/notificationdata", h.handleNotificationData)
	r.Get(prefix+"/notifications/test", h.handleTestNotifications)
	r.Patch(prefix+"/notifications/{id}", h.handleNotificationByID)
	r.Delete(prefix+"/notifications/{id}", h.handleNotificationByID)
	r.Get(prefix+"/notifications/{id}/test", h.handleNotificationByID)
	r.Get(prefix+"/emails/settings", h.handleGetEmailSettings)
	r.Patch(prefix+"/emails/settings", h.handleUpdateEmailSettings)
	r.Post(prefix+"/emails/test", h.handleTestEmail)
	r.Post(prefix+"/emails/ereader-devices", h.handleAdminEreaderDevices)
}
