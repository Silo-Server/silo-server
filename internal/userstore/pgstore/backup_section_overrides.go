package pgstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strconv"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/backup/userdata"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// A profile's home and library page layout (its section overrides) is part
// of its preferences. Overrides name libraries and the admin sections they
// customize, which are this server's ids, so each one carries the section's
// type and title too: on import the library is mapped and the section found
// by id on the same server, or else by type and title within the mapped
// page, with exactly one candidate. An override whose library or section has
// no counterpart here is left out and counted.

// scopeLibrary is a library page's section scope and a library's
// collection-sort kind.
const (
	scopeLibrary = "library"
	scopeHome    = "home"
)

type sectionOverrideEntry struct {
	Scope string `json:"scope"`
	// Library is the page's library; 0 for the home page.
	Library int `json:"library"`
	// Section is the admin section the override customizes; nil for a
	// section the profile added itself.
	Section         *sectionRef `json:"section"`
	Position        *int        `json:"position"`
	Hidden          bool        `json:"hidden"`
	Removed         bool        `json:"removed"`
	SectionType     string      `json:"section_type"`
	Title           string      `json:"title"`
	Featured        *bool       `json:"featured"`
	ItemLimit       *int        `json:"item_limit"`
	Config          string      `json:"config" bound:"65536"`
	IsUserAdded     bool        `json:"is_user_added"`
	UserSectionType string      `json:"user_section_type"`
	UserConfig      string      `json:"user_config" bound:"65536"`
	UserTitle       string      `json:"user_title"`
	// Lock is what comparing the override with the server's row recorded; see
	// userstore.SectionLock. Nil in a backup written before rows could lock and
	// in a profile's own export.
	Lock *userstore.SectionLock `json:"lock,omitempty"`
}

type sectionRef struct {
	ID    string `json:"id"`
	Type  string `json:"type"`
	Title string `json:"title"`
}

func exportSectionOverrides(ctx context.Context, tx pgx.Tx, owner userdata.Owner, locks bool) ([]sectionOverrideEntry, error) {
	rows, err := tx.Query(ctx, `SELECT value FROM user_settings WHERE user_id = $1 AND starts_with(key, 'section_overrides:') ORDER BY key`, owner.UserID)
	if err != nil {
		return nil, fmt.Errorf("reading section overrides: %w", err)
	}
	var mine []userstore.SectionOverride
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			rows.Close()
			return nil, err
		}
		var overrides []userstore.SectionOverride
		// A value that no longer decodes is skipped, as the page reads do.
		if json.Unmarshal([]byte(value), &overrides) != nil {
			continue
		}
		for _, o := range overrides {
			if o.ProfileID == owner.ProfileID {
				mine = append(mine, o)
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := []sectionOverrideEntry{}
	for _, o := range mine {
		e, ok, err := overrideEntry(ctx, tx, o, locks)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, e)
		}
	}
	return out, nil
}

// Bounds on imported section overrides. The editor saves one page's
// overrides per request, under the API's request body cap; a page has a few
// dozen sections.
const (
	maxOverridesPerPage = 200
	maxOverrides        = 5000
	// Twice what the editor saves: a locked row's copy of the server's row is
	// stored with it.
	maxPageOverridesBytes = 2 << 20
	// maxOverrideItemLimit is maxOverrideItemLimit, the most rows the
	// editor lets a section show; pgstore cannot import sections, whose
	// tests import this package.
	maxOverrideItemLimit = 500
)

