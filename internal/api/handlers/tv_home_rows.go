package handlers

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// HomeSectionPlace is one of a profile's Home sections, in its order: what
// an On Now row stands after.
type HomeSectionPlace struct {
	ID string
	// Shown is false for a section the profile hid.
	Shown bool
}

// HomeSectionOrder answers a profile's Home sections in its order, hidden
// ones included, for that profile's scope (*SectionHandler).
type HomeSectionOrder interface {
	HomeSectionOrder(ctx context.Context, scope access.Scope) ([]HomeSectionPlace, error)
}

// TVHomeRowsStore is the store of the On Now rows (*tv.Repository).
type TVHomeRowsStore interface {
	AdminHomeRows(ctx context.Context) ([]tv.HomeRow, error)
	ProfileHomeRows(ctx context.Context, userID int, profileID string) ([]tv.HomeRow, []tv.HomeRowChoice, error)
	ReplaceAdminHomeRows(ctx context.Context, revision string, rows []tv.HomeRow) error
	ReplaceProfileHomeRows(ctx context.Context, userID int, profileID, revision string, own []tv.HomeRow, choices []tv.HomeRowChoice) error
	HasHomeRows(ctx context.Context, userID int, profileID string) (bool, error)
}

// TVHomeRowsHandler answers the On Now rows on Home: the administrator's
// rows and a profile's own, each standing after one of the profile's Home
// sections. They are separate from section reads and writes. A row whose
// channels a profile is not shown (Sources) stays off Home.
type TVHomeRowsHandler struct {
	Store    TVHomeRowsStore
	Sources  OnNowSources
	Sections HomeSectionOrder
	// Scopes resolves a profile's scope when the request is not its own (an
	// export in a backup); without it such a profile sees no row.
	Scopes interface {
		Resolve(ctx context.Context, input access.ResolveInput) (access.Scope, error)
	}
}

// TVHomeRowView is one row as a profile reads it.
type TVHomeRowView struct {
	ID        string
	Title     string
	Source    tv.HomeRowSource
	ItemLimit int
	// After is the section the row stands after, nil for the top. On Home it
	// is always a section the profile is shown: a row after one it hid
	// stands after the nearest shown section before that one, and a row after
	// one that is gone stands at the top. In the editor (editing) it is the
	// section the row was put after while that section is still on the page.
	After *string
	// Own says the profile added the row; Hidden, that it hid one of the
	// administrator's (editing only).
	Own    bool
	Hidden bool
	// Available is false for a row of the profile's own whose channels it is
	// no longer shown (editing only): Home leaves it out.
	Available bool
}

// TVHomeRowWrite is one row as a profile saves its rows, in display order.
type TVHomeRowWrite struct {
	// ID is the row's: one of the administrator's (Own false), or one of the
	// profile's own, empty for a new one.
	ID        string
	Own       bool
	Title     string
	Source    tv.HomeRowSource
	ItemLimit int
	After     *string
	// Hidden hides the row: one of the administrator's, or one of its own.
	Hidden bool
}

