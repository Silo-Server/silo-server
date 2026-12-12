package intromarkers

import (
	"math"
	"testing"
)

func ptr[T any](v T) *T { return &v }

func chapterCandidate(start, end float64, algorithm string) Candidate {
	return Candidate{
		FileID:                7,
		IntroStart:            ptr(start),
		IntroEnd:              ptr(end),
		IntroMarkersSource:    ptr("scanner"),
		IntroMarkersAlgorithm: ptr(algorithm),
	}
}

// A chapter list authored for another cut names the intro one block away from
// the audio the season shares: both edges move the same way, by about the same
// amount, so the chapter is a displaced copy of the compared block.
func TestDisplacedChapterDetectsRigidTranslation(t *testing.T) {
	chapter := Segment{Start: 206.114, End: 284.906}
	shared := Segment{Start: 127.018, End: 206.114}
	if !displacedChapter(chapter, shared) {
		t.Fatal("a chapter one intro-length from the compared placement must be displaced")
	}
}

func TestDisplacedChapterIgnores(t *testing.T) {
	chapter := Segment{Start: 206.114, End: 284.906}
	tests := []struct {
		name   string
		shared Segment
	}{
		// Reported timings of one block differ by seconds; that is not a
		// displaced chapter and must never be withdrawn.
		{"close agreement", Segment{Start: 203.000, End: 281.500}},
		// A runtime change after the segment moves the end only. The intro
		// still starts where the comparison put it.
		{"end only moves", Segment{Start: 206.500, End: 203.000}},
		// Both edges move, but not by the same amount: the block changed
		// length, so it is not the chapter moved as a whole.
		{"edges disagree", Segment{Start: 90.000, End: 284.906}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if displacedChapter(chapter, tc.shared) {
				t.Fatalf("%+v vs %+v reported displaced", chapter, tc.shared)
			}
		})
	}
}

// The comparison reads candidates that were loaded before the chapter pass
// wrote, so for a file whose chapter was just placed it has to take the
// placement from the pass and not from the candidate.
func TestChapterIntroOfPrefersThePlacementOfThisRun(t *testing.T) {
	candidate := chapterCandidate(0, 0, ChapterAlgorithm)
	candidate.IntroStart, candidate.IntroEnd = nil, nil
	placed := map[int]Segment{7: {Start: 206.114, End: 284.906, Algorithm: ChapterAlgorithm}}

	chapter, ok := chapterIntroOf(candidate, placed)
	if !ok || chapter.Start != 206.114 || chapter.End != 284.906 {
		t.Fatalf("chapter intro = %+v, %t; want the chapter pass placement 206.114-284.906", chapter, ok)
	}
}

func TestChapterIntroOfFallsBackToTheStoredChapter(t *testing.T) {
	candidate := chapterCandidate(206.114, 284.906, ChapterAlgorithm)

	chapter, ok := chapterIntroOf(candidate, nil)
	if !ok || chapter.Start != 206.114 || chapter.End != 284.906 {
		t.Fatalf("chapter intro = %+v, %t; want the stored chapter 206.114-284.906", chapter, ok)
	}
}

func TestChapterIntroOfIgnoresOtherIntros(t *testing.T) {
	tests := []struct {
		name      string
		candidate Candidate
	}{
		{"chromaprint marker", chapterCandidate(206.114, 284.906, ChromaprintAlgorithm)},
		{"no algorithm", Candidate{FileID: 7, IntroStart: ptr(206.114), IntroEnd: ptr(284.906)}},
		{"no marker", Candidate{FileID: 7, IntroMarkersAlgorithm: ptr(ChapterAlgorithm)}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if chapter, ok := chapterIntroOf(tc.candidate, nil); ok {
				t.Fatalf("chapter intro = %+v, want none", chapter)
			}
		})
	}
}

// A pass that wrote the chapter knows the marker is there even though its
// candidate predates the write; a pass that did not write it may only claim a
// chapter that the file already stored at the same start.
func TestChapterIntroInPlace(t *testing.T) {
	detected := Segment{Start: 206.114, End: 284.906, Algorithm: ChapterAlgorithm}
	unwritten := chapterCandidate(0, 0, ChapterAlgorithm)
	unwritten.IntroStart, unwritten.IntroEnd = nil, nil
	if chapter, ok := chapterIntroInPlace(unwritten, detected, true); !ok || chapter.Start != 206.114 {
		t.Fatalf("written chapter = %+v, %t; want the detected placement", chapter, ok)
	}
	if _, ok := chapterIntroInPlace(unwritten, detected, false); ok {
		t.Fatal("a pass that wrote nothing cannot claim the file holds a chapter intro")
	}
	stored := chapterCandidate(206.114, 284.906, ChapterAlgorithm)
	if chapter, ok := chapterIntroInPlace(stored, detected, false); !ok || chapter.Start != 206.114 {
		t.Fatalf("stored chapter = %+v, %t; want the stored placement", chapter, ok)
	}
}

// Only a full-strength match over a window that contains the chapter may
// displace it. A short cue a few episodes share scores 0.30, and a chapter past
// the end of the fingerprinted sample was never compared at all.
func TestComparisonMayContradictChapter(t *testing.T) {
	sampled := fingerprintInput{Points: make([]uint32, int(math.Ceil(600/exactChromaprintHopSeconds)))}
	chapter := Segment{Start: 206.114, End: 284.906, Confidence: 0.95, Algorithm: ChapterAlgorithm}
	consistent := Segment{Start: 127.018, End: 206.114, Confidence: chromaprintConsistentConfidence}

	if !comparisonMayContradictChapter(sampled, chapter, consistent) {
		t.Fatal("a consistent match inside the window must be able to replace the chapter")
	}

	shortCue := Segment{Start: 127.018, End: 206.114, Confidence: chromaprintShortConfidence}
	if comparisonMayContradictChapter(sampled, chapter, shortCue) {
		t.Fatal("a short cue shared by a few episodes must not displace a chapter")
	}

	// The chapter lies past the end of the sample, so the comparison has
	// nothing to say about it whatever it matched near the start of the file.
	beyondSample := Segment{Start: 730, End: 779, Confidence: 0.95, Algorithm: ChapterAlgorithm}
	if comparisonMayContradictChapter(sampled, beyondSample, consistent) {
		t.Fatal("a chapter outside the fingerprinted window must not be displaced")
	}
}

// Only a chapter result may be contradicted by the comparison: an audio-placed
// marker is the comparison's own answer. A copy of another version's chapter
// result counts as a chapter result, so a forced pass can still supersede it.
func TestChapterClassIntro(t *testing.T) {
	if !chapterClassIntro(chapterCandidate(206.114, 284.906, ChapterAlgorithm)) {
		t.Fatal("a stored chapter intro must report true")
	}
	if !chapterClassIntro(chapterCandidate(206.114, 284.906, EpisodeVersionCopyAlgorithm)) {
		t.Fatal("a copied chapter intro must report true, so a forced pass can replace it")
	}
	if chapterClassIntro(chapterCandidate(206.114, 284.906, ChromaprintAlgorithm)) {
		t.Fatal("a chromaprint intro is not a chapter result")
	}
	if chapterClassIntro(Candidate{FileID: 7}) {
		t.Fatal("a file without an intro has no chapter result")
	}
}
