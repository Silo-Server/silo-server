package recommendations

import (
	"context"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// fakeReaderRepo serves the Reader's reads from memory. Every item is
// accessible unless listed in hidden, its type in types is not one of
// recommendableMediaTypes or, when the filter names allowed libraries, its
// library in libraries is not one of them.
type fakeReaderRepo struct {
	meta     *TasteProfileMeta
	clusters []TasteCluster
	// personal holds the profile's cached rows by rec type and source item,
	// global the global rows by rec type.
	personal  map[string][]ScoredItem
	global    map[string][]ScoredItem
	hidden    map[string]struct{}
	checked   int // number of candidates checked for access
	libraries map[string]int
	// types holds item media types; an item missing from it is a movie.
	types map[string]string
	// genres holds the cached genre samplers by genre.
	genres map[string][]ScoredItem
	// defaults holds the live default rows by kind, best first;
	// defaultCalls records each read of one.
	defaults     map[string][]ScoredItem
	defaultCalls []defaultRowCall
	// rated holds the titles the profile rated.
	rated []string
}

func (f *fakeReaderRepo) ListRatedItemIDs(context.Context, int, string) ([]string, error) {
	return f.rated, nil
}

type defaultRowCall struct {
	kind    string
	exclude []string
	limit   int
}

func (f *fakeReaderRepo) GetTasteProfileMeta(context.Context, int, string) (*TasteProfileMeta, error) {
	return f.meta, nil
}

func (f *fakeReaderRepo) GetTasteClusterMeta(context.Context, int, string) ([]TasteCluster, error) {
	return f.clusters, nil
}

func (f *fakeReaderRepo) GetRecommendationCache(_ context.Context, userID int, _, recType, sourceItemID string) ([]ScoredItem, error) {
	if userID == GlobalCacheUserID {
		return f.global[recType], nil
	}
	return f.personal[recType+"|"+sourceItemID], nil
}

func (f *fakeReaderRepo) ListRecommendationCache(ctx context.Context, userID int, profileID string, recTypes []string) (map[string][]ScoredItem, error) {
	cached := map[string][]ScoredItem{}
	for _, recType := range recTypes {
		if items, _ := f.GetRecommendationCache(ctx, userID, profileID, recType, ""); items != nil {
			cached[recType] = items
		}
	}
	return cached, nil
}

func (f *fakeReaderRepo) ListCachedGenreSamplers(context.Context) (map[string][]ScoredItem, error) {
	return f.genres, nil
}

func (f *fakeReaderRepo) TopGenre(context.Context) (string, error) {
	return "", nil
}

func (f *fakeReaderRepo) FilterRecommendableItemIDs(_ context.Context, itemIDs []string, filter catalog.AccessFilter) (map[string]struct{}, error) {
	f.checked += len(itemIDs)
	accessible := make(map[string]struct{}, len(itemIDs))
	for _, id := range itemIDs {
		if _, hidden := f.hidden[id]; hidden {
			continue
		}
		if mediaType, ok := f.types[id]; ok && !slices.Contains(recommendableMediaTypes, mediaType) {
			continue
		}
		if filter.AllowedLibraryIDs != nil && !slices.Contains(filter.AllowedLibraryIDs, f.libraries[id]) {
			continue
		}
		accessible[id] = struct{}{}
	}
	return accessible, nil
}

// ListDefaultRowItems serves a default row as the query does: the accessible
// items not in exclude, at most limit of them.
func (f *fakeReaderRepo) ListDefaultRowItems(ctx context.Context, filter catalog.AccessFilter, kind string, exclude []string, limit int) ([]ScoredItem, error) {
	f.defaultCalls = append(f.defaultCalls, defaultRowCall{kind: kind, exclude: slices.Sorted(slices.Values(exclude)), limit: limit})
	var ids []string
	for _, item := range f.defaults[kind] {
		ids = append(ids, item.MediaItemID)
	}
	accessible, _ := f.FilterRecommendableItemIDs(ctx, ids, filter)
	items := []ScoredItem{}
	for _, item := range f.defaults[kind] {
		if _, ok := accessible[item.MediaItemID]; ok && !slices.Contains(exclude, item.MediaItemID) && len(items) < limit {
			items = append(items, item)
		}
	}
	return items, nil
}

func rowLabels(rows []ForYouRow) []string {
	labels := make([]string, len(rows))
	for i, row := range rows {
		labels[i] = row.Label
	}
	return labels
}

// A profile with no positive title, or no taste profile, is served the
// global rows only, even while personal rows from an earlier taste profile
// are still cached; positive titles bring the personal rows in by level. A
// profile seeded with three picks is level 2 and opens on its own row.
func TestForYouPageServesGlobalRowsOnlyWithoutPositiveSignals(t *testing.T) {
	const (
		forYou  = "For You"
		drama   = "Because you enjoy Drama"
		popular = "Popular on This Server"
		recent  = "Recently Added"
	)
	counts := func(kv ...any) *TasteProfileMeta {
		m := map[string]int{}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1].(int)
		}
		return &TasteProfileMeta{SignalCounts: m}
	}
	for _, tc := range []struct {
		name string
		meta *TasteProfileMeta
		want []string
	}{
		{"no taste profile", nil, []string{popular, recent}},
		{"cleared taste vector", counts(signalCountPositiveTitles, 0), []string{popular, recent}},
		{"only negative signals", counts("watch_low", 1, "rated_low", 2, signalCountPositiveTitles, 0), []string{popular, recent}},
		{"watchlist only", counts("watchlist", 3, signalCountPositiveTitles, 0), []string{popular, recent}},
		{"one positive title", counts("favorited", 1, "watch_low", 4, signalCountPositiveTitles, 1), []string{popular, recent, forYou}},
		{"one title rated, favorited and finished", counts("rated_5", 1, "favorited", 1, "watch_high", 1, signalCountPositiveTitles, 1), []string{popular, recent, forYou}},
		{"three taste-seed picks", counts("favorited", 3, signalCountPositiveTitles, 3), []string{forYou, popular, drama, recent}},
		{"nine titles", counts("watch_high", 9, signalCountPositiveTitles, 9), []string{forYou, popular, drama, recent}},
		{"fully personalized", counts("watch_high", 12, signalCountPositiveTitles, ColdStartFullPersonalized), []string{forYou, drama, popular, recent}},
		{"legacy row with one positive signal", counts("favorited", 1, "watch_low", 4), []string{popular, recent, forYou}},
		{"legacy row past the top threshold", counts("watch_high", ColdStartFullPersonalized), []string{forYou, drama, popular, recent}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &fakeReaderRepo{
				meta:     tc.meta,
				clusters: []TasteCluster{{ClusterIdx: 0, Label: "Drama"}},
				personal: map[string][]ScoredItem{
					RecTypeForYouMain + "|":                {{MediaItemID: "personal-main"}},
					RecTypeForYouClusterPrefix + "0" + "|": {{MediaItemID: "personal-drama", Reason: clusterTitle("Drama")}},
				},
				global: map[string][]ScoredItem{
					RecTypePopular:       {{MediaItemID: "popular"}},
					RecTypeRecentlyAdded: {{MediaItemID: "recent"}},
				},
			}
			r := &Reader{repo: repo, signals: NewSignalReader(&fakeSignalRepo{}, nil)}
			rows, err := r.getForYouPageRows(t.Context(), 7, "p1", catalog.AccessFilter{})
			if err != nil {
				t.Fatal(err)
			}
			if got := rowLabels(rows); !slices.Equal(got, tc.want) {
				t.Fatalf("rows = %v, want %v", got, tc.want)
			}
			repo.checked = 0
			main, err := r.GetForYouMain(t.Context(), 7, "p1", 20, catalog.AccessFilter{})
			if err != nil || main == nil || main.Label != tc.want[0] {
				t.Fatalf("main row = %+v, %v; want %q", main, err, tc.want[0])
			}
			if tc.want[0] == forYou {
				if repo.checked != 1 {
					t.Errorf("checked %d candidates, want just the main row's one title", repo.checked)
				}
				repo.hidden = map[string]struct{}{"personal-main": {}}
				next, err := r.SectionForYouMain(t.Context(), 7, "p1", catalog.AccessFilter{})
				if err != nil || next == nil || next.Label != tc.want[1] {
					t.Fatalf("main row after filtering = %+v, %v; want %q", next, err, tc.want[1])
				}
			}
		})
	}
}

