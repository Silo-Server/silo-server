package catalog

import (
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func TestQueryCursorTitleSeekIsIndexBounded(t *testing.T) {
	const key = "LOWER(COALESCE(NULLIF(BTRIM(mi.sort_title), ''), mi.title))"
	after := &QueryCursor{Keys: []QueryCursorValue{{Kind: cursorKindText, Value: new("m")}, {Kind: cursorKindText, Value: new("movie-1")}}}
	for _, tc := range []struct{ order, bound string }{{"asc", key + " >= $3::text AND "}, {"desc", key + " <= $3::text AND "}} {
		t.Run(tc.order, func(t *testing.T) {
			plan, err := (&QueryExecutor{}).buildPreviewPagePlan(QueryDefinition{Sort: QuerySort{Field: "title", Order: tc.order}}, AccessFilter{}, 60, 0)
			if err != nil {
				t.Fatal(err)
			}
			seek, args, err := cursorSeekSQL(plan.cursorTerms, after, 3)
			if err != nil {
				t.Fatal(err)
			}
			// The bound lets PostgreSQL start idx_media_items_sort_key at the
			// cursor; the arms keep the exact tuple order. Neither title nor
			// content_id can be NULL on media_items, so no NULL arms remain.
			if !strings.HasPrefix(seek, "("+tc.bound) || strings.Contains(seek, "IS NULL") {
				t.Fatalf("seek = %s", seek)
			}
			if !reflect.DeepEqual(args, []any{"m", "movie-1"}) {
				t.Fatalf("args = %#v", args)
			}
		})
	}

	// Episode titles may be NULL, so the derived relation keeps the NULL arms
	// and gets no bound.
	plan, err := (&QueryExecutor{Scope: "episode"}).buildPreviewPagePlan(QueryDefinition{MediaScope: "episode", Sort: QuerySort{Field: "title", Order: "asc"}}, AccessFilter{}, 60, 0)
	if err != nil {
		t.Fatal(err)
	}
	seek, _, err := cursorSeekSQL(plan.cursorTerms, after, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(seek, "(((mi.sort_key > $1::text OR mi.sort_key IS NULL))") {
		t.Fatalf("episode seek = %s", seek)
	}
}

// TestQueryCursorAddedAtPagesEachType pins when a page of several types sorted
// by date added reads each type through its own (type, created_at) index and
// merges them, and that each type's arm binds that type even after the history
// CTE shifts the placeholders.
func TestQueryCursorAddedAtPagesEachType(t *testing.T) {
	typeArm := regexp.MustCompile(`mi\.type = \(\$(\d+)::text\[\]\)\[(\d+)\]`)
	added := QuerySort{Field: "added_at", Order: "desc"}
	watched := []QueryGroup{{Match: "all", Rules: []QueryRule{{Field: "last_watched", Op: "in_last", Value: "30d"}}}}
	collection := &QueryExecutor{}
	applyCollectionPositionOrder(collection, "JOIN collection_items cursor_membership ON cursor_membership.media_item_id = mi.content_id")
	for _, tc := range []struct {
		name     string
		executor *QueryExecutor
		def      QueryDefinition
		access   AccessFilter
		perType  bool
	}{
		{name: "several types", executor: &QueryExecutor{}, def: QueryDefinition{MediaScope: MediaScopeVideo, Sort: added}, perType: true},
		{name: "several types with history CTE", executor: &QueryExecutor{}, def: QueryDefinition{MediaScope: MediaScopeVideo, Match: "all", Groups: watched, Sort: added}, access: AccessFilter{UserID: 1, ProfileID: "profile"}, perType: true},
		{name: "grouped by work", executor: &QueryExecutor{GroupByWork: true}, def: QueryDefinition{MediaScope: MediaScopeVideo, Sort: added}},
		{name: "source order", executor: collection, def: QueryDefinition{MediaScope: MediaScopeVideo, Sort: added}},
		{name: "library-scoped date added", executor: &QueryExecutor{}, def: QueryDefinition{MediaScope: MediaScopeVideo, LibraryIDs: []int{7}, Sort: added}},
		{name: "one type", executor: &QueryExecutor{}, def: QueryDefinition{MediaScope: "movie", Sort: added}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := tc.executor.buildPreviewPagePlan(tc.def, tc.access, 40, 0)
			if err != nil {
				t.Fatal(err)
			}
			sql, args, err := plan.cursorSQL(nil)
			if err != nil {
				t.Fatal(err)
			}
			arms := typeArm.FindAllStringSubmatch(sql, -1)
			if !tc.perType {
				if len(arms) > 0 {
					t.Fatalf("page reads each type separately:\n%s", sql)
				}
				return
			}
			types := MediaScopeItemTypes(tc.def.MediaScope)
			if len(arms) != len(types) {
				t.Fatalf("page has %d type arms, want %d:\n%s", len(arms), len(types), sql)
			}
			for i, arm := range arms {
				param, _ := strconv.Atoi(arm[1])
				if param < 1 || param > len(args) || !reflect.DeepEqual(args[param-1], types) || arm[2] != strconv.Itoa(i+1) {
					t.Fatalf("arm %d tests element %s of $%s, want element %d of the bound types %v; args = %#v", i, arm[2], arm[1], i+1, types, args)
				}
			}
		})
	}
}
