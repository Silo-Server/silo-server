package sections

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

const lockRules = `{"filter_type":"movie","sort":"added_at"}`

func lockPage() SelectedPage {
	row := func(id string, position int, featured bool, config string) *PageSection {
		return &PageSection{ID: id, Scope: scopeHome, Position: position, SectionType: SectionRecentlyAdded, Title: "Title " + id,
			TitleKey: "key." + id, Featured: featured, ItemLimit: 20, Config: json.RawMessage(config), Enabled: true}
	}
	return SelectedPage{Rows: []*PageSection{row("a", 0, true, lockRules), row("b", 1, true, `{}`), row("c", 2, false, `{}`)}}
}

// saveRows runs one whole-page save the way the handler does.
func saveRows(page SelectedPage, saved []userstore.SectionOverride, writes ...userstore.SectionOverride) []userstore.SectionOverride {
	return NormalizeOverrides(page, saved, writes, 0)
}

func overrideFor(t *testing.T, rows []userstore.SectionOverride, section string) userstore.SectionOverride {
	t.Helper()
	for _, o := range rows {
		if o.SectionID == section {
			return o
		}
	}
	t.Fatalf("no override of %s in %+v", section, rows)
	return userstore.SectionOverride{}
}

func isLocked(o userstore.SectionOverride) bool { return o.Lock != nil && o.Lock.Base != nil }

// Every change but a move locks a row, and a value equal to the row's own is
// no change, however a client spells it.
func TestNormalizeOverridesLocksOnlyRealChanges(t *testing.T) {
	for name, tc := range map[string]struct {
		write  userstore.SectionOverride
		locked bool
	}{
		"rename":                      {userstore.SectionOverride{SectionID: "a", Title: "Mine"}, true},
		"limit":                       {userstore.SectionOverride{SectionID: "a", ItemLimit: new(12)}, true},
		"config":                      {userstore.SectionOverride{SectionID: "a", Config: `{"filter_type":"series"}`}, true},
		"library choice":              {userstore.SectionOverride{SectionID: "a", Config: `{"library_choice":{"mode":"only","library_ids":[3]}}`}, true},
		"hide":                        {userstore.SectionOverride{SectionID: "a", Hidden: true}, true},
		"remove":                      {userstore.SectionOverride{SectionID: "a", Removed: true}, true},
		"hero off":                    {userstore.SectionOverride{SectionID: "a", Featured: new(false)}, true},
		"hero on":                     {userstore.SectionOverride{SectionID: "c", Featured: new(true)}, true},
		"move":                        {userstore.SectionOverride{SectionID: "a", Position: new(7)}, false},
		"full echo":                   {userstore.SectionOverride{SectionID: "a", Position: new(0), Title: "Title a", ItemLimit: new(20), Featured: new(true), Config: `{"sort":"added_at", "filter_type":"movie"}`}, false},
		"choice of every library":     {userstore.SectionOverride{SectionID: "a", Position: new(0), Config: `{"library_choice":{"mode":"all"}}`}, false},
		"null config":                 {userstore.SectionOverride{SectionID: "a", Position: new(0), Config: `null`}, false},
		"empty config replaces rules": {userstore.SectionOverride{SectionID: "a", Config: `{}`}, true},
	} {
		t.Run(name, func(t *testing.T) {
			got := overrideFor(t, saveRows(lockPage(), nil, tc.write), tc.write.SectionID)
			if isLocked(got) != tc.locked || got.Lock == nil {
				t.Fatalf("stored %+v, want locked %v and compared", got, tc.locked)
			}
			if !tc.locked && changesRow(got) {
				t.Errorf("an unlocked row still pins %+v", got)
			}
			if tc.locked && got.Lock.Base.TitleKey != "key."+tc.write.SectionID {
				t.Errorf("base %+v lost the title key", got.Lock.Base)
			}
		})
	}
	if left := saveRows(lockPage(), nil, userstore.SectionOverride{SectionID: "a", Title: "Title a"}); len(left) != 0 {
		t.Errorf("an override that changes nothing is stored: %+v", left)
	}
}

