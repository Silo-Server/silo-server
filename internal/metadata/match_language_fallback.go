package metadata

import (
	"reflect"
	"strings"
)

// matchFallbackLanguage is the language a match is retried in when no result
// of the library-language search is accepted. Release names are mostly English
// whatever language the library displays.
const matchFallbackLanguage = "en"

// matchAttempt is one identity searched for an item: its library-language
// results and the candidates built from them, which may later include English
// titles.
type matchAttempt struct {
	hints      *MatchHints
	results    []SearchResult
	candidates []MatchCandidate
}

// needsEnglishTitles reports whether a library in language can miss the English
// title of a movie or series folder: some providers return titles only in the
// language asked for and the original one. Books are left out because their
// results carry none of the provider IDs addEnglishTitles needs.
func needsEnglishTitles(contentType, language string) bool {
	if contentType != matchContentTypeMovie && contentType != matchContentTypeSeries {
		return false
	}
	base := baseMetadataLanguage(language)
	return base != "" && base != matchFallbackLanguage
}

// addEnglishTitles merges the results of an English search for the attempt's
// identity into its candidates and reports whether that changed them. The
// library-language results stay first, so a candidate they hold keeps its name
// and the English title only becomes one more title to match.
//
// A result without a canonical provider ID is left out: nothing ties it to the
// library-language result for the same work, so it would pose as a rival.
func (a *matchAttempt) addEnglishTitles(english []SearchResult, contentType, language string) bool {
	results := a.results[:len(a.results):len(a.results)]
	for _, result := range english {
		if providerIDRichness(sanitizeCandidateProviderIDs(result.ProviderIDs)) == 0 {
			continue
		}
		if strings.TrimSpace(result.TitleLanguage) == "" {
			// Without a language the title would count as already localized.
			result.TitleLanguage = matchFallbackLanguage
		}
		results = append(results, result)
	}
	merged := NormalizeCandidatesForLanguage(results, contentType, language)
	if reflect.DeepEqual(merged, a.candidates) {
		return false
	}
	a.candidates = merged
	return true
}
