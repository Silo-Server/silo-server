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
	// updatesOff is true for a profile that turned off the server's updates,
	// also on the live page of a library newer than its freeze.
	updatesOff bool
	// offPage holds the rows only the editor lists; see withRevokedLocks.
	offPage map[string]bool
}

func newProfilePage(server sections.SelectedPage, saved []userstore.SectionOverride) profilePage {
	// Overrides saved before rows could lock are compared here, on every read,
	// until ClassifySavedOverrides or a save stores the result.
	if sections.NeedsNormalizing(server, saved) {
		saved = sections.NormalizeOverrides(server, saved, saved, len(saved))
	}
	return profilePage{server: server, rows: sections.ApplyLocks(server.Rows, saved), overrides: sections.OverridesOf(saved)}
}

// settingsRows are the page's rows as the profile customizes them.
func (p profilePage) settingsRows(filter catalog.AccessFilter) []sections.ResolvedSection {
	resolved := rowsWithinReach(sections.ResolveForSettings(p.rows, p.overrides), p.rows, filter)
	return pickShownHero(resolved, func(s sections.ResolvedSection) bool {
		return !p.offPage[s.ID] && sectionAllowedByAccess(s, filter)
	})
}

// withRevokedLocks is the page for the editor alone: a locked row whose own
// copy names only libraries out of the profile's reach is off the page, and
// nobody could unlock it if the editor did not list it either. While the
// server's current version is within reach, the row is described by that one,
// under the profile's changes. The copy itself, its title included, stays
// unseen.
func (p profilePage) withRevokedLocks(filter catalog.AccessFilter) profilePage {
	p.rows, p.offPage = slices.Clone(p.rows), map[string]bool{}
	for i, current := range p.server.Rows {
		if p.rows[i] != current && !pageSectionAllowed(p.rows[i], filter) && pageSectionAllowed(current, filter) {
			p.rows[i], p.offPage[current.ID] = current, true
		}
	}
	return p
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
	// page, which stays locked. A row that is not on the page is never it.
	candidates := slices.Clone(rows)
	for i := range candidates {
		candidates[i].Hidden = candidates[i].Hidden || p.offPage[candidates[i].ID] || !sectionAllowedByAccess(candidates[i], filter)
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
	saved, err := h.readSavedPage(ctx, userID, profileID, scope, libraryID)
	if err != nil {
		slog.ErrorContext(ctx, "loading profile section overrides", "component", "api", "scope", scope, "error", err)
		return profilePage{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to load overrides").WithCause(err)
	}
	// The live page's disabled rows are left out.
	server, err := selectServerPage(ctx, saved.Freeze, scope, libraryID, func() (sections.SelectedPage, error) {
		rows, err := h.activeAdminSections(ctx, scope, libraryID)
		return sections.SelectedPage{Rows: rows}, err
	})
	if err != nil {
		return profilePage{}, err
	}
	page := newProfilePage(server, saved.Overrides)
	page.updatesOff = saved.Freeze != ""
	return page, nil
}

// readSavedPage reads what the profile saved about a page, nothing for no
// profile.
func (h *SectionHandler) readSavedPage(ctx context.Context, userID int, profileID, scope string, libraryID *int) (userstore.SectionPage, error) {
	if h.StoreProvider == nil || profileID == "" {
		return userstore.SectionPage{}, nil
	}
	store, err := h.StoreProvider.ForUser(ctx, userID)
	if err != nil {
		return userstore.SectionPage{}, err
	}
	return store.ReadSectionPage(ctx, profileID, scope, libraryKey(libraryID))
}

// selectServerPage returns the page of a profile with that freeze record: the
// frozen one, else what live returns.
func selectServerPage(ctx context.Context, record, scope string, libraryID *int, live func() (sections.SelectedPage, error)) (sections.SelectedPage, error) {
	freeze, err := sections.ParseFreeze(record)
	var page sections.SelectedPage
	if err == nil {
		page, err = freeze.Select(scope, libraryID, live)
	}
	var answered *APIError // from live
	if err != nil && !errors.As(err, &answered) {
		return page, freezeError(ctx, scope, err)
	}
	return page, err
}

func freezeError(ctx context.Context, scope string, err error) error {
	slog.ErrorContext(ctx, "reading section freeze", "component", "api", "scope", scope, "error", err)
	return apiError(http.StatusInternalServerError, "internal_error", "Failed to load sections")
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
	Enabled bool
	// Unreadable is set when the pages the profile kept cannot be read, so what
	// waits is unknown. Turning updates on clears them.
	Unreadable bool
	FrozenAt   time.Time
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
	freeze, err := sections.ParseFreeze(saved.Freeze)
	if err != nil {
		return unreadableUpdates(ctx, err), nil
	}
	all, err := store.ListAllSectionOverrides(ctx)
	if err != nil {
		return SectionUpdates{}, sectionUpdatesError(ctx, err)
	}
	live, err := h.repo.ReadServerPages(ctx)
	if err != nil {
		return SectionUpdates{}, sectionUpdatesError(ctx, err)
	}

	type pageKey struct{ scope, library string }
	overrides := map[pageKey][]userstore.SectionOverride{}
	for _, o := range all {
		if o.ProfileID == profileID {
			key := pageKey{o.Scope, o.LibraryID}
			overrides[key] = append(overrides[key], o)
		}
	}
	updates := SectionUpdates{FrozenAt: freeze.At}
	compare := func(page PendingSectionPage) error {
		frozen, ok, err := freeze.Page(page.Scope, page.LibraryID)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		now, mine := live.Page(page.Scope, page.LibraryID), overrides[pageKey{page.Scope, libraryKey(page.LibraryID)}]
		page.RowChanges = sections.CompareRows(newProfilePage(frozen, mine).settingsRows(filter), newProfilePage(now, mine).settingsRows(filter))
		if !page.Empty() {
			updates.Pending = append(updates.Pending, page)
		}
		return nil
	}
	if err := compare(PendingSectionPage{Scope: adminSectionScopeHome}); err != nil {
		return unreadableUpdates(ctx, err), nil
	}
	for _, library := range live.Libraries {
		if !library.Enabled || !filterCanAccessLibrary(filter, library.ID) {
			continue
		}
		if err := compare(PendingSectionPage{Scope: adminSectionScopeLibrary, LibraryID: &library.ID, Name: library.Name}); err != nil {
			return unreadableUpdates(ctx, err), nil
		}
	}
	return updates, nil
}

// unreadableUpdates is the answer for a freeze record that cannot be read. It is
// no error, or a client could not offer to turn updates on.
func unreadableUpdates(ctx context.Context, err error) SectionUpdates {
	slog.ErrorContext(ctx, "reading section freeze", "component", "api", "error", err)
	return SectionUpdates{Unreadable: true}
}

// SetSectionUpdates turns the profile's updates on or off. Off freezes every
// page as the server defines it now, and leaves an existing freeze alone. On
// deletes the freeze, readable or not: the profile's overrides and locks stay.
func (h *SectionHandler) SetSectionUpdates(ctx context.Context, userID int, profileID string, enabled bool) error {
	store, err := h.sectionUpdatesStore(ctx, userID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, sectionWriteLimit)
	defer cancel()
	var record string
	if !enabled {
		// Pages that can no longer be read or kept must not fail a profile that
		// has its own already.
		saved, err := store.ReadSectionPage(ctx, profileID, adminSectionScopeHome, "")
		if err != nil {
			return sectionUpdatesError(ctx, err)
		}
		if saved.Freeze != "" {
			return nil
		}
		if record, err = h.newSectionFreeze(ctx); err != nil {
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

// newSectionFreeze returns the record that keeps every page as it is now. It is
// read before the store's transaction, which must not wait for a second
// connection. An edit saved in between is one made after the freeze.
func (h *SectionHandler) newSectionFreeze(ctx context.Context) (string, error) {
	pages, err := h.repo.ReadServerPages(ctx)
	if err != nil {
		return "", err
	}
	return pages.Freeze(time.Now())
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
