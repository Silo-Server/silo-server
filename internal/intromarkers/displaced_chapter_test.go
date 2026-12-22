package intromarkers

import (
	"math"
	"testing"
)

func chapterCandidate(start, end float64, algorithm string) Candidate {
	return Candidate{
		FileID:                7,
		IntroStart:            new(start),
		IntroEnd:              new(end),
		IntroMarkersSource:    new("scanner"),
		IntroMarkersAlgorithm: new(algorithm),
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
		{"end only moves", Segment{Start: 206.500, End: 260.000}},
		// Both edges move, but not by the same amount: the block changed
		// length, so it is not the chapter moved as a whole.
		{"edges disagree", Segment{Start: 90.000, End: 200.000}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if displacedChapter(chapter, tc.shared) {
				t.Fatalf("%+v vs %+v reported displaced", chapter, tc.shared)
			}
		})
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
