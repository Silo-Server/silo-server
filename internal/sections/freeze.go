package sections

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// A profile that turned off updates from the server keeps the server's pages
// as they were at that moment, in one private freeze record: Home and every
// library's page, with the default rows of a page that had none of its own. A
// library added later is not in the record, so its page stays live. The record
// holds pages the profile cannot open too, or gaining access to an old library
// would make it look new; readers apply the profile's access.

// ErrFreezeTooLarge refuses to freeze pages whose record would exceed
// userstore.MaxSectionFreezeBytes.
var ErrFreezeTooLarge = errors.New("the server's pages are too large to freeze")

// frozenPages is userstore.SectionFreeze with each page left undecoded: a page read needs
// one of them.
type frozenPages struct {
	Version  int                        `json:"version"`
	FrozenAt time.Time                  `json:"frozen_at"`
	Pages    map[string]json.RawMessage `json:"pages"`
}

// freezePageKey names a page in a freeze record.
func freezePageKey(scope string, libraryID *int) string {
	if scope == scopeLibrary && libraryID != nil {
		return scopeLibrary + ":" + strconv.Itoa(*libraryID)
	}
	return scopeHome
}

func parseFreeze(record string) (frozenPages, error) {
	var f frozenPages
	if err := json.Unmarshal([]byte(record), &f); err != nil {
		return f, fmt.Errorf("decoding section freeze: %w", err)
	}
	if f.Version != userstore.SectionFreezeVersion {
		return f, fmt.Errorf("section freeze has unknown version %d", f.Version)
	}
	if _, ok := f.Pages[scopeHome]; !ok {
		return f, errors.New("section freeze has no Home page")
	}
	return f, nil
}

func (f frozenPages) page(scope string, libraryID *int) (rows []*PageSection, frozen bool, err error) {
	raw, ok := f.Pages[freezePageKey(scope, libraryID)]
	if !ok {
		return nil, false, nil
	}
	var stored []userstore.FrozenSection
	if err := json.Unmarshal(raw, &stored); err != nil {
		return nil, false, fmt.Errorf("decoding frozen page: %w", err)
	}
	rows = make([]*PageSection, len(stored))
	for i, r := range stored {
		rows[i] = withDefinition(&PageSection{ID: r.ID, Scope: scope, LibraryID: libraryID, Position: r.Position, Enabled: true}, &r.SectionDefinition)
	}
	return rows, true, nil
}

// FrozenPage returns a page's rows from a profile's freeze record. frozen is
// false when the page is live: the record is empty, or the library is newer
// than it. An unreadable record is an error, never a live page.
func FrozenPage(record, scope string, libraryID *int) (rows []*PageSection, frozen bool, err error) {
	if record == "" {
		return nil, false, nil
	}
	f, err := parseFreeze(record)
	if err != nil {
		return nil, false, err
	}
	return f.page(scope, libraryID)
}

