package naming

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

const mediumIdentityConfidence = "medium"

var (
	inferBracketTitleYearRe = regexp.MustCompile(`^(.+?)\s*[\(\[](\d{4})[\)\]]`)
	nameSeparatorRe         = regexp.MustCompile(`\.+([^\s.])`)
	nameAcronymRe           = regexp.MustCompile(`\b(?:[A-Z]\.)+[A-Z]\b`)
	// Ordinary title words such as "Web" or "Extended" alone do not establish
	// a release suffix. Only technical terms delimit a yearless movie title.
	inferTechnicalSuffixRe = regexp.MustCompile(`(?i)(?:^|[ ._\-\[(])(?:[248]k|ultra[ ._-]?hd|uhd|hdr(?:10\+?)?|hdc|sdr|2160p|1080[pi]|720p|576[pi]|480[pi]|\d{3,4}x\d{3,4}|blu[ ._-]?ray|b[dr]rip|dvd[ ._-]?(?:rip|scr)|hdtv|web[ ._-]?(?:dl|rip)|hd[ ._-]?rip|remux|x26[45]|h[ .]?26[45]|hevc|avc|av1|xvid|divx|mpeg[ ._-]?[24]|aac(?:[ .]?\d[ .]?\d)?|e?ac[ ._-]?3|ddp?\d[ .]?\d|dts(?:[ ._-]?hd)?|truehd|flac|opus)(?:$|[^\p{L}\p{N}])`)
	inferYearBoundaryRe    = regexp.MustCompile(`(?:^|[^\p{L}\p{N}])[\(\[]?(?:19|20)\d{2}[\)\]]?(?:$|[^\p{L}\p{N}])`)
	inferTitleWordFormatRe = regexp.MustCompile(`(?i)^(?:[248]k|uhd|ultra[ ._-]?hd|hdr(?:10\+?)?|sdr|opus|flac|avc|blu[ ._-]?ray)$`)
	inferDiscTrackRe       = regexp.MustCompile(`(?i)^(?:(?:title\s*t?|t)\d+|vts\s*\d+\s*\d+)$`)
	inferMovieBracketRe    = regexp.MustCompile(`\[([^\[\]]+)\]`)
	inferMetadataBracketRe = regexp.MustCompile(`(?i)^(?:(?:multi(?:ple)?|dual)[ ._-]?(?:audio|subs?|subtitles?)?|[a-f0-9]{8}|字)$`)
	inferReleasePrefixRe   = regexp.MustCompile(`(?i)(?:subs|raws|encodes?|rips?|\.(?:com|net|org|mx|ag))$`)
	inferTerminalMultiRe   = regexp.MustCompile(`(?i)[ ._-]+multi$`)
)

type inferMovieStem struct {
	Title      string
	Year       int
	Remainder  string
	Confidence string
}

type InferMovieStem = inferMovieStem

// ParseInferMovieStem and ParseInferFolderTitleYear take a single file or
// folder name and parse its display text (see fspath.Display).
func ParseInferMovieStem(name string, folderTitle string, folderYear int) InferMovieStem {
	return parseInferMovieStem(fspath.Display(name), fspath.Display(folderTitle), folderYear)
}

func ParseInferFolderTitleYear(name string) (string, int, bool) {
	return parseInferFolderTitleYear(fspath.Display(name))
}

func InferTitlesCoherent(left string, right string) bool {
	return inferTitlesCoherent(left, right)
}

func parseInferMovieStem(name string, folderTitle string, folderYear int) inferMovieStem {
	surface, bracketMetadata := cleanMovieIdentitySurface(name, folderTitle)
	return parseCleanMovieStem(surface, bracketMetadata, folderTitle, folderYear)
}

