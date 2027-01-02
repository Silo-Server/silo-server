package naming

import (
	"regexp"
	"regexp/syntax"
	"strconv"
	"strings"
	"unicode/utf8"
)

// The helpers below are necessary-condition prefilters for the package's
// regular expressions. Each caller skips a regexp only when the prefilter
// proves the pattern cannot match, so results are identical to running the
// pattern; the regexp stays the authority whenever the prefilter passes.
//
// Case-insensitive (?i) patterns fold a few ASCII letters to non-ASCII runes
// ('k' to U+212A KELVIN SIGN, 's' to U+017F LONG S). A literal needle that
// contains 'k' or 's' must allow for those runes or defer to the regexp.

// Shared separator replacers. strings.Replacer is safe for concurrent use and
// expensive to build, so it is constructed once.
var (
	dotUnderscoreDashToSpace = strings.NewReplacer(".", " ", "_", " ", "-", " ")
	dotUnderscoreToSpace     = strings.NewReplacer(".", " ", "_", " ")
	underscoreDashToSpace    = strings.NewReplacer("_", " ", "-", " ")
	seasonLabelSeparators    = strings.NewReplacer(" ", "", ".", "", "_", "", "-", "")
	editionKeyPunctuation    = strings.NewReplacer("'", "", "\"", "", "&", " and ")
)

func isASCIIText(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func hasASCIIDigit(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			return true
		}
	}
	return false
}

// hasDigitRun reports whether s contains at least n consecutive ASCII digits.
func hasDigitRun(s string, n int) bool {
	run := 0
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			run++
			if run >= n {
				return true
			}
			continue
		}
		run = 0
	}
	return false
}

