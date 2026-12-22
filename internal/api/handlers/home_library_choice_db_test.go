package handlers

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/settingscontract"
	"github.com/Silo-Server/silo-server/internal/settingskeys"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// homeLibraryFixture is a profile's Home over two libraries, a and b, with the
// four reads that must agree on a row.
type homeLibraryFixture struct {
	pagingIntegrationFixture
	store    userstore.UserStore
	profile  string
	a, b     int
	handler  *SectionHandler
	resolver *catalog.CatalogResolver
	// allowed is the viewer's library limit, nil for none.
	allowed []int
}

func newHomeLibraryFixture(t *testing.T) *homeLibraryFixture {
	t.Helper()
	f := &homeLibraryFixture{pagingIntegrationFixture: newPagingIntegrationFixture(t)}
	f.a, f.b = f.library, f.hidden
	f.profile = f.ids[0] + "-home"
	f.useStore(t, pgstore.NewPostgresProvider(f.pool))
	return f
}

// useStore makes provider hold f's profile and its settings and progress.
func (f *homeLibraryFixture) useStore(t *testing.T, provider userstore.UserStoreProvider) {
	t.Helper()
	store, err := provider.ForUser(t.Context(), f.account)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateProfile(t.Context(), userstore.Profile{ID: f.profile, Name: "Home"}); err != nil {
		t.Fatal(err)
	}
	f.store = store
	fetcher := sections.NewFetcher(f.pool)
	fetcher.StoreProvider = provider
	fetcher.NextUpRepo = catalog.NewNextUpRepository(f.pool, provider)
	fetcher.CollectionRepo = catalog.NewLibraryCollectionRepository(f.pool)
	f.handler = NewSectionHandler(sections.NewRepository(f.pool), fetcher)
	f.handler.StoreProvider = provider
	f.handler.FolderRepo = catalog.NewFolderRepository(f.pool)
	f.resolver = catalog.NewCatalogResolver(catalog.NewBrowseRepository(f.pool), catalog.NewItemRepository(f.pool)).
		WithUserStoreProvider(provider).WithSectionResolver(f.handler)
}

func (f *homeLibraryFixture) set(t *testing.T, key, value string) {
	t.Helper()
	if _, err := f.store.UpsertSettingValue(t.Context(), userstore.SettingIdentity{
		Key: key, Scope: settingscontract.ScopeProfile, ProfileID: f.profile,
	}, json.RawMessage(value)); err != nil {
		t.Fatal(err)
	}
}

func (f *homeLibraryFixture) leaveOutOfHome(t *testing.T, ids ...int) {
	t.Helper()
	value, err := json.Marshal(map[string][]int{"exclude_library_ids": append([]int{}, ids...)})
	if err != nil {
		t.Fatal(err)
	}
	f.set(t, settingskeys.UiHomeLibraries, string(value))
}

func (f *homeLibraryFixture) saveRows(t *testing.T, scope, library string, rows ...userstore.SectionOverride) {
	t.Helper()
	if err := f.store.SaveSectionOverrides(t.Context(), f.profile, scope, library, nil, rows); err != nil {
		t.Fatal(err)
	}
}

func choiceConfig(mode string, ids ...int) string {
	raw, _ := json.Marshal(map[string]any{"library_choice": catalog.LibraryChoice{Mode: mode, LibraryIDs: ids}})
	return string(raw)
}

// smartRowConfig is a Smart row's config: its rules, with a library choice
// and a media scope when given.
func smartRowConfig(rules, choice, scope string) string {
	config := `{` + rules + `}`
	if choice != "" {
		config = choice[:len(choice)-1] + `,` + rules + `}`
	}
	if scope != "" {
		config = config[:len(config)-1] + `,"media_scope":"` + scope + `"}`
	}
	return config
}