func parseCleanMovieStem(surface, bracketMetadata, folderTitle string, folderYear int) inferMovieStem {
	if surface == "" {
		return inferMovieStem{}
	}
	// An undated folder with the same title corroborates words that can also
	// name a format: "Mr Holland's Opus/Mr Holland's Opus", "The UHD Journey".
	if folderYear == 0 && folderTitle != "" && onlyTitleWordFormats(surface) &&
		normalizeInferComparable(surface) == normalizeInferComparable(folderTitle) {
		return inferMovieStem{Title: surface, Remainder: bracketMetadata, Confidence: mediumIdentityConfidence}
	}
	// A number in the release suffix is not the movie's year. For example,
	// "Movie 480p 2001" names an undated movie with release metadata.
	titleSurface := surface
	remainder := bracketMetadata
	if location := movieTechnicalSuffixStart(surface); location > 0 {
		titleSurface = strings.TrimSpace(strings.TrimRight(surface[:location], " -_[({"))
		remainder = movieRemainder(surface[location:], bracketMetadata)
	}
	if location := findTerminalMulti(titleSurface); location != nil {
		remainder = movieRemainder(titleSurface[location[0]:], remainder)
		titleSurface = strings.TrimSpace(titleSurface[:location[0]])
	}
	// "Show (2005) - S01E01" dates a show title; the explicit episode after the
	// year is not a movie release suffix.
	if loc, ok := matchTitleYear(titleSurface, true); ok && !hasExplicitEpisodeToken(surface[loc.end:]) {
		year := loc.year(surface)
		title := strings.TrimRight(strings.TrimSpace(surface[:loc.titleEnd]), " -_")
		// Some renamers retain an existing bare year before adding a bracketed
		// one. Strip that duplicate only when the trusted folder corroborates
		// both the resulting title and the year, preserving numeric titles.
		if folderYear == year && endsWithDigit(title) {
			if withoutYear, ok := strings.CutSuffix(title, " "+strconv.Itoa(year)); ok &&
				strings.EqualFold(withoutYear, normalizeNameSeparators(folderTitle)) {
				title = withoutYear
			}
		}
		return inferMovieStem{
			Title:      title,
			Year:       year,
			Remainder:  movieRemainder(surface[loc.end:], bracketMetadata),
			Confidence: mediumIdentityConfidence,
		}
	}

	yearlessTitle := titleSurface
	if endsWithDigit(yearlessTitle) && inferDiscTrackRe.MatchString(yearlessTitle) {
		return inferMovieStem{}
	}
	// Keep a complete title corroborated by its folder, including numeric
	// titles such as Blade Runner 2049. An explicitly dated folder still
	// supplies its year through the normal parsing below.
	if folderYear == 0 && folderTitle != "" && normalizeInferComparable(yearlessTitle) == normalizeInferComparable(folderTitle) {
		return inferMovieStem{Title: yearlessTitle, Remainder: remainder, Confidence: mediumIdentityConfidence}
	}

	// Only a possible bare year needs tokenization and candidate scoring.
	var tokens, folderTokens []string
	if mayHaveReleaseYear(titleSurface) {
		tokens = strings.Fields(titleSurface)
		folderTokens = normalizeInferTokens(folderTitle)
	}

	bestIdx := -1
	bestScore := -1
	bestTitle := ""
	bestRemainder := ""

	for idx, token := range tokens {
		year, ok := parseInferYearToken(token)
		if !ok {
			continue
		}
		if idx+2 < len(tokens) {
			month, _ := strconv.Atoi(tokens[idx+1])
			day, _ := strconv.Atoi(tokens[idx+2])
			if month >= 1 && month <= 12 && day >= 1 && day <= 31 {
				continue
			}
		}
		titleTokens := tokens[:idx]
		if len(titleTokens) == 0 {
			continue
		}
		remainderTokens := strings.Fields(strings.Join(tokens[idx+1:], " ") + " " + remainder)
		if !inferHasSuffixEvidence(remainderTokens) {
			continue
		}

		score := inferMovieStemScore(titleTokens, remainderTokens, folderTokens, folderYear, year)
		if score > bestScore || (score == bestScore && idx > bestIdx) {
			bestIdx = idx
			bestScore = score
			bestTitle = strings.TrimRight(strings.Join(titleTokens, " "), " -_")
			bestRemainder = strings.Join(remainderTokens, " ")
		}
	}

	if bestIdx < 0 {
		if yearlessTitle != "" && remainder != "" {
			return inferMovieStem{Title: yearlessTitle, Remainder: remainder, Confidence: mediumIdentityConfidence}
		}
		return inferMovieStem{}
	}

	confidence := mediumIdentityConfidence
	if bestScore >= 6 {
		confidence = "high"
	} else if bestRemainder == "" && len(normalizeInferTokens(bestTitle)) <= 1 {
		confidence = "low"
	}

	year, _ := parseInferYearToken(tokens[bestIdx])
	return inferMovieStem{
		Title:      bestTitle,
		Year:       year,
		Remainder:  bestRemainder,
		Confidence: confidence,
	}
}

