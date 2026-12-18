package catalog

import (
	"encoding/json"
	"testing"

	"github.com/Silo-Server/silo-server/internal/overlays"
)

func TestCatalogQueryValidationKeepsRelevanceScoped(t *testing.T) {
	for _, tc := range []struct {
		name      string
		source    CatalogSource
		q         string
		sort      QuerySort
		wantError bool
	}{
		{"search", CatalogSourceQuery, "heat", QuerySort{Field: "relevance", Order: "desc"}, false},
		{"empty text", CatalogSourceQuery, " ", QuerySort{Field: "relevance"}, true},
		{"personal source", CatalogSourceFavorites, "heat", QuerySort{Field: "relevance"}, true},
		{"invalid order", CatalogSourceQuery, "heat", QuerySort{Field: "relevance", Order: "sideways"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := CatalogRequest{Source: tc.source, SearchQuery: tc.q, Query: QueryDefinition{Sort: tc.sort}}
			err := req.ValidateQueryDefinition()
			if (err != nil) != tc.wantError {
				t.Fatalf("error=%v, wantError=%v", err, tc.wantError)
			}
			if req.Query.Sort != tc.sort {
				t.Fatalf("validation changed sort: %+v", req.Query.Sort)
			}
		})
	}
	// Persisted collection rules must still reject a search-only ordering.
	if err := (QueryDefinition{Sort: QuerySort{Field: "relevance"}}).Validate(); err == nil {
		t.Fatal("saved collection accepted relevance")
	}
}

func TestOverlayRuleCompilerNormalizeRule(t *testing.T) {
	comp := NewOverlayRuleCompiler(nil)
	makeRule := func(def QueryDefinition) json.RawMessage {
		b, err := json.Marshal(def)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	yearRule := QueryRule{Field: "year", Op: "gte", Value: 2020}

	// Valid file + relative-time rule sets both metadata flags.
	lim := 100
	_, meta, err := comp.NormalizeRule(makeRule(QueryDefinition{
		MediaScope: AdminCatalogTypeMovie,
		LibraryIDs: []int{3},
		Match:      "all",
		Groups: []QueryGroup{{
			Match: "all",
			Rules: []QueryRule{
				{Field: "hdr", Op: "is", Value: true},
				{Field: "added_at", Op: "in_last", Value: "30d"},
			},
		}},
		Limit: &lim,
	}))
	if err != nil || !meta.HasFileFilter || !meta.HasRelativeTime || meta.Limit == nil || *meta.Limit != 100 || len(meta.LibraryIDs) != 1 || meta.LibraryIDs[0] != 3 {
		t.Fatalf("valid rule meta=%+v err=%v", meta, err)
	}

	// Rejects empty rule with no limit, excessive groups/rules, and oversized limit.
	overLim := overlays.MaxRuleMatches + 1
	tooManyGroups := make([]QueryGroup, overlays.MaxRuleGroups+1)
	for i := range tooManyGroups {
		tooManyGroups[i] = QueryGroup{Match: "all", Rules: []QueryRule{yearRule}}
	}
	tooManyRules := make([]QueryRule, overlays.MaxRuleTotalRules+1)
	for i := range tooManyRules {
		tooManyRules[i] = yearRule
	}
	for _, tc := range []struct {
		name string
		def  QueryDefinition
	}{
		{"empty without limit", QueryDefinition{MediaScope: AdminCatalogTypeMovie, Match: "all"}},
		{"too many groups", QueryDefinition{MediaScope: AdminCatalogTypeMovie, Match: "all", Groups: tooManyGroups}},
		{"too many rules", QueryDefinition{MediaScope: AdminCatalogTypeMovie, Match: "all", Groups: []QueryGroup{{Match: "all", Rules: tooManyRules}}}},
		{"limit over max", QueryDefinition{MediaScope: AdminCatalogTypeMovie, Match: "all", Limit: &overLim}},
	} {
		if _, _, err := comp.NormalizeRule(makeRule(tc.def)); err == nil {
			t.Errorf("%s: expected validation error", tc.name)
		}
	}
}