// Going back to the libraries of the server's row unlocks it, although editors
// save a library choice where the server's row has an older include key. It
// stays locked where the two show different titles.
func TestNormalizeOverridesUnlocksOnTheServersLibraries(t *testing.T) {
	const onlyThree = `{"library_choice":{"mode":"only","library_ids":[3]}}`
	for name, tc := range map[string]struct {
		rowType       SectionType
		server, write string
		locked        bool
	}{
		"list":              {SectionRecentlyAdded, `{"filter_library_ids":[3]}`, onlyThree, false},
		"single id":         {SectionRecentlyReleased, `{"filter_library_id":3}`, onlyThree, false},
		"query definition":  {SectionGenre, `{"library_ids":[3],"media_scope":"movie"}`, onlyThree, false},
		"any order":         {SectionWatchlist, `{"filter_library_ids":[4],"filter_library_id":3}`, `{"library_choice":{"mode":"only","library_ids":[3,4]}}`, false},
		"empty list":        {SectionRecentlyAdded, `{"filter_library_ids":[]}`, `{"library_choice":{"mode":"all"}}`, false},
		"no type limit":     {SectionTrendingDiscover, `{}`, `{"library_choice":{"mode":"all"}}`, false},
		"listening":         {SectionContinueWatching, `{"continue_type":"listening","filter_library_ids":[3]}`, onlyThree, false},
		"other library":     {SectionRecentlyAdded, `{"filter_library_ids":[4]}`, onlyThree, true},
		"every library":     {SectionRecentlyAdded, `{"filter_library_ids":[3]}`, `{"library_choice":{"mode":"all"}}`, true},
		"all but it":        {SectionRecentlyAdded, `{"filter_library_ids":[3]}`, `{"library_choice":{"mode":"except","library_ids":[3]}}`, true},
		"next up follows":   {SectionContinueWatching, `{"filter_library_ids":[3]}`, onlyThree, true},
		"key never read":    {SectionTrendingDiscover, `{"filter_library_ids":[3]}`, onlyThree, true},
		"unusable id":       {SectionGenre, `{"filter_library_ids":[0,3]}`, onlyThree, true},
		"other type filter": {SectionRecentlyAdded, `{"filter_library_ids":[3],"media_scope":"movie"}`, `{"media_scope":"movie","library_choice":{"mode":"only","library_ids":[3]}}`, true},
		"generated row":     {SectionRecentlyAdded, `{"filter_library_id":3,"generated_source":"home_library_recent"}`, `{"generated_source":"home_library_recent","library_choice":{"mode":"only","library_ids":[3]}}`, true},
	} {
		t.Run(name, func(t *testing.T) {
			page := lockPage()
			page.Rows[0].SectionType, page.Rows[0].Config = tc.rowType, json.RawMessage(tc.server)
			saved := saveRows(page, nil, userstore.SectionOverride{SectionID: "a", Position: new(0), Config: `{"library_choice":{"mode":"only","library_ids":[9]}}`})
			if !isLocked(overrideFor(t, saved, "a")) {
				t.Fatal("another library did not lock the row")
			}
			got := overrideFor(t, saveRows(page, saved, userstore.SectionOverride{SectionID: "a", Position: new(0), Config: tc.write}), "a")
			if isLocked(got) != tc.locked {
				t.Errorf("stored %+v, want locked %v", got, tc.locked)
			}
		})
	}

	// A library page ignores a library choice, so one there locks nothing.
	page := lockPage()
	page.Rows[0].Scope, page.Rows[0].Config = scopeLibrary, json.RawMessage(`{"filter_library_ids":[4]}`)
	if got := overrideFor(t, saveRows(page, nil, userstore.SectionOverride{SectionID: "a", Position: new(0), Config: onlyThree}), "a"); isLocked(got) {
		t.Errorf("a choice on a library page is stored as %+v", got)
	}
}

// A saved row is compared with the version it was locked at. Going back to that
// version unlocks it even when the administrator changed the same field, and a
// client that knows nothing of locks and resends what it saw keeps the lock.
func TestNormalizeOverridesComparesWithTheLockedVersion(t *testing.T) {
	page := lockPage()
	saved := saveRows(page, nil, userstore.SectionOverride{ID: "o1", SectionID: "a", ItemLimit: new(30)})
	page.Rows[0].ItemLimit, page.Rows[0].Title = 40, "Renamed by admin"

	// The saved entry's id is not kept by every client.
	resent := saveRows(page, saved, userstore.SectionOverride{ID: "o2", SectionID: "a", Position: new(3), Title: "Title a", ItemLimit: new(30), Config: lockRules})
	kept := overrideFor(t, resent, "a")
	if !isLocked(kept) || kept.Lock.Base.ItemLimit != 20 || kept.Title != "" || kept.Config != "" {
		t.Fatalf("resent row = %+v (base %+v), want the first lock with only the limit", kept, kept.Lock.Base)
	}
	rows := ApplyLocks(page.Rows, resent)
	if rows[0].Title != "Title a" || page.Rows[0].Title != "Renamed by admin" {
		t.Errorf("locked row shows %q (server %q)", rows[0].Title, page.Rows[0].Title)
	}

	undone := saveRows(page, resent, userstore.SectionOverride{SectionID: "a", Position: new(3), ItemLimit: new(20)})
	if got := overrideFor(t, undone, "a"); isLocked(got) || got.ItemLimit != nil || *got.Position != 3 {
		t.Fatalf("undone row = %+v, want only the position", got)
	}
	if rows := ApplyLocks(page.Rows, undone); rows[0].ItemLimit != 40 {
		t.Errorf("unlocked row shows limit %d, want the administrator's 40", rows[0].ItemLimit)
	}

	// Disabled rows keep a lock for when they return; it survives a resend.
	gone := SelectedPage{Rows: page.Rows[1:]}
	if got := overrideFor(t, saveRows(gone, resent, kept), "a"); !isLocked(got) {
		t.Errorf("a locked row off the page lost its lock: %+v", got)
	}
	if got := overrideFor(t, saveRows(gone, nil, userstore.SectionOverride{SectionID: "a", Title: "Mine"}), "a"); got.Lock != nil {
		t.Errorf("an unknown row got a made-up base: %+v", got)
	}
}

