package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/models"
)

// MatchItemLookup loads a media item by content ID.
type MatchItemLookup interface {
	bookLookup
	GetByID(ctx context.Context, contentID string) (*models.MediaItem, error)
}

// MatchFolderLookup resolves the primary library folder for a content ID.
type MatchFolderLookup interface {
	GetFolderIDForItem(ctx context.Context, contentID string) (int, error)
	GetFolderIDsForItem(ctx context.Context, contentID string) ([]int, error)
}

// MatchGroupLookup reads the scanner's identity for the content group of an
// item's files in a library folder.
type MatchGroupLookup interface {
	GetForItem(ctx context.Context, folderID int, contentID string) (*models.ScannedMediaGroup, error)
}

// MatchMetadataService exposes search and process operations needed by the
// admin match endpoints.
type MatchMetadataService interface {
	PrepareSeriesMatch(context.Context, *models.MediaItem, int, []int, map[string]string) (*metadata.SeriesMatchTarget, error)
	RequestMatchRefresh(context.Context, string, int)
	SearchAndNormalize(ctx context.Context, query metadata.SearchQuery, folderID int) ([]metadata.MatchCandidate, error)
	Process(ctx context.Context, req metadata.ProcessRequest) (*metadata.ProcessResult, error)
}

// AdminMatchHandler handles the explicit match search and apply endpoints
// used by the admin match-repair UI.
type AdminMatchHandler struct {
	items    MatchItemLookup
	folders  MatchFolderLookup
	metadata MatchMetadataService
	EventBus cache.EventBus
	// Groups supplies AdminItemMatchHints; without it the hints are empty.
	Groups MatchGroupLookup
	Split  *AdminSplitHandler
}

// NewAdminMatchHandler creates a handler for admin match search/apply endpoints.
func NewAdminMatchHandler(
	items MatchItemLookup,
	folders MatchFolderLookup,
	metadataSvc MatchMetadataService,
) *AdminMatchHandler {
	return &AdminMatchHandler{
		items:    items,
		folders:  folders,
		metadata: metadataSvc,
	}
}

// --- Request/Response types ---

type matchSearchRequest struct {
	Title       string            `json:"title"`
	Year        int               `json:"year"`
	ImdbID      string            `json:"imdb_id"`
	TmdbID      string            `json:"tmdb_id"`
	TvdbID      string            `json:"tvdb_id"`
	ProviderIDs map[string]string `json:"provider_ids,omitempty"`
	LibraryID   *int              `json:"library_id,omitempty"`
}

type matchSearchResponse struct {
	Candidates []metadata.MatchCandidate `json:"candidates"`
}

type matchApplyRequest struct {
	ProviderIDs map[string]string `json:"provider_ids"`
	LibraryID   *int              `json:"library_id,omitempty"`
}

type matchApplyResponse struct {
	ContentID string `json:"content_id"`
	Updated   bool   `json:"updated"`
}

type AdminMatchSearchResult = matchSearchResponse
type AdminMatchSearchRequest = matchSearchRequest

func (h *AdminMatchHandler) SearchAdminItemMatches(ctx context.Context, contentID string, req AdminMatchSearchRequest) (AdminMatchSearchResult, error) {
	// The item supplies the content type and the title fallback.
	item, folderID, err := h.matchTarget(ctx, contentID, req.LibraryID, "search")
	if err != nil {
		return AdminMatchSearchResult{}, err
	}

	// Build the search query from the request. An empty title falls back to
	// the item's; an absent year stays absent, because the stored year belongs
	// to the current match, which is the one an admin is usually correcting.
	query := metadata.SearchQuery{
		Title:       req.Title,
		Year:        req.Year,
		ContentType: item.Type,
		ProviderIDs: normalizeMatchProviderIDs(req.ProviderIDs),
	}
	if query.Title == "" {
		query.Title = item.Title
	}

	// Inject any provider IDs from the request.
	setMatchProviderID(query.ProviderIDs, "imdb", req.ImdbID)
	setMatchProviderID(query.ProviderIDs, "tmdb", req.TmdbID)
	setMatchProviderID(query.ProviderIDs, "tvdb", req.TvdbID)

	candidates, err := h.metadata.SearchAndNormalize(ctx, query, folderID)
	if err != nil {
		slog.ErrorContext(ctx, "admin match: search failed", "component", "api", "content_id", contentID, "error", err)
		return AdminMatchSearchResult{}, apiError(http.StatusInternalServerError, "internal_error", "Metadata search failed")
	}

	return AdminMatchSearchResult{Candidates: candidates}, nil
}

