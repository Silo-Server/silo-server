package catalog

import (
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/access"
)

// TestFacetSnapshotServeRefusesOtherFilters pins which BrowseFilters fields a
// facet snapshot answers. Every field outside the scope it holds sends the
// list to the live query, except fields no facet query reads; for those the
// test proves the live facet SQL ignores them. A new field is refused until it
// is added to one of the lists.
func TestFacetSnapshotServeRefusesOtherFilters(t *testing.T) {
	scope := map[string]bool{"Type": true, "LibraryID": true, "LibraryIDs": true, "ScopeFacetFilesToAccess": true, "MaxPlaybackQuality": true}
	inert := map[string]bool{
		"UserID": true, "ProfileID": true, "Genre": true, "ContentRating": true, "YearMin": true, "YearMax": true,
		"Sort": true, "Order": true, "Limit": true, "MaxLimit": true, "Offset": true, "SnapshotAt": true, "RequireBackdrop": true,
	}
	facetSQL := func(filters BrowseFilters) []any {
		from, where, args, empty := filterWhereClauseForSource(filters, mediaItemsBaseRelation, "")
		filters.ScopeFacetFilesToAccess = true
		fileAccess, fileArgs := facetFileAccessSQL(filters, nil)
		return []any{from, where, args, empty, fileAccess, fileArgs}
	}
	base := BrowseFilters{LibraryIDs: []int{1, 2}, MaxPlaybackQuality: "1080p"}
	if !facetSnapshotServe(base, mediaItemsBaseRelation, "") {
		t.Fatal("snapshot refuses a whole-library scope")
	}

	fields := reflect.VisibleFields(reflect.TypeFor[BrowseFilters]())
	for _, field := range fields {
		if len(field.Index) > 1 {
			continue // promoted from an embedded struct; the struct itself is tested
		}
		filters := base
		value := reflect.ValueOf(&filters).Elem().FieldByIndex(field.Index)
		switch {
		case field.Name == "MaturityLimits":
			filters.MaxContentRating = "PG-13"
		case !field.IsExported():
			switch field.Name {
			case "contentSourceSQL", "contentSourceArgs":
				filters.RestrictToLibraryCollection("collection")
			default:
				t.Fatalf("unexported field %s: decide whether a facet snapshot answers it", field.Name)
			}
		default:
			value.Set(nonZeroFilterValue(t, field))
		}
		served := facetSnapshotServe(filters, mediaItemsBaseRelation, "")
		switch {
		case scope[field.Name]:
			if !served {
				t.Errorf("%s: refused, but a snapshot answers it", field.Name)
			}
		case inert[field.Name]:
			if !served {
				t.Errorf("%s: refused, but no facet query reads it", field.Name)
			}
			if !reflect.DeepEqual(facetSQL(filters), facetSQL(base)) {
				t.Errorf("%s: the facet queries read it, so a snapshot cannot ignore it", field.Name)
			}
		default:
			if served {
				t.Errorf("%s: served from a snapshot, which cannot apply it", field.Name)
			}
		}
	}

	// A maturity setting that hides nothing is served.
	unrated := base
	unrated.AllowUnratedContent = true
	if !facetSnapshotServe(unrated, mediaItemsBaseRelation, "") {
		t.Error("an unrated-content allowance without a ceiling was refused")
	}
	for name, refused := range map[string]bool{
		"advisory age":        facetSnapshotServe(BrowseFilters{MaturityLimits: access.MaturityLimits{MaxAdvisoryAge: 7}}, mediaItemsBaseRelation, ""),
		"empty allowance":     facetSnapshotServe(BrowseFilters{LibraryIDs: []int{}}, mediaItemsBaseRelation, ""),
		"episode scope":       facetSnapshotServe(base, mediaItemsBaseRelation, "episode"),
		"episode relation":    facetSnapshotServe(base, episodeCatalogBaseRelation, "episode"),
		"other base relation": facetSnapshotServe(base, "audiobook_items mi", ""),
	} {
		if refused {
			t.Errorf("%s: served from a snapshot", name)
		}
	}
}