// Losing the hero to another row is no change of the row that lost it. Turning
// the hero off is, and stays so when another row is picked later.
func TestNormalizeOverridesTellsLosingTheHeroFromTurningItOff(t *testing.T) {
	page := lockPage()
	hero := func(rows []userstore.SectionOverride) string { return pageHero(page, rows) }
	own := func(featured *bool) userstore.SectionOverride {
		return userstore.SectionOverride{ID: "own", IsUserAdded: true, UserSectionType: string(SectionRecentlyAdded), Position: new(9), Featured: featured}
	}
	off := func(id string) userstore.SectionOverride {
		return userstore.SectionOverride{SectionID: id, Position: new(1), Featured: new(false)}
	}
	pick := func(id string) userstore.SectionOverride {
		return userstore.SectionOverride{SectionID: id, Position: new(1), Featured: new(true)}
	}

	// a -> b, both featured by the administrator: b must win although its value
	// equals the server's.
	rows := saveRows(page, nil, off("a"), pick("b"))
	if isLocked(overrideFor(t, rows, "a")) || !isLocked(overrideFor(t, rows, "b")) || hero(rows) != "b" {
		t.Fatalf("a to b: hero %q, rows %+v", hero(rows), rows)
	}
	// b -> own row, with a's loss echoed again.
	rows = saveRows(page, rows, off("a"), off("b"), own(new(true)))
	if isLocked(overrideFor(t, rows, "a")) || isLocked(overrideFor(t, rows, "b")) || hero(rows) != "own" {
		t.Fatalf("b to own: hero %q, rows %+v", hero(rows), rows)
	}
	// The own row gives the hero up: the server's hero is back.
	if rows = saveRows(page, rows, own(nil)); hero(rows) != "a" {
		t.Fatalf("own row off: hero %q, want a", hero(rows))
	}

	// Turned off on purpose, then another row picked and dropped again.
	rows = saveRows(page, nil, off("a"))
	if !isLocked(overrideFor(t, rows, "a")) || hero(rows) != "b" {
		t.Fatalf("off: hero %q, rows %+v", hero(rows), rows)
	}
	rows = saveRows(page, rows, off("a"), own(new(true)))
	rows = saveRows(page, rows, off("a"), own(nil))
	if !isLocked(overrideFor(t, rows, "a")) || hero(rows) != "b" {
		t.Fatalf("off, then own picked and dropped: hero %q, rows %+v", hero(rows), rows)
	}
	// Picked again, a is the server's hero as it was: unlocked.
	rows = saveRows(page, rows, pick("a"))
	if isLocked(overrideFor(t, rows, "a")) || hero(rows) != "a" {
		t.Fatalf("a picked again: hero %q, rows %+v", hero(rows), rows)
	}
	// A hidden row's false is what clients show for it, not a choice.
	hidden := off("a")
	hidden.Hidden = true
	rows = saveRows(page, saveRows(page, nil, hidden), userstore.SectionOverride{SectionID: "a", Position: new(0)})
	if isLocked(overrideFor(t, rows, "a")) || hero(rows) != "a" {
		t.Errorf("hidden and shown again: hero %q, rows %+v", hero(rows), rows)
	}
}

