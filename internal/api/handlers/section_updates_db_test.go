package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/userdb"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/storetest"
)

// sectionUpdatesFixture is a profile customizing server rows that an
// administrator then edits. Home may hold rows of other tests; the reads
// answer only this fixture's.
type sectionUpdatesFixture struct {
	*homeLibraryFixture
	repo *sections.Repository
	rows map[string]string // row id to its name in the test
}

func newSectionUpdatesFixture(t *testing.T) *sectionUpdatesFixture {
	t.Helper()
	f := &sectionUpdatesFixture{homeLibraryFixture: newHomeLibraryFixture(t), rows: map[string]string{}}
	f.repo = f.handler.repo
	return f
}

// eachSectionStore runs fn with the profile's data in each user store, for
// what a store must keep or serialize. Tests of what is made of that use one.
func eachSectionStore(t *testing.T, fn func(*testing.T, *sectionUpdatesFixture)) {
	for _, store := range []string{"Postgres", "SQLite"} {
		t.Run(store, func(t *testing.T) {
			f := newSectionUpdatesFixture(t)
			if store == "SQLite" {
				pool := userdb.NewUserDBPool(userdb.PoolConfig{DataDir: t.TempDir()})
				t.Cleanup(func() { _ = pool.Close() })
				f.useStore(t, userdb.NewSQLiteProvider(pool))
			}
			fn(t, f)
		})
	}
}

// admin creates a server row, on Home or on library's page.
func (f *sectionUpdatesFixture) admin(t *testing.T, name string, position, library int) *sections.PageSection {
	t.Helper()
	row := &sections.PageSection{Scope: "home", Position: position, SectionType: sections.SectionRecentlyAdded, Title: name, ItemLimit: 20,
		Enabled: true, Config: json.RawMessage(`{"filter_type":"movie"}`)}
	if library != 0 {
		row.Scope, row.LibraryID = "library", &library
	}
	created, err := f.repo.Create(t.Context(), row)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.repo.Delete(context.Background(), created.ID) })
	f.rows[created.ID] = name
	return created
}

func (f *sectionUpdatesFixture) edit(t *testing.T, row *sections.PageSection, change func(*sections.PageSection)) {
	t.Helper()
	change(row)
	if err := f.repo.Update(t.Context(), row); err != nil {
		t.Fatal(err)
	}
}

func (f *sectionUpdatesFixture) save(t *testing.T, library int, listed []string, writes ...SectionOverrideWrite) {
	t.Helper()
	ctx, _ := f.context(t)
	if err := f.handler.SaveProfileOverrides(ctx, f.query(library), listed, writes); err != nil {
		t.Fatal(err)
	}
}

func (f *sectionUpdatesFixture) query(library int) SectionOverridesQuery {
	q := SectionOverridesQuery{UserID: f.account, ProfileID: f.profile, Scope: "home"}
	if library != 0 {
		q.Scope, q.LibraryID = "library", strconv.Itoa(library)
	}
	return q
}

func (f *sectionUpdatesFixture) toggle(t *testing.T, on bool) {
	t.Helper()
	if err := f.handler.SetSectionUpdates(t.Context(), f.account, f.profile, on); err != nil {
		t.Fatal(err)
	}
}

func (f *sectionUpdatesFixture) updates(t *testing.T) SectionUpdates {
	t.Helper()
	_, viewer := f.context(t)
	got, err := f.handler.GetSectionUpdates(t.Context(), f.account, f.profile, viewer.Access)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// settings answers the editor's rows, by id.
func (f *sectionUpdatesFixture) settings(t *testing.T, library int) map[string]sections.ResolvedSection {
	t.Helper()
	ctx, viewer := f.context(t)
	rows, err := f.handler.ResolveProfileSectionSettings(ctx, f.account, f.profile, f.query(library).Scope, pageLibrary(f.query(library)), viewer.Access)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]sections.ResolvedSection{}
	for _, row := range rows {
		out[row.ID] = row
	}
	return out
}

// shown answers the names of the fixture's rows on the rendered page, in order.
func (f *sectionUpdatesFixture) shown(t *testing.T, library int) []string {
	t.Helper()
	ctx, viewer := f.context(t)
	names := []string{}
	add := func(id string) {
		if name, ok := f.rows[id]; ok {
			names = append(names, name)
		}
	}
	if library == 0 {
		layout, err := f.handler.HomeLayoutWithItems(ctx, viewer, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range layout.Layout.Sections {
			add(s.ID)
		}
		return names
	}
	layout, err := f.handler.LibraryLayout(ctx, library, viewer)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range layout.Sections {
		add(s.ID)
	}
	return names
}

func wantRows(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("%s = %v, want %v", what, got, want)
	}
}

// A change but a move locks a row (TestNormalizeOverridesLocksOnlyRealChanges
// in sections has every kind): the administrator's edits, a filter
// edit included, stop reaching it. Undoing the change brings in the server's
// row of that moment, also when the administrator edited the same field.
func TestSectionLocksDB(t *testing.T) {
	eachSectionStore(t, func(t *testing.T, f *sectionUpdatesFixture) {
		for name, tc := range map[string]struct {
			write  SectionOverrideWrite
			locked bool
		}{
			"rename": {SectionOverrideWrite{Title: "Mine"}, true},
			"hide":   {SectionOverrideWrite{Hidden: true}, true},
			"move":   {SectionOverrideWrite{Position: new(40)}, false},
		} {
			t.Run(name, func(t *testing.T) {
				row := f.admin(t, "Server", 10, 0)
				tc.write.SectionID = row.ID
				f.save(t, 0, []string{row.ID}, tc.write)
				before := f.settings(t, 0)[row.ID]
				if before.Locked != tc.locked {
					t.Fatalf("locked = %v, want %v", before.Locked, tc.locked)
				}

				f.edit(t, row, func(r *sections.PageSection) {
					r.Title, r.ItemLimit, r.Config = "Edited", 33, json.RawMessage(`{"filter_type":"movie","sort":"title"}`)
				})
				after := f.settings(t, 0)[row.ID]
				if !tc.locked {
					if after.Title != "Edited" || after.ItemLimit != 33 || after.Position != 40 || !strings.Contains(string(after.Config), "sort") {
						t.Fatalf("a moved row = %+v, want the administrator's edit in its own place", after)
					}
					return
				}
				if after.Title != before.Title || after.ItemLimit != before.ItemLimit || string(after.Config) != string(before.Config) || !after.Locked {
					t.Fatalf("a locked row changed from %+v to %+v", before, after)
				}

				// A client that knows of no lock resends the whole row it was
				// shown, under an id of its own.
				f.save(t, 0, []string{row.ID}, SectionOverrideWrite{SectionID: row.ID, Position: new(after.Position), Hidden: after.Hidden,
					Title: after.Title, ItemLimit: new(after.ItemLimit), Config: after.Config, Featured: new(after.Featured)})
				if resent := f.settings(t, 0)[row.ID]; !resent.Locked || resent.Title != before.Title || resent.ItemLimit != before.ItemLimit {
					t.Fatalf("a full resend left %+v, want %+v still locked", resent, before)
				}

				f.save(t, 0, []string{row.ID}, SectionOverrideWrite{SectionID: row.ID, Position: new(after.Position)})
				undone := f.settings(t, 0)[row.ID]
				if undone.Locked || undone.Title != "Edited" || undone.ItemLimit != 33 || undone.Hidden || !strings.Contains(string(undone.Config), "sort") {
					t.Fatalf("an undone row = %+v, want the administrator's current one", undone)
				}
				checkServerVersion(t, after, undone)
			})
		}

		t.Run("a row the administrator removes is gone, locked or not", func(t *testing.T) {
			deleted, disabled := f.admin(t, "Deleted", 1, 0), f.admin(t, "Disabled", 2, 0)
			f.save(t, 0, []string{deleted.ID, disabled.ID},
				SectionOverrideWrite{SectionID: deleted.ID, Title: "Mine"}, SectionOverrideWrite{SectionID: disabled.ID, Title: "Mine"})
			if err := f.repo.Delete(t.Context(), deleted.ID); err != nil {
				t.Fatal(err)
			}
			f.edit(t, disabled, func(r *sections.PageSection) { r.Enabled = false })
			for _, id := range []string{deleted.ID, disabled.ID} {
				if row, ok := f.settings(t, 0)[id]; ok {
					t.Errorf("the editor still lists %+v", row)
				}
			}
			for _, name := range f.shown(t, 0) {
				if name == "Deleted" || name == "Disabled" {
					t.Errorf("Home still shows %s", name)
				}
			}
			// Back on the page, it is the row the profile locked.
			f.edit(t, disabled, func(r *sections.PageSection) { r.Enabled, r.ItemLimit = true, 5 })
			if row := f.settings(t, 0)[disabled.ID]; !row.Locked || row.ItemLimit != 20 || row.Title != "Mine" {
				t.Errorf("a row enabled again = %+v, want the locked one", row)
			}
		})
	})
}

