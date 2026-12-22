package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// profilePage is one page as one profile's rows are resolved from. Every read
// of a page a profile sees starts here, so none can show the live page to a
// profile that froze it, or an administrator's edit to a locked row.
type profilePage struct {
	// server is the page before the profile's own changes: the live one, or
	// the one the profile froze.
	server sections.SelectedPage
	// rows are server.Rows with each locked row's own copy in place.
	rows      []*sections.PageSection
	overrides []sections.ProfileSectionOverride
}

func newProfilePage(server sections.SelectedPage, saved []userstore.SectionOverride) profilePage {
	// Overrides saved before rows could lock are compared here, on every read,
	// until ClassifySavedOverrides or a save stores the result.
	if slices.ContainsFunc(saved, func(o userstore.SectionOverride) bool { return o.SectionID != "" && o.Lock == nil }) {
		saved = sections.NormalizeOverrides(server, saved, saved, len(saved))
	}
	return profilePage{server: server, rows: sections.ApplyLocks(server.Rows, saved), overrides: sections.OverridesOf(saved)}
}

// settingsRows are the page's rows as the profile customizes them.
func (p profilePage) settingsRows(filter catalog.AccessFilter) []sections.ResolvedSection {
	return settingsRowsByAccess(sections.ResolveForSettings(p.rows, p.overrides), p.rows, filter)
}

// addServerVersions sets each locked row's ServerVersion: the row this page
// would list if the profile unlocked that row alone and kept its position.
func (p profilePage) addServerVersions(rows []sections.ResolvedSection, filter catalog.AccessFilter) {
	locked := map[string]int{} // section id to its index in rows
	for i := range rows {
		if rows[i].Locked {
			locked[rows[i].ID] = i
		}
	}
	if len(locked) == 0 {
		return
	}
	var unlocked profilePage
	for _, row := range p.server.Rows {
		if _, ok := locked[row.ID]; ok {
			unlocked.rows = append(unlocked.rows, row)
		}
	}
	for _, o := range p.overrides {
		if _, ok := locked[o.SectionID]; ok {
			unlocked.overrides = append(unlocked.overrides, sections.ProfileSectionOverride{ID: o.ID, SectionID: o.SectionID, Position: o.Position})
		}
	}
	// The hero is the one thing a row's version takes from the rest of the
	// page, which stays locked. A row out of the profile's reach is never it.
	candidates := slices.Clone(rows)
	for i := range candidates {
		candidates[i].Hidden = candidates[i].Hidden || !sectionAllowedByAccess(candidates[i], filter)
	}
	for _, version := range unlocked.settingsRows(filter) {
		i := locked[version.ID]
		version.Featured = sectionAllowedByAccess(version, filter) && sections.HeroIfReplaced(candidates, i, version)
		rows[i].ServerVersion = &version
	}
}

