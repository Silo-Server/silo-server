package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/oklog/ulid/v2"

	"github.com/Silo-Server/silo-server/internal/adminjob"
	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/ctxerr"
	"github.com/Silo-Server/silo-server/internal/imageutil"
	"github.com/Silo-Server/silo-server/internal/librarykind"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/notifications"
	"github.com/Silo-Server/silo-server/internal/scantrigger"
	"github.com/Silo-Server/silo-server/internal/sections"
)

// Library-management seams: the business logic the v1 /libraries handlers
// and the v2 libraries operations share. Each method returns the view the v1
// handler writes verbatim and, on failure, an *APIError the v1 handler
// renders as {error, message} and the v2 listener maps onto a problem type.

// LibraryView is a library as an administrator sees it.
type LibraryView = libraryResponse

// LibraryCreateRequest is the create command's input.
type LibraryCreateRequest = createLibraryRequest

// LibraryUpdateRequest is the update command's input; nil members are unchanged.
type LibraryUpdateRequest = updateLibraryRequest

// LibraryMountCheckView is the result of a mount check.
type LibraryMountCheckView = libraryMountCheckResponse

// LibraryMountCheckRootView is one root's mount-check result.
type LibraryMountCheckRootView = libraryMountCheckRootResponse

// MetadataMatchQueueStatusView is one library's matcher queue counts.
type MetadataMatchQueueStatusView = libraryMetadataMatchQueueStatusResponse

// ChainLevelEntryView is one provider chain entry at a content level.
type ChainLevelEntryView = chainLevelEntry

// LibraryRootView is one scanned root inside a library.
type LibraryRootView = libraryRootResponse

// LibraryRootOverrideView is the operator override active on a root.
type LibraryRootOverrideView = rootOverride

// RootOverrideUpsertRequest is the set-override command's input.
type RootOverrideUpsertRequest = rootOverrideUpsertRequest

// RootOverrideDeleteRequest is the delete-override command's input.
type RootOverrideDeleteRequest = rootOverrideDeleteRequest

// SkippedRootView is one root the scanner skipped.
type SkippedRootView = librarySkippedRootResponse

// StaleMediaIDView is one stale provider identifier on a catalog item.
type StaleMediaIDView = staleMediaIDResponse

// UnmatchedItemView is one catalog item awaiting a metadata match.
type UnmatchedItemView = unmatchedItemResponse

// ListLibraries answers every library with its presigned poster URL.
func (h *LibraryHandler) ListLibraries(ctx context.Context) ([]LibraryView, error) {
	folders, err := h.folderRepo.List(ctx)
	if err != nil {
		if ctxerr.Abandoned(ctx, err) {
			// The client left; nothing failed, so there is nothing to log.
			return nil, err
		}
		slog.ErrorContext(ctx, "listing libraries", "component", "api", "error", err)
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to list libraries")
	}
	resp := make([]LibraryView, 0, len(folders))
	for _, f := range folders {
		resp = append(resp, h.toLibraryResponseWithPoster(ctx, f))
	}
	return resp, nil
}

