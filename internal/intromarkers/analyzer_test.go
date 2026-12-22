package intromarkers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/mediaartifact"
	"github.com/Silo-Server/silo-server/internal/models"
)

type fakeIntroRepository struct {
	mu                 sync.Mutex
	enabledLibraries   int
	eligibleCandidates []Candidate
	episodeCandidates  map[string][]Candidate
	groupCandidates    map[string][]Candidate
	backfillCandidates []Candidate
	movieCandidates    []Candidate
	fingerprints       map[int]*Fingerprint
	seasonState        *SeasonState
	upsertedStates     []SeasonState
	patches            []MarkerPatch
	withdrawals        []MarkerWithdrawal
	silenceAttempts    map[int]SilenceRefinementAttempt
	upsertedAttempts   []SilenceRefinementAttempt
	artifacts          map[artifactSlot]mediaartifact.Artifact
	artifactFailures   []mediaartifact.Failure
	groupListCalls     int
	movieListCalls     int
	// seasonStateHash, when set, is the only analysis hash seasonState
	// answers for.
	seasonStateHash string
	// patchErr, when set, fails the patches it returns an error for.
	patchErr func(MarkerPatch) error
	// withdrawErr, when set, fails every withdrawal.
	withdrawErr error
}

func (f *fakeIntroRepository) CountEnabledLibraries(context.Context) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.enabledLibraries, nil
}

func (f *fakeIntroRepository) CountEligibleCandidates(context.Context) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.eligibleCandidates), nil
}

// ListEligibleCandidatePage pages eligibleCandidates by season ID, keeping
// their order within a page. Unlike the query, it keeps an empty season ID,
// on the first page.
func (f *fakeIntroRepository) ListEligibleCandidatePage(_ context.Context, after *episodeCandidateCursor, seasons int) ([]Candidate, *episodeCandidateCursor, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var seasonIDs []string
	for _, candidate := range f.eligibleCandidates {
		if !slices.Contains(seasonIDs, candidate.SeasonID) && (after == nil || candidate.SeasonID > after.seasonID) {
			seasonIDs = append(seasonIDs, candidate.SeasonID)
		}
	}
	slices.Sort(seasonIDs)
	if len(seasonIDs) > seasons {
		seasonIDs = seasonIDs[:seasons]
	}
	var page []Candidate
	for _, candidate := range f.eligibleCandidates {
		if slices.Contains(seasonIDs, candidate.SeasonID) {
			page = append(page, candidate)
		}
	}
	var next *episodeCandidateCursor
	if len(seasonIDs) == seasons {
		next = &episodeCandidateCursor{seasonID: seasonIDs[len(seasonIDs)-1]}
	}
	return page, next, nil
}

func (f *fakeIntroRepository) ListCandidatesForEpisode(_ context.Context, episodeID string) ([]Candidate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Candidate(nil), f.episodeCandidates[episodeID]...), nil
}

func (f *fakeIntroRepository) ListCandidatesForGroup(_ context.Context, mediaFolderID int, seasonID, analysisGroupKey string) ([]Candidate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.groupListCalls++
	key := groupKey(mediaFolderID, seasonID, analysisGroupKey)
	return append([]Candidate(nil), f.groupCandidates[key]...), nil
}

func (f *fakeIntroRepository) ListChapterSilenceBackfillCandidates(context.Context, int, Config, string) ([]Candidate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Candidate(nil), f.backfillCandidates...), nil
}

// ListMovieCandidates pages movieCandidates in order; its cursor holds only
// the last file's ID.
func (f *fakeIntroRepository) ListMovieCandidates(_ context.Context, _ string, after *movieCandidateCursor, limit int) ([]Candidate, *movieCandidateCursor, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.movieListCalls++
	start := 0
	if after != nil {
		for i, candidate := range f.movieCandidates {
			if candidate.FileID == after.fileID {
				start = i + 1
			}
		}
	}
	page := append([]Candidate(nil), f.movieCandidates[start:min(len(f.movieCandidates), start+limit)]...)
	if len(page) == 0 {
		return nil, nil, nil
	}
	return page, &movieCandidateCursor{fileID: page[len(page)-1].FileID}, nil
}

func (f *fakeIntroRepository) ListMovieCandidatesForItem(_ context.Context, contentID string) ([]Candidate, error) {
	return f.movieCandidatesWhere(func(c Candidate) bool { return c.ContentID == contentID }), nil
}

func (f *fakeIntroRepository) ListMovieCandidatesForFile(_ context.Context, fileID int) ([]Candidate, error) {
	return f.movieCandidatesWhere(func(c Candidate) bool { return c.FileID == fileID }), nil
}

func (f *fakeIntroRepository) movieCandidatesWhere(keep func(Candidate) bool) []Candidate {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Candidate
	for _, candidate := range f.movieCandidates {
		if keep(candidate) {
			out = append(out, candidate)
		}
	}
	return out
}

func (f *fakeIntroRepository) LoadSilenceRefinementAttempt(_ context.Context, fileID int) (*SilenceRefinementAttempt, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	attempt, ok := f.silenceAttempts[fileID]
	if !ok {
		return nil, nil
	}
	return &attempt, nil
}

func (f *fakeIntroRepository) UpsertSilenceRefinementAttempt(_ context.Context, attempt SilenceRefinementAttempt) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.silenceAttempts == nil {
		f.silenceAttempts = map[int]SilenceRefinementAttempt{}
	}
	f.silenceAttempts[attempt.MediaFileID] = attempt
	f.upsertedAttempts = append(f.upsertedAttempts, attempt)
	return nil
}

func (f *fakeIntroRepository) PatchMarker(_ context.Context, patch MarkerPatch) (bool, error) {
	if _, err := patch.markerUpdate(); err != nil {
		return false, err
	}
	if f.patchErr != nil {
		if err := f.patchErr(patch); err != nil {
			return false, err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.patches = append(f.patches, patch)
	return true, nil
}

func (f *fakeIntroRepository) WithdrawMarker(_ context.Context, withdrawal MarkerWithdrawal) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.withdrawErr != nil {
		return false, f.withdrawErr
	}
	f.withdrawals = append(f.withdrawals, withdrawal)
	return true, nil
}

func (f *fakeIntroRepository) LoadSeasonState(_ context.Context, _ SeasonState, analysisHash string) (*SeasonState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.seasonState == nil || (f.seasonStateHash != "" && f.seasonStateHash != analysisHash) {
		return nil, nil
	}
	state := *f.seasonState
	return &state, nil
}

func (f *fakeIntroRepository) LoadSeasonStates(ctx context.Context, groups []SeasonState, analysisHashes []string) (map[seasonStateRef]SeasonState, error) {
	states := map[seasonStateRef]SeasonState{}
	for i, group := range groups {
		for _, hash := range analysisHashes {
			if state, err := f.LoadSeasonState(ctx, group, hash); err != nil {
				return nil, err
			} else if state != nil {
				states[seasonStateRef{group: i, analysisHash: hash}] = *state
			}
		}
	}
	return states, nil
}

func (f *fakeIntroRepository) UpsertSeasonState(_ context.Context, state SeasonState, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.upsertedStates = append(f.upsertedStates, state)
	return nil
}

func (f *fakeIntroRepository) UnsettleSeasonState(_ context.Context, state SeasonState, analysisHash string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.seasonState != nil && (f.seasonStateHash == "" || f.seasonStateHash == analysisHash) &&
		f.seasonState.SeasonID == state.SeasonID && f.seasonState.MediaFolderID == state.MediaFolderID &&
		f.seasonState.AnalysisGroupKey == state.AnalysisGroupKey {
		f.seasonState = nil
	}
	return nil
}

func (f *fakeIntroRepository) LoadFingerprint(_ context.Context, candidate Candidate, _ Config) (*Fingerprint, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fp := f.fingerprints[candidate.FileID]
	if fp == nil {
		return nil, nil
	}
	copied := *fp
	copied.Points = append([]uint32(nil), fp.Points...)
	return &copied, nil
}

func (f *fakeIntroRepository) UpsertFingerprint(context.Context, Fingerprint) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return nil
}