// ProfileHomeRows answers the On Now rows of userID's profileID, in display
// order: the administrator's enabled rows and the profile's own, without
// the ones whose channels it is not shown. On Home (editing false) the rows
// it hid, and its own rows it no longer sees, are left out too. revision is
// that of everything the list was made of (ProfileHomeRowsRevision's full).
func (h *TVHomeRowsHandler) ProfileHomeRows(ctx context.Context, userID int, profileID string, editing bool) (views []TVHomeRowView, revision string, err error) {
	state, err := h.profileState(ctx, userID, profileID)
	if err != nil {
		return nil, "", err
	}
	order, err := h.sectionOrder(ctx, userID, profileID)
	if err != nil {
		return nil, "", err
	}
	type placed struct {
		view  TVHomeRowView
		at    int // where its section is in order; -1 for the top
		sort  int
		admin bool
	}
	var rows []placed
	add := func(view TVHomeRowView, after *string, sort int) {
		view.After = order.anchor(after, editing)
		rows = append(rows, placed{view: view, at: order.place(view.After), sort: sort, admin: !view.Own})
	}
	for _, row := range state.admin {
		choice, chose := state.choices[row.ID]
		if chose && choice.Hidden && !editing {
			continue
		}
		after, sort := row.After, row.SortOrder
		if chose && choice.Placed {
			after, sort = choice.After, choice.SortOrder
		}
		add(TVHomeRowView{ID: row.ID, Title: row.Title, Source: row.Source, ItemLimit: row.ItemLimit,
			Hidden: chose && choice.Hidden, Available: true}, after, sort)
	}
	for _, row := range state.own {
		if (!state.seen[row.ID] || !row.Enabled) && !editing {
			continue
		}
		add(TVHomeRowView{ID: row.ID, Title: row.Title, Source: row.Source, ItemLimit: row.ItemLimit,
			Own: true, Hidden: !row.Enabled, Available: state.seen[row.ID]}, row.After, row.SortOrder)
	}
	slices.SortStableFunc(rows, func(a, b placed) int {
		if c := cmp.Compare(a.at, b.at); c != 0 {
			return c
		}
		if c := cmp.Compare(a.sort, b.sort); c != 0 {
			return c
		}
		if a.admin != b.admin {
			if a.admin {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.view.ID, b.view.ID)
	})
	out := make([]TVHomeRowView, len(rows))
	for i, row := range rows {
		out[i] = row.view
	}
	return out, state.full(), nil
}

// SaveProfileHomeRows replaces the profile's own On Now rows and its choices
// about the administrator's rows shown in the editor. Choices outside the
// editor stay as they were. Rows after the same section keep their order
// in rows. Out of bounds is a *tv.FieldError.
func (h *TVHomeRowsHandler) SaveProfileHomeRows(ctx context.Context, userID int, profileID, revision string, rows []TVHomeRowWrite) error {
	access, err := h.HomeRowsAccess(ctx, userID, profileID)
	if err != nil {
		return err
	}
	if !access.LiveTV {
		return tv.ErrLiveTVNotAllowed
	}
	stored, previous, err := h.Store.ProfileHomeRows(ctx, userID, profileID)
	if err != nil {
		return err
	}
	storedSource := make(map[string]tv.HomeRowSource, len(stored))
	for _, row := range stored {
		storedSource[row.ID] = row.Source
	}
	var own []tv.HomeRow
	var choices []tv.HomeRowChoice
	// Hiding the last channel removes an administrator's row from the
	// editor. The profile's own unavailable rows are still editable, so
	// leaving one of those out of the replacement deletes it.
	for _, choice := range previous {
		if !access.Shown[choice.RowID] {
			choices = append(choices, choice)
		}
	}
	listed := map[string]bool{}
	for i, row := range rows {
		field := fmt.Sprintf("items[%d]", i)
		if row.ID != "" {
			if listed[row.ID] {
				return &tv.FieldError{Field: field + ".id", Detail: "names a row listed before"}
			}
			listed[row.ID] = true
		}
		if row.Own {
			if err := checkOwnRow(access, storedSource, field, row); err != nil {
				return err
			}
			own = append(own, tv.HomeRow{ID: row.ID, Title: row.Title, Source: row.Source, ItemLimit: row.ItemLimit,
				After: row.After, SortOrder: i, Enabled: !row.Hidden})
			continue
		}
		if access.Shown[row.ID] {
			choices = append(choices, tv.HomeRowChoice{RowID: row.ID, Hidden: row.Hidden, Placed: true, After: row.After, SortOrder: i})
		}
	}
	return h.Store.ReplaceProfileHomeRows(ctx, userID, profileID, revision, own, choices)
}

// checkOwnRow refuses a row of the profile's own that it could not have: a
// row it kept as it was stays; any other names channels it is shown. One it
// is not shown is refused as one that does not exist is: the answer tells
// the two apart no more than the lists do.
func checkOwnRow(access tv.HomeRowsAccess, stored map[string]tv.HomeRowSource, field string, row TVHomeRowWrite) error {
	if err := row.Source.Check(field); err != nil {
		return err
	}
	if prior, kept := stored[row.ID]; kept && prior == row.Source.Trimmed() {
		return nil
	}
	sees, err := access.Sees(row.Source.Trimmed())
	if err != nil {
		return err
	}
	if !sees {
		return &tv.FieldError{Field: field + ".source", Detail: "names channels this profile is not shown"}
	}
	return nil
}

// ResetProfileHomeRows deletes a profile's own rows and its choices, if they
// are still at revision ("" for whatever is there).
func (h *TVHomeRowsHandler) ResetProfileHomeRows(ctx context.Context, userID int, profileID, revision string) error {
	access, err := h.HomeRowsAccess(ctx, userID, profileID)
	if err != nil {
		return err
	}
	if !access.LiveTV {
		return tv.ErrLiveTVNotAllowed
	}
	return h.Store.ReplaceProfileHomeRows(ctx, userID, profileID, revision, nil, nil)
}

// HasHomeRows says whether a profile's Home has an On Now row: one of the
// administrator's it is shown, or one of its own it is shown and has not
// hidden. False lets a client skip reading them, and says nothing of rows it
// is not shown. The store's cheap answer settles most profiles, which have
// none anywhere.
func (h *TVHomeRowsHandler) HasHomeRows(ctx context.Context, userID int, profileID string) (bool, error) {
	if some, err := h.Store.HasHomeRows(ctx, userID, profileID); err != nil || !some {
		return false, err
	}
	state, err := h.profileState(ctx, userID, profileID)
	if err != nil {
		return false, err
	}
	return len(state.admin) > 0 || slices.ContainsFunc(state.own, func(row tv.HomeRow) bool { return row.Enabled && state.seen[row.ID] }), nil
}

// ProfileHomeRowsRevision answers the revision of a profile's own rows and
// its choices (stored, which the store checks a write against under its
// lock), and the revision of everything its list holds (full: those and the
// administrator's rows it is shown, which a client's If-Match names). A row
// of the administrator's moved, edited, added or taken away changes full.
func (h *TVHomeRowsHandler) ProfileHomeRowsRevision(ctx context.Context, userID int, profileID string) (stored, full string, err error) {
	state, err := h.profileState(ctx, userID, profileID)
	if err != nil {
		return "", "", err
	}
	return state.stored, state.full(), nil
}

// AdminHomeRows answers the administrator's rows, disabled ones included,
// and their revision.
func (h *TVHomeRowsHandler) AdminHomeRows(ctx context.Context) ([]tv.HomeRow, string, error) {
	rows, err := h.Store.AdminHomeRows(ctx)
	return rows, tv.HomeRowsRevision(rows), err
}

// SaveAdminHomeRows replaces the administrator's rows if they are still at
// revision (tv.ErrStaleRevision otherwise).
func (h *TVHomeRowsHandler) SaveAdminHomeRows(ctx context.Context, revision string, rows []tv.HomeRow) error {
	return h.Store.ReplaceAdminHomeRows(ctx, revision, rows)
}

// homeRowsState is what a profile is shown of the rows: the administrator's
// enabled rows whose channels it sees, its choices about them, its own rows,
// and which of its own it sees.
type homeRowsState struct {
	admin   []tv.HomeRow
	choices map[string]tv.HomeRowChoice
	own     []tv.HomeRow
	seen    map[string]bool
	// stored is the revision of the profile's own rows and its choices.
	stored string
}

// full is the revision of everything the profile's list holds.
func (s homeRowsState) full() string { return s.stored + "." + tv.HomeRowsRevision(s.admin) }

// HomeRowsAccess answers what userID's profileID is shown of the On Now
// rows, by that profile's own scope (tv.SetHomeRowsAccess): nothing when its
// scope is not to be had or it may not watch live TV.
func (h *TVHomeRowsHandler) HomeRowsAccess(ctx context.Context, userID int, profileID string) (tv.HomeRowsAccess, error) {
	access, err := h.sourceAccess(ctx, userID, profileID)
	if err != nil || !access.LiveTV {
		return access, err
	}
	admin, err := h.shownAdminRows(ctx, access)
	if err != nil {
		return tv.HomeRowsAccess{Sees: seesNoSource}, err
	}
	access.Shown = make(map[string]bool, len(admin))
	for _, row := range admin {
		access.Shown[row.ID] = true
	}
	return access, nil
}

func seesNoSource(tv.HomeRowSource) (bool, error) { return false, nil }

// sourceAccess asks once whether the profile may watch live TV, for every
// row of a read or a write, and answers which sources' channels it is shown,
// asking once for each source. Shown is left to HomeRowsAccess.
func (h *TVHomeRowsHandler) sourceAccess(ctx context.Context, userID int, profileID string) (tv.HomeRowsAccess, error) {
	none := tv.HomeRowsAccess{Sees: seesNoSource}
	scope, known, err := h.scopeOf(ctx, userID, profileID)
	if err != nil || !known || h.Sources == nil {
		return none, err
	}
	allowed, err := h.Sources.LiveTVAllowed(ctx, scope)
	if err != nil || !allowed {
		return none, err
	}
	answers := map[tv.HomeRowSource]bool{}
	return tv.HomeRowsAccess{LiveTV: true, Sees: func(source tv.HomeRowSource) (bool, error) {
		if seen, asked := answers[source]; asked {
			return seen, nil
		}
		seen, err := h.Sources.OnNowSourceVisible(ctx, scope, source)
		if err == nil {
			answers[source] = seen
		}
		return seen, err
	}}, nil
}

// shownAdminRows is the administrator's enabled rows whose channels access
// is shown.
func (h *TVHomeRowsHandler) shownAdminRows(ctx context.Context, access tv.HomeRowsAccess) ([]tv.HomeRow, error) {
	rows, err := h.Store.AdminHomeRows(ctx)
	if err != nil {
		return nil, err
	}
	var shown []tv.HomeRow
	for _, row := range rows {
		if !row.Enabled {
			continue
		}
		seen, err := access.Sees(row.Source)
		if err != nil {
			return nil, err
		}
		if seen {
			shown = append(shown, row)
		}
	}
	return shown, nil
}

// scopeOf is the scope of userID's profileID: the request's when it acts as
// that profile, else resolved (Scopes). known is false when neither is to be
// had, and then no row's channels count as seen.
func (h *TVHomeRowsHandler) scopeOf(ctx context.Context, userID int, profileID string) (access.Scope, bool, error) {
	if scope, ok := access.GetScope(ctx); ok && scope.UserID == userID && scope.ProfileID == profileID {
		return scope, true, nil
	}
	if h.Scopes == nil {
		return access.Scope{}, false, nil
	}
	scope, err := h.Scopes.Resolve(ctx, access.ResolveInput{UserID: userID, ProfileID: profileID, SkipPINVerification: true})
	return scope, err == nil, err
}

func (h *TVHomeRowsHandler) profileState(ctx context.Context, userID int, profileID string) (homeRowsState, error) {
	state := homeRowsState{choices: map[string]tv.HomeRowChoice{}, seen: map[string]bool{}}
	access, err := h.sourceAccess(ctx, userID, profileID)
	if err != nil {
		return state, err
	}
	if state.admin, err = h.shownAdminRows(ctx, access); err != nil {
		return state, err
	}
	own, choices, err := h.Store.ProfileHomeRows(ctx, userID, profileID)
	if err != nil {
		return state, err
	}
	for _, choice := range choices {
		state.choices[choice.RowID] = choice
	}
	state.own, state.stored = own, tv.ProfileHomeRowsRevision(own, choices)
	for _, row := range own {
		if state.seen[row.ID], err = access.Sees(row.Source); err != nil {
			return state, err
		}
	}
	return state, nil
}

// sectionPlaces is a profile's Home sections in order, by id.
type sectionPlaces struct {
	order []HomeSectionPlace
	index map[string]int
}

func (h *TVHomeRowsHandler) sectionOrder(ctx context.Context, userID int, profileID string) (sectionPlaces, error) {
	places := sectionPlaces{index: map[string]int{}}
	if h.Sections == nil {
		return places, nil
	}
	// Read for the profile's own scope, not the request's: without it, no
	// section is known and every row stands at the top.
	scope, known, err := h.scopeOf(ctx, userID, profileID)
	if err != nil || !known {
		return places, err
	}
	order, err := h.Sections.HomeSectionOrder(ctx, scope)
	if err != nil {
		return places, err
	}
	places.order = order
	for i, place := range order {
		places.index[place.ID] = i
	}
	return places, nil
}

// anchor is the section a row put after after stands after (see
// TVHomeRowView.After).
func (p sectionPlaces) anchor(after *string, editing bool) *string {
	if after == nil {
		return nil
	}
	i, ok := p.index[*after]
	if !ok {
		return nil
	}
	if editing {
		return after
	}
	for ; i >= 0; i-- {
		if p.order[i].Shown {
			return new(p.order[i].ID)
		}
	}
	return nil
}

// place is where a row's section comes in the order; -1 for the top.
func (p sectionPlaces) place(after *string) int {
	if after == nil {
		return -1
	}
	return p.index[*after]
}
