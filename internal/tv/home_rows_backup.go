package tv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/backup/userdata"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// HomeRowsBackupData carries a profile's On Now rows on Home in restore sets
// and profile exports (userdata.Type): its own rows, and its choices about
// the administrator's rows, all of them whatever is on or off when it is
// taken. A row stands after a section, which the document names by what it
// is, not by an id another server or a sections import would not know: one
// of the administrator's sections by its id, type and title, one of the
// profile's own by its recipe, title and config. An import replaces the
// profile's rows with the document's when they differ, and writes nothing
// when they are the same. A restore asks nothing outside its transaction;
// the import of a profile's own export (Target.Untrusted), which whoever
// holds the file could have edited, stores only what the profile could have
// saved itself (SetHomeRowsAccess).
type HomeRowsBackupData struct{}

const homeRowsDataID = "tv_home_rows"

// HomeRowsAccess is what a profile is shown of the On Now rows: whether it
// has live TV at all, whether it is shown a source's channels, and which of
// the administrator's rows it is shown (enabled, and of a source it is shown).
type HomeRowsAccess struct {
	LiveTV bool
	Sees   func(source HomeRowSource) (bool, error)
	Shown  map[string]bool
}

// homeRowsAccess answers a profile's HomeRowsAccess (SetHomeRowsAccess).
var homeRowsAccess atomic.Pointer[func(ctx context.Context, userID int, profileID string) (HomeRowsAccess, error)]

// SetHomeRowsAccess sets what an import of a profile's own export asks to
// know what the profile is shown, so that it stores nothing the profile could
// not have saved itself. Without it such an import stores nothing. It returns
// a function that puts back what was set before.
func SetHomeRowsAccess(of func(ctx context.Context, userID int, profileID string) (HomeRowsAccess, error)) (restore func()) {
	var next *func(ctx context.Context, userID int, profileID string) (HomeRowsAccess, error)
	if of != nil {
		next = &of
	}
	prior := homeRowsAccess.Swap(next)
	return func() { homeRowsAccess.CompareAndSwap(next, prior) }
}

type homeRowsDocument struct {
	Rows    []homeRowEntry    `json:"rows"`
	Choices []homeChoiceEntry `json:"choices"`
}

type homeRowEntry struct {
	Title        string      `json:"title"`
	Source       string      `json:"source"`
	CollectionID string      `json:"collection_id"`
	Group        string      `json:"group"`
	ItemLimit    int         `json:"item_limit"`
	After        *homeAnchor `json:"after"`
	Order        int         `json:"order"`
	Hidden       bool        `json:"hidden"`
}

type homeChoiceEntry struct {
	Row    string      `json:"row"`
	Hidden bool        `json:"hidden"`
	Placed bool        `json:"placed"`
	After  *homeAnchor `json:"after"`
	Order  int         `json:"order"`
}

// homeAnchor names the section a row stands after: one of the
// administrator's, or one of the profile's own.
type homeAnchor struct {
	Section *homeAdminSection `json:"section,omitempty"`
	Own     *homeOwnSection   `json:"own,omitempty"`
}

type homeAdminSection struct {
	ID    string `json:"id"`
	Type  string `json:"type"`
	Title string `json:"title"`
}

// homeOwnSection is one of the profile's own sections; its config is bounded
// as the user store's section override bounds one (userstore's UserConfig).
type homeOwnSection struct {
	Type   string `json:"type"`
	Title  string `json:"title"`
	Config string `json:"config" bound:"65536"`
}

func (HomeRowsBackupData) ID() string { return homeRowsDataID }

func (HomeRowsBackupData) Tables() []string { return []string{"tv_home_rows", "tv_home_row_choices"} }