// loadProfilePage loads a page for the profile, with the live page for no
// profile. It fails closed: an unreadable user store or freeze record must not
// restore a hidden row, replace the profile's choices with the server's, or
// show the live page in place of a frozen one.
func (h *SectionHandler) loadProfilePage(ctx context.Context, userID int, profileID, scope string, libraryID *int) (profilePage, error) {
	var saved userstore.SectionPage
	if h.StoreProvider != nil && profileID != "" {
		store, err := h.StoreProvider.ForUser(ctx, userID)
		if err == nil {
			saved, err = store.ReadSectionPage(ctx, profileID, scope, libraryKey(libraryID))
		}
		if err != nil {
			slog.ErrorContext(ctx, "loading profile section overrides", "component", "api", "scope", scope, "error", err)
			return profilePage{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to load overrides").WithCause(err)
		}
	}
	server, err := h.selectServerPage(ctx, saved.Freeze, scope, libraryID)
	if err != nil {
		return profilePage{}, err
	}
	return newProfilePage(server, saved.Overrides), nil
}

// selectServerPage returns the page of a profile with that freeze record: the
// frozen one, else the live one. The live page's disabled rows are left out.
func (h *SectionHandler) selectServerPage(ctx context.Context, freeze, scope string, libraryID *int) (sections.SelectedPage, error) {
	page, frozen, err := frozenServerPage(ctx, freeze, scope, libraryID)
	if err != nil || frozen {
		return page, err
	}
	rows, err := h.activeAdminSections(ctx, scope, libraryID)
	return sections.SelectedPage{Rows: rows}, err
}

func frozenServerPage(ctx context.Context, freeze, scope string, libraryID *int) (sections.SelectedPage, bool, error) {
	rows, frozen, err := sections.FrozenPage(freeze, scope, libraryID)
	if err != nil {
		slog.ErrorContext(ctx, "reading section freeze", "component", "api", "scope", scope, "error", err)
		return sections.SelectedPage{}, false, apiError(http.StatusInternalServerError, "internal_error", "Failed to load sections")
	}
	return sections.SelectedPage{Rows: rows}, frozen, nil
}

// libraryKey is the store's name for a page's library, empty for Home.
func libraryKey(libraryID *int) string {
	if libraryID == nil {
		return ""
	}
	return strconv.Itoa(*libraryID)
}

// SectionUpdates is whether a profile gets the server's page updates and,
// while it does not, what it would get.
type SectionUpdates struct {
	Enabled  bool
	FrozenAt time.Time
	// Pending lists the pages with changes: Home, then libraries in display
	// order.
	Pending []PendingSectionPage
}

// PendingSectionPage is one page's waiting changes. Name is the library's
// name, empty for Home.
type PendingSectionPage struct {
	Scope     string
	LibraryID *int
	Name      string
	sections.RowChanges
}

// GetSectionUpdates reports the profile's updates switch. filter is the
// profile's access: both sides of the comparison are filtered by it first, so
// a pending change names nothing the profile may not see.
func (h *SectionHandler) GetSectionUpdates(ctx context.Context, userID int, profileID string, filter catalog.AccessFilter) (SectionUpdates, error) {
	store, err := h.sectionUpdatesStore(ctx, userID)
	if err != nil {
		return SectionUpdates{}, err
	}
	saved, err := store.ReadSectionPage(ctx, profileID, adminSectionScopeHome, "")
	if err != nil {
		return SectionUpdates{}, sectionUpdatesError(ctx, err)
	}
	if saved.Freeze == "" {
		return SectionUpdates{Enabled: true}, nil
	}
	frozenAt, err := sections.FrozenAt(saved.Freeze)
	if err != nil {
		return SectionUpdates{}, sectionUpdatesError(ctx, err)
	}
	enumerator, ok := store.(userstore.SectionOverrideEnumerator)
	if !ok {
		return SectionUpdates{}, sectionUpdatesError(ctx, errors.New("section override enumeration is not supported"))
	}
	all, err := enumerator.ListAllSectionOverrides(ctx)
	if err != nil {
		return SectionUpdates{}, sectionUpdatesError(ctx, err)
	}
	live, err := h.repo.ReadServerPages(ctx)
	if err != nil {
		return SectionUpdates{}, sectionUpdatesError(ctx, err)
	}

	updates := SectionUpdates{FrozenAt: frozenAt}
	compare := func(page PendingSectionPage) error {
		frozen, ok, err := frozenServerPage(ctx, saved.Freeze, page.Scope, page.LibraryID)
		if err != nil || !ok {
			return err
		}
		var overrides []userstore.SectionOverride
		for _, o := range all {
			if o.ProfileID == profileID && o.Scope == page.Scope && o.LibraryID == libraryKey(page.LibraryID) {
				overrides = append(overrides, o)
			}
		}
		now := live.Page(page.Scope, page.LibraryID)
		page.RowChanges = sections.CompareRows(newProfilePage(frozen, overrides).settingsRows(filter), newProfilePage(now, overrides).settingsRows(filter))
		if !page.Empty() {
			updates.Pending = append(updates.Pending, page)
		}
		return nil
	}
	if err := compare(PendingSectionPage{Scope: adminSectionScopeHome}); err != nil {
		return SectionUpdates{}, err
	}
	for _, library := range live.Libraries {
		if !library.Enabled || !filterCanAccessLibrary(filter, library.ID) {
			continue
		}
		if err := compare(PendingSectionPage{Scope: adminSectionScopeLibrary, LibraryID: &library.ID, Name: library.Name}); err != nil {
			return SectionUpdates{}, err
		}
	}
	return updates, nil
}

// SetSectionUpdates turns the profile's updates on or off. Off freezes every
// page as the server defines it now, and leaves an existing freeze alone. On
// deletes the freeze, readable or not: the profile's overrides and locks stay.
func (h *SectionHandler) SetSectionUpdates(ctx context.Context, userID int, profileID string, enabled bool) error {
	store, err := h.sectionUpdatesStore(ctx, userID)
	if err != nil {
		return err
	}
	var record string
	if !enabled {
		// Read before the store's transaction, which must not wait for a second
		// connection. An edit saved in between is one made after the freeze.
		pages, err := h.repo.ReadServerPages(ctx)
		if err != nil {
			return sectionUpdatesError(ctx, err)
		}
		if record, err = pages.Freeze(time.Now()); err != nil {
			return sectionUpdatesError(ctx, err)
		}
	}
	err = store.UpdateSectionFreeze(ctx, profileID, func(current string) (string, error) {
		if !enabled && current != "" {
			return current, nil
		}
		return record, nil
	})
	if err != nil {
		return sectionUpdatesError(ctx, err)
	}
	return nil
}

func (h *SectionHandler) sectionUpdatesStore(ctx context.Context, userID int) (userstore.UserStore, error) {
	if h.StoreProvider == nil || h.repo == nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "User store not available")
	}
	store, err := h.StoreProvider.ForUser(ctx, userID)
	if err != nil {
		return nil, sectionUpdatesError(ctx, err)
	}
	return store, nil
}

func sectionUpdatesError(ctx context.Context, err error) error {
	if errors.Is(err, sections.ErrFreezeTooLarge) {
		return apiError(http.StatusConflict, "conflict", "This server's pages are too large to keep a copy of").WithCause(err)
	}
	slog.ErrorContext(ctx, "section updates failed", "component", "api", "error", err)
	return apiError(http.StatusInternalServerError, "internal_error", "Failed to load section updates")
}
