package intromarkers

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

// Cold opens: many anime releases title the cold open Intro and the opening
// song OP. The episode layouts are those of issue #4382.
func TestDetectChapterIntroColdOpens(t *testing.T) {
	coldOpenThenOP := []models.MediaChapter{
		{Index: 0, Title: "Intro", StartSeconds: 0, EndSeconds: 133},
		{Index: 1, Title: "OP", StartSeconds: 133, EndSeconds: 223},
		{Index: 2, Title: "Part A", StartSeconds: 223, EndSeconds: 800},
		{Index: 3, Title: "Part B", StartSeconds: 800, EndSeconds: 1300},
		{Index: 4, Title: "ED", StartSeconds: 1300, EndSeconds: 1390},
		{Index: 5, Title: "Next Episode", StartSeconds: 1390, EndSeconds: 1422},
	}
	opOnly := []models.MediaChapter{
		{Index: 0, Title: "OP", StartSeconds: 0, EndSeconds: 90},
		{Index: 1, Title: "Part A", StartSeconds: 90, EndSeconds: 700},
		{Index: 2, Title: "Part B", StartSeconds: 700, EndSeconds: 1300},
		{Index: 3, Title: "ED", StartSeconds: 1300, EndSeconds: 1390},
	}
	loneIntro := []models.MediaChapter{
		{Index: 0, Title: "Intro", StartSeconds: 0, EndSeconds: 31},
		{Index: 1, Title: "Part A", StartSeconds: 31, EndSeconds: 700},
		{Index: 2, Title: "Part B", StartSeconds: 700, EndSeconds: 1300},
		{Index: 3, Title: "ED", StartSeconds: 1300, EndSeconds: 1390},
	}
	introPartOP := []models.MediaChapter{
		{Index: 0, Title: "Introduction", StartSeconds: 0, EndSeconds: 40},
		{Index: 1, Title: "Part A", StartSeconds: 40, EndSeconds: 100},
		{Index: 2, Title: "Opening: Song", StartSeconds: 100, EndSeconds: 190},
		{Index: 3, Title: "Part B", StartSeconds: 190, EndSeconds: 1300},
	}
	westernIntro := []models.MediaChapter{
		{Index: 0, Title: "Prologue", StartSeconds: 0, EndSeconds: 120},
		{Index: 1, Title: "Intro", StartSeconds: 120, EndSeconds: 160},
		{Index: 2, Title: "Act 1", StartSeconds: 160, EndSeconds: 1300},
	}
	openingCredits := []models.MediaChapter{
		{Index: 0, Title: "Opening Credits", StartSeconds: 0, EndSeconds: 60},
		{Index: 1, Title: "Act 1", StartSeconds: 60, EndSeconds: 1300},
	}
	// Issue #5891: numbered chapters.
	numberedIntroPartOpening := []models.MediaChapter{
		{Index: 0, Title: "1. Intro", StartSeconds: 0, EndSeconds: 60},
		{Index: 1, Title: "2. Part A", StartSeconds: 60, EndSeconds: 400},
		{Index: 2, Title: "3. Opening", StartSeconds: 400, EndSeconds: 490},
		{Index: 3, Title: "4. Part B", StartSeconds: 490, EndSeconds: 1300},
	}
	afterColdOpen := func(title string) []models.MediaChapter {
		return []models.MediaChapter{
			chapter("01 - Intro", 0, 60),
			chapter("02 - Part A", 60, 400),
			chapter(title, 400, 490),
			chapter("04 - Part B", 490, 1300),
		}
	}
	introBeforeDashedSong := []models.MediaChapter{
		{Index: 0, Title: "Intro", StartSeconds: 0, EndSeconds: 60},
		{Index: 1, Title: "Part A", StartSeconds: 60, EndSeconds: 400},
		{Index: 2, Title: "Opening \u2014 Blue Sky", StartSeconds: 400, EndSeconds: 490},
		{Index: 3, Title: "Part B", StartSeconds: 490, EndSeconds: 1300},
	}
	introBeforeOpeningScene := []models.MediaChapter{
		{Index: 0, Title: "Intro", StartSeconds: 0, EndSeconds: 60},
		{Index: 1, Title: "Act 1", StartSeconds: 60, EndSeconds: 400},
		{Index: 2, Title: "Opening (Ceremony)", StartSeconds: 400, EndSeconds: 700},
		{Index: 3, Title: "Act 2", StartSeconds: 700, EndSeconds: 1300},
	}
	introBeforeHyphenSong := []models.MediaChapter{
		{Index: 0, Title: "Intro", StartSeconds: 0, EndSeconds: 60},
		{Index: 1, Title: "Part A", StartSeconds: 60, EndSeconds: 400},
		{Index: 2, Title: "Opening- Blue Sky", StartSeconds: 400, EndSeconds: 490},
		{Index: 3, Title: "Part B", StartSeconds: 490, EndSeconds: 1300},
	}
	introBeforeNoBreakHyphenSong := []models.MediaChapter{
		{Index: 0, Title: "Intro", StartSeconds: 0, EndSeconds: 60},
		{Index: 1, Title: "Part A", StartSeconds: 60, EndSeconds: 400},
		{Index: 2, Title: "Opening-\u00a0Blue Sky", StartSeconds: 400, EndSeconds: 490},
		{Index: 3, Title: "Part B", StartSeconds: 490, EndSeconds: 1300},
	}
	introBeforeOpeningNight := []models.MediaChapter{
		{Index: 0, Title: "Intro", StartSeconds: 0, EndSeconds: 60},
		{Index: 1, Title: "Act 1", StartSeconds: 60, EndSeconds: 400},
		{Index: 2, Title: "Opening-Night", StartSeconds: 400, EndSeconds: 700},
		{Index: 3, Title: "Act 2", StartSeconds: 700, EndSeconds: 1300},
	}

	for _, tc := range []struct {
		name                string
		chapters            []models.MediaChapter
		releaseNamesOpening bool
		wantStart, wantEnd  float64
		wantOK              bool
	}{
		// Adjacent intro-like chapters stay ambiguous, so Chromaprint finds
		// the opening, as before.
		{name: "cold open then OP", chapters: coldOpenThenOP, releaseNamesOpening: true},
		{name: "OP only", chapters: opOnly, releaseNamesOpening: true, wantOK: true, wantStart: 0, wantEnd: 90},
		{name: "lone Intro in a release that names OP", chapters: loneIntro, releaseNamesOpening: true},
		{name: "lone Intro in a release that never names OP", chapters: loneIntro, wantOK: true, wantStart: 0, wantEnd: 31},
		{name: "Introduction before a later Opening in the file", chapters: introPartOP, wantOK: true, wantStart: 100, wantEnd: 190},
		{name: "western Intro", chapters: westernIntro, wantOK: true, wantStart: 120, wantEnd: 160},
		{name: "Opening Credits is not a cold open", chapters: openingCredits, releaseNamesOpening: true, wantOK: true, wantStart: 0, wantEnd: 60},
		{name: "numbered Intro before a later numbered Opening", chapters: numberedIntroPartOpening, wantOK: true, wantStart: 400, wantEnd: 490},
		{name: "numbered Intro before a later numbered OP", chapters: afterColdOpen("3. OP"), wantOK: true, wantStart: 400, wantEnd: 490},
		{name: "spaced chapter separator", chapters: afterColdOpen("03 - OP"), wantOK: true, wantStart: 400, wantEnd: 490},
		{name: "spaced separator before Opening", chapters: afterColdOpen("03 - Opening"), wantOK: true, wantStart: 400, wantEnd: 490},
		{name: "en dash before OP", chapters: afterColdOpen("3\u2013OP"), wantOK: true, wantStart: 400, wantEnd: 490},
		{name: "em dash after OP", chapters: afterColdOpen("OP\u2014Blue Sky"), wantOK: true, wantStart: 400, wantEnd: 490},
		{name: "mixed case Op is a scene", chapters: afterColdOpen("03 - Op\u2014Blue Sky"), wantOK: true, wantStart: 0, wantEnd: 60},
		{name: "Intro before a later Opening \u2014 <song>", chapters: introBeforeDashedSong, wantOK: true, wantStart: 400, wantEnd: 490},
		// One opening song chapter marks a whole season group's Intro
		// chapters as cold opens, so a long scene titled Opening (...) must not.
		{name: "Opening (<scene>) does not name the opening", chapters: introBeforeOpeningScene, wantOK: true, wantStart: 0, wantEnd: 60},
		{name: "Intro before a later Opening- <song>", chapters: introBeforeHyphenSong, wantOK: true, wantStart: 400, wantEnd: 490},
		{name: "Intro before a later Opening- <song> with a no-break space", chapters: introBeforeNoBreakHyphenSong, wantOK: true, wantStart: 400, wantEnd: 490},
		{name: "Opening-Night scene does not name the opening", chapters: introBeforeOpeningNight, wantOK: true, wantStart: 0, wantEnd: 60},
	} {
		t.Run(tc.name, func(t *testing.T) {
			segment, ok := DetectChapterIntro(tc.chapters, tc.releaseNamesOpening)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v (segment %+v)", ok, tc.wantOK, segment)
			}
			if ok && (segment.Start != tc.wantStart || segment.End != tc.wantEnd) {
				t.Fatalf("segment %.1f-%.1f, want %.1f-%.1f", segment.Start, segment.End, tc.wantStart, tc.wantEnd)
			}
		})
	}
}