func movieRemainder(suffix, metadata string) string {
	if metadata == "" {
		return strings.TrimSpace(suffix)
	}
	return strings.TrimSpace(suffix + " " + metadata)
}

// Only bracket groups that identify release metadata are discarded. A bracket
// can be part of the title ([REC]), and parentheses can contain an alternate
// title (Run Lola Run (Lola rennt)). Neither is a reason to shorten a title.
func cleanMovieIdentitySurface(name string, folderTitle string) (string, string) {
	surface := stripInferProviderTags(name)
	var removed []string
	var matches [][]int
	if strings.Contains(surface, "[") {
		matches = inferMovieBracketRe.FindAllStringSubmatchIndex(surface, -1)
	}
	for i := len(matches) - 1; i >= 0; i-- {
		match := matches[i]
		content := surface[match[2]:match[3]]
		before := strings.TrimSpace(surface[:match[0]])
		after := strings.TrimSpace(surface[match[1]:])
		metadata := inferMetadataBracketRe.MatchString(content)
		if before == "" && after != "" {
			metadata = metadata || matchTechnicalSuffix(content) || inferReleasePrefixRe.MatchString(content) ||
				(folderTitle != "" && normalizeInferComparable(after) == normalizeInferComparable(folderTitle))
		}
		if metadata && (before != "" || after != "") {
			removed = append(removed, surface[match[0]:match[1]])
			surface = surface[:match[0]] + " " + surface[match[1]:]
		}
	}
	if len(removed) > 0 {
		surface = strings.Trim(surface, " ._-")
	}
	return normalizeNameSeparators(strings.TrimSpace(surface)), strings.Join(removed, " ")
}