func (HomeRowsBackupData) Export(ctx context.Context, tx pgx.Tx, owner userdata.Owner, _ userdata.Keep) (userdata.Export, error) {
	repo := &Repository{db: tx}
	own, choices, err := repo.ProfileHomeRows(ctx, owner.UserID, owner.ProfileID)
	if err != nil {
		return userdata.Export{}, fmt.Errorf("reading On Now rows: %w", err)
	}
	pages, err := readHomePage(ctx, tx, owner)
	if err != nil {
		return userdata.Export{}, err
	}
	doc := homeRowsDocument{Rows: []homeRowEntry{}, Choices: []homeChoiceEntry{}}
	for _, row := range own {
		doc.Rows = append(doc.Rows, homeRowEntry{Title: row.Title, Source: row.Source.Source, CollectionID: row.Source.CollectionID,
			Group: row.Source.Group, ItemLimit: row.ItemLimit, After: pages.anchorOf(row.After), Order: row.SortOrder, Hidden: !row.Enabled})
	}
	for _, choice := range choices {
		doc.Choices = append(doc.Choices, homeChoiceEntry{Row: choice.RowID, Hidden: choice.Hidden, Placed: choice.Placed,
			After: pages.anchorOf(choice.After), Order: choice.SortOrder})
	}
	data, _ := json.Marshal(doc) // strings, numbers and pointers to them always encode
	// With nothing to carry the unit stays out of a profile export, which an
	// older server without it can then still import.
	count := len(doc.Rows) + len(doc.Choices)
	return userdata.Export{Data: data, Count: count, Omit: count == 0}, nil
}

func (HomeRowsBackupData) Validate(data json.RawMessage) (userdata.Summary, error) {
	doc, err := decodeHomeRows(data)
	if err != nil {
		return userdata.Summary{}, err
	}
	return userdata.Summary{Count: len(doc.Rows) + len(doc.Choices)}, nil
}

func decodeHomeRows(data json.RawMessage) (homeRowsDocument, error) {
	var doc homeRowsDocument
	if err := userdata.DecodeStrict(data, &doc); err != nil {
		return doc, err
	}
	if len(doc.Rows) > MaxHomeRows || len(doc.Choices) > 4*MaxHomeRows {
		return doc, errors.New("too many On Now rows")
	}
	for i, row := range doc.Rows {
		if err := checkHomeRow(fmt.Sprintf("rows[%d]", i), HomeRow{Title: row.Title, ItemLimit: row.ItemLimit,
			Source: HomeRowSource{Source: row.Source, CollectionID: row.CollectionID, Group: row.Group}}); err != nil {
			return doc, err
		}
		if err := row.After.check(fmt.Sprintf("rows[%d].after", i)); err != nil {
			return doc, err
		}
	}
	chosen := map[string]bool{}
	for i, choice := range doc.Choices {
		if choice.Row == "" || len(choice.Row) > MaxHomeRowCollectionID || strings.ContainsRune(choice.Row, 0) {
			return doc, errors.New("an On Now row choice names no row")
		}
		if chosen[choice.Row] {
			return doc, fmt.Errorf("choices[%d] names an On Now row named before", i)
		}
		chosen[choice.Row] = true
		if err := choice.After.check(fmt.Sprintf("choices[%d].after", i)); err != nil {
			return doc, err
		}
	}
	return doc, nil
}

// check refuses an anchor that names no section, or two.
func (a *homeAnchor) check(field string) error {
	switch {
	case a == nil:
		return nil
	case (a.Section == nil) == (a.Own == nil):
		return fmt.Errorf("%s names one section: an administrator's or one of the profile's own", field)
	case a.Section != nil && (a.Section.ID == "" || len(a.Section.ID) > MaxHomeRowSection || a.Section.Type == ""):
		return fmt.Errorf("%s names an administrator's section by its id and kind", field)
	case a.Own != nil && a.Own.Type == "":
		return fmt.Errorf("%s names one of the profile's own sections by its kind", field)
	}
	return nil
}

func (d HomeRowsBackupData) Import(ctx context.Context, tx pgx.Tx, target userdata.Target, data json.RawMessage) (userdata.Result, error) {
	plan, err := d.plan(ctx, tx, target, data)
	if err != nil || !plan.result.Changed() {
		return plan.result, err
	}
	if err := (&Repository{db: tx}).ReplaceProfileHomeRows(ctx, target.UserID, target.ProfileID, "", plan.own, plan.choices); err != nil {
		return userdata.Result{}, fmt.Errorf("writing On Now rows: %w", err)
	}
	return plan.result, nil
}

func (d HomeRowsBackupData) Pending(ctx context.Context, tx pgx.Tx, target userdata.Target, data json.RawMessage) (userdata.Result, error) {
	plan, err := d.plan(ctx, tx, target, data)
	return plan.result, err
}

// homeRowsPlan is what an import writes: the mapped rows and choices, and
// how they compare with the profile's.
type homeRowsPlan struct {
	own     []HomeRow
	choices []HomeRowChoice
	result  userdata.Result
}