// A scene title can use "opening" in another sense. The layouts are those of
// issue #5887, with invented titles.
func TestDetectChapterIntroOpeningInSceneTitles(t *testing.T) {
	sceneOnly := []models.MediaChapter{
		{Index: 0, Title: "Title Sequence", StartSeconds: 0, EndSeconds: 12},
		{Index: 1, Title: "The neighbors argue", StartSeconds: 12, EndSeconds: 600},
		{Index: 2, Title: "She rehearses for opening night", StartSeconds: 600, EndSeconds: 700},
		{Index: 3, Title: "The party", StartSeconds: 700, EndSeconds: 1200},
	}
	sceneBeforeOpeningCredits := []models.MediaChapter{
		{Index: 0, Title: "1. Studio Logo", StartSeconds: 0, EndSeconds: 6},
		{Index: 1, Title: "2. The family meets for dinner", StartSeconds: 6, EndSeconds: 56},
		{Index: 2, Title: "3. The lawyer gives her opening statement", StartSeconds: 56, EndSeconds: 104},
		{Index: 3, Title: "4. The detectives disagree", StartSeconds: 104, EndSeconds: 408},
		{Index: 4, Title: "5. Opening Credits", StartSeconds: 408, EndSeconds: 427},
		{Index: 5, Title: "6. The trial goes on", StartSeconds: 427, EndSeconds: 1200},
	}
	preOpeningScene := []models.MediaChapter{
		{Index: 0, Title: "Pre-Opening Credits Scene", StartSeconds: 0, EndSeconds: 40},
		{Index: 1, Title: "The neighbors argue", StartSeconds: 40, EndSeconds: 120},
		{Index: 2, Title: "Opening Credits", StartSeconds: 120, EndSeconds: 150},
		{Index: 3, Title: "Act 1", StartSeconds: 150, EndSeconds: 1300},
	}
	coldOpenBesideSong := []models.MediaChapter{
		{Index: 0, Title: "Intro", StartSeconds: 0, EndSeconds: 90},
		{Index: 1, Title: "Opening ~Blue Sky~", StartSeconds: 90, EndSeconds: 180},
		{Index: 2, Title: "Part A", StartSeconds: 180, EndSeconds: 1300},
	}
	withTitle := func(title string) []models.MediaChapter {
		return []models.MediaChapter{
			{Index: 0, Title: "Cold open", StartSeconds: 0, EndSeconds: 100},
			{Index: 1, Title: title, StartSeconds: 100, EndSeconds: 160},
			{Index: 2, Title: "Act 1", StartSeconds: 160, EndSeconds: 1300},
		}
	}

	for _, tc := range []struct {
		name               string
		chapters           []models.MediaChapter
		wantStart, wantEnd float64
		wantOK             bool
	}{
		{name: "opening night", chapters: sceneOnly},
		{name: "opening statement before Opening Credits", chapters: sceneBeforeOpeningCredits, wantOK: true, wantStart: 408, wantEnd: 427},
		{name: "opening an investigation", chapters: withTitle("He advises opening an investigation")},
		{name: "the opening of the club", chapters: withTitle("5. They prepare for the opening of the club")},
		{name: "a re-opening", chapters: withTitle("The Grand Re-Opening")},
		{name: "opening night after a hyphen", chapters: withTitle("3. Opening-Night")},
		{name: "numbered Opening", chapters: withTitle("7. Opening"), wantOK: true, wantStart: 100, wantEnd: 160},
		{name: "scene then Opening Credits", chapters: withTitle("A storm hits, Opening Credits; the harbor"), wantOK: true, wantStart: 100, wantEnd: 160},
		{name: "Opening Theme", chapters: withTitle("Opening Theme"), wantOK: true, wantStart: 100, wantEnd: 160},
		{name: "Opening video", chapters: withTitle("Opening video"), wantOK: true, wantStart: 100, wantEnd: 160},
		{name: "named Opening after a colon", chapters: withTitle("The Show: Opening"), wantOK: true, wantStart: 100, wantEnd: 160},
		{name: "intro inside a longer title", chapters: withTitle("Introduction to the case"), wantOK: true, wantStart: 100, wantEnd: 160},
		{name: "pre-opening scene before Opening Credits", chapters: preOpeningScene, wantOK: true, wantStart: 120, wantEnd: 150},
		{name: "pre-opening scene with a nonbreaking hyphen", chapters: withTitle("Pre\u2011Opening Credits Scene")},
		{name: "song after an em dash", chapters: withTitle("Opening \u2014 Blue Sky"), wantOK: true, wantStart: 100, wantEnd: 160},
		{name: "song in parentheses", chapters: withTitle("Opening (Blue Sky)"), wantOK: true, wantStart: 100, wantEnd: 160},
		{name: "Opening after an en dash", chapters: withTitle("Ep 4 \u2013 Opening"), wantOK: true, wantStart: 100, wantEnd: 160},
		{name: "Opening & Credits", chapters: withTitle("Opening & Credits"), wantOK: true, wantStart: 100, wantEnd: 160},
		{name: "song in brackets", chapters: withTitle("Opening \u300cBlue Sky\u300d"), wantOK: true, wantStart: 100, wantEnd: 160},
		{name: "Opening then a comma", chapters: withTitle("Opening, the town wakes up")},
		{name: "Opening then an exclamation", chapters: withTitle("Opening! The bazaar fills up")},
		{name: "song in single quotes", chapters: withTitle("Opening \u2018Blue Sky\u2019"), wantOK: true, wantStart: 100, wantEnd: 160},
		{name: "song in straight single quotes", chapters: withTitle("Opening 'Blue Sky'"), wantOK: true, wantStart: 100, wantEnd: 160},
		{name: "Opening's", chapters: withTitle("Opening's big night")},
		{name: "Opening Credits after an unspaced number", chapters: withTitle("1.Opening Credits"), wantOK: true, wantStart: 100, wantEnd: 160},
		{name: "opening night after a narrow no-break space", chapters: withTitle("Opening\u202fNight")},
		{name: "Opening Credits in quotes", chapters: withTitle("Disc 1: \u201cOpening Credits\u201d"), wantOK: true, wantStart: 100, wantEnd: 160},
		{name: "Opening Credits after a fullwidth slash", chapters: withTitle("\u30a2\u30d0\u30f3\uff0fOpening Credits"), wantOK: true, wantStart: 100, wantEnd: 160},
		{name: "cold open beside Opening ~song~", chapters: coldOpenBesideSong},
	} {
		t.Run(tc.name, func(t *testing.T) {
			segment, ok := DetectChapterIntro(tc.chapters, false)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v (segment %+v)", ok, tc.wantOK, segment)
			}
			if ok && (segment.Start != tc.wantStart || segment.End != tc.wantEnd) {
				t.Fatalf("segment %.1f-%.1f, want %.1f-%.1f", segment.Start, segment.End, tc.wantStart, tc.wantEnd)
			}
		})
	}
}