func validateSectionOverrides(entries []sectionOverrideEntry) error {
	if len(entries) > maxOverrides {
		return fmt.Errorf("more than %d section overrides", maxOverrides)
	}
	perPage := map[sectionPage]int{}
	for _, e := range entries {
		if perPage[sectionPage{e.Scope, e.Library}]++; perPage[sectionPage{e.Scope, e.Library}] > maxOverridesPerPage {
			return fmt.Errorf("more than %d section overrides on one page", maxOverridesPerPage)
		}
		if e.ItemLimit != nil && (*e.ItemLimit < 0 || *e.ItemLimit > maxOverrideItemLimit) {
			return fmt.Errorf("a section override's item limit is not between 0 and %d", maxOverrideItemLimit)
		}
		if (e.Scope != scopeHome || e.Library != 0) && (e.Scope != scopeLibrary || e.Library <= 0) {
			return errors.New("a section override names no valid page")
		}
		for _, s := range []string{e.SectionType, e.Title, e.UserSectionType, e.UserTitle} {
			if !userdata.ValidText(s, 512) {
				return errors.New("a section override is too long")
			}
		}
		for _, c := range []string{e.Config, e.UserConfig} {
			if !userdata.ValidText(c, 64<<10) || (c != "" && !json.Valid([]byte(c))) {
				return errors.New("a section override carries invalid configuration")
			}
		}
		if s := e.Section; s != nil && (s.ID == "" || !userdata.ValidText(s.ID, 128) || !userdata.ValidText(s.Type, 128) || !userdata.ValidText(s.Title, 512)) {
			return errors.New("a section override names an invalid section")
		}
		if l := e.Lock; l != nil && (l.Version != userstore.SectionLockVersion || (l.Base != nil && !validSectionDefinition(*l.Base))) {
			return errors.New("a section override carries an invalid lock")
		}
	}
	return nil
}

// sectionPage is one page's key in user_settings.
type sectionPage struct {
	scope   string
	library int
}

// freezeKey names the page in a freeze record.
func (p sectionPage) freezeKey() string {
	if p.library > 0 {
		return userstore.SectionFreezePageKey(&p.library)
	}
	return userstore.SectionFreezePageKey(nil)
}

func (p sectionPage) key() string {
	library := ""
	if p.library > 0 {
		library = strconv.Itoa(p.library)
	}
	return sectionOverridesKey(p.scope, library)
}

// overrideEntry is the entry an export writes for an override; false for
// one it leaves out: an override of a section that is gone customizes
// nothing, one naming a collection that is gone shows nothing, and one the
// reader would refuse (the values are JSON no schema constrains) would make
// the whole document unreadable. With locks, the entry carries the override's
// lock, and an override that has one is kept without its section: the section
// may be a frozen or a generated one, which page_sections does not hold.
func overrideEntry(ctx context.Context, tx pgx.Tx, o userstore.SectionOverride, locks bool) (sectionOverrideEntry, bool, error) {
	library, _ := strconv.Atoi(o.LibraryID)
	e := sectionOverrideEntry{Scope: o.Scope, Library: library, Position: o.Position, Hidden: o.Hidden, Removed: o.Removed,
		SectionType: o.SectionType, Title: o.Title, Featured: o.Featured, ItemLimit: o.ItemLimit, Config: o.Config,
		IsUserAdded: o.IsUserAdded, UserSectionType: o.UserSectionType, UserConfig: o.UserConfig, UserTitle: o.UserTitle}
	if o.SectionID != "" {
		ref := sectionRef{ID: o.SectionID}
		if locks && o.Lock != nil {
			lock := *o.Lock
			if lock.Base != nil {
				base := *lock.Base
				lock.Base, ref.Type, ref.Title = &base, base.SectionType, base.Title
			}
			e.Lock = &lock
		}
		err := tx.QueryRow(ctx, `SELECT section_type, title FROM page_sections WHERE id = $1`, o.SectionID).Scan(&ref.Type, &ref.Title)
		if errors.Is(err, pgx.ErrNoRows) {
			if e.Lock == nil {
				return e, false, nil
			}
			err = nil
		}
		if err != nil {
			return e, false, fmt.Errorf("reading page sections: %w", err)
		}
		e.Section = &ref
	}
	for _, config := range []*string{&e.Config, &e.UserConfig} {
		here, err := collectionsHere(ctx, tx, config)
		if err != nil || !here {
			return e, false, err
		}
	}
	if e.Lock != nil && e.Lock.Base != nil {
		// A copy naming a collection that is gone travels as it is: the
		// import decides whether the row is still there without it.
		config := string(e.Lock.Base.Config)
		here, err := collectionsHere(ctx, tx, &config)
		if err != nil {
			return e, false, err
		}
		if here {
			e.Lock.Base.Config = json.RawMessage(config)
		}
	}
	return e, validateSectionOverrides([]sectionOverrideEntry{e}) == nil, nil
}

