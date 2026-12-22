package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/imagesize"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/sections/recipes"
)

const (
	adminSectionScopeHome    = "home"
	adminSectionScopeLibrary = "library"
	adminSectionPreviewTitle = "preview"
)

type AdminSection = sectionResponse
type AdminSectionCreate = createSectionRequest
type AdminSectionUpdate = updateSectionRequest
type AdminSectionRestore = restoreDefaultsRequest
type AdminSectionBulkCreate = bulkCreateSectionRequest
type AdminSectionBulkResult = bulkCreateSectionResponse
type AdminSectionPreviewRequest = previewRequest

// AdminSectionPreviewResult is a preview sample plus each item's presigned
// poster URL keyed by content ID. Items without a poster have no entry.
type AdminSectionPreviewResult struct {
	Items      []*models.MediaItem
	TotalCount int
	PosterURLs map[string]string
	// Collections are a row of collections' cards.
	Collections []sections.CollectionCard
}
type adminSectionRevisionKey struct{}

func WithAdminSectionExpectedRevision(ctx context.Context, revision int64) context.Context {
	return context.WithValue(ctx, adminSectionRevisionKey{}, revision)
}
func adminSectionExpectedRevision(ctx context.Context) *int64 {
	if v, ok := ctx.Value(adminSectionRevisionKey{}).(int64); ok {
		return new(v)
	}
	return nil
}

type AdminSectionOrderView struct {
	Scope      string
	LibraryID  *int
	OrderedIDs []string
	Revision   int64
}
type AdminSectionCapabilitiesView struct {
	ResetProfiles bool
	Preview       bool
}

func (h *SectionHandler) AdminSectionCapabilities(ctx context.Context) AdminSectionCapabilitiesView {
	return AdminSectionCapabilitiesView{ResetProfiles: h.repo != nil && h.canResetAllSectionProfileOverrides(), Preview: h.previewFetcher != nil || h.fetcher != nil}
}

func (h *SectionHandler) CreateAdminSection(ctx context.Context, req AdminSectionCreate) (AdminSection, error) {
	var none AdminSection
	if req.Title == "" || req.SectionType == "" {
		return none, apiError(http.StatusBadRequest, "bad_request", "Title and section_type are required")
	}

	if !sections.ValidSectionTypes[sections.SectionType(req.SectionType)] {
		return none, apiError(http.StatusBadRequest, "bad_request", "Invalid section_type")
	}
	if refusesNewRow(req.SectionType) {
		return none, newRowRefusedError(req.SectionType)
	}

	scope := req.Scope
	if scope == "" {
		scope = adminSectionScopeHome
	}

	if msg, ok := validateSectionScope(scope, req.LibraryID); !ok {
		return none, apiError(http.StatusBadRequest, "bad_request", msg)
	}

	if msg, ok := validateSectionConfig(sections.SectionType(req.SectionType), req.Config); !ok {
		return none, apiError(http.StatusBadRequest, "bad_request", msg)
	}
	if req.ValidateRecipe {
		if msg, ok := validateRecipeConfig(sections.SectionType(req.SectionType), req.Config); !ok {
			return none, apiError(http.StatusBadRequest, "bad_request", msg)
		}
	}

	sec := &sections.PageSection{
		Scope:       scope,
		LibraryID:   req.LibraryID,
		Position:    req.Position,
		SectionType: sections.SectionType(req.SectionType),
		Title:       req.Title,
		Featured:    req.Featured && sections.CanBeHero(sections.SectionType(req.SectionType)),
		ItemLimit:   req.ItemLimit,
		Config:      req.Config,
		Enabled:     req.Enabled,
	}
	sec.WebOnly = sec.Featured && req.WebOnly
	if sec.Scope == "" {
		sec.Scope = adminSectionScopeHome
	}
	if sec.ItemLimit <= 0 {
		sec.ItemLimit = sections.DefaultItemLimit
	}

	created, err := h.repo.Create(ctx, sec)
	if err != nil {
		return none, err
	}
	if created.SectionType == sections.SectionSeasonalThemed && created.Enabled {
		h.refreshSeasonalLists(ctx, created.Config)
	}

	return toSectionResponse(created), nil
}