// With recommendations disabled a fully personalized profile is served the
// global rows only, though its personal rows are still cached, and no
// personal row is read for a section or Discover.
func TestDisabledRecommendationsServeNoPersonalRows(t *testing.T) {
	repo := &fakeReaderRepo{
		meta:     &TasteProfileMeta{SignalCounts: map[string]int{"watch_high": 12, signalCountPositiveTitles: ColdStartFullPersonalized}},
		clusters: []TasteCluster{{ClusterIdx: 0, Label: "Drama", DominantGenres: []string{"Drama"}}},
		personal: map[string][]ScoredItem{
			RecTypeForYouMain + "|":                {{MediaItemID: "personal-main"}},
			RecTypeForYouClusterPrefix + "0" + "|": {{MediaItemID: "personal-drama", Reason: clusterTitle("Drama")}},
			RecTypeSimilarUsersLiked + "|":         {{MediaItemID: "peer-pick"}},
		},
		global: map[string][]ScoredItem{
			// Popular scores an account count, at least one.
			RecTypePopular:                      {{MediaItemID: "popular", Score: 1}},
			RecTypeRecentlyAdded:                {{MediaItemID: "recent"}},
			RecTypeGenreSamplerPrefix + "Drama": {{MediaItemID: "top-drama"}},
		},
		defaults: map[string][]ScoredItem{RecTypeRecentlyAdded: {{MediaItemID: "recent"}}},
		genres:   map[string][]ScoredItem{"Drama": {{MediaItemID: "top-drama"}}},
	}
	r := (&Reader{repo: repo, signals: NewSignalReader(&fakeSignalRepo{}, nil)}).WithPersonalRows(false)
	ctx := t.Context()

	rows, err := r.getForYouPageRows(ctx, 7, "p1", catalog.AccessFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if got := rowLabels(rows); !slices.Equal(got, []string{"Popular on This Server", "Recently Added"}) {
		t.Fatalf("rows = %v, want the global rows only", got)
	}
	if items, err := r.GetSimilarUsersLiked(ctx, 7, "p1", 20, catalog.AccessFilter{}); err != nil || len(items) != 0 {
		t.Fatalf("similar users = %v, %v; want none", items, err)
	}
	if items, anchor, err := r.SectionBecauseYouWatched(ctx, 7, "p1", "", nil, catalog.AccessFilter{}); err != nil || len(items) != 0 || anchor != "" {
		t.Fatalf("because you watched = %v %q, %v; want none", items, anchor, err)
	}
	if row, err := r.SectionTasteMatchRow(ctx, 7, "p1", "Drama", catalog.AccessFilter{}); err != nil || row == nil || row.Type != genreSamplerRowType {
		t.Fatalf("taste match = %+v, %v; want the global genre row", row, err)
	}
	if row, err := r.loadSectionRow(ctx, 7, "p1", SectionKindForYouMain, ""); err != nil || row != nil {
		t.Fatalf("for you section = %+v, %v; want none", row, err)
	}
	discover, err := r.GetDiscoverRows(ctx, 7, "p1", ServedRowSize, catalog.AccessFilter{})
	if err != nil || !slices.Contains(rowLabels(discover), genreRowLabel("Drama")) {
		t.Fatalf("discover = %v, %v; want the Drama genre row, not left out for the cached Drama taste", rowLabels(discover), err)
	}
	tonight, err := r.GetWatchTonight(ctx, 7, "p1", 20, catalog.AccessFilter{})
	if err != nil || !tonight.IsCold || !slices.Equal(scoredIDs(tonight.Items), []string{"popular", "recent"}) {
		t.Fatalf("watch tonight = %+v, %v; want the cold-start rows only", tonight, err)
	}
}

// With twice as many movies as series, movie two ties series one. An
// unchecked series that loses on rating could be watched. Dropping it
// could bring a higher-rated series into the same slot and displace movie two.
func TestDiscoverChecksTheWholeTypeRankTie(t *testing.T) {
	repo := &fakeReaderRepo{defaults: map[string][]ScoredItem{
		RecTypeTopRated: {
			{MediaItemID: "movie-1", Score: 8.5},
			{MediaItemID: "movie-2", Score: 8},
			{MediaItemID: "series-1", Score: 7.1},
			{MediaItemID: "series-2", Score: 9.1},
		},
	}}
	read := (&Reader{repo: repo}).newRowRead(7, "p1", catalog.AccessFilter{})
	_, complete, err := read.rerankDefaults(t.Context(), 2, []string{"movie-1", "movie-2"}, nil)
	if err != nil || complete {
		t.Fatalf("accepted an unchecked tie at the cutoff: complete=%v, err=%v", complete, err)
	}
}