// Entries saved before rows could lock are compared once, against the page of
// that moment; a later run against an edited page changes nothing.
func TestNormalizeOverridesClassifiesOlderEntriesOnce(t *testing.T) {
	page := lockPage()
	older := []userstore.SectionOverride{
		{ID: "pin", SectionID: "a", Position: new(4), Title: "Title a", ItemLimit: new(20), Config: lockRules, CreatedAt: "then"},
		{ID: "changed", SectionID: "b", Title: "Mine", CreatedAt: "then"},
		{ID: "gone", SectionID: "x", Title: "Mine", CreatedAt: "then"},
	}
	first := NormalizeOverrides(page, older, older, len(older))
	if isLocked(overrideFor(t, first, "a")) || !isLocked(overrideFor(t, first, "b")) || overrideFor(t, first, "x").Lock != nil {
		t.Fatalf("classified %+v", first)
	}
	if first[0].CreatedAt != "then" || *first[0].Position != 4 {
		t.Errorf("stamps or position lost: %+v", first[0])
	}
	page.Rows[0].ItemLimit, page.Rows[1].Title = 30, "Mine"
	if again := NormalizeOverrides(page, first, first, len(first)); !reflect.DeepEqual(again, first) {
		t.Errorf("a second run changed %+v to %+v", first, again)
	}
}

// The last of several entries for one row wins. One that changes nothing leaves
// the server's row, not what an earlier entry said.
func TestNormalizeOverridesKeepsTheLastEntryOfARow(t *testing.T) {
	page := lockPage()
	entries := []userstore.SectionOverride{
		{ID: "o1", SectionID: "a", Title: "Earlier"}, {ID: "o2", SectionID: "a", Title: "Title a"},
		{ID: "o3", SectionID: "b", Title: "Earlier"}, {ID: "o4", SectionID: "b", Position: new(5), ItemLimit: new(9)},
	}
	for name, kept := range map[string]int{"saved": 0, "classified": len(entries), "one kept": 1} {
		t.Run(name, func(t *testing.T) {
			got := NormalizeOverrides(page, entries[:kept], entries, kept)
			if len(got) != 1 || got[0].ID != "o4" || got[0].Title != "" || !isLocked(got[0]) {
				t.Fatalf("stored %+v, want only the last entry of b", got)
			}
			rows := Resolve(ApplyLocks(page.Rows, got), OverridesOf(got))
			if rows[0].Title != "Title a" {
				t.Errorf("a shows %q, want the server's title", rows[0].Title)
			}
		})
	}
	// Going back to a lock follows the last saved entry, too.
	saved := saveRows(page, nil, userstore.SectionOverride{SectionID: "a", Title: "Mine"})
	saved = append(saved, userstore.SectionOverride{SectionID: "a", Position: new(2)})
	page.Rows[0].ItemLimit = 40
	if got := overrideFor(t, saveRows(page, saved, userstore.SectionOverride{SectionID: "a", Title: "New"}), "a"); got.Lock.Base.ItemLimit != 40 {
		t.Errorf("locked at limit %d, want the row the page showed", got.Lock.Base.ItemLimit)
	}
}

func TestCompareRowsSaysWhatChanged(t *testing.T) {
	row := func(id string) ResolvedSection {
		return ResolvedSection{ID: id, Title: id, Config: json.RawMessage(`{"a":1,"b":2}`)}
	}
	edited := row("edited")
	edited.Config = json.RawMessage(`{"a":1}`)
	several := row("moved")
	several.Title, several.ItemLimit, several.Featured = "Renamed", 40, true
	respelled := row("same")
	respelled.Config = json.RawMessage(`{"b":2, "a":1}`)
	custom := ResolvedSection{ID: "own", IsCustom: true}
	got := CompareRows(
		[]ResolvedSection{row("moved"), row("same"), row("edited"), custom, row("removed"), row("last")},
		[]ResolvedSection{row("new"), respelled, edited, row("last"), several})
	ids := func(rows []ResolvedSection) (out []string) {
		for _, r := range rows {
			out = append(out, r.ID)
		}
		return out
	}
	if have, want := [][]string{ids(got.New), ids(got.Removed)}, [][]string{{"new"}, {"removed"}}; !reflect.DeepEqual(have, want) {
		t.Errorf("new, removed = %v, want %v", have, want)
	}
	want := []ChangedRow{
		{ResolvedSection: edited, Changes: []RowChange{RowChangeOptions}, Before: row("edited")},
		{ResolvedSection: several, Changes: []RowChange{RowChangeTitle, RowChangeItemLimit, RowChangeHero, RowChangePosition}, Before: row("moved")},
	}
	if !reflect.DeepEqual(got.Changed, want) {
		t.Errorf("changed = %+v\nwant      %+v", got.Changed, want)
	}
}

// An unreadable freeze must not read as "not frozen".
func TestFreezeFailsClosed(t *testing.T) {
	for _, record := range []string{`{`, `{"version":9,"pages":{"home":[]}}`, `{"version":1,"pages":{"library:1":[]}}`, `{"version":1,"pages":{"home":{}}}`} {
		freeze, err := ParseFreeze(record)
		if err == nil {
			_, _, err = freeze.Page(scopeHome, nil)
		}
		if err == nil {
			t.Errorf("record %s read as a page", record)
		}
	}
}
