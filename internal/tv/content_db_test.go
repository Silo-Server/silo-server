package tv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// contentFixture is a library of movies and series for content tests:
// four movies (drama 1985 PG, drama 1999 R, comedy 1999 PG, horror 2005 R)
// and two series (drama, comedy) of two episodes each.
type contentFixture struct {
	*scheduleFixture
	movies map[string]int    // name -> file id
	shows  map[string][2]int // name -> its episodes' file ids
}

func newContentFixture(t *testing.T) *contentFixture {
	t.Helper()
	f := &contentFixture{scheduleFixture: newScheduleFixture(t), movies: map[string]int{}, shows: map[string][2]int{}}
	movie := func(name, genre string, year int, rating string) {
		id := f.addItem(t, name, "movie", name, genre+"-"+f.prefix, f.folderID)
		f.exec(t, `UPDATE media_items SET year = $2, content_rating = $3 WHERE content_id = $1`, id, year, rating)
		f.movies[name] = f.addFile(t, fileSeed{Item: id, Folder: f.folderID, Minutes: 90})
	}
	movie("drama-85", "Drama", 1985, "PG")
	movie("drama-99", "Drama", 1999, "R")
	movie("comedy-99", "Comedy", 1999, "PG")
	movie("horror-05", "Horror", 2005, "R")
	for _, show := range []struct{ name, genre string }{{"show-drama", "Drama"}, {"show-comedy", "Comedy"}} {
		id := f.addItem(t, show.name, "series", show.name, show.genre+"-"+f.prefix, f.folderID)
		f.exec(t, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, unlisted) VALUES
			($1 || '-e1', $1, 1, 1, 'One', false), ($1 || '-e2', $1, 1, 2, 'Two', false)`, id)
		f.shows[show.name] = [2]int{
			f.addFile(t, fileSeed{Item: id, Episode: id + "-e1", Folder: f.folderID, Minutes: 30}),
			f.addFile(t, fileSeed{Item: id, Episode: id + "-e2", Folder: f.folderID, Minutes: 30}),
		}
	}
	return f
}

func (f *contentFixture) genre(name string) string { return name + "-" + f.prefix }

// collection seeds a library collection of kind holding the named movies and
// shows in that order.
func (f *contentFixture) collection(t *testing.T, name, kind string, members ...string) string {
	t.Helper()
	id := f.prefix + name
	f.exec(t, `INSERT INTO library_collections (id, library_id, slug, title, collection_type) VALUES ($1, $2, $1, $1, $3)`, id, f.folderID, kind)
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM library_collections WHERE id = $1`, id) })
	f.setMembers(t, id, members...)
	return id
}

func (f *contentFixture) setMembers(t *testing.T, collection string, members ...string) {
	t.Helper()
	f.exec(t, `DELETE FROM library_collection_items WHERE collection_id = $1`, collection)
	for i, member := range members {
		f.exec(t, `INSERT INTO library_collection_items (collection_id, media_item_id, position) VALUES ($1, $2, $3)`, collection, f.prefix+member, i)
	}
}

// files are the files content plays, sorted.
func (f *contentFixture) files(t *testing.T, content Content) []int {
	t.Helper()
	content, err := NormalizeContent(content)
	if err != nil {
		t.Fatalf("content: %v", err)
	}
	candidates, truncated, err := f.source.Candidates(context.Background(), f.pool, CandidateQuery{Rule: RuleContent{Content: content}})
	if err != nil || truncated {
		t.Fatalf("Candidates = truncated %t, %v", truncated, err)
	}
	ids := make([]int, len(candidates))
	for i, c := range candidates {
		ids[i] = c.FileID
	}
	slices.Sort(ids)
	return ids
}

func (f *contentFixture) want(names ...string) []int {
	var ids []int
	for _, name := range names {
		if id, ok := f.movies[name]; ok {
			ids = append(ids, id)
		} else {
			ids = append(ids, f.shows[name][0], f.shows[name][1])
		}
	}
	slices.Sort(ids)
	return ids
}