// checkServerVersion checks that a locked row said what unlocking it gave.
func checkServerVersion(t *testing.T, locked, unlocked sections.ResolvedSection) {
	t.Helper()
	offered := locked.ServerVersion
	if offered == nil || unlocked.ServerVersion != nil || offered.Title != unlocked.Title || offered.ItemLimit != unlocked.ItemLimit ||
		offered.Featured != unlocked.Featured || string(offered.Config) != string(unlocked.Config) {
		t.Fatalf("unlocking gave %+v, want what the lock offered: %+v", unlocked, offered)
	}
}

// checkServerLimit checks the item limit a locked Home row would unlock to.
func (f *sectionUpdatesFixture) checkServerLimit(t *testing.T, id string, want int) {
	t.Helper()
	if v := f.settings(t, 0)[id].ServerVersion; v == nil || v.ItemLimit != want {
		t.Errorf("server version = %+v, want item limit %d", v, want)
	}
}

// checkOtherReaders checks the reads of Home beside the page and the editor:
// Explore all of each row in onPage, the baseline, and an administrator
// customizing the profile, the last two by their rows' titles.
func (f *sectionUpdatesFixture) checkOtherReaders(t *testing.T, onPage map[string]bool, baselineTitles, adminTitles []string) {
	t.Helper()
	ctx, viewer := f.context(t)
	for id, want := range onPage {
		_, err := f.resolver.Resolve(ctx, catalog.CatalogRequest{Source: catalog.CatalogSourceSection, Scope: "home", SectionID: id, CursorPaging: true, Limit: 5}, viewer.Access)
		if (err == nil) != want {
			t.Errorf("Explore all of %s = %v, want it on the page: %v", f.rows[id], err, want)
		}
	}
	titles := func(rows []sections.ResolvedSection) (out []string) {
		for _, row := range rows {
			if f.rows[row.ID] != "" {
				out = append(out, row.Title)
			}
		}
		return out
	}
	baseline, err := f.handler.GetProfileSectionBaseline(ctx, f.account, f.profile, "home", nil)
	if err != nil {
		t.Fatal(err)
	}
	wantRows(t, "baseline", titles(baseline.VisibleSections), baselineTitles...)
	asAdmin, updatesOff, err := f.handler.ResolveAccountProfileSectionSettings(ctx, f.query(0), nil)
	if err != nil {
		t.Fatal(err)
	}
	if updatesOff == f.updates(t).Enabled {
		t.Errorf("an administrator's editor says updates are off: %v", updatesOff)
	}
	wantRows(t, "an administrator's editor", titles(asAdmin), adminTitles...)
}

// With updates off the profile keeps Home and every library page as they were.
// A library added later has a live page and no Home row. Turning updates on
// brings everything in and keeps locks and the profile's own rows.
func TestSectionUpdatesOffKeepsThePagesDB(t *testing.T) {
	eachSectionStore(t, func(t *testing.T, f *sectionUpdatesFixture) {
		one, two, three := f.admin(t, "one", 1, 0), f.admin(t, "two", 2, 0), f.admin(t, "three", 3, 0)
		// Library a has a row of its own; b shows the default rows.
		inA := f.admin(t, "in a", 0, f.a)
		ctx, viewer := f.context(t)
		defaults, err := f.handler.LibraryLayout(ctx, f.b, viewer)
		if err != nil || len(defaults.Sections) == 0 {
			t.Fatalf("default page = %+v, %v", defaults, err)
		}
		f.save(t, 0, []string{three.ID},
			SectionOverrideWrite{SectionID: three.ID, Title: "Mine"},
			SectionOverrideWrite{ID: f.profile + "-own", UserSectionType: "recently_added", UserTitle: "Own", UserConfig: json.RawMessage(`{}`), Position: new(90)})
		f.rows[f.profile+"-own"] = "own"

		if got := f.updates(t); !got.Enabled {
			t.Fatalf("updates start as %+v, want on", got)
		}
		f.toggle(t, false)
		if got := f.updates(t); got.Enabled || got.FrozenAt.IsZero() || len(got.Pending) != 0 {
			t.Fatalf("right after turning off: %+v", got)
		}

		f.edit(t, two, func(r *sections.PageSection) { r.Title, r.Position = "two edited", 0 })
		if err := f.repo.Delete(t.Context(), one.ID); err != nil {
			t.Fatal(err)
		}
		f.edit(t, three, func(r *sections.PageSection) { r.ItemLimit = 5 })
		added := f.admin(t, "added", 4, 0)
		f.edit(t, inA, func(r *sections.PageSection) { r.Title = "in a edited" })
		f.admin(t, "in a too", 1, f.a)
		f.admin(t, "in b", 0, f.b)
		later := f.otherLibrary(t)
		f.admin(t, "in later", 0, later)

		wantRows(t, "frozen Home", f.shown(t, 0), "one", "two", "three", "own")
		wantRows(t, "frozen a", f.shown(t, f.a), "in a")
		wantRows(t, "frozen b", f.shown(t, f.b))
		wantRows(t, "a later library", f.shown(t, later), "in later")
		if got := f.settings(t, 0)[two.ID].Title + "/" + f.settings(t, f.a)[inA.ID].Title; got != "two/in a" {
			t.Errorf("frozen titles = %s", got)
		}
		if frozen, err := f.handler.LibraryLayout(ctx, f.b, viewer); err != nil || len(frozen.Sections) != len(defaults.Sections) || frozen.Sections[0].ID != defaults.Sections[0].ID {
			t.Errorf("a frozen default page = %+v, %v; want %+v", frozen, err, defaults)
		}
		if _, err := f.handler.HomeSectionItems(ctx, added.ID, viewer); err == nil {
			t.Error("a row added after the freeze opens")
		}

		f.checkOtherReaders(t, map[string]bool{one.ID: true, added.ID: false}, []string{"one", "two", "three"}, []string{"one", "two", "Mine", "Own"})

		// A row customized meanwhile is compared with the frozen page.
		f.save(t, 0, []string{two.ID}, SectionOverrideWrite{SectionID: two.ID, Title: "two", Position: new(2)})
		if f.settings(t, 0)[two.ID].Locked {
			t.Error("saving a frozen row's own title locked it")
		}

		// Turning off again keeps the first freeze.
		first := f.updates(t)
		f.toggle(t, false)
		if again := f.updates(t); !again.FrozenAt.Equal(first.FrozenAt) {
			t.Errorf("a second switch off moved the freeze from %v to %v", first.FrozenAt, again.FrozenAt)
		}
		pending := map[string]string{}
		for _, page := range first.Pending {
			note := func(id, what string) {
				if name := f.rows[id]; name != "" {
					pending[name] = page.Scope + " " + what
				}
			}
			for kind, rows := range map[string][]sections.ResolvedSection{"new": page.New, "removed": page.Removed} {
				for _, row := range rows {
					note(row.ID, kind)
				}
			}
			for _, row := range page.Changed {
				note(row.ID, fmt.Sprint(row.Changes))
			}
		}
		if want := "map[added:home new in a:library [title] in a too:library new in b:library new one:home removed two:home [title]]"; fmt.Sprint(pending) != want {
			t.Errorf("pending = %v\nwant      %v", pending, want)
		}

		// Unlocking gives the frozen version now, and the live one afterwards.
		f.checkServerLimit(t, three.ID, 20)
		f.toggle(t, true)
		f.checkServerLimit(t, three.ID, 5)
		if got := f.updates(t); !got.Enabled || len(got.Pending) != 0 {
			t.Errorf("back on: %+v", got)
		}
		wantRows(t, "Home with updates", f.shown(t, 0), "two", "three", "added", "own")
		wantRows(t, "a with updates", f.shown(t, f.a), "in a", "in a too")
		wantRows(t, "b with updates", f.shown(t, f.b), "in b")
		home := f.settings(t, 0)
		if home[two.ID].Title != "two edited" || home[three.ID].Title != "Mine" || home[three.ID].ItemLimit != 20 || !home[three.ID].Locked {
			t.Errorf("rows with updates: two %+v, three %+v", home[two.ID], home[three.ID])
		}
	})
}