// collectionTables are the tables of the collections a configuration field
// names.
var collectionTables = map[string]string{
	userdata.LibraryCollectionField: "library_collections",
	userdata.UserCollectionField:    "user_personal_collections",
}

// configCollection is the collection id a configuration names in field, or
// "".
func configCollection(config, field string) string {
	var doc map[string]json.RawMessage
	var id string
	if config == "" || json.Unmarshal([]byte(config), &doc) != nil || json.Unmarshal(doc[field], &id) != nil {
		return ""
	}
	return id
}

// collectionsHere reports whether every collection a configuration names
// is on this server. A row of collections' list instead loses the entries
// whose collection is gone, written back to config, and is here while one
// is left.
func collectionsHere(ctx context.Context, tx pgx.Tx, config *string) (bool, error) {
	exists := func(field, id string) (bool, error) {
		var here bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+collectionTables[field]+` WHERE id = $1)`, id).Scan(&here); err != nil {
			return false, fmt.Errorf("reading collections: %w", err)
		}
		return here, nil
	}
	for field := range collectionTables {
		id := configCollection(*config, field)
		if id == "" {
			continue
		}
		if here, err := exists(field, id); err != nil || !here {
			return false, err
		}
	}
	pruned, total, kept, err := userdata.RemapCollectionList(json.RawMessage(*config), func(field, id string) (string, bool, error) {
		here, err := exists(field, id)
		return id, here, err
	})
	if err != nil || total == 0 {
		return err == nil, err
	}
	if kept < total {
		*config = string(pruned)
	}
	return kept > 0, nil
}

// remapCollections maps the collection ids a configuration names to the
// collections here (Target.Collections); false when one has none.
func remapCollections(ctx context.Context, target userdata.Target, config string) (string, bool, error) {
	var doc map[string]json.RawMessage
	if config == "" || json.Unmarshal([]byte(config), &doc) != nil {
		return config, true, nil //nolint:nilerr // not an object: it names no collection
	}
	changed := false
	for _, field := range []string{userdata.LibraryCollectionField, userdata.UserCollectionField} {
		id := configCollection(config, field)
		if id == "" {
			continue
		}
		local, ok, err := target.MapCollection(ctx, field, id)
		if err != nil || !ok {
			return "", false, err
		}
		if local != id {
			doc[field], _ = json.Marshal(local) // a string
			changed = true
		}
	}
	if changed {
		out, err := json.Marshal(doc)
		if err != nil {
			return "", false, err
		}
		config = string(out)
	}
	// A row of collections keeps the entries whose collection maps, and
	// maps while one is left.
	listed, total, kept, err := userdata.RemapCollectionList(json.RawMessage(config), func(field, id string) (string, bool, error) {
		return target.MapCollection(ctx, field, id)
	})
	if err != nil || total == 0 {
		return config, err == nil, err
	}
	return string(listed), kept > 0, nil
}

// carried keeps the overrides an export carries, so a page compares equal
// to the backup's when only overrides the backup could not carry differ.
func carried(ctx context.Context, tx pgx.Tx, target userdata.Target, list []userstore.SectionOverride) ([]userstore.SectionOverride, error) {
	out := make([]userstore.SectionOverride, 0, len(list))
	for _, o := range list {
		e, ok, err := overrideEntry(ctx, tx, o, keepsServerCopies(target))
		if err != nil {
			return nil, err
		}
		if ok {
			// As carried: without the collections a row lost.
			o.Config, o.UserConfig = e.Config, e.UserConfig
			if e.Lock != nil {
				o.Lock = e.Lock
			}
			out = append(out, o)
		}
	}
	return out, nil
}

