package intromarkers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"testing"

	"github.com/Silo-Server/silo-server/internal/markers"
	"github.com/Silo-Server/silo-server/internal/mediasample"
	"github.com/Silo-Server/silo-server/internal/models"
)

// openingExtractor reads the openings in fingerprints again, with the silences
// around a studio logo, or fails with err.
type openingExtractor struct {
	benchExtractor
	fingerprints map[int]*Fingerprint
	err          error
}

func (e openingExtractor) Extract(_ context.Context, c Candidate) (Fingerprint, bool, error) {
	fp := *e.fingerprints[c.FileID]
	fp.FingerprintFormat = chromaprintSilenceFormat
	fp.Silences = []mediasample.Interval{{Start: 0, End: 1.28}, {Start: 4.39, End: 6.05}}
	return fp, e.err == nil, e.err
}

// Fingerprints cached before silences were stored join a studio logo to the
// theme, so the match starts at zero and a chapter that fits the theme looks
// displaced (#6299). Such a match may not replace the chapter: the season's
// openings are read again first, and only a chapter they still contradict is
// corrected.
func TestOldFingerprintsDoNotReplaceAChapter(t *testing.T) {
	cfg, scanner := DefaultConfig("ffmpeg"), models.MarkerSourceScanner
	const fits, otherCut = 7.0, 30.0
	opening := randomPoints(488, 6299, 1) // logo, silence and theme, 60.4 s
	for _, tc := range []struct {
		name         string
		chapterStart float64
		chapterEnd   float64
		stored       Segment
		readErr      error
		// want is what replaced the file's stored intro, if anything.
		want       Segment
		wantStatus string
	}{
		{"a chapter that fits stays", fits, 67.3, Segment{Start: fits, End: 67.3, Algorithm: ChapterAlgorithm}, nil,
			Segment{}, seasonStatusComplete},
		{"a chapter from another cut is corrected", otherCut, 88, Segment{Start: otherCut, End: 88, Algorithm: ChapterAlgorithm}, nil,
			Segment{Start: 6.05, End: 60.2, Algorithm: markers.ChromaprintDisplacedAlgorithm}, seasonStatusComplete},
		{"a chapter that was wrongly replaced returns", fits, 67.3, Segment{Start: 0, End: 60.2, Algorithm: markers.ChromaprintDisplacedAlgorithm}, nil,
			Segment{Start: fits, End: 67.3, Algorithm: ChapterAlgorithm}, seasonStatusComplete},
		{"an unreadable opening decides nothing", otherCut, 88, Segment{Start: otherCut, End: 88, Algorithm: ChapterAlgorithm}, errors.New("storage offline"),
			Segment{}, seasonStatusPartial},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var season []Candidate
			fingerprints := map[int]*Fingerprint{}
			for id := 1; id <= 4; id++ {
				c := Candidate{FileID: id, EpisodeID: fmt.Sprintf("ep%d", id), EpisodeNumber: id, SeasonID: "season1", MediaFolderID: 7,
					FileHash: fmt.Sprintf("hash%d", id), FileSize: int64(id), DurationSeconds: 1422, CodecAudio: "aac"}
				if id == 2 {
					c.Chapters = []models.MediaChapter{chapter("Intro", tc.chapterStart, tc.chapterEnd), chapter("Part A", tc.chapterEnd, 1422)}
					c.IntroStart, c.IntroEnd, c.IntroMarkersAlgorithm = &tc.stored.Start, &tc.stored.End, &tc.stored.Algorithm
					c.IntroMarkersSource, c.IntroMarkersConfidence = &scanner, floatPtr(0.9)
				}
				season = append(season, c)
				fingerprints[id] = cachedFingerprint(c, cfg, pointsSharing(900, uint64(id), opening, 0))
			}
			repo := &fakeIntroRepository{enabledLibraries: 1, eligibleCandidates: season, fingerprints: fingerprints}
			analyzer := &Analyzer{repo: repo, extractor: openingExtractor{fingerprints: fingerprints, err: tc.readErr}, config: cfg, logger: slog.New(slog.DiscardHandler)}
			if _, err := analyzer.RunEpisodes(t.Context(), EpisodeMarkerKinds{Intro: true}, nil); err != nil {
				t.Fatal(err)
			}

			var got Segment
			for _, p := range repo.patches {
				// The writer lets no other scanner result replace these.
				if p.FileID == 2 && p.ReplaceScannerIntro {
					got = Segment{Start: p.Start, End: p.End, Algorithm: p.Algorithm}
				}
			}
			if got.Algorithm != tc.want.Algorithm || math.Abs(got.Start-tc.want.Start) > 0.2 || math.Abs(got.End-tc.want.End) > 0.2 {
				t.Errorf("stored intro replaced by %+v, want %+v", got, tc.want)
			}
			if last := repo.upsertedStates[len(repo.upsertedStates)-1]; last.Status != tc.wantStatus {
				t.Errorf("season status = %q, want %q", last.Status, tc.wantStatus)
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
