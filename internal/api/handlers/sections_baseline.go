package handlers

import (
	"context"
	"log/slog"
	"net/http"
	"slices"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

type sectionScopeLister interface {
	ListByScope(ctx context.Context, scope string, libraryID *int) ([]*sections.PageSection, error)
	ListByScopeAll(ctx context.Context, scope string, libraryID *int) ([]*sections.PageSection, error)
}

// ProfileSectionBaseline is one page's server-defined rows before profile
// overrides are applied, used for home layout export snapshots and import
// previews.
type ProfileSectionBaseline struct {
	// SectionIDs holds every server section ID on this page in a library the
	// acting profile is allowed: stored rows (enabled and disabled) plus
	// fallback defaults when no stored row is enabled, or the rows of the page
	// the profile froze. Rows tied to libraries
	// the profile isn't allowed are left out, so the list reveals nothing
	// about them; libraries the profile hid from its own browsing still count.
	SectionIDs []string
	// VisibleSections holds the pre-override active server sections permitted
	// by the acting profile's access policy, in display order.
	VisibleSections []sections.ResolvedSection
}

func (h *SectionHandler) lister() sectionScopeLister {
	if h.sectionLister != nil {
		return h.sectionLister
	}
	return h.repo
}

// activeAdminSections returns the enabled admin sections for a page, falling
// back to the same default sections as the Home and library feeds when no
// stored row is enabled.
func (h *SectionHandler) activeAdminSections(ctx context.Context, scope string, libraryID *int) ([]*sections.PageSection, error) {
	enabled, err := h.lister().ListByScope(ctx, scope, libraryID)
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to load sections")
	}
	return h.fallbackAdminSectionsIfEmpty(ctx, scope, libraryID, enabled)
}

func (h *SectionHandler) fallbackAdminSectionsIfEmpty(ctx context.Context, scope string, libraryID *int, enabled []*sections.PageSection) ([]*sections.PageSection, error) {
	if len(enabled) > 0 {
		return enabled, nil
	}
	if scope == adminSectionScopeHome {
		defaults, err := h.defaultHomeSections(ctx)
		if err != nil {
			return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to load sections")
		}
		return defaults, nil
	}
	if scope == adminSectionScopeLibrary && libraryID != nil {
		defaults, err := h.defaultLibrarySections(ctx, *libraryID)
		if err != nil {
			slog.WarnContext(ctx, "loading typed library section defaults", "component", "api", "library_id", *libraryID, "error", err)
			return sections.DefaultLibrarySections(libraryID), nil
		}
		return defaults, nil
	}
	return enabled, nil
}

// livePage returns the administrator's current page: the enabled sections, or
// the default ones when none is enabled, and the stored disabled ones.
func (h *SectionHandler) livePage(ctx context.Context, scope string, libraryID *int) (sections.SelectedPage, error) {
	var page sections.SelectedPage
	if h.sectionLister == nil && h.repo == nil {
		return page, nil
	}
	stored, err := h.lister().ListByScopeAll(ctx, scope, libraryID)
	if err != nil {
		return page, apiError(http.StatusInternalServerError, "internal_error", "Failed to load sections")
	}
	for _, s := range stored {
		if s.Enabled {
			page.Rows = append(page.Rows, s)
		} else {
			page.Disabled = append(page.Disabled, s)
		}
	}
	page.Rows, err = h.fallbackAdminSectionsIfEmpty(ctx, scope, libraryID, page.Rows)
	return page, err
}