func (h *SectionHandler) RestoreAdminSections(ctx context.Context, req AdminSectionRestore) ([]AdminSection, error) {
	var none []AdminSection
	if req.Scope == "" {
		req.Scope = adminSectionScopeHome
	}
	if req.Scope != adminSectionScopeHome && req.Scope != adminSectionScopeLibrary {
		return none, apiError(http.StatusBadRequest, "bad_request", "Scope must be 'home' or 'library'")
	}
	if req.Scope == adminSectionScopeLibrary && req.LibraryID == nil {
		return none, apiError(http.StatusBadRequest, "bad_request", "library_id is required for library scope")
	}
	if req.Scope == adminSectionScopeHome && req.LibraryID != nil {
		return none, apiError(http.StatusBadRequest, "bad_request", "library_id must not be set for home scope")
	}

	if req.ResetProfiles && !h.canResetAllSectionProfileOverrides() {
		return none, apiError(http.StatusNotImplemented, "capability_unsupported", "Resetting all profile section overrides is unavailable for this user store")
	}

	var defaults []*sections.PageSection
	var err error
	if req.Scope == adminSectionScopeHome {
		defaults, err = h.defaultHomeSections(ctx)
		if err != nil {
			slog.ErrorContext(ctx, "loading default home sections", "component", "api", "error", err)
			return none, apiError(http.StatusInternalServerError, "internal_error", "Failed to load libraries")
		}
	} else {
		defaults, err = h.defaultLibrarySections(ctx, *req.LibraryID)
		if err != nil {
			if errors.Is(err, catalog.ErrFolderNotFound) {
				return none, apiError(http.StatusNotFound, "not_found", "Library not found")
			}
			slog.ErrorContext(ctx, "loading default library sections", "component", "api", "library_id", *req.LibraryID, "error", err)
			return none, apiError(http.StatusInternalServerError, "internal_error", "Failed to load library")
		}
	}

	var created []*sections.PageSection
	if expected := adminSectionExpectedRevision(ctx); expected != nil {
		created, err = h.repo.RestoreDefaultsIfRevision(ctx, req.Scope, req.LibraryID, defaults, *expected, req.ResetProfiles)
	} else {
		created, err = h.repo.RestoreDefaultsWithProfileReset(ctx, req.Scope, req.LibraryID, defaults, req.ResetProfiles)
	}
	if err != nil {
		slog.ErrorContext(ctx, "restoring default sections", "component", "api", "scope", req.Scope, "error", err)
		return none, err
	}

	resp := sectionListResponse{Sections: make([]sectionResponse, 0, len(created))}
	for _, s := range created {
		resp.Sections = append(resp.Sections, toSectionResponse(s))
	}
	return resp.Sections, nil
}

func (h *SectionBulkHandler) BulkCreateAdminSections(ctx context.Context, req AdminSectionBulkCreate) (AdminSectionBulkResult, error) {
	var none AdminSectionBulkResult
	scope := req.Scope
	if scope == "" {
		scope = adminSectionScopeHome
	}

	// Validate scope.
	switch scope {
	case adminSectionScopeHome, adminSectionScopeLibrary:
	default:
		return none, apiError(http.StatusBadRequest, "bad_request", "scope must be 'home' or 'library'")
	}

	// Library scope requires at least one library_id.
	if scope == adminSectionScopeLibrary && len(req.LibraryIDs) == 0 {
		return none, apiError(http.StatusBadRequest, "bad_request", "library_ids must not be empty for library scope")
	}

	// Validate section_type via recipe registry (catches unknown types and invalid config).
	if req.SectionType == "" {
		return none, apiError(http.StatusBadRequest, "bad_request", "section_type is required")
	}
	rec, ok := recipes.Get(req.SectionType)
	if !ok {
		return none, apiError(http.StatusBadRequest, "bad_request", "unknown section_type")
	}
	if refusesNewRow(req.SectionType) {
		return none, newRowRefusedError(req.SectionType)
	}
	if err := rec.Validate(req.Config); err != nil {
		return none, apiError(http.StatusBadRequest, "bad_request", err.Error())
	}
	// Bulk create stores what single-row create stores, so it runs the same check.
	if msg, ok := validateSectionConfig(sections.SectionType(req.SectionType), req.Config); !ok {
		return none, apiError(http.StatusBadRequest, "bad_request", msg)
	}
	req.Featured = req.Featured && sections.CanBeHero(sections.SectionType(req.SectionType))

	itemLimit := req.ItemLimit
	if itemLimit <= 0 {
		itemLimit = sections.DefaultItemLimit
	}

	// Build the rows to insert.
	var rows []*sections.PageSection

	switch scope {
	case adminSectionScopeHome:
		rows = append(rows, &sections.PageSection{
			Scope:       adminSectionScopeHome,
			LibraryID:   nil,
			SectionType: sections.SectionType(req.SectionType),
			Title:       req.Title,
			Featured:    req.Featured,
			ItemLimit:   itemLimit,
			Config:      req.Config,
			Enabled:     req.Enabled,
		})
	case adminSectionScopeLibrary:
		for _, libID := range req.LibraryIDs {
			id := libID
			rows = append(rows, &sections.PageSection{
				Scope:       adminSectionScopeLibrary,
				LibraryID:   &id,
				SectionType: sections.SectionType(req.SectionType),
				Title:       req.Title,
				Featured:    req.Featured,
				ItemLimit:   itemLimit,
				Config:      req.Config,
				Enabled:     req.Enabled,
			})
		}
	}

	if err := h.Repo.CreateMany(ctx, rows); err != nil {
		return none, err
	}

	return bulkCreateSectionResponse{Created: len(rows)}, nil
}