// A title that uses "opening" in another sense is not credits either.
func TestDetectChapterCreditsSkipsOpeningSceneTitle(t *testing.T) {
	chapters := []models.MediaChapter{
		{Index: 0, Title: "The bank", StartSeconds: 0, EndSeconds: 1410},
		{Index: 1, Title: "Opening a Line of Credit", StartSeconds: 1410, EndSeconds: 1500},
	}
	if segment, ok := DetectChapterCredits(chapters, 1500, true); ok {
		t.Errorf("credits %.0f-%.0f s; want none", segment.Start, segment.End)
	}
}

func TestDetectChapterCreditsEndingSong(t *testing.T) {
	for _, tc := range []struct {
		title string
		want  bool
	}{
		{"5. ED", true},
		{"05 - ED2\u2014Blue Sky", true},
		{"5. Ed\u2014Blue Sky", false},
		{"5. EDIT", false},
		{"05 - Opening Credits", false},
		{"05 - Post\u2013Credits Scene", false},
	} {
		t.Run(tc.title, func(t *testing.T) {
			// A run over three minutes requires an explicit credits title.
			chapters := []models.MediaChapter{chapter(tc.title, 1200, 1410)}
			segment, ok := DetectChapterCredits(chapters, 1410, false)
			if ok != tc.want {
				t.Fatalf("ok = %v, want %v (segment %+v)", ok, tc.want, segment)
			}
		})
	}
}
