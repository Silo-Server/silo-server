package intromarkers

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

// windowedInputs builds four episodes whose fingerprints share a 300-point
// segment at point 100, each fingerprinted from windowStart.
func windowedInputs(windowStart float64) []fingerprintInput {
	shared := randomPoints(300, 0, 1)
	inputs := make([]fingerprintInput, 0, 4)
	for e := 1; e <= 4; e++ {
		points := randomPoints(600, uint64(e), 9)
		copy(points[100:], shared)
		inputs = append(inputs, fingerprintInput{
			Candidate:   Candidate{FileID: e, EpisodeID: string(rune('a' + e)), EpisodeNumber: e, DurationSeconds: 3000},
			Points:      points,
			WindowStart: windowStart,
		})
	}
	return inputs
}

func TestCompareFingerprintsAppliesProfileBounds(t *testing.T) {
	// The shared segment runs 300 points, about 37 s; chance matches in the
	// random audio around it stretch that by a few seconds.
	inputs := windowedInputs(0)
	profile := introProfile(DefaultConfig("ffmpeg"))
	if got := compareFingerprints(inputs, profile); len(got) != 4 {
		t.Fatalf("matched %d files, want 4", len(got))
	}

	tooShort := profile
	tooShort.MinSeconds = 60
	if got := compareFingerprints(inputs, tooShort); len(got) != 0 {
		t.Fatalf("pair minimum above the match kept %d files", len(got))
	}
	adjustedTooLong := profile
	adjustedTooLong.AdjustedMaxSeconds = 30
	if got := compareFingerprints(inputs, adjustedTooLong); len(got) != 0 {
		t.Fatalf("adjusted maximum below the match kept %d files", len(got))
	}

	credits := profile
	credits.Algorithm = "credits-test:v1"
	credits.InconsistentConfidence, credits.ConsistentConfidence = 0.5, 0.8
	creditsGot := compareFingerprints(inputs, credits)
	if len(creditsGot) != 4 {
		t.Fatalf("custom profile matched %d files, want 4", len(creditsGot))
	}
	for fileID, segment := range creditsGot {
		if segment.Algorithm != "credits-test:v1" || segment.Confidence != 0.8 {
			t.Fatalf("file %d: segment %+v, want the profile's algorithm and consistent confidence", fileID, segment)
		}
	}
}

func TestLateIntroSamplesBothSidesOfRecapOffset(t *testing.T) {
	cfg := DefaultConfig("ffmpeg")
	c := Candidate{DurationSeconds: 2800, Chapters: []models.MediaChapter{chapter("Recap", 10, 80), chapter("Scene", 80, 790), chapter("Intro", 790, 870)}}
	w := headWindow(newCandidateGroup([]Candidate{c}, kindIntro).Candidates[0], cfg)
	if w.Start > 710 || w.End < 870 || w.duration() > analysisWindowEnd(c.DurationSeconds, cfg) {
		t.Fatalf("window %+v misses a possible intro or exceeds the normal analysis budget", w)
	}
	c.EpisodeID = "ep1"
	c.FileID = 1
	sibling := Candidate{FileID: 2, EpisodeID: c.EpisodeID, DurationSeconds: c.DurationSeconds,
		IntroStart: floatPtr(790), IntroEnd: floatPtr(870), IntroMarkersSource: strPtr(models.MarkerSourcePlugin)}
	g := newCandidateGroup([]Candidate{c, sibling}, kindIntro)
	if len(g.Candidates) != 2 || headWindow(g.Candidates[1], cfg) != w {
		t.Fatal("sibling's audio cannot check the same two positions")
	}
	// Without the recap the intro spans 530–600, all in the cached opening.
	c.Chapters[1] = chapter("Scene", 80, 610)
	c.Chapters[2] = chapter("Intro", 610, 680)
	if got := headWindow(newCandidateGroup([]Candidate{c}, kindIntro).Candidates[0], cfg); got.Start != 0 || got.End != 600 {
		t.Fatalf("moved window despite covering the earlier intro: %+v", got)
	}
	c.Chapters = c.Chapters[1:]
	if got := headWindow(newCandidateGroup([]Candidate{c}, kindIntro).Candidates[0], cfg); got.Start != 0 || got.End != 600 {
		t.Fatalf("moved window for ordinary chapter: %+v", got)
	}
}
