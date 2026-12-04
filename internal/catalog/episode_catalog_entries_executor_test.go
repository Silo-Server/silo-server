package catalog

import (
	"strings"
	"testing"
)

func TestApplyEpisodeCatalogAccessFilterRejectsAnyDisabledMembership(t *testing.T) {
	var whereParts []string
	var args []any
	argIdx := 2
	applyEpisodeCatalogAccessFilter(
		7,
		AccessFilter{DisabledLibraryIDs: []int{9}},
		&whereParts,
		&args,
		&argIdx,
	)

	where := strings.Join(whereParts, " AND ")
	if !strings.Contains(where, "EXISTS (SELECT 1 FROM episode_libraries el_scope_any") {
		t.Fatalf("optimized episode catalog path must require current episode membership, got %s", where)
	}
	if !strings.Contains(where, "NOT EXISTS (SELECT 1 FROM episode_libraries el_scope_out") {
		t.Fatalf("optimized episode catalog path must reject any disabled membership, got %s", where)
	}
	if !strings.Contains(where, "el_scope_out.media_folder_id = ANY($2)") {
		t.Fatalf("disabled libraries must bind at $2, got %s", where)
	}
	assertEpisodeParentDisabledAccess(t, where, "ece.series_id")
	if strings.Contains(where, "SELECT e_parent.series_id") {
		t.Fatalf("read-model path must use ece.series_id without an episode lookup, got %s", where)
	}
	if len(args) != 3 || argIdx != 5 {
		t.Fatalf("args = %v, argIdx = %d; want the episode disabled list, the series library and disabled list, and 5", args, argIdx)
	}
}

// Short pages and seeks fence the parent-series checks so a small library or a
// maturity limit cannot push the planner off the sort index. Totals and deep
// reads keep them flattenable so the planner can still use hash joins.
func TestEpisodeCatalogReadWhereFencesOnlyShortReads(t *testing.T) {
	var whereParts []string
	var args []any
	argIdx := 2
	parentChecks := applyEpisodeCatalogAccessFilter(5, AccessFilter{MaxContentRating: "PG"}, &whereParts, &args, &argIdx)
	q := episodeCatalogQuery{
		where:       "WHERE " + strings.Join(whereParts, " AND "),
		fencedWhere: episodeCatalogFencedWhere(whereParts, parentChecks),
	}

	if short := q.readWhere(21); strings.Count(short, " OFFSET 0)") != 2 {
		t.Fatalf("a short read must fence exactly the 2 parent checks: %s", short)
	}
	for _, i := range parentChecks {
		if check := whereParts[i]; !strings.HasPrefix(check, "EXISTS (") || strings.Contains(check, "OFFSET 0") {
			t.Fatalf("parent check %d = %q, want an unfenced EXISTS", i, check)
		}
	}
	if deep := q.readWhere(episodeCatalogFencedRowLimit + 1); strings.Contains(deep, "OFFSET 0") {
		t.Fatalf("a read past the fence limit must stay unfenced: %s", deep)
	}
	if strings.Contains(q.where, "OFFSET 0") {
		t.Fatalf("total WHERE must stay unfenced: %s", q.where)
	}
}

func TestEpisodeCatalogEntryQueryFallsBackForSameFileTechnicalAnd(t *testing.T) {
	group := QueryGroup{
		Match: "all",
		Rules: []QueryRule{
			{Field: "resolution", Op: "is", Value: "2160p"},
			{Field: "audio_language", Op: "is", Value: "en"},
		},
	}

	_, _, _, ok, err := buildEpisodeCatalogEntryGroupWhere(group, 1)
	if err != nil {
		t.Fatalf("buildEpisodeCatalogEntryGroupWhere returned error: %v", err)
	}
	if ok {
		t.Fatal("same-file technical AND should fall back to the generic media_files EXISTS path")
	}
}

// An in_progress filter keeps unknown-duration rows; a progress sort needs a
// computable ratio before falling back.
func TestEpisodeCatalogUserStateCTEDurationGuard(t *testing.T) {
	const guard = "COALESCE(uwp.duration_seconds, 0) > 0"
	for _, tc := range []struct {
		name      string
		rule      QueryRule
		sort      QuerySort
		wantGuard bool
	}{
		{"in_progress filter keeps unknown-duration rows", QueryRule{Field: "in_progress", Op: "is", Value: true}, QuerySort{Field: "title", Order: "asc"}, false},
		{"progress sort requires progress ratio", QueryRule{Field: "genre", Op: "is", Value: "Comedy"}, QuerySort{Field: "progress", Order: "desc"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			def := QueryDefinition{
				Match:  "all",
				Groups: []QueryGroup{{Match: "all", Rules: []QueryRule{tc.rule}}},
				Sort:   tc.sort,
			}.Normalize()
			plan, ok, err := extractEpisodeCatalogUserStatePlan(def)
			if err != nil {
				t.Fatalf("extractEpisodeCatalogUserStatePlan returned error: %v", err)
			}
			if !ok {
				t.Fatal("expected a user-state plan")
			}
			if sql := episodeCatalogUserStateCTE(plan); strings.Contains(sql, guard) != tc.wantGuard {
				t.Fatalf("CTE contains %q = %v, want %v:\n%s", guard, !tc.wantGuard, tc.wantGuard, sql)
			}
		})
	}
}

