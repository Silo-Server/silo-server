package intromarkers

import (
	"regexp"
	"strings"

	"github.com/Silo-Server/silo-server/internal/models"
)

var generatedChapterPattern = regexp.MustCompile(`(?i)^chapter\s*\d+$`)

// introWordChapterPattern matches the intro-like titles that hold the word
// intro or introduction, which many releases also give a cold open.
var introWordChapterPattern = regexp.MustCompile(`(?i)(^|\s)(intro|introduction)(\s|:|$)`)

// Scene titles use the word opening in other senses (opening night, an opening
// statement, a pre-opening scene), so a title names the intro by it only in
// these forms, read with typographic dashes as hyphens: Opening followed by
// what the intro is (Opening Credits, Opening & Credits, Opening Theme)
// anywhere in the title except right after a letter, digit or dash; after any
// chapter number, Opening alone or followed by a number, a dash with a space
// on either side, a spaced straight quote, or a colon, bracket, quote, tilde,
// slash or bar, ASCII or fullwidth, that starts a song title (7. Opening,
// Opening: <song>, Opening — <song>, Opening- <song>, Opening (<song>),
// Opening ‘<song>’, Opening 「<song>」); or Opening after a colon or spaced dash
// at the end of the title (<show>: Opening).
var (
	openingIntroPartPattern   = regexp.MustCompile(`(?i)(^|[^\pL\pN\p{Pd}])opening\s+((&|and)\s+)?(credits?|titles?|theme|sequence|song|video)\b`)
	openingIntroTitlePattern  = regexp.MustCompile(`(?i)^opening(\s*\d+)?($|\s+[-']|-[\s\p{Z}]|\s*[:(\[{~"<|/\x{2018}\x{201c}\x{201e}\x{00ab}\x{300c}\x{300e}\x{3010}\x{3008}\x{300a}\x{301c}\x{ff1a}\x{ff08}\x{ff3b}\x{ff5e}\x{ff1c}\x{ff5c}\x{ff0f}])`)
	openingIntroSuffixPattern = regexp.MustCompile(`(?i)(:|\s-)\s*opening(\s*\d+)?$`)
	chapterNumberPattern      = regexp.MustCompile(`^\d+(\s*[.):-])?\s*`)
	typographicDashes         = strings.NewReplacer("\u2010", "-", "\u2011", "-", "\u2012", "-", "\u2013", "-", "\u2014", "-", "\u2015", "-", "\u2212", "-")
)

// typographicDashByte is the first UTF-8 byte of every dash typographicDashes
// replaces.
const typographicDashByte = 0xe2

// openingSongChapterPattern matches an Opening chapter as anime releases name
// the opening song, read after any chapter number and with typographic dashes
// as hyphens: Opening, Opening 2, Opening: <song>, Opening - <song>. It is
// narrower than the Opening titles namesOpeningIntro accepts, because one such
// chapter marks the Intro chapters of the whole season group as cold opens.
// Opening Credits and other two-word titles western releases give their intro
// do not match, nor does a hyphen compound such as Opening-Night.
var openingSongChapterPattern = regexp.MustCompile(`(?i)^opening\s*\d*(\s*:.*|\s+-.*|-[\s\p{Z}].*)?$`)

// DetectChapterIntro returns the intro a file's chapters mark.
// releaseNamesOpening reports that another file of the file's season group
// has an opening song chapter (see chaptersNameOpening). A release that names
// its opening OP or Opening and also has Intro chapters uses Intro for the
// cold open, so such a chapter is not the intro there, nor in a file that has
// its own opening song chapter.
func DetectChapterIntro(chapters []models.MediaChapter, releaseNamesOpening bool) (Segment, bool) {
	coldOpenIntros := releaseNamesOpening || chaptersNameOpening(chapters)
	for i, chapter := range chapters {
		title := normalizeChapterTitle(chapter.Title)
		if !isIntroChapterTitle(title) {
			continue
		}
		if coldOpenIntros && isColdOpenChapterTitle(title) {
			continue
		}
		if i > 0 && isIntroChapterTitle(normalizeChapterTitle(chapters[i-1].Title)) {
			continue
		}
		if i+1 < len(chapters) && isIntroChapterTitle(normalizeChapterTitle(chapters[i+1].Title)) {
			continue
		}

		end := chapter.EndSeconds
		if i+1 < len(chapters) && chapters[i+1].StartSeconds > chapter.StartSeconds {
			end = chapters[i+1].StartSeconds
		}
		duration := end - chapter.StartSeconds
		if duration < 10 || duration > 180 {
			continue
		}
		return Segment{
			Start:      chapter.StartSeconds,
			End:        end,
			Confidence: 0.95,
			Algorithm:  ChapterAlgorithm,
		}, true
	}
	return Segment{}, false
}

