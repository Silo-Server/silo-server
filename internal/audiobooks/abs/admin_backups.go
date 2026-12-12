package abs

import (
	"archive/zip"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/httpstream"
)

// Backups (BackupController, admin only) on Silo's backup service. A Silo
// backup is a folder of files (database dump, artwork, restore set,
// manifest) at the configured backup destination, so the list, create,
// delete and download routes map onto it; download streams the folder as
// one uncompressed zip. Restoring is not offered here: Silo restores a full
// backup only with its offline `silo backup restore` command, and applies a
// selective restore through its own admin API after a preview. Apply and
// upload are refused with 400 and that explanation. The destination is
// Silo's backup setting, not a path this API can change.

// absBackup is ABS Backup.toJSON.
type absBackup struct {
	ID            string  `json:"id"`
	Key           *string `json:"key"`
	BackupDirPath string  `json:"backupDirPath"`
	DatePretty    string  `json:"datePretty"`
	FullPath      string  `json:"fullPath"`
	Path          string  `json:"path"`
	Filename      string  `json:"filename"`
	FileSize      int64   `json:"fileSize"`
	CreatedAt     int64   `json:"createdAt"`
	ServerVersion *string `json:"serverVersion"`
}

// keyBackups is the backup list in a response.
const keyBackups = "backups"

// msgBackupRestore refuses ABS's backup apply and upload.
const msgBackupRestore = "Silo does not restore backups through this API. Restore a full backup with the silo backup restore command, or a selective one from Silo's admin backups page."

// backupPollInterval is how often POST /api/backups checks on the backup it
// started, and backupCreateTimeout bounds how long it waits for completion.
var (
	backupPollInterval  = 2 * time.Second
	backupCreateTimeout = 30 * time.Minute
)

// absBackups lists the finished, usable backups as ABS Backup objects. The
// key, ABS's database format marker, is null: no Silo backup is an ABS
// database.
func absBackups(listing BackupListing) []absBackup {
	out := []absBackup{}
	for _, b := range listing.Backups {
		if !b.Finished || b.Failed {
			continue
		}
		filename := b.ID + ".zip"
		dir := b.Location
		if i := strings.LastIndex(strings.TrimSuffix(dir, "/"), "/"); i > 0 {
			dir = dir[:i]
		}
		e := absBackup{
			ID:            b.ID,
			BackupDirPath: dir,
			DatePretty:    b.CreatedAt.UTC().Format("Mon, Jan 2 2006 15:04"),
			FullPath:      b.Location,
			Path:          filepath.Join("backups", filename),
			Filename:      filename,
			FileSize:      b.SizeBytes,
			CreatedAt:     b.CreatedAt.UnixMilli(),
		}
		if b.Version != "" {
			e.ServerVersion = &b.Version
		}
		out = append(out, e)
	}
	return out
}

// adminBackups requires an administrator and the backup service.
func (h *Handler) adminBackups(w http.ResponseWriter, r *http.Request) bool {
	if _, ok := h.requireABSAdmin(w, r, http.StatusForbidden); !ok {
		return false
	}
	return !adminUnavailable(w, h.admin.Backups != nil)
}

// findBackup is BackupController.middleware's lookup of {id}: 404 when no
// usable backup has it.
func (h *Handler) findBackup(w http.ResponseWriter, r *http.Request) (BackupListing, bool) {
	listing, err := h.admin.Backups.ListBackups(r.Context())
	if err != nil {
		writeAdminError(w, r, "list backups", err)
		return BackupListing{}, false
	}
	id := chi.URLParam(r, "id")
	for _, b := range absBackups(listing) {
		if b.ID == id {
			return listing, true
		}
	}
	writeABSStatus(w, http.StatusNotFound)
	return BackupListing{}, false
}

// handleListBackups — GET /api/backups.
func (h *Handler) handleListBackups(w http.ResponseWriter, r *http.Request) {
	if !h.adminBackups(w, r) {
		return
	}
	listing, err := h.admin.Backups.ListBackups(r.Context())
	if err != nil {
		writeAdminError(w, r, "list backups", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		keyBackups:         absBackups(listing),
		"backupLocation":   listing.Location,
		"backupPathEnvSet": true, // set by Silo's backup settings, not here
	})
}

// handleCreateBackup — POST /api/backups: starts a Silo backup and, as ABS
// does, answers once it finished: the backups with the new one, or 500 when
// it failed or another backup or restore was running.
func (h *Handler) handleCreateBackup(w http.ResponseWriter, r *http.Request) {
	if !h.adminBackups(w, r) {
		return
	}
	ctx := r.Context()
	id, err := h.admin.Backups.StartBackup(ctx)
	if err != nil {
		if _, msg, ok := adminErrorStatus(err); ok {
			writeABSText(w, http.StatusInternalServerError, msg)
			return
		}
		writeAdminError(w, r, "start backup", err)
		return
	}
	pollCtx, cancel := context.WithTimeout(ctx, backupCreateTimeout)
	defer cancel()
	sawActive := false
	for {
		listing, err := h.admin.Backups.ListBackups(pollCtx)
		if err != nil {
			writeAdminError(w, r, "list backups", err)
			return
		}
		if listing.Active == id {
			sawActive = true
		} else if done, succeeded := backupRunOutcome(listing, id); done {
			if !succeeded {
				writeABSStatus(w, http.StatusInternalServerError)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{keyBackups: absBackups(listing)})
			return
		} else if sawActive {
			writeABSStatus(w, http.StatusInternalServerError)
			return
		}
		select {
		case <-pollCtx.Done():
			if ctx.Err() == nil {
				writeABSStatus(w, http.StatusGatewayTimeout)
			}
			return
		case <-time.After(backupPollInterval):
		}
	}
}

