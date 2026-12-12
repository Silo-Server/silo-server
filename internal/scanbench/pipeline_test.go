package scanbench

import (
	"bytes"
	"crypto/sha256"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/matroska"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

func TestSyntheticProviderIncludesIncrementalEpisodeBeforeScan(t *testing.T) {
	cfg := DefaultPipelineConfig()
	cfg.Series = 84
	cfg.EpisodesPerSeries = 2
	tree, err := BuildSyntheticTree(t.TempDir(), kindSeries, cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	provider := newBenchProvider(tree.Titles, 0)
	title := tree.Titles[20]
	episodes, err := provider.GetEpisodes(t.Context(), metadata.EpisodesRequest{
		ProviderIDs: title.providerIDs(), SeasonNumber: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(episodes, func(ep metadata.EpisodeResult) bool { return ep.EpisodeNumber == 70 }) {
		t.Fatalf("provider episodes %+v, missing planned S01E70", episodes)
	}
	added, err := tree.AddIncrementalFiles(provider)
	if err != nil {
		t.Fatal(err)
	}
	if added != 21 || filepath.Base(tree.Files[len(tree.Files)-1]) != title.Title+" (2015) - S01E70.mp4" {
		t.Fatalf("added %d, final file %s; want 21 additions ending at S01E70", added, tree.Files[len(tree.Files)-1])
	}
}

func TestSyntheticCodesStayUniqueBeyondThreeLetters(t *testing.T) {
	if got := syntheticCode(2); got != "Aad" {
		t.Fatalf("syntheticCode(2) = %q, want Aad after reserved Aac", got)
	}
	seen := make(map[string]bool)
	for i := range 20_000 {
		code := syntheticCode(i)
		if seen[code] {
			t.Fatalf("syntheticCode(%d) reused %q", i, code)
		}
		seen[code] = true
	}
}

func TestSyntheticMatroskaCopiesAreValidAndDistinct(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is required to generate a Matroska clip")
	}
	dir := t.TempDir()
	base := filepath.Join(dir, "base.mkv")
	if err := GenerateBaseClip(t.Context(), ffmpeg, base); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultPipelineConfig()
	cfg.Movies = 2
	cfg.Series = 1
	cfg.EpisodesPerSeries = 2
	movies, err := BuildSyntheticTree(dir, kindMovies, cfg, base)
	if err != nil {
		t.Fatal(err)
	}
	series, err := BuildSyntheticTree(dir, kindSeries, cfg, base)
	if err != nil {
		t.Fatal(err)
	}
	files := append(movies.Files, series.Files...)
	sizes := make(map[int]bool)
	digests := make(map[[sha256.Size]byte]bool)
	for _, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		id, _, _, err := matroska.ReadElementHeader(bytes.NewReader(data), 0)
		if err != nil || id != matroska.IDEBML {
			t.Fatalf("ReadElementHeader(%s) = (0x%x, %v), want EBML header", filepath.Base(path), id, err)
		}
		digest := sha256.Sum256(data)
		if sizes[len(data)] || digests[digest] {
			t.Fatalf("Matroska copy %s repeated a size or digest", filepath.Base(path))
		}
		sizes[len(data)] = true
		digests[digest] = true
	}
	t.Run("scanner", func(t *testing.T) {
		ffprobe, err := exec.LookPath("ffprobe")
		if err != nil {
			t.Skip("ffprobe is required to verify scanner probing")
		}
		cfg.RealProbe = true
		cfg.FFprobePath = ffprobe
		probePath, err := pipelineProbePath(t.Context(), cfg, dir, base)
		if err != nil {
			t.Fatal(err)
		}
		if probePath != ffprobe {
			t.Fatalf("real mode probe path = %q, want native executable %q", probePath, ffprobe)
		}
		for _, path := range files {
			res, err := scanner.ProbeFile(t.Context(), probePath, path)
			if err != nil || res == nil || res.Duration <= 0 {
				t.Fatalf("ProbeFile(%s) = (%+v, %v), want valid duration", filepath.Base(path), res, err)
			}
		}
	})
}

func TestScorePipelineIdentityMatchesDetectsSwappedIdentities(t *testing.T) {
	tree := &SyntheticTree{
		Kind:          kindMovies,
		Root:          "/media/movies",
		ExpectedItems: 2,
		Titles: []SyntheticTitle{
			{Title: "Bench Movie A", Year: 2020, Kind: kindMovie, ID: "500000", Folder: "Bench Movie A (2020)"},
			{Title: "Bench Movie B", Year: 2021, Kind: kindMovie, ID: "500001", Folder: "Bench Movie B (2021)"},
		},
	}
	swapped := []pipelineFileMatch{
		{filePath: "/media/movies/Bench Movie A (2020)/Bench Movie A (2020).mkv", status: "matched", tmdbID: "500001"},
		{filePath: "/media/movies/Bench Movie B (2021)/Bench Movie B (2021).mkv", status: "matched", tmdbID: "500000"},
	}
	tree.Files = []string{swapped[0].filePath, swapped[1].filePath}
	acc := scorePipelineIdentityMatches(tree, swapped)
	if acc.MatchedItems != 0 || acc.WrongItems != 2 || acc.MatchPct != 0 {
		t.Fatalf("swapped accuracy = %+v, want 0 matched, 2 wrong, 0%%", acc)
	}

	correct := []pipelineFileMatch{
		{filePath: "/media/movies/Bench Movie A (2020)/Bench Movie A (2020).mkv", status: "matched", tmdbID: "500000"},
		{filePath: "/media/movies/Bench Movie B (2021)/Bench Movie B (2021).mkv", status: "matched", tmdbID: "500001"},
	}
	accOK := scorePipelineIdentityMatches(tree, correct)
	if accOK.MatchedItems != 2 || accOK.WrongItems != 0 || accOK.MatchPct != 100 {
		t.Fatalf("correct accuracy = %+v, want 2 matched, 0 wrong, 100%%", accOK)
	}
}

func TestScorePipelineRejectsSwappedEpisodesAndMissingVersions(t *testing.T) {
	const one, two = "/tv/Show/S01E01.mkv", "/tv/Show/S01E02.mkv"
	tree := &SyntheticTree{Kind: kindSeries, Root: "/tv", ExpectedItems: 1, ExpectedEps: 2,
		Titles: []SyntheticTitle{{Kind: kindSeries, Folder: "Show", ID: "42"}},
		Files:  []string{one, two}, episodes: map[string]episodePosition{one: {1, 1}, two: {1, 2}}}
	a := pipelineFileMatch{filePath: one, status: "matched", tvdbID: "42", position: episodePosition{1, 2}}
	b := pipelineFileMatch{filePath: two, status: "matched", tvdbID: "42", position: episodePosition{1, 1}}
	got := scorePipelineIdentityMatches(tree, []pipelineFileMatch{a, b})
	if got.LinkedEpFiles != 0 || got.WrongEpFiles != 2 || got.WrongItems != 1 {
		t.Fatalf("swapped episodes: %+v", got)
	}
	a.position, b.position = b.position, a.position
	got = scorePipelineIdentityMatches(tree, []pipelineFileMatch{a})
	if got.LinkedEpFiles != 1 || got.UnmatchedItems != 1 {
		t.Fatalf("missing episode: %+v", got)
	}
	got = scorePipelineIdentityMatches(tree, []pipelineFileMatch{a, b})
	if got.LinkedEpFiles != 2 || got.MatchedItems != 1 {
		t.Fatalf("expected two correct links: %+v", got)
	}
}
