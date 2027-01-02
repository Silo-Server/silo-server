package intromarkers

import (
	"fmt"
	"log/slog"
	"math"
	"testing"

	"github.com/Silo-Server/silo-server/internal/markers"
	"github.com/Silo-Server/silo-server/internal/models"
)

// A release calls everything through the titles "Intro". A theme at the
// end of an otherwise stable opening is not enough to overrule its author.
func TestIntroChapterWithColdOpen(t *testing.T) {
	cfg := DefaultConfig("ffmpeg")
	varied := []int{112, 44, 109, 130}
	for _, tc := range []struct {
		name         string
		starts       []int
		extraSeconds int
		sharedPrefix bool
		legacy       bool
		versions     bool
		copyFirst    bool
		extension    float64
		want         int
	}{
		{name: "different cold opens", starts: varied, want: 4},
		{name: "refined end survives rescans", starts: varied, extension: 2, want: 4},
		{name: "extension beyond the refinement limit", starts: varied, extension: 6, want: 3},
		{name: "fixed opening with a recurring ending", starts: []int{44, 44, 44, 44}},
		{name: "two cuts of one opening", starts: []int{44, 44, 109, 109}},
		{name: "shared opening before the theme", starts: varied, sharedPrefix: true},
		{name: "legacy fingerprint", starts: varied, legacy: true},
		{name: "theme ends before the cut", starts: varied, extraSeconds: 3},
		{name: "several versions of two episodes", starts: varied, versions: true},
		{name: "copied timing stays", starts: varied, copyFirst: true, want: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			theme := randomPoints(171, 7453, 1)
			repo := &fakeIntroRepository{fingerprints: map[int]*Fingerprint{}}
			var files []Candidate
			for i, start := range tc.starts {
				end := float64(start + 21 + tc.extraSeconds)
				c := Candidate{FileID: i + 1, EpisodeID: fmt.Sprint(i), EpisodeNumber: i + 1, DurationSeconds: 1400,
					Chapters: []models.MediaChapter{chapter("Intro", 0, end), chapter("Part 1", end, 1400)}}
				c.applyIntroPatch(introPatch(c, Segment{End: end, Confidence: 0.95, Algorithm: ChapterAlgorithm}))
				if i == 0 && tc.extension > 0 {
					c.applyIntroPatch(introPatch(c, Segment{End: end + tc.extension, Confidence: 0.98, Algorithm: ChapterSilenceAlgorithm}))
				}
				if tc.versions {
					c.EpisodeID = fmt.Sprint(i % 2)
				}
				if tc.copyFirst && i == 0 {
					c.IntroMarkersAlgorithm = new(EpisodeVersionCopyAlgorithm)
				}
				files = append(files, c)
				// Align synthetic noise to the matcher's eight-point coarse grid.
				at := start * 8
				points := pointsSharing(1500, uint64(i), theme, at)
				if tc.sharedPrefix {
					copy(points, randomPoints(120, 7453, 2))
				}
				fp := cachedFingerprint(c, cfg, points)
				if !tc.legacy || i != 0 {
					fp.FingerprintFormat = chromaprintSilenceFormat
				}
				repo.fingerprints[c.FileID] = fp
			}
			// Provider timings on other episodes are held out of the comparison.
			provider := models.MarkerSourceOnline
			files = append(files, Candidate{FileID: 5, EpisodeID: "provider", IntroStart: floatPtr(0), IntroEnd: floatPtr(65), IntroMarkersSource: &provider})
			a := Analyzer{repo: repo, config: cfg, logger: slog.New(slog.DiscardHandler)}
			summary, err := a.analyzeGroup(t.Context(), newCandidateGroup(files, kindIntro), analyzeGroupOptions{})
			if err != nil || summary.DisplacedChapterIntrosWithdrawn != tc.want {
				t.Fatalf("corrected %d chapters, want %d, err=%v", summary.DisplacedChapterIntrosWithdrawn, tc.want, err)
			}
			for _, patch := range repo.patches {
				if !patch.ReplaceScannerIntro {
					continue
				}
				c := &files[patch.FileID-1]
				if c.correctsCopy() || c.providerIntro() {
					t.Fatalf("replaced a copy or provider marker on file %d", c.FileID)
				}
				if !markers.IsDisplacedIntro(patch.Algorithm) || math.Abs(patch.Start-float64(tc.starts[patch.FileID-1])) > 0.6 || patch.End != *c.IntroEnd {
					t.Fatalf("wrong title bounds: %+v", patch)
				}
				c.applyIntroPatch(patch)
				refresh, _, _ := a.processChapterCandidates(t.Context(), []Candidate{*c}, chapterProcessingOptions{forceExistingScanner: true})
				if refresh.ChapterMarkersWritten != 0 {
					t.Fatal("a chapter refresh put the cold open back")
				}
			}
			if tc.extension == 2 {
				repo.patches = nil
				if _, err := a.analyzeGroup(t.Context(), newCandidateGroup(files, kindIntro), analyzeGroupOptions{force: true}); err != nil {
					t.Fatal(err)
				}
				for _, patch := range repo.patches {
					if patch.FileID == 1 && patch.End != 135 {
						t.Fatalf("repeat comparison moved the refined end to %.3f", patch.End)
					}
				}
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
