package naming

import (
	"math/rand"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The prefilters in fastmatch.go must never reject text their regexp
// matches, and the hand-written matchers must return what their regexp
// returns. A pattern edited without its prefilter fails here.
func TestFastMatchersAgreeWithRegexps(t *testing.T) {
	t.Parallel()

	pieces := []string{
		"a", "S", "s", "x", "X", "e", "E", "k", "K", "p", "i", "d", "b", "t", "T", "0", "1", "2", "9", "19", "20", "2016",
		" ", "  ", ".", "..", "_", "-", "(", ")", "[", "]", "{", "}", "\t", "\n", "'", "&",
		"tmdb", "imdb", "tvdb", "tt1234567", "season", "Season", "temporada", "kausi", "series", "part", "cd", "disc", "pt",
		"multi", "MULTI", "1080p", "4k", "x264", "h.265", "1920x1080", "aac", "DDP5.1", "dts", "hdr", "web-dl", "BluRay",
		"remux", "atmos", "dv", "edition", "[edition-", "(Edition-",
		"hevc", "avc", "av1", "xvid", "divx", "mpeg-4", "eac3", "flac", "opus", "truehd", "uhd", "ultra hd", "sdr", "dvdrip",
		"hdtv", "pdtv", "nvenc", "720p", "2160p", "h264", "remastered", "uncut", "special", "collector", "black", "chrome", "Extended", "director's", "cut", "imax", "justice", "anniversary", "noir",
		"Reſtored", "worKprint", "Juſtice Is Gray", "diſc", "ſ", "K", "é", "é", "シーズン", "\xff",
		"S01E02", "Epiſode 4", "1998-01-02", "2020.03.18", "9_4_1998",
		"S01E02-E03", "S01E02-03", "E02-S03", "1x02x03", "Remas{tmdb-1}tered",
	}
	r := rand.New(rand.NewSource(1))
	random := func() string {
		var b strings.Builder
		for range 1 + r.Intn(9) {
			b.WriteString(pieces[r.Intn(len(pieces))])
		}
		return b.String()
	}

	prefilters := []struct {
		name string
		re   *regexp.Regexp
		may  func(string) bool
	}{
		{"x episode", xEpisodeRe, mayMatchXEpisode},
		{"episode only", episodeOnlyRe, mayMatchEpisodeOnly},
		{"day-first date", dayFirstDateRe, mayHaveDayFirstDate},
		{"technical suffix", inferTechnicalSuffixRe, mayHaveTechnicalSuffix},
		{"episode technical", episodeTechnicalRe, mayHaveEpisodeTechnicalTerm},
		{"release token", inferReleaseTokenRe, mayHaveReleaseToken},
		{"folder tag", folderTagRe, mayHaveProviderTag},
		{"edition tag", editionTagRe, mayHaveEditionTag},
		{"provider tag", inferProviderTagRe, func(s string) bool { return strings.ContainsAny(s, "{[") && containsFoldASCII(s, "db") }},
		{"season token", seasonDirectoryTokenRe, func(s string) bool { return !isASCIIText(s) || mayHaveSeasonLabel(s) }},
		{"dotted acronym", nameAcronymRe, mayHaveDottedAcronym},
		{"presentation part", presentationPartRe, mayHavePresentationPart},
		{"edition", regexp.MustCompile(`(?i)` + editionAlternation()), editionLiterals.mayMatch},
	}
	spaceRunRe, separatorRunRe := regexp.MustCompile(`\s+`), regexp.MustCompile(`[.\-_]+`)
	check := func(s string) {
		for _, p := range prefilters {
			if p.re.MatchString(s) && !p.may(s) {
				t.Fatalf("%s prefilter rejects %q, which the pattern matches", p.name, s)
			}
		}
		if token, ok := parseEpisodeToken(s, nil, false, false, true); ok && token.episodeEnd > token.episode && !mayHaveEpisodeRange(s) {
			t.Fatalf("episode range prefilter rejects %q, which spans %d-%d", s, token.episode, token.episodeEnd)
		}
		edition := &VariantHints{}
		parseVariantEdition(edition, "/"+s, s, nil, false, true)
		if edition.EditionKey != "" && !mayHavePathEdition(s) {
			t.Fatalf("path edition prefilter rejects %q, which names %q", s, edition.EditionKey)
		}
		// The leading separator belongs to the match, not the series title.
		if m := labeledEpisodeRe.FindStringIndex(s); m != nil {
			if start := labeledEpisodeStart(s); start < 0 || start > m[0] {
				t.Fatalf("labeledEpisodeStart(%q) = %d, skipped match at %d", s, start, m[0])
			}
		}
		date := airDateRe.FindStringSubmatchIndex(s)
		if got := airDateOffset(s); (date == nil && got != -1) || (date != nil && got != date[2]) {
			t.Fatalf("airDateOffset(%q) = %d, regexp match %v", s, got, date)
		}
		for _, squareToo := range []bool{false, true} {
			re := inferTitleYearRe
			if squareToo {
				re = inferBracketTitleYearRe
			}
			var got []int
			if loc, ok := matchTitleYear(s, squareToo); ok {
				got = []int{0, loc.end, 0, loc.titleEnd, loc.digits, loc.digits + 4}
			}
			if want := re.FindStringSubmatchIndex(s); !slices.Equal(got, want) {
				t.Fatalf("matchTitleYear(%q, %v) = %v, want %v", s, squareToo, got, want)
			}
		}
		if got, want := nameSeparatorMatches(s), nameSeparatorRe.FindAllStringIndex(s, -1); !slices.EqualFunc(got, want, slices.Equal[[]int]) {
			t.Fatalf("nameSeparatorMatches(%q) = %v, want %v", s, got, want)
		}
		if got, want := collapseRegexpSpace(s), spaceRunRe.ReplaceAllString(s, " "); got != want {
			t.Fatalf("collapseRegexpSpace(%q) = %q, want %q", s, got, want)
		}
		if got, want := replaceSeparatorRuns(s), separatorRunRe.ReplaceAllString(s, " "); got != want {
			t.Fatalf("replaceSeparatorRuns(%q) = %q, want %q", s, got, want)
		}
		if got, want := collapseWhitespace(s), strings.Join(strings.Fields(s), " "); got != want {
			t.Fatalf("collapseWhitespace(%q) = %q, want %q", s, got, want)
		}
	}
	// The year pattern needs a nonempty title and its dot cannot cross a newline.
	check(" (2020)")
	check("\n(2020)")
	for range 20000 {
		check(random())
	}
}

func editionAlternation() string {
	patterns := make([]string, 0, len(editionRules))
	for _, rule := range editionRules {
		patterns = append(patterns, strings.TrimPrefix(rule.re.String(), "(?i)"))
	}
	return "(?:" + strings.Join(patterns, "|") + ")"
}
