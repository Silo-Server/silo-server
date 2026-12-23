package catalog

import (
	"reflect"
	"testing"
)

// The people query is the search's words as one quoted phrase, which
// Meilisearch matches whole-word, followed by its exclusions as typed. A year
// hint stays outside the phrase.
func TestMeilisearchPeopleQuery(t *testing.T) {
	for _, tc := range []struct {
		query, want string
		withYear    bool
	}{
		{query: "heat", want: `"heat"`},
		{query: "  Tom   Hanks ", want: `"Tom Hanks"`},
		{query: `"tom hanks" forrest`, want: `"tom hanks forrest"`},
		{query: `tom -hanks -"colin hanks"`, want: `"tom" -hanks -"colin hanks"`},
		{query: `tom hanks 1994`, want: `"tom hanks" 1994`, withYear: true},
		{query: `1994 tom -cruise`, want: `"tom" 1994 -cruise`, withYear: true},
		{query: "1917", want: `"1917"`},
		{query: `"blade runner 2049"`, want: `"blade runner 2049"`},
		{query: `o"brien`, want: `"o brien"`},
		{query: `tom -"unclosed phrase`, want: `"tom phrase" -unclosed`},
		{query: `tom "" -"" - hanks`, want: `"tom hanks"`},
		{query: "-alien -predator", want: ""},
		{query: "", want: ""},
	} {
		got, withYear := meilisearchPeopleQuery(tc.query)
		if got != tc.want || withYear != tc.withYear {
			t.Errorf("meilisearchPeopleQuery(%q) = %q, %v; want %q, %v", tc.query, got, withYear, tc.want, tc.withYear)
		}
	}

	// A year hint is searched on the year attribute as well; a search with
	// nothing to match sends no people query.
	people, ok := peopleSearchRequest(meilisearchSearchRequest{Query: "tom hanks 1994", AttributesToSearchOn: meilisearchTwoTermSearchAttributes})
	if !ok || !reflect.DeepEqual(people.AttributesToSearchOn, []string{meilisearchPeopleAttribute, "year"}) {
		t.Fatalf("year people query = %+v, %v", people, ok)
	}
	if _, ok := peopleSearchRequest(meilisearchSearchRequest{Query: "-alien", AttributesToSearchOn: meilisearchKeywordSearchAttributes}); ok {
		t.Fatal("an exclusion-only search sent a people query")
	}
}

