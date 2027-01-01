package catalog

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// A cursor page of episodes sorted by date added in one library takes the
// shows-first form when every test reads the show, and the single form when one
// reads the episode. Counts, another sort and a two-library page keep the
// general SQL.
func TestEpisodeCursorPageFormByDateAddedInOneLibrary(t *testing.T) {
	executor := &QueryExecutor{Scope: "episode"}
	viewer := AccessFilter{DisabledLibraryIDs: []int{9}}
	genre := QueryRule{Field: "genre", Op: "is_not", Value: "Drama"}
	runtime := QueryRule{Field: "runtime", Op: "gt", Value: 30}
	def := func(sort string, libraries []int, rules ...QueryRule) QueryDefinition {
		d := QueryDefinition{MediaScope: "episode", LibraryIDs: libraries, Sort: QuerySort{Field: sort, Order: "desc"}}
		if len(rules) > 0 {
			d.Groups = []QueryGroup{{Match: "all", Rules: rules}}
		}
		return d
	}
	// The general SQL alone keeps the episode's own allowed-library test.
	form := func(executor *QueryExecutor, def QueryDefinition, access AccessFilter) string {
		t.Helper()
		plan, err := executor.buildPreviewPagePlan(def, access, 20, 0)
		if err != nil {
			t.Fatal(err)
		}
		sql, _, err := plan.cursorSQL(nil)
		if err != nil {
			t.Fatal(err)
		}
		general := strings.Contains(sql, "el_scope_in")
		switch {
		case plan.shows != nil && !general && strings.HasPrefix(sql, "WITH shows AS"):
			return "shows-first"
		case plan.shows == nil && !general:
			return "single"
		case plan.shows == nil && general:
			return "general"
		}
		return "mixed up: " + sql
	}

	one := []int{5}
	allowList, prefix := viewer, viewer
	allowList.AllowedContentIDs = []string{"episode-1"}
	prefix.NamePrefix = "a"
	for _, tc := range []struct {
		name   string
		def    QueryDefinition
		access AccessFilter
		want   string
	}{
		{"no filter", def("added_at", one), viewer, "shows-first"},
		{"a show rule", def("added_at", one, genre), viewer, "shows-first"},
		{"an episode rule", def("added_at", one, runtime), viewer, "single"},
		{"an episode allow-list", def("added_at", one), allowList, "single"},
		{"a name prefix", def("added_at", one), prefix, "single"},
		{"another sort", def("year", one), viewer, "general"},
		{"two libraries", def("added_at", []int{5, 6}), viewer, "general"},
	} {
		if got := form(executor.forCursorPage(), tc.def, tc.access); got != tc.want {
			t.Errorf("%s: form = %s, want %s", tc.name, got, tc.want)
		}
	}
	count, err := executor.buildPreviewPagePlan(def("added_at", one), viewer, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if sql, _ := count.countSQL(); !strings.Contains(sql, "el_scope_in") {
		t.Errorf("the count must keep the general SQL:\n%s", sql)
	}
}

func TestEpisodeFileCursorPageAvoidsLibraryFileAggregate(t *testing.T) {
	executor := (&QueryExecutor{Scope: "episode"}).forCursorPage()
	for _, field := range []string{"bitrate", "resolution"} {
		def := QueryDefinition{MediaScope: "episode", LibraryIDs: []int{5}, Sort: QuerySort{Field: field, Order: "desc"}}
		for _, rules := range [][]QueryRule{nil, {{Field: "year", Op: "is", Value: 1949}}} {
			if rules != nil {
				def.Groups = []QueryGroup{{Match: "all", Rules: rules}}
			}
			plan, err := executor.buildPreviewPagePlan(def, AccessFilter{}, 60, 0)
			if err != nil {
				t.Fatal(err)
			}
			sql, _, err := plan.cursorSQL(nil)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(sql, "GROUP BY mf.episode_id") {
				t.Errorf("%s with %v aggregates the library's files before the page limit", field, rules)
			}
			// A disjunction makes the index discard every preceding row.
			// The range must include the title and ID even in the NULL tail.
			for _, value := range []*string{new("3"), nil} {
				seek, _, err := plan.seekAfter(&QueryCursor{Keys: []QueryCursorValue{
					{Kind: cursorKindNumber, Value: value},
					{Kind: cursorKindText, Value: new("pilot")},
					{Kind: cursorKindText, Value: new("episode-9")},
				}})
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(seek, "ece.sort_key, ece.episode_id) > (") {
					t.Errorf("%s continuation lacks a full tuple bound: %s", field, seek)
				}
			}
		}
	}
}

func TestEpisodeFileOrderErrorAfterParameterSubstitution(t *testing.T) {
	// The simple protocol sends the value instead of $1. PostgreSQL reports
	// the function's position in that longer statement.
	const query = "SELECT $1::int, public.episode_catalog_file_order(42, false)"
	pgErr := &pgconn.PgError{
		Code:     "42883",
		Position: int32(len("SELECT 123456789::int, ") + 1),
		Message:  "function public.episode_catalog_file_order(integer, boolean) does not exist",
	}
	if !episodeFileSchemaMissing(query, pgErr) {
		t.Fatal("missed the missing ordering function after parameter substitution")
	}
	// The shifted offset can also happen to point at the ordering call.
	pgErr.Position = int32(len("SELECT $1::int, ") + 1)
	for _, signature := range []string{"public.other_function(integer, boolean)", "public.episode_catalog_file_order(text, boolean)"} {
		pgErr.Message = "function " + signature + " does not exist"
		if episodeFileSchemaMissing(query, pgErr) {
			t.Fatalf("missing %s triggered the fallback", signature)
		}
	}
}

func TestBuildEpisodeCatalogEntryQueryWhereParenthesizesMatchAnyGroup(t *testing.T) {
	// Both episode preview paths append this expression to an AND-joined
	// whereParts list that already carries the library, content-rating, and
	// series-parent-guard constraints. A match-any group emits a top-level OR,
	// so the result must come back parenthesized — otherwise SQL precedence
	// detaches an OR arm from every one of those constraints.
	def := QueryDefinition{
		MediaScope: "episode",
		Match:      "all",
		Groups: []QueryGroup{{
			Match: "any",
			Rules: []QueryRule{
				{Field: "genre", Op: "contains", Value: "Action"},
				{Field: "genre", Op: "contains", Value: "Adventure"},
			},
		}},
	}.Normalize()

	where, args, nextArgIdx, ok, err := buildEpisodeCatalogEntryQueryWhere(def, 5)
	if err != nil {
		t.Fatalf("buildEpisodeCatalogEntryQueryWhere returned error: %v", err)
	}
	if !ok {
		t.Fatal("buildEpisodeCatalogEntryQueryWhere unexpectedly fell back")
	}
	want := "(ece.genres @> ARRAY[$5]::text[] OR ece.genres @> ARRAY[$6]::text[])"
	if where != want {
		t.Fatalf("WHERE = %q, want %q", where, want)
	}
	if nextArgIdx != 7 || len(args) != 2 {
		t.Fatalf("nextArgIdx = %d, len(args) = %d; want 7, 2", nextArgIdx, len(args))
	}
}