// importSections replaces the profile's freeze record with the document's, and
// its overrides of each page the document has with the mapped ones, under the
// section-override lock. What the document does not carry stays as it is.
func importSections(ctx context.Context, tx pgx.Tx, target userdata.Target, doc preferencesDocument, res *userdata.Result) error {
	if len(doc.SectionOverrides) == 0 && doc.SectionFreeze == nil {
		return nil
	}
	if err := lockSectionOverrides(ctx, tx, target.UserID); err != nil {
		return err
	}
	freeze, err := planSectionFreeze(ctx, tx, target, doc.SectionFreeze, res)
	if err != nil {
		return err
	}
	if freeze != "" {
		if err := writeSectionSetting(ctx, tx, target.UserID, userstore.SectionFreezeKey(target.ProfileID), freeze); err != nil {
			return err
		}
	}
	pages, order, err := mapSectionPages(ctx, tx, target, doc, res)
	if err != nil {
		return err
	}
	for _, page := range order {
		if err := replacePageOverrides(ctx, tx, target, page, pages[page], res); err != nil {
			return err
		}
	}
	return nil
}

// pendingSections counts what importSections would do, writing nothing: a
// freeze record or a page whose overrides here differ from the mapped ones.
func pendingSections(ctx context.Context, tx pgx.Tx, target userdata.Target, doc preferencesDocument, res *userdata.Result) error {
	if _, err := planSectionFreeze(ctx, tx, target, doc.SectionFreeze, res); err != nil {
		return err
	}
	pages, order, err := mapSectionPages(ctx, tx, target, doc, res)
	if err != nil {
		return err
	}
	for _, page := range order {
		mine, _, err := pageOverrides(ctx, tx, target, page)
		if err != nil {
			return err
		}
		live, err := carried(ctx, tx, target, mine)
		if err != nil {
			return err
		}
		keepSameLocks(live, pages[page])
		switch {
		case sameOverrides(live, pages[page]):
			res.Unchanged++
		case len(mine) == 0:
			res.Added++
		default:
			res.Updated++
		}
	}
	return nil
}

// mapSectionPages maps each override, grouped by the page it belongs to
// here; one with no counterpart counts as left out.
func mapSectionPages(ctx context.Context, tx pgx.Tx, target userdata.Target, doc preferencesDocument, res *userdata.Result) (map[sectionPage][]userstore.SectionOverride, []sectionPage, error) {
	pages := map[sectionPage][]userstore.SectionOverride{}
	var order []sectionPage
	unmapped := 0
	for _, e := range doc.SectionOverrides {
		o, page, ok, err := mapSectionOverride(ctx, tx, target, e, doc.SectionFreeze)
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			unmapped++
			continue
		}
		if _, seen := pages[page]; !seen {
			order = append(order, page)
		}
		pages[page] = append(pages[page], o)
	}
	if unmapped > 0 {
		res.LeftOut += unmapped
		res.Notes = append(res.Notes, fmt.Sprintf("%d page layout changes name libraries, sections, or collections that are not on this server and were left out.", unmapped))
	}
	return pages, order, nil
}

// mapSectionOverride maps one override's library and section, and the
// library ids its configuration names; false when any has no counterpart. A
// lock whose copy of the server's row has none is dropped, and the override
// kept while the row is there: a hidden row must not come back. The override
// is then compared with the row as it is now, which locks it again.
func mapSectionOverride(ctx context.Context, tx pgx.Tx, target userdata.Target, e sectionOverrideEntry, freeze *userstore.SectionFreeze) (userstore.SectionOverride, sectionPage, bool, error) {
	page := sectionPage{scope: e.Scope}
	if e.Library > 0 {
		local, ok := target.MapLibrary(e.Library)
		if !ok {
			return userstore.SectionOverride{}, page, false, nil
		}
		page.library = local
	}
	config, ok, err := remapConfig(ctx, e.Config, target)
	if err != nil || !ok {
		return userstore.SectionOverride{}, page, false, err
	}
	userConfig, ok, err := remapConfig(ctx, e.UserConfig, target)
	if err != nil || !ok {
		return userstore.SectionOverride{}, page, false, err
	}
	o := userstore.SectionOverride{ProfileID: target.ProfileID, Scope: e.Scope, Position: e.Position, Hidden: e.Hidden, Removed: e.Removed,
		SectionType: e.SectionType, Title: e.Title, Featured: e.Featured, ItemLimit: e.ItemLimit, Config: config,
		IsUserAdded: e.IsUserAdded, UserSectionType: e.UserSectionType, UserConfig: userConfig, UserTitle: e.UserTitle}
	if page.library > 0 {
		o.LibraryID = strconv.Itoa(page.library)
	}
	if e.Section == nil {
		return o, page, true, nil
	}
	locked := keepsServerCopies(target) && e.Lock != nil
	if locked {
		var frozen bool
		o.Lock, frozen, err = mapLock(ctx, target, e, freeze)
		if err != nil {
			return userstore.SectionOverride{}, page, false, err
		}
		if frozen {
			o.SectionID = e.Section.ID
			return o, page, true, nil
		}
	}
	id, err := localSection(ctx, tx, target, page, *e.Section)
	if err != nil {
		return userstore.SectionOverride{}, page, false, err
	}
	switch {
	case !locked:
	case o.Lock == nil && id != e.Section.ID:
		id = "" // only a row like it is here, and nothing says it is the one
	case id == "":
		id = e.Section.ID // a generated row, or one that is gone
	}
	o.SectionID = id
	if id == "" {
		return userstore.SectionOverride{}, page, false, nil
	}
	return o, page, true, nil
}

