package sections

import (
	"bytes"
	"encoding/json"
	"reflect"
	"slices"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// A profile that changes a server row in any way but its position locks the
// row: the saved override keeps a copy of the server's row (its base), and the
// profile sees that copy with its own changes whatever the administrator edits
// later. NormalizeOverrides decides this when overrides are saved, and
// ApplyLocks puts the bases in place when a page is read.

// SelectedPage is the server page one profile's rows are resolved from: the
// administrator's current page, or the one the profile froze (Freeze.Page).
type SelectedPage struct {
	// Rows are the rows the page shows, in display order.
	Rows []*PageSection
	// Disabled are the page's stored rows that it does not show.
	Disabled []*PageSection
}

// PageOf returns a page of the stored rows, without the default rows a page
// with none enabled falls back to.
func PageOf(stored []*PageSection) SelectedPage {
	var page SelectedPage
	for _, s := range stored {
		if s.Enabled {
			page.Rows = append(page.Rows, s)
		} else {
			page.Disabled = append(page.Disabled, s)
		}
	}
	return page
}

// Row returns the page's row with that id, shown or not, or nil.
func (p SelectedPage) Row(id string) *PageSection {
	for _, rows := range [][]*PageSection{p.Rows, p.Disabled} {
		if i := slices.IndexFunc(rows, func(s *PageSection) bool { return s.ID == id }); i >= 0 {
			return rows[i]
		}
	}
	return nil
}

// OverrideBase returns the server row a saved override of one changes: the
// base of a locked row, else the page's own row. Nil means the page has no
// such row.
func (p SelectedPage) OverrideBase(o userstore.SectionOverride) *PageSection {
	row := p.Row(o.SectionID)
	if o.Lock == nil || o.Lock.Base == nil {
		return row
	}
	if row == nil {
		row = &PageSection{ID: o.SectionID, Scope: o.Scope}
	}
	return withDefinition(row, o.Lock.Base)
}

// ApplyLocks returns the page's rows with every locked row's base in place of
// the server's current definition. Which rows the page has, and their
// positions, stay the page's. The input is never modified.
func ApplyLocks(rows []*PageSection, overrides []userstore.SectionOverride) []*PageSection {
	bases := map[string]*userstore.SectionDefinition{}
	for _, o := range overrides {
		// The last override of a row wins, as in Resolve.
		if o.SectionID != "" {
			bases[o.SectionID] = nil
			if o.Lock != nil {
				bases[o.SectionID] = o.Lock.Base
			}
		}
	}
	out := slices.Clone(rows)
	for i, row := range out {
		if base := bases[row.ID]; base != nil {
			out[i] = withDefinition(row, base)
		}
	}
	return out
}

func definitionOf(s *PageSection) *userstore.SectionDefinition {
	return &userstore.SectionDefinition{
		SectionType: string(s.SectionType),
		Title:       s.Title,
		TitleKey:    s.TitleKey,
		TitleArgs:   s.TitleArgs,
		Featured:    s.Featured,
		WebOnly:     s.WebOnly,
		ItemLimit:   s.ItemLimit,
		Config:      s.Config,
	}
}

// withDefinition returns a copy of row defined by d.
func withDefinition(row *PageSection, d *userstore.SectionDefinition) *PageSection {
	out := *row
	out.SectionType, out.Title = SectionType(d.SectionType), d.Title
	out.TitleKey, out.TitleArgs = d.TitleKey, d.TitleArgs
	out.Featured, out.WebOnly = d.Featured, d.WebOnly
	out.ItemLimit, out.Config = d.ItemLimit, d.Config
	return &out
}

// NormalizeOverrides compares one page's overrides with the server rows they
// change and returns them as they are stored: without the fields that change
// nothing, and with each row locked or following the server.
//
// saved is the profile's stored set and next the set about to replace it, with
// the entries the save keeps first (kept of them) and what the client wrote
// after them. Written entries are compared, and so are kept ones never
// compared before; other kept entries stay as they are.
//
// A row is compared with the base it was locked with, never with the
// administrator's newer version, so undoing every change unlocks it even when
// the administrator changed the same field meanwhile. An override of a row the
// page does not have, and that has no base, is stored as written and compared
// once the row is back. One left with nothing, not even a position, is
// dropped, and so are all but the last of several of one row, as readers use
// only that one.
func NormalizeOverrides(page SelectedPage, saved, next []userstore.SectionOverride, kept int) []userstore.SectionOverride {
	previous := make(map[string]userstore.SectionOverride, len(saved))
	for i, o := range saved {
		if o.SectionID != "" && o.Lock != nil && !replaced(saved, i) {
			previous[o.SectionID] = o
		}
	}
	out := make([]userstore.SectionOverride, 0, len(next))
	outKept := 0
	for i, o := range next {
		if replaced(next, i) {
			continue
		}
		if i < kept {
			outKept++
		}
		out = append(out, o)
	}
	bases := make([]*PageSection, len(out))
	for i := range out {
		o := &out[i]
		if o.SectionID == "" || (i < outKept && o.Lock != nil) {
			continue
		}
		o.Lock = previous[o.SectionID].Lock
		base := page.OverrideBase(*o)
		if base == nil {
			o.Lock = nil
			continue
		}
		bases[i] = base
		stripUnchanged(base, o)
		// The hero is settled on the page as this save would lock it.
		o.Lock = &userstore.SectionLock{Version: userstore.SectionLockVersion, Base: definitionOf(base)}
	}
	settleHero(page, previous, out, bases)

	result := make([]userstore.SectionOverride, 0, len(out))
	for i, o := range out {
		if bases[i] != nil && !changesRow(o) {
			if o.Position == nil {
				continue
			}
			o.Lock = &userstore.SectionLock{Version: userstore.SectionLockVersion}
		}
		result = append(result, o)
	}
	return result
}

// replaced reports whether a later entry for the same server row replaces the
// i-th.
func replaced(overrides []userstore.SectionOverride, i int) bool {
	id := overrides[i].SectionID
	return id != "" && slices.ContainsFunc(overrides[i+1:], func(o userstore.SectionOverride) bool { return o.SectionID == id })
}

// NeedsNormalizing reports whether a saved override of a row on the page was
// never compared with it. One of a row the page lacks has nothing to be
// compared with until the row is back.
func NeedsNormalizing(page SelectedPage, saved []userstore.SectionOverride) bool {
	return slices.ContainsFunc(saved, func(o userstore.SectionOverride) bool {
		return o.SectionID != "" && o.Lock == nil && page.Row(o.SectionID) != nil
	})
}

// changesRow reports whether an override changes anything but the position.
func changesRow(o userstore.SectionOverride) bool {
	return o.Hidden || o.Removed || o.Title != "" || o.ItemLimit != nil || o.Config != "" || o.Featured != nil
}

// stripUnchanged clears the override fields that equal the row they override.
func stripUnchanged(base *PageSection, o *userstore.SectionOverride) {
	config := EffectiveOverrideConfig(base, json.RawMessage(o.Config))
	if o.Title != "" && readableTitle(base.SectionType, o.Title, config) == readableTitle(base.SectionType, base.Title, config) {
		o.Title = ""
	}
	if o.ItemLimit != nil && ClampItemLimit(*o.ItemLimit) == ClampItemLimit(base.ItemLimit) {
		o.ItemLimit = nil
	}
	if o.Config != "" && sameConfig(base.SectionType, config, pageConfig(base.Scope, base.Config)) {
		o.Config = ""
	}
	if o.Featured != nil && (!CanBeHero(base.SectionType) || (!*o.Featured && !base.Featured)) {
		o.Featured = nil
	}
}

// settleHero clears the hero fields of the compared entries (those with a
// base) that are no choice of the profile's. A page shows one hero, so clients
// send featured false for a row that only lost the banner to the row the
// profile picked, or that was hidden; and featured true for a row that is the
// server's hero anyway. A row the profile turned off itself in an earlier save
// stays off.
func settleHero(page SelectedPage, previous map[string]userstore.SectionOverride, out []userstore.SectionOverride, bases []*PageSection) {
	for i := range out {
		o := &out[i]
		if bases[i] == nil || o.Featured == nil || *o.Featured {
			continue
		}
		if was := previous[o.SectionID].Featured; was != nil && !*was {
			continue
		}
		if o.Hidden || o.Removed || slices.ContainsFunc(out, func(other userstore.SectionOverride) bool { return picksHero(page, other) }) {
			o.Featured = nil
		}
	}
	for i := range out {
		o := &out[i]
		if bases[i] == nil || o.Featured == nil || !*o.Featured || !bases[i].Featured {
			continue
		}
		picked := o.Featured
		o.Featured = nil
		if hero := pageHero(page, out); hero != o.SectionID {
			o.Featured = picked
		}
	}
}

// picksHero reports whether an override asks for a row the page shows to be
// its hero.
func picksHero(page SelectedPage, o userstore.SectionOverride) bool {
	if o.Featured == nil || !*o.Featured || o.Hidden || o.Removed {
		return false
	}
	if o.SectionID == "" {
		return CanBeHero(resolveUserAdded(overrideOf(o)).SectionType)
	}
	onPage := slices.ContainsFunc(page.Rows, func(s *PageSection) bool { return s.ID == o.SectionID })
	return onPage && CanBeHero(page.OverrideBase(o).SectionType)
}

// pageHero is the id of the page's hero row under overrides, empty for none.
func pageHero(page SelectedPage, overrides []userstore.SectionOverride) string {
	for _, row := range Resolve(ApplyLocks(page.Rows, overrides), OverridesOf(overrides)) {
		if row.Featured {
			return row.ID
		}
	}
	return ""
}

// sameConfig reports whether two configs of a row of the type mean the same:
// key order, the order and spelling of a library set, and include keys that a
// library choice makes every reader ignore do not count.
func sameConfig(t SectionType, a, b json.RawMessage) bool {
	// A kept copy of an unedited row differs from the row in spacing only, and
	// comparing what configs mean parses each several times.
	var x, y bytes.Buffer
	if json.Compact(&x, a) == nil && json.Compact(&y, b) == nil && bytes.Equal(x.Bytes(), y.Bytes()) {
		return true
	}
	return reflect.DeepEqual(comparableConfig(t, a), comparableConfig(t, b))
}

func comparableConfig(t SectionType, config json.RawMessage) any {
	var doc map[string]any
	if len(config) > 0 && json.Unmarshal(config, &doc) != nil {
		return string(config)
	}
	if doc == nil {
		doc = map[string]any{}
	}
	choice, _ := catalog.ParseLibraryChoice(config)
	if choice == nil {
		choice = olderLibraryChoice(t, doc, config)
	}
	if choice == nil {
		for _, key := range catalog.LibraryIncludeKeys {
			if ids, ok := doc[key].([]any); ok {
				slices.SortFunc(ids, func(x, y any) int {
					a, _ := x.(float64)
					b, _ := y.(float64)
					return int(a - b)
				})
			}
		}
		return doc
	}
	for _, key := range catalog.LibraryIncludeKeys {
		delete(doc, key)
	}
	delete(doc, catalog.LibraryChoiceKey)
	// The include keys also say which format the config is in and which library
	// a generated row belongs to, so what is read from them is compared.
	def, err := ParseQueryDefinition(config)
	def.LibraryIDs = nil
	owner, _ := ParseGeneratedHomeLibraryRecentConfig(config)
	read := comparedConfig{doc: doc, mediaScope: catalog.ParseSectionConfigScope(config).MediaScope, query: def, valid: err == nil, owner: owner}
	// Every library is what a row without any library filter shows.
	if choice.Mode != catalog.LibraryChoiceAll {
		slices.Sort(choice.LibraryIDs)
		read.libraries = *choice
	}
	return read
}

// comparedConfig is a config whose libraries read as a library choice.
type comparedConfig struct {
	doc        map[string]any
	mediaScope string
	query      catalog.QueryDefinition
	valid      bool
	owner      int
	libraries  catalog.LibraryChoice
}

// olderLibraryChoice returns the library choice that shows the same as the
// include keys of a config without one, or nil when no choice does.
func olderLibraryChoice(t SectionType, doc map[string]any, config json.RawMessage) *catalog.LibraryChoice {
	named := slices.ContainsFunc(catalog.LibraryIncludeKeys, func(key string) bool {
		ids, isList := doc[key].([]any)
		return doc[key] != nil && (!isList || len(ids) > 0)
	})
	if !named {
		return &catalog.LibraryChoice{Mode: catalog.LibraryChoiceAll}
	}
	// Other types' fetchers ignore the include keys, and Next Up follows only
	// the choice of a Continue Watching row.
	if !ReadsQueryDefinition(t) || t == SectionNextUp || t == SectionNextInSeries ||
		(t == SectionContinueWatching && ContinueTypeFromConfig(config) == ContinueTypeWatching) {
		return nil
	}
	// The row and its query read an unusable id differently.
	ids := slices.Sorted(slices.Values(ParseConfigFilters(config).LibraryIDs()))
	def, err := ParseQueryDefinition(config)
	if err != nil || !slices.Equal(ids, def.LibraryIDs) {
		return nil
	}
	if len(ids) == 0 {
		return &catalog.LibraryChoice{Mode: catalog.LibraryChoiceAll}
	}
	return &catalog.LibraryChoice{Mode: catalog.LibraryChoiceOnly, LibraryIDs: ids}
}

// OverridesOf converts stored overrides for the resolver.
func OverridesOf(stored []userstore.SectionOverride) []ProfileSectionOverride {
	result := make([]ProfileSectionOverride, len(stored))
	for i, o := range stored {
		result[i] = overrideOf(o)
	}
	return result
}

// overrideOf converts one stored override for the resolver.
func overrideOf(o userstore.SectionOverride) ProfileSectionOverride {
	var config, userConfig json.RawMessage
	if o.Config != "" {
		config = json.RawMessage(o.Config)
	}
	if o.UserConfig != "" {
		userConfig = json.RawMessage(o.UserConfig)
	}
	return ProfileSectionOverride{
		ID:          o.ID,
		ProfileID:   o.ProfileID,
		Scope:       o.Scope,
		LibraryID:   o.LibraryID,
		SectionID:   o.SectionID,
		Position:    o.Position,
		Hidden:      o.Hidden,
		Removed:     o.Removed,
		SectionType: SectionType(o.SectionType),
		Title:       o.Title,
		Featured:    o.Featured,
		ItemLimit:   o.ItemLimit,
		Config:      config,
		CreatedAt:   o.CreatedAt,
		UpdatedAt:   o.UpdatedAt,
		// User-added recipe fields. Without these the resolver sees
		// SectionType="" / IsUserAdded=false on every load and silently
		// drops profile-built sections.
		IsUserAdded:     o.IsUserAdded,
		UserSectionType: SectionType(o.UserSectionType),
		UserConfig:      userConfig,
		UserTitle:       o.UserTitle,
		Locked:          o.Lock != nil && o.Lock.Base != nil,
	}
}