// plan maps the document to this server. A restore keeps what this server
// can hold: a row of a collection it does not hold, and a choice about a row
// of the administrator's it does not hold, are left out. The import of a
// profile's own export keeps what the profile could have saved itself: a row
// of channels it is shown (or one it has kept as it was), and a choice about
// an administrator's row it is shown; anything else is left out, as what
// does not exist is, and a profile that may not watch live TV writes
// nothing. An anchor that does not name one section puts the row at the
// top. A document with nothing in it changes nothing.
func (HomeRowsBackupData) plan(ctx context.Context, tx pgx.Tx, target userdata.Target, data json.RawMessage) (homeRowsPlan, error) {
	var plan homeRowsPlan
	doc, err := decodeHomeRows(data)
	if err != nil || len(doc.Rows)+len(doc.Choices) == 0 {
		return plan, err
	}
	access := untrustedAccess(target)
	if access != nil && !access.liveTV {
		plan.result.LeftOut = len(doc.Rows) + len(doc.Choices)
		return plan, nil
	}
	pages, err := readHomePage(ctx, tx, target.Owner)
	if err != nil {
		return plan, err
	}
	own, choices, err := (&Repository{db: tx}).ProfileHomeRows(ctx, target.UserID, target.ProfileID)
	if err != nil {
		return plan, err
	}
	mapConfig := func(config string) string { return mappedConfig(ctx, target, config) }
	// The profile's own rows, compared by what they are; a document whose
	// rows are all here and nothing else is, changes nothing.
	have := map[string]int{}
	for _, row := range own {
		have[homeRowKey(row)]++
	}
	for _, entry := range doc.Rows {
		row := HomeRow{Title: entry.Title, ItemLimit: entry.ItemLimit, After: pages.sectionOf(entry.After, target.SameServer, mapConfig), SortOrder: entry.Order,
			Enabled: !entry.Hidden, Source: HomeRowSource{Source: entry.Source, CollectionID: entry.CollectionID, Group: entry.Group}.Trimmed()}
		key := homeRowKey(row)
		if !keepsRow(ctx, tx, access, row, have[key] > 0) {
			plan.result.LeftOut++
			continue
		}
		plan.own = append(plan.own, row)
		if have[key] > 0 {
			have[key]--
			plan.result.Unchanged++
		} else {
			plan.result.Added++
		}
	}
	extra := 0
	for _, n := range have {
		extra += n
	}
	// The choices an import may hold, and those the profile has of them.
	holds := func(row string) bool {
		if access != nil {
			return access.shown[row]
		}
		return exists(ctx, tx, `SELECT EXISTS (SELECT 1 FROM tv_home_rows WHERE id = $1 AND profile_id IS NULL)`, row)
	}
	chose := map[string]HomeRowChoice{}
	for _, choice := range choices {
		if holds(choice.RowID) {
			chose[choice.RowID] = choice
		}
	}
	for _, entry := range doc.Choices {
		if !holds(entry.Row) {
			plan.result.LeftOut++
			continue
		}
		choice := HomeRowChoice{RowID: entry.Row, Hidden: entry.Hidden, Placed: entry.Placed,
			After: pages.sectionOf(entry.After, target.SameServer, mapConfig), SortOrder: entry.Order}
		plan.choices = append(plan.choices, choice)
		old, ok := chose[choice.RowID]
		switch {
		case !ok:
			plan.result.Added++
		case sameChoice(old, choice):
			plan.result.Unchanged++
			delete(chose, choice.RowID)
		default:
			plan.result.Updated++
			delete(chose, choice.RowID)
		}
	}
	if !plan.result.Changed() && (extra > 0 || len(chose) > 0) {
		// The profile has rows the document does not: replacing drops them.
		plan.result.Updated++
	}
	return plan, nil
}

// mappedConfig is an own section's config with the libraries and
// collections it names mapped to this server's, as the section import maps
// them (userdata.Target), so it can be matched with the section that import
// stored. A config it cannot read is left as it is.
func mappedConfig(ctx context.Context, target userdata.Target, config string) string {
	mapped, ok := userdata.RemapQueryLibraries(json.RawMessage(config), target.MapLibrary)
	var doc map[string]json.RawMessage
	if !ok || json.Unmarshal(mapped, &doc) != nil {
		return config
	}
	for _, field := range []string{userdata.LibraryCollectionField, userdata.UserCollectionField} {
		var id string
		if json.Unmarshal(doc[field], &id) != nil || id == "" {
			continue
		}
		if local, ok, err := target.MapCollection(ctx, field, id); err == nil && ok {
			doc[field], _ = json.Marshal(local) // a string
		}
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return config
	}
	return string(out)
}

