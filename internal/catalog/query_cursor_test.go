package catalog

import (
	"reflect"
	"strings"
	"testing"
)

// The date-added sort already requires membership in the one accessible
// library. Repeating that test makes PostgreSQL underestimate the matching
// rows and sort the whole library. The separate count still needs the test.
func TestAddedCursorChecksLibraryOnce(t *testing.T) {
	executor := &QueryExecutor{}
	def := QueryDefinition{MediaScope: "series", LibraryIDs: []int{5, 6}, Sort: QuerySort{Field: "added_at", Order: "desc"}}
	access := AccessFilter{AllowedLibraryIDs: []int{5}}
	plan, err := executor.forCursorPage().buildPreviewPagePlan(def, access, 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	page, _, err := plan.cursorSQL(nil)
	if err != nil {
		t.Fatal(err)
	}
	count, _, err := executor.buildCountQuery(def, access)
	if err != nil {
		t.Fatal(err)
	}
	// A filter few titles match must keep its own test on the page. Without
	// it PostgreSQL walks the library by date looking for them.
	filtered := def
	filtered.Groups = []QueryGroup{{Match: "all", Rules: []QueryRule{{Field: "year", Op: "is", Value: 1995}}}}
	if plan, err = executor.forCursorPage().buildPreviewPagePlan(filtered, access, 100, 0); err != nil {
		t.Fatal(err)
	}
	filteredPage, _, err := plan.cursorSQL(nil)
	if err != nil {
		t.Fatal(err)
	}
	if checks := strings.Count(filteredPage, "media_item_libraries"); checks != 2 {
		t.Errorf("a page filtered by year names library membership %d times, want the sort join and the test", checks)
	}
	// The filter can first list candidate IDs for each arm of an OR.
	// The title arm has no sort join, so its filter must keep the test too.
	def.Match = "any"
	def.Groups = []QueryGroup{{Match: "any", Rules: []QueryRule{
		{Field: "audio_language", Op: "is", Value: "ja"},
		{Field: "country", Op: "is", Value: "JP"},
	}}}
	list, _, err := executor.forCursorPage().listMatchesSQL(def, access, false)
	if err != nil {
		t.Fatal(err)
	}
	for name, sql := range map[string]string{"page": page, "count": count, "title candidates": list} {
		if checks := strings.Count(sql, "media_item_libraries"); checks != 1 {
			t.Errorf("%s checks library membership %d times, want once", name, checks)
		}
	}
}

func TestQueryCursorSeekIsIndexBounded(t *testing.T) {
	const key = "LOWER(COALESCE(NULLIF(BTRIM(mi.sort_title), ''), mi.title))"
	titleAfter := &QueryCursor{Keys: []QueryCursorValue{{Kind: cursorKindText, Value: new("m")}, {Kind: cursorKindText, Value: new("movie-1")}}}
	// Date-added continuations carry the timestamp, the title key and the ID.
	addedAfter := &QueryCursor{Keys: []QueryCursorValue{
		{Kind: cursorKindTimestamp, Value: new("2026-01-02 00:00:00+00")},
		{Kind: cursorKindText, Value: new("m")},
		{Kind: cursorKindText, Value: new("movie-1")},
	}}
	episodes := func() *QueryExecutor { return &QueryExecutor{Scope: "episode"} }
	added := func(scope string, libraries []int, order string) QueryDefinition {
		return QueryDefinition{MediaScope: scope, LibraryIDs: libraries, Sort: QuerySort{Field: "added_at", Order: order}}
	}

	for _, tc := range []struct {
		name     string
		executor *QueryExecutor
		def      QueryDefinition
		after    *QueryCursor
		start    int
		// prefix is what the seek must start with. absent and present are
		// substrings the seek must not and must contain; empty skips the check.
		prefix, absent, present string
		// args, when set, is the exact argument list the seek binds.
		args []any
	}{
		// The bound lets PostgreSQL start idx_media_items_sort_key at the
		// cursor; the arms keep the exact tuple order. Neither title nor
		// content_id can be NULL on media_items, so no NULL arms remain.
		{
			name: "title asc", executor: &QueryExecutor{}, def: QueryDefinition{Sort: QuerySort{Field: "title", Order: "asc"}},
			after: titleAfter, start: 3, prefix: "(" + key + " >= $3::text AND ", absent: "IS NULL", args: []any{"m", "movie-1"},
		},
		{
			name: "title desc", executor: &QueryExecutor{}, def: QueryDefinition{Sort: QuerySort{Field: "title", Order: "desc"}},
			after: titleAfter, start: 3, prefix: "(" + key + " <= $3::text AND ", absent: "IS NULL", args: []any{"m", "movie-1"},
		},
		// Episode titles may be NULL, so the derived relation keeps the NULL
		// arms and gets no bound.
		{
			name: "episode title asc", executor: episodes(), def: QueryDefinition{MediaScope: "episode", Sort: QuerySort{Field: "title", Order: "asc"}},
			after: titleAfter, start: 1, prefix: "(((mi.sort_key > $1::text OR mi.sort_key IS NULL))",
		},
		// With one library the sort joins that library's membership row, whose
		// first_seen_at is NOT NULL, so the leading term gets a bound and no
		// NULL arm.
		{
			name: "episode added_at asc", executor: episodes(), def: added("episode", []int{7}, "asc"),
			after: addedAfter, start: 3, prefix: "(sort_added.first_seen_at >= $3::timestamptz AND ", absent: "sort_added.first_seen_at IS NULL",
		},
		{
			name: "episode added_at desc", executor: episodes(), def: added("episode", []int{7}, "desc"),
			after: addedAfter, start: 3, prefix: "(sort_added.first_seen_at <= $3::timestamptz AND ", absent: "sort_added.first_seen_at IS NULL",
		},
		{
			name: "item added_at asc", executor: &QueryExecutor{}, def: added("", []int{7}, "asc"),
			after: addedAfter, start: 3, prefix: "(sort_added.first_seen_at >= $3::timestamptz AND ", absent: "sort_added.first_seen_at IS NULL",
		},
		{
			name: "item added_at desc", executor: &QueryExecutor{}, def: added("", []int{7}, "desc"),
			after: addedAfter, start: 3, prefix: "(sort_added.first_seen_at <= $3::timestamptz AND ", absent: "sort_added.first_seen_at IS NULL",
		},
		// Several libraries sort by a LEFT JOINed MIN, which can be NULL: the
		// seek keeps its NULL arm and gets no bound.
		{
			name: "two libraries added_at asc", executor: &QueryExecutor{}, def: added("", []int{7, 8}, "asc"),
			after: addedAfter, start: 3, absent: "sort_added.added_at >= ", present: "sort_added.added_at IS NULL",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := tc.executor.buildPreviewPagePlan(tc.def, AccessFilter{}, 60, 0)
			if err != nil {
				t.Fatal(err)
			}
			seek, args, err := cursorSeekSQL(plan.cursorTerms, tc.after, tc.start)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(seek, tc.prefix) {
				t.Fatalf("seek = %s; want prefix %q", seek, tc.prefix)
			}
			if tc.absent != "" && strings.Contains(seek, tc.absent) {
				t.Fatalf("seek = %s; want no %q", seek, tc.absent)
			}
			if tc.present != "" && !strings.Contains(seek, tc.present) {
				t.Fatalf("seek = %s; want %q", seek, tc.present)
			}
			if tc.args != nil && !reflect.DeepEqual(args, tc.args) {
				t.Fatalf("args = %#v; want %#v", args, tc.args)
			}
		})
	}
}