func (h *SectionHandler) PreviewAdminSection(ctx context.Context, req AdminSectionPreviewRequest) (AdminSectionPreviewResult, error) {
	preview, err := h.previewAdminSection(ctx, req, AccessFilterFromContext(ctx, ""))
	if err != nil {
		return AdminSectionPreviewResult{}, err
	}
	return AdminSectionPreviewResult{Items: preview.Items, TotalCount: preview.TotalCount, PosterURLs: h.previewPosterURLs(ctx, preview.Items), Collections: preview.collections}, nil
}

// previewPosterURLs presigns each item's poster at the variant a live row
// serves by default, so a preview shows the image the saved row will show.
func (h *SectionHandler) previewPosterURLs(ctx context.Context, items []*models.MediaItem) map[string]string {
	if h.DetailSvc == nil {
		return nil
	}
	posterPaths := make(map[string]string, len(items))
	paths := make([]string, 0, len(items))
	for _, item := range items {
		if item == nil {
			continue
		}
		path := sizedPosterPath(item.PosterPath, imagesize.Unset)
		if path == "" || path == "-" {
			continue
		}
		posterPaths[item.ContentID] = path
		if !slices.Contains(paths, path) {
			paths = append(paths, path)
		}
	}
	resolved := h.DetailSvc.PresignURLsWithExpiry(ctx, paths, requestVariantHint("featured", imagesize.Unset))
	out := make(map[string]string, len(posterPaths))
	for contentID, path := range posterPaths {
		if url := resolved[path].URL; url != "" {
			out[contentID] = url
		}
	}
	return out
}

// previewAdminSection is shared with the frozen /api/v1 preview, which
// serializes previewResponse as is.
func (h *SectionHandler) previewAdminSection(ctx context.Context, req AdminSectionPreviewRequest, filter catalog.AccessFilter) (previewResponse, error) {
	if err := validateSectionPreview(req, false); err != nil {
		return previewResponse{}, err
	}
	return h.fetchSectionPreview(ctx, req, apimw.GetUserID(ctx), apimw.GetProfileID(ctx), filter, nil, false, false)
}

// validateSectionPreview refuses a preview whose recipe or config cannot be
// saved: preview rejects what save rejects, so a config that cannot be saved
// answers 400 here instead of failing in the fetcher as a 500. profileRow
// checks the config as a row a profile builds; see validateSectionConfigFor.
func validateSectionPreview(req AdminSectionPreviewRequest, profileRow bool) error {
	rec, ok := recipes.Get(req.SectionType)
	if !ok {
		return apiError(http.StatusBadRequest, "unknown_type", "section_type not registered")
	}
	if err := rec.Validate(req.Config); err != nil {
		return apiError(http.StatusBadRequest, "invalid_config", err.Error())
	}
	if msg, ok := validateSectionConfigFor(sections.SectionType(req.SectionType), req.Config, profileRow); !ok {
		return apiError(http.StatusBadRequest, "invalid_config", msg)
	}
	return nil
}