// AdminMatchHints is what the scanner read from an item's folder and file
// names: the search Match Item suggests instead of the item's current, often
// wrong, metadata. Empty fields mean the scanner found nothing for them.
type AdminMatchHints struct {
	Title       string
	Year        int
	ProviderIDs map[string]string
}

// AdminItemMatchHints returns the title, year and provider IDs the scanner
// parsed for the content group of the item's files in the resolved library.
func (h *AdminMatchHandler) AdminItemMatchHints(ctx context.Context, contentID string, libraryID *int) (AdminMatchHints, error) {
	_, folderID, err := h.matchTarget(ctx, contentID, libraryID, "hints")
	if err != nil {
		return AdminMatchHints{}, err
	}
	if h.Groups == nil || folderID <= 0 {
		return AdminMatchHints{}, nil
	}
	group, err := h.Groups.GetForItem(ctx, folderID, contentID)
	if err != nil {
		slog.ErrorContext(ctx, "admin match: scanned group lookup failed", "component", "api", "content_id", contentID, "folder_id", folderID, "error", err)
		return AdminMatchHints{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to read the scanned identity")
	}
	if group == nil {
		return AdminMatchHints{}, nil
	}
	hints := AdminMatchHints{
		Title:       strings.TrimSpace(group.BaseTitle),
		Year:        group.BaseYear,
		ProviderIDs: map[string]string{},
	}
	setMatchProviderID(hints.ProviderIDs, "tmdb", group.TmdbID)
	setMatchProviderID(hints.ProviderIDs, "imdb", group.ImdbID)
	setMatchProviderID(hints.ProviderIDs, "tvdb", group.TvdbID)
	return hints, nil
}

type AdminMatchApplyResult = matchApplyResponse
type AdminMatchApplyRequest = matchApplyRequest

func (h *AdminMatchHandler) ApplyAdminItemMatch(ctx context.Context, contentID string, req AdminMatchApplyRequest) (AdminMatchApplyResult, error) {
	// Normalize keys and values the same way the search endpoint does so a
	// caller-supplied key like "TMDB" or " tmdb " cannot bypass downstream
	// provider-id handling (e.g. stale-ID suppression in metadata.Process).
	providerIDs := normalizeMatchProviderIDs(req.ProviderIDs)
	if len(providerIDs) == 0 {
		return AdminMatchApplyResult{}, apiError(http.StatusBadRequest, "bad_request", "At least one provider ID is required")
	}

	item, folderID, err := h.matchTarget(ctx, contentID, req.LibraryID, "apply")
	if err != nil {
		return AdminMatchApplyResult{}, err
	}
	if h.Split != nil && req.LibraryID != nil && item.Type == itemTypeSeries {
		ctx = metadata.WithNewMatchRefresh(ctx)
		targetID, err := h.Split.splitSeriesMatch(ctx, item, folderID, providerIDs)
		if err != nil {
			return AdminMatchApplyResult{}, splitTransactionError(ctx, err)
		}
		if targetID != "" {
			contentID = targetID
		}
	}
	folderIDStr := ""
	if folderID > 0 {
		folderIDStr = fmt.Sprintf("%d", folderID)
	}

	result, err := h.metadata.Process(ctx, metadata.ProcessRequest{
		ContentID:   contentID,
		ProviderIDs: providerIDs,
		FolderID:    folderIDStr,
		Mode:        metadata.ModeIdentify,
	})
	if item.ContentID != contentID && (err != nil || result == nil || !result.Updated) {
		return h.savedSplitMatch(ctx, item.ContentID, contentID, folderID, result, err)
	}
	if err != nil {
		// A failed Identify that moved the item before it failed returns the
		// ID the item has now.
		changed := []string{contentID}
		if result != nil {
			changed = append(changed, result.ContentID)
		}
		if errors.Is(err, access.ErrMetadataCurationScope) {
			if result != nil {
				h.publishChanged(ctx, changed...)
			}
			return AdminMatchApplyResult{}, metadataCurationForbidden()
		}
		slog.ErrorContext(ctx, "admin match: apply failed", "component", "api", "content_id", contentID, "error", err)
		// Process may have written the item before it failed.
		h.publishChanged(ctx, changed...)
		return AdminMatchApplyResult{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to apply match")
	}
	h.publishChanged(ctx, contentID, result.ContentID)

	return AdminMatchApplyResult{
		ContentID: result.ContentID,
		Updated:   result.Updated,
	}, nil
}

func (h *AdminMatchHandler) publishChanged(ctx context.Context, contentIDs ...string) {
	publishCatalogItemChanged(ctx, h.EventBus, withBooks(ctx, h.items, contentIDs...)...)
}

// A committed split is a saved match even if subsequent enrichment
// failed. Give the client the destination and retry eligible failures.
func (h *AdminMatchHandler) savedSplitMatch(ctx context.Context, sourceID, contentID string, folderID int, result *metadata.ProcessResult, err error) (AdminMatchApplyResult, error) {
	if result != nil && result.ContentID != "" {
		contentID = result.ContentID
	}
	if errors.Is(err, access.ErrMetadataCurationScope) {
		// The split already committed, but an additional metadata write
		// was refused. Never retry it or reveal an inaccessible destination.
		if !h.canFollowSavedMatch(ctx, contentID, folderID) {
			return AdminMatchApplyResult{}, metadataCurationForbidden()
		}
		return AdminMatchApplyResult{ContentID: contentID, Updated: true}, nil
	}
	h.metadata.RequestMatchRefresh(ctx, contentID, folderID)
	publishCatalogItemChanged(ctx, h.EventBus, sourceID, contentID)
	return AdminMatchApplyResult{ContentID: contentID, Updated: true}, nil
}

func (h *AdminMatchHandler) canFollowSavedMatch(ctx context.Context, id string, folderID int) bool {
	if h.folders == nil || !access.HasMetadataCurationAuthorizer(ctx) {
		return false
	}
	folders, err := h.folders.GetFolderIDsForItem(ctx, id)
	return err == nil && slices.Contains(folders, folderID) && access.AuthorizeMetadataCurationLibraries(ctx, folders) == nil
}

func normalizeMatchProviderIDs(input map[string]string) map[string]string {
	out := make(map[string]string, len(input))
	for provider, providerID := range input {
		setMatchProviderID(out, provider, providerID)
	}
	return out
}

func setMatchProviderID(providerIDs map[string]string, provider string, providerID string) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	providerID = strings.TrimSpace(providerID)
	if provider == "" || providerID == "" {
		return
	}
	providerIDs[provider] = providerID
}

// PoolFolderLookup implements MatchFolderLookup using a direct pgx pool query
// against the media_item_libraries table.
type PoolFolderLookup struct {
	Pool *pgxpool.Pool
}

// GetFolderIDForItem returns the first library folder ID associated with the
// given content ID.
func (l *PoolFolderLookup) GetFolderIDForItem(ctx context.Context, contentID string) (int, error) {
	var folderID int
	err := l.Pool.QueryRow(ctx,
		`SELECT media_folder_id FROM media_item_libraries WHERE content_id = $1 ORDER BY media_folder_id ASC LIMIT 1`,
		contentID,
	).Scan(&folderID)
	if err != nil {
		return 0, fmt.Errorf("looking up folder for item %s: %w", contentID, err)
	}
	return folderID, nil
}

// GetFolderIDsForItem returns every library that holds the item, including one
// that hides it because its book format is switched off: callers authorize
// curation against the whole set.
func (l *PoolFolderLookup) GetFolderIDsForItem(ctx context.Context, contentID string) ([]int, error) {
	rows, err := l.Pool.Query(ctx,
		`SELECT media_folder_id FROM `+catalog.LibraryMembershipsWithHidden+` held WHERE content_id = $1 ORDER BY media_folder_id ASC`,
		contentID,
	)
	if err != nil {
		return nil, fmt.Errorf("looking up folders for item %s: %w", contentID, err)
	}
	defer rows.Close()

	var folderIDs []int
	for rows.Next() {
		var folderID int
		if scanErr := rows.Scan(&folderID); scanErr != nil {
			return nil, fmt.Errorf("scanning folder for item %s: %w", contentID, scanErr)
		}
		folderIDs = append(folderIDs, folderID)
	}
	return folderIDs, rows.Err()
}

var (
	errInvalidMatchLibrary   = apiError(http.StatusBadRequest, "bad_request", "Invalid library_id")
	errAmbiguousMatchLibrary = apiError(http.StatusBadRequest, "bad_request", "library_id is required for items in multiple libraries")
	errMatchBook             = apiError(http.StatusBadRequest, "bad_request", "A book has no match of its own. Match one of its audiobooks or ebooks instead.")
	errMatchFolderLookup     = apiError(http.StatusInternalServerError, "internal_error", "Failed to resolve the item's library")
)

// matchTarget loads the item and resolves the library folder a match action
// runs in, mapping failures to API errors.
func (h *AdminMatchHandler) matchTarget(ctx context.Context, contentID string, libraryID *int, action string) (*models.MediaItem, int, error) {
	item, err := h.items.GetByID(ctx, contentID)
	if err != nil {
		slog.WarnContext(ctx, "admin match: item not found", "component", "api", "action", action, "content_id", contentID, "error", err)
		return nil, 0, apiError(http.StatusNotFound, "not_found", "Item not found")
	}
	if item.Type == itemTypeBook {
		return nil, 0, errMatchBook
	}
	folderID, err := h.resolveMatchFolderID(ctx, contentID, libraryID)
	switch {
	case err == nil:
		return item, folderID, nil
	case errors.Is(err, errAmbiguousMatchLibrary):
		return nil, 0, errAmbiguousMatchLibrary
	case errors.Is(err, errInvalidMatchLibrary):
		slog.WarnContext(ctx, "admin match: resolve folder failed", "component", "api", "action", action, "content_id", contentID, "error", err)
		return nil, 0, errInvalidMatchLibrary
	default:
		slog.ErrorContext(ctx, "admin match: folder lookup failed", "component", "api", "action", action, "content_id", contentID, "error", err)
		return nil, 0, errMatchFolderLookup
	}
}

func (h *AdminMatchHandler) resolveMatchFolderID(ctx context.Context, contentID string, requestedLibraryID *int) (int, error) {
	if h.folders == nil {
		if requestedLibraryID != nil && *requestedLibraryID > 0 {
			return *requestedLibraryID, nil
		}
		return 0, nil
	}
	if requestedLibraryID != nil && *requestedLibraryID <= 0 {
		return 0, errInvalidMatchLibrary
	}
	folderIDs, err := h.folders.GetFolderIDsForItem(ctx, contentID)
	if err != nil {
		return 0, err
	}
	if requestedLibraryID != nil {
		if slices.Contains(folderIDs, *requestedLibraryID) {
			return *requestedLibraryID, nil
		}
		return 0, errInvalidMatchLibrary
	}
	switch len(folderIDs) {
	case 0:
		return 0, nil
	case 1:
		return folderIDs[0], nil
	default:
		return 0, errAmbiguousMatchLibrary
	}
}