// CreateLibrary creates a library, seeds its sections and provider chain,
// and queues its first scan.
func (h *LibraryHandler) CreateLibrary(ctx context.Context, req LibraryCreateRequest) (LibraryView, error) {
	if err := h.normalizeNewLibrary(&req); err != nil {
		return LibraryView{}, err
	}

	var entries []metadata.ChainEntry
	if req.Providers != nil {
		if h.ChainRepo == nil {
			return LibraryView{}, apiError(http.StatusServiceUnavailable, "unavailable", "Provider chain management is not configured")
		}
		entries = providerChainEntries(req.Providers)
	} else if h.ChainRepo != nil {
		entries = h.seedDefaultChain(ctx, metadata.ContentLevelsForLibraryType(req.Type, req.BookFormats))
	}
	folder, err := h.folderRepo.CreateWithSetup(ctx, catalog.CreateFolderInput{
		Paths:                    req.Paths,
		Type:                     req.Type,
		BookFormats:              req.BookFormats,
		Name:                     req.Name,
		MetadataLanguage:         req.MetadataLanguage,
		ChapterThumbnailsEnabled: req.ChapterThumbnailsEnabled,
		IntroDetectionEnabled:    req.IntroDetectionEnabled,
		TrailerKinds:             req.TrailerKinds,
		RealtimeMonitoring:       req.RealtimeMonitoring,
		TrickplayEnabled:         req.TrickplayEnabled,
		TrickplayGenerate:        req.TrickplayGenerate,
		BoxSetsEnabled:           req.BoxSetsEnabled,
		BoxSetMinMovies:          req.BoxSetMinMovies,
		BoxSetsInSearch:          req.BoxSetsInSearch,
	}, func(tx pgx.Tx, id int) error {
		if len(entries) == 0 {
			return nil
		}
		return metadata.SetChainTx(ctx, tx, id, entries)
	})
	if err != nil {
		if errors.Is(err, catalog.ErrDuplicatePath) {
			return LibraryView{}, apiError(http.StatusConflict, "conflict", "A library with this path already exists")
		}
		slog.ErrorContext(ctx, "creating library", "component", "api", "error", err)
		return LibraryView{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to create library")
	}
	h.afterLibraryCreated(ctx, folder)
	return h.toLibraryResponseWithPoster(ctx, folder), nil
}

// LibraryRestored runs the library editor's follow-ups for a library a
// backup restore created and committed: real-time monitoring, seek
// previews, box sets, default sections, the provider chain, and the first
// scan. It returns an error when any of them failed, so the restore keeps
// its follow-up row and runs them again; every step is safe to repeat.
// Sections are seeded only where none exist, and a provider chain already
// set is left alone.
func (h *LibraryHandler) LibraryRestored(ctx context.Context, id int) error {
	folder, err := h.folderRepo.GetByID(ctx, id)
	if err != nil {
		return err
	}
	return h.setUpNewLibrary(ctx, folder)
}

// LibrarySectionsRestored seeds a restored library's default and home
// sections where none exist. A restore runs it after it wrote the saved
// sections it carries, so a default renamed before the backup is not
// seeded again beside it.
func (h *LibraryHandler) LibrarySectionsRestored(ctx context.Context, id int) error {
	folder, err := h.folderRepo.GetByID(ctx, id)
	if err != nil {
		return err
	}
	return errors.Join(h.seedSections(ctx, folder)...)
}

// afterLibraryCreated is the work that follows a new library in the editor,
// as it always was: each step is best effort and its failure is logged. A
// restore uses setUpNewLibrary instead, which returns failures so they are
// retried.
func (h *LibraryHandler) afterLibraryCreated(ctx context.Context, folder *models.MediaFolder) {
	h.pokeRealtimeMonitor()
	if folder.TrickplayEnabled {
		h.reconcileTrickplay()
	}
	if folder.BoxSetsEnabled {
		h.syncBoxSets()
	}

	// Seed default sections for the new library.
	if h.SectionRepo != nil {
		if seedErr := h.SectionRepo.SeedDefaults(ctx, "library", &folder.ID, sections.DefaultLibrarySectionsForType(&folder.ID, folder.Type, folder.BookFormats)); seedErr != nil {
			slog.WarnContext(ctx, "seed default sections for new library", "component", "api", "library_id", folder.ID, "error", seedErr)
		}
		if folder.HasAudiobooks() {
			if _, seedErr := h.SectionRepo.EnsureHomeContinueListeningSection(ctx); seedErr != nil {
				slog.WarnContext(ctx, "ensure home continue listening section", "component", "api", "library_id", folder.ID, "error", seedErr)
			}
		}
		if _, seedErr := h.SectionRepo.CreateGeneratedHomeLibraryRecentSections(ctx, folder.ID, folder.Name, folder.Type); seedErr != nil {
			slog.WarnContext(ctx, "seed generated home sections for new library", "component", "api", "library_id", folder.ID, "error", seedErr)
		}
	}

	// Kick off an initial scan so content appears immediately.
	_ = h.queueInitialScan(ctx, folder) // logged; the editor treats it as best effort
}

// queueInitialScan queues a new library's first scan, or runs it here when
// this node has no scan queue.
func (h *LibraryHandler) queueInitialScan(ctx context.Context, folder *models.MediaFolder) error {
	if h.ScanQueue != nil {
		if _, err := h.ScanQueue.EnqueueLibraryScan(ctx, folder.ID, "library_created"); err != nil {
			slog.WarnContext(ctx, "queue initial library scan failed", "component", "api", "library_id", folder.ID, "error", err)
			return fmt.Errorf("queue initial library scan: %w", err)
		}
		return nil
	}
	initialScanID := ulid.Make().String()
	h.recordAcceptedScan(initialScanID, &scantrigger.Target{
		Folder:  folder,
		Mode:    scantrigger.ModeLibrary,
		Trigger: "library_created",
	})
	h.runFolderScanAsync(initialScanID, folder, "library_created")
	return nil
}

// setUpNewLibrary runs every step that follows a restored library but its
// sections (LibrarySectionsRestored) and returns the steps that failed,
// joined. A failed step does not stop the others. A provider chain already
// set is left alone.
func (h *LibraryHandler) setUpNewLibrary(ctx context.Context, folder *models.MediaFolder) error {
	var errs []error
	h.pokeRealtimeMonitor()
	if folder.TrickplayEnabled {
		h.reconcileTrickplay()
	}
	if folder.BoxSetsEnabled {
		h.syncBoxSets()
	}

	if err := h.seedChain(ctx, folder); err != nil {
		errs = append(errs, err)
	}
	if err := h.queueInitialScan(ctx, folder); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// seedSections seeds a restored library's default and home sections where
// none exist, returning the steps that failed.
func (h *LibraryHandler) seedSections(ctx context.Context, folder *models.MediaFolder) []error {
	if h.SectionRepo == nil {
		return nil
	}
	if err := h.SectionRepo.SeedNewLibrarySections(ctx, folder.ID, folder.Name, folder.Type, folder.BookFormats); err != nil {
		return []error{err}
	}
	return nil
}

// seedChain sets a restored library's default provider chain, unless a
// chain is already set.
func (h *LibraryHandler) seedChain(ctx context.Context, folder *models.MediaFolder) error {
	if h.ChainRepo == nil {
		return nil
	}
	existing, err := h.ChainRepo.GetAllChainEntries(ctx, folder.ID)
	if err != nil {
		return fmt.Errorf("read provider chain: %w", err)
	}
	if len(existing) > 0 {
		return nil
	}
	entries, err := h.defaultChain(ctx, metadata.ContentLevelsForLibraryType(folder.Type, folder.BookFormats))
	if err != nil {
		return fmt.Errorf("build default provider chain: %w", err)
	}
	if len(entries) == 0 {
		return nil
	}
	if err := h.ChainRepo.SetChain(ctx, folder.ID, entries); err != nil {
		return fmt.Errorf("seed default chain: %w", err)
	}
	return nil
}

// UpdateLibrary applies a partial update and triggers the follow-up work a
// changed name, language or path set implies. userID attributes the
// language-change refresh job.
func (h *LibraryHandler) UpdateLibrary(ctx context.Context, id, userID int, req LibraryUpdateRequest) (LibraryView, error) {
	if req.Paths != nil {
		paths, err := normalizeLibraryPaths(*req.Paths)
		if err != nil {
			return LibraryView{}, err
		}
		req.Paths = &paths
	}
	if req.MetadataLanguage != nil && *req.MetadataLanguage != "" && !validMetadataLanguages[*req.MetadataLanguage] {
		return LibraryView{}, fieldError("metadata_language", "Invalid metadata_language; must be a valid ISO 639-1 code")
	}
	if req.ChapterThumbnailsEnabled != nil && *req.ChapterThumbnailsEnabled && h.ArtworkStore == nil {
		return LibraryView{}, fieldError("chapter_thumbnails_enabled", "Chapter thumbnails require configured artwork storage")
	}
	if req.EpisodeOrderProvider != nil && !models.ValidEpisodeOrderProvider(*req.EpisodeOrderProvider) {
		return LibraryView{}, fieldError("episode_order_provider", "Invalid episode_order_provider; must be tvdb, tmdb or empty")
	}
	if req.TrickplayEnabled != nil && *req.TrickplayEnabled && h.ArtworkStore == nil {
		return LibraryView{}, fieldError("trickplay_enabled", "Seek previews require configured artwork storage")
	}

	// Fetch the folder before updating so we can detect path changes.
	oldFolder, err := h.folderRepo.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, catalog.ErrFolderNotFound) {
			return LibraryView{}, apiError(http.StatusNotFound, "not_found", "Library not found")
		}
		slog.ErrorContext(ctx, "fetching library for update", "component", "api", "error", err)
		return LibraryView{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to fetch library")
	}

	if req.EpisodeOrderProvider != nil && *req.EpisodeOrderProvider != oldFolder.EpisodeOrderProvider {
		if err := h.requireNoLibraryRefresh(ctx, id); err != nil {
			return LibraryView{}, err
		}
	}

	if err := normalizeBookUpdate(oldFolder, &req); err != nil {
		return LibraryView{}, err
	}
	libraryType := oldFolder.Type
	if req.Type != nil {
		libraryType = *req.Type
	}
	if err := validateBoxSetUpdate(libraryType, oldFolder.BoxSetsEnabled, &req); err != nil {
		return LibraryView{}, err
	}

	enabledChanged, err := h.folderRepo.Update(ctx, id, catalog.UpdateFolderInput{
		Paths:                    req.Paths,
		Type:                     req.Type,
		BookFormats:              req.BookFormats,
		Name:                     req.Name,
		Enabled:                  req.Enabled,
		MetadataLanguage:         req.MetadataLanguage,
		AutoTranslateMetadata:    req.AutoTranslateMetadata,
		ChapterThumbnailsEnabled: req.ChapterThumbnailsEnabled,
		IntroDetectionEnabled:    req.IntroDetectionEnabled,
		TrailerKinds:             req.TrailerKinds,
		RealtimeMonitoring:       req.RealtimeMonitoring,
		TrickplayEnabled:         req.TrickplayEnabled,
		TrickplayGenerate:        req.TrickplayGenerate,
		BoxSetsEnabled:           req.BoxSetsEnabled,
		BoxSetMinMovies:          req.BoxSetMinMovies,
		BoxSetsInSearch:          req.BoxSetsInSearch,
		EpisodeOrderProvider:     req.EpisodeOrderProvider,
	})
	if err != nil {
		if errors.Is(err, catalog.ErrFolderNotFound) {
			return LibraryView{}, apiError(http.StatusNotFound, "not_found", "Library not found")
		}
		if errors.Is(err, catalog.ErrDuplicatePath) {
			return LibraryView{}, apiError(http.StatusConflict, "conflict", "A library with this path already exists")
		}
		if catalog.IsLibraryCombining(err) {
			return LibraryView{}, errLibraryCombining
		}
		if errors.Is(err, catalog.ErrBooksTypeNeedsEmptyFolder) {
			return LibraryView{}, &APIError{Status: http.StatusConflict, Code: policyErrorConflict, Field: "type",
				Message: "A library that holds files cannot change to or from the books type; create a new library instead"}
		}
		slog.ErrorContext(ctx, "updating library", "component", "api", "error", err)
		return LibraryView{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to update library")
	}
	// Publish before the read below: a failed read still answers 500, and a
	// retry would find nothing left to change.
	if enabledChanged {
		h.publishLibraryEnabledChanged(ctx, id, *req.Enabled)
	}
	h.pokeRealtimeMonitor()
	if req.affectsTrickplay() {
		h.reconcileTrickplay()
	}

	// Fetch the updated folder to return it.
	folder, err := h.folderRepo.GetByID(ctx, id)
	if err != nil {
		slog.ErrorContext(ctx, "fetching updated library", "component", "api", "error", err)
		return LibraryView{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to fetch updated library")
	}
	if folder.BoxSetsEnabled && (!oldFolder.BoxSetsEnabled || req.Paths != nil || req.Enabled != nil) {
		h.syncBoxSets()
	}

	if h.SectionRepo != nil && oldFolder.Name != folder.Name {
		if syncErr := h.SectionRepo.SyncGeneratedHomeLibraryRecentTitles(ctx, id, oldFolder.Name, folder.Name); syncErr != nil {
			slog.WarnContext(ctx, "sync generated home section titles", "component", "api", "library_id", id, "error", syncErr)
		}
	}

	formatAdded := h.afterBookFormatsChanged(ctx, oldFolder, folder)

	// Re-fetch metadata when the library's metadata language changed, so
	// existing items adopt the new language instead of keeping the one
	// stamped at first match. Quick mode suffices: the refresh item lister
	// includes complete-but-language-mismatched items.
	languageChanged := !strings.EqualFold(strings.TrimSpace(oldFolder.MetadataLanguage), strings.TrimSpace(folder.MetadataLanguage))
	if languageChanged {
		h.wakeMetadataMatcher(ctx, folder.ID)
	}
	// A new episode order renumbers the library's shows, which a full
	// refresh does as it fetches each show's episodes.
	if h.JobRepo != nil && oldFolder.EpisodeOrderProvider != folder.EpisodeOrderProvider {
		if err := h.queueSettingsRefresh(ctx, userID, folder, adminjob.LibraryRefreshModeFull,
			"Queued metadata refresh after episode order change"); err != nil {
			slog.WarnContext(ctx, "queue episode-order metadata refresh failed", "component", "api", "library_id", folder.ID, "error", err)
		}
	} else if h.JobRepo != nil && languageChanged {
		if err := h.queueSettingsRefresh(ctx, userID, folder, adminjob.LibraryRefreshModeQuick,
			"Queued metadata refresh after library language change"); err != nil {
			slog.WarnContext(ctx, "queue language-change metadata refresh failed", "component", "api", "library_id", folder.ID, "error", err)
		}
	}

	// Rescan when paths have changed (folders added or removed), and when a
	// books library gained a format whose files no scan has looked for.
	if req.Paths != nil && !slices.Equal(oldFolder.Paths, *req.Paths) {
		h.queueUpdateScan(ctx, folder, "library_paths_changed")
	} else if formatAdded && folder.Enabled {
		h.queueUpdateScan(ctx, folder, "library_formats_changed")
	}

	return h.toLibraryResponseWithPoster(ctx, folder), nil
}

// queueUpdateScan queues the scan a changed library setting needs, or runs it
// here when this node has no scan queue.
func (h *LibraryHandler) queueUpdateScan(ctx context.Context, folder *models.MediaFolder, trigger string) {
	if h.ScanQueue != nil {
		if _, err := h.ScanQueue.EnqueueLibraryScan(ctx, folder.ID, trigger); err != nil {
			slog.WarnContext(ctx, "queue library update scan failed", "component", "api", "library_id", folder.ID, "trigger", trigger, "error", err)
		}
		return
	}
	scanID := ulid.Make().String()
	h.recordAcceptedScan(scanID, &scantrigger.Target{Folder: folder, Mode: scantrigger.ModeLibrary, Trigger: trigger})
	h.runFolderScanAsync(scanID, folder, trigger)
}

// normalizeBookFormats checks a library's type and book formats together. The
// types that books replaced are refused by name, so an old client learns what
// to send instead.
func normalizeBookFormats(libraryType string, formats []string) (string, []string, error) {
	if format, ok := librarykind.RetiredBookFormat(libraryType); ok {
		return "", nil, fieldError("type", fmt.Sprintf(`Library type %q was replaced; use type "books" with book_formats ["%s"]`, strings.TrimSpace(libraryType), format))
	}
	if !librarykind.IsBooks(libraryType) {
		if formats != nil {
			return "", nil, fieldError("book_formats", "book_formats applies only to books libraries")
		}
		return libraryType, nil, nil
	}
	if formats == nil {
		return librarykind.TypeBooks, librarykind.AllFormats(), nil
	}
	normalized, ok := librarykind.NormalizeFormats(formats)
	if !ok {
		return "", nil, fieldError("book_formats", "book_formats must name audiobook, ebook or both")
	}
	return librarykind.TypeBooks, normalized, nil
}

// normalizeBookUpdate validates and normalizes the type and formats of a
// library update. A library that becomes a books library without naming
// formats holds both, as a new one does, whatever it held before.
func normalizeBookUpdate(folder *models.MediaFolder, req *LibraryUpdateRequest) error {
	if req.Type == nil && req.BookFormats == nil {
		return nil
	}
	libraryType := folder.Type
	if req.Type != nil {
		libraryType = *req.Type
	}
	var formats []string
	if req.BookFormats != nil {
		formats = append([]string{}, *req.BookFormats...)
	}
	libraryType, formats, err := normalizeBookFormats(libraryType, formats)
	if err != nil {
		return err
	}
	if req.Type != nil {
		req.Type = &libraryType
	}
	becomesBooks := librarykind.IsBooks(libraryType) && !librarykind.IsBooks(folder.Type)
	if req.BookFormats != nil || becomesBooks {
		req.BookFormats = &formats
	}
	return nil
}

// afterBookFormatsChanged finishes a change of a books library's formats: the
// catalog already shows and hides the books, so caches and clients are told,
// and a format switched on gets the provider chain and Home row a new library
// gets. It reports whether a format was switched on.
func (h *LibraryHandler) afterBookFormatsChanged(ctx context.Context, before, after *models.MediaFolder) (added bool) {
	was, is := bookFormatsOf(before), bookFormatsOf(after)
	if slices.Equal(was, is) {
		return false
	}
	var levels []string
	for _, format := range is {
		if !slices.Contains(was, format) {
			levels = append(levels, format)
		}
	}
	if len(levels) > 0 && h.ChainRepo != nil {
		if err := h.seedMissingChainLevels(ctx, after.ID, levels); err != nil {
			slog.WarnContext(ctx, "seed provider chain for a new book format", "component", "api", "library_id", after.ID, "error", err)
		}
	}
	if slices.Contains(levels, librarykind.FormatAudiobook) && h.SectionRepo != nil {
		if _, err := h.SectionRepo.EnsureHomeContinueListeningSection(ctx); err != nil {
			slog.WarnContext(ctx, "ensure home continue listening section", "component", "api", "library_id", after.ID, "error", err)
		}
	}
	h.publishBookFormatsChanged(ctx, after.ID)
	if h.BookWorks != nil {
		go h.refreshBooksOfChangedFormats(h.appCtx, after.ID)
	}
	return len(levels) > 0
}

// refreshBooksOfChangedFormats gives each book that lost or regained an edition
// the text and cover of the best one it shows now. In a large library this
// takes minutes, so it runs beside the request. What a stopping server leaves,
// the next scan does.
func (h *LibraryHandler) refreshBooksOfChangedFormats(ctx context.Context, libraryID int) {
	if err := h.BookWorks.RefreshPending(ctx); err != nil {
		slog.WarnContext(ctx, "refreshing books after a format change failed", "component", "api", "library_id", libraryID, "error", err)
	}
	h.publishBookFormatsChanged(ctx, libraryID)
}

func (h *LibraryHandler) publishBookFormatsChanged(ctx context.Context, libraryID int) {
	if h.EventBus != nil {
		if err := h.EventBus.Publish(ctx, cache.ChannelCatalog, cache.Event{Type: cache.EventScanComplete, Payload: strconv.Itoa(libraryID)}); err != nil {
			slog.WarnContext(ctx, "publish book format change", "component", "api", "library_id", libraryID, "error", err)
		}
	}
	if h.RealtimeHub != nil {
		if err := h.RealtimeHub.PublishCatalogLibraryChanged(ctx, notifications.LibraryChangeEvent{LibraryID: libraryID, Reason: "book_formats_changed"}); err != nil {
			slog.WarnContext(ctx, "publish book format change to clients", "component", "api", "library_id", libraryID, "error", err)
		}
	}
}

// seedMissingChainLevels gives content levels without a provider chain their
// default one. A chain kept from when the format was last on stays.
func (h *LibraryHandler) seedMissingChainLevels(ctx context.Context, libraryID int, levels []string) error {
	existing, err := h.ChainRepo.GetAllChainEntries(ctx, libraryID)
	if err != nil {
		return fmt.Errorf("read provider chain: %w", err)
	}
	missing := levelsWithoutChain(existing, levels)
	if len(missing) == 0 {
		return nil
	}
	if err := h.ChainRepo.SetChain(ctx, libraryID, append(existing, h.seedDefaultChain(ctx, missing)...)); err != nil {
		return fmt.Errorf("save provider chain: %w", err)
	}
	if h.chainCacheInvalidator != nil {
		h.chainCacheInvalidator.InvalidateChainCache()
	}
	return nil
}

func levelsWithoutChain(chain []metadata.ChainEntry, levels []string) []string {
	return slices.DeleteFunc(slices.Clone(levels), func(level string) bool {
		return slices.ContainsFunc(chain, func(entry metadata.ChainEntry) bool { return entry.ContentLevel == level })
	})
}

// publishLibraryEnabledChanged tells administrator catalog subscribers that turning the
// library on or off changed which items the admin listing returns.
func (h *LibraryHandler) publishLibraryEnabledChanged(ctx context.Context, libraryID int, enabled bool) {
	if h.RealtimeHub == nil {
		return
	}
	reason := "library_disabled"
	if enabled {
		reason = "library_enabled"
	}
	if err := h.RealtimeHub.PublishCatalogLibraryChanged(ctx, notifications.LibraryChangeEvent{
		LibraryID: libraryID,
		Reason:    reason,
		// The listing this tells mirrors to re-read is administrator-only.
		AdminOnly: true,
	}); err != nil {
		slog.WarnContext(ctx, "publish library enabled change", "component", "api", "library_id", libraryID, "error", err)
	}
}

// requireNoLibraryRefresh refuses a new episode order while a metadata
// refresh of the library is queued or running: that refresh may already have
// passed some shows, which would keep the old numbering with no full refresh
// able to queue behind it.
func (h *LibraryHandler) requireNoLibraryRefresh(ctx context.Context, libraryID int) error {
	lookup, ok := h.JobRepo.(interface {
		GetActiveLibraryRefreshByLibraryID(context.Context, int) (*models.AdminJob, error)
	})
	if !ok {
		return nil
	}
	job, err := lookup.GetActiveLibraryRefreshByLibraryID(ctx, libraryID)
	switch {
	case err == nil && job != nil:
		return &APIError{Status: http.StatusConflict, Code: policyErrorConflict,
			Message: "A metadata refresh of this library is running; change its episode order when it finishes",
			cause:   &adminjob.ActiveJobConflictError{Job: job}}
	case err != nil && !errors.Is(err, adminjob.ErrJobNotFound):
		slog.ErrorContext(ctx, "checking for a running library refresh", "component", "api", "library_id", libraryID, "error", err)
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to check the library's metadata refresh")
	}
	return nil
}

// queueSettingsRefresh queues a metadata refresh of folder in mode after a
// library setting changed and announces the job. A refresh already running
// for the library covers the change, so that conflict is not an error; the
// caller logs other failures, which do not fail the update.
func (h *LibraryHandler) queueSettingsRefresh(ctx context.Context, userID int, folder *models.MediaFolder, mode adminjob.LibraryRefreshMode, reason string) error {
	job, err := h.JobRepo.CreateLibraryRefresh(ctx, userID, adminjob.LibraryRefreshRequest{
		LibraryID:   folder.ID,
		LibraryName: folder.Name,
		Mode:        mode,
	}, reason)
	if err != nil {
		var conflict *adminjob.ActiveJobConflictError
		if errors.As(err, &conflict) {
			return nil
		}
		return err
	}
	publishEventJob(ctx, h.EventsHub, "job.created", job)
	return nil
}

// DeleteLibrary disables the library, queues its deletion job and cancels
// its scans. A deletion already queued or running is a 409 *APIError whose
// cause is the *adminjob.ActiveJobConflictError naming that job.
func (h *LibraryHandler) DeleteLibrary(ctx context.Context, id, userID int) (*models.AdminJob, error) {
	if h.JobRepo == nil {
		return nil, apiError(http.StatusServiceUnavailable, "unavailable", "Library delete jobs are not configured")
	}

	folder, err := h.folderRepo.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, catalog.ErrFolderNotFound) {
			return nil, apiError(http.StatusNotFound, "not_found", "Library not found")
		}
		slog.ErrorContext(ctx, "fetching library before delete", "component", "api", "library_id", id, "error", err)
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to load library")
	}

	creator, ok := h.JobRepo.(interface {
		CreateLibraryDeletion(context.Context, int, adminjob.DeleteLibraryRequest) (*models.AdminJob, error)
	})
	if !ok {
		return nil, apiError(http.StatusServiceUnavailable, "unavailable", "Atomic library deletion is not configured")
	}
	job, err := creator.CreateLibraryDeletion(ctx, userID, adminjob.DeleteLibraryRequest{LibraryID: folder.ID, LibraryName: folder.Name})
	if err != nil {
		if catalog.IsLibraryCombining(err) {
			return nil, errLibraryCombining
		}
		if errors.Is(err, adminjob.ErrJobNotFound) {
			return nil, apiError(http.StatusNotFound, "not_found", "Library not found")
		}
		if conflict, ok := errors.AsType[*adminjob.ActiveJobConflictError](err); ok {
			return nil, &APIError{Status: http.StatusConflict, Code: policyErrorConflict, Message: "A library deletion is already queued or running", cause: conflict}
		}
		slog.ErrorContext(ctx, "queuing library delete job", "component", "api", "library_id", id, "error", err)
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to queue library delete")
	}
	// Queuing the deletion disabled the library; stop monitoring it now.
	h.pokeRealtimeMonitor()

	if h.ingester != nil {
		canceled := h.ingester.CancelLibrary(folder.ID)
		slog.InfoContext(ctx, "library delete: canceled running scans", "component", "api", "library_id", folder.ID, "canceled", canceled)
	}
	if h.ScanQueue != nil {
		queuedCancelled, err := h.ScanQueue.CancelAcceptedByLibrary(ctx, folder.ID)
		if err != nil {
			slog.WarnContext(ctx, "library delete: failed to cancel queued scans", "component", "api", "library_id", folder.ID, "error", err)
		} else if queuedCancelled > 0 {
			slog.InfoContext(ctx, "library delete: canceled queued scans", "component", "api", "library_id", folder.ID, "canceled", queuedCancelled)
		}
	}
	publishEventJob(ctx, h.EventsHub, "job.created", job)
	return job, nil
}

// CheckLibraryMount probes every root of the library and clears a stale
// empty-root or dead-root warning once the mount is healthy again.
func (h *LibraryHandler) CheckLibraryMount(ctx context.Context, id int) (LibraryMountCheckView, error) {
	folder, err := h.folderRepo.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, catalog.ErrFolderNotFound) {
			return LibraryMountCheckView{}, apiError(http.StatusNotFound, "not_found", "Library not found")
		}
		slog.ErrorContext(ctx, "fetching library for mount check", "component", "api", "error", err)
		return LibraryMountCheckView{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to fetch library")
	}

	resp := h.checkLibraryMount(ctx, folder)
	if resp.Healthy && folder.ScanWarningCode != nil &&
		(*folder.ScanWarningCode == "empty_root" || *folder.ScanWarningCode == "dead_root") {
		// Clear only the warning this check read. A scan can record a newer
		// warning while a slow root is still listing, and that one stands.
		checked := catalog.ScanWarning{Code: folder.ScanWarningCode, Message: folder.ScanWarningMessage, At: folder.ScanWarningAt}
		if err := h.folderRepo.UpdateScanWarningIfUnchanged(ctx, folder.ID, checked, catalog.ScanWarning{}); err != nil {
			slog.ErrorContext(ctx, "clearing empty-root warning after successful mount check", "component", "api", "library_id", folder.ID, "error", err)
			return LibraryMountCheckView{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to clear library warning")
		}
	}
	return resp, nil
}

// ListMetadataMatchQueues answers the matcher queue counts of every library.
func (h *LibraryHandler) ListMetadataMatchQueues(ctx context.Context) ([]MetadataMatchQueueStatusView, error) {
	if h.folderRepo == nil {
		return nil, apiError(http.StatusServiceUnavailable, "unavailable", "Library repository is not configured")
	}
	folders, err := h.folderRepo.List(ctx)
	if err != nil {
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelError), "metadata queue: failed to list libraries", "component", "api", "error", err)
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to list metadata matcher queues")
	}
	folderIDs := make([]int, 0, len(folders))
	for _, folder := range folders {
		if folder != nil {
			folderIDs = append(folderIDs, folder.ID)
		}
	}
	statuses, err := h.metadataMatchQueueStatuses(ctx, folderIDs)
	if err != nil {
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelError), "metadata queue: failed to load queue statuses", "component", "api", "error", err)
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to load metadata matcher queues")
	}
	resp := make([]MetadataMatchQueueStatusView, 0, len(folderIDs))
	for _, folderID := range folderIDs {
		resp = append(resp, statuses[folderID])
	}
	return resp, nil
}