// isIntroChapterTitle matches titles returned by normalizeChapterTitle.
func isIntroChapterTitle(title string) bool {
	if title == "" || generatedChapterPattern.MatchString(title) {
		return false
	}
	return introWordChapterPattern.MatchString(title) || namesOpeningIntro(title) || isExplicitOPChapterTitle(title)
}

func namesOpeningIntro(title string) bool {
	return openingIntroPartPattern.MatchString(title) ||
		openingIntroSuffixPattern.MatchString(title) ||
		openingIntroTitlePattern.MatchString(title)
}

// normalizeChapterTitle preserves case for OP and ED and makes a title
// such as "03 - OP" read the same as "3. OP" or "3–OP".
func normalizeChapterTitle(title string) string {
	title = strings.TrimSpace(title)
	// Most titles have neither, and every season's are read several times.
	if strings.IndexByte(title, typographicDashByte) >= 0 {
		title = typographicDashes.Replace(title)
	}
	if title == "" || title[0] < '0' || title[0] > '9' {
		return title
	}
	return chapterNumberPattern.ReplaceAllString(title, "")
}

// chaptersNameOpening reports whether chapters include an opening song
// chapter: an explicit OP title or an Opening title as
// openingSongChapterPattern defines it.
func chaptersNameOpening(chapters []models.MediaChapter) bool {
	for _, chapter := range chapters {
		if isOpeningSongChapterTitle(normalizeChapterTitle(chapter.Title)) {
			return true
		}
	}
	return false
}

func isOpeningSongChapterTitle(title string) bool {
	return isExplicitOPChapterTitle(title) ||
		openingSongChapterPattern.MatchString(title)
}

// isColdOpenChapterTitle reports whether an intro-like title is one a release
// that names its opening song may give its cold open: Intro or Introduction,
// and not an opening song title.
func isColdOpenChapterTitle(title string) bool {
	return introWordChapterPattern.MatchString(title) && !isOpeningSongChapterTitle(title)
}

// hasColdOpenChapter reports whether chapters include one whose title
// isColdOpenChapterTitle accepts.
func hasColdOpenChapter(chapters []models.MediaChapter) bool {
	for _, chapter := range chapters {
		title := normalizeChapterTitle(chapter.Title)
		if isIntroChapterTitle(title) && isColdOpenChapterTitle(title) {
			return true
		}
	}
	return false
}

// openingNamedGroups returns the season group keys (seasonGroupKey) of
// candidates in which some file has an opening song chapter. candidates
// must hold whole season groups for a missing key to mean the group has none.
func openingNamedGroups(candidates []Candidate) map[seasonGroupID]bool {
	named := map[seasonGroupID]bool{}
	for i := range candidates {
		if chaptersNameOpening(candidates[i].Chapters) {
			named[seasonGroupKey(candidates[i])] = true
		}
	}
	return named
}

// isExplicitOPChapterTitle reports whether a normalized title
// names the opening song OP: OP alone, followed by a number, or followed by a
// space, colon or dash and more text (3. OP, OP2, OP: <song>). The match is
// case-sensitive, so a scene titled "Op ..." or "op-ed" does not count.
func isExplicitOPChapterTitle(title string) bool {
	if !strings.HasPrefix(title, "OP") {
		return false
	}
	if len(title) == len("OP") {
		return true
	}
	switch next := title[len("OP")]; {
	case next >= '0' && next <= '9':
		return true
	case next == ' ' || next == ':' || next == '-':
		return strings.TrimSpace(title[len("OP")+1:]) != ""
	default:
		return false
	}
}