// artifactSlot is where the fake repository keeps a file's artifact of one
// kind.
type artifactSlot struct {
	fileID int
	kind   string
}

// artifact returns the stored artifact of kind for a file.
func (f *fakeIntroRepository) artifact(fileID int, kind string) mediaartifact.Artifact {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.artifacts[artifactSlot{fileID, kind}]
}

func (f *fakeIntroRepository) LoadArtifacts(_ context.Context, fileIDs []int, key mediaartifact.Key) (map[int]mediaartifact.Artifact, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	artifacts := map[int]mediaartifact.Artifact{}
	for _, fileID := range fileIDs {
		if artifact, ok := f.artifacts[artifactSlot{fileID, key.Kind}]; ok && artifact.Key == key {
			artifact.Payload = append([]byte(nil), artifact.Payload...)
			artifacts[fileID] = artifact
		}
	}
	return artifacts, nil
}

func (f *fakeIntroRepository) UpsertArtifact(_ context.Context, artifact mediaartifact.Artifact) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.artifacts == nil {
		f.artifacts = map[artifactSlot]mediaartifact.Artifact{}
	}
	artifact.UpdatedAt = time.Now()
	f.artifacts[artifactSlot{artifact.MediaFileID, artifact.Kind}] = artifact
	return nil
}

func (f *fakeIntroRepository) RecordArtifactFailure(_ context.Context, failure mediaartifact.Failure) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.artifactFailures = append(f.artifactFailures, failure)
	if f.artifacts == nil {
		f.artifacts = map[artifactSlot]mediaartifact.Artifact{}
	}
	slot := artifactSlot{failure.MediaFileID, failure.Kind}
	var previous *mediaartifact.Artifact
	if stored, ok := f.artifacts[slot]; ok {
		previous = &stored
	}
	count, retryAfter := mediaartifact.NextFailure(previous, failure)
	f.artifacts[slot] = mediaartifact.Artifact{
		MediaFileID:  failure.MediaFileID,
		Key:          failure.Key,
		Identity:     failure.Identity,
		Status:       mediaartifact.StatusFailed,
		FailureCount: count,
		LastError:    failure.Error,
		RetryAfter:   &retryAfter,
		RecordedBy:   failure.RecordedBy,
	}
	return nil
}

type fakeFingerprintExtractor struct {
	mu                  sync.Mutex
	preflightCalls      int
	extractCalls        int
	creditsExtractCalls int
	// creditsErr is returned by every ExtractCredits call.
	creditsErr error
}

func (f *fakeFingerprintExtractor) Preflight(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.preflightCalls++
	return nil
}

func (f *fakeFingerprintExtractor) Extract(context.Context, Candidate) (Fingerprint, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.extractCalls++
	return Fingerprint{}, false, nil
}

func (f *fakeFingerprintExtractor) ExtractCredits(context.Context, Candidate) (Fingerprint, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.creditsExtractCalls++
	return Fingerprint{}, false, f.creditsErr
}

type fakeBoundaryRefiner struct {
	mu       sync.Mutex
	calls    int
	segments map[int]Segment
	errors   map[int]error
}

func (f *fakeBoundaryRefiner) RefineChapterEnd(_ context.Context, candidate Candidate, segment Segment) (Segment, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if err := f.errors[candidate.FileID]; err != nil {
		return segment, false, err
	}
	refined, ok := f.segments[candidate.FileID]
	if !ok {
		return segment, false, nil
	}
	return refined, true, nil
}

func TestAnalyzeEpisodeDoesNotOverwriteManualMarker(t *testing.T) {
	source := models.MarkerSourceManual
	start := 60.0
	end := 120.0
	candidate := Candidate{
		FileID:             10,
		EpisodeID:          "ep1",
		DurationSeconds:    1200,
		IntroStart:         &start,
		IntroEnd:           &end,
		IntroMarkersSource: &source,
		Chapters: []models.MediaChapter{
			{Index: 1, Title: "Opening", StartSeconds: 60, EndSeconds: 120},
			{Index: 2, Title: "Part 1", StartSeconds: 120, EndSeconds: 900},
		},
	}
	repo := &fakeIntroRepository{episodeCandidates: map[string][]Candidate{"ep1": {candidate}}}
	analyzer := &Analyzer{repo: repo, extractor: &fakeFingerprintExtractor{}, refiner: &fakeBoundaryRefiner{}, config: DefaultConfig("ffmpeg")}

	_, err := analyzer.AnalyzeEpisode(context.Background(), "ep1")
	if err != nil {
		t.Fatalf("AnalyzeEpisode returned error: %v", err)
	}
	if len(repo.patches) != 0 {
		t.Fatalf("manual marker should not be overwritten, got %d patches", len(repo.patches))
	}
}

func TestAnalyzeEpisodeCopiesMarkerToCompatibleEpisodeVersion(t *testing.T) {
	source := Candidate{
		FileID:          10,
		EpisodeID:       "ep1",
		DurationSeconds: 1200,
		Chapters: []models.MediaChapter{
			{Index: 1, Title: "Opening", StartSeconds: 60, EndSeconds: 120},
			{Index: 2, Title: "Part 1", StartSeconds: 120, EndSeconds: 900},
		},
	}
	target := Candidate{FileID: 11, EpisodeID: "ep1", DurationSeconds: 1202.5}
	incompatible := Candidate{FileID: 12, EpisodeID: "ep1", DurationSeconds: 1205}
	repo := &fakeIntroRepository{episodeCandidates: map[string][]Candidate{"ep1": {source, target, incompatible}}}
	analyzer := &Analyzer{repo: repo, extractor: &fakeFingerprintExtractor{}, config: DefaultConfig("ffmpeg")}

	summary, err := analyzer.AnalyzeEpisode(context.Background(), "ep1")
	if err != nil {
		t.Fatalf("AnalyzeEpisode returned error: %v", err)
	}
	if summary.EpisodeVersionMarkersCopied != 1 {
		t.Fatalf("expected one copied marker, got %d", summary.EpisodeVersionMarkersCopied)
	}
	if len(repo.patches) != 2 {
		t.Fatalf("expected source and copy patches, got %d", len(repo.patches))
	}
	if repo.patches[0].FileID != source.FileID || repo.patches[1].FileID != target.FileID {
		t.Fatalf("expected only source and compatible version patched, got %+v", repo.patches)
	}
	if repo.patches[1].Algorithm != EpisodeVersionCopyAlgorithm || repo.patches[1].Confidence != 0.85 {
		t.Fatalf("expected copied marker patch, got algorithm=%q confidence=%.2f", repo.patches[1].Algorithm, repo.patches[1].Confidence)
	}
}