// LibraryProviderDefaults answers the provider chain a new library of the
// given type would be seeded with, keyed by content level. A type the server
// seeds no chain for has no levels. bookFormats limits a books library to the
// formats it will hold; none means both.
func (h *LibraryHandler) LibraryProviderDefaults(ctx context.Context, libraryType string, bookFormats []string) (map[string][]ChainLevelEntryView, error) {
	if librarykind.IsBooks(libraryType) && len(bookFormats) == 0 {
		bookFormats = librarykind.AllFormats()
	}
	levels := metadata.ContentLevelsForLibraryType(libraryType, bookFormats)
	if len(levels) == 0 {
		return map[string][]ChainLevelEntryView{}, nil
	}
	if h.ChainRepo == nil {
		return nil, apiError(http.StatusServiceUnavailable, "unavailable", "Provider chain management is not configured")
	}
	return chainByLevel(h.seedDefaultChain(ctx, levels), levels), nil
}

// chainByLevel groups a provider chain by content level. Each of levels is there,
// with or without entries.
func chainByLevel(chain []metadata.ChainEntry, levels []string) map[string][]ChainLevelEntryView {
	out := make(map[string][]ChainLevelEntryView, len(levels))
	for _, level := range levels {
		out[level] = []ChainLevelEntryView{}
	}
	for _, e := range chain {
		out[e.ContentLevel] = append(out[e.ContentLevel], ChainLevelEntryView{
			PluginInstallationID: e.PluginInstallationID,
			CapabilityID:         e.CapabilityID,
			ProviderSlug:         e.CapabilityID,
			Priority:             e.Priority,
			Enabled:              e.Enabled,
			Local:                e.Local,
		})
	}
	return out
}