// TestContentSelectsTitlesDB pins what content plays: a filter over a
// library with an exclusion, the media scope, sources of each kind and how
// they combine with each other and with the filter.
func TestContentSelectsTitlesDB(t *testing.T) {
	f := newContentFixture(t)
	library := []int{f.folderID}
	rule := func(field, op string, value any) catalog.QueryRule {
		return catalog.QueryRule{Field: field, Op: op, Value: value}
	}
	filter := func(scope string, rules ...catalog.QueryRule) *catalog.QueryDefinition {
		q := filterOf(scope, rules...)
		q.LibraryIDs = library
		return q
	}
	manual := f.collection(t, "manual", "manual", "drama-85", "horror-05", "show-comedy")
	synced := f.collection(t, "synced", "mdblist", "comedy-99", "drama-85")
	smart := f.collection(t, "smart", "smart")
	definition, _ := json.Marshal(catalog.QueryDefinition{MediaScope: "movie", Match: "all", LibraryIDs: library,
		Groups: []catalog.QueryGroup{{Match: "all", Rules: []catalog.QueryRule{rule("genre", "is", f.genre("Drama"))}}}})
	f.exec(t, `UPDATE library_collections SET query_definition = $2 WHERE id = $1`, smart, definition)
	// A smart collection with a limit and a sort gives its first titles; one
	// with a rule on what a viewer watched has no viewer to ask.
	limited, personal := f.collection(t, "limited", "smart"), f.collection(t, "personal", "smart")
	one := 1
	definition, _ = json.Marshal(catalog.QueryDefinition{MediaScope: "movie", Match: "all", LibraryIDs: library, Limit: &one,
		Sort:   catalog.QuerySort{Field: "year", Order: "desc"},
		Groups: []catalog.QueryGroup{{Match: "all", Rules: []catalog.QueryRule{rule("genre", "is", f.genre("Drama"))}}}})
	f.exec(t, `UPDATE library_collections SET query_definition = $2 WHERE id = $1`, limited, definition)
	definition, _ = json.Marshal(catalog.QueryDefinition{MediaScope: "movie", Match: "all", LibraryIDs: library,
		Groups: []catalog.QueryGroup{{Match: "all", Rules: []catalog.QueryRule{rule("genre", "is", f.genre("Drama")), rule("watched", "is", true)}}}})
	f.exec(t, `UPDATE library_collections SET query_definition = $2 WHERE id = $1`, personal, definition)
	showDrama, showComedy := f.prefix+"show-drama", f.prefix+"show-comedy"

	for name, tc := range map[string]struct {
		content Content
		want    []int
	}{
		"a library, everything": {Content{Filter: &catalog.QueryDefinition{LibraryIDs: library}},
			f.want("drama-85", "drama-99", "comedy-99", "horror-05", "show-drama", "show-comedy")},
		"an exclusion": {Content{Filter: filter(ScopeBoth, rule("genre", "is_not", f.genre("Horror")))},
			f.want("drama-85", "drama-99", "comedy-99", "show-drama", "show-comedy")},
		"a rule and an exclusion": {Content{Filter: filter(ScopeBoth, rule("year", "gte", 1990), rule("content_rating", "is_not", "R"))},
			f.want("comedy-99")},
		"movies only":   {Content{Filter: filter(ScopeMovies, rule("genre", "is", f.genre("Drama")))}, f.want("drama-85", "drama-99")},
		"episodes only": {Content{Filter: filter(ScopeEpisodes, rule("genre", "is", f.genre("Drama")))}, f.want("show-drama")},
		"any group": {Content{Filter: &catalog.QueryDefinition{LibraryIDs: library, Match: "any", Groups: []catalog.QueryGroup{
			{Match: "all", Rules: []catalog.QueryRule{rule("genre", "is", f.genre("Horror"))}},
			{Match: "all", Rules: []catalog.QueryRule{rule("year", "is", 1985)}},
		}}}, f.want("drama-85", "horror-05")},
		"a manual collection": {Content{Sources: ContentSources{LibraryCollectionIDs: []string{manual}}},
			f.want("drama-85", "horror-05", "show-comedy")},
		"a synced collection":              {Content{Sources: ContentSources{LibraryCollectionIDs: []string{synced}}}, f.want("comedy-99", "drama-85")},
		"a smart collection":               {Content{Sources: ContentSources{LibraryCollectionIDs: []string{smart}}}, f.want("drama-85", "drama-99")},
		"a smart collection's limit":       {Content{Sources: ContentSources{LibraryCollectionIDs: []string{limited}}}, f.want("drama-99")},
		"a smart collection of a viewer's": {Content{Sources: ContentSources{LibraryCollectionIDs: []string{personal}}}, nil},
		"two series":                       {Content{Sources: ContentSources{SeriesIDs: []string{showDrama, showComedy}}}, f.want("show-drama", "show-comedy")},
		"sources add up": {Content{Sources: ContentSources{LibraryCollectionIDs: []string{synced, smart}, SeriesIDs: []string{showDrama}}},
			f.want("comedy-99", "drama-85", "drama-99", "show-drama")},
		"sources in common": {Content{Sources: ContentSources{Match: "all", LibraryCollectionIDs: []string{manual, smart}}}, f.want("drama-85")},
		"sources narrowed by a rule": {Content{Sources: ContentSources{LibraryCollectionIDs: []string{manual}, SeriesIDs: []string{showDrama}},
			Filter: filterOf(ScopeBoth, rule("genre", "is_not", f.genre("Horror")))}, f.want("drama-85", "show-comedy", "show-drama")},
		"sources narrowed to movies": {Content{Sources: ContentSources{LibraryCollectionIDs: []string{manual}},
			Filter: &catalog.QueryDefinition{MediaScope: ScopeMovies}}, f.want("drama-85", "horror-05")},
	} {
		if got := f.files(t, tc.content); !slices.Equal(got, tc.want) {
			t.Errorf("%s plays files %v, want %v", name, got, tc.want)
		}
	}

	// A collection's own order, the series' episodes in theirs.
	content, _ := NormalizeContent(Content{Sources: ContentSources{LibraryCollectionIDs: []string{manual}}})
	candidates, _, err := f.source.Candidates(context.Background(), f.pool, CandidateQuery{Rule: RuleContent{Content: content}, ListOrder: true})
	if err != nil {
		t.Fatal(err)
	}
	var got []int
	for _, c := range orderCandidates(Rule{Ordering: RuleOrderingCollection}, candidates) {
		got = append(got, c.FileID)
	}
	if want := []int{f.movies["drama-85"], f.movies["horror-05"], f.shows["show-comedy"][0], f.shows["show-comedy"][1]}; !slices.Equal(got, want) {
		t.Errorf("collection order plays %v, want %v", got, want)
	}

	// The count a form shows as it is edited: titles, with no file read.
	movies, series, err := f.materializer.CountTitles(context.Background(), Content{Sources: ContentSources{LibraryCollectionIDs: []string{manual}}})
	if err != nil || movies != 2 || series != 1 {
		t.Errorf("CountTitles = %d movies, %d series, %v; want 2, 1", movies, series, err)
	}
}