func TestRunBackfillsExistingChapterMarkerWithSilenceBudget(t *testing.T) {
	source := models.MarkerSourceScanner
	algorithm := ChapterAlgorithm
	start := 60.0
	end := 120.0
	candidate := Candidate{
		FileID:                10,
		EpisodeID:             "ep1",
		DurationSeconds:       1200,
		IntroStart:            &start,
		IntroEnd:              &end,
		IntroMarkersSource:    &source,
		IntroMarkersAlgorithm: &algorithm,
		Chapters: []models.MediaChapter{
			{Index: 1, Title: "Opening", StartSeconds: 60, EndSeconds: 120},
			{Index: 2, Title: "Part 1", StartSeconds: 120, EndSeconds: 900},
		},
	}
	repo := &fakeIntroRepository{
		enabledLibraries:   1,
		eligibleCandidates: []Candidate{candidate},
		backfillCandidates: []Candidate{candidate},
	}
	refiner := &fakeBoundaryRefiner{segments: map[int]Segment{
		10: {Start: 60, End: 132, Confidence: 0.95, Algorithm: ChapterSilenceAlgorithm},
	}}
	analyzer := &Analyzer{repo: repo, extractor: &fakeFingerprintExtractor{}, refiner: refiner, config: DefaultConfig("ffmpeg")}

	summary, err := analyzer.Run(context.Background(), allMarkerKinds, nil)
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if summary.SilenceBackfillConsidered != 1 {
		t.Fatalf("expected one backfill candidate, got %d", summary.SilenceBackfillConsidered)
	}
	if len(repo.patches) != 1 {
		t.Fatalf("expected one backfill patch, got %d", len(repo.patches))
	}
	if repo.patches[0].Algorithm != ChapterSilenceAlgorithm {
		t.Fatalf("expected silence algorithm, got %q", repo.patches[0].Algorithm)
	}
	if len(repo.upsertedAttempts) != 0 {
		t.Fatalf("an applied refinement must not record a skip attempt, got %+v", repo.upsertedAttempts)
	}
}

func chapterBackfillCandidate(fileID int) Candidate {
	source := models.MarkerSourceScanner
	algorithm := ChapterAlgorithm
	start := 60.0
	end := 120.0
	return Candidate{
		FileID:                fileID,
		EpisodeID:             fmt.Sprintf("ep%d", fileID),
		FileHash:              fmt.Sprintf("hash-%d", fileID),
		FileSize:              1_000_000,
		DurationSeconds:       1200,
		ChaptersHash:          fmt.Sprintf("chapters-%d", fileID),
		IntroStart:            &start,
		IntroEnd:              &end,
		IntroMarkersSource:    &source,
		IntroMarkersAlgorithm: &algorithm,
		Chapters: []models.MediaChapter{
			{Index: 1, Title: "Opening", StartSeconds: 60, EndSeconds: 120},
			{Index: 2, Title: "Part 1", StartSeconds: 120, EndSeconds: 900},
		},
	}
}

type cancelingBoundaryRefiner struct {
	cancel context.CancelFunc
}

func (r cancelingBoundaryRefiner) RefineChapterEnd(ctx context.Context, _ Candidate, segment Segment) (Segment, bool, error) {
	r.cancel()
	return segment, false, ctx.Err()
}

func TestSilenceRefinementCancellationIsNotRecorded(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	repo := &fakeIntroRepository{backfillCandidates: []Candidate{chapterBackfillCandidate(10)}}
	analyzer := &Analyzer{repo: repo, refiner: cancelingBoundaryRefiner{cancel: cancel}, config: DefaultConfig("ffmpeg"), logger: slog.New(slog.DiscardHandler)}

	if _, err := analyzer.runSilenceBackfill(ctx, allMarkerKinds); err != nil {
		t.Fatalf("runSilenceBackfill returned error: %v", err)
	}
	if len(repo.upsertedAttempts) != 0 {
		t.Fatalf("a canceled refinement must stay eligible, got %+v", repo.upsertedAttempts)
	}
}

func groupKey(mediaFolderID int, seasonID, analysisGroupKey string) string {
	return fmt.Sprintf("%d:%s:%s", mediaFolderID, seasonID, analysisGroupKey)
}

func cachedFingerprint(candidate Candidate, cfg Config, points []uint32) *Fingerprint {
	return &Fingerprint{
		MediaFileID:           candidate.FileID,
		FileHash:              candidate.FileHash,
		FileSize:              candidate.FileSize,
		DurationSeconds:       candidate.DurationSeconds,
		WindowStartSeconds:    0,
		WindowEndSeconds:      analysisWindowEnd(candidate.DurationSeconds, cfg),
		AlgorithmVersion:      AlgorithmVersion,
		ConfigHash:            cfg.ConfigHash(),
		FingerprintFormat:     ChromaprintFormat,
		SampleDurationSeconds: DefaultPointHopSeconds,
		Points:                points,
	}
}

func sharedIntroPoints(offset uint32) []uint32 {
	points := make([]uint32, 400)
	for i := range points {
		points[i] = uint32(i) + offset
	}
	for i := 40; i < 300; i++ {
		points[i] = uint32(i)
	}
	return points
}

// coldOpenSeason is a season of a release that titles its cold open Intro
// and its opening song OP (issue #4382): episode 1 has both, episode 8 only
// the OP, and episode 10 only a 31-second cold open. Episodes 8 and 10 hold
// the chapter intros the earlier rule stored.
func coldOpenSeason() []Candidate {
	scanner := models.MarkerSourceScanner
	file := func(id int, chapters []models.MediaChapter) Candidate {
		return Candidate{FileID: id, EpisodeID: fmt.Sprintf("ep%d", id), SeasonID: "season1", MediaFolderID: 7,
			FileHash: fmt.Sprintf("hash%d", id), FileSize: int64(id), DurationSeconds: 1422, Chapters: chapters}
	}
	ep1 := file(1, []models.MediaChapter{chapter("Intro", 0, 133), chapter("OP", 133, 223), chapter("Part A", 223, 800), chapter("ED", 800, 1422)})
	ep8 := file(8, []models.MediaChapter{chapter("OP", 0, 90), chapter("Part A", 90, 800), chapter("ED", 800, 1422)})
	ep8.IntroStart, ep8.IntroEnd, ep8.IntroMarkersSource, ep8.IntroMarkersAlgorithm = floatPtr(0), floatPtr(90), &scanner, strPtr(ChapterAlgorithm)
	ep10 := file(10, []models.MediaChapter{chapter("Intro", 0, 31), chapter("Part A", 31, 800), chapter("ED", 800, 1422)})
	ep10.IntroStart, ep10.IntroEnd, ep10.IntroMarkersSource, ep10.IntroMarkersAlgorithm = floatPtr(0), floatPtr(31), &scanner, strPtr(ChapterAlgorithm)
	return []Candidate{ep1, ep8, ep10}
}