// allFrozenPages returns the rows of every page of a freeze record.
func allFrozenPages(profileID, record string) (map[savedPage][]*PageSection, error) {
	f, err := parseFreeze(record)
	if err != nil {
		return nil, err
	}
	out := make(map[savedPage][]*PageSection, len(f.Pages))
	for key := range f.Pages {
		page := savedPage{profileID: profileID, scope: scopeHome}
		var libraryID *int
		if library, ok := strings.CutPrefix(key, scopeLibrary+":"); ok {
			id, err := strconv.Atoi(library)
			if err != nil {
				return nil, fmt.Errorf("section freeze names page %q", key)
			}
			page.scope, page.libraryID, libraryID = scopeLibrary, library, &id
		}
		if out[page], _, err = f.page(page.scope, libraryID); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// FrozenAt is when a freeze record was made.
func FrozenAt(record string) (time.Time, error) {
	f, err := parseFreeze(record)
	return f.FrozenAt, err
}

// ServerPages is every page the server defines, read at one moment.
type ServerPages struct {
	// Libraries holds every library's id, name, type and enabled flag, in
	// display order.
	Libraries []*models.MediaFolder
	stored    map[string][]*PageSection
}

// ReadServerPages reads Home and every library's page in one snapshot.
func (r *Repository) ReadServerPages(ctx context.Context) (*ServerPages, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("beginning server pages read: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, "SELECT id, name, type, enabled FROM media_folders ORDER BY sort_order ASC, id ASC")
	if err != nil {
		return nil, fmt.Errorf("listing libraries: %w", err)
	}
	pages := &ServerPages{stored: map[string][]*PageSection{}}
	pages.Libraries, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (*models.MediaFolder, error) {
		var f models.MediaFolder
		err := row.Scan(&f.ID, &f.Name, &f.Type, &f.Enabled)
		return &f, err
	})
	if err != nil {
		return nil, fmt.Errorf("listing libraries: %w", err)
	}
	rows, err = tx.Query(ctx, fmt.Sprintf("SELECT %s FROM page_sections ORDER BY position ASC, id ASC", sectionColumns))
	if err != nil {
		return nil, fmt.Errorf("listing sections: %w", err)
	}
	defer rows.Close()
	all, err := scanSections(rows)
	if err != nil {
		return nil, err
	}
	for _, s := range all {
		key := freezePageKey(s.Scope, s.LibraryID)
		pages.stored[key] = append(pages.stored[key], s)
	}
	return pages, nil
}

// Page returns the live page, with the default rows when none of its own is
// enabled, as the page's readers show it.
func (p *ServerPages) Page(scope string, libraryID *int) SelectedPage {
	var page SelectedPage
	for _, s := range p.stored[freezePageKey(scope, libraryID)] {
		if s.Enabled {
			page.Rows = append(page.Rows, s)
		} else {
			page.Disabled = append(page.Disabled, s)
		}
	}
	if len(page.Rows) > 0 {
		return page
	}
	if scope != scopeLibrary || libraryID == nil {
		page.Rows = DefaultHomeSections(p.Libraries)
		return page
	}
	libraryType := ""
	if i := slices.IndexFunc(p.Libraries, func(f *models.MediaFolder) bool { return f.ID == *libraryID }); i >= 0 {
		libraryType = p.Libraries[i].Type
	}
	page.Rows = DefaultLibrarySectionsForType(libraryID, libraryType)
	return page
}

// Freeze makes the freeze record of the pages.
func (p *ServerPages) Freeze(at time.Time) (string, error) {
	record := userstore.SectionFreeze{Version: userstore.SectionFreezeVersion, FrozenAt: at.UTC(), Pages: map[string][]userstore.FrozenSection{}}
	add := func(scope string, libraryID *int) {
		rows := []userstore.FrozenSection{}
		for _, s := range p.Page(scope, libraryID).Rows {
			rows = append(rows, userstore.FrozenSection{ID: s.ID, Position: s.Position, SectionDefinition: *definitionOf(s)})
		}
		record.Pages[freezePageKey(scope, libraryID)] = rows
	}
	add(scopeHome, nil)
	for _, library := range p.Libraries {
		add(scopeLibrary, &library.ID)
	}
	data, err := json.Marshal(record)
	if err != nil {
		return "", fmt.Errorf("encoding section freeze: %w", err)
	}
	if len(data) > userstore.MaxSectionFreezeBytes {
		return "", ErrFreezeTooLarge
	}
	return string(data), nil
}

// RowChanges is what turning updates back on would change on one page.
type RowChanges struct {
	New     []ResolvedSection
	Changed []ChangedRow
	Removed []ResolvedSection
}

// ChangedRow is a row as it would become, with what makes it differ from the
// row the profile sees now.
type ChangedRow struct {
	ResolvedSection
	// Changes is never empty.
	Changes []RowChange
	// Before is the row the profile sees now.
	Before ResolvedSection
}

// RowChange is one kind of difference between two versions of a row.
type RowChange string

// The kinds of row change, in the order ChangedRow lists them.
const (
	RowChangeTitle     RowChange = "title"
	RowChangeItemLimit RowChange = "item_limit"
	// RowChangeOptions covers the config, and anything else about a row
	// without a kind of its own.
	RowChangeOptions  RowChange = "options"
	RowChangeHero     RowChange = "hero"
	RowChangePosition RowChange = "position"
)

// Empty reports whether nothing would change.
func (c RowChanges) Empty() bool { return len(c.New)+len(c.Changed)+len(c.Removed) == 0 }

// CompareRows compares a page's server rows as the profile sees them now with
// the rows it would see live. Both come from ResolveForSettings with the same
// overrides, less the rows the profile may not see, so an edit a locked row
// ignores is no change. A row is described from the live side unless it is
// removed.
func CompareRows(frozen, live []ResolvedSection) RowChanges {
	server := func(rows []ResolvedSection) ([]string, map[string]ResolvedSection) {
		ids, byID := []string{}, map[string]ResolvedSection{}
		for _, r := range rows {
			if !r.IsCustom {
				ids = append(ids, r.ID)
				byID[r.ID] = r
			}
		}
		return ids, byID
	}
	oldIDs, before := server(frozen)
	newIDs, after := server(live)
	var changes RowChanges
	for _, id := range oldIDs {
		if _, ok := after[id]; !ok {
			changes.Removed = append(changes.Removed, before[id])
		}
	}
	shared := func(ids []string, other map[string]ResolvedSection) []string {
		return slices.DeleteFunc(slices.Clone(ids), func(id string) bool { _, ok := other[id]; return !ok })
	}
	unmoved := longestCommonOrder(shared(oldIDs, after), shared(newIDs, before))
	for _, id := range newIDs {
		old, ok := before[id]
		if !ok {
			changes.New = append(changes.New, after[id])
			continue
		}
		if kinds := rowChanges(old, after[id], !unmoved[id]); len(kinds) > 0 {
			changes.Changed = append(changes.Changed, ChangedRow{ResolvedSection: after[id], Changes: kinds, Before: old})
		}
	}
	return changes
}

func rowChanges(a, b ResolvedSection, moved bool) (kinds []RowChange) {
	add := func(kind RowChange, changed bool) {
		if changed {
			kinds = append(kinds, kind)
		}
	}
	add(RowChangeTitle, a.Title != b.Title || a.TitleKey != b.TitleKey || !maps.Equal(a.TitleArgs, b.TitleArgs))
	add(RowChangeItemLimit, a.ItemLimit != b.ItemLimit)
	add(RowChangeOptions, a.SectionType != b.SectionType || a.WebOnly != b.WebOnly || !sameConfig(a.Config, b.Config))
	add(RowChangeHero, a.Featured != b.Featured)
	add(RowChangePosition, moved)
	return kinds
}

// longestCommonOrder returns the ids of the longest run of rows two orders of
// the same ids share, so moving one row marks that row and not its neighbors.
func longestCommonOrder(a, b []string) map[string]bool {
	lengths := make([][]int, len(a)+1)
	for i := range lengths {
		lengths[i] = make([]int, len(b)+1)
	}
	for i := len(a) - 1; i >= 0; i-- {
		for j := len(b) - 1; j >= 0; j-- {
			if a[i] == b[j] {
				lengths[i][j] = lengths[i+1][j+1] + 1
			} else {
				lengths[i][j] = max(lengths[i+1][j], lengths[i][j+1])
			}
		}
	}
	common := map[string]bool{}
	for i, j := 0, 0; i < len(a) && j < len(b); {
		switch {
		case a[i] == b[j]:
			common[a[i]] = true
			i, j = i+1, j+1
		case lengths[i+1][j] >= lengths[i][j+1]:
			i++
		default:
			j++
		}
	}
	return common
}