// ReorderLibraries assigns the given sort positions.
func (h *LibraryHandler) ReorderLibraries(ctx context.Context, entries []catalog.FolderReorderEntry) error {
	if err := h.folderRepo.Reorder(ctx, entries); err != nil {
		slog.ErrorContext(ctx, "reordering libraries", "component", "api", "error", err)
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to reorder libraries")
	}
	return nil
}

// ListLibraryRoots pages the scanned roots of one library, with the active
// override and matched catalog item of each, plus the unpaged total. A
// non-empty search keeps only roots whose path, title or sample file path
// contains it, case-insensitively; v1 passes none.
func (h *LibraryHandler) ListLibraryRoots(ctx context.Context, libraryID int, state, search string, limit, offset int) ([]LibraryRootView, int, error) {
	if h.ScannedGroupRepo == nil || h.folderRepo == nil {
		return nil, 0, apiError(http.StatusInternalServerError, "internal_error", "Group snapshots not configured")
	}
	folder, err := h.folderRepo.GetByID(ctx, libraryID)
	if err != nil {
		return nil, 0, apiError(http.StatusNotFound, "not_found", "Library not found")
	}

	groups, total, err := h.ScannedGroupRepo.ListByFolder(ctx, libraryID, state, search, limit, offset)
	if err != nil {
		slog.ErrorContext(ctx, "listing scanned groups", "component", "api", "library_id", libraryID, "error", err)
		return nil, 0, apiError(http.StatusInternalServerError, "internal_error", "Failed to list roots")
	}

	overrideByGroup := map[string]models.MediaGroupOverride{}
	if h.GroupOverrideRepo != nil {
		overrides, err := h.GroupOverrideRepo.ListByFolder(ctx, libraryID)
		if err != nil {
			slog.WarnContext(ctx, "listing group overrides", "component", "api", "library_id", libraryID, "error", err)
		} else {
			for _, override := range overrides {
				overrideByGroup[groupOverrideLookupKey(override.GroupKeyVersion, override.ContentGroupKey)] = override
			}
		}
	}

	contentIDByGroup := map[string]string{}
	if h.pool != nil {
		claimRows, err := h.pool.Query(ctx, `
			SELECT group_key_version, content_group_key, content_id
			FROM media_item_groups
			WHERE media_folder_id = $1
		`, libraryID)
		if err != nil {
			slog.WarnContext(ctx, "listing group claims", "component", "api", "library_id", libraryID, "error", err)
		} else {
			defer claimRows.Close()
			for claimRows.Next() {
				var version int
				var groupKey, contentID string
				if err := claimRows.Scan(&version, &groupKey, &contentID); err != nil {
					slog.WarnContext(ctx, "scanning group claim", "component", "api", "library_id", libraryID, "error", err)
					break
				}
				contentIDByGroup[groupOverrideLookupKey(version, groupKey)] = contentID
			}
			if err := claimRows.Err(); err != nil {
				slog.WarnContext(ctx, "listing group claims", "component", "api", "library_id", libraryID, "error", err)
			}
		}
	}

	items := make([]LibraryRootView, 0, len(groups))
	for _, group := range groups {
		rootPath := strings.TrimSpace(group.SampleObservedRootPath)
		if rootPath == "" {
			rootPath = filepath.Dir(group.SampleFilePath)
		}
		resp := LibraryRootView{
			LibraryID:      libraryID,
			LibraryName:    folder.Name,
			RootPath:       rootPath,
			State:          group.State,
			InferredType:   group.InferredType,
			TypeConfidence: group.TypeConfidence,
			Title:          group.BaseTitle,
			Year:           group.BaseYear,
			TmdbID:         group.TmdbID,
			ImdbID:         group.ImdbID,
			TvdbID:         group.TvdbID,
			ObservedFiles:  group.ObservedFileCount,
			SampleFilePath: group.SampleFilePath,
			Evidence:       append(json.RawMessage(nil), group.EvidenceJSON...),
			OverrideSource: group.OverrideSource,
			FirstSeenAt:    group.FirstSeenAt,
			LastSeenAt:     group.LastSeenAt,
			ContentID:      contentIDByGroup[groupOverrideLookupKey(group.GroupKeyVersion, group.ContentGroupKey)],
		}
		if override, ok := overrideByGroup[groupOverrideLookupKey(group.GroupKeyVersion, group.ContentGroupKey)]; ok {
			resp.ActiveOverride = &LibraryRootOverrideView{
				ForcedType:   override.ForcedType,
				ForcedTitle:  override.ForcedTitle,
				ForcedYear:   override.ForcedYear,
				ForcedTmdbID: override.ForcedTmdbID,
				ForcedImdbID: override.ForcedImdbID,
				ForcedTvdbID: override.ForcedTvdbID,
				Note:         override.Note,
			}
		}
		items = append(items, resp)
	}
	return items, total, nil
}

// resolveRootOverrideLocation finds the single content group a root
// resolves to. A root split across several groups is a 409 ambiguous_root
// carrying the given message; an unknown root is a 404.
func (h *LibraryHandler) resolveRootOverrideLocation(ctx context.Context, libraryID int, rootPath, ambiguousMessage string) (*models.ObservedMediaLocation, error) {
	location, err := h.ObservedLocationRepo.Get(ctx, libraryID, rootPath)
	if err != nil {
		slog.ErrorContext(ctx, "loading observed media location", "component", "api", "library_id", libraryID, "root_path", rootPath, "error", err)
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to load root")
	}
	if location == nil || location.PrimaryContentGroupKey == "" {
		if location != nil && location.ContentGroupCount > 1 {
			return nil, apiError(http.StatusConflict, "ambiguous_root", ambiguousMessage)
		}
		return nil, apiError(http.StatusNotFound, "not_found", "Root not found")
	}
	return location, nil
}

// SetRootOverride records an operator identity override on a root. userID
// (0 when unknown) is stamped as the author.
func (h *LibraryHandler) SetRootOverride(ctx context.Context, userID int, req RootOverrideUpsertRequest) error {
	if h.GroupOverrideRepo == nil || h.ObservedLocationRepo == nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Root overrides not configured")
	}
	req.RootPath = filepath.Clean(strings.TrimSpace(req.RootPath))
	if req.LibraryID <= 0 || req.RootPath == "" {
		return apiError(http.StatusBadRequest, "bad_request", "library_id and root_path are required")
	}
	location, err := h.resolveRootOverrideLocation(ctx, req.LibraryID, req.RootPath,
		"Root contains files from multiple items; resolve it with the item split flow (POST /admin/items/{id}/split)")
	if err != nil {
		return err
	}

	override := models.MediaGroupOverride{
		MediaFolderID:   req.LibraryID,
		GroupKeyVersion: location.PrimaryGroupKeyVersion,
		ContentGroupKey: location.PrimaryContentGroupKey,
		ForcedType:      strings.TrimSpace(req.ForcedType),
		ForcedTitle:     strings.TrimSpace(req.ForcedTitle),
		ForcedYear:      req.ForcedYear,
		ForcedTmdbID:    strings.TrimSpace(req.ForcedTmdbID),
		ForcedImdbID:    strings.TrimSpace(req.ForcedImdbID),
		ForcedTvdbID:    strings.TrimSpace(req.ForcedTvdbID),
		Note:            strings.TrimSpace(req.Note),
		CreatedByUserID: nil,
		UpdatedByUserID: nil,
	}
	if userID > 0 {
		override.CreatedByUserID = &userID
		override.UpdatedByUserID = &userID
	}
	if err := h.GroupOverrideRepo.Upsert(ctx, override); err != nil {
		slog.ErrorContext(ctx, "upserting group override", "component", "api", "library_id", req.LibraryID, "root_path", req.RootPath, "error", err)
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to save override")
	}
	return nil
}

// DeleteRootOverride removes the operator override on a root.
func (h *LibraryHandler) DeleteRootOverride(ctx context.Context, req RootOverrideDeleteRequest) error {
	if h.GroupOverrideRepo == nil || h.ObservedLocationRepo == nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Root overrides not configured")
	}
	req.RootPath = filepath.Clean(strings.TrimSpace(req.RootPath))
	if req.LibraryID <= 0 || req.RootPath == "" {
		return apiError(http.StatusBadRequest, "bad_request", "library_id and root_path are required")
	}
	location, err := h.resolveRootOverrideLocation(ctx, req.LibraryID, req.RootPath,
		"Root contains files from multiple items; manage its identity overrides via the item split flow instead")
	if err != nil {
		return err
	}
	if err := h.GroupOverrideRepo.Delete(ctx, req.LibraryID, location.PrimaryGroupKeyVersion, location.PrimaryContentGroupKey); err != nil {
		slog.ErrorContext(ctx, "deleting group override", "component", "api", "library_id", req.LibraryID, "root_path", req.RootPath, "error", err)
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to delete override")
	}
	return nil
}

// ListSkippedRoots pages skipped roots with their library names and searches
// before pagination, plus the total matching the search across every page. A
// zero limit preserves the unpaginated v1 listing, whose total is its length.
func (h *LibraryHandler) ListSkippedRoots(ctx context.Context, search string, limit, offset int) ([]SkippedRootView, int, error) {
	if h.SkippedRootRepo == nil {
		return []SkippedRootView{}, 0, nil
	}
	folders, err := h.folderRepo.List(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "listing libraries for skipped roots", "component", "api", "error", err)
		return nil, 0, apiError(http.StatusInternalServerError, "internal_error", "Failed to list libraries")
	}
	folderNames := make(map[int]string, len(folders))
	for _, folder := range folders {
		folderNames[folder.ID] = folder.Name
	}
	var roots []*models.SkippedMediaRoot
	if limit > 0 {
		roots, err = h.SkippedRootRepo.ListPage(ctx, search, limit, offset)
	} else {
		roots, err = h.SkippedRootRepo.ListAll(ctx)
	}
	if err != nil {
		slog.ErrorContext(ctx, "listing skipped roots", "component", "api", "error", err)
		return nil, 0, apiError(http.StatusInternalServerError, "internal_error", "Failed to list skipped roots")
	}
	total := len(roots)
	if limit > 0 {
		if total, err = h.SkippedRootRepo.Count(ctx, search); err != nil {
			slog.ErrorContext(ctx, "counting skipped roots", "component", "api", "error", err)
			return nil, 0, apiError(http.StatusInternalServerError, "internal_error", "Failed to count skipped roots")
		}
	}
	resp := make([]SkippedRootView, 0, len(roots))
	for _, root := range roots {
		resp = append(resp, SkippedRootView{
			LibraryID:      root.MediaFolderID,
			LibraryName:    folderNames[root.MediaFolderID],
			RootPath:       root.RootPath,
			Reason:         root.Reason,
			SampleFilePath: root.SampleFilePath,
			FileCount:      root.FileCount,
			FirstSeenAt:    root.FirstSeenAt,
			LastSeenAt:     root.LastSeenAt,
		})
	}
	return resp, total, nil
}

// ListStaleIDs answers actionable stale provider identifiers with the item
// each belongs to, most recent sighting first, plus the total matching the
// search across every page. A positive limit answers one page cut in the
// database (pass limit+1 to probe for a following page); a zero limit answers
// the whole list the way v1 renders it, and its total is its length. Without
// a stale-id store the list is empty.
func (h *LibraryHandler) ListStaleIDs(ctx context.Context, search string, limit, offset int) ([]StaleMediaIDView, int, error) {
	if h.StaleIDRepo == nil {
		return []StaleMediaIDView{}, 0, nil
	}
	if limit > 0 {
		page, err := h.listStaleIDPage(ctx, search, limit, offset)
		if err != nil {
			return nil, 0, err
		}
		total, err := h.StaleIDRepo.CountActionable(ctx, search)
		if err != nil {
			slog.ErrorContext(ctx, "counting stale media IDs", "component", "api", "error", err)
			return nil, 0, apiError(http.StatusInternalServerError, "internal_error", "Failed to count stale IDs")
		}
		return page, total, nil
	}
	resp, err := h.listAllStaleIDs(ctx)
	if err != nil {
		return nil, 0, err
	}
	return resp, len(resp), nil
}

