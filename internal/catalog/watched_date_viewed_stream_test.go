package catalog

import (
	"strings"
	"testing"
	"time"
)

// A plain watched-episode page sorted by date viewed streams plays and its
// count reads the history once as an array. A source already limited to
// candidates (search results, collection members, an access list) keeps the general plan and
// the per-row watched rule: the stream would read the whole history to find a
// few sparse candidates, and the array would be read for every one of them.
// A section's See All order only orders the scope, so its watched rule keeps
// the array; per row it would probe every catalog row in scope.
func TestDateViewedStreamSkipsCandidateSources(t *testing.T) {
	def := QueryDefinition{
		MediaScope: detailTypeEpisode,
		Match:      "all",
		Groups:     []QueryGroup{{Match: "all", Rules: []QueryRule{{Field: displayFilterFieldWatched, Op: queryOpIs, Value: true}}}},
		Sort:       QuerySort{Field: querySortDateViewed, Order: "desc"},
	}
	access := AccessFilter{UserID: 1, ProfileID: "profile"}
	sectionExecutor := func(sort string) *QueryExecutor {
		def := def
		executor, err := sectionOrderExecutor(nil, &def, time.Now(), sort, "desc")
		if err != nil {
			t.Fatal(err)
		}
		return executor
	}
	for _, tc := range []struct {
		name     string
		executor *QueryExecutor
		allowed  []string
		streams  bool
		array    bool
	}{
		{name: "catalog", executor: &QueryExecutor{}, streams: true, array: true},
		{name: "allowed content", executor: &QueryExecutor{}, allowed: []string{"a"}},
		{name: "search candidates", executor: &QueryExecutor{SourceWhere: "mi.content_id IN (SELECT unnest($1::text[]))", SourceArgs: []any{[]string{"a"}}}},
		{name: "collection members", executor: &QueryExecutor{SourceWhere: cursorTruePredicate, SourceJoin: "JOIN library_collection_items lci ON lci.media_item_id = mi.content_id"}},
		{name: "section order", executor: sectionExecutor(defaultSortField), array: true},
		{name: "section random order", executor: sectionExecutor(querySortRandom), array: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			access := access
			access.AllowedContentIDs = tc.allowed
			plan, err := tc.executor.buildPreviewPagePlan(def, access, 20, 0)
			if err != nil {
				t.Fatal(err)
			}
			if plan.streamsDateViewed != tc.streams {
				t.Fatalf("streamsDateViewed = %v, want %v", plan.streamsDateViewed, tc.streams)
			}
			if got := strings.Contains(plan.fromClausePaged, dateViewedStreamAlias); got != tc.streams {
				t.Fatalf("page reads the play stream = %v, want %v:\n%s", got, tc.streams, plan.fromClausePaged)
			}
			if got := strings.Contains(plan.countWhere(), "ANY(ARRAY("); got != tc.array {
				t.Fatalf("count reads the history as an array = %v, want %v:\n%s", got, tc.array, plan.countWhere())
			}
		})
	}
}

// Only a page whose one rule is watched is true streams. Any other rule keeps
// the general plan: a rule that matches few of the profile's plays would make
// the stream read most of the history before a page fills. A library is not a
// rule, so the common request, a client's watched episodes in its TV library
// with the rule alone in an "any" group, still streams.
func TestDateViewedStreamOnlyWhenWatchedIsTheOnlyRule(t *testing.T) {
	watched := QueryRule{Field: displayFilterFieldWatched, Op: queryOpIs, Value: true}
	group := func(match string, rules ...QueryRule) QueryGroup { return QueryGroup{Match: match, Rules: rules} }
	access := AccessFilter{UserID: 1, ProfileID: "profile"}
	for _, tc := range []struct {
		name    string
		library []int
		groups  []QueryGroup
		streams bool
	}{
		{name: "watched alone", groups: []QueryGroup{group("all", watched)}, streams: true},
		{name: "watched alone in an any group, one library", library: []int{1}, groups: []QueryGroup{group("any", watched)}, streams: true},
		{name: "watched beside an empty group", groups: []QueryGroup{group("all", watched), group("all")}, streams: true},
		{name: "one show", groups: []QueryGroup{group("all", watched, QueryRule{Field: ruleFieldShowTitle, Op: queryOpIs, Value: "Show"})}},
		{name: "genre in its own group", groups: []QueryGroup{group("all", QueryRule{Field: "genre", Op: "contains", Value: "Drama"}), group("any", watched)}},
		{name: "year", library: []int{1}, groups: []QueryGroup{group("all", QueryRule{Field: "year", Op: "gte", Value: 2000}), group("all", watched)}},
		{name: "watched twice", groups: []QueryGroup{group("all", watched, watched)}},
		{name: "unwatched", groups: []QueryGroup{group("all", QueryRule{Field: displayFilterFieldWatched, Op: queryOpIs, Value: false})}},
		{name: "no rules"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			def := QueryDefinition{
				LibraryIDs: tc.library,
				MediaScope: detailTypeEpisode,
				Match:      "all",
				Groups:     tc.groups,
				Sort:       QuerySort{Field: querySortDateViewed, Order: "desc"},
			}
			plan, err := (&QueryExecutor{}).buildPreviewPagePlan(def, access, 20, 0)
			if err != nil {
				t.Fatal(err)
			}
			if plan.streamsDateViewed != tc.streams {
				t.Fatalf("streamsDateViewed = %v, want %v", plan.streamsDateViewed, tc.streams)
			}
		})
	}
}