// A keyword ranking keeps its hits while they match as many words as the
// first, with no more typos, and their words at least
// meilisearchKeywordProximityShare as close. Cases follow searches measured
// on a 1.65M-document index.
func TestMeilisearchKeywordMatchCount(t *testing.T) {
	type detail struct {
		words, typos *int
		proximity    *float64
	}
	n := func(v int) *int { return &v }
	f := func(v float64) *float64 { return &v }
	hit := func(d *detail) meilisearchSearchHit {
		if d == nil {
			return meilisearchSearchHit{ContentID: "x"}
		}
		details := &meilisearchRankingScoreDetails{}
		if d.words != nil {
			details.Words = &meilisearchWordsDetail{MatchingWords: *d.words}
		}
		if d.typos != nil {
			details.Typo = &meilisearchTypoDetail{TypoCount: *d.typos}
		}
		if d.proximity != nil {
			details.Proximity = &meilisearchProximityDetail{Score: *d.proximity}
		}
		return meilisearchSearchHit{ContentID: "x", RankingScoreDetails: details}
	}
	tests := []struct {
		name string
		hits []*detail
		want int
	}{
		{"empty", nil, 0},
		{"back to the future: one word cut", []*detail{
			{words: n(4), typos: n(0), proximity: f(1)},
			{words: n(4), typos: n(0), proximity: f(1)},
			{words: n(2), typos: n(0), proximity: f(1)},
			{words: n(1), typos: n(0), proximity: f(1)},
		}, 2},
		{"scrubs: typo cut", []*detail{
			{words: n(1), typos: n(0), proximity: f(1)},
			{words: n(1), typos: n(0), proximity: f(1)},
			{words: n(1), typos: n(1), proximity: f(1)},
		}, 2},
		{"tom hanks: names in different cast entries cut", []*detail{
			{typos: n(0), proximity: f(1)},
			{typos: n(0), proximity: f(1)},
			{typos: n(0), proximity: f(0.25)},
			{typos: n(1), proximity: f(1)},
		}, 2},
		{"the matrix: near matches kept", []*detail{
			{typos: n(0), proximity: f(1)},
			{typos: n(0), proximity: f(0.75)},
			{typos: n(0), proximity: f(0.5)},
		}, 2},
		{"forest gump: best hit's typo keeps its peers", []*detail{
			{typos: n(1), proximity: f(1)},
			{typos: n(1), proximity: f(1)},
		}, 2},
		{"lord rings: scattered best keeps its peers", []*detail{
			{typos: n(0), proximity: f(0.5)},
			{typos: n(0), proximity: f(0.5)},
			{typos: n(0), proximity: f(0.25)},
		}, 2},
		{"absent objects do not separate hits", []*detail{
			{words: n(2)},
			{typos: n(3), proximity: f(0.1)},
			nil,
			{words: n(2), typos: n(9)},
			{words: n(1)},
		}, 4},
		{"best hit without details keeps everything", []*detail{
			nil,
			{words: n(1), typos: n(2), proximity: f(0.1)},
		}, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hits := make([]meilisearchSearchHit, len(tt.hits))
			for i, d := range tt.hits {
				hits[i] = hit(d)
			}
			got := 0
			if len(hits) > 0 {
				got = meilisearchKeywordMatchCount(hits[0], hits)
			}
			if got != tt.want {
				t.Fatalf("kept %d hits, want %d", got, tt.want)
			}
		})
	}
}

func TestMergeMeilisearchHybridHits(t *testing.T) {
	hit := func(id string, score float64) meilisearchSearchHit {
		return meilisearchSearchHit{ContentID: id, RankingScore: score}
	}
	keyword := []meilisearchSearchHit{hit("k1", 0.9), hit("both", 0.5), hit("tie-k", 0.4)}
	meaning := []meilisearchSearchHit{
		hit("both", 0.95),  // outranks its keyword occurrence
		hit("m1", 0.93),    // within the margin of the best meaning hit
		hit("far", 0.80),   // above the floor, but too far below the best
		hit("below", 0.64), // under the floor
	}
	// Floor 0.65 gives a margin of 0.035, so meaning hits need 0.915. Ratio
	// 0.5: keyword k1 0.45, both 0.25, tie-k 0.20; meaning both 0.475, m1
	// 0.465.
	got := mergeMeilisearchHybridHits(keyword, meaning, 0.5, 0.65, 10)
	if want := []string{"both", "m1", "k1", "tie-k"}; !reflect.DeepEqual(got.IDs, want) {
		t.Fatalf("merged = %v, want %v", got.IDs, want)
	}
	if got.SemanticKept != 2 || got.SemanticRanked != 2 {
		t.Fatalf("kept/ranked = %d/%d, want 2/2", got.SemanticKept, got.SemanticRanked)
	}

	// On a tie the keyword hit comes first.
	tie := mergeMeilisearchHybridHits([]meilisearchSearchHit{hit("k", 0.8)}, []meilisearchSearchHit{hit("m", 0.8)}, 0.5, 0.65, 10)
	if want := []string{"k", "m"}; !reflect.DeepEqual(tie.IDs, want) {
		t.Fatalf("tie order = %v, want %v", tie.IDs, want)
	}

	// The limit cuts the ranking, and a meaning hit cut off is not counted
	// as ranked.
	cut := mergeMeilisearchHybridHits(keyword, meaning, 0.5, 0.65, 1)
	if want := []string{"both"}; !reflect.DeepEqual(cut.IDs, want) || cut.SemanticRanked != 1 {
		t.Fatalf("limited merge = %v ranked %d, want %v ranked 1", cut.IDs, cut.SemanticRanked, want)
	}
}