func TestExtractEpisodeCatalogUserStatePlanForLastWatched(t *testing.T) {
	def := QueryDefinition{
		Match: "all",
		Groups: []QueryGroup{{
			Match: "all",
			Rules: []QueryRule{
				{Field: "last_watched", Op: "in_last", Value: "30d"},
				{Field: "genre", Op: "is", Value: "Comedy"},
			},
		}},
		Sort: QuerySort{Field: "title", Order: "asc"},
	}.Normalize()

	plan, ok, err := extractEpisodeCatalogUserStatePlan(def)
	if err != nil {
		t.Fatalf("extractEpisodeCatalogUserStatePlan returned error: %v", err)
	}
	if !ok {
		t.Fatal("expected last_watched filter to use a user-state plan")
	}
	if plan.source != "viewed" || plan.alias != "uv" || !plan.positiveSource {
		t.Fatalf("unexpected user-state plan: %+v", plan)
	}
	if len(plan.userClauses) != 1 || !strings.Contains(plan.userClauses[0], "uv.last_watched") {
		t.Fatalf("unexpected user clauses: %#v", plan.userClauses)
	}
	if len(plan.entryDef.Groups) != 1 || len(plan.entryDef.Groups[0].Rules) != 1 {
		t.Fatalf("expected genre rule to remain in entry def, got %+v", plan.entryDef.Groups)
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

// A definition that names a title or show title takes the one-library path only
// when no companion rule or sort reads something that path answers differently
// from the general relation: file facts, the added time, last watched, or a
// progress sort that a progress filter makes NULL-first or NULL-last.
func TestEpisodeCatalogDeclinesTitleRulesWithFileOrTimeCompanions(t *testing.T) {
	executor := &QueryExecutor{Scope: "episode"}
	access := AccessFilter{UserID: 1, ProfileID: "10000000-0000-4000-8000-000000000012", AllowedLibraryIDs: []int{7}}
	title := QueryRule{Field: "title", Op: "is", Value: "Pilot"}
	titleAsc := QuerySort{Field: "title", Order: "asc"}
	for _, tc := range []struct {
		name   string
		rules  []QueryRule
		sort   QuerySort
		wantOK bool
	}{
		{"title alone (control)", []QueryRule{title}, titleAsc, true},
		{"plus bitrate", []QueryRule{title, {Field: "bitrate", Op: "gt", Value: 1000}}, titleAsc, false},
		{"resolution sort", []QueryRule{title}, QuerySort{Field: "resolution", Order: "desc"}, false},
		{"plus added_at", []QueryRule{title, {Field: "added_at", Op: "in_last", Value: "30d"}}, titleAsc, false},
		{"plus last_watched", []QueryRule{title, {Field: "last_watched", Op: "gte", Value: "-infinity"}}, titleAsc, false},
		{"in progress, progress sort", []QueryRule{title, {Field: "in_progress", Op: "is", Value: true}}, QuerySort{Field: "progress", Order: "asc"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			def := QueryDefinition{
				MediaScope: "episode",
				LibraryIDs: []int{7},
				Match:      "all",
				Groups:     []QueryGroup{{Match: "all", Rules: tc.rules}},
				Sort:       tc.sort,
			}
			_, ok, err := executor.episodeCatalogTotalQuery(def, access)
			if err != nil {
				t.Fatalf("episodeCatalogTotalQuery returned error: %v", err)
			}
			if ok != tc.wantOK {
				t.Fatalf("episodeCatalogTotalQuery ok = %v, want %v", ok, tc.wantOK)
			}
		})
	}
}

// The user-state route answers title definitions that, before title rules took
// the one-library path, only the general path answered, and the general path
// refuses an invalid one. A definition without a title rule keeps its answer.
func TestEpisodeCatalogUserStateRouteRefusesInvalidTitleDefinitions(t *testing.T) {
	executor := &QueryExecutor{Scope: "episode"}
	access := AccessFilter{UserID: 1, ProfileID: "10000000-0000-4000-8000-000000000012", AllowedLibraryIDs: []int{7}}
	unwatched := QueryRule{Field: "watched", Op: "is", Value: false}
	for _, tc := range []struct {
		name    string
		rules   []QueryRule
		limit   *int
		wantErr bool
	}{
		{"blank title", []QueryRule{unwatched, {Field: "title", Op: "is", Value: "  "}}, nil, true},
		{"blank show title", []QueryRule{unwatched, {Field: "show_title", Op: "contains", Value: ""}}, nil, true},
		{"title (control)", []QueryRule{unwatched, {Field: "title", Op: "is", Value: "Pilot"}}, nil, false},
		// A zero limit is invalid, and no title rule means no new validation.
		{"invalid limit without a title rule", []QueryRule{unwatched}, new(0), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			def := QueryDefinition{
				MediaScope: "episode",
				LibraryIDs: []int{7},
				Match:      "all",
				Groups:     []QueryGroup{{Match: "all", Rules: tc.rules}},
				Sort:       QuerySort{Field: "title", Order: "asc"},
				Limit:      tc.limit,
			}
			_, ok, err := executor.episodeCatalogUserStateQuery(def, access, false)
			if (err != nil) != tc.wantErr || !ok {
				t.Fatalf("episodeCatalogUserStateQuery ok = %v, err = %v; want ok true, error %v", ok, err, tc.wantErr)
			}
		})
	}
}
