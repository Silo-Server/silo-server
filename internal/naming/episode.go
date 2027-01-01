package naming

import (
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

var (
	labeledEpisodeRe         = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}])s(?:eason)?[ ._-]*(\d{1,4})[ ._-]*(?:e(?:p(?:isode)?)?[ ._-]*|x[ ._-]*e?[ ._-]*)(\d+)`)
	attachedEpisodeRe        = regexp.MustCompile(`(?i)(?:\p{L}s(\d{2})e(\d{2,3})(?:$|\D)|(?:^|[^\p{L}\p{N}])s(\d{2})e(\d{2,3})\p{L})`)
	continuedEpisodeRe       = regexp.MustCompile(`(?i)^[ ._-]*(?:s\d{1,4}[ ._-]*)?ep?\d`)
	xEpisodeRe               = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}])(\d{1,4})x(?:e)?(\d+)`)
	episodeOnlyRe            = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}])e(?:p(?:isode)?)?[ ._-]*(\d+)`)
	leadingEpisodeRe         = regexp.MustCompile(`^\s*(\d+)(?:[ ._-]+|$)`)
	bracketEpisodeRe         = regexp.MustCompile(`\[(\d{1,5})\]`)
	trailingEpisodeRe        = regexp.MustCompile(`(?:[ ._-])(\d{1,5})(?:v\d+)?(?:$|[ ._\[(-])`)
	compactEpisodeRe         = regexp.MustCompile(`(?:^|[._])(\d{3})(?:$|[ ._-])`)
	dashEpisodeRe            = regexp.MustCompile(`^(\d)-(\d{2})(?:$|[ ._-])`)
	seasonEpisodeDashRe      = regexp.MustCompile(`^\d-\d{2}(?:$|[ ._-])`)
	technicalXTokenRe        = regexp.MustCompile(`(?:(?:^|[^\p{L}\p{N}])(?:\d{3,4}x\d{2,4}|3x2|4x3|16x9|16x10|21x9)|\d\.\d+x(?:\d|26[45]))[ ._]*$`)
	aspectRatioRe            = regexp.MustCompile(`^(?:3x2|4x3|16x9|16x10|21x9)$`)
	titleYearAfterRe         = regexp.MustCompile(`[\(\[](?:19|20)\d{2}[\)\]]|^[ ._-]+(?:19|20)\d{2}(?:$|[ ._\-\[(])`)
	episodeFieldEndRe        = regexp.MustCompile(`^(?:-\d+)?(?:\s*$|\s*[\[(]|\s+-\s)`)
	leadingEpisodeSuffixRe   = regexp.MustCompile(`^\s*(?:$|[\[(]|-\s|-\d+(?:$|[\s\[(]))`)
	dayFirstDateRe           = regexp.MustCompile(`(?:^|[^0-9])\d{1,2}[-._ ]\d{1,2}[-._ ]\d{4}(?:$|[^0-9])`)
	unhandledEpisodePrefixRe = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}])(?:s?\d+x\d+|s(?:eason)?[ ._-]*\d+)[ ._-]*$`)
	episodeTechnicalRe       = regexp.MustCompile(`(?i)(?:^|[ ._[(\-])(?:\d{3,4}[pi]|web[ ._-]?dl|webrip|bluray|blu[ ._-]?ray|bdrip|dvdrip|hdtv|pdtv|x26[45]|h[ .]?26[45]|hevc|av1|aac|eac3|ac3|ddp|dts|truehd|flac|opus|nvenc)(?:$|[ ._\])\-]|[0-9])`)
	leadingGroupRe           = regexp.MustCompile(`^\[[^\]]+\]\s*`)

	episodeCoordinatePatterns = []*regexp.Regexp{labeledEpisodeRe, xEpisodeRe}
)

// mayMatchXEpisode reports a digit, an x, and then a digit or an e and a
// digit, which every xEpisodeRe match contains.
func mayMatchXEpisode(name string) bool {
	for i := 0; i+2 < len(name); i++ {
		if !isASCIIDigit(name[i]) || (name[i+1] != 'x' && name[i+1] != 'X') {
			continue
		}
		next := name[i+2]
		if isASCIIDigit(next) || ((next == 'e' || next == 'E') && i+3 < len(name) && isASCIIDigit(name[i+3])) {
			return true
		}
	}
	return false
}

// labeledEpisodeStart returns the first possible start of labeledEpisodeRe,
// including its leading separator.
// Leave a folded long S or a non-ASCII word boundary to the full pattern.
func labeledEpisodeStart(name string) int {
	if strings.Contains(name, "ſ") {
		return 0
	}
	for i := 0; i < len(name); i++ {
		if (name[i] != 's' && name[i] != 'S') || (i > 0 && isASCIIAlnum(name[i-1])) {
			continue
		}
		if i > 0 && name[i-1] >= utf8.RuneSelf {
			return 0
		}
		if separatorsThenDigit(name, i+1) ||
			(i+6 <= len(name) && strings.EqualFold(name[i+1:i+6], "eason") && separatorsThenDigit(name, i+6)) {
			return max(0, i-1)
		}
	}
	return -1
}

func digitRunEnd(name string, start int) int {
	for start < len(name) && isASCIIDigit(name[start]) {
		start++
	}
	return start
}

// Every episodeOnlyRe match has a word-initial E followed by P or by
// optional separators and a number.
func mayMatchEpisodeOnly(name string) bool {
	for i := 0; i+1 < len(name); i++ {
		if lowerASCII(name[i]) == 'e' && (i == 0 || !isASCIIAlnum(name[i-1])) &&
			(lowerASCII(name[i+1]) == 'p' || separatorsThenDigit(name, i+1)) {
			return true
		}
	}
	return false
}

// The year in a day-first date follows a month digit and a separator.
func mayHaveDayFirstDate(name string) bool {
	for i := 4; i+4 <= len(name); i++ {
		if isAirDateSeparator(name[i-1]) && isASCIIDigit(name[i-2]) && isShortDigits(name[i:i+4]) {
			return true
		}
	}
	return false
}

func separatorsThenDigit(name string, i int) bool {
	for i < len(name) && (name[i] == ' ' || name[i] == '.' || name[i] == '_' || name[i] == '-') {
		i++
	}
	return i < len(name) && isASCIIDigit(name[i])
}

func isASCIIAlnum(b byte) bool {
	return isASCIIDigit(b) || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func findBracketEpisode(name string) []int {
	if !strings.Contains(name, "[") {
		return nil
	}
	return bracketEpisodeRe.FindStringSubmatchIndex(name)
}

func findDashEpisode(name string) []int {
	if len(name) < 4 || !isASCIIDigit(name[0]) || name[1] != '-' {
		return nil
	}
	return dashEpisodeRe.FindStringSubmatchIndex(name)
}

func findEpisodeTechnical(name string) []int {
	if !mayHaveEpisodeTechnicalTerm(name) {
		return nil
	}
	return episodeTechnicalRe.FindStringIndex(name)
}

// findTitleYearAfter is titleYearAfterRe.FindStringIndex(rest), skipped when
// the caller's title is not empty, the only case that reads the result.
func findTitleYearAfter(title, rest string) []int {
	if title != "" || !mayHaveReleaseYear(rest) {
		return nil
	}
	return titleYearAfterRe.FindStringIndex(rest)
}

func findLeadingGroup(prefix string) []int {
	if !strings.HasPrefix(prefix, "[") {
		return nil
	}
	return leadingGroupRe.FindStringIndex(prefix)
}

type episodeToken struct {
	season, episode int
	seasonKnown     bool
	compact         bool
	seriesTitle     string
	episodeEnd      int
	start, end      int
}

// parseEpisodeToken is shared by classification, episode linking, and title
// evidence. Unlabeled numbers need either a containing season directory or an
// explicitly declared series library. They never classify files in mixed or
// movie libraries by themselves.
// rootRelative reports that directories start directly in a configured library
// folder, so the first one may be the show itself.
func parseEpisodeToken(name string, directories []string, rootRelative, allowNumericSeason bool, allowUnseasoned ...bool) (episodeToken, bool) {
	token, ok := parseSeparatedEpisodeToken(name, directories, rootRelative, allowNumericSeason, allowUnseasoned...)
	if ok {
		return token, true
	}
	return attachedEpisodeToken(name, directories, rootRelative, allowNumericSeason, allowUnseasoned...)
}

// attachedEpisodeToken reads a code written against a word, as in
// nflx-gormitis01e01-1080p and Show.S01E11German. It is weaker than every other
// form: it needs a series library or a season folder, and can't contradict the
// season folder the file is in. It isn't read from an extra's name, from the
// episode title of a dated name, or from a name with a second episode
// (Show.S01E01S01E02, Show.S01E01E02German), where reading one would hide the
// other.
func attachedEpisodeToken(name string, directories []string, rootRelative, allowNumericSeason bool, allowUnseasoned ...bool) (episodeToken, bool) {
	if countEpisodeCodes(name) != 1 {
		return episodeToken{}, false
	}
	match := attachedEpisodeRe.FindStringSubmatchIndex(name)
	if match == nil || !hasSeriesContext(name, directories, rootRelative, allowNumericSeason, allowUnseasoned...) {
		return episodeToken{}, false
	}
	if match[2] < 0 {
		match = []int{match[0], match[1], match[6], match[7], match[8], match[9]}
	}
	// Only a date before the code counts: DD5.1.1080p looks like one too.
	dated := inDatedEpisodeTitle(name, match[2]) || dayFirstDateRe.MatchString(name[:match[2]-1])
	if _, extra := ParseExtraSuffix(name + ".mkv"); extra || dated {
		return episodeToken{}, false
	}
	season, _ := strconv.Atoi(name[match[2]:match[3]])
	if _, folder, numbered := scanSeasonStructure(directories, name, "", allowNumericSeason, rootRelative); numbered && folder != season {
		return episodeToken{}, false
	}
	token := finishEpisodeToken(name, episodeToken{season: season, seasonKnown: true, episode: parseEpisodeNumber(name[match[4]:match[5]]), start: match[2] - 1, end: match[5]})
	if continuedEpisodeRe.MatchString(name[token.end:]) {
		return episodeToken{}, false
	}
	return token, true
}

// countEpisodeCodes counts s, two digits, e and two digits, which every
// attachedEpisodeRe match contains.
func countEpisodeCodes(name string) int {
	codes := 0
	for i := 0; i+6 <= len(name); i++ {
		if lowerASCII(name[i]) == 's' && isShortDigits(name[i+1:i+3]) && lowerASCII(name[i+3]) == 'e' && isShortDigits(name[i+4:i+6]) {
			codes++
		}
	}
	return codes
}

// parseSeparatedEpisodeToken is parseEpisodeToken for numbers that stand apart
// from the words around them.
func parseSeparatedEpisodeToken(name string, directories []string, rootRelative, allowNumericSeason bool, allowUnseasoned ...bool) (episodeToken, bool) {
	bracketWeighed := false
	// Every episode form below reads digits.
	if !hasASCIIDigit(name) {
		return episodeToken{}, false
	}
	for _, pattern := range episodeCoordinatePatterns {
		offset := 0
		if pattern == labeledEpisodeRe {
			offset = labeledEpisodeStart(name)
			if offset < 0 {
				continue
			}
		} else if !mayMatchXEpisode(name) {
			continue
		}
		for offset < len(name) {
			match := pattern.FindStringSubmatchIndex(name[offset:])
			if match == nil {
				break
			}
			for i := range match {
				match[i] += offset
			}
			offset = match[5]
			if pattern == labeledEpisodeRe {
				// Keep the last digit so ^ cannot match an adjacent S after a rejected number.
				offset--
			}
			season, _ := strconv.Atoi(name[match[2]:match[3]])
			if (pattern == xEpisodeRe && (!validXEpisodeCoordinate(name, match) || inDatedEpisodeTitle(name, match[2]))) || !episodePartBoundary(name, match[5]) {
				continue
			}
			// A bare aspect ratio (Movie.Name.16x9) is a coordinate only in a
			// season folder or a series library.
			if pattern == xEpisodeRe && aspectRatioRe.MatchString(name[match[2]:match[5]]) && !hasSeriesContext(name, directories, rootRelative, allowNumericSeason, allowUnseasoned...) {
				continue
			}
			open, closed, bracketed := 0, 0, false
			if pattern == xEpisodeRe {
				open, closed, bracketed = bracketedCoordinate(name, match[2], match[5])
			}
			if bracketed {
				// Only the first bracketed code is weighed: a later one has the
				// same earlier text before it. Weighing each would re-parse
				// every prefix once per bracket in the name.
				if bracketWeighed {
					continue
				}
				bracketWeighed = true
				// A bracketed code after an episode number belongs to the
				// episode title: Show - 03 - Title (2x14). A number that is the
				// show folder's title is not one: 24/Season 1/24 [1x02].
				if earlier, found := parseSeparatedEpisodeToken(name[:open], directories, rootRelative, allowNumericSeason, true); found && earlier.episode > 0 && !namesShowFolder(name[:open], name, directories, rootRelative, allowNumericSeason) {
					continue
				}
			}
			// The brackets of Show ( 1x02 ) - Title belong to the coordinate,
			// not to the show or episode title around it.
			start := match[0]
			if bracketed {
				start = open
			}
			maxDigits := maxEpisodeNumberDigits
			if pattern == labeledEpisodeRe && match[5]-match[4] > maxEpisodeNumberDigits {
				// A name that also carries an air date links by that date.
				if date, _ := parseAirDate(name); date == "" {
					maxDigits = maxLabeledEpisodeNumberDigits
				}
			}
			episode := parseEpisodeNumberUpTo(name[match[4]:match[5]], maxDigits)
			token := finishEpisodeToken(name, episodeToken{season: season, seasonKnown: true, episode: episode, start: start, end: match[5]})
			if bracketed {
				token.end = closed
			}
			return token, true
		}
	}

	season, hasSeason := 0, false
	showDirectory := ""
	if len(directories) > 0 {
		parent := strings.TrimSpace(directories[len(directories)-1])

		// A season's trailer/extra directories cannot supply missing episode
		// coordinates, even inside a declared series library.
		if !hasASCIIDigit(parent) {
			label := seasonLabelSeparators.Replace(strings.ToLower(parent))
			_, exactExtra := extraSuffixKinds[label]
			_, pluralExtra := extraSuffixKinds[strings.TrimSuffix(label, "s")]
			if exactExtra || pluralExtra {
				return episodeToken{}, false
			}
		}
		season, hasSeason, showDirectory = folderSeason(name, directories, rootRelative, allowNumericSeason)
	}
	unseasoned := len(allowUnseasoned) > 0 && allowUnseasoned[0]
	if !hasSeason && !unseasoned {
		return episodeToken{}, false
	}
	if date, _ := parseAirDate(name); date != "" || (mayHaveDayFirstDate(name) && dayFirstDateRe.MatchString(name)) {
		return episodeToken{}, false
	}
	makeToken := func(start, end int, episode int) episodeToken {
		return finishEpisodeToken(name, episodeToken{season: season, seasonKnown: hasSeason, episode: episode, start: start, end: end})
	}
	var episodeOnlyMatches [][]int
	if mayMatchEpisodeOnly(name) {
		episodeOnlyMatches = episodeOnlyRe.FindAllStringSubmatchIndex(name, -1)
	}
	for _, match := range episodeOnlyMatches {
		if compact := compactEpisodeMatch(name); compact != nil && compact[3] <= match[0] {
			prefix := strings.ToLower(strings.ReplaceAll(name[compact[3]:match[2]], " ", ""))
			if prefix == "-e" || prefix == "_e" {
				return parseCompactEpisode(name, compact, season, hasSeason), true
			}
		}
		if prefix := name[:match[0]]; hasASCIIDigit(prefix) && unhandledEpisodePrefixRe.MatchString(prefix) && (name[match[0]] == '-' || !technicalXTokenRe.MatchString(prefix)) {
			// A rejected strong coordinate cannot acquire a different season
			// through the weaker episode-only interpretation. A resolution,
			// aspect ratio, or audio layout (1920x1080, 16x9, 2.0x2) was never
			// a coordinate, unless a dash attaches the marker as a range
			// (1920x1080-E15).
			return episodeToken{}, false
		}
		if episodePartBoundary(name, match[3]) {
			return makeToken(match[0], match[3], parseEpisodeNumber(name[match[2]:match[3]])), true
		}
	}
	// Ignore technical metadata when considering unlabeled numbers. Audio
	// layouts such as AAC5.1 must not replace the episode preceding them.
	if cut := technicalMetadataStart(name); cut >= 0 {
		name = name[:cut]
	}
	if !hasASCIIDigit(name) {
		return episodeToken{}, false
	}
	if match := findBracketEpisode(name); match != nil {
		return makeToken(match[0], match[1], parseEpisodeNumber(name[match[2]:match[3]])), true
	}
	if match := findDashEpisode(name); match != nil {
		season, _ := strconv.Atoi(name[match[2]:match[3]])
		return finishEpisodeToken(name, episodeToken{season: season, seasonKnown: true, episode: parseEpisodeNumber(name[match[4]:match[5]]), start: match[0], end: match[5]}), true
	}
	if match := compactEpisodeMatch(name); match != nil {
		return parseCompactEpisode(name, match, season, hasSeason), true
	}
	if token, ok := delimitedEpisodeToken(name, showDirectory, makeToken); ok {
		return token, true
	}
	trailing := func() (episodeToken, bool) {
		// A show title followed by a number is common in anime and disc rips.
		// Prefer the last candidate so numbers inside a series title are kept.
		// Candidates may share a separator (The 100 05), so each search resumes
		// after the previous number rather than after its trailing separator.
		var matches [][]int
		for offset := 0; offset < len(name); {
			match := trailingEpisodeRe.FindStringSubmatchIndex(name[offset:])
			if match == nil {
				break
			}
			for j := range match {
				match[j] += offset
			}
			matches = append(matches, match)
			offset = match[3]
		}
		for i := len(matches) - 1; i >= 0; i-- {
			match := matches[i]
			digits := name[match[2]:match[3]]
			number := parseEpisodeNumber(digits)
			if insideReleaseTag(name, match[2]) || number == 0 || (number >= 1928 && number <= 2500) || strings.Trim(name[:match[0]], " ._-") == "" {
				continue
			}
			// A number that completes the show folder's title (The 100,
			// Room 104) names the show, not the episode.
			if completesShowTitle(name[:match[3]], showDirectory) {
				continue
			}
			if !episodeNumberBoundary(name, match[3]) {
				continue
			}
			return makeToken(match[0], match[3], number), true
		}
		return episodeToken{}, false
	}
	if match := leadingEpisodeRe.FindStringSubmatchIndex(name); match != nil {
		digits := name[match[2]:match[3]]
		// A leading year is usually a title or a daily episode date. An
		// explicit E marker remains available for a four-digit episode.
		if len(digits) < 4 && episodeNumberBoundary(name, match[3]) {
			// "90 Day Show 01" repeats the show title; its first number is
			// the episode only when no later number follows ("24 Title").
			if startsWithShowTitle(name, showDirectory) {
				if token, ok := trailing(); ok {
					return token, true
				}
			}
			return makeToken(match[0], match[3], parseEpisodeNumber(digits)), true
		}
	}
	return trailing()
}

// hasSeriesContext reports whether a file sits in a season folder or a
// declared series library.
func hasSeriesContext(name string, directories []string, rootRelative, allowNumericSeason bool, allowUnseasoned ...bool) bool {
	if len(allowUnseasoned) > 0 && allowUnseasoned[0] {
		return true
	}
	if len(directories) == 0 {
		return false
	}
	showDirectory := ""
	if len(directories) > 1 {
		showDirectory = directories[len(directories)-2]
	}
	parent := directories[len(directories)-1]
	topLevel := rootRelative && len(directories) == 1 && mayBeShowFolder(parent, name)
	_, ok := seasonDirectoryNumber(parent, showDirectory, allowNumericSeason, topLevel)
	return ok
}

// inDatedEpisodeTitle reports whether an NxM coordinate starting at index sits
// in the episode title of a dated name ("Show - 2016-10-25 - Title 2x4") rather
// than directly after the date ("Show - 2024-10-01 - 2024x246").
func inDatedEpisodeTitle(name string, index int) bool {
	i := airDateOffset(name)
	return i >= 0 && index > i+10 && strings.Trim(name[i+10:index], " ._-") != ""
}

// delimitedEpisodeToken reads "Show - 05 - Part 2" and "05 - Title", where a
// spaced dash separates the episode number from the show and episode titles.
// The first such number wins: later numbers belong to the episode title. See
// yieldsToLaterEpisode for numbers that belong to the show instead.
func delimitedEpisodeToken(name, showDirectory string, makeToken func(start, end, episode int) episodeToken) (episodeToken, bool) {
	var candidates [][2]int
	for i := 0; i < len(name); {
		if !isASCIIDigit(name[i]) {
			i++
			continue
		}
		start, end := i, digitRunEnd(name, i)
		i = end
		number := parseEpisodeNumber(name[start:end])
		after := episodeVersionEnd(name, end)
		if number == 0 || (number >= 1928 && number <= 2500) || insideReleaseTag(name, start) ||
			seasonEpisodeDashRe.MatchString(name[start:]) {
			continue
		}
		if start == 0 {
			// "9-1-1" and "90 Day Show" are titles, and a leading four-digit
			// number is usually a year.
			if end-start >= 4 || !leadingEpisodeSuffixRe.MatchString(name[after:]) {
				continue
			}
		} else {
			before := strings.TrimRight(name[:start], " ")
			if len(before) < 2 || before[len(before)-1] != '-' || !unicode.IsSpace(rune(before[len(before)-2])) {
				continue
			}
			if after < len(name) && !strings.ContainsRune(" \t-[(", rune(name[after])) {
				continue
			}
		}
		candidates = append(candidates, [2]int{start, end})
	}
	for i, candidate := range candidates {
		if i+1 < len(candidates) && yieldsToLaterEpisode(name, candidate, candidates[i+1], showDirectory) {
			continue
		}
		return makeToken(candidate[0], candidate[1], parseEpisodeNumber(name[candidate[0]:candidate[1]])), true
	}
	return episodeToken{}, false
}

// yieldsToLaterEpisode reports a number that belongs to the show rather than
// the episode: one completing the show folder's title ("24 - 05",
// "Mission - 3 - 05"), a leading number at a library root, or a season digit
// before a zero-padded episode ("Show - 1 - 05"). It yields only to a number
// that ends the field; "24 - 12-00 AM" is episode 24 with a time as its title.
func yieldsToLaterEpisode(name string, candidate, later [2]int, showDirectory string) bool {
	if !episodeFieldEndRe.MatchString(name[episodeVersionEnd(name, later[1]):]) {
		return false
	}
	return (candidate[0] == 0 && showDirectory == "") ||
		completesShowTitle(name[:candidate[1]], showDirectory) ||
		(candidate[1]-candidate[0] == 1 && name[later[0]] == '0')
}

func showFolderTitle(showDirectory string) string {
	title, _ := parseTitleYearCandidate(filepath.Base(showDirectory))
	return normalizeInferComparable(title)
}

func completesShowTitle(prefix, showDirectory string) bool {
	title := showFolderTitle(showDirectory)
	return title != "" && normalizeInferComparable(prefix) == title
}

// folderSeason reads the season a file's folder names, and finds its show
// folder: the folder itself, or the one above a season folder.
func folderSeason(name string, directories []string, rootRelative, allowNumericSeason bool) (season int, ok bool, showDirectory string) {
	if len(directories) == 0 {
		return 0, false, ""
	}
	parent := strings.TrimSpace(directories[len(directories)-1])
	if len(directories) > 1 {
		showDirectory = directories[len(directories)-2]
	}
	topLevel := rootRelative && len(directories) == 1 && mayBeShowFolder(parent, name)
	season, ok = seasonDirectoryNumber(parent, showDirectory, allowNumericSeason, topLevel)
	if !ok {
		showDirectory = parent
	}
	return season, ok, showDirectory
}

// namesShowFolder reports a prefix that is only the title of the file's show
// folder, as "24 " is in 24/Season 1/24 [1x02]. A season folder is not the
// show's: "03 " in Show/03/03 (2x14) is an episode number.
func namesShowFolder(prefix, name string, directories []string, rootRelative, allowNumericSeason bool) bool {
	_, _, showDirectory := folderSeason(name, directories, rootRelative, allowNumericSeason)
	return completesShowTitle(prefix, showDirectory)
}

func startsWithShowTitle(name, showDirectory string) bool {
	title := showFolderTitle(showDirectory)
	comparable := normalizeInferComparable(name)
	return title != "" && (comparable == title || strings.HasPrefix(comparable, title+" "))
}

// technicalMetadataStart finds where release details begin. A format word
// before any number can belong to the show title (Opus.COLORs - 02).
func technicalMetadataStart(name string) int {
	if !mayHaveEpisodeTechnicalTerm(name) {
		return -1
	}
	for _, match := range episodeTechnicalRe.FindAllStringIndex(name, -1) {
		term := strings.TrimFunc(name[match[0]:match[1]], func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
		if strings.ContainsAny(name[:match[0]], "0123456789") || !inferTitleWordFormatRe.MatchString(term) {
			return match[0]
		}
	}
	return -1
}

// hasExplicitEpisodeToken reports a labeled coordinate such as S01E01 or 1x01.
// Without series context, unlabeled numbers are not episode evidence.
func hasExplicitEpisodeToken(name string) bool {
	_, ok := parseEpisodeToken(name, nil, false, false)
	return ok
}

func insideReleaseTag(name string, index int) bool {
	prefix := name[:index]
	return strings.LastIndex(prefix, "[") > strings.LastIndex(prefix, "]") || strings.LastIndex(prefix, "(") > strings.LastIndex(prefix, ")")
}

// bracketedCoordinate reports a bracket or parenthesis that holds only the
// text from start to end, as in [1x02] or ( 1x02 ). open is the index of its
// opening character and closed the index after its closing one.
func bracketedCoordinate(name string, start, end int) (open, closed int, ok bool) {
	before := strings.TrimRight(name[:start], " ")
	after := strings.TrimLeft(name[end:], " ")
	if before == "" || after == "" {
		return 0, 0, false
	}
	if opening, closing := before[len(before)-1], after[0]; (opening == '[' && closing == ']') || (opening == '(' && closing == ')') {
		return len(before) - 1, len(name) - len(after) + 1, true
	}
	return 0, 0, false
}

func validXEpisodeCoordinate(name string, match []int) bool {
	// The x form can describe audio layouts (AAC 2.0x2, DD5.1x264) and
	// dimensions (2048x1080). Explicit S/E markers have no such ambiguity and
	// support long-running shows with season numbers above 199.
	start := match[2]
	episode := name[match[4]:match[5]]
	number, _ := strconv.Atoi(episode)
	// Release tags and aspect ratios before release details describe the
	// video: [16x9 1080p], Movie.4x3.DVDRip. A tag holding only a coordinate
	// with a two-digit episode labels the episode ([1x02], (1x02)); a shorter
	// one is more often a ratio or part of a title ([2x1], (4x4)). Aspect
	// ratios stay rejected ([16x10]), as does a tag inside another one
	// ([WEB-DL (1x02)]), and the picture size checks below still apply
	// ([1920x1080]).
	open, closed, bracketed := bracketedCoordinate(name, start, match[5])
	if bracketed {
		if len(episode) < 2 || aspectRatioRe.MatchString(strings.ToLower(name[start:match[5]])) || insideReleaseTag(name, open) {
			return false
		}
	} else if insideReleaseTag(name, start) {
		return false
	}
	if aspectRatioRe.MatchString(name[start:match[5]]) {
		// An aspect ratio yields to release details or an explicit episode
		// marker after it: Show.16x9.E02 is episode 2 of its season folder.
		if technical := findEpisodeTechnical(name[match[5]:]); technical != nil && technical[0] <= 1 {
			return false
		}
		if episodeOnlyRe.MatchString(name[match[5]:]) {
			return false
		}
	}
	// Audio layouts and aspect ratios put a decimal before a one-digit count
	// or codec: 2.0x2, 5.1x264, 2.35x1. Show names ending in a digit
	// (Babylon.5.1x01) do not.
	if start >= 2 && name[start-1] == '.' && isASCIIDigit(name[start-2]) && (start == 2 || !isASCIIDigit(name[start-3])) &&
		(len(episode) == 1 || number == 264 || number == 265) {
		return false
	}
	// A leading NxM followed by a release year is a title: 10x10 (2018),
	// 4x4.2019, 10x10 - 2018, [10x10] (2018). After a bracketed code the year
	// has to come next: [1x02] - Arrival (2018) is an episode.
	title, rest := strings.Trim(name[:start], " ._-"), name[match[5]:]
	if bracketed {
		title, rest = strings.Trim(name[:start], " ._-[("), name[closed:]
	}
	if year := findTitleYearAfter(title, rest); title == "" && year != nil && (!bracketed || strings.Trim(rest[:year[0]], " ._-") == "") {
		return false
	}
	season, _ := strconv.Atoi(name[start:match[3]])
	// A three-digit width with a multi-digit height describes a picture size
	// (128x96, 176x144, 720x480), but a year-numbered season keeps its day
	// count (2024x246); see below.
	if match[3]-start >= 3 && len(episode) >= 2 && !yearSeasonDay(season, number) {
		return false
	}
	if season < 200 {
		return true
	}
	return len(episode) <= 3 && yearSeasonDay(season, number)
}

// yearSeasonDay reports a year-numbered season coordinate. Such seasons start
// with the first year supported by metadata and hold at most one episode per
// day.
func yearSeasonDay(season, episode int) bool {
	return season >= 1928 && season <= 2500 && episode <= 366
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func episodeNumberBoundary(name string, end int) bool {
	// Anime batches sometimes mark the last episode as E40END.
	if len(name)-end >= 3 && strings.EqualFold(name[end:end+3], "end") {
		if end+3 == len(name) {
			return true
		}
		next, _ := utf8.DecodeRuneInString(name[end+3:])
		if !unicode.IsLetter(next) && !unicode.IsDigit(next) {
			return true
		}
	}
	if episodeVersionEnd(name, end) != end {
		return true
	}
	if end == len(name) {
		return true
	}
	r, _ := utf8.DecodeRuneInString(name[end:])
	if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
		return true
	}
	// Adjacent explicit markers are multi-episode forms (E01E02, 1x02x03).
	return (r == 'e' || r == 'E' || r == 'x' || r == 'X') && end+1 < len(name) && name[end+1] >= '0' && name[end+1] <= '9'
}

func episodePartBoundary(name string, end int) bool {
	if episodeNumberBoundary(name, end) {
		return true
	}
	if end >= len(name) {
		return false
	}
	r, _ := utf8.DecodeRuneInString(name[end:])
	// A single ASCII letter can label a split episode (E01a). Do not
	// accept a word attached to the number as episode evidence.
	if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
		if end+1 == len(name) {
			return true
		}
		next, _ := utf8.DecodeRuneInString(name[end+1:])
		if !unicode.IsLetter(next) && !unicode.IsDigit(next) {
			return true
		}
	}
	return false
}

func episodeVersionEnd(name string, end int) int {
	if end+1 >= len(name) || (name[end] != 'v' && name[end] != 'V') {
		return end
	}
	position := digitRunEnd(name, end+1)
	if position == end+1 {
		return end
	}
	if position < len(name) {
		r, _ := utf8.DecodeRuneInString(name[position:])
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return end
		}
	}
	return position
}

func finishEpisodeToken(name string, token episodeToken) episodeToken {
	token.seriesTitle = cleanEpisodeSeriesTitle(name[:token.start])
	// Only a long first number can continue with one: in S01E05 E1234567 the
	// second is a checksum.
	firstDigit := token.end
	for firstDigit > token.start && isASCIIDigit(name[firstDigit-1]) {
		firstDigit--
	}
	maxMarkedDigits := max(maxEpisodeNumberDigits, token.end-firstDigit)
	token.end = episodeVersionEnd(name, token.end)
	allowX := strings.ContainsAny(name[token.start:token.end], "xX")
	for token.episode > 0 {
		end, number, ok := nextEpisodeInRange(name, token.end, token.season, allowX, maxMarkedDigits)
		if ok && token.compact && number >= 100 && number <= 999 && !strings.ContainsAny(name[token.end:end], "sSeExX") {
			if number/100 != token.season {
				break
			}
			number %= 100
		}
		if !ok || number <= token.episode || number <= token.episodeEnd {
			break
		}
		token.end = end
		token.episodeEnd = number
	}
	return token
}

func cleanEpisodeSeriesTitle(prefix string) string {
	prefix = strings.Trim(prefix, " ._-")
	// Release-group prefixes are not part of the series identity. Retain a
	// final bracketed name, as used by some anime release conventions.
	for match := findLeadingGroup(prefix); match != nil && match[1] < len(prefix); match = findLeadingGroup(prefix) {
		prefix = strings.TrimSpace(prefix[match[1]:])
	}
	prefix = strings.Trim(prefix, " []_.-")
	return normalizeNameSeparators(prefix)
}

// nextEpisodeInRange only reads a continuation immediately after the previous
// number. A number later in an episode title or a resolution is never a range.
// maxMarkedDigits bounds a number after an E.
func nextEpisodeInRange(name string, offset int, season int, allowX bool, maxMarkedDigits int) (int, int, bool) {
	position := offset
	for position < len(name) && name[position] == ' ' {
		position++
	}
	spaced := position != offset
	separator := false
	separatorByte := byte(0)
	if position < len(name) && (name[position] == '-' || name[position] == '_') {
		separator = true
		separatorByte = name[position]
		position++
		beforeSpace := position
		for position < len(name) && name[position] == ' ' {
			position++
		}
		spaced = spaced || position != beforeSpace
	}
	if position >= len(name) {
		return 0, 0, false
	}
	marked := false
	marker := byte(0)
	if strings.ContainsRune("sSeExX", rune(name[position])) {
		marked = true
		marker = name[position]
		// An x264/x265 codec after an E-style coordinate is not another
		// episode. X continuations belong to the x-coordinate convention.
		if (marker == 'x' || marker == 'X') && !allowX {
			return 0, 0, false
		}
		position++
	}
	start := position
	position = digitRunEnd(name, position)
	if position == start {
		return 0, 0, false
	}
	number := parseMarkedEpisodeNumber(marker, name[start:position], maxMarkedDigits)
	// A separated x264/x265 token names a codec even after an x-style
	// coordinate. Adjacent continuations and repeated full coordinates keep
	// supporting real ranges such as 1x263x264 and 1x02-1x264.
	if (separator || spaced) && (marker == 'x' || marker == 'X') && (number == 264 || number == 265) {
		return 0, 0, false
	}
	// Repeated full coordinates must describe the same season.
	if (marker == 0 || marker == 's' || marker == 'S') && position < len(name) && strings.ContainsRune("xXeE", rune(name[position])) {
		if number != season {
			return 0, 0, false
		}
		marked = true
		marker = name[position]
		position++
		start = position
		position = digitRunEnd(name, position)
		number = parseMarkedEpisodeNumber(marker, name[start:position], maxMarkedDigits)
	}
	if (!marked && (!separator || spaced || separatorByte == '_')) || number == 0 || !episodeNumberBoundary(name, position) {
		return 0, 0, false
	}
	return episodeVersionEnd(name, position), number, true
}

func parseEpisodeNumber(digits string) int {
	return parseEpisodeNumberUpTo(digits, maxEpisodeNumberDigits)
}

// parseMarkedEpisodeNumber reads the number after a range's marker, where an E
// continues an S01E02 code.
func parseMarkedEpisodeNumber(marker byte, digits string, maxMarkedDigits int) int {
	if marker == 'e' || marker == 'E' {
		return parseEpisodeNumberUpTo(digits, maxMarkedDigits)
	}
	return parseEpisodeNumber(digits)
}

func parseEpisodeNumberUpTo(digits string, maxDigits int) int {
	if len(digits) > maxDigits {
		return 0
	}
	number, _ := strconv.Atoi(digits)
	return number
}

// EpisodeTitleSuffix returns the text following a recognized episode token.
// Release-tag cleanup belongs to the caller that uses this title as evidence.
// The root is found on the encoded path; the names are parsed as display text
// (see fspath.Display), as ParseFilename parses them.
func EpisodeTitleSuffix(filePath string, libraryRoots ...string) string {
	stem := displayStem(filePath)
	libraryRoot := deepestContainingLibraryRoot(filePath, libraryRoots)
	directories := directorySegmentsWithinRoot(filePath, libraryRoot)
	for i, directory := range directories {
		directories[i] = fspath.Display(directory)
	}
	allowNumericSeason := libraryRoot == "" || len(directories) > 1
	token, ok := parseEpisodeToken(stem, directories, libraryRoot != "", allowNumericSeason, true)
	if !ok || token.episode == 0 {
		return ""
	}
	return strings.TrimLeft(stem[token.end:], " ._-")
}

// AirDateTitleSuffix returns the text following the air date of a by-date
// episode name. Release-tag cleanup belongs to the caller, as with
// EpisodeTitleSuffix.
func AirDateTitleSuffix(filePath string) string {
	stem := displayStem(filePath)
	i := airDateOffset(stem)
	if i < 0 {
		return ""
	}
	return strings.TrimLeft(stem[i+10:], " ._-")
}

func displayStem(filePath string) string {
	base := fspath.Display(filepath.Base(filePath))
	return strings.TrimSuffix(base, filepath.Ext(base))
}

func compactEpisodeMatch(name string) []int {
	if !hasDigitRun(name, 3) {
		return nil
	}
	match := compactEpisodeRe.FindStringSubmatchIndex(name)
	if match == nil || name[match[2]] == '0' || insideReleaseTag(name, match[2]) || strings.HasSuffix(strings.ToLower(name[:match[2]]), "h.") {
		return nil
	}
	if technical := findEpisodeTechnical(name); technical != nil && technical[0] < match[2] {
		return nil
	}
	return match
}

func parseCompactEpisode(name string, match []int, season int, hasSeason bool) episodeToken {
	compactSeason, _ := strconv.Atoi(name[match[2] : match[2]+1])
	if hasSeason && compactSeason != season {
		// A compact code is weaker than an explicit containing season.
		// Anime often uses three-digit absolute numbers inside season
		// folders; 301 in Season 21 must not become season 3 episode 1.
		return finishEpisodeToken(name, episodeToken{season: season, seasonKnown: true, episode: parseEpisodeNumber(name[match[2]:match[3]]), start: match[0], end: match[3]})
	}
	episode := parseEpisodeNumber(name[match[2]+1 : match[3]])
	return finishEpisodeToken(name, episodeToken{season: compactSeason, seasonKnown: true, compact: true, episode: episode, start: match[0], end: match[3]})
}

// ExplicitEpisodeCoordinates reads the season and episode range a name labels
// explicitly, as in S01E05, 1x05, or S01E01E02. Bare numbers such as
// "Room.104" or "24" are not read as episodes. end equals start for a single
// episode. Only the base name is read.
func ExplicitEpisodeCoordinates(name string) (season, start, end int, ok bool) {
	name = path.Base(filepath.ToSlash(name))
	if !hasExplicitEpisodeToken(strings.TrimSuffix(name, path.Ext(name))) {
		return 0, 0, 0, false
	}
	hints := ParseFilename(name, seriesContentType)
	if !hints.SeasonKnown || hints.EpisodeNum == 0 {
		return 0, 0, 0, false
	}
	start, end = hints.EpisodeNum, hints.EpisodeNum
	if variant := ParseVariantHints(name, seriesContentType); variant.MultiEpisodeStart == start && variant.MultiEpisodeEnd > start {
		end = variant.MultiEpisodeEnd
	}
	return hints.SeasonNum, start, end, true
}
