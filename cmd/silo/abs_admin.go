package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/adminjob"
	"github.com/Silo-Server/silo-server/internal/api"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/backup"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/librarykind"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/opslog"
	"github.com/Silo-Server/silo-server/internal/scantrigger"
	"github.com/Silo-Server/silo-server/internal/serversettings"
)

// Adapters from Silo's admin services to the Audiobookshelf listener's
// admin routes (abs.AdminServices). Each passes the request to the same
// service method the native admin API calls, so both surfaces validate and
// follow up alike; refusals become abs.AdminError with Silo's message.

// absActingAdminPolicy asks decide, the native admin routes' acting-admin
// decision, about an admin account acting as a profile, so an operator policy
// that limits admin powers (by client address, time, account) holds on the
// Audiobookshelf listener too. Nil applies the built-in rule alone.
func absActingAdminPolicy(decide apimw.ActingAdminDecider) abs.ActingAdminPolicy {
	if decide == nil {
		return nil
	}
	return func(ctx context.Context, userID, profileID string) (bool, error) {
		uid, err := strconv.Atoi(userID)
		if err != nil {
			return false, fmt.Errorf("abs acting admin policy: account id %q: %w", userID, err)
		}
		claims := &auth.Claims{UserID: uid, Role: models.RoleAdmin, TokenType: auth.TokenTypeAccess}
		if _, keyID, hasCred := abs.RequestCredential(ctx); hasCred && keyID != 0 {
			claims.TokenType = auth.TokenTypeAPIKey
			claims.APIKeyID = keyID
		}
		return decide(ctx, apimw.ActingAdminRequest{Claims: claims, ProfileID: profileID})
	}
}

// absAdminServices completes services with the router's admin handlers.
func absAdminServices(services abs.AdminServices, router api.AdminHandlers, settings serversettings.SettingsStore) abs.AdminServices {
	if router.Libraries != nil {
		services.Libraries = absLibraryAdmin{h: router.Libraries}
	}
	if router.Admin != nil {
		services.Metadata = absMetadataEditor{h: router.Admin}
		if settings != nil {
			services.Settings = absSettingsAdmin{store: settings, admin: router.Admin}
		}
	}
	if router.Email != nil {
		services.Email = absEmailSender{h: router.Email}
	}
	return services
}

// absAdminError carries a handler refusal's status and message, and marks a
// scan refused for a path that scans skip.
func absAdminError(err error) error {
	var apiErr *handlers.APIError
	if errors.As(err, &apiErr) {
		reqErr, ok := errors.AsType[*scantrigger.RequestError](err)
		ignored := ok && reqErr.Reason == scantrigger.ReasonPathIgnored
		return &abs.AdminError{Status: apiErr.Status, Message: apiErr.Message, Ignored: ignored}
	}
	return err
}

type absLibraryAdmin struct{ h *handlers.LibraryHandler }

func (a absLibraryAdmin) CreateLibrary(ctx context.Context, in abs.LibraryCreate) (int64, error) {
	watch := in.Watch
	view, err := a.h.CreateLibrary(ctx, handlers.LibraryCreateRequest{
		Paths: in.Paths, Type: librarykind.TypeBooks, BookFormats: []string{librarykind.FormatAudiobook}, Name: in.Name, RealtimeMonitoring: &watch,
	})
	if err != nil {
		return 0, absAdminError(err)
	}
	return int64(view.ID), nil
}

func (a absLibraryAdmin) UpdateLibrary(ctx context.Context, id int64, actorUserID int, in abs.LibraryUpdate) error {
	_, err := a.h.UpdateLibrary(ctx, int(id), actorUserID, handlers.LibraryUpdateRequest{
		Name: in.Name, Paths: in.Paths, RealtimeMonitoring: in.Watch,
	})
	return absAdminError(err)
}

func (a absLibraryAdmin) DeleteLibrary(ctx context.Context, id int64, actorUserID int) error {
	_, err := a.h.DeleteLibrary(ctx, int(id), actorUserID)
	return absAdminError(err)
}