// A frozen page stays subject to the profile's access of the moment, and the
// editor, the pending changes and errors name nothing it may not see.
func TestFrozenRowsFollowRevokedAccessDB(t *testing.T) {
	f := newSectionUpdatesFixture(t)
	// Rows limited to b, one of them customized by the profile.
	secret, locked := f.admin(t, "Secret", 1, 0), f.admin(t, "Secret locked", 2, 0)
	limited := func(title string) func(*sections.PageSection) {
		return func(r *sections.PageSection) {
			r.Title, r.Config = title, json.RawMessage(fmt.Sprintf(`{"filter_library_ids":[%d]}`, f.b))
		}
	}
	f.edit(t, secret, limited("Secret"))
	f.edit(t, locked, limited("Secret locked"))
	inB := f.admin(t, "Secret in b", 0, f.b)
	f.save(t, 0, []string{locked.ID}, SectionOverrideWrite{SectionID: locked.ID, ItemLimit: new(7)})
	f.toggle(t, false)
	f.edit(t, secret, func(r *sections.PageSection) { r.Title = "Secret edited" })
	f.edit(t, inB, func(r *sections.PageSection) { r.Title = "Secret b edited" })
	if got := f.updates(t); len(got.Pending) != 2 {
		t.Fatalf("with access, pending = %+v, want Home and b", got.Pending)
	}

	f.allowed = []int{f.a}
	wantRows(t, "Home after losing b", f.shown(t, 0))
	ctx, viewer := f.context(t)
	_, itemsErr := f.handler.HomeSectionItems(ctx, secret.ID, viewer)
	if itemsErr == nil {
		t.Fatal("a frozen row opens after losing its library")
	}
	seen, err := json.Marshal([]any{f.settings(t, 0), f.updates(t).Pending, itemsErr.Error()})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(seen), "Secret") {
		t.Errorf("a revoked library's names are still served: %s", seen)
	}
}

// Turning updates back on says what it changes on each row for this profile: an
// edit a lock masks is left out, though a move still reaches the locked row, and
// a row the profile may no longer see is not named by either of its titles.
func TestPendingChangesAreTheProfilesOwnDB(t *testing.T) {
	f := newSectionUpdatesFixture(t)
	limit, options, masked := f.admin(t, "limit", 1, 0), f.admin(t, "options", 2, 0), f.admin(t, "masked", 3, 0)
	lost, hero, moved := f.admin(t, "Secret", 4, 0), f.admin(t, "hero", 5, 0), f.admin(t, "locked and moved", 6, 0)
	f.save(t, 0, []string{masked.ID, moved.ID},
		SectionOverrideWrite{SectionID: masked.ID, Title: "Mine"}, SectionOverrideWrite{SectionID: moved.ID, Title: "Mine too"})
	f.toggle(t, false)

	f.edit(t, limit, func(r *sections.PageSection) { r.ItemLimit = 40 })
	f.edit(t, options, func(r *sections.PageSection) { r.Config = json.RawMessage(`{"filter_type":"series"}`) })
	f.edit(t, masked, func(r *sections.PageSection) {
		r.Title, r.ItemLimit, r.Config = "Masked edit", 40, json.RawMessage(`{"filter_type":"series"}`)
	})
	f.edit(t, lost, func(r *sections.PageSection) {
		r.Title, r.Config = "Secret edited", json.RawMessage(fmt.Sprintf(`{"filter_library_ids":[%d]}`, f.b))
	})
	f.edit(t, hero, func(r *sections.PageSection) { r.Title, r.ItemLimit, r.Featured = "hero renamed", 12, true })
	f.edit(t, moved, func(r *sections.PageSection) { r.Title, r.Position = "Masked move", 0 })

	changed := func() map[string]sections.ChangedRow {
		out := map[string]sections.ChangedRow{}
		for _, page := range f.updates(t).Pending {
			for _, row := range page.Changed {
				if name := f.rows[row.ID]; name != "" {
					out[name] = row
				}
			}
		}
		return out
	}
	want := map[string]string{"limit": "[item_limit]", "options": "[options]", "Secret": "[title options]",
		"hero": "[title item_limit hero]", "locked and moved": "[position]"}
	check := func() {
		t.Helper()
		rows, got := changed(), map[string]string{}
		for name, row := range rows {
			got[name] = fmt.Sprint(row.Changes)
		}
		if !maps.Equal(got, want) {
			t.Errorf("changes = %v\nwant      %v", got, want)
		}
		if row := rows["hero"]; row.Title != "hero renamed" || row.Before.Title != "hero" || row.ItemLimit != 12 || !row.Featured {
			t.Errorf("the renamed hero = %+v", row)
		}
		if row := rows["locked and moved"]; row.Title != "Mine too" {
			t.Errorf("the moved locked row = %+v, want the profile's name for it", row)
		}
	}
	check()

	// Limited to b on the live side only: the row goes, under the name shown now.
	f.allowed = []int{f.a}
	delete(want, "Secret")
	check()
	seen, err := json.Marshal(f.updates(t).Pending)
	if err != nil {
		t.Fatal(err)
	}
	for _, hidden := range []string{"Secret edited", "Masked"} {
		if strings.Contains(string(seen), hidden) {
			t.Errorf("pending changes name %q: %s", hidden, seen)
		}
	}
}

// A locked row stays on the page when the administrator moves it to libraries
// the profile cannot open, but what unlocking gives is then not described.
func TestServerVersionFollowsAccessDB(t *testing.T) {
	f := newSectionUpdatesFixture(t)
	row := f.admin(t, "Open", 1, 0)
	f.save(t, 0, []string{row.ID}, SectionOverrideWrite{SectionID: row.ID, ItemLimit: new(7)})
	f.edit(t, row, func(r *sections.PageSection) {
		r.Title, r.Config = "Secret", json.RawMessage(fmt.Sprintf(`{"filter_library_ids":[%d]}`, f.b))
	})
	if got := f.settings(t, 0)[row.ID]; got.ServerVersion == nil || got.ServerVersion.Title != "Secret" {
		t.Fatalf("with access, server version = %+v", got.ServerVersion)
	}
	f.allowed = []int{f.a}
	if got := f.settings(t, 0)[row.ID]; got.Title != "Open" || got.ServerVersion != nil {
		t.Errorf("without access: row %+v, server version %+v; want the locked row and no server version", got, got.ServerVersion)
	}
}

// sentConfigs collects the configs a save asks a list refresher to fetch.
type sentConfigs chan string

func (c sentConfigs) RefreshConfig(_ context.Context, config json.RawMessage) { c <- string(config) }