func backupRunOutcome(listing BackupListing, id string) (done, succeeded bool) {
	if listing.LastRun != nil && listing.LastRun.ID == id {
		return true, listing.LastRun.Succeeded
	}
	for _, b := range listing.Backups {
		if b.ID == id && b.Finished {
			return true, !b.Failed
		}
	}
	return false, false
}

// handleDeleteBackup — DELETE /api/backups/{id}: answers the backups left.
func (h *Handler) handleDeleteBackup(w http.ResponseWriter, r *http.Request) {
	if !h.adminBackups(w, r) {
		return
	}
	if _, ok := h.findBackup(w, r); !ok {
		return
	}
	if err := h.admin.Backups.DeleteBackup(r.Context(), chi.URLParam(r, "id")); err != nil {
		writeAdminError(w, r, "delete backup", err)
		return
	}
	listing, err := h.admin.Backups.ListBackups(r.Context())
	if err != nil {
		writeAdminError(w, r, "list backups", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{keyBackups: absBackups(listing)})
}

// handleDownloadBackup — GET /api/backups/{id}/download: the files of
// Silo's full backup download, the manifest among them, in one uncompressed
// zip, each as Silo's backup service opens it: an encrypted backup's files
// stay encrypted except its restore set, which the service decrypts.
func (h *Handler) handleDownloadBackup(w http.ResponseWriter, r *http.Request) {
	setABSMediaNoStore(w.Header(), absMediaCacheControl, "Authorization")
	if !h.adminBackups(w, r) {
		return
	}
	id := chi.URLParam(r, "id")
	names, err := h.admin.Backups.BackupObjects(r.Context(), id)
	if errors.Is(err, ErrNotFound) {
		writeABSStatus(w, http.StatusNotFound)
		return
	}
	if err != nil {
		writeAdminError(w, r, "open backup", err)
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", "attachment; filename="+id+".zip")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	zw := zip.NewWriter(httpstream.NewRollingDeadlineWriter(w))
	for _, name := range names {
		if err := addBackupObject(r, zw, h.admin.Backups, id, name); err != nil {
			slog.WarnContext(r.Context(), "abs backup download cut short", "component", "audiobooks", "backup", id, "err", err)
			return
		}
	}
	if err := zw.Close(); err != nil {
		slog.WarnContext(r.Context(), "abs backup download cut short", "component", "audiobooks", "backup", id, "err", err)
	}
}

func addBackupObject(r *http.Request, zw *zip.Writer, backups BackupAdmin, id, name string) error {
	src, err := backups.OpenBackupObject(r.Context(), id, name)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	dst, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store, Modified: time.Now()})
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, src)
	return err
}

// handleApplyBackup — GET /api/backups/{id}/apply: refused (see the file
// comment) once the backup is known to exist.
func (h *Handler) handleApplyBackup(w http.ResponseWriter, r *http.Request) {
	if !h.adminBackups(w, r) {
		return
	}
	if _, ok := h.findBackup(w, r); !ok {
		return
	}
	writeABSText(w, http.StatusBadRequest, msgBackupRestore)
}

// handleUploadBackup — POST /api/backups/upload: refused (see the file
// comment).
func (h *Handler) handleUploadBackup(w http.ResponseWriter, r *http.Request) {
	if !h.adminBackups(w, r) {
		return
	}
	writeABSText(w, http.StatusBadRequest, msgBackupRestore)
}

// handleUpdateBackupPath — PATCH /api/backups/path {path}: the destination
// is Silo's backup setting, so only the current location is accepted.
func (h *Handler) handleUpdateBackupPath(w http.ResponseWriter, r *http.Request) {
	if !h.adminBackups(w, r) {
		return
	}
	body, _, ok := readABSBody(w, r)
	if !ok {
		return
	}
	p, _ := jsString(body["path"])
	if strings.TrimSpace(p) == "" {
		writeABSText(w, http.StatusBadRequest, "Invalid request body. Must include path.")
		return
	}
	listing, err := h.admin.Backups.ListBackups(r.Context())
	if err != nil {
		writeAdminError(w, r, "list backups", err)
		return
	}
	if filepath.Clean(p) == filepath.Clean(listing.Location) || p == listing.Location {
		writeABSText(w, http.StatusOK, "Backup path unchanged")
		return
	}
	writeABSText(w, http.StatusBadRequest, "Silo keeps backups at the destination its backup settings name; change it there.")
}