// TestContentReferencesDB pins what a rule write refuses of content that
// validates: a library, series or collection that does not exist, a smart
// collection of episodes, and a collection's order without one collection
// that has an order.
func TestContentReferencesDB(t *testing.T) {
	f := newContentFixture(t)
	ctx := context.Background()
	manual := f.collection(t, "manual", "manual", "drama-85")
	smart := f.collection(t, "smart", "smart")
	episodes := f.collection(t, "episodes", "smart")
	f.exec(t, `UPDATE library_collections SET query_definition = '{"media_scope": "episode"}' WHERE id = $1`, episodes)
	audiobooks := f.collection(t, "audiobooks", "smart")
	f.exec(t, `UPDATE library_collections SET query_definition = '{"media_scope": "audiobook"}' WHERE id = $1`, audiobooks)
	personal := f.collection(t, "personal", "smart")
	f.exec(t, `UPDATE library_collections SET query_definition = '{"media_scope": "movie", "sort": {"field": "date_viewed", "order": "desc"}}' WHERE id = $1`, personal)
	show := f.prefix + "show-drama"
	for name, tc := range map[string]struct {
		content  Content
		ordering RuleOrdering
		field    string
	}{
		"library":               {Content{Filter: &catalog.QueryDefinition{LibraryIDs: []int{2147483000}}}, RuleOrderingShuffle, "filter.library_ids"},
		"series":                {Content{Sources: ContentSources{SeriesIDs: []string{f.prefix + "drama-85"}}}, RuleOrderingShuffle, "sources.series_ids"},
		"collection":            {Content{Sources: ContentSources{LibraryCollectionIDs: []string{f.prefix + "none"}}}, RuleOrderingShuffle, "sources.library_collection_ids"},
		"episode collection":    {Content{Sources: ContentSources{LibraryCollectionIDs: []string{episodes}}}, RuleOrderingShuffle, "sources.library_collection_ids"},
		"audiobook collection":  {Content{Sources: ContentSources{LibraryCollectionIDs: []string{audiobooks}}}, RuleOrderingShuffle, "sources.library_collection_ids"},
		"a viewer's collection": {Content{Sources: ContentSources{LibraryCollectionIDs: []string{personal}}}, RuleOrderingShuffle, "sources.library_collection_ids"},
		"order of two sources":  {Content{Sources: ContentSources{LibraryCollectionIDs: []string{manual}, SeriesIDs: []string{show}}}, RuleOrderingCollection, "ordering"},
		"order of a smart list": {Content{Sources: ContentSources{LibraryCollectionIDs: []string{smart}}}, RuleOrderingCollection, "ordering"},
		"order of no source":    {Content{Filter: &catalog.QueryDefinition{LibraryIDs: []int{f.folderID}}}, RuleOrderingCollection, "ordering"},
	} {
		err := f.repo.CheckContentReferences(ctx, tc.content, tc.ordering)
		if refused, ok := errors.AsType[*FieldError](err); !ok || refused.Field != tc.field {
			t.Errorf("%s: %v, want a refusal at %s", name, err, tc.field)
		}
	}
	ok := Content{Sources: ContentSources{LibraryCollectionIDs: []string{manual}}, Filter: &catalog.QueryDefinition{LibraryIDs: []int{f.folderID}}}
	if err := f.repo.CheckContentReferences(ctx, ok, RuleOrderingCollection); err != nil {
		t.Errorf("one manual collection in its own order: %v", err)
	}
}