// homeRowsVetted is what the profile of a profile's own export is shown, as
// Vet read it before the import's transaction: whether it has live TV, each
// source the document names and whether it is shown it, and the
// administrator's rows it is shown.
type homeRowsVetted struct {
	liveTV bool
	sees   map[HomeRowSource]bool
	shown  map[string]bool
}

// Vet reads what the profile is shown of what the document names
// (userdata.Vetter), through SetHomeRowsAccess; without it, nothing.
func (HomeRowsBackupData) Vet(ctx context.Context, owner userdata.Owner, data json.RawMessage) (any, error) {
	vetted := homeRowsVetted{sees: map[HomeRowSource]bool{}}
	doc, err := decodeHomeRows(data)
	of := homeRowsAccess.Load()
	if err != nil || of == nil {
		return vetted, err
	}
	access, err := (*of)(ctx, owner.UserID, owner.ProfileID)
	if err != nil || !access.LiveTV {
		return vetted, err
	}
	vetted.liveTV, vetted.shown = true, access.Shown
	for _, row := range doc.Rows {
		source := HomeRowSource{Source: row.Source, CollectionID: row.CollectionID, Group: row.Group}.Trimmed()
		if _, asked := vetted.sees[source]; asked {
			continue
		}
		if vetted.sees[source], err = access.Sees(source); err != nil {
			return vetted, err
		}
	}
	return vetted, nil
}

// untrustedAccess is what Vet read for a profile's own export (nothing when
// it read nothing), and nil for a restore, which asks no one.
func untrustedAccess(target userdata.Target) *homeRowsVetted {
	if !target.Untrusted {
		return nil
	}
	vetted, _ := target.Vetted[homeRowsDataID].(homeRowsVetted)
	return &vetted
}

// keepsRow says whether an import keeps a row of the document: for a
// restore, one whose collection is here; for a profile's own export, one of
// channels the profile is shown, or one it already has as it is.
func keepsRow(ctx context.Context, tx pgx.Tx, access *homeRowsVetted, row HomeRow, had bool) bool {
	if access == nil {
		return row.Source.Source != HomeRowCollection ||
			exists(ctx, tx, `SELECT EXISTS (SELECT 1 FROM tv_collections WHERE id = $1)`, row.Source.CollectionID)
	}
	return had || access.sees[row.Source]
}

func homeRowKey(r HomeRow) string {
	after := "<top>"
	if r.After != nil {
		after = *r.After
	}
	return fmt.Sprintf("%q|%q|%q|%q|%d|%q|%d|%t", r.Title, r.Source.Source, r.Source.CollectionID, r.Source.Group, r.ItemLimit, after, r.SortOrder, r.Enabled)
}

func sameChoice(a, b HomeRowChoice) bool {
	return a.Hidden == b.Hidden && a.Placed == b.Placed && a.SortOrder == b.SortOrder &&
		(a.After == nil) == (b.After == nil) && (a.After == nil || *a.After == *b.After)
}

func exists(ctx context.Context, tx pgx.Tx, query string, arg string) bool {
	var here bool
	return tx.QueryRow(ctx, query, arg).Scan(&here) == nil && here
}

// homePage is what a profile's Home sections are, for naming the section a
// row stands after: the administrator's Home sections and the profile's own
// rows on Home.
type homePage struct {
	admin []homeAdminSection
	own   []ownSectionRow
}

type ownSectionRow struct {
	ID string
	homeOwnSection
}

