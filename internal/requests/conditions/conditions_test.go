package conditions

import (
	"slices"
	"testing"
)

// A ceiling compares ratings by their own ages, not parental-control tiers:
// "TV-Y7 or lower" does not take TV-PG.
func TestRatingCeilingUsesEachRatingsOwnAge(t *testing.T) {
	for _, tc := range []struct {
		rating, max string
		want        bool
	}{
		{"TV-PG", "TV-Y7", false},
		{"TV-Y", "TV-Y7", true},
		{"PG-13", "PG", false},
		{"G", "PG", true},
		{"NC-17", "R", false},
	} {
		if got := (Conditions{MaxContentRating: tc.max}).Matches(Facts{ContentRating: &tc.rating}, 0); got != tc.want {
			t.Errorf("%s within %s = %v, want %v", tc.rating, tc.max, got, tc.want)
		}
	}
}

// Every kind of condition the editor offers for a media type is accepted, and
// a title Silo does not look up takes no condition Silo could never judge.
func TestConditionsPerMediaType(t *testing.T) {
	yes := true
	byKind := map[string]Conditions{
		KindAnime: {Anime: &yes}, KindGenre: {GenreIDs: []int{1}}, KindLanguage: {ExcludeOriginalLanguages: []string{"en"}},
		KindCountry: {OriginCountries: []string{"JP"}}, KindYear: {YearFrom: 1990}, KindStatus: {SeriesStatuses: []string{"ended"}},
		KindRating: {MaxContentRating: "PG"}, KindNetwork: {NetworkIDs: []int{1}}, KindStudio: {CompanyIDs: []int{1}},
		KindRequester: {ExcludeRequesterUserIDs: []int{1}}, KindKeyword: {ExcludeKeywordIDs: []int{1}},
	}
	for _, mediaType := range []string{"movie", "series", "music"} {
		for kind, one := range byKind {
			fields := map[string]string{}
			one.Validate(mediaType, fields)
			offered := slices.Contains(Kinds(mediaType), kind)
			if offered && len(fields) > 0 {
				t.Errorf("%s: %s is offered and refused: %v", mediaType, kind, fields)
			}
			if mediaType == "music" && !offered && len(fields) == 0 {
				t.Errorf("music: %s is accepted", kind)
			}
			if known := kind == KindYear || kind == KindRequester; one.NeedsLookup() == known {
				t.Errorf("%s: NeedsLookup = %v", kind, !known)
			}
		}
	}
}
