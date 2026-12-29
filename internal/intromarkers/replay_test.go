package intromarkers

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"testing"

	"github.com/Silo-Server/silo-server/internal/markers"
	"github.com/Silo-Server/silo-server/internal/mediaartifact"
	"github.com/Silo-Server/silo-server/internal/mediasample"
	"github.com/Silo-Server/silo-server/internal/models"
)

// writingRepository applies patches and withdrawals to its files by the marker
// writer's rules, so a test can read the markers an analysis leaves behind.
type writingRepository struct {
	*fakeIntroRepository
	mu    sync.Mutex
	files map[int]*Candidate
}

func (r *writingRepository) PatchMarker(_ context.Context, patch MarkerPatch) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	file := r.files[patch.FileID]
	stored := file.marker(patch.Kind)
	existing := markers.SegmentPayload{Start: stored.Start, End: stored.End, Source: file.effectiveSource(patch.Kind), Confidence: stored.Confidence}
	if stored.Algorithm != nil {
		existing.Algorithm = *stored.Algorithm
	}
	if !patch.ReplaceScannerIntro && !markers.CanWriteMarkerUpdate(existing, markers.SegmentPayload{
		Start: &patch.Start, End: &patch.End, Source: patch.Source, Confidence: &patch.Confidence, Algorithm: patch.Algorithm,
	}, file.Chapters) {
		return false, nil
	}
	if patch.Kind == kindIntro {
		file.applyIntroPatch(patch)
		return true, nil
	}
	file.CreditsStart, file.CreditsEnd, file.CreditsMarkersSource = &patch.Start, &patch.End, &patch.Source
	file.CreditsMarkersConfidence, file.CreditsMarkersAlgorithm = &patch.Confidence, &patch.Algorithm
	return true, nil
}

func (r *writingRepository) WithdrawMarker(_ context.Context, withdrawal MarkerWithdrawal) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	file := r.files[withdrawal.FileID]
	if withdrawal.Kind == kindIntro {
		file.IntroStart, file.IntroEnd, file.IntroMarkersSource, file.IntroMarkersAlgorithm, file.IntroMarkersConfidence = nil, nil, nil, nil, nil
	} else {
		file.CreditsStart, file.CreditsEnd, file.CreditsMarkersSource, file.CreditsMarkersAlgorithm, file.CreditsMarkersConfidence = nil, nil, nil, nil, nil
	}
	return true, nil
}

