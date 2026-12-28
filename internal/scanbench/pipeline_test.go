package scanbench

import (
	"testing"
)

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