// listAllStaleIDs answers the whole actionable stale-id list the way v1
// renders it.
func (h *LibraryHandler) listAllStaleIDs(ctx context.Context) ([]StaleMediaIDView, error) {
	staleIDs, err := h.StaleIDRepo.ListAll(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "listing stale media IDs", "component", "api", "error", err)
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to list stale IDs")
	}
	if len(staleIDs) == 0 {
		return []StaleMediaIDView{}, nil
	}

	contentIDs := make([]string, 0, len(staleIDs))
	seen := make(map[string]bool, len(staleIDs))
	for _, s := range staleIDs {
		if !seen[s.ContentID] {
			contentIDs = append(contentIDs, s.ContentID)
			seen[s.ContentID] = true
		}
	}

	type itemInfo struct {
		Title       string
		Year        int
		ContentType string
		Status      string
		TmdbID      string
		TvdbID      string
		ImdbID      string
		LibraryID   int
		LibraryName string
	}
	items := make(map[string]itemInfo, len(contentIDs))

	rows, err := h.pool.Query(ctx, `
		SELECT mi.content_id, mi.title, mi.year, mi.type, COALESCE(mi.status, ''),
		       COALESCE(mi.tmdb_id, ''), COALESCE(mi.tvdb_id, ''), COALESCE(mi.imdb_id, ''),
		       COALESCE(mf_lib.folder_id, 0),
		       COALESCE(mf_lib.folder_name, '')
		FROM media_items mi
		LEFT JOIN LATERAL (
			SELECT mf2.media_folder_id AS folder_id, f.name AS folder_name
			FROM media_files mf2
			JOIN media_folders f ON f.id = mf2.media_folder_id
			WHERE mf2.content_id = mi.content_id
			LIMIT 1
		) mf_lib ON true
		WHERE mi.content_id = ANY($1)
	`, contentIDs)
	if err != nil {
		slog.ErrorContext(ctx, "loading items for stale IDs", "component", "api", "error", err)
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to load item data")
	}
	defer rows.Close()

	for rows.Next() {
		var cid, title, ctype, status, tmdbID, tvdbID, imdbID, libName string
		var year, libID int
		if err := rows.Scan(&cid, &title, &year, &ctype, &status, &tmdbID, &tvdbID, &imdbID, &libID, &libName); err != nil {
			slog.ErrorContext(ctx, "scanning item for stale IDs", "component", "api", "error", err)
			continue
		}
		items[cid] = itemInfo{
			Title: title, Year: year, ContentType: ctype, Status: status,
			TmdbID: tmdbID, TvdbID: tvdbID, ImdbID: imdbID,
			LibraryID: libID, LibraryName: libName,
		}
	}
	if err := rows.Err(); err != nil {
		slog.ErrorContext(ctx, "loading items for stale IDs", "component", "api", "error", err)
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to load item data")
	}

	resp := make([]StaleMediaIDView, 0, len(staleIDs))
	for _, s := range staleIDs {
		info := items[s.ContentID]
		if !metadata.IsActionableStaleProviderID(&models.MediaItem{
			ContentID: s.ContentID,
			Status:    info.Status,
			TmdbID:    info.TmdbID,
			TvdbID:    info.TvdbID,
			ImdbID:    info.ImdbID,
		}, s) {
			continue
		}
		resp = append(resp, StaleMediaIDView{
			ContentID:   s.ContentID,
			LibraryID:   info.LibraryID,
			LibraryName: info.LibraryName,
			Title:       info.Title,
			Year:        info.Year,
			ContentType: info.ContentType,
			Provider:    s.Provider,
			ProviderID:  s.ProviderID,
			FirstSeenAt: s.FirstSeenAt.Format("2006-01-02T15:04:05Z"),
			LastSeenAt:  s.LastSeenAt.Format("2006-01-02T15:04:05Z"),
			FirstSeen:   s.FirstSeenAt,
			LastSeen:    s.LastSeenAt,
		})
	}
	return resp, nil
}

func (h *LibraryHandler) listStaleIDPage(ctx context.Context, search string, limit, offset int) ([]StaleMediaIDView, error) {
	rows, err := h.StaleIDRepo.ListActionable(ctx, limit, offset, search)
	if err != nil {
		slog.ErrorContext(ctx, "listing stale media IDs", "component", "api", "error", err)
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to list stale IDs")
	}
	resp := make([]StaleMediaIDView, 0, len(rows))
	for _, row := range rows {
		resp = append(resp, StaleMediaIDView{
			ContentID:   row.ContentID,
			LibraryID:   row.LibraryID,
			LibraryName: row.LibraryName,
			Title:       row.Title,
			Year:        row.Year,
			ContentType: row.ContentType,
			Provider:    row.Provider,
			ProviderID:  row.ProviderID,
			FirstSeenAt: row.FirstSeenAt.Format("2006-01-02T15:04:05Z"),
			LastSeenAt:  row.LastSeenAt.Format("2006-01-02T15:04:05Z"),
			FirstSeen:   row.FirstSeenAt,
			LastSeen:    row.LastSeenAt,
		})
	}
	return resp, nil
}

// RematchStaleID clears the item's provider identifiers, forgets its stale
// records and refreshes it in the background.
func (h *LibraryHandler) RematchStaleID(ctx context.Context, contentID string) error {
	if contentID == "" {
		return apiError(http.StatusBadRequest, "bad_request", "Missing content ID")
	}
	_, err := h.pool.Exec(ctx, `
		UPDATE media_items
		SET tmdb_id = '', tvdb_id = '', imdb_id = ''
		WHERE content_id = $1
	`, contentID)
	if err != nil {
		slog.ErrorContext(ctx, "clearing stale IDs from media item", "component", "api", "content_id", contentID, "error", err)
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to clear IDs")
	}
	if h.StaleIDRepo != nil {
		if err := h.StaleIDRepo.DeleteByContentID(ctx, contentID); err != nil {
			slog.ErrorContext(ctx, "deleting stale media ID records", "component", "api", "content_id", contentID, "error", err)
		}
	}
	if h.refresher != nil {
		go func() {
			if err := h.refresher.RefreshItem(h.appCtx, contentID); err != nil {
				slog.WarnContext(ctx, "metadata: rematch refresh failed", "component", "api", "content_id", contentID, "error", err)
			}
		}()
	}
	return nil
}

// ListUnmatchedItems pages the items awaiting a metadata match, optionally
// filtered by a case-insensitive search over title, type, status and
// library name, plus the unpaged total. Items an admin ignored are left out;
// with ignored set it pages only those instead.
func (h *LibraryHandler) ListUnmatchedItems(ctx context.Context, search string, ignored bool, limit, offset int) ([]UnmatchedItemView, int, error) {
	if h.pool == nil {
		return nil, 0, apiError(http.StatusInternalServerError, "internal_error", "Database not configured")
	}
	search = strings.TrimSpace(search)
	// Audiobooks keep media_items.status empty; one with no provider match
	// after enrichment lists as unmatched.
	unmatchedWhere := `(mi.status IN ('unmatched', 'pending', 'ambiguous') OR (` + catalog.AudiobookUnmatchedWhere("mi") + `))`
	const unmatchedStatusSQL = `CASE WHEN mi.status IN ('unmatched', 'pending', 'ambiguous') THEN mi.status ELSE 'unmatched' END`
	filter := ""
	filterArgs := []any{}
	if search != "" {
		filterArgs = append(filterArgs, "%"+search+"%")
		filter = ` AND (
			mi.title ILIKE $1
			OR mi.type ILIKE $1
			OR ` + unmatchedStatusSQL + ` ILIKE $1
			OR EXISTS (
				SELECT 1
				FROM media_item_libraries search_mil
				JOIN media_folders search_f ON search_f.id = search_mil.media_folder_id
				WHERE search_mil.content_id = mi.content_id
				  AND search_f.name ILIKE $1
			)
		)`
	}

	// An item in no library has no file left to match.
	guards := ` AND ` + catalog.MangaChapterExclusionWhere("mi") + ` AND ` + catalog.InSomeLibraryWhere("mi.content_id")
	if ignored {
		guards += ` AND mi.match_ignored_at IS NOT NULL`
	} else {
		guards += ` AND mi.match_ignored_at IS NULL`
	}

	countSQL := `
		SELECT COUNT(*)
		FROM media_items mi
		WHERE ` + unmatchedWhere + guards
	countSQL += filter

	var total int
	if err := h.pool.QueryRow(ctx, countSQL, filterArgs...).Scan(&total); err != nil {
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelError), "counting unmatched items", "component", "api", "error", err)
		return nil, 0, apiError(http.StatusInternalServerError, "internal_error", "Failed to count unmatched items")
	}

	listArgs := append(append([]any{}, filterArgs...), limit, offset)
	listSQL := fmt.Sprintf(`
		SELECT mi.content_id, mi.title, mi.year, mi.type, %s,
		       COALESCE(lib.folder_id, 0),
		       COALESCE(lib.folder_name, ''),
		       mi.match_ignored_at
		FROM media_items mi
		LEFT JOIN LATERAL (
			SELECT mil.media_folder_id AS folder_id, f.name AS folder_name
			FROM media_item_libraries mil
			JOIN media_folders f ON f.id = mil.media_folder_id
			WHERE mil.content_id = mi.content_id
			LIMIT 1
		) lib ON true
		WHERE %s%s%s
		ORDER BY mi.title ASC, mi.content_id ASC
		LIMIT $%d OFFSET $%d
	`, unmatchedStatusSQL, unmatchedWhere, guards, filter, len(filterArgs)+1, len(filterArgs)+2)

	rows, err := h.pool.Query(ctx, listSQL, listArgs...)
	if err != nil {
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelError), "listing unmatched items", "component", "api", "error", err)
		return nil, 0, apiError(http.StatusInternalServerError, "internal_error", "Failed to list unmatched items")
	}
	defer rows.Close()

	items := make([]UnmatchedItemView, 0)
	for rows.Next() {
		var item UnmatchedItemView
		if err := rows.Scan(&item.ContentID, &item.Title, &item.Year, &item.ContentType, &item.Status, &item.LibraryID, &item.LibraryName, &item.IgnoredAt); err != nil {
			slog.ErrorContext(ctx, "scanning unmatched item", "component", "api", "error", err)
			return nil, 0, apiError(http.StatusInternalServerError, "internal_error", "Failed to scan item")
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelError), "iterating unmatched items", "component", "api", "error", err)
		return nil, 0, apiError(http.StatusInternalServerError, "internal_error", "Failed to iterate items")
	}
	return items, total, nil
}