// A replay that drifts from the analyzer measures a detector nobody runs. Both
// analyze the same seasons here, the replay from packed artifacts, and must
// leave the same markers. One season has files other sources marked, which
// keeps its comparison from withdrawing anything. The other is complete, and
// corrects or withdraws chapters.
func TestReplayPlacesWhatTheAnalyzerWrites(t *testing.T) {
	const themePoints = 320
	theme := randomPoints(themePoints, 21, 1)
	themeSeconds := themePoints * exactChromaprintHopSeconds
	storeIntro := func(c *Candidate, start, confidence float64, source, algorithm string) {
		c.IntroStart, c.IntroEnd, c.IntroMarkersConfidence = floatPtr(start), floatPtr(start+themeSeconds), &confidence
		c.IntroMarkersSource, c.IntroMarkersAlgorithm = &source, &algorithm
	}
	intro := func(start float64) models.MediaChapter {
		return models.MediaChapter{Title: "Intro", StartSeconds: start, EndSeconds: start + themeSeconds}
	}
	type wanted struct {
		algorithm string
		heldOut   bool
	}
	tests := []struct {
		name string
		// change gives file i its case and reports whether its audio holds the
		// theme, which starts at start.
		change  func(i int, c *Candidate, start float64) bool
		intros  []wanted
		credits []wanted
	}{
		{"held out files", func(i int, c *Candidate, start float64) bool {
			switch i {
			case 0:
				c.Chapters = []models.MediaChapter{intro(start)}
			case 1:
				c.AudioLanguage = ""
			case 2:
				c.Chapters = []models.MediaChapter{{Title: "Chapter 1", EndSeconds: c.DurationSeconds - 52}}
			case 3:
				storeIntro(c, 5, 0.99, models.MarkerSourceOnline, "provider")
			case 4:
				// The file's own chapter is rated above this provider.
				storeIntro(c, 5, 0.5, models.MarkerSourceOnline, "provider")
				c.Chapters = []models.MediaChapter{intro(start)}
			case 5:
				// A person cleared both markers.
				c.IntroMarkersSource, c.CreditsMarkersSource = strPtr(models.MarkerSourceManual), strPtr(models.MarkerSourceManual)
			case 6:
				c.CreditsStart, c.CreditsEnd, c.CreditsMarkersConfidence = floatPtr(100), floatPtr(200), floatPtr(0.5)
				c.CreditsMarkersSource = strPtr(models.MarkerSourceOnline)
				c.Chapters = []models.MediaChapter{{Title: "End Credits", StartSeconds: c.DurationSeconds - 45, EndSeconds: c.DurationSeconds}}
			case 7:
				// The match is lost, but a held-out file could confirm it.
				storeIntro(c, 5, 0.9, models.MarkerSourceScanner, ChromaprintAlgorithm)
				return false
			}
			return true
		}, []wanted{
			{algorithm: ChapterAlgorithm}, {algorithm: ChromaprintAnchorAlgorithm}, {algorithm: ChromaprintAnchorAlgorithm}, {heldOut: true},
			{algorithm: ChapterAlgorithm}, {heldOut: true}, {algorithm: ChromaprintAnchorAlgorithm}, {algorithm: ChromaprintAlgorithm},
		}, []wanted{
			{algorithm: CreditsAudioVideoAlgorithm}, {algorithm: CreditsAudioVideoAlgorithm}, {algorithm: CreditsAudioVideoAlgorithm}, {algorithm: CreditsAudioVideoAlgorithm},
			{algorithm: CreditsAudioVideoAlgorithm}, {heldOut: true}, {algorithm: CreditsChapterAlgorithm}, {algorithm: CreditsAudioVideoAlgorithm},
		}},
		{"a complete season", func(i int, c *Candidate, start float64) bool {
			switch i {
			case 0:
				// Nothing is stored yet: the chapter pass places the displaced
				// chapter and the comparison corrects it.
				c.Chapters = []models.MediaChapter{intro(start + 30)}
			case 1:
				// An earlier comparison corrected this chapter. The match is
				// lost, which does not make the chapter right.
				storeIntro(c, start, 0.9, models.MarkerSourceScanner, markers.ChromaprintDisplacedAlgorithm)
				c.Chapters = []models.MediaChapter{intro(start + 30)}
				return false
			case 2:
				// A recap correction without its match is withdrawn.
				storeIntro(c, start, 0.9, models.MarkerSourceScanner, ChromaprintRecapAlgorithm)
				c.Chapters = []models.MediaChapter{
					{Title: "Recap", EndSeconds: 40}, {Title: "Scene", StartSeconds: 40, EndSeconds: start + 40}, intro(start + 40),
				}
				return false
			case 4:
				// This recap runs up to the intro, so the shift the correction
				// was made by is no longer the recap's length.
				storeIntro(c, start, 0.9, models.MarkerSourceScanner, ChromaprintRecapAlgorithm)
				c.Chapters = []models.MediaChapter{{Title: "Recap", EndSeconds: 40}, intro(start + 40)}
			case 3:
				// Losing an ordinary match restores the file's own chapter.
				storeIntro(c, start+90, 0.9, models.MarkerSourceScanner, ChromaprintAlgorithm)
				c.Chapters = []models.MediaChapter{intro(start)}
				return false
			}
			return true
		}, []wanted{
			{algorithm: markers.ChromaprintDisplacedAlgorithm}, {algorithm: markers.ChromaprintDisplacedAlgorithm}, {}, {algorithm: ChapterAlgorithm},
			{algorithm: ChapterAlgorithm}, {algorithm: ChromaprintAlgorithm}, {algorithm: ChromaprintAlgorithm}, {algorithm: ChromaprintAlgorithm},
		}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig("ffmpeg")
			ctx := context.Background()
			fake := &fakeIntroRepository{enabledLibraries: 1, fingerprints: map[int]*Fingerprint{}}
			repo := &writingRepository{fakeIntroRepository: fake, files: map[int]*Candidate{}}
			analyzer := &Analyzer{
				repo: repo, extractor: &fakeFingerprintExtractor{}, tailSampler: &fakeTailSampler{},
				config: cfg, logger: slog.New(slog.DiscardHandler),
			}
			var files []ReplayFile
			for i, candidate := range cachedCreditsSeason(t, analyzer, fake, 8) {
				candidate.CodecVideo, candidate.CodecAudio, candidate.AudioLanguage = "h264", "aac", "eng"
				id, themeAt := candidate.FileID, 80+64*i
				points := randomPoints(2900, uint64(id), 2)
				if tt.change(i, &candidate, float64(themeAt)*exactChromaprintHopSeconds) {
					copy(points[themeAt:], theme)
				}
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
				fake.eligibleCandidates = append(fake.eligibleCandidates, candidate)
				stored := candidate
				repo.files[id] = &stored

				packed := func(kind string) *mediaartifact.Artifact {
					artifact := packArtifact(fake.artifact(id, kind))
					// Exported times can be rounded.
					artifact.WindowStartSeconds = math.Round(artifact.WindowStartSeconds*1000) / 1000
					return &artifact
				}
				// The recap hint can move the window, so it is asked for as the
				// season group would.
				hinted := candidate
				hinted.recap = recapIntro(candidate, false)
				fake.fingerprints[id] = cachedFingerprint(candidate, cfg, points)
				introArtifact := packArtifact(mediaartifact.Artifact{
					Identity: introFingerprintIdentity(hinted, cfg), Status: mediaartifact.StatusComplete,
					PayloadFormat: ChromaprintFormat, Payload: mediasample.EncodeRawFingerprint(points),
				})
				files = append(files, ReplayFile{
					Candidate: candidate, Intro: &introArtifact,
					Credits: packed(ArtifactKindCreditsFingerprint), Tail: packed(ArtifactKindCreditsTail),
				})
			}
			// The repository does this as it reads a season.
			groupUntaggedAudio(fake.eligibleCandidates, fake.eligibleCandidates)
			if _, err := analyzer.Run(ctx, allMarkerKinds, nil); err != nil {
				t.Fatal(err)
			}

			intros, credits := ReplaySeason(files)
			check := func(kind markerKind, placements []ReplayPlacement, want []wanted) {
				for i, p := range placements {
					file := repo.files[p.FileID]
					left := file.marker(kind)
					local := left.present() && file.effectiveSource(kind) == models.MarkerSourceScanner
					if p.Placed != local || (local && !left.matches(p.Segment)) || (local && math.Abs(*left.Start-p.Segment.Start) > 1e-9) {
						t.Errorf("%s of file %d: replay %+v (placed %v), the analyzer left %s", kind, i, p.Segment, p.Placed, describeMarker(left))
					}
					if want == nil {
						continue
					}
					if p.HeldOut != want[i].heldOut || p.Segment.Algorithm != want[i].algorithm {
						t.Errorf("%s of file %d: %q (held out %v), want %+v", kind, i, p.Segment.Algorithm, p.HeldOut, want[i])
					}
				}
			}
			check(kindIntro, intros, tt.intros)
			check(kindCredits, credits, tt.credits)
			if tt.credits != nil && credits[2].StartFrom != ReplayStartChapterEdge {
				t.Errorf("credits of file 2 start from %q, want the chapter edge", credits[2].StartFrom)
			}
		})
	}
}