// otherLibrary adds an enabled movie library beside the fixture's own.
func (f *homeLibraryFixture) otherLibrary(t *testing.T) int {
	t.Helper()
	var id int
	if err := f.pool.QueryRow(t.Context(), `INSERT INTO media_folders(type,name,enabled) VALUES('movies',$1,true) RETURNING id`, f.profile+"-other").Scan(&id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id=$1`, id) })
	return id
}

func (f *homeLibraryFixture) context(t *testing.T) (context.Context, SectionViewer) {
	ctx := apimw.SetClaims(t.Context(), &auth.Claims{UserID: f.account})
	ctx = apimw.SetProfileID(ctx, f.profile)
	ctx = access.SetScope(ctx, access.Scope{UserID: f.account, ProfileID: f.profile, AllowedLibraryIDs: f.allowed, LibrariesRestricted: f.allowed != nil})
	return ctx, SectionViewer{Access: catalog.AccessFilter{UserID: f.account, ProfileID: f.profile, AllowedLibraryIDs: f.allowed}}
}

// titles reads a Home row through the whole-page read, the layout, the
// single-row read and Explore all, requires them to agree, and answers the
// row's titles. shown is false when Home has no such row.
func (f *homeLibraryFixture) titles(t *testing.T, rowID string) (ids []string, shown bool) {
	t.Helper()
	ctx, viewer := f.context(t)

	layout, err := f.handler.HomeLayoutWithItems(ctx, viewer, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range layout.Layout.Sections {
		shown = shown || s.ID == rowID
	}
	home, err := f.handler.HomeSections(ctx, viewer)
	if err != nil {
		t.Fatal(err)
	}
	var onHome []string
	for _, s := range home.Sections {
		if s.ID == rowID {
			for _, item := range s.Items {
				onHome = append(onHome, item.ContentID)
			}
		}
	}
	row, err := f.handler.HomeSectionItems(ctx, rowID, viewer)
	if missing := err != nil; missing == shown {
		t.Fatalf("single row error = %v, but the layout has the row: %v", err, shown)
	}
	for _, item := range row.Items {
		ids = append(ids, item.ContentID)
	}
	page, err := f.resolver.Resolve(ctx, catalog.CatalogRequest{
		Source: catalog.CatalogSourceSection, Scope: "home", SectionID: rowID, CursorPaging: true, Limit: 50,
	}, viewer.Access)
	var explored []string
	switch {
	case !shown:
		if !errors.Is(err, catalog.ErrCatalogSourceNotFound) {
			t.Fatalf("Explore all of an absent row = %v, want not found", err)
		}
	case err != nil:
		t.Fatalf("Explore all: %v", err)
	default:
		for _, item := range page.Items {
			explored = append(explored, item.ContentID)
		}
	}
	slices.Sort(ids)
	slices.Sort(onHome)
	slices.Sort(explored)
	if !slices.Equal(ids, onHome) || !slices.Equal(ids, explored) {
		t.Fatalf("single row %v, Home %v, Explore all %v; want the same titles", ids, onHome, explored)
	}
	return ids, shown
}

// A row's own library choice and the profile's Libraries on Home decide which
// titles a Home row shows, by the libraries a title can still be opened from.
func TestHomeLibraryChoiceDB(t *testing.T) {
	f := newHomeLibraryFixture(t)
	// The fixture has ids[0] in b and the rest in a; ids[1] is in both.
	onlyB, both, onlyA := f.ids[0], f.ids[1], f.ids[2:]
	f.exec(t, `INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, both, f.b)
	inA, inB := append([]string{both}, onlyA...), []string{onlyB, both}

	// Other tests' libraries may be on the server, so a case that needs no
	// library to be left limits the viewer to a and b.
	other := f.otherLibrary(t)

	const rowID = "home-library-choice"
	// The title rule keeps other tests' titles out of the row.
	f.exec(t, `UPDATE media_items SET title=$1 WHERE content_id=ANY($2)`, f.profile, f.ids)
	rules := fmt.Sprintf(`"match":"all","groups":[{"match":"all","rules":[{"field":"title","op":"is","value":%q}]}],"sort":{"field":"title","order":"asc"}`, f.profile)
	for _, tc := range []struct {
		name         string
		choice       string
		homeExcluded []int
		allowed      []int
		scope        string
		bType        string // b's library type, else movies
		bDisabled    bool
		alsoInOther  string   // a title that is in the other library too
		want         []string // nil: Home has no such row
	}{
		{name: "everything", want: f.ids},
		{name: "no library left for the media type", scope: "movie", bType: "tv", homeExcluded: []int{f.a}, allowed: []int{f.a, f.b}},
		{name: "except a keeps the title also in b", choice: choiceConfig("except", f.a), want: inB},
		{name: "only a", choice: choiceConfig("only", f.a), want: inA},
		{name: "home-wide", homeExcluded: []int{f.b}, want: inA},
		{name: "a copy in a disabled library is no copy", homeExcluded: []int{f.a}, allowed: []int{f.a, f.b}, bDisabled: true},
		{name: "a copy in a disabled library, unrestricted viewer", homeExcluded: []int{f.a}, bDisabled: true, alsoInOther: onlyA[0], want: onlyA[:1]},
		{name: "a copy in a disabled library, restricted viewer", choice: choiceConfig("except", f.a), allowed: []int{f.a, f.b}, bDisabled: true},
		{name: "a disabled library with nothing left out", bDisabled: true, want: f.ids},
		{name: "only every library in reach, one of them disabled", choice: choiceConfig("only", f.a, f.b), allowed: []int{f.a, f.b}, bDisabled: true, want: inA},
		{name: "every copy left out", choice: choiceConfig("only", f.a), homeExcluded: []int{f.a}},
		{name: "only does not widen access", choice: choiceConfig("only", f.a, f.b), allowed: []int{f.a}, want: inA},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := smartRowConfig(rules, tc.choice, tc.scope)
			if tc.bType != "" {
				f.exec(t, `UPDATE media_folders SET type=$1 WHERE id=$2`, tc.bType, f.b)
				defer f.exec(t, `UPDATE media_folders SET type='movies' WHERE id=$1`, f.b)
			}
			if tc.bDisabled {
				f.exec(t, `UPDATE media_folders SET enabled=false WHERE id=$1`, f.b)
				defer f.exec(t, `UPDATE media_folders SET enabled=true WHERE id=$1`, f.b)
			}
			if tc.alsoInOther != "" {
				f.exec(t, `INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, tc.alsoInOther, other)
				defer f.exec(t, `DELETE FROM media_item_libraries WHERE media_folder_id=$1`, other)
			}
			f.allowed = tc.allowed
			f.leaveOutOfHome(t, tc.homeExcluded...)
			f.saveRows(t, "home", "", userstore.SectionOverride{ID: rowID, IsUserAdded: true, UserSectionType: "custom_filter", UserTitle: "Smart", UserConfig: config})
			got, shown := f.titles(t, rowID)
			want := slices.Sorted(slices.Values(tc.want))
			if shown != (tc.want != nil) || !slices.Equal(got, want) {
				t.Fatalf("titles = %v (shown %v), want %v", got, shown, want)
			}
		})
	}
	f.allowed = nil

	t.Run("Explore all of an empty scope lists nothing", func(t *testing.T) {
		resolver := catalog.NewCatalogResolver(catalog.NewBrowseRepository(f.pool), catalog.NewItemRepository(f.pool)).
			WithSectionResolver(emptyScopeRow(`{` + rules + `}`))
		page, err := resolver.Resolve(t.Context(), catalog.CatalogRequest{
			Source: catalog.CatalogSourceSection, Scope: "home", SectionID: rowID, CursorPaging: true, Limit: 50,
		}, catalog.AccessFilter{AllowedLibraryIDs: []int{f.a}})
		if err != nil || len(page.Items) != 0 {
			t.Fatalf("Explore all = %+v, %v; want no titles", page, err)
		}
	})

	t.Run("collections stay reachable by the viewer's own access", func(t *testing.T) {
		repo := catalog.NewLibraryCollectionRepository(f.pool)
		// Placed in a alone, with rules that name no library.
		smart := f.ids[0] + "-smart"
		f.exec(t, `INSERT INTO library_collections (id, library_id, title, slug, collection_type, visibility, query_definition)
			VALUES ($1, $2, $1, $1, 'smart', 'visible', $3::jsonb)`, smart, f.a, `{`+rules+`}`)
		f.exec(t, `INSERT INTO library_collection_libraries (collection_id, library_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, smart, f.a)
		t.Cleanup(func() { _ = repo.Delete(context.Background(), smart) })
		other := f.ids[0] + "-other"
		if err := f.store.CreateProfile(t.Context(), userstore.Profile{ID: other, Name: "Other"}); err != nil {
			t.Fatal(err)
		}
		private, err := f.store.CreateCollection(t.Context(), userstore.CreateCollectionInput{CreatorProfileID: other, Name: "Private", CollectionType: "manual"})
		if err != nil {
			t.Fatal(err)
		}
		f.leaveOutOfHome(t, f.a)
		f.saveRows(t, "home", "", userstore.SectionOverride{ID: rowID, IsUserAdded: true, UserSectionType: "collection", UserTitle: "Shared",
			UserConfig: fmt.Sprintf(`{"library_collection_id":%q}`, smart)},
			userstore.SectionOverride{ID: rowID + "-private", IsUserAdded: true, UserSectionType: "collection", UserTitle: "Private",
				UserConfig: fmt.Sprintf(`{"user_collection_id":%q}`, private.ID)})
		if got, _ := f.titles(t, rowID); !slices.Equal(got, slices.Sorted(slices.Values(inB))) {
			t.Fatalf("shared collection = %v, want its titles in b %v", got, inB)
		}
		ctx, viewer := f.context(t)
		row, err := f.handler.HomeSectionItems(ctx, rowID+"-private", viewer)
		if err != nil || len(row.Items) != 0 {
			t.Fatalf("another profile's private collection = %v, %v; want no titles", row.Items, err)
		}
	})
}

// emptyScopeRow is a Smart row, with this config, that no library is left for.
type emptyScopeRow string

func (r emptyScopeRow) ResolveCatalogSection(context.Context, catalog.CatalogRequest) (catalog.SectionDefinition, error) {
	return catalog.SectionDefinition{SectionType: "custom_filter", Config: json.RawMessage(r), LibraryScope: []int{}}, nil
}

// Episode cards follow the libraries the episode itself is in, and the
// separate Next Up row follows Continue Watching's choice while the profile
// hides or removes that row.
func TestHomeLibraryChoiceEpisodesDB(t *testing.T) {
	f := newHomeLibraryFixture(t)
	f.exec(t, `UPDATE media_folders SET type='mixed' WHERE id=$1`, f.b)
	repo := sections.NewRepository(f.pool)
	admin, err := repo.Create(t.Context(), &sections.PageSection{Scope: "home", SectionType: sections.SectionContinueWatching,
		Title: "Continue Watching", ItemLimit: 20, Enabled: true, Position: -1000, Config: json.RawMessage(`{"type":"watching"}`)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Delete(context.Background(), admin.ID) })

	// Every series is in both libraries; its episodes are each in one.
	prefix := f.ids[0] + "-tv"
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = f.pool.Exec(bg, `DELETE FROM media_files WHERE episode_id LIKE $1`, prefix+"%")
		_, _ = f.pool.Exec(bg, `DELETE FROM episodes WHERE series_id LIKE $1`, prefix+"%")
		_, _ = f.pool.Exec(bg, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
	})
	episode := func(series string, number, library int) string {
		id := fmt.Sprintf("%s-e%d", series, number)
		f.exec(t, `INSERT INTO episodes (content_id,series_id,season_number,episode_number,title,overview,runtime) VALUES ($1,$2,1,$3,$1,'',0)`, id, series, number)
		f.exec(t, `INSERT INTO media_files (content_id,episode_id,media_folder_id,file_path) VALUES ($1,$2,$3,$4)`, series, id, library, "/"+id)
		f.exec(t, `INSERT INTO episode_libraries (episode_id,media_folder_id) VALUES ($1,$2) ON CONFLICT DO NOTHING`, id, library)
		return id
	}
	watch := func(id string, position float64, completed bool) {
		f.exec(t, `INSERT INTO user_watch_progress (user_id,profile_id,media_item_id,position_seconds,duration_seconds,completed,updated_at) VALUES ($1,$2,$3,$4,1000,$5,NOW())`,
			f.account, f.profile, id, position, completed)
	}
	started, next := map[int]string{}, map[int]string{}
	for _, library := range []int{f.a, f.b} {
		for _, kind := range []string{"started", "next"} {
			series := fmt.Sprintf("%s-%s-%d", prefix, kind, library)
			f.exec(t, `INSERT INTO media_items (content_id,type,title) VALUES ($1,'series',$1)`, series)
			f.exec(t, `INSERT INTO media_item_libraries (content_id,media_folder_id) VALUES ($1,$2),($1,$3)`, series, f.a, f.b)
			if kind == "started" {
				started[library] = episode(series, 1, library)
				watch(started[library], 400, false)
			} else {
				watch(episode(series, 1, f.b), 0, true)
				next[library] = episode(series, 2, library)
			}
		}
	}

	// A movie has no episode rule to fall back on, so it shows only by its scope.
	movieB := f.ids[0]
	watch(movieB, 400, false)

	exceptA := choiceConfig("except", f.a)
	all := func(m map[int]string) []string { return []string{m[f.a], m[f.b]} }
	for _, tc := range []struct {
		name         string
		mode         string
		override     userstore.SectionOverride
		second       string // config of a second Continue Watching row, if any
		allowed      []int
		aType        string // a's library type, else mixed
		homeExcluded []int
		watching     []string // nil: hidden
		nextUp       []string // nil: no such row
	}{
		{name: "combined", mode: "combined", override: userstore.SectionOverride{Config: exceptA}, watching: []string{started[f.b], next[f.b], movieB}},
		{name: "separate without a choice", mode: "separate", watching: append(all(started), movieB), nextUp: all(next)},
		{name: "separate", mode: "separate", override: userstore.SectionOverride{Config: exceptA}, watching: []string{started[f.b], movieB}, nextUp: []string{next[f.b]}},
		{name: "Continue Watching hidden", mode: "separate", override: userstore.SectionOverride{Config: exceptA, Hidden: true}, nextUp: []string{next[f.b]}},
		{name: "Continue Watching removed", mode: "separate", override: userstore.SectionOverride{Config: exceptA, Removed: true}, nextUp: []string{next[f.b]}},
		{name: "home-wide wins over only", mode: "separate", override: userstore.SectionOverride{Config: choiceConfig("only", f.a, f.b)}, homeExcluded: []int{f.b},
			watching: []string{started[f.a]}, nextUp: []string{next[f.a]}},
		{name: "Continue Watching chose a library out of reach", mode: "separate", override: userstore.SectionOverride{Config: choiceConfig("only", f.b)}, allowed: []int{f.a}, nextUp: []string{next[f.a]}},
		{name: "Continue Watching left out every library in reach", mode: "separate", override: userstore.SectionOverride{Config: exceptA}, allowed: []int{f.a}},
		{name: "the next Continue Watching row's choice", mode: "separate", override: userstore.SectionOverride{Config: choiceConfig("only", 1<<31-1)}, second: exceptA, nextUp: []string{next[f.b]}},
		{name: "the next row's choice once the first is left out of Home", mode: "separate", override: userstore.SectionOverride{Config: choiceConfig("only", f.b)}, homeExcluded: []int{f.b},
			second: choiceConfig("all"), nextUp: []string{next[f.a]}},
		{name: "home-wide", mode: "separate", homeExcluded: []int{f.b}, watching: []string{started[f.a]}, nextUp: []string{next[f.a]}},
		{name: "only a movie library left", mode: "separate", allowed: []int{f.a, f.b}, aType: "movies", homeExcluded: []int{f.b}, watching: []string{started[f.a]}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.exec(t, `UPDATE media_folders SET type=$1 WHERE id=$2`, cmp.Or(tc.aType, "mixed"), f.a)
			f.set(t, settingskeys.UiNextUpMode, `"`+tc.mode+`"`)
			f.leaveOutOfHome(t, tc.homeExcluded...)
			f.allowed = tc.allowed
			tc.override.ID, tc.override.SectionID = admin.ID+"-o", admin.ID
			rows := []userstore.SectionOverride{tc.override}
			if tc.second != "" {
				rows = append(rows, userstore.SectionOverride{ID: admin.ID + "-second", IsUserAdded: true, UserSectionType: "continue_watching", UserTitle: "Second", UserConfig: tc.second})
			}
			f.saveRows(t, "home", "", rows...)
			for row, want := range map[string][]string{admin.ID: tc.watching, nextUpSectionID: tc.nextUp} {
				got, shown := f.titles(t, row)
				want = slices.Sorted(slices.Values(want))
				if shown != (len(want) > 0) || !slices.Equal(got, want) {
					t.Errorf("%s = %v (shown %v), want %v", row, got, shown, want)
				}
			}
		})
	}
}

