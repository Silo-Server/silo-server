package intromarkers

import (
	"context"
	"log/slog"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

// seasonWithSharedIntro is two episodes that share the same audio at different
// offsets, which is what places an intro by comparison.
func seasonWithSharedIntro(t *testing.T) ([]Candidate, map[int]*Fingerprint) {
	t.Helper()
	cfg := DefaultConfig("ffmpeg")
	shared := randomPoints(400, 5600, 1)
	sharedAt := map[int]int{1: 100, 2: 107}
	var season []Candidate
	fingerprints := map[int]*Fingerprint{}
	for id := 1; id <= 2; id++ {
		suffix := string(rune('0' + id))
		candidate := Candidate{FileID: id, EpisodeID: "ep" + suffix, EpisodeNumber: id, SeasonID: "season1",
			MediaFolderID: 7, FileHash: "hash" + suffix, FileSize: int64(id), DurationSeconds: 1422, CodecVideo: "h264"}
		season = append(season, candidate)
		fingerprints[id] = cachedFingerprint(candidate, cfg, pointsSharing(900, uint64(id), shared, sharedAt[id]))
	}
	return season, fingerprints
}

func runSeason(t *testing.T, season []Candidate, fingerprints map[int]*Fingerprint) []MarkerPatch {
	t.Helper()
	repo := &fakeIntroRepository{enabledLibraries: 1, eligibleCandidates: season, fingerprints: fingerprints}
	analyzer := &Analyzer{repo: repo, extractor: &fakeFingerprintExtractor{}, config: DefaultConfig("ffmpeg"), logger: slog.New(slog.DiscardHandler)}
	if _, err := analyzer.RunEpisodes(context.Background(), EpisodeMarkerKinds{Intro: true}, func(float64, string) {}); err != nil {
		t.Fatalf("RunEpisodes: %v", err)
	}
	return repo.patches
}

// A chapter that cuts a second past the placed edge is a boundary the release
// authored, so the edge takes it — the title, written in the release's own
// language, does not have to be read for that.
func TestIntroPlacedByComparisonTakesABareChapterEdge(t *testing.T) {
	season, fingerprints := seasonWithSharedIntro(t)
	placed := runSeason(t, season, fingerprints)
	if len(placed) == 0 {
		t.Fatal("the season placed no intro without chapters")
	}
	for i := range season {
		season[i].Chapters = chaptersAt("Kapitel 2", placed[i].Start+1.2, placed[i].End+120)
	}
	snapped := runSeason(t, season, fingerprints)
	if len(snapped) != len(placed) {
		t.Fatalf("patches %d, want %d", len(snapped), len(placed))
	}
	for i, patch := range snapped {
		if patch.Start != placed[i].Start+1.2 || patch.End != placed[i].End {
			t.Fatalf("patch %+v, want %+v moved onto the chapter edge at %v", patch, placed[i], placed[i].Start+1.2)
		}
	}
}

// A chapter titled for the intro still places the marker itself rather than
// leaving the time the comparison gave.
func TestIntroPlacedByComparisonUsesTheNamedChapter(t *testing.T) {
	season, fingerprints := seasonWithSharedIntro(t)
	placed := runSeason(t, season, fingerprints)
	if len(placed) == 0 {
		t.Fatal("the season placed no intro without chapters")
	}
	for i := range season {
		season[i].Chapters = []models.MediaChapter{{Title: "Intro", StartSeconds: 0, EndSeconds: 60}}
	}
	chaptered := runSeason(t, season, fingerprints)
	if len(chaptered) == 0 {
		t.Fatal("the named chapter placed no intro")
	}
	if chaptered[0].Algorithm != ChapterAlgorithm {
		t.Fatalf("algorithm %q, want the chapter to place the intro", chaptered[0].Algorithm)
	}
	if chaptered[0].Start != 0 || chaptered[0].End != 60 {
		t.Fatalf("intro %v-%v, want the named chapter's 0-60", chaptered[0].Start, chaptered[0].End)
	}
}