// SetUnmatchedItemIgnored marks an unmatched, pending or ambiguous movie or
// series as intentionally unmatched, or clears that mark. Books keep their
// own enrichment paths and cannot be ignored. An ignored item leaves the
// unmatched list and the matcher queues, and automatic matching leaves it
// alone until the mark is cleared, which queues it for matching again;
// Identify still works and clears it. Ignoring keeps the first time it was
// set and clearing an unmarked item changes nothing.
func (h *LibraryHandler) SetUnmatchedItemIgnored(ctx context.Context, contentID string, ignored bool) error {
	if h.pool == nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Database not configured")
	}
	contentID = strings.TrimSpace(contentID)
	if contentID == "" {
		return apiError(http.StatusBadRequest, "bad_request", "Missing content ID")
	}
	const ignorable = `lower(trim(status)) IN ('pending', 'unmatched', 'ambiguous') AND type IN ('movie', 'series')`
	// Each statement writes only when the mark changes, so a repeated request
	// leaves the matcher queues alone.
	update := `UPDATE media_items SET match_ignored_at = NULL WHERE content_id = $1 AND match_ignored_at IS NOT NULL`
	if ignored {
		update = `UPDATE media_items SET match_ignored_at = NOW() WHERE content_id = $1 AND match_ignored_at IS NULL AND ` + ignorable
	}
	tag, err := h.pool.Exec(ctx, update, contentID)
	if err != nil {
		slog.ErrorContext(ctx, "setting media item match ignore", "component", "api", "content_id", contentID, "ignored", ignored, "error", err)
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to update item")
	}
	if tag.RowsAffected() > 0 {
		h.requeueItemMatchWork(ctx, contentID, !ignored)
		return nil
	}
	var canIgnore bool
	if err := h.pool.QueryRow(ctx, `SELECT `+ignorable+` FROM media_items WHERE content_id = $1`, contentID).Scan(&canIgnore); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return apiError(http.StatusNotFound, "not_found", "Item not found")
		}
		slog.ErrorContext(ctx, "checking media item for match ignore", "component", "api", "content_id", contentID, "error", err)
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to update item")
	}
	if !ignored || canIgnore {
		// Already in the requested state.
		return nil
	}
	return apiError(http.StatusConflict, "conflict", "Only an unmatched movie or series can be ignored")
}

// requeueItemMatchWork re-evaluates the matcher queue rows of the item's
// present files, so an ignored item leaves the matcher backlog at once and a
// restored one is queued for another match attempt. A restore also wakes a
// series root's row that stayed queued, parked or backed off, for another item
// sharing the root. A failure is only logged: the next scan's queue sync
// reaches the same rows.
func (h *LibraryHandler) requeueItemMatchWork(ctx context.Context, contentID string, restored bool) {
	if h.MovieMatchQueueRepo == nil && h.SeriesMatchQueueRepo == nil {
		return
	}
	// Each file goes to the queue whose eligibility it can meet, decided the
	// way the queues decide it: by library type, and in a mixed library by
	// the file's base type. A movie's files go through the movie queue and a
	// series' roots through the series queue.
	rows, err := h.pool.Query(ctx, `
		SELECT mf.id, mf.media_folder_id, mf.observed_root_path,
		       CASE
				WHEN lower(trim(folders.type)) IN ('movie', 'movies') THEN 'movie'
				WHEN lower(trim(folders.type)) IN ('series', 'tv', 'show', 'tvshows') THEN 'series'
				WHEN lower(trim(folders.type)) = 'mixed' THEN lower(trim(mf.base_type))
				ELSE ''
		       END
		FROM media_files mf
		JOIN media_folders folders ON folders.id = mf.media_folder_id
		WHERE mf.content_id = $1 AND mf.missing_since IS NULL
		ORDER BY mf.id
	`, contentID)
	if err != nil {
		slog.WarnContext(ctx, "listing item files to requeue match work", "component", "api", "content_id", contentID, "error", err)
		return
	}
	type seriesRoot struct {
		folderID int
		path     string
	}
	var movieFiles []int
	var roots []seriesRoot
	seen := map[seriesRoot]bool{}
	for rows.Next() {
		var fileID int
		var root seriesRoot
		var queueKind string
		if err := rows.Scan(&fileID, &root.folderID, &root.path, &queueKind); err != nil {
			rows.Close()
			slog.WarnContext(ctx, "scanning item file to requeue match work", "component", "api", "content_id", contentID, "error", err)
			return
		}
		switch queueKind {
		case itemTypeMovie:
			movieFiles = append(movieFiles, fileID)
		case itemTypeSeries:
			if root.path != "" && !seen[root] {
				seen[root] = true
				roots = append(roots, root)
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		slog.WarnContext(ctx, "listing item files to requeue match work", "component", "api", "content_id", contentID, "error", err)
		return
	}
	if h.MovieMatchQueueRepo != nil {
		for _, fileID := range movieFiles {
			if err := h.MovieMatchQueueRepo.EnqueueMovieFile(ctx, fileID); err != nil {
				slog.WarnContext(ctx, "requeueing movie match work", "component", "api", "content_id", contentID, "file_id", fileID, "error", err)
			}
		}
	}
	if h.SeriesMatchQueueRepo != nil {
		for _, root := range roots {
			if err := h.SeriesMatchQueueRepo.EnqueueSeriesRoot(ctx, root.folderID, root.path); err != nil {
				slog.WarnContext(ctx, "requeueing series match work", "component", "api", "content_id", contentID, "library_id", root.folderID, "error", err)
				continue
			}
			if restored {
				if err := h.SeriesMatchQueueRepo.WakeRoot(ctx, root.folderID, root.path); err != nil {
					slog.WarnContext(ctx, "waking series match work", "component", "api", "content_id", contentID, "library_id", root.folderID, "error", err)
				}
			}
		}
	}
}

// ConfirmEmptyRootCleanup lets the next scan of the library clean up an
// empty root once instead of treating it as a lost mount.
func (h *LibraryHandler) ConfirmEmptyRootCleanup(ctx context.Context, id int) error {
	if err := h.folderRepo.AllowEmptyCleanupOnce(ctx, id); err != nil {
		if errors.Is(err, catalog.ErrFolderNotFound) {
			return apiError(http.StatusNotFound, "not_found", "Library not found")
		}
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to confirm cleanup")
	}
	return nil
}

// MetadataMatchQueueDetailView is one library's matcher queue with its
// paged entries; the totals are not on the v1 wire.
type MetadataMatchQueueDetailView = libraryMetadataMatchQueueDetailResponse

// MetadataMatchQueueActionView is the result of a cancel or retry.
type MetadataMatchQueueActionView = libraryMetadataMatchQueueActionResponse

// MovieMatchQueueEntryView is one queued movie file.
type MovieMatchQueueEntryView = libraryMovieMatchQueueEntryResponse

// SeriesMatchQueueEntryView is one queued series root.
type SeriesMatchQueueEntryView = librarySeriesMatchQueueEntryResponse

// RawMatchBacklogEntryView is one raw file awaiting a match.
type RawMatchBacklogEntryView = libraryRawMatchBacklogEntryResponse

// ProviderChainEntryInput is one entry of a set-chain command.
type ProviderChainEntryInput = chainEntryInput

// normalizeNewLibrary validates and normalizes a library the create command
// takes: its required fields, folders, metadata language, the features that
// need artwork storage, and box set settings.
func (h *LibraryHandler) normalizeNewLibrary(req *LibraryCreateRequest) error {
	if len(req.Paths) == 0 || req.Type == "" || req.Name == "" {
		return apiError(http.StatusBadRequest, "bad_request", "Paths, type, and name are required")
	}
	var err error
	if req.Type, req.BookFormats, err = normalizeBookFormats(req.Type, req.BookFormats); err != nil {
		return err
	}
	paths, err := normalizeLibraryPaths(req.Paths)
	if err != nil {
		return err
	}
	req.Paths = paths
	if req.MetadataLanguage != "" && !validMetadataLanguages[req.MetadataLanguage] {
		return fieldError("metadata_language", "Invalid metadata_language; must be a valid ISO 639-1 code")
	}
	if req.ChapterThumbnailsEnabled && h.ArtworkStore == nil {
		return fieldError("chapter_thumbnails_enabled", "Chapter thumbnails require configured artwork storage")
	}
	if req.TrickplayEnabled && h.ArtworkStore == nil {
		return fieldError("trickplay_enabled", "Seek previews require configured artwork storage")
	}
	return validateBoxSetSettings(req.Type, &req.BoxSetsEnabled, &req.BoxSetMinMovies)
}

// CheckRestoredLibrary applies the library create command's checks
// (normalizeNewLibrary) to a library a backup restore creates, so a restore
// stores nothing the editor would refuse.
func (h *LibraryHandler) CheckRestoredLibrary(in catalog.CreateFolderInput) error {
	return restoreCheckError(h.normalizeNewLibrary(&LibraryCreateRequest{
		Paths: in.Paths, Type: in.Type, BookFormats: in.BookFormats, Name: in.Name, MetadataLanguage: in.MetadataLanguage,
		ChapterThumbnailsEnabled: in.ChapterThumbnailsEnabled, IntroDetectionEnabled: in.IntroDetectionEnabled,
		TrailerKinds: in.TrailerKinds, RealtimeMonitoring: in.RealtimeMonitoring, TrickplayEnabled: in.TrickplayEnabled,
		TrickplayGenerate: in.TrickplayGenerate, BoxSetsEnabled: in.BoxSetsEnabled, BoxSetMinMovies: in.BoxSetMinMovies, BoxSetsInSearch: in.BoxSetsInSearch,
	}))
}

// maxLibraryPosterBytes caps a poster upload.
const maxLibraryPosterBytes = 10 << 20

func (h *LibraryHandler) matchQueueLibrary(ctx context.Context, id int) error {
	if !h.metadataMatchBacklogConfigured() {
		return apiError(http.StatusServiceUnavailable, "unavailable", "Metadata matcher backlog is not configured")
	}
	if _, err := h.folderRepo.GetByID(ctx, id); err != nil {
		if errors.Is(err, catalog.ErrFolderNotFound) {
			return apiError(http.StatusNotFound, "not_found", "Library not found")
		}
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to fetch library")
	}
	return nil
}

// GetMetadataMatchQueue answers one library's matcher queue counts and a
// page of its movie, series, and raw-file entries; the totals of each list
// come back on the view's unexported wire-less members.
func (h *LibraryHandler) GetMetadataMatchQueue(ctx context.Context, id, limit, offset int) (MetadataMatchQueueDetailView, error) {
	if err := h.matchQueueLibrary(ctx, id); err != nil {
		return MetadataMatchQueueDetailView{}, err
	}
	status, err := h.metadataMatchQueueStatus(ctx, id)
	if err != nil {
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelError), "metadata queue: failed to load queue status", "component", "api", "library_id", id, "error", err)
		return MetadataMatchQueueDetailView{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to load metadata matcher queue")
	}
	resp := MetadataMatchQueueDetailView{
		libraryMetadataMatchQueueStatusResponse: status,
		Limit:                                   limit,
		Offset:                                  offset,
		Movies:                                  []libraryMovieMatchQueueEntryResponse{},
		Series:                                  []librarySeriesMatchQueueEntryResponse{},
		RawFiles:                                []libraryRawMatchBacklogEntryResponse{},
	}
	if h.MovieMatchQueueRepo != nil {
		movies, total, err := h.MovieMatchQueueRepo.ListByFolder(ctx, id, limit, offset)
		if err != nil {
			slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelError), "metadata queue: failed to list movie queue", "component", "api", "library_id", id, "error", err)
			return MetadataMatchQueueDetailView{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to list metadata matcher queue")
		}
		resp.MovieTotal = total
		for _, entry := range movies {
			resp.Movies = append(resp.Movies, libraryMovieMatchQueueEntryResponse{
				MediaFileID:               entry.MediaFileID,
				MediaFolderID:             entry.MediaFolderID,
				FilePath:                  entry.FilePath,
				FirstQueuedAt:             entry.FirstQueuedAt,
				AvailableAt:               entry.AvailableAt,
				LastAttemptedAt:           entry.LastAttemptedAt,
				AttemptCount:              entry.AttemptCount,
				LastError:                 entry.LastError,
				State:                     entry.State,
				FailureKind:               entry.FailureKind,
				FailureDetail:             entry.FailureDetail,
				DeterministicAttemptCount: entry.DeterministicAttemptCount,
				MatcherRevision:           entry.MatcherRevision,
				ParkedAt:                  entry.ParkedAt,
				UpdatedAt:                 entry.UpdatedAt,
			})
		}
	}
	if h.SeriesMatchQueueRepo != nil {
		series, total, err := h.SeriesMatchQueueRepo.ListByFolder(ctx, id, limit, offset)
		if err != nil {
			slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelError), "metadata queue: failed to list series queue", "component", "api", "library_id", id, "error", err)
			return MetadataMatchQueueDetailView{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to list metadata matcher queue")
		}
		resp.SeriesTotal = total
		for _, entry := range series {
			resp.Series = append(resp.Series, librarySeriesMatchQueueEntryResponse{
				MediaFolderID:             entry.MediaFolderID,
				ObservedRootPath:          entry.ObservedRootPath,
				FirstQueuedAt:             entry.FirstQueuedAt,
				AvailableAt:               entry.AvailableAt,
				LastAttemptedAt:           entry.LastAttemptedAt,
				AttemptCount:              entry.AttemptCount,
				LastError:                 entry.LastError,
				State:                     entry.State,
				FailureKind:               entry.FailureKind,
				FailureDetail:             entry.FailureDetail,
				DeterministicAttemptCount: entry.DeterministicAttemptCount,
				MatcherRevision:           entry.MatcherRevision,
				ParkedAt:                  entry.ParkedAt,
				UpdatedAt:                 entry.UpdatedAt,
			})
		}
	}
	if h.RawMatchBacklogRepo != nil {
		rawFiles, total, err := h.RawMatchBacklogRepo.ListUnmatchedMatchBacklogByFolder(ctx, id, h.rawMatchBacklogMode(), limit, offset)
		if err != nil {
			slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelError), "metadata queue: failed to list raw backlog", "component", "api", "library_id", id, "error", err)
			return MetadataMatchQueueDetailView{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to list metadata matcher backlog")
		}
		resp.RawFileTotal = total
		for _, file := range rawFiles {
			if file == nil {
				continue
			}
			resp.RawFiles = append(resp.RawFiles, libraryRawMatchBacklogEntryResponse{
				MediaFileID:     file.ID,
				MediaFolderID:   file.MediaFolderID,
				FilePath:        file.FilePath,
				BaseTitle:       file.BaseTitle,
				BaseYear:        file.BaseYear,
				BaseType:        file.BaseType,
				LastAttemptedAt: file.MatchAttemptedAt,
				CreatedAt:       file.CreatedAt,
				UpdatedAt:       file.UpdatedAt,
			})
		}
	}
	return resp, nil
}