// The nightly run withdraws episode 10's cold-open intro and compares its
// settled season again, so Chromaprint is not kept out by a season state
// the chapter intro was stored under.
func TestRunEpisodesComparesSeasonAgainAfterWithdrawingAColdOpen(t *testing.T) {
	cfg := DefaultConfig("ffmpeg")
	season := coldOpenSeason()
	repo := &fakeIntroRepository{
		enabledLibraries:   1,
		eligibleCandidates: season,
		fingerprints:       coldOpenFingerprints(season, cfg),
		seasonState:        settledIntroState(season),
		seasonStateHash:    cfg.AnalysisConfigHash(),
	}
	analyzer := &Analyzer{repo: repo, extractor: &fakeFingerprintExtractor{}, config: cfg, logger: slog.New(slog.DiscardHandler)}

	summary, err := analyzer.RunEpisodes(context.Background(), EpisodeMarkerKinds{Intro: true}, func(float64, string) {})
	if err != nil {
		t.Fatalf("RunEpisodes: %v", err)
	}
	if summary.ChapterMarkersWithdrawn != 1 || len(repo.withdrawals) != 1 || repo.withdrawals[0].FileID != 10 {
		t.Fatalf("withdrawals %+v, want only episode 10's cold open withdrawn", repo.withdrawals)
	}
	if summary.GroupsSkipped != 0 || summary.SeasonGroupsConsidered != 1 {
		t.Fatalf("summary %+v, want the settled season compared again", summary)
	}
	for _, patch := range repo.patches {
		if patch.FileID == 10 {
			t.Fatalf("patch %+v, want no intro placed on the cold open", patch)
		}
	}
}

// A run that withdraws a stale chapter intro but stops before comparing the
// season, here on a failed Chromaprint preflight, leaves the season to the
// next run, which no longer sees the withdrawn intro.
func TestRunEpisodesComparesSeasonAfterARunThatWithdrewStopped(t *testing.T) {
	cfg := DefaultConfig("ffmpeg")
	season := coldOpenSeason()
	repo := &fakeIntroRepository{
		enabledLibraries:   1,
		eligibleCandidates: season,
		fingerprints:       coldOpenFingerprints(season, cfg),
		seasonState:        settledIntroState(season),
		seasonStateHash:    cfg.AnalysisConfigHash(),
	}
	analyzer := &Analyzer{repo: repo, extractor: &preflightFailingExtractor{}, config: cfg, logger: slog.New(slog.DiscardHandler)}
	summary, err := analyzer.RunEpisodes(context.Background(), EpisodeMarkerKinds{Intro: true}, func(float64, string) {})
	if err != nil {
		t.Fatalf("first RunEpisodes: %v", err)
	}
	if summary.ChapterMarkersWithdrawn != 1 || summary.ChromaprintSupported {
		t.Fatalf("summary %+v, want the cold open withdrawn and Chromaprint unsupported", summary)
	}

	withdrawn := season[2]
	withdrawn.IntroStart, withdrawn.IntroEnd, withdrawn.IntroMarkersSource, withdrawn.IntroMarkersAlgorithm = nil, nil, nil, nil
	repo.eligibleCandidates = []Candidate{season[0], season[1], withdrawn}
	analyzer.extractor = &fakeFingerprintExtractor{}
	summary, err = analyzer.RunEpisodes(context.Background(), EpisodeMarkerKinds{Intro: true}, func(float64, string) {})
	if err != nil {
		t.Fatalf("second RunEpisodes: %v", err)
	}
	if summary.GroupsSkipped != 0 || summary.SeasonGroupsConsidered != 1 {
		t.Fatalf("summary %+v, want the season compared on the run after the withdrawal", summary)
	}
}

