package intromarkers

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

func chaptersAt(title string, edges ...float64) []models.MediaChapter {
	var chapters []models.MediaChapter
	for i := 0; i+1 < len(edges); i += 2 {
		chapters = append(chapters, models.MediaChapter{Title: title, StartSeconds: edges[i], EndSeconds: edges[i+1]})
	}
	return chapters
}

// A bare chapter edge is a boundary the release authored, so a detection near
// one takes it.
func TestSnapIntroToChapterMovesOntoABareChapter(t *testing.T) {
	profile := introProfile(DefaultConfig("ffmpeg"))
	got := snapIntroToChapter(Segment{Start: 61.4, End: 118.9}, chaptersAt("Chapter 2", 60, 120), profile)
	if got.Start != 60 || got.End != 120 {
		t.Fatalf("intro 61.4-118.9 snapped to %v-%v, want 60-120", got.Start, got.End)
	}
}

// Titles are written in the release's own language, so snapping reads none of
// them: a chapter named in German snaps exactly as a bare one does.
func TestSnapIntroToChapterReadsNoChapterTitle(t *testing.T) {
	profile := introProfile(DefaultConfig("ffmpeg"))
	got := snapIntroToChapter(Segment{Start: 31.2, End: 88.6}, chaptersAt("Vorspann", 30, 90), profile)
	if got.Start != 30 || got.End != 90 {
		t.Fatalf("intro 31.2-88.6 snapped to %v-%v, want 30-90", got.Start, got.End)
	}
}

// Each edge moves on its own: an end no chapter reaches keeps the time the
// comparison gave it.
func TestSnapIntroToChapterMovesOnlyTheEdgeInReach(t *testing.T) {
	profile := introProfile(DefaultConfig("ffmpeg"))
	got := snapIntroToChapter(Segment{Start: 61.4, End: 132}, chaptersAt("Intro", 60, 150), profile)
	if got.Start != 60 || got.End != 132 {
		t.Fatalf("intro 61.4-132 snapped to %v-%v, want 60-132", got.Start, got.End)
	}
}

// Two act boundaries can both be in reach; the nearer one wins.
func TestSnapIntroToChapterMovesOntoTheNearestEdge(t *testing.T) {
	profile := introProfile(DefaultConfig("ffmpeg"))
	chapters := []models.MediaChapter{
		{StartSeconds: 0, EndSeconds: 58},
		{StartSeconds: 58, EndSeconds: 116},
		{StartSeconds: 116, EndSeconds: 121},
	}
	got := snapIntroToChapter(Segment{Start: 61.4, End: 118.9}, chapters, profile)
	if got.Start != 58 || got.End != 121 {
		t.Fatalf("intro 61.4-118.9 snapped to %v-%v, want 58-121", got.Start, got.End)
	}
}

// A chapter far from the placement says nothing about it.
func TestSnapIntroToChapterLeavesADistantChapterAlone(t *testing.T) {
	profile := introProfile(DefaultConfig("ffmpeg"))
	segment := Segment{Start: 61.4, End: 118.9}
	if got := snapIntroToChapter(segment, chaptersAt("Intro", 200, 260), profile); got != segment {
		t.Fatalf("intro %+v changed to %+v with the chapter 100s away", segment, got)
	}
}

// A file that opens on its titles has no earlier mark: the chapter that starts
// at zero does not move the start, though its end still does.
func TestSnapIntroToChapterKeepsAStartAtZero(t *testing.T) {
	profile := introProfile(DefaultConfig("ffmpeg"))
	got := snapIntroToChapter(Segment{Start: 0.04, End: 40.8}, chaptersAt("Intro", 0, 42), profile)
	if got.Start != 0.04 {
		t.Fatalf("start moved from 0.04 to %v", got.Start)
	}
	if got.End != 42 {
		t.Fatalf("end %v, want the chapter end 42", got.End)
	}
}

// The profile's duration bounds still hold after a move: a chapter that would
// leave an intro longer than the configured maximum does not replace it.
func TestSnapIntroToChapterKeepsTheDurationBounds(t *testing.T) {
	cfg := DefaultConfig("ffmpeg")
	cfg.MaximumIntroDurationSeconds = 20
	profile := introProfile(cfg)
	segment := Segment{Start: 0.2, End: 24.9}
	if got := snapIntroToChapter(segment, chaptersAt("Intro", 0.2, 25), profile); got != segment {
		t.Fatalf("intro %+v moved to %+v, past the 20s maximum", segment, got)
	}
}

// A move that would leave less than the shortest intro does not happen.
func TestSnapIntroToChapterKeepsAShortResult(t *testing.T) {
	profile := introProfile(DefaultConfig("ffmpeg"))
	segment := Segment{Start: 61.4, End: 63.2}
	if got := snapIntroToChapter(segment, chaptersAt("Intro", 60, 62.6), profile); got != segment {
		t.Fatalf("intro %+v moved to %+v, shorter than the 5s minimum", segment, got)
	}
}

func TestSnapIntroToChapterKeepsAFileWithoutChapters(t *testing.T) {
	profile := introProfile(DefaultConfig("ffmpeg"))
	segment := Segment{Start: 71.2, End: 116}
	if got := snapIntroToChapter(segment, nil, profile); got != segment {
		t.Fatalf("intro %+v changed to %+v without chapters", segment, got)
	}
}

// The credits start takes the chapter edge beside it, titled or not.
func TestSnapCreditsStartMovesOntoABareChapter(t *testing.T) {
	analyzer := &Analyzer{}
	candidate := Candidate{DurationSeconds: 1400, Chapters: []models.MediaChapter{
		{Title: "Kapitel 6", StartSeconds: 1200, EndSeconds: 1290},
		{Title: "Kapitel 7", StartSeconds: 1290, EndSeconds: 1400},
	}}
	got := analyzer.snapCreditsStart(candidate, Segment{Start: 1293.2, End: 1400, Confidence: 0.9}, creditsLimitsFor(false))
	if got.Start != 1290 {
		t.Fatalf("credits start %v, want the chapter edge at 1290", got.Start)
	}
}

// A chapter far from the placement says nothing about it.
func TestSnapCreditsStartLeavesADistantChapterAlone(t *testing.T) {
	analyzer := &Analyzer{}
	candidate := Candidate{DurationSeconds: 1400, Chapters: []models.MediaChapter{
		{Title: "End Credits", StartSeconds: 1300, EndSeconds: 1400},
	}}
	segment := Segment{Start: 1290, End: 1400, Confidence: 0.9}
	if got := analyzer.snapCreditsStart(candidate, segment, creditsLimitsFor(false)); got != segment {
		t.Fatalf("credits %+v changed to %+v with the chapter 10s away", segment, got)
	}
}

// The guards that accepted the placement still rule after a move: a chapter
// start that would leave too little of the roll is refused rather than written.
func TestSnapCreditsStartKeepsThePlacementWhenTheMoveFailsTheGuards(t *testing.T) {
	analyzer := &Analyzer{}
	candidate := Candidate{DurationSeconds: 1400, Chapters: []models.MediaChapter{
		{Title: "End Credits", StartSeconds: 1395, EndSeconds: 1400},
	}}
	segment := Segment{Start: 1290, End: 1400, Confidence: 0.9}
	if got := analyzer.snapCreditsStart(candidate, segment, creditsLimitsFor(false)); got != segment {
		t.Fatalf("credits %+v moved to %+v onto an edge that leaves five seconds", segment, got)
	}
}