func (a absLibraryAdmin) LibrarySlots(ctx context.Context) ([]abs.LibrarySlot, error) {
	views, err := a.h.ListLibraries(ctx)
	if err != nil {
		return nil, absAdminError(err)
	}
	out := make([]abs.LibrarySlot, 0, len(views))
	for _, v := range views {
		out = append(out, abs.LibrarySlot{ID: int64(v.ID), SortOrder: v.SortOrder})
	}
	return out, nil
}

func (a absLibraryAdmin) ReorderLibraries(ctx context.Context, slots []abs.LibrarySlot) error {
	entries := make([]catalog.FolderReorderEntry, 0, len(slots))
	for _, s := range slots {
		entries = append(entries, catalog.FolderReorderEntry{ID: int(s.ID), Position: s.SortOrder})
	}
	return absAdminError(a.h.ReorderLibraries(ctx, entries))
}

func (a absLibraryAdmin) ScanLibrary(ctx context.Context, id int64, scanPath string) error {
	if scanPath != "" {
		_, err := a.h.StartWatchedLibraryScan(ctx, int(id), scanPath, false)
		return absAdminError(err)
	}
	_, err := a.h.StartLibraryScan(ctx, new(int(id)), "")
	return absAdminError(err)
}

func (a absLibraryAdmin) ScanVanishedPath(ctx context.Context, id int64, scanPath string) error {
	_, err := a.h.StartWatchedLibraryScan(ctx, int(id), scanPath, true)
	return absAdminError(err)
}

func (a absLibraryAdmin) RefreshLibrary(ctx context.Context, id int64, actorUserID int) error {
	_, err := a.h.RefreshLibraryMetadata(ctx, int(id), actorUserID, adminjob.LibraryRefreshModeFull)
	return absAdminError(err)
}

// absSettingsAdmin reads stored settings and writes through the admin
// settings path (normalization, validation, change events).
type absSettingsAdmin struct {
	store serversettings.SettingsStore
	admin *handlers.AdminHandler
}

func (a absSettingsAdmin) ReadSettings(ctx context.Context, keys ...string) (map[string]string, error) {
	out := make(map[string]string, len(keys))
	for _, key := range keys {
		v, err := a.store.Get(ctx, key)
		if err != nil {
			return nil, err
		}
		out[key] = v
	}
	return out, nil
}

func (a absSettingsAdmin) WriteSettings(ctx context.Context, values map[string]string) error {
	_, err := a.admin.UpdateAdminSettings(ctx, values, nil)
	return absAdminError(err)
}

type absMetadataEditor struct{ h *handlers.AdminHandler }

func (a absMetadataEditor) SetGenres(ctx context.Context, contentID string, genres []string, locked []int) error {
	_, err := a.h.UpdateCatalogItemMetadata(ctx, contentID, handlers.UpdateItemMetadataRequest{Genres: &genres, LockedFields: &locked}, nil)
	return absAdminError(err)
}

func (a absMetadataEditor) SetNarrators(ctx context.Context, contentID string, narrators []string, locked []int) error {
	return absAdminError(a.h.ReplaceItemCredits(ctx, contentID, models.PersonKindNarrator, narrators, locked))
}

type absEmailSender struct{ h *handlers.EmailHandler }

func (a absEmailSender) SendTestEmail(ctx context.Context, to string) error {
	res, err := a.h.SendAdminTestEmail(ctx, to)
	switch {
	case errors.Is(err, handlers.ErrAdminEmailRecipient):
		return &abs.AdminError{Status: 400, Message: "Set a valid from address before sending a test email."}
	case err != nil:
		return absAdminError(err)
	case !res.OK:
		return &abs.AdminError{Status: 400, Message: res.Message}
	}
	return nil
}

// absDirectoryBrowser is Silo's admin folder browser, read to the end.
type absDirectoryBrowser struct{ h *handlers.FilesystemHandler }

// absMaxDirectories bounds one listing.
const absMaxDirectories = 10_000

func (a absDirectoryBrowser) ListDirectories(ctx context.Context, dir string) ([]string, error) {
	entries, err := a.h.ListSubdirectories(ctx, dir, absMaxDirectories)
	if err != nil {
		var apiErr *handlers.APIError
		if errors.As(err, &apiErr) && (apiErr.Status == 404 || apiErr.Status == 400) {
			return nil, abs.ErrNotFound
		}
		return nil, err
	}
	return entries, nil
}

