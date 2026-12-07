package catalog

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/access"
)

func TestQueryExecutorGroupQueryPreservesAccessFilters(t *testing.T) {
	executor := &QueryExecutor{}
	def := QueryDefinition{
		Match:      "all",
		LibraryIDs: []int{42},
		Groups: []QueryGroup{{
			Match: "any",
			Rules: []QueryRule{
				{Field: "genre", Op: "contains", Value: "Action"},
				{Field: "genre", Op: "contains", Value: "Adventure"},
			},
		}},
	}

	sql, args, err := executor.buildPreviewPageSQL(def, AccessFilter{MaturityLimits: access.MaturityLimits{MaxContentRating: "PG"}}, 20, 0, false)
	if err != nil {
		t.Fatalf("build preview SQL: %v", err)
	}
	groupedFilter := "WHERE (mi.genres @> ARRAY[$1]::text[] OR mi.genres @> ARRAY[$2]::text[]) AND EXISTS"
	if !strings.Contains(sql, groupedFilter) {
		t.Fatalf("group predicate is not isolated from access filters:\n%s", sql)
	}
	if len(args) != 6 || args[0] != "Action" || args[1] != "Adventure" ||
		!reflect.DeepEqual(args[2], []int{42}) || args[4] != 42 || args[5] != 21 {
		t.Fatalf("unexpected query args: %#v", args)
	}
	// The ceiling binds the minimum age it stands for; PG is 8, so an R title
	// (17) cannot satisfy the predicate.
	if args[3] != 8 {
		t.Fatalf("ceiling arg = %#v, want the PG ceiling bound as age 8", args[3])
	}
}

// A requested library outside the viewer's allowed set must not fall back to
// an unscoped query: the empty intersection has to match nothing, for item and
// episode scopes, on both the page and the total query.
func TestQueryExecutorRequestedLibraryOutsideAccessMatchesNothing(t *testing.T) {
	cases := []struct {
		name      string
		requested []int
		allowed   []int
		disabled  []int
		wantEmpty bool
		// wantBound is the effective library scope the plan must bind when
		// the scope is not empty.
		wantBound []int
	}{
		{name: "inaccessible library", requested: []int{1}, allowed: []int{3}, wantEmpty: true},
		{name: "nonexistent library", requested: []int{999}, allowed: []int{3}, wantEmpty: true},
		{name: "inaccessible library with disabled libraries", requested: []int{1}, allowed: []int{3}, disabled: []int{5}, wantEmpty: true},
		{name: "empty allowlist", allowed: []int{}, wantEmpty: true},
		{name: "empty allowlist with disabled libraries", allowed: []int{}, disabled: []int{5}, wantEmpty: true},
		{name: "accessible library", requested: []int{3}, allowed: []int{3, 4}, wantBound: []int{3}},
		{name: "no request, restricted viewer", allowed: []int{3, 4}, wantBound: []int{3, 4}},
		{name: "partly accessible request", requested: []int{1, 3}, allowed: []int{3}, wantBound: []int{3}},
		{name: "unrestricted viewer, nonexistent library", requested: []int{999}, wantBound: []int{999}},
	}
	for _, scope := range []string{"", "movie", "episode"} {
		for _, tc := range cases {
			t.Run(scope+"/"+tc.name, func(t *testing.T) {
				executor := &QueryExecutor{Scope: scope}
				def := QueryDefinition{MediaScope: scope, LibraryIDs: tc.requested}
				filter := AccessFilter{AllowedLibraryIDs: tc.allowed, DisabledLibraryIDs: tc.disabled}
				for _, includeTotal := range []bool{false, true} {
					sql, args, err := executor.buildPreviewPageSQL(def, filter, 20, 0, includeTotal)
					if err != nil {
						t.Fatalf("build preview SQL (total=%v): %v", includeTotal, err)
					}
					if got := strings.Contains(sql, "1 = 0"); got != tc.wantEmpty {
						t.Fatalf("total=%v: fail-closed predicate present = %v, want %v:\n%s", includeTotal, got, tc.wantEmpty, sql)
					}
					if tc.wantEmpty {
						continue
					}
					// A non-empty scope must bind the effective libraries,
					// not the raw request.
					if !slicesContainArg(args, tc.wantBound) {
						t.Fatalf("total=%v: library scope %v not bound in args %#v\n%s", includeTotal, tc.wantBound, args, sql)
					}
				}
			})
		}
	}
}

func slicesContainArg(args []any, want []int) bool {
	for _, arg := range args {
		if ids, ok := arg.([]int); ok && reflect.DeepEqual(ids, want) {
			return true
		}
	}
	return false
}

func TestSingleEpisodeCatalogLibraryIDFailsClosedOutsideAccess(t *testing.T) {
	cases := []struct {
		name      string
		requested []int
		allowed   []int
		disabled  []int
		wantID    int
		wantEmpty bool
		wantOK    bool
	}{
		{name: "inaccessible library", requested: []int{1}, allowed: []int{3}, wantEmpty: true, wantOK: true},
		{name: "nonexistent library", requested: []int{999}, allowed: []int{3}, wantEmpty: true, wantOK: true},
		{name: "empty allowlist", allowed: []int{}, wantEmpty: true, wantOK: true},
		{name: "accessible library", requested: []int{3}, allowed: []int{3, 4}, wantID: 3, wantOK: true},
		{name: "single allowed library", allowed: []int{3}, wantID: 3, wantOK: true},
		{name: "unrestricted, no library", wantOK: false},
		{name: "several libraries", requested: []int{3, 4}, allowed: []int{3, 4}, wantOK: false},
		{name: "disabled library", requested: []int{3}, disabled: []int{3}, wantEmpty: true, wantOK: true},
		{name: "one library left after disabled", requested: []int{3, 4}, disabled: []int{4}, wantID: 3, wantOK: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id, empty, ok := singleEpisodeCatalogLibraryID(
				QueryDefinition{LibraryIDs: tc.requested},
				AccessFilter{AllowedLibraryIDs: tc.allowed, DisabledLibraryIDs: tc.disabled},
			)
			if id != tc.wantID || empty != tc.wantEmpty || ok != tc.wantOK {
				t.Fatalf("got (%d, empty=%v, ok=%v), want (%d, empty=%v, ok=%v)", id, empty, ok, tc.wantID, tc.wantEmpty, tc.wantOK)
			}
		})
	}
}