// containsFoldASCII reports whether s contains needle, a lowercase ASCII
// string, under ASCII case folding.
func containsFoldASCII(s, needle string) bool {
	n := len(needle)
	if n == 0 {
		return true
	}
	first := needle[0]
	for i := 0; i+n <= len(s); i++ {
		if lowerASCII(s[i]) != first {
			continue
		}
		matched := true
		for j := 1; j < n; j++ {
			if lowerASCII(s[i+j]) != needle[j] {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

func lowerASCII(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

// mayHaveProviderTag reports whether s can hold a bracketed tmdb/tvdb/imdb
// provider tag or a bracketed bare IMDb id.
func mayHaveProviderTag(s string) bool {
	return strings.ContainsAny(s, "([{") && (containsFoldASCII(s, "db") || containsFoldASCII(s, "tt"))
}

// mayHaveEditionTag is a necessary condition for editionTagRe.
func mayHaveEditionTag(s string) bool {
	return containsFoldASCII(s, "edition-")
}

// mayHaveReleaseYear reports whether s can hold a 19xx or 20xx year.
func mayHaveReleaseYear(s string) bool {
	return strings.Contains(s, "19") || strings.Contains(s, "20")
}

// collapseRegexpSpace replaces each run of RE2 \s characters ([\t\n\f\r ])
// with one space, like regexp `\s+` ReplaceAllString(s, " ").
func collapseRegexpSpace(s string) string {
	needs := false
	for i := 0; i < len(s); i++ {
		if isRegexpSpace(s[i]) && (s[i] != ' ' || (i+1 < len(s) && isRegexpSpace(s[i+1]))) {
			needs = true
			break
		}
	}
	if !needs {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if !isRegexpSpace(s[i]) {
			b.WriteByte(s[i])
			continue
		}
		b.WriteByte(' ')
		for i+1 < len(s) && isRegexpSpace(s[i+1]) {
			i++
		}
	}
	return b.String()
}

func isRegexpSpace(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\f', '\r':
		return true
	default:
		return false
	}
}

// replaceSeparatorRuns replaces each run of '.', '-', and '_' with one space,
// like regexp `[.\-_]+` ReplaceAllString(s, " ").
func replaceSeparatorRuns(s string) string {
	if !strings.ContainsAny(s, ".-_") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if !isDotDashUnderscore(s[i]) {
			b.WriteByte(s[i])
			continue
		}
		b.WriteByte(' ')
		for i+1 < len(s) && isDotDashUnderscore(s[i+1]) {
			i++
		}
	}
	return b.String()
}

func isDotDashUnderscore(b byte) bool {
	return b == '.' || b == '-' || b == '_'
}

// isShortDigits reports whether s is 1 to 4 ASCII digits, like `^\d{1,4}$`.
func isShortDigits(s string) bool {
	if len(s) == 0 || len(s) > 4 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// mayHaveTechnicalSuffix is a necessary condition for inferTechnicalSuffixRe:
// every alternative contains a digit or one of these literals.
func mayHaveTechnicalSuffix(s string) bool {
	if hasDigitSuffixLetter(s, "kKpPiI") || hasDigitXDigit(s) {
		return true
	}
	return releaseDetails.mayMatch(s)
}

// releaseDetailNeedles holds a literal from every alternative of
// inferTechnicalSuffixRe, episodeTechnicalRe, and inferReleaseTokenRe, other
// than the digit-letter forms ([248]k, 1080p, 720p, 1080i) and picture sizes
// (1920x1080) that hasDigitSuffixLetter and hasDigitXDigit cover. "hd" covers
// uhd, ultra hd, hdr, hdc, hdtv, hdrip, and truehd; "ac" covers aac, ac3,
// eac3, and flac; "vc" covers hevc and avc; "dd" covers ddp; "rip" covers
// bdrip, brrip, dvdrip, and webrip. A shared list may let more text reach a
// pattern than its own list would, never less.
var releaseDetailNeedles = []string{
	"hd", "sdr", "blu", "rip", "dvd", "web", "remux", "264", "265", "vc", "av1", "xvid", "divx", "mpeg",
	"ac", "dd", "dts", "opus", "dtv", "nvenc", "dv", "2160p", "1080p", "720p", "atmos",
}

var releaseDetails = indexLiterals(releaseDetailNeedles)

// Index mandatory lowercase literals by initial byte. One pass can rule
// out all the patterns without allocating a lowercase copy.
type literalIndex [utf8.RuneSelf][]string

func indexLiterals(terms []string) *literalIndex {
	var index literalIndex
	for _, term := range terms {
		index[term[0]] = append(index[term[0]], term)
	}
	return &index
}

func (index *literalIndex) mayMatch(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			// Only these two non-ASCII runes can match ASCII letters.
			if strings.HasPrefix(s[i:], "ſ") || strings.HasPrefix(s[i:], "K") {
				return true
			}
			continue
		}
		for _, term := range index[lowerASCII(s[i])] {
			if len(s)-i >= len(term) && strings.EqualFold(s[i+1:i+len(term)], term[1:]) {
				return true
			}
		}
	}
	return false
}

// hasDigitSuffixLetter reports an ASCII digit immediately followed by one of
// letters.
func hasDigitSuffixLetter(s, letters string) bool {
	for i := 0; i+1 < len(s); i++ {
		if isASCIIDigit(s[i]) && strings.IndexByte(letters, s[i+1]) >= 0 {
			return true
		}
	}
	return false
}

// hasDigitXDigit reports a digit, an x, and a digit in a row.
func hasDigitXDigit(s string) bool {
	for i := 0; i+2 < len(s); i++ {
		if isASCIIDigit(s[i]) && (s[i+1] == 'x' || s[i+1] == 'X') && isASCIIDigit(s[i+2]) {
			return true
		}
	}
	return false
}

// mayHaveEpisodeTechnicalTerm is a necessary condition for
// episodeTechnicalRe.
func mayHaveEpisodeTechnicalTerm(s string) bool {
	if hasDigitSuffixLetter(s, "pPiI") {
		return true
	}
	return releaseDetails.mayMatch(s)
}

// airDateOffset returns the start of the first year captured by airDateRe.
// Checking both digit boundaries keeps a longer number from supplying a date.
// Only parseAirDate checks whether that date exists on the calendar.
func airDateOffset(s string) int {
	for i := 0; i+10 <= len(s); i++ {
		if (s[i] != '1' || s[i+1] != '9') && (s[i] != '2' || s[i+1] != '0') {
			continue
		}
		if (i == 0 || !isASCIIDigit(s[i-1])) && isASCIIDigit(s[i+2]) && isASCIIDigit(s[i+3]) && isAirDateSeparator(s[i+4]) &&
			s[i+5] >= '0' && s[i+5] <= '1' && isASCIIDigit(s[i+6]) && isAirDateSeparator(s[i+7]) &&
			s[i+8] >= '0' && s[i+8] <= '3' && isASCIIDigit(s[i+9]) &&
			(i+10 == len(s) || !isASCIIDigit(s[i+10])) {
			return i
		}
	}
	return -1
}

func isAirDateSeparator(b byte) bool {
	return b == '-' || b == '.' || b == '_' || b == ' '
}

// nameSeparatorMatches is nameSeparatorRe.FindAllStringIndex: a run of dots
// followed by one rune that is neither RE2 \s nor a dot.
func nameSeparatorMatches(s string) [][]int {
	var matches [][]int
	for i := 0; i < len(s); i++ {
		if s[i] != '.' {
			continue
		}
		start := i
		for i < len(s) && s[i] == '.' {
			i++
		}
		if i == len(s) || isRegexpSpace(s[i]) {
			continue
		}
		_, size := utf8.DecodeRuneInString(s[i:])
		matches = append(matches, []int{start, i + size})
		i += size - 1
	}
	return matches
}

// mayHaveDottedAcronym is a necessary condition for nameAcronymRe: an
// uppercase letter, a dot, and another uppercase letter.
func mayHaveDottedAcronym(s string) bool {
	for i := 0; i+2 < len(s); i++ {
		if isASCIIUpper(s[i]) && s[i+1] == '.' && isASCIIUpper(s[i+2]) {
			return true
		}
	}
	return false
}

func isASCIIUpper(b byte) bool {
	return b >= 'A' && b <= 'Z'
}

// isSpecialsDir is specialsDirRe.MatchString. No name longer than "extras"
// spelled with two-byte folded letters can match.
func isSpecialsDir(segment string) bool {
	return len(segment) <= 16 && specialsDirRe.MatchString(segment)
}

// titleYearLoc locates a title-year match: the title is s[:titleEnd], the
// year's four digits start at digits, and the match ends at end.
type titleYearLoc struct {
	titleEnd, digits, end int
}

func (loc titleYearLoc) year(s string) int {
	year, _ := strconv.Atoi(s[loc.digits : loc.digits+4])
	return year
}

// matchTitleYear implements inferTitleYearRe, `^(.+?)\s*\((\d{4})\)` (squareToo
// false), and inferBracketTitleYearRe, `^(.+?)\s*[\(\[](\d{4})[\)\]]`
// (squareToo true), without backtracking. The lazy title takes the shortest
// non-empty prefix, free of newlines, after which optional \s, an opening
// bracket, four ASCII digits, and a closing bracket follow. Brackets and \s
// are ASCII, so every candidate title end is a rune boundary.
func matchTitleYear(s string, squareToo bool) (titleYearLoc, bool) {
	if !strings.Contains(s, "(") && (!squareToo || !strings.Contains(s, "[")) {
		return titleYearLoc{}, false
	}
	for open := 1; open+6 <= len(s); open++ {
		if !isTitleYearOpen(s[open], squareToo) {
			continue
		}
		digits := open + 1
		if !isASCIIDigit(s[digits]) || !isASCIIDigit(s[digits+1]) || !isASCIIDigit(s[digits+2]) || !isASCIIDigit(s[digits+3]) {
			continue
		}
		if !isTitleYearClose(s[digits+4], squareToo) {
			continue
		}
		// Only scan the separator once we know the bracket holds a year.
		// The title must keep at least one rune even when it is all spaces.
		titleEnd := open
		for titleEnd > 1 && isRegexpSpace(s[titleEnd-1]) {
			titleEnd--
		}
		if strings.Contains(s[:titleEnd], "\n") {
			return titleYearLoc{}, false
		}
		return titleYearLoc{titleEnd: titleEnd, digits: digits, end: digits + 5}, true
	}
	return titleYearLoc{}, false
}

func isTitleYearOpen(b byte, squareToo bool) bool {
	return b == '(' || (squareToo && b == '[')
}

func isTitleYearClose(b byte, squareToo bool) bool {
	return b == ')' || (squareToo && b == ']')
}

// matchTechnicalSuffix is inferTechnicalSuffixRe.MatchString.
func matchTechnicalSuffix(s string) bool {
	return mayHaveTechnicalSuffix(s) && inferTechnicalSuffixRe.MatchString(s)
}

// findInferYearBoundary is inferYearBoundaryRe.FindStringIndex.
func findInferYearBoundary(s string) []int {
	if !mayHaveReleaseYear(s) {
		return nil
	}
	return inferYearBoundaryRe.FindStringIndex(s)
}

// findTerminalMulti is inferTerminalMultiRe.FindStringIndex; the pattern is
// anchored to a trailing "multi".
func findTerminalMulti(s string) []int {
	if len(s) < 6 || !strings.EqualFold(s[len(s)-5:], "multi") {
		return nil
	}
	return inferTerminalMultiRe.FindStringIndex(s)
}

// findReversedSeasonDirectory is reversedSeasonDirectoryRe
// .FindStringSubmatchIndex; the pattern starts with a digit.
func findReversedSeasonDirectory(segment string) []int {
	if segment == "" || segment[0] < '0' || segment[0] > '9' {
		return nil
	}
	return reversedSeasonDirectoryRe.FindStringSubmatchIndex(segment)
}

// matchReleaseToken is inferReleaseTokenRe.MatchString.
func matchReleaseToken(s string) bool {
	return mayHaveReleaseToken(s) && inferReleaseTokenRe.MatchString(s)
}

// mayHaveReleaseToken is a necessary condition for inferReleaseTokenRe: each
// alternative contains one of releaseDetailNeedles.
func mayHaveReleaseToken(s string) bool {
	return releaseDetails.mayMatch(s)
}

// singleSpacedASCII reports ASCII text whose words are already separated by
// single spaces with none at either end, which strings.Fields and a
// single-space join return unchanged.
func singleSpacedASCII(value string) bool {
	for i := 0; i < len(value); i++ {
		switch b := value[i]; {
		case b >= utf8.RuneSelf, b == '\t', b == '\n', b == '\v', b == '\f', b == '\r':
			return false
		case b == ' ' && (i == 0 || i == len(value)-1 || value[i-1] == ' '):
			return false
		}
	}
	return true
}

// Each part label (cd, disc, part, pt) ends in d, c, or t, followed by
// optional separators and a digit. None of those letters folds outside ASCII.
func mayHavePresentationPart(s string) bool {
	for i := 1; i < len(s); i++ {
		if !isASCIIDigit(s[i]) {
			continue
		}
		j := i - 1
		for j >= 0 && (isDotDashUnderscore(s[j]) || isRegexpSpace(s[j])) {
			j--
		}
		if j >= 0 {
			switch lowerASCII(s[j]) {
			case 'd', 'c', 't':
				return true
			}
		}
	}
	return false
}

// requiredLiteral returns, lowercased, the longest literal that a top-level
// concatenation of re requires in every match. It panics when there is none,
// so a new edition rule without a literal word fails at start-up.
func requiredLiteral(re *regexp.Regexp) string {
	parsed, err := syntax.Parse(re.String(), syntax.Perl)
	if err != nil {
		panic(err)
	}
	parsed = parsed.Simplify()
	best := ""
	consider := func(node *syntax.Regexp) {
		if node.Op == syntax.OpLiteral && len(node.Rune) > len(best) {
			best = strings.ToLower(string(node.Rune))
		}
	}
	if parsed.Op == syntax.OpConcat {
		for _, sub := range parsed.Sub {
			consider(sub)
		}
	} else {
		consider(parsed)
	}
	if best == "" || !isASCIIText(best) {
		panic("naming: no ASCII literal in " + re.String())
	}
	return best
}