// RetryMetadataMatchQueue re-syncs and immediately retries every queued
// entry of the library.
func (h *LibraryHandler) RetryMetadataMatchQueue(ctx context.Context, id int) (MetadataMatchQueueActionView, error) {
	if err := h.matchQueueLibrary(ctx, id); err != nil {
		return MetadataMatchQueueActionView{}, err
	}
	failed := apiError(http.StatusInternalServerError, "internal_error", "Failed to retry metadata matcher")
	if h.SeriesMatchQueueRepo != nil {
		if err := h.SeriesMatchQueueRepo.SyncForFolder(ctx, id); err != nil {
			slog.ErrorContext(ctx, "metadata queue: failed to retry series queue", "component", "api", "library_id", id, "error", err)
			return MetadataMatchQueueActionView{}, failed
		}
		if _, err := h.SeriesMatchQueueRepo.RetryNowByFolder(ctx, id); err != nil {
			return MetadataMatchQueueActionView{}, failed
		}
	}
	if h.MovieMatchQueueRepo != nil {
		if err := h.MovieMatchQueueRepo.SyncForFolder(ctx, id); err != nil {
			slog.ErrorContext(ctx, "metadata queue: failed to retry movie queue", "component", "api", "library_id", id, "error", err)
			return MetadataMatchQueueActionView{}, failed
		}
		if _, err := h.MovieMatchQueueRepo.RetryNowByFolder(ctx, id); err != nil {
			return MetadataMatchQueueActionView{}, failed
		}
	}
	rawFileRetried := 0
	if h.RawMatchBacklogRepo != nil {
		var err error
		rawFileRetried, err = h.RawMatchBacklogRepo.RetryUnmatchedMatchBacklogByFolder(ctx, id, h.rawMatchBacklogMode())
		if err != nil {
			slog.ErrorContext(ctx, "metadata queue: failed to retry raw backlog", "component", "api", "library_id", id, "error", err)
			return MetadataMatchQueueActionView{}, failed
		}
	}
	status, err := h.metadataMatchQueueStatus(ctx, id)
	if err != nil {
		slog.ErrorContext(ctx, "metadata queue: failed to load retried queue status", "component", "api", "library_id", id, "error", err)
		return MetadataMatchQueueActionView{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to load metadata matcher queue")
	}
	return MetadataMatchQueueActionView{Status: metadataQueueStatusQueued, LibraryID: id, RawFileRetried: rawFileRetried, Queue: status}, nil
}

// CancelMetadataMatchQueue drops every queued entry of the library and
// suppresses its raw backlog.
func (h *LibraryHandler) CancelMetadataMatchQueue(ctx context.Context, id int) (MetadataMatchQueueActionView, error) {
	if err := h.matchQueueLibrary(ctx, id); err != nil {
		return MetadataMatchQueueActionView{}, err
	}
	failed := apiError(http.StatusInternalServerError, "internal_error", "Failed to cancel metadata matcher")
	var err error
	seriesCancelled := 0
	if h.SeriesMatchQueueRepo != nil {
		if seriesCancelled, err = h.SeriesMatchQueueRepo.DeleteByFolder(ctx, id); err != nil {
			slog.ErrorContext(ctx, "metadata queue: failed to cancel series queue", "component", "api", "library_id", id, "error", err)
			return MetadataMatchQueueActionView{}, failed
		}
	}
	movieCancelled := 0
	if h.MovieMatchQueueRepo != nil {
		if movieCancelled, err = h.MovieMatchQueueRepo.DeleteByFolder(ctx, id); err != nil {
			slog.ErrorContext(ctx, "metadata queue: failed to cancel movie queue", "component", "api", "library_id", id, "error", err)
			return MetadataMatchQueueActionView{}, failed
		}
	}
	rawFileCancelled := 0
	if h.RawMatchBacklogRepo != nil {
		if rawFileCancelled, err = h.RawMatchBacklogRepo.SuppressUnmatchedMatchBacklogByFolder(ctx, id, h.rawMatchBacklogMode()); err != nil {
			slog.ErrorContext(ctx, "metadata queue: failed to suppress raw backlog", "component", "api", "library_id", id, "error", err)
			return MetadataMatchQueueActionView{}, failed
		}
	}
	status, err := h.metadataMatchQueueStatus(ctx, id)
	if err != nil {
		slog.ErrorContext(ctx, "metadata queue: failed to load canceled queue status", "component", "api", "library_id", id, "error", err)
		return MetadataMatchQueueActionView{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to load metadata matcher queue")
	}
	return MetadataMatchQueueActionView{
		Status:           metadataQueueStatusCancelled,
		LibraryID:        id,
		MovieCancelled:   movieCancelled,
		SeriesCancelled:  seriesCancelled,
		RawFileCancelled: rawFileCancelled,
		TotalCancelled:   movieCancelled + seriesCancelled + rawFileCancelled,
		Queue:            status,
	}, nil
}

// RefreshLibraryMetadata queues a metadata refresh job for the library. A
// refresh already queued or running is a 409 *APIError whose cause is the
// *adminjob.ActiveJobConflictError naming that job.
func (h *LibraryHandler) RefreshLibraryMetadata(ctx context.Context, id, userID int, mode adminjob.LibraryRefreshMode) (*models.AdminJob, error) {
	if h.JobRepo == nil {
		return nil, apiError(http.StatusServiceUnavailable, "unavailable", "Library refresh jobs are not configured")
	}
	if err := h.refuseWhileCombining(ctx, id); err != nil {
		return nil, err
	}
	folder, err := h.folderRepo.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, catalog.ErrFolderNotFound) {
			return nil, apiError(http.StatusNotFound, "not_found", "Library not found")
		}
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to fetch library")
	}
	job, err := h.JobRepo.CreateLibraryRefresh(ctx, userID, adminjob.LibraryRefreshRequest{
		LibraryID:   folder.ID,
		LibraryName: folder.Name,
		Mode:        mode,
	}, fmt.Sprintf("Queued %s library metadata refresh", mode))
	if err != nil {
		var conflict *adminjob.ActiveJobConflictError
		if errors.As(err, &conflict) {
			return nil, &APIError{Status: http.StatusConflict, Code: policyErrorConflict, Message: "A metadata refresh is already queued or running for this library", cause: conflict}
		}
		slog.ErrorContext(ctx, "library: queue library refresh failed", "component", "api", "library_id", id, "error", err)
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to queue library metadata refresh")
	}
	publishEventJob(ctx, h.EventsHub, "job.created", job)
	return job, nil
}

// libraryPosterBusyRetryAfter is the Retry-After, in seconds, of a library
// poster upload refused because the artwork collector holds its key or image
// processing is busy.
const libraryPosterBusyRetryAfter = 30

// Library posters are 16:9 tiles. An upload is stored within this box, so a
// 4K photo does not reach every client at full size.
const (
	libraryPosterMaxWidth  = 1920
	libraryPosterMaxHeight = 1080
)

// storedLibraryPoster returns the bytes stored for library id's poster upload
// and their key extension. A still JPEG, PNG or WebP within
// libraryPosterMaxWidth×libraryPosterMaxHeight is the upload itself;
// anything else is a WebP re-encode within that box
// (imageutil.KeepOrEncodeWebPWithin). Its errors are APIErrors.
func storedLibraryPoster(ctx context.Context, id int, data []byte) (stored []byte, ext string, err error) {
	stored, mediaType, err := imageutil.KeepOrEncodeWebPWithin(data, libraryPosterMaxWidth, libraryPosterMaxHeight)
	switch {
	case err == nil:
		return stored, posterExtension(mediaType), nil
	case errors.Is(err, imageutil.ErrBusy):
		return nil, "", &APIError{
			Status:     http.StatusServiceUnavailable,
			Code:       policyErrorUnavailable,
			Message:    "Image processing is busy; try again shortly.",
			RetryAfter: libraryPosterBusyRetryAfter,
			cause:      err,
		}
	case imageutil.SourceUnusable(err, data):
		return nil, "", apiError(http.StatusBadRequest, "bad_request", "Invalid image file")
	default:
		slog.ErrorContext(ctx, "encoding library poster", "component", "api", "library_id", id, "error", err)
		return nil, "", apiError(http.StatusInternalServerError, "internal_error", "Failed to upload poster")
	}
}