// A hero the apps don't get has no say in their Next Up row.
func TestNextUpFollowsTheClientsRowsDB(t *testing.T) {
	f := newHomeLibraryFixture(t)
	f.exec(t, `UPDATE media_folders SET type='mixed' WHERE id=$1`, f.a)
	f.set(t, settingskeys.UiNextUpMode, `"separate"`)
	repo := sections.NewRepository(f.pool)
	for i, row := range []sections.PageSection{{Title: "Hero", Featured: true, WebOnly: true, ItemLimit: 50}, {Title: "Row", ItemLimit: 10}} {
		row.Scope, row.SectionType, row.Enabled = "home", sections.SectionContinueWatching, true
		row.Position, row.Config = i-1000, json.RawMessage(`{"type":"watching"}`)
		created, err := repo.Create(t.Context(), &row)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = repo.Delete(context.Background(), created.ID) })
	}
	check := func(t *testing.T) {
		for web, want := range map[bool]int{true: 50, false: 10} {
			ctx, viewer := f.context(t)
			viewer.Web = web
			home, err := f.handler.HomeLayoutWithItems(ctx, viewer, 0)
			if err != nil {
				t.Fatal(err)
			}
			rows := home.Layout.Sections
			i := slices.IndexFunc(rows, func(s resolvedSectionLayoutResponse) bool { return s.ID == nextUpSectionID })
			if i < 0 || rows[i].ItemLimit != want {
				t.Errorf("web %v: Next Up at %d in %+v, want its limit %d", web, i, rows, want)
			}
			if hero := slices.ContainsFunc(rows, func(s resolvedSectionLayoutResponse) bool { return s.Title == "Hero" }); hero != web {
				t.Errorf("web %v: has the web-only hero: %v", web, hero)
			}
		}
	}
	t.Run("the page's hero", check)

	// The profile's own hero has no library left, so the web-only row is the hero again.
	f.leaveOutOfHome(t, f.b)
	f.saveRows(t, "home", "", userstore.SectionOverride{ID: "own-hero", IsUserAdded: true, UserSectionType: "recently_added", UserTitle: "Own", Featured: new(true), UserConfig: choiceConfig("only", f.b)})
	t.Run("the hero once the profile's own is gone", check)
}
