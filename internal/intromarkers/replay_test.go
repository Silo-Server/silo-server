package intromarkers

import (
	"context"
	"log/slog"
	"math"
	"testing"

	"github.com/Silo-Server/silo-server/internal/mediaartifact"
	"github.com/Silo-Server/silo-server/internal/mediasample"
	"github.com/Silo-Server/silo-server/internal/models"
)

// A replay that drifts from the analyzer measures a detector nobody runs. Both
// read one season here, the replay from packed artifacts: a chapter to anchor
// the intros, a file without an audio language, one a provider marked, tails
// with credits text, and a chapter edge for the credits to snap to.
func TestReplayPlacesWhatTheAnalyzerWrites(t *testing.T) {
	cfg := DefaultConfig("ffmpeg")
	ctx := context.Background()
	repo := &fakeIntroRepository{enabledLibraries: 1, fingerprints: map[int]*Fingerprint{}}
	analyzer := &Analyzer{
		repo: repo, extractor: &fakeFingerprintExtractor{}, tailSampler: &fakeTailSampler{},
		config: cfg, logger: slog.New(slog.DiscardHandler),
	}
	theme := randomPoints(320, 21, 1)
	var files []ReplayFile
	for i, candidate := range cachedCreditsSeason(t, analyzer, repo, 6) {
		candidate.CodecVideo, candidate.CodecAudio, candidate.AudioLanguage = "h264", "aac", "eng"
		id, themeAt := candidate.FileID, 80+64*i
		repo.fingerprints[id] = cachedFingerprint(candidate, cfg, pointsSharing(2900, uint64(id), theme, themeAt))
		window := tailWindow(candidate)
		var tail creditsTail
		for at := window.Start; at < candidate.DurationSeconds; at += 3 {
			frame := stats(0, 0, 5, [5]float32{16, 40, 90, 160, 235}, [4]float32{5, 40, 60, 90})
			if at > candidate.DurationSeconds-50 {
				frame = stats(90, 92, 94, [5]float32{16, 16, 25, 18, 235}, [4]float32{0, 0, 1, 2})
			}
			frame.Seconds = at
			tail.Frames = append(tail.Frames, frame)
		}
		tail.Silences = []mediasample.Interval{{Start: candidate.DurationSeconds - 63, End: candidate.DurationSeconds - 61}}
		if err := analyzer.storeCreditsTail(ctx, candidate, episodeTailSpec(candidate), tail); err != nil {
			t.Fatal(err)
		}
		switch i {
		case 0:
			start := float64(themeAt) * exactChromaprintHopSeconds
			candidate.Chapters = []models.MediaChapter{{Title: "Intro", StartSeconds: start, EndSeconds: start + 38}}
		case 1:
			candidate.AudioLanguage = ""
		case 2:
			candidate.Chapters = []models.MediaChapter{{Title: "Chapter 1", EndSeconds: candidate.DurationSeconds - 52}}
		case 3:
			candidate.IntroStart, candidate.IntroEnd = floatPtr(5), floatPtr(35)
			candidate.IntroMarkersSource = strPtr(models.MarkerSourceOnline)
		}
		repo.eligibleCandidates = append(repo.eligibleCandidates, candidate)

		packed := func(kind string) *mediaartifact.Artifact {
			artifact := packArtifact(repo.artifact(id, kind))
			// Exported times can be rounded.
			artifact.WindowStartSeconds = math.Round(artifact.WindowStartSeconds*1000) / 1000
			return &artifact
		}
		fp := repo.fingerprints[id]
		intro := packArtifact(mediaartifact.Artifact{
			Identity: introFingerprintIdentity(candidate, cfg), Status: mediaartifact.StatusComplete,
			PayloadFormat: ChromaprintFormat, Payload: mediasample.EncodeRawFingerprint(fp.Points),
		})
		files = append(files, ReplayFile{
			Candidate: candidate, Intro: &intro,
			Credits: packed(ArtifactKindCreditsFingerprint), Tail: packed(ArtifactKindCreditsTail),
		})
	}
	// The repository does this as it reads a season.
	groupUntaggedAudio(repo.eligibleCandidates, repo.eligibleCandidates)
	if _, err := analyzer.Run(ctx, allMarkerKinds, nil); err != nil {
		t.Fatal(err)
	}

	intros, credits := ReplaySeason(files)
	algorithms := map[string]int{}
	for kind, placements := range map[markerKind][]ReplayPlacement{kindIntro: intros, kindCredits: credits} {
		written := map[int]Segment{}
		for _, patch := range patchesOfKind(repo.patches, kind) {
			// The fake repository takes every patch. The real writer keeps a
			// chapter intro over the season's.
			if written[patch.FileID].Algorithm == ChapterAlgorithm {
				continue
			}
			written[patch.FileID] = Segment{Start: patch.Start, End: patch.End, Confidence: patch.Confidence, Algorithm: patch.Algorithm}
		}
		for _, p := range placements {
			segment, ok := written[p.FileID]
			if ok != p.Placed || segment != p.Segment {
				t.Errorf("%s of file %d: replay %+v (placed %v), analyzer %+v (wrote %v)", kind, p.FileID, p.Segment, p.Placed, segment, ok)
			}
			algorithms[p.Segment.Algorithm]++
		}
	}
	if !intros[3].HeldOut || algorithms[ChapterAlgorithm] != 1 || algorithms[ChromaprintAnchorAlgorithm] != 4 || algorithms[CreditsAudioVideoAlgorithm] != 6 {
		t.Fatalf("held out %v, algorithms %v; the season no longer covers what it is meant to", intros[3].HeldOut, algorithms)
	}
	if credits[2].StartFrom != ReplayStartChapterEdge {
		t.Fatalf("credits of file %d start from %q, want the chapter edge", credits[2].FileID, credits[2].StartFrom)
	}
}