// UploadLibraryPoster stores a poster image for the library, replacing any
// previous one, and answers the library with its new presigned poster URL.
//
// The poster is stored as uploaded or re-encoded (storedLibraryPoster) under
// a key that carries the SHA-256 of the stored bytes and an extension for
// their format (artworkkey.LibraryPosterKey), so each upload has a name of
// its own. The order is: prepare the bytes, reserve the key with the artwork
// collector, write the object, point the row at it. The row's trigger queues
// the key it replaces for the collector, which deletes it after the
// retention period, so links handed out for the old poster keep working.
// Only a poster under the legacy
// library-posters/{id}{ext} name is deleted directly, and only after the row
// update commits.
func (h *LibraryHandler) UploadLibraryPoster(ctx context.Context, id int, contentType string, data []byte) (LibraryView, error) {
	if h.ArtworkStore == nil {
		return LibraryView{}, apiError(http.StatusServiceUnavailable, "unavailable", "Image storage is not configured")
	}
	folder, err := h.folderRepo.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, catalog.ErrFolderNotFound) {
			return LibraryView{}, apiError(http.StatusNotFound, "not_found", "Library not found")
		}
		return LibraryView{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to fetch library")
	}
	if posterExtension(contentType) == "" {
		return LibraryView{}, apiError(http.StatusBadRequest, "bad_request", "Unsupported image type; use JPEG, PNG, or WebP")
	}
	if len(data) > maxLibraryPosterBytes {
		return LibraryView{}, apiError(http.StatusRequestEntityTooLarge, "too_large", "Poster must be under 10 MB")
	}
	// An object the collector does not know about would never be removed if
	// the upload died before the row named it, so no reservation service means
	// no write.
	if h.ArtworkReservations == nil {
		return LibraryView{}, apiError(http.StatusServiceUnavailable, "unavailable", "Image storage is not configured")
	}
	stored, ext, err := storedLibraryPoster(ctx, id, data)
	if err != nil {
		return LibraryView{}, err
	}
	key := artworkkey.LibraryPosterKeyFor(id, stored, ext)
	held, err := h.ArtworkReservations.Reserve(ctx, key, artworkkey.ImagePoster, []string{key})
	if err != nil {
		slog.ErrorContext(ctx, "reserving library poster", "component", "api", "library_id", id, "error", err)
		return LibraryView{}, apiError(http.StatusServiceUnavailable, "unavailable", "Failed to upload poster").WithCause(err)
	}
	if held {
		return LibraryView{}, &APIError{
			Status:     http.StatusServiceUnavailable,
			Code:       policyErrorUnavailable,
			Message:    "Library poster is being replaced; try again shortly.",
			RetryAfter: libraryPosterBusyRetryAfter,
		}
	}
	if putErr := h.ArtworkStore.Put(ctx, key, stored); putErr != nil {
		slog.ErrorContext(ctx, "uploading library poster", "component", "api", "library_id", id, "error", putErr)
		return LibraryView{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to upload poster")
	}
	if err := h.folderRepo.SetPosterPath(ctx, id, key); err != nil {
		if catalog.IsLibraryCombining(err) {
			return LibraryView{}, errLibraryCombining
		}
		slog.ErrorContext(ctx, "saving library poster path", "component", "api", "library_id", id, "error", err)
		return LibraryView{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to save poster")
	}
	h.deleteLegacyLibraryPoster(ctx, id, folder.PosterPath)
	folder.PosterPath = key
	return h.toLibraryResponseWithPoster(ctx, folder), nil
}

// DeleteLibraryPoster removes the library's poster; a library without one
// is left as is. The row is cleared first. A versioned poster stays in
// storage for the retention period, queued by the row's trigger; a poster
// under the library's legacy name is deleted once the row no longer names it.
func (h *LibraryHandler) DeleteLibraryPoster(ctx context.Context, id int) error {
	if h.ArtworkStore == nil {
		return apiError(http.StatusServiceUnavailable, "unavailable", "Image storage is not configured")
	}
	folder, err := h.folderRepo.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, catalog.ErrFolderNotFound) {
			return apiError(http.StatusNotFound, "not_found", "Library not found")
		}
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to fetch library")
	}
	if folder.PosterPath != "" {
		if err := h.folderRepo.ClearPosterPath(ctx, id); err != nil {
			if catalog.IsLibraryCombining(err) {
				return errLibraryCombining
			}
			slog.ErrorContext(ctx, "clearing library poster path", "component", "api", "library_id", id, "error", err)
			return apiError(http.StatusInternalServerError, "internal_error", "Failed to clear poster")
		}
		h.deleteLegacyLibraryPoster(ctx, id, folder.PosterPath)
	}
	return nil
}

// libraryPosterDeleteTimeout bounds the delete of a replaced legacy poster,
// which runs after the request's row update has committed.
const libraryPosterDeleteTimeout = 30 * time.Second

// deleteLegacyLibraryPoster deletes the library's own legacy poster object,
// once the row no longer names it. The row update has committed by then, so a
// client that disconnects does not cancel the delete. A failure is logged and
// leaves an orphan.
func (h *LibraryHandler) deleteLegacyLibraryPoster(ctx context.Context, id int, key string) {
	if !artworkkey.IsLegacyLibraryPosterKey(id, key) {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), libraryPosterDeleteTimeout)
	defer cancel()
	if _, err := h.ArtworkStore.Delete(ctx, []string{key}); err != nil {
		slog.WarnContext(ctx, "deleting a replaced legacy library poster", "component", "api", "library_id", id, "key", key, "error", err)
	}
}

func (h *LibraryHandler) providerChainLibrary(ctx context.Context, id int, operation string) error {
	if h.ChainRepo == nil {
		return apiError(http.StatusServiceUnavailable, "unavailable", "Provider chain management is not configured")
	}
	if _, err := h.folderRepo.GetByID(ctx, id); err != nil {
		if errors.Is(err, catalog.ErrFolderNotFound) {
			return apiError(http.StatusNotFound, "not_found", "Library not found")
		}
		slog.ErrorContext(ctx, "fetching library for provider chain", "component", "api", "operation", operation, "error", err)
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to fetch library")
	}
	return nil
}

// disabledBookLevels returns the content levels of the formats a books library
// has switched off.
func (h *LibraryHandler) disabledBookLevels(ctx context.Context, id int) ([]string, error) {
	folder, err := h.folderRepo.GetByID(ctx, id)
	if err != nil || !librarykind.IsBooks(folder.Type) {
		return nil, err
	}
	return slices.DeleteFunc(librarykind.AllFormats(), func(format string) bool {
		return slices.Contains(folder.BookFormats, format)
	}), nil
}

// LibraryProviders answers the library's provider chain grouped by content
// level. A books library lists the levels of the formats it holds. Naming
// bookFormats lists those instead, held or not: the saved chain of each, or the
// default one that switching the format on would save.
func (h *LibraryHandler) LibraryProviders(ctx context.Context, id int, bookFormats []string) (map[string][]ChainLevelEntryView, error) {
	if err := h.providerChainLibrary(ctx, id, "get"); err != nil {
		return nil, err
	}
	entries, err := h.ChainRepo.GetAllChainEntries(ctx, id)
	if err == nil && len(bookFormats) == 0 {
		var hidden []string
		hidden, err = h.disabledBookLevels(ctx, id)
		entries = slices.DeleteFunc(entries, func(e metadata.ChainEntry) bool { return slices.Contains(hidden, e.ContentLevel) })
	}
	if err != nil {
		slog.ErrorContext(ctx, "getting provider chain", "component", "api", "error", err)
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to get provider chain")
	}
	if len(bookFormats) > 0 {
		entries = slices.DeleteFunc(entries, func(e metadata.ChainEntry) bool { return !slices.Contains(bookFormats, e.ContentLevel) })
		if missing := levelsWithoutChain(entries, bookFormats); len(missing) > 0 {
			entries = append(entries, h.seedDefaultChain(ctx, missing)...)
		}
	}
	return chainByLevel(entries, bookFormats), nil
}

func providerChainEntries(levels map[string][]ProviderChainEntryInput) []metadata.ChainEntry {
	var entries []metadata.ChainEntry
	for level, inputs := range levels {
		for _, input := range inputs {
			entries = append(entries, metadata.ChainEntry{
				PluginInstallationID: input.PluginInstallationID,
				CapabilityID:         input.CapabilityID,
				CapabilityType:       metadataProviderCapabilityType,
				ContentLevel:         level,
				Priority:             input.Priority,
				Enabled:              input.Enabled,
			})
		}
	}
	return entries
}

// SetLibraryProviders replaces the library's whole provider chain and wakes
// the matcher.
func (h *LibraryHandler) SetLibraryProviders(ctx context.Context, id int, levels map[string][]ProviderChainEntryInput) error {
	if err := h.providerChainLibrary(ctx, id, "set"); err != nil {
		return err
	}
	// The database lets a chain grow, so it would accept the first one of a library.
	if err := h.refuseWhileCombining(ctx, id); err != nil {
		return err
	}
	entries := providerChainEntries(levels)
	// The editor does not show the chain of a format that is switched off, so
	// saving keeps it for when the format is switched on again.
	hidden, err := h.disabledBookLevels(ctx, id)
	if err == nil && len(hidden) > 0 {
		var saved []metadata.ChainEntry
		if saved, err = h.ChainRepo.GetAllChainEntries(ctx, id); err == nil {
			for _, entry := range saved {
				if _, sent := levels[entry.ContentLevel]; !sent && slices.Contains(hidden, entry.ContentLevel) {
					entries = append(entries, entry)
				}
			}
		}
	}
	if err == nil {
		err = h.ChainRepo.SetChain(ctx, id, entries)
	}
	if catalog.IsLibraryCombining(err) {
		return errLibraryCombining
	}
	if err != nil {
		slog.ErrorContext(ctx, "setting provider chain", "component", "api", "error", err)
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to set provider chain")
	}
	if h.chainCacheInvalidator != nil {
		h.chainCacheInvalidator.InvalidateChainCache()
	}
	h.wakeMetadataMatcher(ctx, id)
	return nil
}

const (
	metadataQueueStatusQueued      = "queued"
	metadataQueueStatusCancelled   = "cancelled" //nolint:misspell // v1 wire value
	metadataProviderCapabilityType = "metadata_provider.v1"
)

// normalizeLibraryPaths rejects unusable roots before any catalog write.
func normalizeLibraryPaths(paths []string) ([]string, error) {
	if len(paths) == 0 {
		return nil, fieldError("paths", "At least one library path is required")
	}
	normalized := make([]string, len(paths))
	for i, path := range paths {
		path = strings.TrimSpace(path)
		if path == "" {
			return nil, fieldError("paths", "Library paths must not be blank")
		}
		normalized[i] = filepath.Clean(path)
	}
	return normalized, nil
}

// validateBoxSetSettings checks the box set settings of a new library. Box
// sets group movies, so a library that holds none cannot turn them on.
func validateBoxSetSettings(libraryType string, enabled *bool, minMovies *int) error {
	if *enabled && !catalog.LibraryTypeSupportsBoxSets(libraryType) {
		return fieldError("box_sets_enabled", "Box sets are available for movie and mixed libraries only")
	}
	if *minMovies != 0 && (*minMovies < catalog.MinBoxSetMinMovies || *minMovies > catalog.MaxBoxSetMinMovies) {
		return fieldError("box_set_min_movies", fmt.Sprintf("box_set_min_movies must be between %d and %d", catalog.MinBoxSetMinMovies, catalog.MaxBoxSetMinMovies))
	}
	return nil
}

// validateBoxSetUpdate checks a library update's box set settings against the
// library's resulting type. Changing a library to a type without movies turns
// its box sets off rather than keeping a setting that no longer applies.
func validateBoxSetUpdate(libraryType string, wasEnabled bool, req *LibraryUpdateRequest) error {
	if req.BoxSetMinMovies != nil && (*req.BoxSetMinMovies < catalog.MinBoxSetMinMovies || *req.BoxSetMinMovies > catalog.MaxBoxSetMinMovies) {
		return fieldError("box_set_min_movies", fmt.Sprintf("box_set_min_movies must be between %d and %d", catalog.MinBoxSetMinMovies, catalog.MaxBoxSetMinMovies))
	}
	if catalog.LibraryTypeSupportsBoxSets(libraryType) {
		return nil
	}
	if req.BoxSetsEnabled != nil && *req.BoxSetsEnabled {
		return fieldError("box_sets_enabled", "Box sets are available for movie and mixed libraries only")
	}
	if wasEnabled {
		req.BoxSetsEnabled = new(false)
	}
	return nil
}