// Unlocking a row fetches the list it then shows, which with updates off may be
// one that nothing else asks for.
func TestUnlockRefreshesTheServersListDB(t *testing.T) {
	f := newSectionUpdatesFixture(t)
	save := func(write SectionOverrideWrite) func(*testing.T, string) {
		return func(t *testing.T, id string) {
			write.SectionID = id
			f.save(t, 0, []string{id}, write)
		}
	}
	for name, unlock := range map[string]func(t *testing.T, id string){
		"with its position": save(SectionOverrideWrite{Position: new(1)}),
		"left out":          func(t *testing.T, id string) { f.save(t, 0, []string{id}) },
		// The config equals the lock's copy, so the save drops it.
		"sends the old config back": save(SectionOverrideWrite{Position: new(1), Config: json.RawMessage(`{"source":"tmdb","window":"day"}`)}),
		"page reset": func(t *testing.T, _ string) {
			ctx, _ := f.context(t)
			if err := f.handler.ResetProfileOverrides(ctx, f.query(0)); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			row := f.admin(t, "Trending", 1, 0)
			f.edit(t, row, func(r *sections.PageSection) {
				r.SectionType, r.Config = sections.SectionTrendingDiscover, json.RawMessage(`{"source":"tmdb","window":"day"}`)
			})
			f.save(t, 0, []string{row.ID}, SectionOverrideWrite{SectionID: row.ID, Title: "Mine"})
			f.edit(t, row, func(r *sections.PageSection) { r.Config = json.RawMessage(`{"source":"tmdb","window":"week"}`) })
			f.toggle(t, false)
			defer f.toggle(t, true)

			sent := make(sentConfigs, 8)
			f.handler.TrendingRefresher = sent
			unlock(t, row.ID)
			select {
			case config := <-sent:
				if !strings.Contains(config, "week") {
					t.Errorf("fetched %s, want the list of the kept page", config)
				}
			case <-time.After(5 * time.Second):
				t.Error("the list the row now shows was not fetched")
			}
		})
	}
}

// beforeWriteStores calls a hook with the context of each section write, before
// the write takes the account's lock.
type beforeWriteStores struct {
	userstore.UserStoreProvider
	hook func(context.Context)
}

type beforeWriteStore struct {
	userstore.UserStore
	hook func(context.Context)
}

func (p beforeWriteStores) ForUser(ctx context.Context, userID int) (userstore.UserStore, error) {
	store, err := p.UserStoreProvider.ForUser(ctx, userID)
	return beforeWriteStore{store, p.hook}, err
}

func (s beforeWriteStore) UpdateSectionOverrides(ctx context.Context, profileID, scope, libraryID string, update func(userstore.SectionPage) ([]userstore.SectionOverride, error)) error {
	s.hook(ctx)
	return s.UserStore.UpdateSectionOverrides(ctx, profileID, scope, libraryID, update)
}

func (s beforeWriteStore) ResetSectionOverrides(ctx context.Context, profileID, scope, libraryID string) (userstore.SectionPage, error) {
	s.hook(ctx)
	return s.UserStore.ResetSectionOverrides(ctx, profileID, scope, libraryID)
}

func (s beforeWriteStore) UpdateSectionFreeze(ctx context.Context, profileID string, update func(string) (string, error)) error {
	s.hook(ctx)
	return s.UserStore.UpdateSectionFreeze(ctx, profileID, update)
}

// Another device turns updates back on just before a reset is stored. The page
// is live by then, so the reset fetches the live row's list.
func TestResetFetchesTheListOfThePageItResetsDB(t *testing.T) {
	f := newSectionUpdatesFixture(t)
	row := f.admin(t, "Trending", 1, 0)
	window := func(value string) {
		f.edit(t, row, func(r *sections.PageSection) {
			r.SectionType, r.Config = sections.SectionTrendingDiscover, json.RawMessage(`{"source":"tmdb","window":"`+value+`"}`)
		})
	}
	window("day")
	f.save(t, 0, []string{row.ID}, SectionOverrideWrite{SectionID: row.ID, Title: "Mine"})
	f.toggle(t, false)
	window("week")

	sent := make(sentConfigs, 8)
	f.handler.TrendingRefresher = sent
	stores := f.handler.StoreProvider
	f.handler.StoreProvider = beforeWriteStores{stores, func(context.Context) {
		f.handler.StoreProvider = stores
		f.toggle(t, true)
	}}
	ctx, _ := f.context(t)
	if err := f.handler.ResetProfileOverrides(ctx, f.query(0)); err != nil {
		t.Fatal(err)
	}
	select {
	case config := <-sent:
		if !strings.Contains(config, "week") {
			t.Errorf("fetched %s, want the live row's list", config)
		}
	case <-time.After(5 * time.Second):
		t.Error("the list the row now shows was not fetched")
	}
}

// A reset that fails is reported and not tried again: the profile may have
// saved something since.
func TestFailedResetKeepsTheChangesDB(t *testing.T) {
	eachSectionStore(t, func(t *testing.T, f *sectionUpdatesFixture) {
		row := f.admin(t, "Row", 1, 0)
		f.save(t, 0, []string{row.ID}, SectionOverrideWrite{SectionID: row.ID, Title: "Mine"})
		ctx, _ := f.context(t)
		ctx, cancel := context.WithCancel(ctx)
		stores := f.handler.StoreProvider
		f.handler.StoreProvider = beforeWriteStores{stores, func(context.Context) { cancel() }}
		err := f.handler.ResetProfileOverrides(ctx, f.query(0))
		f.handler.StoreProvider = stores
		if err == nil {
			t.Error("the failed reset was reported as done")
		}
		if got := f.settings(t, 0)[row.ID].Title; got != "Mine" {
			t.Errorf("title = %q after a failed reset, want the profile's", got)
		}
	})
}

// A write that read a row before it was deleted ends before the row's
// collection is cleaned up, however long it waits for the account's lock.
func TestSectionWritesEndBeforeTheCollectionCleanupDB(t *testing.T) {
	f := newSectionUpdatesFixture(t)
	row := f.admin(t, "Row", 1, 0)
	writes := 0
	f.handler.StoreProvider = beforeWriteStores{f.handler.StoreProvider, func(ctx context.Context) {
		writes++
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) >= sections.CollectionCleanupDelay {
			t.Errorf("write %d may end after the cleanup", writes)
		}
	}}
	f.save(t, 0, []string{row.ID}, SectionOverrideWrite{SectionID: row.ID, Title: "Mine"})
	f.toggle(t, false)
	if writes != 2 {
		t.Errorf("%d writes, want a save and a switch", writes)
	}
}

// Turning updates off again changes nothing, also once the server's pages have
// outgrown what can be kept.
func TestTurningUpdatesOffAgainChangesNothingDB(t *testing.T) {
	f := newSectionUpdatesFixture(t)
	f.admin(t, "Kept", 1, 0)
	f.toggle(t, false)
	before := f.updates(t).FrozenAt
	large := f.admin(t, "Large", 2, 0)
	f.edit(t, large, func(r *sections.PageSection) {
		r.Config = json.RawMessage(fmt.Sprintf(`{"note":%q}`, strings.Repeat("x", userstore.MaxSectionFreezeBytes)))
	})
	if err := f.handler.SetSectionUpdates(t.Context(), f.account, f.profile, false); err != nil {
		t.Errorf("turning off again: %v", err)
	}
	if got := f.updates(t).FrozenAt; !got.Equal(before) {
		t.Errorf("kept since %v, want %v", got, before)
	}
	// The limit still applies to a profile that has nothing kept.
	f.toggle(t, true)
	if err := f.handler.SetSectionUpdates(t.Context(), f.account, f.profile, false); err == nil {
		t.Error("pages past the limit were kept")
	}
}

