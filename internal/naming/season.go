package naming

import (
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// seasonDirectoryLabels name a season level. Accented labels also accept the
// decomposed spelling (a letter plus a combining accent) that macOS file
// systems and shares commonly store.
const seasonDirectoryLabels = bareSeasonDirectoryLabels + `|s|` + wordSeasonDirectoryLabels

// bareSeasonDirectoryLabels also name a season level with no number, as in a
// folder called just Season. The one-letter S and the word labels below are
// left out so category folders such as Series are not taken for seasons.
const bareSeasonDirectoryLabels = `season|staffel|stagione|sæson|temporada|kausi|s(?:ä|a\x{308})song|seizoen|seasong|sezon|sezona|sez(?:ó|o\x{301})na|sezonul|saison|시즌|シーズン|сезон`

// wordSeasonDirectoryLabels also begin ordinary titles (Series 7 Documentary).
// A folder directly in the library folder is usually the show, so there a bare
// one names a season only when release tags at most follow the number. Deeper
// folders, and names that start with the show title, keep the UK form
// Series 5 Matt Smith as season 5.
const wordSeasonDirectoryLabels = `series|s(?:e|é|e\x{301})ri[ae]`

var (
	seasonDirectoryTokenRe     = regexp.MustCompile(`(?i)(?:^|[ ._\-\[\]])(` + seasonDirectoryLabels + `)[ ._-]*(\d{1,4})(?:$|[ ._\-\[\]])`)
	reversedSeasonDirectoryRe  = regexp.MustCompile(`(?i)^(\d{1,4})(st|nd|rd|th)?[ ._-]+(` + seasonDirectoryLabels + `)(?:$|[ ._\-\[\]])`)
	wordSeasonDirectoryLabelRe = regexp.MustCompile(`(?i)^(?:` + wordSeasonDirectoryLabels + `)$`)
	seasonYearPrefixRe         = regexp.MustCompile(`^(?:19|20)\d{2}(?:$|[^0-9])`)
	seasonRangeRe              = regexp.MustCompile(`(?i)(?:^|[ ._\-\[\]])(?:s|(?:season|staffel)[ ._]?)(\d{1,2})(?:(?:[ ._]*-[ ._]*(?:s|(?:season|staffel)[ ._]?)?|[ ._]+s)(\d{1,2}))+(?:$|[ ._\-\[\]])`)
	formatAfterRangeRe         = regexp.MustCompile(`(?i)^(?:bit|\d(?:\D|$))`)
	bareSeasonDirectoryRe      = regexp.MustCompile(`(?i)^(?:` + bareSeasonDirectoryLabels + `)$`)
)

// isBareSeasonDirectory reports whether segment is a season label with no
// number, such as "Season". It is not a season number: the episode numbers in
// the file names still decide the season.
func isBareSeasonDirectory(segment string) bool {
	segment = strings.TrimSpace(segment)
	// The longest label, with every letter folded to a multibyte rune, is far
	// below this bound.
	return len(segment) <= 48 && bareSeasonDirectoryRe.MatchString(segment)
}

// isBareSeasonFolder is isBareSeasonDirectory for a folder that holds a file
// whose own series title is fileTitle. When that title is the folder name, as
// in Season/Season.S01E01.mkv, the folder is a show named "Season", not a
// season level.
func isBareSeasonFolder(segment, fileTitle string) bool {
	if !isBareSeasonDirectory(segment) {
		return false
	}
	return fileTitle == "" || normalizeComparableTitle(segment) != normalizeComparableTitle(fileTitle)
}

// seasonLabelStandsAlone reports whether a bare season label in a folder
// directly in the library folder names a season, given the text after its
// number (or, in the number-first form, after the label): only years,
// provider tags, and release tokens may follow.
func seasonLabelStandsAlone(label, rest string) bool {
	return !wordSeasonDirectoryLabelRe.MatchString(label) || onlyReleaseDetailsFollow(rest)
}

// onlyReleaseDetailsFollow reports whether rest, the text after a season
// number, holds nothing but years, provider tags, and release tokens.
func onlyReleaseDetailsFollow(rest string) bool {
	rest = stripFolderTags(rest)
	for {
		rest = strings.TrimLeft(rest, " ._-[](){}")
		if rest == "" {
			return true
		}
		if len(rest) < 4 || (rest[0] != '1' && rest[0] != '2') || !seasonYearPrefixRe.MatchString(rest) {
			break
		}
		rest = rest[4:]
	}
	return (mayHaveEpisodeTechnicalTerm(rest) && startsWithMatch(episodeTechnicalRe, rest)) ||
		(mayHaveReleaseToken(rest) && startsWithMatch(inferReleaseTokenRe, rest)) ||
		(mayHaveTechnicalSuffix(rest) && startsWithMatch(inferTechnicalSuffixRe, rest))
}

func startsWithMatch(re *regexp.Regexp, value string) bool {
	match := re.FindStringIndex(value)
	return match != nil && match[0] == 0
}

// mayBeShowFolder reports whether segment, a folder directly in a configured
// library folder, may be the show itself rather than a season folder. A file
// name that carries a different series title (Doctor Who S05E03 inside
// Series 5 Matt Smith) shows the folder is a season of a single-show library.
func mayBeShowFolder(segment, fileStem string) bool {
	if fileStem == "" {
		return true
	}
	token, ok := parseEpisodeToken(fileStem, nil, false, false)
	return !ok || token.seriesTitle == "" || normalizeComparableTitle(token.seriesTitle) == normalizeComparableTitle(segment)
}

// seasonDirectoryNumber recognizes a season directory without borrowing numbers
// from a show title. A title before the season label must match the parent show
// directory, as in Show/Show.S02.1080p, unless the parent carries provider IDs;
// Season 2 needs no parent evidence.
// topLevel marks a folder directly in the library folder, which may be the show.
func seasonDirectoryNumber(segment, parent string, allowNumeric, topLevel bool) (int, bool) {
	return seasonDirectoryNumberUnder(segment, parent, allowNumeric, topLevel, true)
}

// seasonDirectoryNumberUnder is seasonDirectoryNumber for a parent that may
// not be a show folder: a configured library folder's provider IDs name no
// show, so with parentMayBeShow false only a matching title counts.
func seasonDirectoryNumberUnder(segment, parent string, allowNumeric, topLevel, parentMayBeShow bool) (int, bool) {
	segment = strings.TrimSpace(segment)
	firstDigit := strings.IndexAny(segment, "0123456789")
	if firstDigit < 0 {
		return 0, isSpecialsDir(segment)
	}
	// A label followed by just the season number has no title to compare
	// with the parent and no trailing text to disqualify a top-level Series.
	if digits := segment[firstDigit:]; isShortDigits(digits) {
		label := strings.TrimRight(segment[:firstDigit], " ._-")
		if (firstDigit == 0 && allowNumeric) || strings.EqualFold(label, "s") || strings.EqualFold(label, "season") ||
			bareSeasonDirectoryRe.MatchString(label) || wordSeasonDirectoryLabelRe.MatchString(label) {
			number, _ := strconv.Atoi(digits)
			return number, true
		}
	}
	if match := findReversedSeasonDirectory(segment); match != nil {
		label := segment[match[6]:match[7]]
		// 21st S.W.A.T. is a title; an ordinal needs a spelled-out label.
		ordinalLetter := match[4] >= 0 && strings.EqualFold(label, "s")
		if !ordinalLetter && (!topLevel || seasonLabelStandsAlone(label, segment[match[7]:])) {
			number, _ := strconv.Atoi(segment[match[2]:match[3]])
			return number, true
		}
	}
	var matches [][]int
	if !isASCIIText(segment) || mayHaveSeasonLabel(segment) {
		matches = seasonDirectoryTokenRe.FindAllStringSubmatchIndex(segment, -1)
	}
	if len(matches) == 0 {
		return 0, false
	}
	parent = filepath.Base(strings.ReplaceAll(parent, `\`, "/"))
	parentName, parentYear := parseTitleYearCandidate(parent)
	parentTitle := normalizeInferComparable(parentName)
	// A provider-tagged parent names one show, so its season folders may
	// carry another title for it (an original-title show folder holding
	// international-title seasons: فوضى {tmdb-227604}/Fauda - S01). A folder
	// with its own provider tag names its own show. Only the short S01 form
	// counts there, with the number right after the S and only release
	// details after it: Season and Series also appear in titles (Open Season
	// 2, World Series 2020), as do a spaced S (U.S. 2020) and an S inside a
	// title (35mm S1 Scan), and a prefix with release details is a release
	// name whose group may look like one (Movie.2160p.WEB-DL-S3). A token
	// whose title matches the parent wins over this fallback.
	parentTagged := parentMayBeShow && ParseFolderIDs(parent) != nil && ParseFolderIDs(segment) == nil
	fallback, hasFallback := 0, false
	for _, match := range matches {
		label := segment[match[2]:match[3]]
		number, _ := strconv.Atoi(segment[match[4]:match[5]])
		prefix := normalizeInferComparable(segment[:match[0]])
		namesShow := prefix == "" || prefix == parentTitle ||
			(parentMayBeShow && titlesDifferByReleaseYear(prefix, parentTitle, parentYear) && ParseFolderIDs(segment) == nil)
		if !namesShow {
			if parentTagged && !hasFallback && strings.EqualFold(label, "s") && match[3] == match[4] &&
				(onlyReleaseDetailsFollow(segment[match[5]:]) || namesSeasonPack(segment, match[4], match[5])) &&
				!matchTechnicalSuffix(segment[:match[0]]) {
				fallback, hasFallback = number, true
			}
			continue
		}
		if prefix == "" && topLevel && !seasonLabelStandsAlone(label, segment[match[5]:]) {
			continue
		}
		return number, true
	}
	return fallback, hasFallback
}

// titlesDifferByReleaseYear reports whether prefix, the title before a season
// label, is the show folder's title apart from the show's release year. The
// season folder may repeat a bracketed year without brackets (Castle (2009)/
// Castle.2009.S01) or leave out a bare one (Undercover 2011/Undercover.S01). A
// year only on the season folder doesn't count: it may be a remake of the show
// the folder is named after. Both titles are normalized for comparison.
func titlesDifferByReleaseYear(prefix, showTitle string, showYear int) bool {
	if showTitle == "" {
		return false
	}
	if showYear != 0 {
		return prefix == showTitle+" "+strconv.Itoa(showYear)
	}
	title, _, ok := splitBareReleaseYear(showTitle)
	return ok && prefix == title
}

// namesSeasonPack reports whether segment, whose season number is
// segment[start:end], is named like a season release
// (Haus.des.Geldes.S01.German.1080p.WEB-GRP). Any word may follow the season
// there: releases name languages, COMPLETE and PROPER before the format. A name
// with spaces also needs a format. A second season token means this one belongs
// to the title, unless the two form a range.
func namesSeasonPack(segment string, start, end int) bool {
	rest := segment[end:]
	rangeStart, _, _, isRange := seasonRange(segment)
	startsRange := isRange && rangeStart == start
	return end-start >= 2 && (!seasonDirectoryTokenRe.MatchString(rest) || startsRange) &&
		(!strings.Contains(segment, " ") || matchTechnicalSuffix(rest))
}

// seasonPackHolds reports whether folder names a pack of several seasons that
// includes season. A compact number such as 201 can only name seasons 1 to 9, so
// a longer pack is left alone: its three-digit numbers are as likely to count
// through the whole show (One Piece 901).
func seasonPackHolds(folder string, season int) bool {
	_, first, last, ok := seasonRange(folder)
	return ok && first <= season && season <= last && last <= 9
}

// seasonRange reads the seasons of a pack (Show.S01-S03, Show.S01-03) and where
// the first number starts. The range has to rise: Agent S07 - S03 is season 3 of
// a show named Agent S07. A last number without a label can also belong to a
// format, as in S01-8.Bit and S01-5.1.
func seasonRange(folder string) (start, first, last int, ok bool) {
	match := seasonRangeRe.FindStringSubmatchIndex(folder)
	if match == nil {
		return 0, 0, 0, false
	}
	beforeLast := strings.TrimRight(folder[:match[4]], " ._-")
	labeled := !isASCIIDigit(beforeLast[len(beforeLast)-1])
	if !labeled && formatAfterRangeRe.MatchString(strings.TrimLeft(folder[match[1]:], " ._-[]")) {
		return 0, 0, 0, false
	}
	first, _ = strconv.Atoi(folder[match[2]:match[3]])
	last, _ = strconv.Atoi(folder[match[4]:match[5]])
	return match[2], first, last, first < last
}

// mayHaveSeasonLabel is a necessary condition for seasonDirectoryTokenRe on
// ASCII text. Every ASCII-spellable label starts with s, t, or k and is all
// letters, and the pattern puts it at a token boundary followed by optional
// separators and a digit.
func mayHaveSeasonLabel(segment string) bool {
	for i := 0; i < len(segment); i++ {
		if i > 0 && !isSeasonTokenBoundary(segment[i-1]) {
			continue
		}
		if c := lowerASCII(segment[i]); c != 's' && c != 't' && c != 'k' {
			continue
		}
		end := i + 1
		for end < len(segment) && isASCIILetter(segment[end]) {
			end++
		}
		if separatorsThenDigit(segment, end) {
			return true
		}
	}
	return false
}

func isSeasonTokenBoundary(b byte) bool {
	return b == ' ' || b == '.' || b == '_' || b == '-' || b == '[' || b == ']'
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}