// fetchSectionPreview fetches a validated preview row for the viewer userID
// and profileID under filter. profileRow fetches it as a row the profile
// built, so a row of collections shows the profile's personal collections.
// homeExcluded are the libraries that profile leaves out of Home; nil for the
// admin preview, which shows the row for every profile.
// hideWatched applies Home's hide-watched filter for that profile: a wider
// candidate window, then the titles it has played left out
// (filterWatchedHomeSectionItems).
func (h *SectionHandler) fetchSectionPreview(ctx context.Context, req AdminSectionPreviewRequest, userID int, profileID string, filter catalog.AccessFilter, homeExcluded []int, profileRow, hideWatched bool) (previewResponse, error) {
	var none previewResponse
	limit := req.ItemLimit
	if limit <= 0 || limit > 50 {
		limit = 10
	}

	resolved := sections.ResolvedSection{
		SectionType: sections.SectionType(req.SectionType),
		Title:       adminSectionPreviewTitle,
		ItemLimit:   limit,
		Config:      req.Config,
		IsCustom:    profileRow,
	}

	fetcher := h.previewFetcher
	if fetcher == nil {
		fetcher = h.fetcher
	}
	if fetcher == nil {
		return none, apiError(http.StatusInternalServerError, "preview_unavailable", "section fetcher not configured")
	}

	if req.LibraryID == nil {
		scoped, err := h.scopeHomeRows(ctx, []sections.ResolvedSection{resolved}, homeExcluded, filter)
		if err != nil {
			return none, apiError(http.StatusInternalServerError, "preview_failed", err.Error())
		}
		if len(scoped) == 0 {
			// The row shows no library this viewer can open.
			return previewResponse{Items: []*models.MediaItem{}}, nil
		}
		resolved = scoped[0]
	}

	fetch := resolved
	if hideWatched {
		fetch = homeSectionsForFetch([]sections.ResolvedSection{resolved}, true)[0]
	}
	result, err := fetcher.FetchOne(ctx, fetch, req.LibraryID, req.LibraryIDs, userID, profileID, filter)
	if err != nil {
		return none, apiError(http.StatusInternalServerError, "preview_failed", err.Error())
	}
	if hideWatched {
		result.ResolvedSection = resolved
		states := h.listSectionItemUserStatesFor(ctx, userID, profileID, result.Items)
		result = filterWatchedHomeSectionItems([]sections.SectionWithItems{result}, states)[0]
	}

	items := result.Items
	if items == nil {
		items = []*models.MediaItem{}
	}
	return previewResponse{Items: items, TotalCount: result.TotalCount, collections: result.Collections}, nil
}

func (h *SectionHandler) BulkCreateAdminSections(ctx context.Context, req AdminSectionBulkCreate) (AdminSectionBulkResult, error) {
	return (&SectionBulkHandler{Repo: h.repo}).BulkCreateAdminSections(ctx, req)
}
func (h *SectionHandler) ListAdminSections(ctx context.Context, scope string, library *int) ([]AdminSection, error) {
	if scope == "" {
		scope = adminSectionScopeHome
	}
	if msg, ok := validateSectionScope(scope, library); !ok {
		return nil, apiError(400, "bad_request", msg)
	}
	rows, err := h.repo.ListByScopeAll(ctx, scope, library)
	if err != nil {
		return nil, err
	}
	out := make([]AdminSection, 0, len(rows))
	for _, row := range rows {
		out = append(out, toSectionResponse(row))
	}
	return out, nil
}
func (h *SectionHandler) adminSectionSnapshot(ctx context.Context, id string) (*sections.PageSection, int64, error) {
	before, err := h.repo.SectionRevision(ctx, id)
	if err != nil {
		return nil, 0, err
	}
	row, err := h.repo.GetByID(ctx, id)
	if err != nil {
		return nil, 0, err
	}
	after, err := h.repo.SectionRevision(ctx, id)
	if err != nil {
		return nil, 0, err
	}
	if before != after {
		return nil, 0, sections.ErrSectionRevisionMismatch
	}
	return row, after, nil
}
func (h *SectionHandler) GetAdminSection(ctx context.Context, id string) (AdminSection, int64, error) {
	row, revision, err := h.adminSectionSnapshot(ctx, id)
	if err != nil {
		return AdminSection{}, 0, err
	}
	return toSectionResponse(row), revision, nil
}