// TestStoredSelectorsKeepTheirLineupDB pins that a channel whose rule was
// stored before sources and filter plays what it played: every stored
// selector shape is read as the selector it is, gives the files it gave, and
// gives the same timeline as the same rule written in the new shape, so
// neither reading the old shape nor an editor saving it in the new one
// changes a lineup. It also pins that the order once named "aired" is the
// one oldest_first names.
func TestStoredSelectorsKeepTheirLineupDB(t *testing.T) {
	f := newContentFixture(t)
	ctx := context.Background()
	manual := f.collection(t, "manual", "manual", "drama-85", "horror-05", "show-comedy", "show-drama")
	show := f.prefix + "show-drama"
	now := time.Now().UTC().Truncate(time.Second)
	for name, stored := range map[string]string{
		"library":                  fmt.Sprintf(`{"library_ids": [%d]}`, f.folderID),
		"genres":                   fmt.Sprintf(`{"genres": [%q, %q]}`, f.genre("Drama"), f.genre("Horror")),
		"genre in a library":       fmt.Sprintf(`{"library_ids": [%d], "genres": [%q]}`, f.folderID, f.genre("Comedy")),
		"series":                   fmt.Sprintf(`{"series_id": %q}`, show),
		"collection":               fmt.Sprintf(`{"library_collection_id": %q}`, manual),
		"series in a collection":   fmt.Sprintf(`{"series_id": %q, "library_collection_id": %q}`, show, manual),
		"collection, genre":        fmt.Sprintf(`{"library_collection_id": %q, "genres": [%q]}`, manual, f.genre("Drama")),
		"series outside the genre": fmt.Sprintf(`{"series_id": %q, "genres": [%q]}`, show, f.genre("Horror")),
	} {
		read, err := ParseRuleContent(json.RawMessage(stored))
		if err != nil || read.Legacy == nil {
			t.Fatalf("%s: read as %+v, %v; want the stored selector", name, read, err)
		}
		old, _, err := f.source.Candidates(ctx, f.pool, CandidateQuery{Rule: read})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if name != "series outside the genre" && len(old) == 0 {
			t.Fatalf("%s: plays nothing; the comparison proves nothing", name)
		}
		converted, err := ParseRuleContent(MarshalContent(read.Content))
		if err != nil || converted.Legacy != nil {
			t.Fatalf("%s: the selector as content reads as %+v, %v", name, converted, err)
		}
		fresh, _, err := f.source.Candidates(ctx, f.pool, CandidateQuery{Rule: converted})
		if err != nil {
			t.Fatalf("%s: as content: %v", name, err)
		}
		for _, ordering := range RuleOrderings[:5] {
			rule := Rule{Ordering: ordering, Seed: 11, AnchorAt: now.Add(-72 * time.Hour)}
			was, _ := Rebuild(rule, slices.Clone(old), nil, now, WindowAt(now))
			is, _ := Rebuild(rule, slices.Clone(fresh), nil, now, WindowAt(now))
			if !equalTimelines(was, is) {
				t.Errorf("%s, %s: the selector written as content gives another timeline (%d and %d slots)", name, ordering, len(was), len(is))
			}
		}
	}
	// A stored selector that names a smart collection reads the
	// collection's stored members, of which it has none: it has always
	// played nothing and still does. Only saved again as sources does it
	// play what the smart collection matches.
	smart := f.collection(t, "smart", "smart")
	definition, _ := json.Marshal(catalog.QueryDefinition{MediaScope: "movie", Match: "all", LibraryIDs: []int{f.folderID},
		Groups: []catalog.QueryGroup{{Match: "all", Rules: []catalog.QueryRule{{Field: "genre", Op: "is", Value: f.genre("Drama")}}}}})
	f.exec(t, `UPDATE library_collections SET query_definition = $2 WHERE id = $1`, smart, definition)
	onSmart, err := ParseRuleContent(json.RawMessage(fmt.Sprintf(`{"library_collection_id": %q}`, smart)))
	if err != nil {
		t.Fatal(err)
	}
	if stored, _, err := f.source.Candidates(ctx, f.pool, CandidateQuery{Rule: onSmart}); err != nil || len(stored) != 0 {
		t.Errorf("a stored selector on a smart collection plays %d files, %v; want none, as before", len(stored), err)
	}
	if resaved, _, err := f.source.Candidates(ctx, f.pool, CandidateQuery{Rule: RuleContent{Content: onSmart.Content}}); err != nil || len(resaved) != 2 {
		t.Errorf("the same rule saved as sources plays %d files, %v; want the collection's two movies", len(resaved), err)
	}

	rule := Rule{Seed: 3, AnchorAt: now.Add(-time.Hour)}
	all, _, _ := f.source.Candidates(ctx, f.pool, storedQuery(Selector{LibraryIDs: []int{f.folderID}}))
	rule.Ordering, _ = ParseRuleOrdering("aired")
	aired, _ := Rebuild(rule, slices.Clone(all), nil, now, WindowAt(now))
	rule.Ordering = RuleOrderingOldest
	if oldest, _ := Rebuild(rule, slices.Clone(all), nil, now, WindowAt(now)); len(aired) == 0 || !equalTimelines(aired, oldest) {
		t.Error(`the order stored as "aired" is not the one oldest_first gives`)
	}
}

