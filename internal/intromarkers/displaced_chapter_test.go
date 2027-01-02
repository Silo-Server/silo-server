package intromarkers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/markers"
	"github.com/Silo-Server/silo-server/internal/mediasample"
	"github.com/Silo-Server/silo-server/internal/models"
)

// openingExtractor reads the openings in fingerprints again, with the silences
// around a studio logo, and fails on the files in unreadable.
type openingExtractor struct {
	benchExtractor
	fingerprints map[int]Fingerprint
	unreadable   map[int]error
	reads        atomic.Int32
}

func (e *openingExtractor) Extract(_ context.Context, c Candidate) (Fingerprint, bool, error) {
	if err := e.unreadable[c.FileID]; err != nil {
		return Fingerprint{}, false, err
	}
	e.reads.Add(1)
	return e.fingerprints[c.FileID], true, nil
}

// Fingerprints cached before silences were stored join a studio logo to the
// theme, so the match starts at zero and a chapter that fits the theme looks
// displaced (#6299). Such a match may not replace the chapter: the season's
// openings are read again first, and only a chapter they still contradict is
// corrected. File 2 of four has the chapter. The logo ends at 6.05 s and the
// theme at 60.2 s.
func TestOldFingerprintsDoNotReplaceAChapter(t *testing.T) {
	cfg, scanner := DefaultConfig("ffmpeg"), models.MarkerSourceScanner
	opening := randomPoints(488, 6299, 1)
	intro := func(start, end float64) []models.MediaChapter {
		return []models.MediaChapter{chapter("Intro", start, end), chapter("Part A", end, 1422)}
	}
	placed := func(start, end float64) Segment { return Segment{Start: start, End: end, Algorithm: ChapterAlgorithm} }
	displaced := func(start, end float64) Segment {
		return Segment{Start: start, End: end, Algorithm: markers.ChromaprintDisplacedAlgorithm}
	}
	fits, otherCut, theme := intro(7, 67.3), intro(30, 88), displaced(6.05, 60.2)
	offline := errors.New("storage offline")
	noStream := &mediasample.Error{Reason: mediasample.ReasonExit, Attempts: []mediasample.AttemptError{{
		Reason: mediasample.ReasonExit, StderrTail: "Stream map matches no streams",
	}}}

	for _, tc := range []struct {
		name     string
		chapters []models.MediaChapter
		stored   Segment
		// fresh files already have silences in the cache.
		fresh []int
		// The first run must keep the chapter and retry unreadable files.
		// A marker or season state write failure makes that retry due immediately.
		unreadable   map[int]error
		missingCodec int
		writeFailure bool
		failStatus   string
		// manual marks file 4's intro by hand. target analyzes one episode.
		manual bool
		target string
		// want is what replaced the file's stored intro, if anything.
		want  Segment
		reads int32
	}{
		{name: "a chapter that fits stays", chapters: fits, stored: placed(7, 67.3), reads: 4},
		{name: "a chapter from another cut is corrected", chapters: otherCut, stored: placed(30, 88), want: theme, reads: 4},
		{name: "a chapter that was wrongly replaced returns", chapters: fits, stored: displaced(0, 60.2), want: placed(7, 67.3), reads: 4},
		{name: "it returns when it is also as long as the theme", chapters: intro(7, 62), stored: displaced(0, 56.5), want: placed(7, 62), reads: 4},
		{name: "a chapter that hides a rejected one does not return", stored: displaced(0, 60.2), reads: 4,
			chapters: []models.MediaChapter{chapter("Intro", 6.5, 75), chapter("Part A", 75, 90), chapter("Opening Credits", 90, 152), chapter("Part B", 152, 1422)}},
		{name: "the only chapter the correction can have rejected returns", stored: displaced(0, 60.2), want: placed(7, 67.3), reads: 4,
			chapters: []models.MediaChapter{chapter("Intro", 7, 67.3), chapter("Part A", 67.3, 85), chapter("Opening Credits", 85, 155), chapter("Part B", 155, 1422)}},
		{name: "a chapter past the window cannot be the rejected one", stored: displaced(0, 58.733), want: placed(7, 67.3), reads: 4,
			chapters: []models.MediaChapter{chapter("Intro", 7, 67.3), chapter("Part A", 67.3, 400), chapter("Opening Credits", 400, 459), chapter("Part B", 459, 1422)}},
		// The theme snaps onto the Intro chapter, so storing it as a revised
		// correction would place that chapter too.
		{name: "a correction that may have rejected either of two chapters stays", stored: displaced(0, 55), reads: 4,
			chapters: []models.MediaChapter{chapter("Intro", 7, 61), chapter("Part A", 61, 80), chapter("Opening Credits", 80, 139), chapter("Part B", 139, 1422)}},
		{name: "a match displaced from both of two chapters revises the correction", stored: displaced(0, 56.5), want: theme, reads: 4,
			chapters: []models.MediaChapter{chapter("Intro", 20, 76), chapter("Part A", 76, 80), chapter("Opening Credits", 80, 136), chapter("Part B", 136, 1422)}},

		{name: "the chapter's file cannot be read", chapters: otherCut, stored: placed(30, 88), unreadable: map[int]error{2: offline}, want: theme, reads: 4},
		{name: "half the season cannot be read", chapters: otherCut, stored: placed(30, 88), unreadable: map[int]error{3: offline, 4: offline}, want: theme, reads: 4},
		{name: "only the chapter's file can be read", chapters: otherCut, stored: placed(30, 88), unreadable: map[int]error{1: offline, 3: offline, 4: offline}, want: theme, reads: 4},
		{name: "ffmpeg finds no stream on reread", chapters: otherCut, stored: placed(30, 88), unreadable: map[int]error{2: noStream}, want: theme, reads: 4},
		{name: "the probe no longer names audio on reread", chapters: otherCut, stored: placed(30, 88), missingCodec: 4, want: theme, reads: 4},
		{name: "a strong match still has an unreadable peer", chapters: otherCut, stored: placed(30, 88), fresh: []int{1, 2, 3}, unreadable: map[int]error{4: offline}, want: theme, reads: 1},
		{name: "a chapter that now fits still retries its peer", chapters: fits, stored: placed(7, 67.3), unreadable: map[int]error{4: noStream}, reads: 4},
		{name: "a failed marker write still retries the unread peer", chapters: fits, stored: placed(7, 67.3), unreadable: map[int]error{4: noStream}, writeFailure: true, reads: 4},
		{name: "a failed partial state write still retries the unread peer", chapters: fits, stored: placed(7, 67.3), unreadable: map[int]error{4: noStream}, failStatus: seasonStatusPartial, reads: 4},
		{name: "an unsaved reread never changes the cache", chapters: fits, stored: placed(7, 67.3), failStatus: seasonStatusFailed},
		{name: "only the chapter's file was cached with silences", chapters: otherCut, stored: placed(30, 88), fresh: []int{2}, want: theme, reads: 3},
		{name: "only the chapter's file was cached without", chapters: otherCut, stored: placed(30, 88), fresh: []int{1, 3, 4}, want: theme, reads: 1},

		{name: "a chapter that fits the unsplit match is not in question", chapters: intro(0, 60.2), stored: placed(0, 60.2)},
		{name: "a manual intro in the season leaves the chapter alone", chapters: otherCut, stored: placed(30, 88), manual: true},
		{name: "another episode's analysis leaves the chapter alone", chapters: otherCut, stored: placed(30, 88), target: "ep3"},
		{name: "the episode's own analysis corrects it", chapters: otherCut, stored: placed(30, 88), target: "ep2", want: theme, reads: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &fakeIntroRepository{enabledLibraries: 1, fingerprints: map[int]*Fingerprint{}, episodeCandidates: map[string][]Candidate{}}
			extractor := &openingExtractor{fingerprints: map[int]Fingerprint{}, unreadable: tc.unreadable}
			for id := 1; id <= 4; id++ {
				c := Candidate{FileID: id, EpisodeID: fmt.Sprintf("ep%d", id), EpisodeNumber: id, SeasonID: "season1", MediaFolderID: 7,
					FileHash: fmt.Sprintf("hash%d", id), FileSize: int64(id), DurationSeconds: 1422, CodecAudio: "aac"}
				if id == 2 {
					c.Chapters = tc.chapters
					c.IntroStart, c.IntroEnd, c.IntroMarkersAlgorithm = &tc.stored.Start, &tc.stored.End, &tc.stored.Algorithm
					c.IntroMarkersSource, c.IntroMarkersConfidence = &scanner, floatPtr(0.9)
				}
				if id == 4 && tc.manual {
					c.IntroStart, c.IntroEnd, c.IntroMarkersSource = floatPtr(6), floatPtr(60), strPtr(models.MarkerSourceManual)
				}
				repo.eligibleCandidates = append(repo.eligibleCandidates, c)
				repo.episodeCandidates[c.EpisodeID] = []Candidate{c}
				cached := cachedFingerprint(c, cfg, pointsSharing(1300, uint64(id), opening, 0))
				read := *cached
				read.FingerprintFormat = chromaprintSilenceFormat
				read.Silences = []mediasample.Interval{{Start: 0, End: 1.28}, {Start: 4.39, End: 6.05}}
				extractor.fingerprints[id] = read
				if slices.Contains(tc.fresh, id) {
					cached = &read
				}
				repo.fingerprints[id] = cached
			}
			repo.groupCandidates = map[string][]Candidate{groupKey(7, "season1", repo.eligibleCandidates[0].AnalysisGroupKey()): repo.eligibleCandidates}
			analyzer := &Analyzer{repo: repo, extractor: extractor, config: cfg, logger: slog.New(slog.DiscardHandler)}
			// run returns what replaced file 2's stored intro and how the
			// season was left.
			run := func() (got Segment, status string) {
				t.Helper()
				repo.patches, repo.upsertedStates = nil, nil
				var err error
				if tc.target != "" {
					_, err = analyzer.AnalyzeEpisodeKinds(t.Context(), tc.target, EpisodeMarkerKinds{Intro: true})
				} else {
					_, err = analyzer.RunEpisodes(t.Context(), EpisodeMarkerKinds{Intro: true}, nil)
				}
				if err != nil {
					t.Fatal(err)
				}
				for _, p := range repo.patches {
					// The writer lets no other scanner result replace these.
					if p.FileID == 2 && p.ReplaceScannerIntro {
						got = Segment{Start: p.Start, End: p.End, Algorithm: p.Algorithm}
					}
				}
				if n := len(repo.upsertedStates); n > 0 {
					status = repo.upsertedStates[n-1].Status
				}
				return got, status
			}

			repo.failStatus = tc.failStatus
			if tc.failStatus == seasonStatusFailed {
				if got, _ := run(); got != (Segment{}) || extractor.reads.Load() != 0 {
					t.Fatal("started rereading before the retry was saved")
				}
				return
			}
			if tc.unreadable != nil || tc.missingCodec != 0 {
				if tc.missingCodec != 0 {
					repo.eligibleCandidates[tc.missingCodec-1].CodecAudio = ""
				}
				wantStatus := seasonStatusPartial
				if tc.failStatus == seasonStatusPartial {
					wantStatus = seasonStatusFailed
				}
				if tc.writeFailure {
					wantStatus = seasonStatusFailed
					repo.patchErr = func(p MarkerPatch) error {
						if p.FileID == 1 {
							return offline
						}
						return nil
					}
				}
				if got, status := run(); got != (Segment{}) || status != wantStatus {
					t.Fatalf("with unreadable openings: stored intro replaced by %+v, season %q, want it kept and season %q", got, status, wantStatus)
				}
				state := repo.upsertedStates[len(repo.upsertedStates)-1]
				state.AnalyzedAt = time.Now()
				if wantStatus == seasonStatusPartial {
					state.AnalyzedAt = state.AnalyzedAt.Add(-partialSeasonRetryInterval)
				}
				repo.patchErr = nil
				repo.failStatus = ""
				repo.seasonState = &state
				if tc.missingCodec != 0 {
					repo.eligibleCandidates[tc.missingCodec-1].CodecAudio = "aac"
				}
				extractor.unreadable = nil
			}
			got, status := run()
			if got.Algorithm != tc.want.Algorithm || math.Abs(got.Start-tc.want.Start) > 0.2 || math.Abs(got.End-tc.want.End) > 0.2 {
				t.Errorf("stored intro replaced by %+v, want %+v", got, tc.want)
			}
			if tc.target == "" && status != seasonStatusComplete {
				t.Errorf("season status = %q, want complete", status)
			}
			if reads := extractor.reads.Load(); reads != tc.reads {
				t.Errorf("%d openings read, want %d", reads, tc.reads)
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