func (h *SectionHandler) AdminSectionOrder(ctx context.Context, scope string, library *int) (AdminSectionOrderView, error) {
	var none AdminSectionOrderView
	if scope == "" {
		scope = adminSectionScopeHome
	}
	if msg, ok := validateSectionScope(scope, library); !ok {
		return none, apiError(400, "bad_request", msg)
	}
	before, err := h.repo.ScopeRevision(ctx, scope, library)
	if err != nil {
		return none, err
	}
	rows, err := h.repo.ListByScopeAll(ctx, scope, library)
	if err != nil {
		return none, err
	}
	after, err := h.repo.ScopeRevision(ctx, scope, library)
	if err != nil {
		return none, err
	}
	if before != after {
		return none, sections.ErrSectionRevisionMismatch
	}
	out := AdminSectionOrderView{Scope: scope, LibraryID: library, Revision: after, OrderedIDs: make([]string, 0, len(rows))}
	for _, row := range rows {
		out.OrderedIDs = append(out.OrderedIDs, row.ID)
	}
	return out, nil
}
func (h *SectionHandler) UpdateAdminSection(ctx context.Context, id string, req AdminSectionUpdate) (AdminSection, error) {
	var none AdminSection
	expected := adminSectionExpectedRevision(ctx)
	exact := expected != nil && *expected != -1
	for range 3 {
		existing, revision, err := h.adminSectionSnapshot(ctx, id)
		if errors.Is(err, sections.ErrSectionRevisionMismatch) && !exact {
			continue
		}
		if err != nil {
			return none, err
		}
		if exact && revision != *expected {
			return none, sections.ErrSectionRevisionMismatch
		}
		originalConfig := append(json.RawMessage(nil), existing.Config...)
		originalType := existing.SectionType
		originalFeatured := existing.Featured
		if req.Position != nil {
			existing.Position = *req.Position
		}
		if req.SectionType != "" {
			existing.SectionType = sections.SectionType(req.SectionType)
		}
		if req.Title != "" {
			existing.Title = req.Title
		}
		if req.Featured != nil {
			existing.Featured = *req.Featured
		}
		existing.Featured = existing.Featured && sections.CanBeHero(existing.SectionType)
		if req.ItemLimit != nil {
			existing.ItemLimit = *req.ItemLimit
		}
		if len(req.Config) > 0 {
			existing.Config = req.Config
		}
		if req.Enabled != nil {
			existing.Enabled = *req.Enabled
		}
		// Only a hero row can be kept off the apps, and a row that becomes the
		// hero starts on every client unless this request says otherwise, so
		// a flag an older server left on a demoted row never comes back.
		switch {
		case req.WebOnly != nil:
			existing.WebOnly = *req.WebOnly
		case !originalFeatured:
			existing.WebOnly = false
		}
		existing.WebOnly = existing.WebOnly && existing.Featured
		if !sections.ValidSectionTypes[existing.SectionType] {
			return none, apiError(400, "bad_request", "Invalid section_type")
		}
		if existing.SectionType != originalType && refusesNewRow(string(existing.SectionType)) {
			return none, newRowRefusedError(string(existing.SectionType))
		}
		if msg, ok := validateSectionScope(existing.Scope, existing.LibraryID); !ok {
			return none, apiError(400, "bad_request", msg)
		}
		definitionChanged := existing.SectionType != originalType || !jsonConfigEqual(originalConfig, existing.Config)
		if msg, ok := validateSectionConfig(existing.SectionType, existing.Config); !ok {
			return none, apiError(400, "bad_request", msg)
		}
		// Only a changed type or config runs the recipe check, so a row saved
		// before create ran it can still be moved, renamed or disabled, even
		// when the client echoes its unchanged type and config.
		if req.ValidateRecipe && definitionChanged {
			if msg, ok := validateRecipeConfig(existing.SectionType, existing.Config); !ok {
				return none, apiError(400, "bad_request", msg)
			}
		}

		// PATCH merges into the same version passed to SQL, including wildcard
		// requests. A wildcard may reread and remerge, never replay a stale full row.
		err = h.repo.UpdateIfRevision(ctx, existing, revision)
		if errors.Is(err, sections.ErrSectionRevisionMismatch) && !exact {
			continue
		}
		if err != nil {
			return none, err
		}
		updated, err := h.repo.GetByID(ctx, id)
		if err != nil {
			return none, err
		}
		if updated.SectionType == sections.SectionSeasonalThemed && updated.Enabled {
			h.refreshSeasonalLists(ctx, updated.Config)
		}
		return toSectionResponse(updated), nil
	}
	return none, apiError(http.StatusConflict, "conflict", "The section changed repeatedly; reload it before retrying")
}

func (h *SectionHandler) DeleteAdminSection(ctx context.Context, id string) error {
	existing, err := h.repo.GetByID(ctx, id)
	if err != nil {
		return err
	}
	collectionID := strings.TrimSpace(sections.ParseCollectionConfig(existing.Config).LibraryCollectionID)
	if expected := adminSectionExpectedRevision(ctx); expected != nil {
		err = h.repo.DeleteIfRevision(ctx, id, *expected)
	} else {
		err = h.repo.Delete(ctx, id)
	}
	if err != nil {
		return err
	}
	h.deleteUnreferencedSectionManagedCollection(ctx, collectionID)
	return nil
}
func (h *SectionHandler) ReorderAdminSections(ctx context.Context, scope string, library *int, ids []string) error {
	if scope == "" {
		scope = adminSectionScopeHome
	}
	if msg, ok := validateSectionScope(scope, library); !ok {
		return apiError(400, "bad_request", msg)
	}
	expected := int64(-1)
	if v := adminSectionExpectedRevision(ctx); v != nil {
		expected = *v
	}
	return h.repo.ReorderScopeIfRevision(ctx, scope, library, ids, expected)
}
