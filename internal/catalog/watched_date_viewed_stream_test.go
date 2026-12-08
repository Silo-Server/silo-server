package catalog

import (
	"strings"
	"testing"
)

// A plain watched-episode page sorted by date viewed streams plays and its
// count reads the history once as an array. A source already limited to
// candidates (search results, collection members, an access list) keeps the general plan and
// the per-row watched rule: the stream would read the whole history to find a
// few sparse candidates, and the array would be read for every one of them.
func TestDateViewedStreamSkipsCandidateSources(t *testing.T) {
	def := QueryDefinition{
		MediaScope: detailTypeEpisode,
		Match:      queryMatchAll,
		Groups:     []QueryGroup{{Match: queryMatchAll, Rules: []QueryRule{{Field: displayFilterFieldWatched, Op: queryOpIs, Value: true}}}},
		Sort:       QuerySort{Field: querySortDateViewed, Order: "desc"},
	}
	access := AccessFilter{UserID: 1, ProfileID: "profile"}
	for _, tc := range []struct {
		name     string
		executor *QueryExecutor
		allowed  []string
		streams  bool
	}{
		{name: "catalog", executor: &QueryExecutor{}, streams: true},
		{name: "allowed content", executor: &QueryExecutor{}, allowed: []string{"a"}},
		{name: "search candidates", executor: &QueryExecutor{SourceWhere: "mi.content_id IN (SELECT unnest($1::text[]))", SourceArgs: []any{[]string{"a"}}}},
		{name: "collection members", executor: &QueryExecutor{SourceWhere: cursorTruePredicate, SourceJoin: "JOIN library_collection_items lci ON lci.media_item_id = mi.content_id"}},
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
			if got := strings.Contains(plan.countWhere(), "ANY(ARRAY("); got != tc.streams {
				t.Fatalf("count reads the history as an array = %v, want %v:\n%s", got, tc.streams, plan.countWhere())
			}
		})
	}
}