// baselinePage returns the server page the profile's layout builds on, with
// the live page's disabled rows. A frozen page has none.
func (h *SectionHandler) baselinePage(ctx context.Context, userID int, profileID, scope string, libraryID *int) (sections.SelectedPage, error) {
	if h.StoreProvider != nil && profileID != "" {
		store, err := h.StoreProvider.ForUser(ctx, userID)
		var saved userstore.SectionPage
		if err == nil {
			saved, err = store.ReadSectionPage(ctx, profileID, scope, libraryKey(libraryID))
		}
		if err != nil {
			slog.ErrorContext(ctx, "loading section freeze for baseline", "component", "api", "scope", scope, "error", err)
			return sections.SelectedPage{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to load sections")
		}
		if page, frozen, err := frozenServerPage(ctx, saved.Freeze, scope, libraryID); err != nil || frozen {
			return page, err
		}
	}
	return h.livePage(ctx, scope, libraryID)
}

// GetProfileSectionBaseline returns a page's pre-override server section
// baseline for the acting profile. Access filtering matches the Home feed:
// request scope first, else fail-closed policy lookup.
func (h *SectionHandler) GetProfileSectionBaseline(ctx context.Context, userID int, profileID, scope string, libraryID *int) (ProfileSectionBaseline, error) {
	if scope == adminSectionScopeLibrary {
		if libraryID == nil {
			return ProfileSectionBaseline{}, apiError(http.StatusBadRequest, "bad_request", "Library ID is required")
		}
		if err := h.requireViewableLibrary(ctx, *libraryID); err != nil {
			return ProfileSectionBaseline{}, err
		}
	}

	page, err := h.baselinePage(ctx, userID, profileID, scope, libraryID)
	if err != nil {
		return ProfileSectionBaseline{}, err
	}

	accessFilter, err := h.sectionBaselineAccessFilter(ctx, userID)
	if err != nil {
		return ProfileSectionBaseline{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to resolve section access")
	}

	return profileSectionBaselineOf(page, accessFilter, allowedLibrariesFilter(ctx, accessFilter)), nil
}

// GetAccountProfileSectionBaseline is GetProfileSectionBaseline for a profile
// of any account, under viewer, that profile's own resolved scope, rather than
// the caller's: the administrator reads the baseline the profile would read.
// It answers 404 not_found when the profile does not belong to the account or
// the library page is one the profile cannot open.
func (h *SectionHandler) GetAccountProfileSectionBaseline(ctx context.Context, q SectionOverridesQuery, libraryID *int, viewer access.Scope) (ProfileSectionBaseline, error) {
	if err := h.requireAccountProfile(ctx, q.UserID, q.ProfileID); err != nil {
		return ProfileSectionBaseline{}, err
	}
	if q.Scope == adminSectionScopeLibrary {
		if libraryID == nil {
			return ProfileSectionBaseline{}, apiError(http.StatusBadRequest, "bad_request", "Library ID is required")
		}
		if !scopeCanAccessLibrary(viewer, *libraryID) {
			return ProfileSectionBaseline{}, apiError(http.StatusNotFound, "not_found", "Library not found")
		}
		if err := requireEnabledLibrary(ctx, h.FolderRepo, *libraryID); err != nil {
			return ProfileSectionBaseline{}, err
		}
	}

	page, err := h.baselinePage(ctx, q.UserID, q.ProfileID, q.Scope, libraryID)
	if err != nil {
		return ProfileSectionBaseline{}, err
	}
	accessFilter := baselineAccessFilterOf(viewer)
	return profileSectionBaselineOf(page, accessFilter, allowedLibrariesFilterOf(accessFilter, viewer.HiddenLibraryIDs)), nil
}

// profileSectionBaselineOf builds a page's baseline: the visible rows under accessFilter, and the token
// ids of the rows tokenFilter allows.
func profileSectionBaselineOf(page sections.SelectedPage, accessFilter, tokenFilter catalog.AccessFilter) ProfileSectionBaseline {
	resolved := sections.Resolve(page.Rows, nil)
	visible := filterResolvedSectionsByAccess(resolved, accessFilter)
	if visible == nil {
		visible = []sections.ResolvedSection{}
	}

	return ProfileSectionBaseline{
		SectionIDs:      pageSectionIDs(page, tokenFilter),
		VisibleSections: visible,
	}
}

// allowedLibrariesFilter is filter widened back to every library the profile
// is allowed, including the ones it hid from its own browsing: a row it hid
// that way is still one it knew about, and showing the library again must not
// make that row look new to an import. An unrestricted profile's hidden
// libraries arrive as DisabledLibraryIDs; a restricted one's were taken out
// of AllowedLibraryIDs and kept in the scope's HiddenLibraryIDs.
func allowedLibrariesFilter(ctx context.Context, filter catalog.AccessFilter) catalog.AccessFilter {
	scope, _ := access.GetScope(ctx)
	return allowedLibrariesFilterOf(filter, scope.HiddenLibraryIDs)
}

// allowedLibrariesFilterOf is allowedLibrariesFilter with the scope's hidden
// libraries passed in.
func allowedLibrariesFilterOf(filter catalog.AccessFilter, hidden []int) catalog.AccessFilter {
	filter.DisabledLibraryIDs = nil
	if filter.AllowedLibraryIDs != nil && len(hidden) > 0 {
		filter.AllowedLibraryIDs = append(slices.Clone(filter.AllowedLibraryIDs), hidden...)
	}
	return filter
}

// allowedPageSections keeps the rows the access filter permits, by the same
// rule the Home feed applies to resolved rows.
func allowedPageSections(rows []*sections.PageSection, filter catalog.AccessFilter) []*sections.PageSection {
	out := make([]*sections.PageSection, 0, len(rows))
	for _, s := range rows {
		if s != nil && sectionAllowedByAccess(sections.ResolvedSection{Config: s.Config}, filter) {
			out = append(out, s)
		}
	}
	return out
}

func (h *SectionHandler) sectionBaselineAccessFilter(ctx context.Context, userID int) (catalog.AccessFilter, error) {
	if scope, ok := access.GetScope(ctx); ok {
		return baselineAccessFilterOf(scope), nil
	}
	return h.accountAccessFilter(ctx, userID)
}

// baselineAccessFilterOf is the access a page's baseline applies for a
// viewer scope: its libraries and limits, with no identity.
func baselineAccessFilterOf(scope access.Scope) catalog.AccessFilter {
	return catalog.AccessFilter{
		AllowedLibraryIDs:  scope.AllowedLibraryIDs,
		DisabledLibraryIDs: scope.DisabledLibraryIDs,
		MaturityLimits:     scope.MaturityLimits,
		MaxPlaybackQuality: scope.MaxPlaybackQuality,
	}
}

// accountAccessFilter is the library access of the account's own policy, with
// no request scope: the filter for a page of a profile the caller does not
// hold, whose context scope is the caller's.
func (h *SectionHandler) accountAccessFilter(ctx context.Context, userID int) (catalog.AccessFilter, error) {
	if h.UserRepo == nil {
		return catalog.AccessFilter{}, nil
	}
	user, err := h.UserRepo.GetByID(ctx, userID)
	if err != nil {
		slog.ErrorContext(ctx, "looking up user for section baseline access", "component", "api", "error", err)
		return catalog.AccessFilter{}, err
	}
	if user == nil {
		return catalog.AccessFilter{}, nil
	}
	effective, err := access.EffectivePolicyForUser(ctx, user, h.AccessGroups)
	if err != nil {
		slog.ErrorContext(ctx, "resolving user policy for section baseline access", "component", "api", "error", err)
		return catalog.AccessFilter{}, err
	}
	return catalog.AccessFilter{AllowedLibraryIDs: effective.LibraryIDs}, nil
}

// pageSectionIDs is the id of every row of the page, shown or not, that the
// access filter permits.
func pageSectionIDs(page sections.SelectedPage, filter catalog.AccessFilter) []string {
	ids := []string{}
	for _, rows := range [][]*sections.PageSection{page.Rows, page.Disabled} {
		for _, s := range allowedPageSections(rows, filter) {
			if s.ID != "" && !slices.Contains(ids, s.ID) {
				ids = append(ids, s.ID)
			}
		}
	}
	return ids
}