func describeMarker(m candidateMarker) string {
	if !m.present() {
		return "nothing"
	}
	algorithm := ""
	if m.Algorithm != nil {
		algorithm = *m.Algorithm
	}
	return fmt.Sprintf("%.3f-%.3f %s", *m.Start, *m.End, algorithm)
}

// The server reads only the audio around the start it placed. A replay cuts
// that read out of the recorded silences of the whole tail, so a silence that
// began before it must look cut there too.
func TestReplayMovieReadsRecordedSilences(t *testing.T) {
	const duration = 7200.0
	candidate := Candidate{FileID: 1, DurationSeconds: duration, CodecVideo: "h264", CodecAudio: "aac"}
	spec := movieTailSpec(candidate)
	var tail creditsTail
	for _, at := range movieTailSamples(spec.window) {
		frame := stats(0, 0, 5, [5]float32{16, 40, 90, 160, 235}, [4]float32{5, 40, 60, 90})
		if at >= 6600 {
			frame = stats(90, 92, 94, [5]float32{16, 16, 25, 18, 235}, [4]float32{0, 0, 1, 2})
		}
		frame.Seconds = at
		tail.Frames = append(tail.Frames, frame)
	}
	repo := &fakeIntroRepository{}
	analyzer := &Analyzer{repo: repo, logger: slog.New(slog.DiscardHandler)}
	if err := analyzer.storeCreditsTail(context.Background(), candidate, spec, tail); err != nil {
		t.Fatal(err)
	}
	artifact := repo.artifact(1, ArtifactKindCreditsTail)
	video := ReplayMovie(ReplayFile{Candidate: candidate, Tail: &artifact})
	if !video.Placed {
		t.Fatal("no credits placed from video")
	}
	at := video.Segment.Start
	for _, tt := range []struct {
		name     string
		silences []mediasample.Interval
		want     float64
	}{
		{"none in the tail", []mediasample.Interval{}, at},
		{"between the story and the credits", []mediasample.Interval{{Start: at - 2, End: at - 1}}, at - 1},
		{"begun before the read", []mediasample.Interval{{Start: at - 60, End: at - 1}}, at},
	} {
		got := ReplayMovie(ReplayFile{Candidate: candidate, Tail: &artifact, MovieSilences: tt.silences})
		if !got.Placed || math.Abs(got.Segment.Start-tt.want) > 1e-6 || !got.Silences {
			t.Errorf("%s: start %v (placed %v), want %v", tt.name, got.Segment.Start, got.Placed, tt.want)
		}
	}
}