// Deleting a row also deletes the collection the server made for it, unless a
// profile froze the row and still shows it, or built a row of it. That holds for
// a profile that read the row before it went and stores its pages afterwards,
// too. A lock keeps nothing: its row is gone from the page. What was kept goes
// with the scheduled cleanup once no profile shows it.
func TestManagedCollectionOutlivesItsFrozenRowDB(t *testing.T) {
	f := newSectionUpdatesFixture(t)
	f.handler.UserRepo = auth.NewUserRepository(f.pool)
	f.handler.CollectionRepo = catalog.NewLibraryCollectionRepository(f.pool)
	var cleanUp func(context.Context)
	f.handler.later = func(work func(context.Context)) { cleanUp = work }
	afterwards := func() {}
	for name, tc := range map[string]struct {
		hold func(*sections.PageSection)
		kept bool
	}{
		"unused": {func(*sections.PageSection) {}, false},
		"frozen": {func(*sections.PageSection) { f.toggle(t, false) }, true},
		"locked": {func(row *sections.PageSection) {
			f.save(t, 0, []string{row.ID}, SectionOverrideWrite{SectionID: row.ID, Title: "Mine"})
		}, false},
		"locked and frozen": {func(row *sections.PageSection) {
			f.save(t, 0, []string{row.ID}, SectionOverrideWrite{SectionID: row.ID, Title: "Mine"})
			f.toggle(t, false)
		}, true},
		"in a profile's own row": {func(row *sections.PageSection) {
			f.saveRows(t, "home", "", userstore.SectionOverride{ID: "own", IsUserAdded: true, UserSectionType: "collection", UserTitle: "Own", UserConfig: string(row.Config)})
		}, true},
		"being frozen": {func(*sections.PageSection) {
			pages, err := f.repo.ReadServerPages(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			record, err := pages.Freeze(time.Now())
			if err != nil {
				t.Fatal(err)
			}
			afterwards = func() {
				if err := f.store.UpdateSectionFreeze(t.Context(), f.profile, func(string) (string, error) { return record, nil }); err != nil {
					t.Fatal(err)
				}
			}
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			collection, err := f.handler.CollectionRepo.Create(t.Context(), catalog.CreateLibraryCollectionInput{
				LibraryID: f.a, Title: "Managed", CollectionType: "manual", ManagementMode: "section", Visibility: "visible"})
			if err != nil {
				t.Fatal(err)
			}
			row := f.admin(t, "Collection", 1, 0)
			f.edit(t, row, func(r *sections.PageSection) {
				r.SectionType, r.Config = sections.SectionCollection, json.RawMessage(fmt.Sprintf(`{"library_collection_id":%q}`, collection.ID))
			})
			afterwards = func() {}
			tc.hold(f.serverRow(t, row.ID))
			if err := f.handler.DeleteAdminSection(t.Context(), row.ID); err != nil {
				t.Fatal(err)
			}
			afterwards()
			f.ageLeftover(t, collection.ID)
			cleanUp(t.Context())
			_, err = f.handler.CollectionRepo.GetByID(t.Context(), collection.ID)
			if kept := err == nil; kept != tc.kept || (err != nil && !errors.Is(err, catalog.ErrLibraryCollectionNotFound)) {
				t.Errorf("collection kept = %v (%v), want %v", kept, err, tc.kept)
			}
			if got := f.leftoverKept(t, collection.ID); got != tc.kept {
				t.Errorf("the scheduled cleanup kept it = %v, want %v", got, tc.kept)
			}
			f.toggle(t, true)
			f.saveRows(t, "home", "")
			if f.leftoverKept(t, collection.ID) {
				t.Error("the scheduled cleanup left a collection no page shows")
			}
		})
	}
}

// managedCollection creates a collection the way the server does for a row.
func (f *sectionUpdatesFixture) managedCollection(t *testing.T, title string) string {
	t.Helper()
	collection, err := catalog.NewLibraryCollectionRepository(f.pool).Create(t.Context(), catalog.CreateLibraryCollectionInput{
		LibraryID: f.a, Title: title, CollectionType: "manual", ManagementMode: "section", Visibility: "visible"})
	if err != nil {
		t.Fatal(err)
	}
	return collection.ID
}

func collectionConfig(id string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"library_collection_id":%q}`, id))
}

// collectionRow creates a Home row of the collection.
func (f *sectionUpdatesFixture) collectionRow(t *testing.T, name string, position int, id string) *sections.PageSection {
	t.Helper()
	row := f.admin(t, name, position, 0)
	f.edit(t, row, func(r *sections.PageSection) {
		r.SectionType, r.Config = sections.SectionCollection, collectionConfig(id)
	})
	return row
}

func (f *sectionUpdatesFixture) deleteRow(t *testing.T, row *sections.PageSection) {
	t.Helper()
	if err := f.repo.Delete(t.Context(), row.ID); err != nil {
		t.Fatal(err)
	}
}

// The cleanup takes only the collection of a row that was deleted. One a locked
// row still shows stays until that row goes, also while the row is turned off.
// One without a row that no deletion left behind may be the administrator's own
// use of it, and always stays.
func TestCleanupTakesOnlyDeletedRowsCollectionsDB(t *testing.T) {
	f := newSectionUpdatesFixture(t)
	f.handler.CollectionRepo = catalog.NewLibraryCollectionRepository(f.pool)
	shared, other, rowless := f.managedCollection(t, "Shared"), f.managedCollection(t, "Other"), f.managedCollection(t, "Rowless")
	deleted, locked := f.collectionRow(t, "Deleted", 1, shared), f.collectionRow(t, "Locked", 2, shared)
	f.save(t, 0, nil, SectionOverrideWrite{SectionID: locked.ID, Title: "Mine"})
	f.edit(t, locked, func(r *sections.PageSection) { r.Config = collectionConfig(other) })
	f.deleteRow(t, deleted)
	if !f.leftoverKept(t, shared) {
		t.Fatal("the collection a locked row shows was deleted")
	}
	f.edit(t, locked, func(r *sections.PageSection) { r.Enabled = false })
	if !f.leftoverKept(t, shared) {
		t.Fatal("the collection of a locked row that is turned off was deleted")
	}
	f.deleteRow(t, locked)
	if f.leftoverKept(t, shared) || f.leftoverKept(t, other) {
		t.Error("the collections of the deleted rows stayed")
	}
	restored := f.managedCollection(t, "Restored")
	row := f.admin(t, "On a page set back to its defaults", 1, f.a)
	f.edit(t, row, func(r *sections.PageSection) {
		r.SectionType, r.Config = sections.SectionCollection, collectionConfig(restored)
	})
	if _, err := f.repo.RestoreDefaults(t.Context(), "library", &f.a, nil); err != nil {
		t.Fatal(err)
	}
	if f.leftoverKept(t, restored) {
		t.Error("the collection of a row that restoring the defaults deleted stayed")
	}
	if !f.leftoverKept(t, rowless) {
		t.Error("a collection no deleted row left behind was deleted")
	}
}

// A collection that a limited profile may open, or a card overlay reads, is not
// left over when its row goes.
func TestCleanupKeepsCollectionsUsedElsewhereDB(t *testing.T) {
	f := newSectionUpdatesFixture(t)
	for name, use := range map[string]struct{ start, end string }{
		"limited profile": {
			`INSERT INTO profile_server_collection_allowances (user_id, profile_id, collection_id) VALUES ($2, $3, $1)`,
			`DELETE FROM profile_server_collection_allowances WHERE collection_id = $1 AND user_id = $2 AND profile_id = $3`,
		},
		"card overlay": {
			`INSERT INTO custom_overlays (slug, name, source, collection_id) SELECT 'cleanup-' || $2::int, $3::text, 'collection', $1`,
			`UPDATE custom_overlays SET collection_id = NULL WHERE collection_id = $1 AND $2::int > 0 AND $3::text <> ''`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			id := f.managedCollection(t, "Used")
			row := f.collectionRow(t, "Row", 1, id)
			f.deleteRow(t, row)
			f.ageLeftover(t, id)
			repo := catalog.NewLibraryCollectionRepository(f.pool)
			listed, err := repo.ListSectionLeftovers(t.Context(), []string{id}, sections.CollectionCleanupDelay)
			if err != nil || len(listed) != 1 {
				t.Fatalf("leftovers = %v, %v", listed, err)
			}
			if _, err := f.pool.Exec(t.Context(), use.start, id, f.account, f.profile); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_, _ = f.pool.Exec(context.Background(), `DELETE FROM custom_overlays WHERE slug = 'cleanup-' || $1::int`, f.account)
			})
			// The use began after the cleanup listed the collection.
			if deleted, err := repo.DeleteSectionLeftover(t.Context(), listed[0]); deleted || err != nil {
				t.Fatalf("deleted a listed collection now in use: %v, %v", deleted, err)
			}
			if !f.leftoverKept(t, id) {
				t.Fatal("a collection in use was deleted")
			}
			if _, err := f.pool.Exec(t.Context(), use.end, id, f.account, f.profile); err != nil {
				t.Fatal(err)
			}
			if f.leftoverKept(t, id) {
				t.Error("the collection stayed once nothing used it")
			}
		})
	}
}

// A profile that builds a row of a leftover collection while the cleanup runs
// keeps the collection, wherever the cleanup is: before it reads the profile's
// rows, or between that and the deletion.
func TestCleanupLeavesACollectionBeingSavedDB(t *testing.T) {
	eachSectionStore(t, func(t *testing.T, f *sectionUpdatesFixture) {
		repo := catalog.NewLibraryCollectionRepository(f.pool)
		f.handler.CollectionRepo = repo
		stores := f.handler.StoreProvider
		id := f.managedCollection(t, "Picked")
		f.deleteRow(t, f.collectionRow(t, "Row", 1, id))
		f.ageLeftover(t, id)
		listed, err := repo.ListSectionLeftovers(t.Context(), []string{id}, sections.CollectionCleanupDelay)
		if err != nil || len(listed) != 1 {
			t.Fatalf("leftovers = %v, %v", listed, err)
		}
		cleaned := false
		f.handler.StoreProvider = beforeWriteStores{stores, func(ctx context.Context) {
			cleaned = true
			if deleted, err := repo.DeleteSectionLeftover(ctx, listed[0]); deleted || err != nil {
				t.Errorf("a cleanup that read the rows before the save: deleted %v, %v", deleted, err)
			}
			cleaner := &sections.CollectionCleaner{Pages: f.repo, Collections: repo, Users: auth.NewUserRepository(f.pool), Stores: stores}
			if deleted, err := cleaner.CleanUp(ctx, id); deleted != 0 || err != nil {
				t.Errorf("a cleanup during the save: deleted %d, %v", deleted, err)
			}
		}}
		f.save(t, 0, []string{}, SectionOverrideWrite{ID: "own-" + f.profile, IsUserAdded: true, UserSectionType: "collection", UserTitle: "Own", UserConfig: collectionConfig(id)})
		f.handler.StoreProvider = stores
		if !cleaned {
			t.Fatal("no cleanup ran during the save")
		}
		if !f.leftoverKept(t, id) {
			t.Error("the collection of a saved row was deleted")
		}
	})
}

func (f *sectionUpdatesFixture) serverRow(t *testing.T, id string) *sections.PageSection {
	t.Helper()
	row, err := f.repo.GetByID(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return row
}

// ageLeftover makes a leftover collection old enough for the cleanup.
func (f *sectionUpdatesFixture) ageLeftover(t *testing.T, id string) {
	t.Helper()
	if _, err := f.pool.Exec(t.Context(), `UPDATE section_collection_leftovers SET noted_at = now() - $2::interval WHERE collection_id = $1`, id, sections.CollectionCleanupDelay); err != nil {
		t.Fatal(err)
	}
}

// leftoverKept runs the scheduled cleanup and reports whether the collection is
// still there.
func (f *sectionUpdatesFixture) leftoverKept(t *testing.T, id string) bool {
	t.Helper()
	f.ageLeftover(t, id)
	cleaner := &sections.CollectionCleaner{Pages: f.repo, Collections: catalog.NewLibraryCollectionRepository(f.pool),
		Users: auth.NewUserRepository(f.pool), Stores: f.handler.StoreProvider}
	if _, err := cleaner.CleanUp(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	_, err := cleaner.Collections.GetByID(t.Context(), id)
	if err != nil && !errors.Is(err, catalog.ErrLibraryCollectionNotFound) {
		t.Fatal(err)
	}
	return err == nil
}

// A row the administrator limited to a library leaves the profile with that
// library, also when the profile pointed the row at one it still has: the row
// carries the administrator's title. It returns, as customized, with access.
func TestWidenedRowFollowsItsServerLibraryDB(t *testing.T) {
	f := newSectionUpdatesFixture(t)
	row := f.admin(t, "Secret", 1, 0)
	f.edit(t, row, func(r *sections.PageSection) {
		r.Config = json.RawMessage(fmt.Sprintf(`{"filter_library_ids":[%d]}`, f.b))
	})
	f.save(t, 0, []string{row.ID}, SectionOverrideWrite{SectionID: row.ID, Config: json.RawMessage(fmt.Sprintf(`{"filter_library_ids":[%d]}`, f.a))})
	for _, frozen := range []bool{false, true} {
		f.toggle(t, !frozen)
		f.allowed = nil
		if got := f.settings(t, 0)[row.ID]; got.Title != "Secret" || !got.Locked {
			t.Fatalf("frozen %v, with access: %+v", frozen, got)
		}
		f.allowed = []int{f.a}
		if got, ok := f.settings(t, 0)[row.ID]; ok {
			t.Errorf("frozen %v, without access the editor lists %+v", frozen, got)
		}
		// An administrator's list has every row, and says the profile sees it
		// only while it does.
		all, _, err := f.handler.ResolveAccountProfileSectionSettings(t.Context(), f.query(0), nil)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(all, func(s sections.ResolvedSection) bool { return s.ID == row.ID })
		for want, allowed := range map[bool][]int{false: {f.a}, true: {f.a, f.b}} {
			if got := SectionVisibleUnder(all[i], catalog.AccessFilter{AllowedLibraryIDs: allowed}); got != want {
				t.Errorf("frozen %v, visible with libraries %v = %v, want %v", frozen, allowed, got, want)
			}
		}
		wantRows(t, fmt.Sprintf("Home without access, frozen %v", frozen), f.shown(t, 0))
	}
}

// A profile that lost the library a locked row was limited to can still unlock
// the row once the administrator points it at one it has. The editor then shows
// the server's current version, never the copy, and Home shows neither.
func TestLockOutOfReachCanBeUndoneDB(t *testing.T) {
	f := newSectionUpdatesFixture(t)
	row, other := f.admin(t, "Secret", 1, 0), f.admin(t, "Other", 2, 0)
	limit := func(title string, library int) func(*sections.PageSection) {
		return func(r *sections.PageSection) {
			r.Title, r.Featured, r.Config = title, true, json.RawMessage(fmt.Sprintf(`{"filter_library_ids":[%d]}`, library))
		}
	}
	f.edit(t, row, limit("Secret", f.b))
	f.save(t, 0, []string{row.ID}, SectionOverrideWrite{SectionID: row.ID, ItemLimit: new(7)})
	f.edit(t, row, limit("Open", f.a))
	f.edit(t, other, func(r *sections.PageSection) { r.Featured = true })
	f.allowed = []int{f.a}

	wantRows(t, "Home with the lock out of reach", f.shown(t, 0), "Other")
	listed := f.settings(t, 0)
	got := listed[row.ID]
	if got.Title != "Open" || got.DefaultTitle != "Open" || !got.Locked || got.ItemLimit != 7 || got.ServerVersion == nil || got.ServerVersion.Title != "Open" {
		t.Errorf("the editor lists %+v, server version %+v; want the current row under the profile's change", got, got.ServerVersion)
	}
	if strings.Contains(string(got.Config), strconv.Itoa(f.b)) || got.Featured || !listed[other.ID].Featured {
		t.Errorf("row %+v, other row the hero %v; want no lost library, and the hero on the row Home shows", got, listed[other.ID].Featured)
	}
	f.save(t, 0, []string{row.ID}, SectionOverrideWrite{SectionID: row.ID, Position: new(1)})
	wantRows(t, "Home after unlocking", f.shown(t, 0), "Secret", "Other")
}

// Restoring a page's defaults with every profile's changes reset clears locks
// too, and leaves a profile that turned off updates on the page it kept, now
// without its changes.
func TestProfileResetKeepsFrozenPagesDB(t *testing.T) {
	f := newSectionUpdatesFixture(t)
	row := f.admin(t, "Kept", 1, f.a)
	f.save(t, f.a, []string{row.ID}, SectionOverrideWrite{SectionID: row.ID, Title: "Mine"})
	f.toggle(t, false)
	if _, err := f.handler.RestoreAdminSections(t.Context(), AdminSectionRestore{Scope: "library", LibraryID: &f.a, ResetProfiles: true}); err != nil {
		t.Fatal(err)
	}
	if got := f.settings(t, f.a); len(got) != 1 || got[row.ID].Title != "Kept" || got[row.ID].Customized || f.updates(t).Enabled {
		t.Errorf("after the reset: %+v, want the frozen row as the server had it", got)
	}
	f.toggle(t, true)
	if _, ok := f.settings(t, f.a)[row.ID]; ok {
		t.Error("with updates back on, the replaced row is still listed")
	}
}

// An unreadable freeze stops the page instead of showing the live one, and
// turning updates on gets out of it.
func TestUnreadableFreezeFailsClosedDB(t *testing.T) {
	f := newSectionUpdatesFixture(t)
	ctx, viewer := f.context(t)
	for name, record := range map[string]string{
		"damaged":       "{",
		"newer version": `{"version":99,"pages":{"home":[]}}`,
		"damaged page":  `{"version":1,"frozen_at":"2026-01-02T03:04:05Z","pages":{"home":{}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			if err := f.store.UpdateSectionFreeze(t.Context(), f.profile, func(string) (string, error) { return record, nil }); err != nil {
				t.Fatal(err)
			}
			if _, err := f.handler.HomeSections(ctx, viewer); err == nil {
				t.Error("Home shows the live page")
			}
			if err := f.handler.SaveProfileOverrides(ctx, f.query(0), nil, nil); err == nil {
				t.Error("a save went through")
			}
			// The switch still reads, so a client can offer to turn it on.
			if got := f.updates(t); got.Enabled || !got.Unreadable {
				t.Errorf("updates = %+v, want off and unreadable", got)
			}
			f.toggle(t, true)
			if _, err := f.handler.HomeSections(ctx, viewer); err != nil {
				t.Errorf("Home after turning updates on: %v", err)
			}
		})
	}
}

