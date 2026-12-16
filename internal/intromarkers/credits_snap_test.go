package intromarkers

import (
	"context"
	"log/slog"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

// placeSeasonCredits runs the season credits comparison over a cached season
// whose files get the chapters chaptersFor returns, and returns the credits
// patches by file.
func placeSeasonCredits(t *testing.T, chaptersFor func(Candidate) []models.MediaChapter) map[int]MarkerPatch {
	t.Helper()
	repo := &fakeIntroRepository{}
	analyzer := &Analyzer{repo: repo, extractor: &fakeFingerprintExtractor{}, config: DefaultConfig("ffmpeg"), logger: slog.New(slog.DiscardHandler)}
	season := cachedCreditsSeason(t, analyzer, repo, 3)
	for i := range season {
		season[i].Chapters = chaptersFor(season[i])
	}
	group := candidateGroup{SeasonID: "season1", MediaFolderID: 7, AnalysisGroupKey: season[0].AnalysisGroupKey(), Candidates: season}
	if _, err := analyzer.analyzeCreditsGroup(context.Background(), group, analyzeGroupOptions{}); err != nil {
		t.Fatalf("analyzeCreditsGroup: %v", err)
	}
	placed := map[int]MarkerPatch{}
	for _, patch := range patchesOfKind(repo.patches, kindCredits) {
		placed[patch.FileID] = patch
	}
	return placed
}

// Credits placed from audio start on the release's own cut when an untitled
// chapter boundary sits a few seconds before the placement, and keep the
// placed start when the nearest boundary is out of reach.
func TestSeasonCreditsStartSnapsOntoANearbyChapterBoundary(t *testing.T) {
	placed := placeSeasonCredits(t, func(Candidate) []models.MediaChapter { return nil })
	if len(placed) == 0 {
		t.Fatal("the season placed no credits without chapters")
	}
	untitledAt := func(offset float64) func(Candidate) []models.MediaChapter {
		return func(c Candidate) []models.MediaChapter {
			cut := placed[c.FileID].Start + offset
			return []models.MediaChapter{
				{Title: "Chapter 1", StartSeconds: 0, EndSeconds: cut},
				{Title: "Chapter 2", StartSeconds: cut, EndSeconds: c.DurationSeconds},
			}
		}
	}

	near := placeSeasonCredits(t, untitledAt(-3))
	if len(near) != len(placed) {
		t.Fatalf("placed %d credits beside a nearby boundary, want %d", len(near), len(placed))
	}
	for fileID, patch := range near {
		if want := placed[fileID].Start - 3; patch.Start != want {
			t.Fatalf("file %d credits start %v, want the chapter boundary at %v", fileID, patch.Start, want)
		}
	}
	far := placeSeasonCredits(t, untitledAt(-8))
	if len(far) != len(placed) {
		t.Fatalf("placed %d credits beside a distant boundary, want %d", len(far), len(placed))
	}
	for fileID, patch := range far {
		if patch.Start != placed[fileID].Start {
			t.Fatalf("file %d credits start %v moved onto a boundary 8 s away from %v", fileID, patch.Start, placed[fileID].Start)
		}
	}
}

// Placed credits read chapter boundaries, so a rescan that adds or moves a
// file's chapters analyzes its settled season group again.
func TestCreditsInputSignatureCoversChapters(t *testing.T) {
	season := []Candidate{{FileID: 1, EpisodeID: "ep1", DurationSeconds: 1500}, {FileID: 2, EpisodeID: "ep2", DurationSeconds: 1500}}
	bare := creditsInputSignature(season)
	season[0].Chapters = []models.MediaChapter{{Title: "Chapter 1", StartSeconds: 0, EndSeconds: 1410}, {Title: "Chapter 2", StartSeconds: 1410, EndSeconds: 1500}}
	chaptered := creditsInputSignature(season)
	if chaptered == bare {
		t.Fatal("adding chapters left the credits input signature unchanged")
	}
	season[0].Chapters[1].StartSeconds = 1412
	if creditsInputSignature(season) == chaptered {
		t.Fatal("moving a chapter boundary left the credits input signature unchanged")
	}
}

// A server that cannot run tail passes keeps off a group a tail-capable run
// settled even when the group's chapters are new to it: under an earlier
// behavior version, whose signature had no chapters, or after a rescan that
// moved them. Its audio-only result would replace the audio and video credits
// written there. Its own audio-only state still re-runs on changed chapters.
func TestAudioOnlyCreditsRunKeepsTailSettledGroupWhenChaptersChange(t *testing.T) {
	repo := &fakeIntroRepository{}
	analyzer := &Analyzer{repo: repo, extractor: &fakeFingerprintExtractor{}, config: DefaultConfig("ffmpeg"), logger: slog.New(slog.DiscardHandler)}
	season := cachedCreditsSeason(t, analyzer, repo, 3)
	// An earlier behavior version settled the group before its signature
	// covered chapters.
	settledWithoutChapters := creditsInputSignature(season)
	settledChapters := []models.MediaChapter{{Title: "Chapter 1", StartSeconds: 0, EndSeconds: 1400}, {Title: "Chapter 2", StartSeconds: 1400, EndSeconds: season[0].DurationSeconds}}
	season[0].Chapters = settledChapters
	settledWithChapters := creditsInputSignature(season)
	season[0].Chapters = []models.MediaChapter{{Title: "Chapter 1", StartSeconds: 0, EndSeconds: 1402}, {Title: "Chapter 2", StartSeconds: 1402, EndSeconds: season[0].DurationSeconds}}
	group := candidateGroup{SeasonID: "season1", MediaFolderID: 7, AnalysisGroupKey: season[0].AnalysisGroupKey(), Candidates: season}

	for _, settled := range []struct {
		version   int
		signature string
	}{
		{creditsFirstTailBehaviorVersion, settledWithoutChapters},
		{CreditsBehaviorVersion, settledWithChapters},
	} {
		repo.seasonState = &SeasonState{InputSignature: settled.signature, Status: seasonStatusComplete}
		repo.seasonStateHash = creditsAnalysisConfigHash(true, settled.version)
		summary, err := analyzer.analyzeCreditsGroup(context.Background(), group, analyzeGroupOptions{persistState: true})
		if err != nil {
			t.Fatalf("analyzeCreditsGroup: %v", err)
		}
		if summary.CreditsGroupsSkipped != 1 || len(repo.patches) != 0 {
			t.Fatalf("version %d: summary %+v with patches %+v, want the tail-settled group skipped", settled.version, summary, repo.patches)
		}
	}

	repo.seasonState = &SeasonState{InputSignature: settledWithChapters, Status: seasonStatusComplete}
	repo.seasonStateHash = CreditsAnalysisConfigHash(false)
	if _, err := analyzer.analyzeCreditsGroup(context.Background(), group, analyzeGroupOptions{persistState: true}); err != nil {
		t.Fatalf("analyzeCreditsGroup: %v", err)
	}
	if len(patchesOfKind(repo.patches, kindCredits)) == 0 {
		t.Fatal("an audio-only group with changed chapters was not analyzed again")
	}
}