func TestFacetSnapshotMissingLibrary(t *testing.T) {
	s := NewFacetSnapshots(nil, nil)
	s.complete = true
	s.libraries[1] = &facetSnapshotLibrary{LibraryID: 1}
	for _, filters := range []BrowseFilters{
		{LibraryID: 9},
		{LibraryIDs: []int{1, 9}},
	} {
		if _, ok := s.columnValues("genres", filters, mediaItemsBaseRelation, ""); ok {
			t.Errorf("%+v: served a library without a snapshot", filters)
		}
	}
	values, ok := s.columnValues("genres", BrowseFilters{LibraryID: 9, LibraryIDs: []int{1}}, mediaItemsBaseRelation, "")
	if !ok || len(values) != 0 {
		t.Fatalf("excluded library: values %q, served %t", values, ok)
	}
}

// TestFacetSnapshotsShareThroughRedis pins that a server loads the snapshots
// another server shared, serves from them once a full build is shared, and
// drops a library the next full build no longer holds.
func TestFacetSnapshotsShareThroughRedis(t *testing.T) {
	server := miniredis.RunT(t)
	server.SetTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	builder, reader := NewFacetSnapshots(nil, client), NewFacetSnapshots(nil, client)
	ctx := t.Context()
	library := func(id int, genre string) *facetSnapshotLibrary {
		server.SetTime(builder.now(ctx).Add(time.Second))
		return &facetSnapshotLibrary{LibraryID: id, BuiltAt: builder.now(ctx), Types: map[string]*facetSnapshotType{
			"movie": {Columns: map[string][]string{"genres": {genre}}},
		}}
	}
	share := func(full bool, libraries ...*facetSnapshotLibrary) {
		t.Helper()
		manifest, err := builder.readManifest(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if full {
			manifest = facetSnapshotManifest{FullBuiltAt: builder.now(ctx), Libraries: map[int]time.Time{}}
		}
		byID := map[int]*facetSnapshotLibrary{}
		for _, l := range libraries {
			byID[l.LibraryID] = l
			manifest.Libraries[l.LibraryID] = l.BuiltAt
		}
		if err := builder.share(ctx, byID, manifest, full); err != nil {
			t.Fatal(err)
		}
	}
	genres := func(filters BrowseFilters) []string {
		t.Helper()
		values, ok := reader.columnValues("genres", filters, mediaItemsBaseRelation, "")
		if !ok {
			t.Fatalf("%+v: not served", filters)
		}
		return values
	}

	// A library rebuilt before any full build serves only itself.
	share(false, library(1, "Drama"))
	reader.load(ctx)
	if _, ok := reader.columnValues("genres", BrowseFilters{}, mediaItemsBaseRelation, ""); ok {
		t.Fatal("served every library before a full build")
	}

	share(true, library(1, "Drama"), library(2, "Comedy"))
	reader.load(ctx)
	if got := genres(BrowseFilters{}); !reflect.DeepEqual(got, []string{"Comedy", "Drama"}) {
		t.Fatalf("every library: %q", got)
	}
	if !reader.fresh(ctx) {
		t.Fatal("full build is not fresh on the Redis clock")
	}
	rebuilt := library(2, "Horror")
	share(false, rebuilt)
	reader.load(ctx)
	if got := genres(BrowseFilters{LibraryID: 2}); !reflect.DeepEqual(got, []string{"Horror"}) {
		t.Fatalf("rebuilt library: %q", got)
	}
	older := library(2, "Comedy")
	older.BuiltAt = rebuilt.BuiltAt.Add(-time.Minute)
	share(false, older)
	reader.load(ctx)
	if got := genres(BrowseFilters{LibraryID: 2}); !reflect.DeepEqual(got, []string{"Horror"}) {
		t.Fatalf("older shared library replaced the held build: %q", got)
	}
	share(true, library(1, "Drama"))
	reader.load(ctx)
	if got := genres(BrowseFilters{}); !reflect.DeepEqual(got, []string{"Drama"}) {
		t.Fatalf("after library 2 is gone: %q", got)
	}
	if _, ok := reader.columnValues("genres", BrowseFilters{LibraryIDs: []int{1, 2}}, mediaItemsBaseRelation, ""); ok {
		t.Fatal("served library 2 without a snapshot")
	}
	// A library this server rebuilt after the last full build, which Redis
	// did not take, stays until a newer full build.
	unshared := library(3, "Western")
	reader.mu.Lock()
	reader.libraries[3] = unshared
	reader.mu.Unlock()
	reader.load(ctx)
	if got := genres(BrowseFilters{LibraryID: 3}); !reflect.DeepEqual(got, []string{"Western"}) {
		t.Fatalf("unshared rebuild after a reload: %q", got)
	}
	if keys := client.Keys(ctx, facetSnapshotLibraryPrefix+"*").Val(); !reflect.DeepEqual(keys, []string{facetSnapshotLibraryPrefix + "1"}) {
		t.Fatalf("shared libraries %q", keys)
	}
	manifest, err := builder.readManifest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	manifest.FullBuiltAt = builder.now(ctx).Add(2 * time.Hour)
	if err := builder.share(ctx, nil, manifest, false); err != nil {
		t.Fatal(err)
	}
	reader.load(ctx)
	if reader.fresh(ctx) {
		t.Fatal("full build two hours in the future is fresh")
	}
}

func nonZeroFilterValue(t *testing.T, field reflect.StructField) reflect.Value {
	t.Helper()
	switch field.Type {
	case reflect.TypeFor[string]():
		return reflect.ValueOf("x")
	case reflect.TypeFor[int]():
		return reflect.ValueOf(7)
	case reflect.TypeFor[int64]():
		return reflect.ValueOf(int64(7))
	case reflect.TypeFor[float64]():
		return reflect.ValueOf(7.5)
	case reflect.TypeFor[bool]():
		return reflect.ValueOf(true)
	case reflect.TypeFor[*bool]():
		v := true
		return reflect.ValueOf(&v)
	case reflect.TypeFor[[]string]():
		return reflect.ValueOf([]string{"x"})
	case reflect.TypeFor[[]int]():
		return reflect.ValueOf([]int{7})
	case reflect.TypeFor[*time.Time]():
		v := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		return reflect.ValueOf(&v)
	}
	t.Fatalf("field %s: no test value for %s", field.Name, field.Type)
	return reflect.Value{}
}

// TestFacetSnapshotsReloadKeepsLocalState pins three reload rules. A library
// this server's newer full build dropped, which Redis did not take, stays
// dropped. A shared snapshot that cannot be read does not hold back the
// others. A shared full build Redis lost makes this server's own stale, so it
// builds and shares one again.
func TestFacetSnapshotsReloadKeepsLocalState(t *testing.T) {
	server := miniredis.RunT(t)
	server.SetTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	builder, reader := NewFacetSnapshots(nil, client), NewFacetSnapshots(nil, client)
	ctx := t.Context()
	tick := func() time.Time {
		server.SetTime(builder.now(ctx).Add(time.Second))
		return builder.now(ctx)
	}
	library := func(id int, genre string) *facetSnapshotLibrary {
		return &facetSnapshotLibrary{LibraryID: id, BuiltAt: tick(), Types: map[string]*facetSnapshotType{
			"movie": {Columns: map[string][]string{"genres": {genre}}},
		}}
	}
	share := func(manifest facetSnapshotManifest, full bool, libraries ...*facetSnapshotLibrary) {
		t.Helper()
		byID := map[int]*facetSnapshotLibrary{}
		for _, l := range libraries {
			byID[l.LibraryID] = l
			manifest.Libraries[l.LibraryID] = l.BuiltAt
		}
		if err := builder.share(ctx, byID, manifest, full); err != nil {
			t.Fatal(err)
		}
	}
	genres := func(filters BrowseFilters) []string {
		t.Helper()
		values, ok := reader.columnValues("genres", filters, mediaItemsBaseRelation, "")
		if !ok {
			t.Fatalf("%+v: not served", filters)
		}
		return values
	}

	full := facetSnapshotManifest{FullBuiltAt: tick(), Libraries: map[int]time.Time{}}
	drama := library(1, "Drama")
	share(full, true, drama, library(2, "Comedy"))
	reader.load(ctx)

	// This server's own full build drops library 2 but cannot share it.
	reader.mu.Lock()
	reader.fullBuiltAt = tick()
	reader.libraries = map[int]*facetSnapshotLibrary{1: drama}
	reader.mu.Unlock()
	reader.load(ctx)
	if got := genres(BrowseFilters{}); !reflect.DeepEqual(got, []string{"Drama"}) {
		t.Fatalf("older shared manifest restored a dropped library: %q", got)
	}

	manifest, err := builder.readManifest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	share(manifest, false, library(1, "Action"), library(4, "Western"), library(5, "Horror"))
	server.Del(facetSnapshotLibraryPrefix + "1")
	// A body that decodes but names an item type without values is unreadable
	// too, rather than a nil type the load dereferences.
	malformed, err := encodeFacetSnapshot(&facetSnapshotLibrary{LibraryID: 5, Types: map[string]*facetSnapshotType{"movie": nil}})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Set(facetSnapshotLibraryPrefix+"5", string(malformed)); err != nil {
		t.Fatal(err)
	}
	reader.load(ctx)
	if got := genres(BrowseFilters{LibraryID: 4}); !reflect.DeepEqual(got, []string{"Western"}) {
		t.Fatalf("an unreadable library held back another: %q", got)
	}
	if got := genres(BrowseFilters{LibraryID: 1}); !reflect.DeepEqual(got, []string{"Drama"}) {
		t.Fatalf("unreadable library: %q", got)
	}
	if _, ok := reader.columnValues("genres", BrowseFilters{LibraryID: 5}, mediaItemsBaseRelation, ""); ok {
		t.Fatal("served a malformed library")
	}

	if !reader.fresh(ctx) {
		t.Fatal("own full build is not fresh")
	}
	server.Del(facetSnapshotManifestKey)
	reader.load(ctx)
	if reader.fresh(ctx) {
		t.Fatal("full build is fresh after Redis lost the shared one")
	}
	if got := genres(BrowseFilters{}); !reflect.DeepEqual(got, []string{"Drama", "Western"}) {
		t.Fatalf("after Redis lost the shared build: %q", got)
	}
}

// TestFacetOrderKeepsCollationPlace pins that a capped list keeps the values
// the database's collation puts first, as the live query does: an accented
// or lowercase name keeps its alphabetical place, within one library and
// across a merge of several.
func TestFacetOrderKeepsCollationPlace(t *testing.T) {
	order := newFacetOrder("c", "en_US.UTF-8", "")
	var filler []string
	for i := range catalogFacetMaxValues {
		filler = append(filler, fmt.Sprintf("Studio %04d", i))
	}
	early := []string{"aardvark films", "Ábaco Films", "Éclair Films"}
	late := []string{"Zenith Pictures", "zebra works"}

	kept := order.first(slices.Concat(filler, early, late))
	for _, name := range early {
		if !slices.Contains(kept, name) {
			t.Errorf("%q dropped from the first %d", name, catalogFacetMaxValues)
		}
	}
	for _, name := range late {
		if slices.Contains(kept, name) {
			t.Errorf("%q kept in the first %d", name, catalogFacetMaxValues)
		}
	}
	// glibc's locales skip spaces and punctuation until values tie.
	if got := order.first([]string{"Lions Gate", "1st", "Lionsgate", "#1 Films", "10 Films"}); !slices.Equal(got, []string{"10 Films", "#1 Films", "1st", "Lionsgate", "Lions Gate"}) {
		t.Errorf("punctuation order %q", got)
	}
	if got := newFacetOrder("c", "C.UTF-8", "").first([]string{"b", "Á", "a", "B"}); !slices.Equal(got, []string{"B", "a", "b", "Á"}) {
		t.Errorf("C collation order %q", got)
	}
	// An ICU database orders by its ICU locale, not by datcollate, which is
	// only its libc fallback: Swedish puts Ö after Z.
	if got := newFacetOrder("i", "C", "sv-SE").first([]string{"Ö", "Z", "O"}); !slices.Equal(got, []string{"O", "Z", "Ö"}) {
		t.Errorf("ICU sv-SE order %q", got)
	}

	// Two libraries, each holding half the filler and one early name.
	s := NewFacetSnapshots(nil, nil)
	s.complete = true
	s.order.Store(order)
	for id, names := range map[int][]string{
		1: slices.Concat(filler[:600], early[:1], late[:1]),
		2: slices.Concat(filler[400:], early[1:], late[1:]),
	} {
		s.libraries[id] = &facetSnapshotLibrary{LibraryID: id, Types: map[string]*facetSnapshotType{
			"movie": {Columns: map[string][]string{columnStudios: order.first(names)}},
		}}
	}
	got, ok := s.columnValues(columnStudios, BrowseFilters{}, mediaItemsBaseRelation, "")
	if !ok {
		t.Fatal("not served")
	}
	want := slices.Clone(kept)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("merged list differs from the list over every value: %d values, want %d", len(got), len(want))
	}
}