// The intro and credits jobs of a season share its files, and workers analyze
// both at once. The intro job applies the chapter intro its page placed on
// episode 8 and the one it withdrew from episode 10 to copies of its own: the
// credits job still reads the files as they were loaded.
func TestIntroJobLeavesTheCreditsJobsFilesAlone(t *testing.T) {
	cfg := DefaultConfig("ffmpeg")
	season := coldOpenSeason()
	season[1].IntroStart, season[1].IntroEnd, season[1].IntroMarkersSource, season[1].IntroMarkersAlgorithm = nil, nil, nil, nil
	repo := &fakeIntroRepository{fingerprints: coldOpenFingerprints(season, cfg)}
	analyzer := &Analyzer{repo: repo, extractor: &fakeFingerprintExtractor{}, config: cfg, logger: slog.New(slog.DiscardHandler)}
	summary, jobs := analyzer.checkEpisodePage(t.Context(), allMarkerKinds, false, season)
	if summary.ChapterMarkersWritten != 1 || summary.ChapterMarkersWithdrawn != 1 || len(jobs) != 2 || jobs[1].kind != kindCredits {
		t.Fatalf("summary %+v with %d jobs, want an intro placed, one withdrawn, and a job for each kind", summary, len(jobs))
	}
	loaded := slices.Clone(jobs[1].group.Candidates)
	if _, err := analyzer.analyzeJob(t.Context(), jobs[0], analyzeGroupOptions{unsettledFileIDs: jobs[0].unsettledFileIDs}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(jobs[1].group.Candidates, loaded) {
		t.Fatalf("credits job's files after the intro job = %+v, want them as loaded %+v", jobs[1].group.Candidates, loaded)
	}
}

type preflightFailingExtractor struct{ fakeFingerprintExtractor }

func (*preflightFailingExtractor) Preflight(context.Context) error {
	return errors.New("chromaprint muxer unavailable")
}

func coldOpenFingerprints(season []Candidate, cfg Config) map[int]*Fingerprint {
	return map[int]*Fingerprint{
		1:  cachedFingerprint(season[0], cfg, sharedIntroPoints(1000)),
		8:  cachedFingerprint(season[1], cfg, sharedIntroPoints(5000)),
		10: cachedFingerprint(season[2], cfg, randomPoints(400, 4382, 0)),
	}
}

// settledIntroState is a complete intro analysis of season's one group that
// still stands for its files.
func settledIntroState(season []Candidate) *SeasonState {
	group := groupCandidates(seasonGroupFiles(season), kindIntro, 2)[0]
	return &SeasonState{SeasonID: group.SeasonID, MediaFolderID: group.MediaFolderID, AnalysisGroupKey: group.AnalysisGroupKey,
		InputSignature: groupInputSignature(group), Status: seasonStatusComplete}
}

// Episode 3 already named its opening. The season was settled before
// "03 - OP" became an anchor, so its opening flag alone cannot trigger
// another comparison. Episode 2 shares only episode 1's theme.
func TestRunEpisodesRevisitsNewlyRecognizedOpening(t *testing.T) {
	cfg := DefaultConfig("ffmpeg")
	season := []Candidate{
		{FileID: 1, EpisodeID: "ep1", EpisodeNumber: 1, DurationSeconds: 1422, CodecAudio: "aac", Chapters: []models.MediaChapter{chapter("03 - OP", 20, 45)}},
		{FileID: 2, EpisodeID: "ep2", EpisodeNumber: 2, DurationSeconds: 1422, CodecAudio: "aac"},
		{FileID: 3, EpisodeID: "ep3", EpisodeNumber: 3, DurationSeconds: 1422, CodecAudio: "aac", Chapters: []models.MediaChapter{chapter("OP", 0, 90)}},
	}
	shared := randomPoints(400, 5600, 1)
	repo := &fakeIntroRepository{
		enabledLibraries:   1,
		eligibleCandidates: season,
		// The stored digest covers the original chapter titles and bounds.
		seasonState: &SeasonState{Status: seasonStatusComplete, InputSignature: InputSignature(season) + ":chapters=6511d3dd1a861e44:opening-named"},
		fingerprints: map[int]*Fingerprint{
			1: cachedFingerprint(season[0], cfg, pointsSharing(900, 1, shared, 100)),
			2: cachedFingerprint(season[1], cfg, pointsSharing(900, 2, shared, 107)),
			3: cachedFingerprint(season[2], cfg, randomPoints(900, 3, 0)),
		},
	}
	analyzer := &Analyzer{repo: repo, extractor: &fakeFingerprintExtractor{}, config: cfg, logger: slog.New(slog.DiscardHandler)}
	if _, err := analyzer.RunEpisodes(t.Context(), EpisodeMarkerKinds{Intro: true}, func(float64, string) {}); err != nil {
		t.Fatal(err)
	}
	for _, patch := range repo.patches {
		if patch.FileID == 2 && patch.Algorithm == ChromaprintAnchorAlgorithm {
			return
		}
	}
	t.Fatalf("episode 2 did not get the newly recognized opening: %+v", repo.patches)
}

// An episode whose intro a person set is held out of its season's comparison,
// but its bounds place the intro of the one episode left: that episode gets
// the part of the shared audio the person marked, moved to where the audio
// sits in its file. When the person then moves the intro to audio the other
// episode lacks, the season is analyzed again and the intro placed from the
// old bounds is withdrawn, though the group still has a held-out file. It
// stays when the held-out file is one a provider marked that has chapters:
// that file's chapter is not read and may be what placed the intro.
func TestRunEpisodesPlacesIntrosFromAManualAnchor(t *testing.T) {
	cfg := DefaultConfig("ffmpeg")
	manual, scanner := models.MarkerSourceManual, models.MarkerSourceScanner
	shared := randomPoints(400, 5600, 1)
	// Where the shared audio starts in each file, in points. Alignments are
	// first searched on every eighth point, and random points, unlike real
	// ones, match only at the exact alignment: these offsets put the manual
	// intro's first point on that grid.
	sharedAt := map[int]int{1: 100, 2: 107}
	shift := float64(sharedAt[2]-sharedAt[1]) * exactChromaprintHopSeconds
	var season []Candidate
	fingerprints := map[int]*Fingerprint{}
	for id := 1; id <= 2; id++ {
		candidate := Candidate{FileID: id, EpisodeID: fmt.Sprintf("ep%d", id), EpisodeNumber: id, SeasonID: "season1", MediaFolderID: 7,
			FileHash: fmt.Sprintf("hash%d", id), FileSize: int64(id), DurationSeconds: 1422}
		season = append(season, candidate)
		fingerprints[id] = cachedFingerprint(candidate, cfg, pointsSharing(900, uint64(id), shared, sharedAt[id]))
	}
	season[0].IntroStart, season[0].IntroEnd, season[0].IntroMarkersSource = floatPtr(20), floatPtr(45), &manual
	run := func(season []Candidate) (*fakeIntroRepository, RunSummary) {
		repo := &fakeIntroRepository{enabledLibraries: 1, eligibleCandidates: season, fingerprints: fingerprints}
		analyzer := &Analyzer{repo: repo, extractor: &fakeFingerprintExtractor{}, config: cfg, logger: slog.New(slog.DiscardHandler)}
		summary, err := analyzer.RunEpisodes(context.Background(), EpisodeMarkerKinds{Intro: true}, func(float64, string) {})
		if err != nil {
			t.Fatalf("RunEpisodes: %v", err)
		}
		return repo, summary
	}

	repo, summary := run(season)
	if len(repo.patches) != 1 || summary.AnchorMarkersWritten != 1 {
		t.Fatalf("patches %+v, summary %+v, want one anchored intro, on episode 2", repo.patches, summary)
	}
	patch := repo.patches[0]
	if patch.FileID != 2 || patch.Algorithm != ChromaprintAnchorAlgorithm || math.Abs(patch.Start-(20+shift)) > 0.2 || math.Abs(patch.End-(45+shift)) > 0.2 {
		t.Fatalf("patch %+v, want the manual intro's 20-45 s moved by %.2f s onto episode 2", patch, shift)
	}

	recapped := slices.Clone(season)
	recapped[1].Chapters = []models.MediaChapter{chapter("Recap", 0, 80), chapter("Scene", 80, 101), chapter("Intro", 101, 126)}
	recapRepo, _ := run(recapped)
	if !slices.ContainsFunc(recapRepo.patches, func(p MarkerPatch) bool { return p.FileID == 2 && p.Start == 21 && p.End == 46 }) {
		t.Errorf("manual theme alignment did not correct the shifted chapter: %+v", recapRepo.patches)
	}

	moved := slices.Clone(season)
	moved[0].IntroStart, moved[0].IntroEnd = floatPtr(75), floatPtr(100)
	moved[1].IntroStart, moved[1].IntroEnd, moved[1].IntroMarkersSource, moved[1].IntroMarkersAlgorithm = &patch.Start, &patch.End, &scanner, strPtr(ChromaprintAnchorAlgorithm)
	if groupInputSignature(newCandidateGroup(season, kindIntro)) == groupInputSignature(newCandidateGroup(moved, kindIntro)) {
		t.Fatal("moving the manual intro left the group's input signature unchanged")
	}
	repo, _ = run(moved)
	if len(repo.patches) != 0 || len(repo.withdrawals) != 1 || repo.withdrawals[0].FileID != 2 {
		t.Fatalf("patches %+v, withdrawals %+v, want only episode 2's stale anchored intro withdrawn", repo.patches, repo.withdrawals)
	}

	chaptered := slices.Clone(season)
	chaptered[1].Chapters = []models.MediaChapter{{Title: "Chapter 1", StartSeconds: 0, EndSeconds: 46}}
	if groupInputSignature(newCandidateGroup(season, kindIntro)) == groupInputSignature(newCandidateGroup(chaptered, kindIntro)) {
		t.Fatal("new chapters on an unchanged file left the group's input signature unchanged")
	}

	online := models.MarkerSourceOnline
	provider := slices.Clone(moved)
	provider[0].IntroMarkersSource = &online
	provider[0].Chapters = []models.MediaChapter{{Title: "Intro", StartSeconds: 20, EndSeconds: 45}}
	third := Candidate{FileID: 3, EpisodeID: "ep3", EpisodeNumber: 3, SeasonID: "season1", MediaFolderID: 7, FileHash: "hash3", FileSize: 3, DurationSeconds: 1422}
	fingerprints[3] = cachedFingerprint(third, cfg, randomPoints(900, 3, 0))
	repo, _ = run(append(provider, third))
	if len(repo.withdrawals) != 0 {
		t.Fatalf("withdrawals %+v, want episode 2's anchored intro kept beside a provider-marked chapter file", repo.withdrawals)
	}
}

// A stored chapter intro that silence refinement carried a second into the
// chapter that now reads as the intro still marks the chapter before it, as
// after a remux renames the chapters: the run withdraws it and places the
// intro on the new chapter. One whose chapter still reads as the intro stays.
func TestRunEpisodesWithdrawsAChapterIntroThatStartsAtAnotherChapter(t *testing.T) {
	scanner := models.MarkerSourceScanner
	file := Candidate{FileID: 1, EpisodeID: "ep1", SeasonID: "season1", MediaFolderID: 7, FileHash: "hash1", FileSize: 1, DurationSeconds: 1422,
		Chapters: []models.MediaChapter{chapter("Cold Open", 0, 35), chapter("Bumper", 35, 37), chapter("Opening Credits", 37, 67), chapter("Part A", 67, 1422)}}
	file.IntroStart, file.IntroEnd, file.IntroMarkersSource, file.IntroMarkersAlgorithm = floatPtr(0), floatPtr(38), &scanner, strPtr(ChapterSilenceAlgorithm)
	repo := &fakeIntroRepository{enabledLibraries: 1, eligibleCandidates: []Candidate{file}}
	analyzer := &Analyzer{repo: repo, extractor: &fakeFingerprintExtractor{}, config: DefaultConfig("ffmpeg"), logger: slog.New(slog.DiscardHandler)}

	if _, err := analyzer.RunEpisodes(context.Background(), EpisodeMarkerKinds{Intro: true}, func(float64, string) {}); err != nil {
		t.Fatalf("RunEpisodes: %v", err)
	}
	if len(repo.withdrawals) != 1 || repo.withdrawals[0].FileID != 1 {
		t.Fatalf("withdrawals %+v, want the 0-38 s intro withdrawn", repo.withdrawals)
	}
	if len(repo.patches) != 1 || repo.patches[0].Start != 37 || repo.patches[0].End != 67 {
		t.Fatalf("patches %+v, want the intro placed on the 37-67 s Opening Credits chapter", repo.patches)
	}

	// The same extension on the chapter that still reads as the intro stays.
	file.Chapters[0].Title = "Intro"
	repo = &fakeIntroRepository{enabledLibraries: 1, eligibleCandidates: []Candidate{file}}
	analyzer.repo = repo
	if _, err := analyzer.RunEpisodes(context.Background(), EpisodeMarkerKinds{Intro: true}, func(float64, string) {}); err != nil {
		t.Fatalf("RunEpisodes: %v", err)
	}
	if len(repo.withdrawals) != 0 || len(repo.patches) != 0 {
		t.Fatalf("withdrawals %+v, patches %+v, want the silence-extended 0-38 s intro kept", repo.withdrawals, repo.patches)
	}
}

// A version copy that no longer starts where its sibling's chapter intro does
// is replaced from the sibling's stored intro, though the sibling keeps it and
// so is not placed again in this run.
func TestRunEpisodesRecopiesAStaleVersionCopyFromAKeptChapterIntro(t *testing.T) {
	scanner := models.MarkerSourceScanner
	chaptered := Candidate{FileID: 1, EpisodeID: "ep1", SeasonID: "season1", MediaFolderID: 7, FileHash: "hash1", FileSize: 1, DurationSeconds: 1422,
		Chapters: []models.MediaChapter{chapter("Prologue", 0, 61), chapter("Intro", 61, 121), chapter("Part A", 121, 1422)}}
	chaptered.IntroStart, chaptered.IntroEnd, chaptered.IntroMarkersSource, chaptered.IntroMarkersAlgorithm = floatPtr(61), floatPtr(121), &scanner, strPtr(ChapterAlgorithm)
	copied := Candidate{FileID: 2, EpisodeID: "ep1", SeasonID: "season1", MediaFolderID: 7, FileHash: "hash2", FileSize: 2, DurationSeconds: 1421}
	copied.IntroStart, copied.IntroEnd, copied.IntroMarkersSource, copied.IntroMarkersAlgorithm = floatPtr(60), floatPtr(120), &scanner, strPtr(EpisodeVersionCopyAlgorithm)
	repo := &fakeIntroRepository{enabledLibraries: 1, eligibleCandidates: []Candidate{chaptered, copied}}
	analyzer := &Analyzer{repo: repo, extractor: &fakeFingerprintExtractor{}, config: DefaultConfig("ffmpeg"), logger: slog.New(slog.DiscardHandler)}

	if _, err := analyzer.RunEpisodes(context.Background(), EpisodeMarkerKinds{Intro: true}, func(float64, string) {}); err != nil {
		t.Fatalf("RunEpisodes: %v", err)
	}
	if len(repo.withdrawals) != 1 || repo.withdrawals[0].FileID != 2 {
		t.Fatalf("withdrawals %+v, want only the 60-120 s copy withdrawn", repo.withdrawals)
	}
	if len(repo.patches) != 1 || repo.patches[0].FileID != 2 || repo.patches[0].Algorithm != EpisodeVersionCopyAlgorithm ||
		repo.patches[0].Start != 61 || repo.patches[0].End != 121 {
		t.Fatalf("patches %+v, want the kept 61-121 s chapter intro copied to file 2", repo.patches)
	}

	// A legacy chapter:silence:v1 end may run far past its chapter, so a kept
	// one is not copied.
	chaptered.IntroEnd, chaptered.IntroMarkersAlgorithm = floatPtr(148), strPtr(legacyChapterSilenceAlgorithm)
	repo = &fakeIntroRepository{enabledLibraries: 1, eligibleCandidates: []Candidate{chaptered, copied}}
	analyzer.repo = repo
	if _, err := analyzer.RunEpisodes(context.Background(), EpisodeMarkerKinds{Intro: true}, func(float64, string) {}); err != nil {
		t.Fatalf("RunEpisodes: %v", err)
	}
	for _, patch := range repo.patches {
		if patch.FileID == 2 {
			t.Fatalf("patch %+v, want no copy of the legacy 61-148 s intro", patch)
		}
	}
}

// A version is copied the intro of a version whose duration matches its own,
// though a version of another duration holds a higher ranked chapter intro.
// A file whose own chapters produce an intro that this run failed to store
// keeps waiting for its own chapter; a sibling's intro is not copied onto it.
func TestRunEpisodesDoesNotCopyOntoAFileWhoseOwnChapterIntroFailed(t *testing.T) {
	scanner := models.MarkerSourceScanner
	keptChapters := []models.MediaChapter{chapter("Prologue", 0, 61), chapter("Intro", 61, 121), chapter("Part A", 121, 1400)}
	ownChapters := []models.MediaChapter{chapter("Prologue", 0, 200), chapter("Intro", 200, 260), chapter("Part A", 260, 1400)}
	kept := Candidate{FileID: 1, EpisodeID: "ep1", SeasonID: "season1", MediaFolderID: 7, FileHash: "hash1", FileSize: 1, DurationSeconds: 1422, Chapters: keptChapters}
	kept.IntroStart, kept.IntroEnd, kept.IntroMarkersSource, kept.IntroMarkersAlgorithm = floatPtr(61), floatPtr(121), &scanner, strPtr(ChapterAlgorithm)
	failed := Candidate{FileID: 2, EpisodeID: "ep1", SeasonID: "season1", MediaFolderID: 7, FileHash: "hash2", FileSize: 2, DurationSeconds: 1421, Chapters: ownChapters}
	repo := &fakeIntroRepository{enabledLibraries: 1, eligibleCandidates: []Candidate{kept, failed}}
	repo.patchErr = func(patch MarkerPatch) error {
		if patch.FileID == 2 && patch.Algorithm != EpisodeVersionCopyAlgorithm {
			return errors.New("write failed")
		}
		return nil
	}
	analyzer := &Analyzer{repo: repo, extractor: &fakeFingerprintExtractor{}, config: DefaultConfig("ffmpeg"), logger: slog.New(slog.DiscardHandler)}

	if _, err := analyzer.RunEpisodes(context.Background(), EpisodeMarkerKinds{Intro: true}, func(float64, string) {}); err != nil {
		t.Fatalf("RunEpisodes: %v", err)
	}
	for _, patch := range repo.patches {
		if patch.FileID == 2 && patch.Algorithm == EpisodeVersionCopyAlgorithm {
			t.Fatalf("patch %+v, want no copy onto file 2, whose own chapter intro failed to store", patch)
		}
	}
}

func TestRunEpisodesCopiesFromAVersionOfMatchingDuration(t *testing.T) {
	scanner := models.MarkerSourceScanner
	chapters := []models.MediaChapter{chapter("Prologue", 0, 61), chapter("Intro", 61, 121), chapter("Part A", 121, 1400)}
	placed := Candidate{FileID: 1, EpisodeID: "ep1", SeasonID: "season1", MediaFolderID: 7, FileHash: "hash1", FileSize: 1, DurationSeconds: 1422, Chapters: chapters}
	kept := Candidate{FileID: 2, EpisodeID: "ep1", SeasonID: "season1", MediaFolderID: 7, FileHash: "hash2", FileSize: 2, DurationSeconds: 1450, Chapters: chapters}
	kept.IntroStart, kept.IntroEnd, kept.IntroMarkersSource, kept.IntroMarkersAlgorithm = floatPtr(61), floatPtr(124), &scanner, strPtr(ChapterSilenceAlgorithm)
	target := Candidate{FileID: 3, EpisodeID: "ep1", SeasonID: "season1", MediaFolderID: 7, FileHash: "hash3", FileSize: 3, DurationSeconds: 1421}
	repo := &fakeIntroRepository{enabledLibraries: 1, eligibleCandidates: []Candidate{kept, placed, target}}
	analyzer := &Analyzer{repo: repo, extractor: &fakeFingerprintExtractor{}, config: DefaultConfig("ffmpeg"), logger: slog.New(slog.DiscardHandler)}

	if _, err := analyzer.RunEpisodes(context.Background(), EpisodeMarkerKinds{Intro: true}, func(float64, string) {}); err != nil {
		t.Fatalf("RunEpisodes: %v", err)
	}
	for _, patch := range repo.patches {
		if patch.FileID == 3 {
			if patch.Algorithm != EpisodeVersionCopyAlgorithm || patch.Start != 61 || patch.End != 121 {
				t.Fatalf("patch %+v, want file 1's 61-121 s intro copied", patch)
			}
			return
		}
	}
	t.Fatalf("patches %+v, want an intro copied to file 3", repo.patches)
}

// A low provider score alone cannot confirm the timing of a chapter
// after a recap. It must not replace an earlier intro before comparison.
func TestRecapChapterRequiresEvidenceToDisplaceProvider(t *testing.T) {
	file := Candidate{FileID: 1, EpisodeID: "ep1", DurationSeconds: 1500,
		Chapters:           []models.MediaChapter{chapter("Recap", 0, 90), chapter("Scene", 90, 102), chapter("Intro", 102, 152)},
		IntroMarkersSource: strPtr(models.MarkerSourcePlugin), IntroMarkersConfidence: floatPtr(0.8), IntroStart: floatPtr(12), IntroEnd: floatPtr(62)}
	if got := runSeason(t, []Candidate{file}, nil); len(got) > 0 {
		t.Fatalf("overwrote an online intro with an unverified chapter: %+v", got)
	}
}

// A lone episode cannot use the season comparison. Its own chapter can
// still resolve a provider pair if no recap makes that chapter suspect.
func TestSingleEpisodeChapterResolvesProviderPair(t *testing.T) {
	file := Candidate{FileID: 1, EpisodeID: "ep1", SeasonID: "season1", DurationSeconds: 1500,
		Chapters:           []models.MediaChapter{chapter("Scene", 0, 120), chapter("Intro", 120, 200)},
		IntroMarkersSource: new(models.MarkerSourcePlugin), IntroMarkersConfidence: new(1.0),
		IntroStart: new(10.0), IntroEnd: new(90.0), ProviderIntros: []models.MarkerSegment{
			{Kind: "intro", StartSeconds: 10, EndSeconds: 90},
			{Kind: "intro", StartSeconds: 120, EndSeconds: 200},
		}}
	if got := runSeason(t, []Candidate{file}, nil); len(got) != 1 || got[0].Start != 120 || got[0].End != 200 {
		t.Fatalf("unresolved provider pair despite matching chapter: %+v", got)
	}
	file.Chapters[0] = chapter("Recap", 0, 120)
	if got := runSeason(t, []Candidate{file}, nil); len(got) != 0 {
		t.Fatalf("chapter following a recap resolved the provider pair: %+v", got)
	}
}

func TestOnlyCompleteComparisonCanReplaceRecapCorrection(t *testing.T) {
	season, fingerprints := seasonWithSharedIntro(t)
	file := &season[0]
	file.Chapters = []models.MediaChapter{chapter("Recap", 0, 90), chapter("Scene", 90, 130), chapter("Intro", 130, 180)}
	file.IntroStart, file.IntroEnd = new(40.0), new(90.0)
	file.IntroMarkersSource, file.IntroMarkersAlgorithm = new(models.MarkerSourceScanner), new(ChromaprintRecapAlgorithm)
	file.IntroMarkersConfidence = new(0.9)
	held := season[1]
	held.FileID, held.EpisodeID = 3, "ep3"
	held.IntroStart, held.IntroEnd, held.IntroMarkersSource = new(10.0), new(60.0), new(models.MarkerSourcePlugin)
	for _, patch := range runSeason(t, append(season, held), fingerprints) {
		if patch.FileID == file.FileID {
			t.Errorf("incomplete comparison replaced a correction: %+v", patch)
		}
	}
	// Once the whole group agrees on different audio, an episode refresh
	// must not put the suspect chapter back over that new match.
	placed := runSeason(t, season, fingerprints)
	if len(placed) == 0 || placed[0].FileID != file.FileID || placed[0].Start >= 20 {
		t.Fatalf("complete comparison missed the earlier theme: %+v", placed)
	}
	file.IntroStart, file.IntroEnd = &placed[0].Start, &placed[0].End
	file.IntroMarkersAlgorithm, file.IntroMarkersConfidence = &placed[0].Algorithm, &placed[0].Confidence
	repo := &fakeIntroRepository{episodeCandidates: map[string][]Candidate{file.EpisodeID: {*file}}}
	a := &Analyzer{repo: repo, extractor: &fakeFingerprintExtractor{}, config: DefaultConfig("ffmpeg"), logger: slog.New(slog.DiscardHandler)}
	if _, err := a.AnalyzeEpisodeKinds(t.Context(), file.EpisodeID, EpisodeMarkerKinds{Intro: true}); err != nil {
		t.Fatal(err)
	}
	if len(repo.patches) != 0 {
		t.Fatalf("refresh restored the suspect chapter: %+v", repo.patches)
	}
}

// The season no longer shares the audio saved by an earlier run. Its own
// chapter is now the file's only evidence, even outside the opening sample.
func TestUnmatchedAudioFallsBackToChapter(t *testing.T) {
	season, fp := seasonWithSharedIntro(t)
	f := &season[0]
	f.IntroMarkersSource = new(models.MarkerSourceScanner)
	f.IntroMarkersAlgorithm = new(ChromaprintAlgorithm)
	f.IntroStart, f.IntroEnd = new(13.0), new(62.0)
	fp[f.FileID].Points = randomPoints(900, 347, 0)
	f.Chapters = []models.MediaChapter{chapter("Intro", 730, 779)}
	got := runSeason(t, season, fp)
	if len(got) != 1 || got[0].Start != 730 || got[0].End != 779 {
		t.Errorf("missing chapter outside the window: %+v", got)
	}

	f.Chapters = []models.MediaChapter{chapter("Intro", 40, 89)}
	repo := &fakeIntroRepository{enabledLibraries: 1, eligibleCandidates: season, fingerprints: fp, patchErr: func(MarkerPatch) error { return errors.New("cannot store chapter") }}
	a := &Analyzer{repo: repo, extractor: &fakeFingerprintExtractor{}, config: DefaultConfig("ffmpeg"), logger: slog.New(slog.DiscardHandler)}
	summary, err := a.RunEpisodes(t.Context(), EpisodeMarkerKinds{Intro: true}, func(float64, string) {})
	if err != nil || len(summary.Errors) == 0 || len(repo.upsertedStates) != 1 || repo.upsertedStates[0].Status != seasonStatusFailed || len(repo.withdrawals) > 0 {
		t.Fatalf("failed restoration must keep the marker and retry: %v, %v, %+v, %+v", err, summary.Errors, repo.upsertedStates, repo.withdrawals)
	}
}

// An unrelated chapter also matches the displaced timing on episode 1.
// The direct theme must win on later comparisons, even after the file
// holds the audio correction instead of its original chapter.
func TestDisplacementRequiresCompleteGroup(t *testing.T) {
	cfg := DefaultConfig("ffmpeg")
	theme, cue := randomPoints(400, 5600, 1), randomPoints(400, 6500, 1)
	var season []Candidate
	fp := map[int]*Fingerprint{}
	for i, pos := range []int{92, 236, 820, 192} {
		id := i + 1
		c := Candidate{FileID: id, EpisodeID: fmt.Sprintf("ep%d", id), EpisodeNumber: id, SeasonID: "s1", MediaFolderID: 1, FileHash: fmt.Sprintf("f%d", id), FileSize: 1000, DurationSeconds: 1500, CodecAudio: "aac"}
		points := pointsSharing(1400, uint64(id), theme, pos)
		if id == 1 {
			copy(points[824:], cue)
			c.Chapters = []models.MediaChapter{chapter("Intro", 102, 152)}
		}
		if id == 4 {
			copy(points[pos:], cue)
			c.Chapters = []models.MediaChapter{chapter("Intro", float64(pos)*exactChromaprintHopSeconds, float64(pos+400)*exactChromaprintHopSeconds)}
		}
		season = append(season, c)
		fp[id] = cachedFingerprint(c, cfg, points)
	}
	held := season[1]
	held.FileID, held.EpisodeID = 5, "ep5"
	held.IntroStart, held.IntroEnd, held.IntroMarkersSource = new(10.0), new(60.0), new(models.MarkerSourcePlugin)
	run := func(files []Candidate, want int) *fakeIntroRepository {
		t.Helper()
		repo := &fakeIntroRepository{enabledLibraries: 1, eligibleCandidates: files, fingerprints: fp}
		a := &Analyzer{repo: repo, extractor: &fakeFingerprintExtractor{}, config: cfg, logger: slog.New(slog.DiscardHandler)}
		got, err := a.RunEpisodes(t.Context(), EpisodeMarkerKinds{Intro: true}, func(float64, string) {})
		if err != nil || len(got.Errors) > 0 || got.DisplacedChapterIntrosWithdrawn != want {
			t.Errorf("corrected %d chapters, want %d: %v %v", got.DisplacedChapterIntrosWithdrawn, want, got.Errors, err)
		}
		return repo
	}
	run(append(season, held), 0)

	// A fifth episode has audio, but extraction returns no points.
	// The remaining four cannot authorize a correction on their own.
	missing := season[1]
	missing.FileID, missing.EpisodeID = 5, "ep5"
	partial := run(append(season, missing), 0)
	if len(partial.upsertedStates) != 1 || partial.upsertedStates[0].Status != seasonStatusPartial {
		t.Errorf("empty fingerprint settled the group: %+v", partial.upsertedStates)
	}
	missing.CodecAudio = ""
	run(append(season, missing), 1)
	f := &season[0]
	for _, p := range run(season, 1).patches {
		if p.FileID == f.FileID {
			f.applyIntroPatch(p)
		}
	}
	if f.IntroStart == nil || *f.IntroStart > 20 {
		t.Fatal("direct theme did not replace displaced chapter")
	}
	for _, files := range [][]Candidate{season, append(season, held)} {
		for _, p := range run(files, 0).patches {
			if p.FileID == f.FileID && p.Start > 20 {
				t.Errorf("comparison restored the displaced timing: %+v", p)
			}
		}
	}

	// A peer's Opening hides the 50-second Intro. A 45-second match
	// fits the previous 48-second correction but not the original chapter.
	season[1].Chapters = []models.MediaChapter{chapter("Opening", 55, 105)}
	for i, pos := range []int{236, 820} {
		fp[i+2].Points = pointsSharing(1400, uint64(i+2), theme[:370], pos)
	}
	for _, p := range run(season[:3], 0).patches {
		if p.FileID == f.FileID && p.End-p.Start < 46 {
			t.Errorf("unrelated block replaced the correction: %+v", p)
		}
	}

	// After a complete scan loses the match, carry its writes forward
	// to the next scan as a database reload would.
	season[1].Chapters = nil
	fp[2].Points = randomPoints(1400, 722, 0)
	lost := run(season[:2], 0)
	for _, p := range lost.patches {
		if p.FileID == f.FileID {
			f.applyIntroPatch(p)
		}
	}
	if len(lost.withdrawals) > 0 || *f.IntroStart > 20 {
		t.Errorf("lost verified correction after the theme partner disappeared: %+v", lost.patches)
	}

	// Another episode can temporarily make "Intro" mean a cold open.
	// The rejected chapter is still on disk when that episode leaves.
	season[1].Chapters = []models.MediaChapter{chapter("Opening", 55, 105)}
	for _, chapters := range [][]models.MediaChapter{
		f.Chapters,
		{f.Chapters[0], chapter("Scene", 152, 180), chapter("Opening Credits", 180, 240)},
	} {
		f.Chapters = chapters
		checkHiddenChapterCorrection(t, run(season[:2], 0), f.FileID)
	}
	season[1].Chapters = nil
	// The reverse change hides a rejected Opening Credits behind an
	// Intro that agrees with the correction. Keep the rejection, too.
	reverse := *f
	reverse.Chapters = []models.MediaChapter{chapter("Intro", 12, 60.7), chapter("Scene", 60.7, 102), chapter("Opening Credits", 102, 152)}
	checkHiddenChapterCorrection(t, run([]Candidate{reverse, season[1]}, 0), f.FileID)

	// With a theme partner held out, only a cue inside the rejected
	// chapter matches. The old chapter must not teach episode 2 its bounds.
	fp[2].Points = pointsSharing(1400, 2, cue[:245], 193)
	for _, p := range run([]Candidate{*f, season[1], held}, 0).patches {
		if p.FileID == 2 && p.Algorithm == ChromaprintAnchorAlgorithm {
			t.Errorf("rejected chapter became an anchor: %+v", p)
		}
	}
}

func checkHiddenChapterCorrection(t *testing.T, hidden *fakeIntroRepository, fileID int) {
	t.Helper()
	for _, w := range hidden.withdrawals {
		if w.FileID == fileID {
			t.Error("another episode's Opening chapter erased the correction")
		}
	}
	for _, p := range hidden.patches {
		if p.FileID == fileID {
			t.Errorf("another episode's Opening changed the correction to %.3f–%.3f", p.Start, p.End)
		}
	}
}