type oneAccount int

func (a oneAccount) List(context.Context) ([]*models.User, error) {
	return []*models.User{{ID: int(a)}}, nil
}

// writeCountingStores counts the section override saves that went through.
type writeCountingStores struct {
	userstore.UserStoreProvider
	writes *int
}

type writeCountingStore struct {
	userstore.UserStore
	writes *int
}

func (p writeCountingStores) ForUser(ctx context.Context, userID int) (userstore.UserStore, error) {
	store, err := p.UserStoreProvider.ForUser(ctx, userID)
	return writeCountingStore{store, p.writes}, err
}

func (s writeCountingStore) UpdateSectionOverrides(ctx context.Context, profileID, scope, libraryID string, update func(userstore.SectionPage) ([]userstore.SectionOverride, error)) error {
	err := s.UserStore.UpdateSectionOverrides(ctx, profileID, scope, libraryID, update)
	if err == nil {
		*s.writes++
	}
	return err
}

// Clients pinned every field of a row they only moved. Those entries let go of
// the server's values once; entries that differ lock. An entry of a row that is
// gone stays as it is, and does not make every start write the page again.
func TestClassifySavedOverridesDB(t *testing.T) {
	eachSectionStore(t, func(t *testing.T, f *sectionUpdatesFixture) {
		same, renamed := f.admin(t, "Same", 1, 0), f.admin(t, "Renamed", 2, 0)
		pin := func(row *sections.PageSection, title string) userstore.SectionOverride {
			return userstore.SectionOverride{SectionID: row.ID, Position: new(row.Position), Title: title, ItemLimit: new(20), Featured: new(false), Config: string(row.Config)}
		}
		if err := storetest.SaveSectionOverrides(t.Context(), f.store, f.profile, "home", "", nil,
			[]userstore.SectionOverride{pin(same, "Same"), pin(renamed, "Mine"), {SectionID: "gone", Title: "Mine"}}); err != nil {
			t.Fatal(err)
		}
		pages, err := f.repo.ReadServerPages(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		writes := 0
		classify := func() {
			t.Helper()
			if err := sections.ClassifySavedOverrides(t.Context(), pages, oneAccount(f.account), writeCountingStores{f.handler.StoreProvider, &writes}); err != nil {
				t.Fatal(err)
			}
		}
		saved := func() []userstore.SectionOverride {
			t.Helper()
			rows, err := f.store.ListSectionOverrides(t.Context(), f.profile, "home", "")
			if err != nil {
				t.Fatal(err)
			}
			return rows
		}
		// Reads agree with the comparison before it is stored.
		if rows := f.settings(t, 0); rows[same.ID].Locked || !rows[renamed.ID].Locked {
			t.Errorf("before: same locked %v, renamed locked %v", rows[same.ID].Locked, rows[renamed.ID].Locked)
		}
		classify()
		first := saved()
		for _, o := range first {
			if (o.Lock == nil) != (o.SectionID == "gone") {
				t.Fatalf("%+v: want every entry but the gone row's compared", o)
			}
		}
		for _, row := range []*sections.PageSection{same, renamed} {
			f.edit(t, row, func(r *sections.PageSection) { r.Title, r.ItemLimit = "Mine", 9 })
		}
		classify()
		if again := saved(); !equalOverrides(first, again) {
			t.Errorf("a second run changed %+v to %+v", first, again)
		}
		if writes != 1 {
			t.Errorf("two runs wrote the page %d times, want once", writes)
		}
		rows := f.settings(t, 0)
		if rows[same.ID].ItemLimit != 9 || rows[same.ID].Locked || rows[renamed.ID].ItemLimit != 20 || !rows[renamed.ID].Locked {
			t.Errorf("after an edit: same %+v, renamed %+v", rows[same.ID], rows[renamed.ID])
		}
	})
}

// Profiles whose kept pages cannot be read do not keep the account's others from
// being compared, and the failure is still reported.
func TestClassifyGoesOnAfterAnUnreadableFreezeDB(t *testing.T) {
	f := newSectionUpdatesFixture(t)
	row := f.admin(t, "Server", 1, 0)
	override := func(profile string) userstore.SectionOverride {
		return userstore.SectionOverride{ProfileID: profile, SectionID: row.ID, Title: "Mine"}
	}
	broken := "broken-" + f.profile
	if err := f.store.CreateProfile(t.Context(), userstore.Profile{ID: broken, Name: broken}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpdateSectionFreeze(t.Context(), broken, func(string) (string, error) { return "{", nil }); err != nil {
		t.Fatal(err)
	}
	// Overrides are listed in the order they were saved: the broken one is first.
	for _, profile := range []string{broken, f.profile} {
		if err := storetest.SaveSectionOverrides(t.Context(), f.store, profile, "home", "", nil, []userstore.SectionOverride{override(profile)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := sections.ClassifyAccountOverrides(t.Context(), f.repo, f.store); err == nil {
		t.Error("the unreadable pages were not reported")
	}
	saved, err := f.store.ListSectionOverrides(t.Context(), f.profile, "home", "")
	if err != nil || len(saved) != 1 || saved[0].Lock == nil {
		t.Errorf("the other profile's change = %+v (%v), want it compared", saved, err)
	}
}

// An administrator's edit made after the server started, but before its pass over
// the accounts reached this one, is not taken for the profile's change.
func TestClassifyUsesThePagesFromBeforeAnEditDB(t *testing.T) {
	f := newSectionUpdatesFixture(t)
	row := f.admin(t, "Server", 1, 0)
	if err := storetest.SaveSectionOverrides(t.Context(), f.store, f.profile, "home", "", nil,
		[]userstore.SectionOverride{{SectionID: row.ID, Position: new(1), Title: "Server", ItemLimit: new(20)}}); err != nil {
		t.Fatal(err)
	}
	pages, err := f.repo.ReadServerPages(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	f.edit(t, row, func(r *sections.PageSection) { r.Title, r.ItemLimit = "Edited", 30 })
	if err := sections.ClassifySavedOverrides(t.Context(), pages, oneAccount(f.account), f.handler.StoreProvider); err != nil {
		t.Fatal(err)
	}
	if got := f.settings(t, 0)[row.ID]; got.Locked || got.Title != "Edited" || got.ItemLimit != 30 {
		t.Errorf("after the pass: %+v, want the administrator's edit on an unlocked row", got)
	}
}

// A client may send back every value it was shown. A row that another row kept
// from the banner was shown as no hero, and sending that back does not lock it,
// also when the other row gives the banner up in the same save. Turning off the
// hero the profile sees does, whatever row out of its reach comes first.
func TestSendingBackALostHeroLocksNothingDB(t *testing.T) {
	f := newSectionUpdatesFixture(t)
	first, second := f.admin(t, "First", 1, 0), f.admin(t, "Second", 2, 0)
	// Making a row the hero takes the banner from the page's other server rows.
	makeHero := func(r *sections.PageSection) { r.Featured = true }
	f.edit(t, first, makeHero)
	whole := func(row *sections.PageSection) SectionOverrideWrite {
		shown := f.settings(t, 0)[row.ID]
		return SectionOverrideWrite{SectionID: row.ID, Position: new(shown.Position), Title: shown.Title, ItemLimit: new(shown.ItemLimit), Featured: new(shown.Featured), Config: shown.Config}
	}
	off := func(row *sections.PageSection) SectionOverrideWrite {
		write := whole(row)
		if !*write.Featured {
			t.Errorf("%s is not shown as the hero", f.rows[row.ID])
		}
		write.Featured = new(false)
		return write
	}
	check := func(what string, wantLocked, wantHero *sections.PageSection) {
		t.Helper()
		rows := f.settings(t, 0)
		for _, row := range []*sections.PageSection{first, second} {
			if got := rows[row.ID]; got.Locked != (row == wantLocked) || got.Featured != (row == wantHero) {
				t.Errorf("%s: %s locked %v, hero %v", what, f.rows[row.ID], got.Locked, got.Featured)
			}
		}
	}
	for what, others := range map[string][]SectionOverrideWrite{"": nil, "first moved, ": {{SectionID: first.ID, Position: new(5)}}} {
		f.save(t, 0, nil, append(others, SectionOverrideWrite{SectionID: second.ID, Featured: new(true)})...)
		check(what+"second picked", second, second)
		f.save(t, 0, nil, whole(first), off(second))
		check(what+"second gives the banner up", nil, first)
	}
	f.save(t, 0, nil, SectionOverrideWrite{SectionID: second.ID, Featured: new(true)})
	renamed := whole(first)
	renamed.Title = "Mine"
	f.save(t, 0, nil, renamed, off(second))
	check("first renamed as second gives the banner up", first, first)
	f.saveRows(t, "home", "")

	// First stays the hero by its own copy once the administrator picks second.
	f.save(t, 0, nil, SectionOverrideWrite{SectionID: first.ID, Title: "Mine"})
	first.Featured = false
	f.edit(t, second, makeHero)
	f.save(t, 0, []string{second.ID}, whole(second))
	check("first is the hero by its copy", first, first)

	// Second is locked as the hero. First, which is now the server's, is out of
	// the profile's reach.
	f.save(t, 0, nil, SectionOverrideWrite{SectionID: second.ID, Title: "Mine"})
	second.Featured = false
	f.edit(t, first, func(r *sections.PageSection) {
		r.Featured, r.Config = true, json.RawMessage(fmt.Sprintf(`{"filter_library_ids":[%d]}`, f.b))
	})
	f.allowed = []int{f.a}
	f.save(t, 0, []string{second.ID}, off(second))
	if got := f.settings(t, 0)[second.ID]; !got.Locked || got.Featured {
		t.Errorf("turned off by a restricted profile: locked %v, hero %v", got.Locked, got.Featured)
	}
}

// The web sends only what the profile changed, and with it a value saved before.
// Turning off the hero that another row held until this save is then a choice,
// also on a row with a saved item limit.
func TestTurningOffTheHeroAfterASwapDB(t *testing.T) {
	f := newSectionUpdatesFixture(t)
	first, second := f.admin(t, "First", 1, 0), f.admin(t, "Second", 2, 0)
	f.edit(t, first, func(r *sections.PageSection) { r.Featured = true })
	for name, saved := range map[string]SectionOverrideWrite{
		"nothing saved":    {SectionID: first.ID, Position: new(0)},
		"saved item limit": {SectionID: first.ID, ItemLimit: new(33)},
		"saved title":      {SectionID: first.ID, ItemLimit: new(33), Title: "Mine"},
	} {
		t.Run(name, func(t *testing.T) {
			f.saveRows(t, "home", "")
			f.save(t, 0, nil, saved)
			f.save(t, 0, nil, saved, SectionOverrideWrite{SectionID: second.ID, Featured: new(true)})
			off := saved
			off.Featured = new(false)
			f.save(t, 0, nil, off, SectionOverrideWrite{SectionID: second.ID, Featured: new(false)})
			for _, row := range []*sections.PageSection{first, second} {
				if f.settings(t, 0)[row.ID].Featured {
					t.Errorf("%s is the hero", f.rows[row.ID])
				}
			}
			if !f.settings(t, 0)[first.ID].Locked {
				t.Error("the row the profile turned off is not locked")
			}
		})
	}
}

func equalOverrides(a, b []userstore.SectionOverride) bool {
	left, _ := json.Marshal(a)
	right, _ := json.Marshal(b)
	return string(left) == string(right)
}

// A save racing the switch and another save ends as if they ran one after the
// other: no write is lost and the lock's base is a page the profile had.
func TestSectionSaveRacesTheUpdatesSwitchDB(t *testing.T) {
	eachSectionStore(t, func(t *testing.T, f *sectionUpdatesFixture) {
		row, other := f.admin(t, "row", 1, 0), f.admin(t, "other", 2, 0)
		ctx, _ := f.context(t)
		for i := range 12 {
			on := i%2 == 1
			f.toggle(t, true)
			f.save(t, 0, nil)
			f.edit(t, row, func(r *sections.PageSection) { r.ItemLimit = 20 })
			if on {
				f.toggle(t, false)
				f.edit(t, row, func(r *sections.PageSection) { r.ItemLimit = 30 })
			}
			errs := make([]error, 3)
			var wg sync.WaitGroup
			wg.Go(func() { errs[0] = f.handler.SetSectionUpdates(ctx, f.account, f.profile, on) })
			for n, id := range []string{row.ID, other.ID} {
				wg.Go(func() {
					errs[n+1] = f.handler.SaveProfileOverrides(ctx, f.query(0), []string{id}, []SectionOverrideWrite{{SectionID: id, Title: "Mine"}})
				})
			}
			wg.Wait()
			for _, err := range errs {
				if err != nil {
					t.Fatal(err)
				}
			}
			if got := f.updates(t); got.Enabled != on {
				t.Fatalf("round %d: updates on = %v, want %v", i, got.Enabled, on)
			}
			rows := f.settings(t, 0)
			for _, id := range []string{row.ID, other.ID} {
				if got := rows[id]; got.Title != "Mine" || !got.Locked {
					t.Fatalf("round %d: %s = %+v, want the saved title, locked", i, f.rows[id], got)
				}
			}
			if limit := rows[row.ID].ItemLimit; limit != 20 && (!on || limit != 30) {
				t.Fatalf("round %d: locked at limit %d, which was never on the profile's page", i, limit)
			}
		}
	})
}