// readHomePage reads the administrator's Home sections and the profile's own
// rows on Home (its section overrides, as the user store keeps them).
func readHomePage(ctx context.Context, tx pgx.Tx, owner userdata.Owner) (homePage, error) {
	var page homePage
	rows, err := tx.Query(ctx, `SELECT id, section_type, title FROM page_sections WHERE scope = 'home' ORDER BY position, id`)
	if err != nil {
		return page, fmt.Errorf("reading Home sections: %w", err)
	}
	for rows.Next() {
		var s homeAdminSection
		if err := rows.Scan(&s.ID, &s.Type, &s.Title); err != nil {
			rows.Close()
			return page, err
		}
		page.admin = append(page.admin, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return page, err
	}
	var value string
	err = tx.QueryRow(ctx, `SELECT value FROM user_settings WHERE user_id = $1 AND key = 'section_overrides:home:'`, owner.UserID).Scan(&value)
	if errors.Is(err, pgx.ErrNoRows) {
		return page, nil
	}
	if err != nil {
		return page, fmt.Errorf("reading Home overrides: %w", err)
	}
	// A value that does not decode names no section.
	var overrides []userstore.SectionOverride
	_ = json.Unmarshal([]byte(value), &overrides)
	for _, o := range overrides {
		if o.ProfileID == owner.ProfileID && o.SectionID == "" && o.ID != "" {
			page.own = append(page.own, ownSectionRow{ID: o.ID, homeOwnSection: homeOwnSection{Type: o.UserSectionType, Title: o.UserTitle, Config: o.UserConfig}})
		}
	}
	return page, nil
}

// anchorOf names the section id is in the document; nil for the top or a
// section that is gone.
func (p homePage) anchorOf(id *string) *homeAnchor {
	if id == nil {
		return nil
	}
	if i := slices.IndexFunc(p.admin, func(s homeAdminSection) bool { return s.ID == *id }); i >= 0 {
		return &homeAnchor{Section: &p.admin[i]}
	}
	if i := slices.IndexFunc(p.own, func(s ownSectionRow) bool { return s.ID == *id }); i >= 0 {
		return &homeAnchor{Own: &p.own[i].homeOwnSection}
	}
	return nil
}

// sectionOf is the id here of the section a document names, or nil (the
// top) when it does not name one section: an administrator's section by its
// id when the document is this server's and the section is of the same
// kind, else by its kind and title; one of the profile's own by its kind and
// title, told apart when two share them by its config (as JSON, however
// written, with what it names mapped by mapConfig as the section import
// mapped it). Two sections that both answer put the row at the top, not after a
// guess.
func (p homePage) sectionOf(anchor *homeAnchor, sameServer bool, mapConfig func(string) string) *string {
	switch {
	case anchor == nil:
		return nil
	case anchor.Section != nil:
		want := *anchor.Section
		if sameServer {
			if i := slices.IndexFunc(p.admin, func(s homeAdminSection) bool { return s.ID == want.ID && s.Type == want.Type }); i >= 0 {
				return new(p.admin[i].ID)
			}
		}
		return onlyOne(p.admin, func(s homeAdminSection) bool { return s.Type == want.Type && s.Title == want.Title },
			func(s homeAdminSection) string { return s.ID })
	case anchor.Own != nil:
		want := *anchor.Own
		alike := slices.DeleteFunc(slices.Clone(p.own), func(s ownSectionRow) bool { return s.Type != want.Type || s.Title != want.Title })
		if len(alike) == 1 {
			return new(alike[0].ID)
		}
		// As the section import stored it: its libraries and collections mapped.
		config := mapConfig(want.Config)
		return onlyOne(alike, func(s ownSectionRow) bool { return sameJSON(s.Config, config) }, func(s ownSectionRow) string { return s.ID })
	}
	return nil
}

// onlyOne is the id of the one section that answers, or nil for none or two.
func onlyOne[S any](sections []S, answers func(S) bool, id func(S) string) *string {
	var found *string
	for _, s := range sections {
		if !answers(s) {
			continue
		}
		if found != nil {
			return nil
		}
		found = new(id(s))
	}
	return found
}

// sameJSON compares two configs as JSON values, however each is written.
func sameJSON(a, b string) bool {
	var x, y any
	if json.Unmarshal([]byte(a), &x) != nil || json.Unmarshal([]byte(b), &y) != nil {
		return a == b
	}
	return reflect.DeepEqual(x, y)
}

// Prepare takes the rows lock of every account the import writes, in account
// order, before any row is written (userdata.Preparer): the lock a write of
// a profile's rows takes (ReplaceProfileHomeRows).
func (HomeRowsBackupData) Prepare(ctx context.Context, tx pgx.Tx, docs []userdata.Prepared) error {
	users := make([]int, 0, len(docs))
	for _, doc := range docs {
		users = append(users, doc.Owner.UserID)
	}
	slices.Sort(users)
	for _, user := range slices.Compact(users) {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1, $2)`, homeRowsLockClass, int32(user)); err != nil { //nolint:gosec // account ids are far below 2^31
			return err
		}
	}
	return nil
}