// mapLock maps an override's lock, nil when what its copy names is not here.
// frozen reports that the row is one the restored freeze holds: it keeps its id
// (mapSectionFreeze), also when the server has a new row like it. Without the
// lock the frozen row may have no counterpart either, and then does not count.
func mapLock(ctx context.Context, target userdata.Target, e sectionOverrideEntry, freeze *userstore.SectionFreeze) (lock *userstore.SectionLock, frozen bool, err error) {
	mapped, ok, err := remapLock(ctx, *e.Lock, target)
	if err != nil {
		return nil, false, err
	}
	if ok {
		lock = &mapped
	}
	if freeze == nil {
		return lock, false, nil
	}
	rows := freeze.Pages[sectionPage{e.Scope, e.Library}.freezeKey()]
	i := slices.IndexFunc(rows, func(row userstore.FrozenSection) bool { return row.ID == e.Section.ID })
	if i < 0 || ok {
		return lock, i >= 0, nil
	}
	_, frozen, err = remapConfig(ctx, string(rows[i].Config), target)
	return nil, frozen, err
}

// remapLock maps what the server's row behind a lock names, as remapConfig.
func remapLock(ctx context.Context, lock userstore.SectionLock, target userdata.Target) (userstore.SectionLock, bool, error) {
	if lock.Base == nil {
		return lock, true, nil
	}
	base := *lock.Base
	config, ok, err := remapConfig(ctx, string(base.Config), target)
	base.Config = json.RawMessage(config)
	lock.Base = &base
	return lock, ok, err
}

// remapConfig maps the libraries and collections a configuration names;
// false when one has no counterpart here.
func remapConfig(ctx context.Context, config string, target userdata.Target) (string, bool, error) {
	if config == "" {
		return "", true, nil
	}
	mapped, ok := userdata.RemapQueryLibraries(json.RawMessage(config), target.MapLibrary)
	if !ok {
		return "", false, nil
	}
	return remapCollections(ctx, target, string(mapped))
}

