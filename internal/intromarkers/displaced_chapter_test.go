package intromarkers

import "testing"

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
func TestChapterIntroDisplacedDetectsRigidTranslation(t *testing.T) {
	candidate := chapterCandidate(206.114, 284.906, ChapterAlgorithm)
	shared := Segment{Start: 127.018, End: 206.114}

	chapter, displaced := chapterIntroDisplaced(candidate, shared)
	if !displaced {
		t.Fatal("a chapter intro one intro-length from the compared placement must be displaced")
	}
	if chapter.Start != 206.114 || chapter.End != 284.906 {
		t.Fatalf("returned chapter = %+v, want the stored 206.114-284.906", chapter)
	}
}

func TestChapterIntroDisplacedIgnores(t *testing.T) {
	tests := []struct {
		name      string
		candidate Candidate
		shared    Segment
	}{
		{
			// Reported timings of one block differ by seconds; that is not a
			// displaced chapter and must never be withdrawn.
			name:      "close agreement",
			candidate: chapterCandidate(206.114, 284.906, ChapterAlgorithm),
			shared:    Segment{Start: 203.000, End: 281.500},
		},
		{
			// A runtime change after the segment moves the end only. The intro
			// still starts where the comparison put it.
			name:      "end only moves",
			candidate: chapterCandidate(206.114, 284.906, ChapterAlgorithm),
			shared:    Segment{Start: 206.500, End: 203.000},
		},
		{
			// Only a chapter intro may be contradicted this way: an audio-placed
			// marker is the comparison's own answer.
			name:      "chromaprint marker",
			candidate: chapterCandidate(206.114, 284.906, ChromaprintAlgorithm),
			shared:    Segment{Start: 127.018, End: 206.114},
		},
		{
			name: "no marker",
			candidate: Candidate{
				FileID:                7,
				IntroMarkersAlgorithm: ptr(ChapterAlgorithm),
			},
			shared: Segment{Start: 127.018, End: 206.114},
		},
		{
			name:      "no algorithm",
			candidate: Candidate{FileID: 7, IntroStart: ptr(206.114), IntroEnd: ptr(284.906)},
			shared:    Segment{Start: 127.018, End: 206.114},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, displaced := chapterIntroDisplaced(tc.candidate, tc.shared); displaced {
				t.Fatalf("%+v vs %+v reported displaced", tc.candidate, tc.shared)
			}
		})
	}
}

// The same test is the last mile of the anchor guard: a chapter its own episode
// comparison contradicts is already refused as an anchor; now it is also
// refused as that file's own marker.
func TestDisplacedChapterAgreesWithAnchorRule(t *testing.T) {
	chapter := Segment{Start: 206.114, End: 284.906}
	shared := Segment{Start: 127.018, End: 206.114}
	if !displacedChapter(chapter, shared) {
		t.Fatal("displacedChapter must accept the rigid translation")
	}
	if displacedChapter(chapter, Segment{Start: 205.000, End: 283.500}) {
		t.Fatal("displacedChapter must ignore a few seconds of disagreement")
	}
}