// onlyTitleWordFormats reports whether every format term in a title is also an
// ordinary word ("Opus", "4K") rather than a release detail such as "1080p".
func onlyTitleWordFormats(title string) bool {
	if !mayHaveTechnicalSuffix(title) {
		return true
	}
	for _, term := range inferTechnicalSuffixRe.FindAllString(title, -1) {
		term = strings.TrimFunc(term, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
		if !inferTitleWordFormatRe.MatchString(term) {
			return false
		}
	}
	return true
}

func movieTechnicalSuffixStart(surface string) int {
	// The year only decides where to search for release details. Skip both
	// searches when no substring (including a bracket) can contain one.
	if !mayHaveTechnicalSuffix(surface) {
		return -1
	}
	// A release year is a stronger title boundary than a word that can also
	// name a format ("Mr. Holland's Opus (1995)", "The.UHD.Journey.2014").
	// Resolution, source, and codec terms before the year still end the title.
	searchFrom := 0
	if year := findInferYearBoundary(surface); year != nil && year[0] > 0 &&
		!strings.Contains(surface[:year[0]], "[") && onlyTitleWordFormats(surface[:year[0]]) {
		searchFrom = year[1]
		surface = surface[searchFrom:]
		// The only possible release term may have been in the title.
		if !mayHaveTechnicalSuffix(surface) {
			return -1
		}
	}
	location := -1
	if match := inferTechnicalSuffixRe.FindStringIndex(surface); match != nil {
		location = searchFrom + match[0]
	}
	if !strings.Contains(surface, "[") {
		return location
	}
	for _, match := range inferMovieBracketRe.FindAllStringSubmatchIndex(surface, -1) {
		if matchTechnicalSuffix(surface[match[2]:match[3]]) && (location < 0 || searchFrom+match[0] < location) {
			location = searchFrom + match[0]
		}
	}
	return location
}

func inferMovieStemScore(titleTokens []string, remainderTokens []string, folderTokens []string, folderYear int, year int) int {
	// The caller has already rejected nonempty suffixes without evidence.
	score := 1
	if len(remainderTokens) != 0 {
		score = 4
	}

	if len(folderTokens) > 0 {
		similarity := inferTokenSimilarity(titleTokens, folderTokens)
		switch {
		case similarity >= 0.999:
			score += 6
		case similarity >= 0.85:
			score += 4
		case similarity >= 0.6:
			score += 1
		}
		if folderYear != 0 && folderYear == year {
			score += 2
		}
	}

	return score
}

func inferHasSuffixEvidence(tokens []string) bool {
	if len(tokens) == 0 {
		return true
	}
	joined := strings.Join(tokens, " ")
	if matchTechnicalSuffix(joined) {
		return true
	}
	// Every token suffix of joined is a substring of it, so a release group
	// needs a dash somewhere in joined.
	hasDash := strings.Contains(joined, "-")
	for i, token := range tokens {
		if inferEditionTokenKey(token) != "" {
			return true
		}
		if matchReleaseToken(token) || (hasDash && inferLooksLikeReleaseGroup(strings.Join(tokens[i:], " "))) {
			return true
		}
	}
	return false
}

func inferLooksLikeReleaseGroup(surface string) bool {
	trimmed := strings.TrimSpace(surface)
	if trimmed == "" {
		return false
	}
	return stripVariantReleaseGroup(trimmed) != trimmed
}

func parseInferFolderTitleYear(name string) (string, int, bool) {
	surface, bracketMetadata := cleanMovieIdentitySurface(name, "")
	if surface == "" {
		return "", 0, false
	}
	// A movie folder's explicit title/year boundary is stronger than a word
	// that can also name a codec or quality, such as "Opus" or "4K". The
	// filename parser still rejects years following technical suffixes.
	if loc, ok := matchTitleYear(surface, true); ok {
		return strings.TrimSpace(surface[:loc.titleEnd]), loc.year(surface), true
	}
	if ParseFolderIDs(name) != nil {
		return strings.TrimSpace(surface), 0, true
	}
	// A release folder can identify an obfuscated or generic disc filename.
	// Require a year and release suffix before trusting a parent directory.
	if mayHaveReleaseYear(surface) {
		if stem := parseCleanMovieStem(surface, bracketMetadata, "", 0); stem.Year != 0 && stem.Remainder != "" {
			return stem.Title, stem.Year, true
		}
	}
	return strings.TrimSpace(surface), 0, false
}

func normalizeNameSeparators(name string) string {
	// Keep punctuation in human titles ("Mr. Robot", "S.H.I.E.L.D.") while
	// reading ordinary dotted release words ("Mr.Robot") and underscores.
	surface := strings.ReplaceAll(name, "_", " ")
	if !strings.Contains(surface, ".") {
		// Both patterns need a dot.
		return collapseWhitespace(surface)
	}
	var acronyms [][]int
	if mayHaveDottedAcronym(surface) {
		acronyms = nameAcronymRe.FindAllStringIndex(surface, -1)
	}
	// Dotted releases usually have one dot between each pair of words.
	// Avoid allocating a match and its indices for every separator.
	if len(acronyms) == 0 && simpleNameDots(surface) {
		return collapseWhitespace(strings.ReplaceAll(surface, ".", " "))
	}
	separators := nameSeparatorMatches(surface)
	if len(separators) == 0 {
		return collapseWhitespace(surface)
	}
	var builder strings.Builder
	builder.Grow(len(surface))
	previous, acronym := 0, 0
	for _, separator := range separators {
		builder.WriteString(surface[previous:separator[0]])
		for acronym < len(acronyms) && separator[0] >= acronyms[acronym][1] {
			acronym++
		}
		matched := surface[separator[0]:separator[1]]
		if acronym < len(acronyms) && separator[0] >= acronyms[acronym][0] {
			builder.WriteString(matched)
		} else {
			builder.WriteByte(' ')
			builder.WriteString(strings.TrimLeft(matched, "."))
		}
		previous = separator[1]
	}
	builder.WriteString(surface[previous:])
	return collapseWhitespace(builder.String())
}

func simpleNameDots(surface string) bool {
	for i := 0; i < len(surface); i++ {
		if surface[i] == '.' && (i+1 == len(surface) || surface[i+1] == '.' || isRegexpSpace(surface[i+1])) {
			return false
		}
	}
	return true
}

func normalizeInferComparable(name string) string {
	return strings.Join(normalizeInferTokens(name), " ")
}

func normalizeInferTokens(name string) []string {
	surface := stripInferProviderTags(fspath.Display(name))
	var builder strings.Builder
	builder.Grow(len(surface))
	lastComparableWasAlnum := false
	for i, r := range surface {
		if isASCIIAlnum(surface[i]) {
			builder.WriteByte(lowerASCII(surface[i]))
			lastComparableWasAlnum = true
			continue
		}
		// Only superscript and subscript digits remain after the ASCII case.
		if digit, ok := normalizeInferNumericRune(r); ok {
			if lastComparableWasAlnum {
				builder.WriteByte(' ')
			}
			builder.WriteRune(digit)
			lastComparableWasAlnum = true
			continue
		}
		r = unicode.ToLower(r)
		switch {
		case unicode.IsLetter(r):
			builder.WriteRune(r)
			lastComparableWasAlnum = true
		case r == '&':
			builder.WriteString(" and ")
			lastComparableWasAlnum = true
		case r == '\'':
			// Keep contractions and possessives together: "what's" -> "whats".
		default:
			builder.WriteByte(' ')
			lastComparableWasAlnum = false
		}
	}
	fields := strings.Fields(builder.String())
	if len(fields) == 0 {
		return nil
	}

	for len(fields) > 1 && inferIsArticle(fields[0]) {
		fields = fields[1:]
	}
	for len(fields) > 1 && inferIsArticle(fields[len(fields)-1]) {
		fields = fields[:len(fields)-1]
	}
	for i, field := range fields {
		fields[i] = normalizeInferOrdinalToken(field)
	}

	return fields
}

func normalizeInferNumericRune(r rune) (rune, bool) {
	switch r {
	case '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		return r, true
	case '⁰', '₀':
		return '0', true
	case '¹', '₁':
		return '1', true
	case '²', '₂':
		return '2', true
	case '³', '₃':
		return '3', true
	case '⁴', '₄':
		return '4', true
	case '⁵', '₅':
		return '5', true
	case '⁶', '₆':
		return '6', true
	case '⁷', '₇':
		return '7', true
	case '⁸', '₈':
		return '8', true
	case '⁹', '₉':
		return '9', true
	default:
		return 0, false
	}
}

func normalizeInferOrdinalToken(token string) string {
	switch token {
	case "i", "one", "first":
		return "1"
	case "ii", "two", "second":
		return "2"
	case "iii", "three", "third":
		return "3"
	case "iv", "four", "fourth":
		return "4"
	case "v", "five", "fifth":
		return "5"
	default:
		return token
	}
}

func inferIsArticle(token string) bool {
	switch token {
	case "the", "a", "an":
		return true
	default:
		return false
	}
}

func inferTokenSimilarity(left []string, right []string) float64 {
	if len(left) == 0 || len(right) == 0 {
		return 0
	}
	leftSet := make(map[string]struct{}, len(left))
	rightSet := make(map[string]struct{}, len(right))
	for _, token := range left {
		if token != "" {
			leftSet[token] = struct{}{}
		}
	}
	for _, token := range right {
		if token != "" {
			rightSet[token] = struct{}{}
		}
	}
	if len(leftSet) == 0 || len(rightSet) == 0 {
		return 0
	}
	intersection := 0
	union := len(leftSet)
	for token := range rightSet {
		if _, ok := leftSet[token]; ok {
			intersection++
			continue
		}
		union++
	}
	return float64(intersection) / float64(union)
}

func inferTitlesCoherent(left string, right string) bool {
	leftTitle := StripComparisonSafeEditionSuffix(left)
	if left == right {
		// At least one token must survive. Article and ordinal normalization
		// never remove the last word, so stop at its first contributing rune.
		for _, r := range stripInferProviderTags(fspath.Display(leftTitle)) {
			if r == '&' || unicode.IsLetter(unicode.ToLower(r)) {
				return true
			}
			if _, ok := normalizeInferNumericRune(r); ok {
				return true
			}
		}
		return false
	}
	leftTokens := normalizeInferTokens(leftTitle)
	rightTokens := normalizeInferTokens(StripComparisonSafeEditionSuffix(right))
	if len(leftTokens) == 0 || len(rightTokens) == 0 {
		return false
	}
	if slices.Equal(leftTokens, rightTokens) {
		return true
	}
	return inferTokenSimilarity(leftTokens, rightTokens) >= 0.85
}

func parseInferYearToken(token string) (int, bool) {
	if len(token) == 6 {
		if (token[0] == '(' && token[5] == ')') || (token[0] == '[' && token[5] == ']') {
			token = token[1:5]
		}
	}
	if len(token) != 4 {
		return 0, false
	}
	year, err := strconv.Atoi(token)
	if err != nil {
		return 0, false
	}
	if !isReleaseYear(year) {
		return 0, false
	}
	return year, true
}

func isReleaseYear(number int) bool {
	return number >= 1900 && number <= 2099
}