// absBackupAdmin is Silo's backup service.
type absBackupAdmin struct{ svc *backup.Service }

func (a absBackupAdmin) ListBackups(ctx context.Context) (abs.BackupListing, error) {
	l, err := a.svc.List(ctx)
	if err != nil {
		return abs.BackupListing{}, err
	}
	out := abs.BackupListing{Location: l.Destination}
	for _, b := range l.Backups {
		failed := b.Status == backup.StatusIncomplete || b.Status == backup.StatusUnreadable
		out.Backups = append(out.Backups, abs.BackupSummary{
			ID: b.ID, CreatedAt: b.CreatedAt, SizeBytes: b.SizeBytes, Location: b.Location, Version: b.SiloVersion,
			Finished: b.Status != backup.StatusInProgress, Failed: failed,
		})
	}
	if len(l.Backups) > 0 {
		out.Location = path.Dir(strings.TrimSuffix(l.Backups[0].Location, "/"))
		if strings.HasPrefix(l.Backups[0].Location, "s3://") {
			out.Location = l.Backups[0].Location[:strings.LastIndex(strings.TrimSuffix(l.Backups[0].Location, "/"), "/")]
		}
	}
	if l.Active != nil && l.Active.Operation == backup.OperationBackup {
		out.Active = l.Active.BackupID
	}
	if l.LastRun != nil {
		out.LastRun = &abs.BackupRun{
			ID:        l.LastRun.ID,
			Succeeded: l.LastRun.Status == string(backup.StatusComplete) || l.LastRun.Status == string(backup.StatusCompleteWithWarnings),
		}
	}
	return out, nil
}

func (a absBackupAdmin) StartBackup(ctx context.Context) (string, error) {
	id, err := a.svc.StartManual(ctx)
	if errors.Is(err, backup.ErrBusy) {
		return "", &abs.AdminError{Status: 409, Message: "Another backup or restore is running."}
	}
	return id, err
}

func (a absBackupAdmin) DeleteBackup(ctx context.Context, id string) error {
	err := a.svc.Delete(ctx, id)
	switch {
	case errors.Is(err, backup.ErrNotFound):
		return abs.ErrNotFound
	case errors.Is(err, backup.ErrBackupInUse), errors.Is(err, backup.ErrBusy):
		return &abs.AdminError{Status: 409, Message: err.Error()}
	}
	return err
}

// absBackupLinkTTL is how long the links listing a backup's files stay
// valid; the download opens each file at once.
const absBackupLinkTTL = time.Minute

func (a absBackupAdmin) BackupObjects(ctx context.Context, id string) ([]string, error) {
	links, err := a.svc.DownloadLinks(ctx, id, backup.ScopeFull, absBackupLinkTTL)
	if errors.Is(err, backup.ErrNotFound) {
		return nil, abs.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(links))
	for _, l := range links {
		names = append(names, l.Name)
	}
	slices.Sort(names)
	return names, nil
}

func (a absBackupAdmin) OpenBackupObject(ctx context.Context, id, name string) (io.ReadCloser, error) {
	rc, _, err := a.svc.OpenObject(ctx, id, name)
	return rc, err
}

// absLogReader reads Silo's operational log newest first, a page at a
// time, and hands the entries back oldest first.
type absLogReader struct{ repo *opslog.Repo }

func (a absLogReader) RecentLogs(ctx context.Context, since time.Time, limit int) ([]abs.LogEntry, error) {
	var out []abs.LogEntry
	cursor := ""
	for len(out) < limit {
		res, err := a.repo.List(ctx, opslog.ListOptions{From: &since, Limit: min(200, limit-len(out)), Cursor: cursor})
		if err != nil {
			return nil, err
		}
		for _, e := range res.Entries {
			out = append(out, abs.LogEntry{Time: e.Timestamp, Level: e.Level, Component: e.Component, Message: e.Message})
		}
		if res.NextCursor == "" || len(res.Entries) == 0 {
			break
		}
		cursor = res.NextCursor
	}
	slices.Reverse(out)
	return out, nil
}