// TestChannelFollowsCollectionSyncDB pins that a channel which takes its
// titles from a library collection synced from a list is rebuilt after a
// sync changed the list, once, whichever shape its rule is stored in; and
// that a channel of another collection, and a disabled one, are left alone.
func TestChannelFollowsCollectionSyncDB(t *testing.T) {
	f := newContentFixture(t)
	ctx := context.Background()
	synced := f.collection(t, "synced", "mdblist", "drama-85")
	other := f.collection(t, "other", "mdblist", "comedy-99")
	stored := func(collection string) string {
		content, _ := NormalizeContent(Content{Sources: ContentSources{LibraryCollectionIDs: []string{collection}}})
		return string(MarshalContent(content))
	}
	follows := f.addChannel(t, "follows", true, stored(synced))
	legacy := f.addChannel(t, "legacy", true, fmt.Sprintf(`{"library_collection_id": %q}`, synced))
	elsewhere := f.addChannel(t, "elsewhere", true, stored(other))
	off := f.addChannel(t, "off", false, stored(synced))
	plays := func(channel string) []int {
		var ids []int
		for _, slot := range f.channelSlots(t, channel) {
			if slot.StartAt.After(time.Now()) && !slices.Contains(ids, *slot.FileID) {
				ids = append(ids, *slot.FileID)
			}
		}
		slices.Sort(ids)
		return ids
	}
	for _, channel := range []string{follows, legacy, elsewhere, off} {
		if _, err := f.materializer.Materialize(ctx, channel, time.Now()); err != nil {
			t.Fatalf("build: %v", err)
		}
	}
	if got, want := plays(follows), []int{f.movies["drama-85"]}; !slices.Equal(got, want) {
		t.Fatalf("before the sync the channel plays %v, want %v", got, want)
	}
	if changed, err := f.materializer.RebuildAfterCollectionSync(ctx); err != nil || len(changed) != 0 {
		t.Fatalf("with no sync since the build: rebuilt %v, %v", changed, err)
	}

	// The list changed and a sync stored it, as RecordSyncRun does: the
	// sync's time is the syncing server's clock, here an hour behind this
	// one, and the row's own time is the database's.
	f.setMembers(t, synced, "horror-05", "show-comedy")
	f.exec(t, `UPDATE library_collections SET last_sync_at = now() - interval '1 hour', last_sync_status = 'success', updated_at = now() WHERE id = $1`, synced)
	changed, err := f.materializer.RebuildAfterCollectionSync(ctx)
	slices.Sort(changed)
	if want := []string{follows, legacy}; err != nil || !slices.Equal(changed, slices.Sorted(slices.Values(want))) {
		t.Fatalf("after the sync: rebuilt %v, %v; want %v", changed, err, want)
	}
	want := f.want("horror-05", "show-comedy")
	for name, channel := range map[string]string{"content": follows, "stored selector": legacy} {
		if got := plays(channel); !slices.Equal(got, want) {
			t.Errorf("after the sync the %s channel plays %v, want %v", name, got, want)
		}
	}
	if got, want := plays(elsewhere), []int{f.movies["comedy-99"]}; !slices.Equal(got, want) {
		t.Errorf("a channel of another collection plays %v, want %v", got, want)
	}
	if got, want := plays(off), []int{f.movies["drama-85"]}; !slices.Equal(got, want) {
		t.Errorf("a disabled channel was rebuilt: it plays %v, want %v", got, want)
	}
}