// localSection finds the admin section here: the one of the page with the
// same id (on another server one with the same type too: a restore creates
// a section with its backup id, and a title two sections share there would
// not find it), or else the one section of the page with the type and
// title.
func localSection(ctx context.Context, tx pgx.Tx, target userdata.Target, page sectionPage, ref sectionRef) (string, error) {
	var library *int
	if page.library > 0 {
		library = &page.library
	}
	var id, sectionType string
	err := tx.QueryRow(ctx, `SELECT id, section_type FROM page_sections WHERE id = $1 AND scope = $2 AND library_id IS NOT DISTINCT FROM $3`,
		ref.ID, page.scope, library).Scan(&id, &sectionType)
	switch {
	case err == nil && (target.SameServer || sectionType == ref.Type):
		return id, nil
	case err != nil && !errors.Is(err, pgx.ErrNoRows):
		return "", fmt.Errorf("reading page sections: %w", err)
	}
	rows, err := tx.Query(ctx, `
		SELECT id FROM page_sections WHERE scope = $1 AND library_id IS NOT DISTINCT FROM $2 AND section_type = $3 AND title = $4 LIMIT 2`,
		page.scope, library, ref.Type, ref.Title)
	if err != nil {
		return "", fmt.Errorf("matching page sections: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(ids) != 1 {
		return "", err
	}
	return ids[0], nil
}

// replacePageOverrides writes the profile's overrides of one page, keeping
// every other profile's, unless they already match.
func replacePageOverrides(ctx context.Context, tx pgx.Tx, target userdata.Target, page sectionPage, next []userstore.SectionOverride, res *userdata.Result) error {
	mine, others, err := pageOverrides(ctx, tx, target, page)
	if err != nil {
		return err
	}
	live, err := carried(ctx, tx, target, mine)
	if err != nil {
		return err
	}
	keepSameLocks(live, next)
	if sameOverrides(live, next) {
		res.Unchanged++
		return nil
	}
	now := target.Now.UTC().Format("2006-01-02T15:04:05Z")
	for i := range next {
		next[i].ID, next[i].CreatedAt, next[i].UpdatedAt = generateUUID(), now, now
	}
	data, _ := json.Marshal(append(others, next...)) // plain structs
	if len(data) > maxPageOverridesBytes {
		res.LeftOut++
		res.Notes = append(res.Notes, "The section layout of one page was left out: it is larger than the layout editor saves.")
		return nil
	}
	if _, err := tx.Exec(ctx, `INSERT INTO user_settings (user_id, key, value) VALUES ($1, $2, $3)
		ON CONFLICT (user_id, key) DO UPDATE SET value = excluded.value`, target.UserID, page.key(), string(data)); err != nil {
		return fmt.Errorf("writing section overrides %s: %w", page.key(), err)
	}
	if len(mine) == 0 {
		res.Added++
	} else {
		res.Updated++
	}
	return nil
}

// pageOverrides reads one page's overrides: the profile's own and every
// other profile's.
func pageOverrides(ctx context.Context, tx pgx.Tx, target userdata.Target, page sectionPage) (mine, others []userstore.SectionOverride, err error) {
	key := page.key()
	value, err := getSetting(ctx, tx, target.UserID, key)
	if err != nil {
		return nil, nil, err
	}
	var existing []userstore.SectionOverride
	if value != "" {
		if err := json.Unmarshal([]byte(value), &existing); err != nil {
			return nil, nil, fmt.Errorf("decoding section overrides %s: %w", key, err)
		}
	}
	for _, o := range existing {
		if o.ProfileID == target.ProfileID {
			mine = append(mine, o)
		} else {
			others = append(others, o)
		}
	}
	return mine, others, nil
}

// canonicalJSON re-encodes a JSON document so equal values compare equal;
// anything else is returned as it is.
func canonicalJSON(s string) string {
	var v any
	if s == "" || json.Unmarshal([]byte(s), &v) != nil {
		return s
	}
	out, err := json.Marshal(v)
	if err != nil {
		return s
	}
	return string(out)
}

// sameOverrides compares two override lists ignoring ids and times.
func sameOverrides(a, b []userstore.SectionOverride) bool {
	norm := func(list []userstore.SectionOverride) []userstore.SectionOverride {
		out := make([]userstore.SectionOverride, len(list))
		for i, o := range list {
			o.ID, o.CreatedAt, o.UpdatedAt, o.ProfileID = "", "", "", ""
			// A configuration a restore remapped is re-encoded: compare
			// it by value, not by its bytes.
			o.Config, o.UserConfig = canonicalJSON(o.Config), canonicalJSON(o.UserConfig)
			if o.Lock != nil && o.Lock.Base != nil {
				base := *o.Lock.Base
				base.Config = json.RawMessage(canonicalJSON(string(base.Config)))
				o.Lock = &userstore.SectionLock{Version: o.Lock.Version, Base: &base}
			}
			out[i] = o
		}
		sort.Slice(out, func(i, j int) bool {
			x, _ := json.Marshal(out[i])
			y, _ := json.Marshal(out[j])
			return bytes.Compare(x, y) < 0
		})
		return out
	}
	return len(a) == len(b) && reflect.DeepEqual(norm(a), norm(b))
}
