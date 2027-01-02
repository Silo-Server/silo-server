package intromarkers

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

// cachedCreditsSeason returns a season of episodes whose tail fingerprints,
// already cached in repo, share their last 60 seconds of audio.
func cachedCreditsSeason(t *testing.T, analyzer *Analyzer, repo *fakeIntroRepository, episodes int) []Candidate {
	t.Helper()
	var candidates []Candidate
	for _, input := range creditsSeason(episodes, 60, 0) {
		candidate := input.Candidate
		candidate.SeasonID, candidate.MediaFolderID = "season1", 7
		window := tailWindow(candidate)
		if err := analyzer.storeCreditsFingerprint(context.Background(), Fingerprint{
			MediaFileID: candidate.FileID, FileHash: candidate.FileHash, FileSize: candidate.FileSize,
			DurationSeconds: candidate.DurationSeconds, WindowStartSeconds: window.Start, WindowEndSeconds: window.End,
			FingerprintFormat: ChromaprintFormat, Points: input.Points,
		}); err != nil {
			t.Fatal(err)
		}
		candidates = append(candidates, candidate)
	}
	repo.groupCandidates = map[string][]Candidate{
		groupKey(7, "season1", candidates[0].AnalysisGroupKey()): candidates,
	}
	return candidates
}

func patchesOfKind(patches []MarkerPatch, kind markerKind) []MarkerPatch {
	var out []MarkerPatch
	for _, patch := range patches {
		if patch.Kind == kind {
			out = append(out, patch)
		}
	}
	return out
}

func TestRunWritesAudioCreditsAndSeasonState(t *testing.T) {
	repo := &fakeIntroRepository{enabledLibraries: 1}
	extractor := &fakeFingerprintExtractor{}
	analyzer := &Analyzer{repo: repo, extractor: extractor, config: DefaultConfig("ffmpeg"), logger: slog.New(slog.DiscardHandler)}
	season := cachedCreditsSeason(t, analyzer, repo, 3)
	// A manually marked file keeps its credits and stays out of the credits
	// comparison, like it would for intros.
	manual := Candidate{
		FileID: 99, EpisodeID: "manual", EpisodeNumber: 9, SeasonID: "season1", MediaFolderID: 7, DurationSeconds: 1500,
		CreditsStart: floatPtr(1400), CreditsEnd: floatPtr(1500), CreditsMarkersSource: strPtr(models.MarkerSourceManual),
	}
	repo.eligibleCandidates = append(append([]Candidate(nil), season...), manual)

	summary, err := analyzer.Run(context.Background(), allMarkerKinds, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	credits := patchesOfKind(repo.patches, kindCredits)
	if summary.CreditsAudioMarkersWritten != 3 || len(credits) != 3 {
		t.Fatalf("summary %+v, want three audio credits markers", summary)
	}
	for _, patch := range credits {
		if patch.FileID == manual.FileID {
			t.Fatal("a manual credits marker must not be overwritten")
		}
	}
	if extractor.preflightCalls != 1 {
		t.Fatalf("preflight calls = %d, want one shared by intros and credits", extractor.preflightCalls)
	}
	// The intro group found no intro fingerprints; the credits group wrote
	// its markers. Each keeps its own state.
	var complete int
	for _, state := range repo.upsertedStates {
		if state.Status == seasonStatusComplete && state.MarkersWritten == 3 {
			complete++
		}
	}
	if complete != 1 {
		t.Fatalf("season states %+v, want one complete credits state", repo.upsertedStates)
	}
}

// A run that withdraws stale chapter credits and stops before comparing the
// season leaves the comparison to the next run, which no longer sees them. The
// season was settled by a run with tail passes, which a run without them
// otherwise keeps off.
func TestCreditsComparedAfterARunThatWithdrewThemStopped(t *testing.T) {
	repo := &fakeIntroRepository{enabledLibraries: 1}
	extractor := &fakeFingerprintExtractor{preflightErr: errors.New("chromaprint muxer unavailable")}
	analyzer := &Analyzer{repo: repo, extractor: extractor, config: DefaultConfig("ffmpeg"), logger: slog.New(slog.DiscardHandler)}
	season := cachedCreditsSeason(t, analyzer, repo, 3)
	repo.seasonStateHash = CreditsAnalysisConfigHash(true)
	repo.seasonState = &SeasonState{SeasonID: "season1", MediaFolderID: 7, AnalysisGroupKey: season[0].AnalysisGroupKey(),
		Status: seasonStatusComplete, InputSignature: creditsInputSignature(season)}
	stale := season[0]
	stale.CreditsStart, stale.CreditsEnd = floatPtr(1480), floatPtr(stale.DurationSeconds)
	stale.CreditsMarkersSource, stale.CreditsMarkersAlgorithm = strPtr(models.MarkerSourceScanner), strPtr(CreditsChapterAlgorithm)

	repo.eligibleCandidates = []Candidate{stale, season[1], season[2]}
	if _, err := analyzer.RunEpisodes(t.Context(), EpisodeMarkerKinds{Credits: true}, nil); err != nil || len(repo.withdrawals) != 1 {
		t.Fatalf("run without Chromaprint withdrew %d markers, err %v; want the stale one", len(repo.withdrawals), err)
	}
	extractor.preflightErr = nil
	repo.eligibleCandidates = season
	if _, err := analyzer.RunEpisodes(t.Context(), EpisodeMarkerKinds{Credits: true}, nil); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(repo.patches, func(p MarkerPatch) bool { return p.FileID == stale.FileID }) {
		t.Fatalf("patches %+v, want the withdrawn credits replaced from the season's audio", repo.patches)
	}
}