// TestPreviewCountsPastTheBoundDB pins what a preview says of a rule that
// selects more than a channel schedules from: the files it would play, that
// the rest are left out, and how many titles the rule selects in all.
func TestPreviewCountsPastTheBoundDB(t *testing.T) {
	f := newContentFixture(t)
	source := NewCatalogCandidates(catalog.NewBrowseRepository(f.pool), f.pool)
	source.limit = 3
	materializer := NewMaterializer(f.repo, source, nil)
	content, _ := NormalizeContent(Content{Filter: &catalog.QueryDefinition{LibraryIDs: []int{f.folderID}}})
	rule := Rule{Selector: MarshalContent(content), Ordering: RuleOrderingAdded, AnchorAt: time.Now()}
	preview, err := materializer.Preview(context.Background(), rule, time.Now(), PreviewOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !preview.Truncated || preview.Candidates != 3 || !preview.TotalCounted || preview.TotalMovies != 4 || preview.TotalSeries != 2 {
		t.Fatalf("preview = %d files, truncated %t, total counted %t: %d movies, %d series; want 3 files of 4 movies and 2 series",
			preview.Candidates, preview.Truncated, preview.TotalCounted, preview.TotalMovies, preview.TotalSeries)
	}
	source.limit = maxCandidates
	if whole, err := materializer.Preview(context.Background(), rule, time.Now(), PreviewOptions{}); err != nil || whole.Truncated || whole.TotalCounted || whole.Candidates != 8 {
		t.Fatalf("a preview within the bound = %d files, truncated %t, total counted %t, %v", whole.Candidates, whole.Truncated, whole.TotalCounted, err)
	}
}

// TestPreviewCountsSlotsAbove1080pDB pins that a preview counts every slot a
// profile limited to 1080p would see empty: those built from a title's older
// 4K file though it has a smaller one, merged into a block or not, and none
// of a title with only the smaller one.
func TestPreviewCountsSlotsAbove1080pDB(t *testing.T) {
	f := newContentFixture(t)
	ctx := context.Background()
	version := func(item, resolution string) int {
		id := f.addFile(t, fileSeed{Item: item, Folder: f.folderID, Minutes: 90})
		f.exec(t, `UPDATE media_files SET resolution = $2 WHERE id = $1`, id, resolution)
		return id
	}
	both := f.addItem(t, "both", "movie", "Both", f.genre("Both"), f.folderID)
	single := f.addItem(t, "single", "movie", "Single", f.genre("Single"), f.folderID)
	uhd, hd, control := version(both, "2160p"), version(both, "1080p"), version(single, "1080p")
	standard := catalog.AccessFilter{MaxPlaybackQuality: "1080p"}
	for _, test := range []struct {
		name    string
		genres  []string
		choice  VersionChoice
		minimum time.Duration
		files   []int
		hidden  bool
	}{
		{"multi-version title and control", []string{"Both", "Single"}, VersionsAny, 0, []int{uhd, control}, true},
		{"the same in blocks", []string{"Both", "Single"}, VersionsAny, 2 * time.Hour, nil, true},
		{"skip 4K-only", []string{"Both", "Single"}, VersionsSkip4KOnly, 0, []int{hd, control}, false},
		{"control alone", []string{"Single"}, VersionsAny, 0, []int{control}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			filter := filterOf(ScopeBoth)
			filter.Groups[0].Match = "any"
			for _, name := range test.genres {
				filter.Groups[0].Rules = append(filter.Groups[0].Rules, catalog.QueryRule{Field: "genre", Op: "is", Value: f.genre(name)})
			}
			content, err := NormalizeContent(Content{Versions: test.choice, Filter: filter})
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			rule := Rule{Selector: MarshalContent(content), Ordering: RuleOrderingAdded, AnchorAt: now}
			preview, err := f.materializer.Preview(ctx, rule, now, PreviewOptions{GuideMinimum: test.minimum})
			if err != nil {
				t.Fatal(err)
			}
			// 24 hours of 90-minute movies in turn: half of the 16 are Both's.
			want := 0
			if test.hidden {
				want = 8
			}
			if preview.Above1080p != want {
				t.Errorf("above 1080p = %d, want %d", preview.Above1080p, want)
			}
			if test.files == nil {
				return
			}
			// The guide of a profile with that limit agrees, slot by slot.
			playable, err := f.repo.playableFileIDs(ctx, standard, test.files)
			if err != nil {
				t.Fatal(err)
			}
			empty := 0
			for _, entry := range preview.Entries {
				if !slices.Contains(test.files, entry.FileID) {
					t.Fatalf("plays file %d, want one of %v", entry.FileID, test.files)
				}
				if _, ok := playable[entry.FileID]; !ok {
					empty++
				}
			}
			if empty != want {
				t.Errorf("a 1080p profile's guide has %d empty slots, want %d", empty, want)
			}
		})
	}
}