func TestQueryExecutorDeniesQueryLibrariesOutsideAllowedLibraries(t *testing.T) {
	tests := []struct {
		name      string
		libraries []int
		allowed   []int
		deny      bool
	}{
		{name: "disjoint", libraries: []int{7}, allowed: []int{3}, deny: true},
		{name: "nothing allowed", libraries: nil, allowed: []int{}, deny: true},
		{name: "nothing allowed with query libraries", libraries: []int{7}, allowed: []int{}, deny: true},
		{name: "overlap", libraries: []int{3, 7}, allowed: []int{3}},
		{name: "unrestricted", libraries: []int{7}, allowed: nil},
	}
	for _, scope := range []string{"movie", "episode"} {
		for _, tt := range tests {
			t.Run(scope+"/"+tt.name, func(t *testing.T) {
				def := QueryDefinition{Match: "all", LibraryIDs: tt.libraries, MediaScope: scope}
				sql, _, err := (&QueryExecutor{}).buildPreviewPageSQL(def, AccessFilter{AllowedLibraryIDs: tt.allowed}, 20, 0, false)
				if err != nil {
					t.Fatal(err)
				}
				if got := strings.Contains(sql, "1 = 0"); got != tt.deny {
					t.Fatalf("denies = %t, want %t:\n%s", got, tt.deny, sql)
				}
			})
		}
	}
}

// A viewer's allowlist that shares no library with the query admits nothing.
// The intersection is empty then, and an empty library list would otherwise
// mean every library: jellycompat BoxSets, collection items and custom rows
// pass a query's own library_ids straight to the executor.
func TestQueryExecutorMatchesNothingOutsideTheViewersLibraries(t *testing.T) {
	disjoint := AccessFilter{AllowedLibraryIDs: []int{1}}
	noLibraries := AccessFilter{AllowedLibraryIDs: []int{}, DisabledLibraryIDs: []int{3}}
	for _, tc := range []struct {
		name   string
		def    QueryDefinition
		access AccessFilter
		empty  bool
	}{
		{name: "libraries outside the allowlist", def: QueryDefinition{LibraryIDs: []int{2}}, access: disjoint, empty: true},
		{name: "episode libraries outside the allowlist", def: QueryDefinition{MediaScope: "episode", LibraryIDs: []int{2}}, access: disjoint, empty: true},
		{name: "empty allowlist beside a disabled library", def: QueryDefinition{}, access: noLibraries, empty: true},
		{name: "empty episode allowlist beside a disabled library", def: QueryDefinition{MediaScope: "episode"}, access: noLibraries, empty: true},
		{name: "overlapping libraries", def: QueryDefinition{LibraryIDs: []int{1, 2}}, access: disjoint},
		{name: "overlapping episode libraries", def: QueryDefinition{MediaScope: "episode", LibraryIDs: []int{1, 2}}, access: disjoint},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executor := &QueryExecutor{Scope: tc.def.MediaScope}
			sql, _, err := executor.buildPreviewPageSQL(tc.def, tc.access, 20, 0, false)
			if err != nil {
				t.Fatalf("build preview SQL: %v", err)
			}
			if got := strings.Contains(sql, "1 = 0"); got != tc.empty {
				t.Fatalf("matches nothing = %v, want %v:\n%s", got, tc.empty, sql)
			}
		})
	}
}

func TestMatchTitleIDsPlanFiltersTypesWhenUncappedAndValidatesOnZeroLimit(t *testing.T) {
	executor := &QueryExecutor{}
	// Uncapped mixed-scope query filters mi.type in SQL before LIMIT so ebooks/
	// audiobooks cannot push movies and series out of the scan cap.
	plan, err := executor.buildPreviewPagePlan(QueryDefinition{}, AccessFilter{}, 50, 0)
	if err != nil {
		t.Fatalf("build plan: %v", err)
	}
	sqlFiltered, _ := plan.titleIDsSQL(true)
	if !strings.Contains(sqlFiltered, "mi.type = ANY(") {
		t.Fatalf("uncapped titleIDsSQL missing mi.type filter:\n%s", sqlFiltered)
	}
	sqlCapped, _ := plan.titleIDsSQL(false)
	if strings.Contains(sqlCapped, "mi.type = ANY(") {
		t.Fatalf("explicitly capped titleIDsSQL must not pre-filter mi.type:\n%s", sqlCapped)
	}
	// limit <= 0 must still validate personalized rules when ProfileID is empty.
	personalized := QueryDefinition{
		Match: "all",
		Groups: []QueryGroup{{
			Match: "all",
			Rules: []QueryRule{{Field: "watched", Op: "is", Value: "true"}},
		}},
	}
	if _, err := executor.MatchTitleIDsWith(t.Context(), nopQueryRowRunner{}, personalized, AccessFilter{}, 0); err == nil {
		t.Fatal("MatchTitleIDsWith(limit=0) accepted personalized rule without profile")
	}
}

type nopQueryRowRunner struct{}

func (nopQueryRowRunner) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("unexpected query")
}
