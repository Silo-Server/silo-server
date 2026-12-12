package scanbench_test

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/scanbench"
)

func TestDefaultMatchCorpusLoadsAndEvaluates(t *testing.T) {
	corpus, err := scanbench.LoadDefaultMatchCorpus()
	if err != nil {
		t.Fatalf("LoadDefaultMatchCorpus: %v", err)
	}
	if len(corpus.Cases) < 30 {
		t.Fatalf("expected rich default corpus, got %d cases", len(corpus.Cases))
	}
	seenIDs := make(map[string]struct{}, len(corpus.Cases))
	for _, mc := range corpus.Cases {
		if mc.ID == "" {
			t.Fatal("match case has empty id")
		}
		if _, dup := seenIDs[mc.ID]; dup {
			t.Fatalf("duplicate match case id %q", mc.ID)
		}
		seenIDs[mc.ID] = struct{}{}
	}

	res, err := scanbench.RunMatchSuite(corpus, 2)
	if err != nil {
		t.Fatalf("RunMatchSuite: %v", err)
	}
	if res.RuntimeUnavailable == 0 {
		for _, mc := range corpus.Cases {
			if mc.DurationSeconds <= 0 || mc.ExpectMatch.Outcome != "matched" {
				continue
			}
			winner, matched := runtimeSelection(mc)
			if !matched || winner != mc.ExpectMatch.ID {
				t.Errorf("%s: runtime selected %q, want %q", mc.ID, winner, mc.ExpectMatch.ID)
			}
		}
	}
	if res.TotalCases != len(corpus.Cases) {
		t.Fatalf("TotalCases=%d, want %d", res.TotalCases, len(corpus.Cases))
	}
	if res.ParseFailed != 0 {
		t.Fatalf("expected 0 parse failures on default corpus, got %d: %+v", res.ParseFailed, res.Misses)
	}
	if res.FalsePositives != 0 {
		t.Fatalf("expected 0 false positives on negative guardrail cases, got %d: %+v", res.FalsePositives, res.Misses)
	}
	if res.Wrong != 0 {
		t.Fatalf("expected 0 wrong matches on default corpus, got %d: %+v", res.Wrong, res.Misses)
	}
}

func runtimeSelection(mc scanbench.MatchCase) (string, bool) {
	_, _, _, winner, matched, _, _ := scanbench.EvaluateMatchCase(mc)
	if winner == nil {
		return "", false
	}
	return winner.ProviderIDs[mc.ExpectMatch.Provider], matched
}

func TestMatchOverallPassRequiresParseAndMatch(t *testing.T) {
	positive := scanbench.MatchCase{
		ID:          "positive",
		LibraryType: "movies",
		LibraryRoot: "/media/movies",
		FilePath:    "/media/movies/Bench Film (2020)/Bench Film (2020).mkv",
		SearchResults: []scanbench.CorpusSearchResult{{
			Name: "Bench Film", Year: 2020, Provider: "tmdb", ProviderIDs: map[string]string{"tmdb": "123"},
		}},
		ExpectMatch: scanbench.MatchExpectation{Outcome: "matched", Provider: "tmdb", ID: "123"},
	}
	negative := positive
	negative.ID = "negative"
	negative.SearchResults = nil
	negative.ExpectMatch = scanbench.MatchExpectation{Outcome: "unmatched"}
	badPositive, badNegative := positive, negative
	badPositive.ID, badNegative.ID = "bad-positive-parse", "bad-negative-parse"
	badPositive.ExpectParse = &scanbench.ParseExpectation{Title: "Different Title"}
	badNegative.ExpectParse = badPositive.ExpectParse
	corpus := &scanbench.MatchCorpus{Cases: []scanbench.MatchCase{positive, negative, badPositive, badNegative}}
	res, err := scanbench.RunMatchSuite(corpus, 1)
	if err != nil {
		t.Fatal(err)
	}
	if res.ParseFailed != 2 || res.Correct != 2 || res.TrueNegatives != 2 || res.OverallPassPct != 50 {
		t.Fatalf("got parse failures %d, correct %d, true negatives %d, overall pass %v%%; want 2, 2, 2, 50%%",
			res.ParseFailed, res.Correct, res.TrueNegatives, res.OverallPassPct)
	}
}

func TestBuildSyntheticTree(t *testing.T) {
	cfg := scanbench.DefaultPipelineConfig()
	cfg.Movies = 15
	cfg.Series = 4
	cfg.EpisodesPerSeries = 8

	dir := t.TempDir()
	movies, err := scanbench.BuildSyntheticTree(dir, "movies", cfg, "")
	if err != nil {
		t.Fatalf("BuildSyntheticTree movies: %v", err)
	}
	if movies.ExpectedItems != 15 {
		t.Fatalf("ExpectedItems=%d want 15", movies.ExpectedItems)
	}
	// 15 movies + 1 extra version (2160p) + 1 extra part (cd2) = 17 video files.
	if len(movies.Files) != 17 {
		t.Fatalf("movie files=%d want 17", len(movies.Files))
	}

	series, err := scanbench.BuildSyntheticTree(dir, "series", cfg, "")
	if err != nil {
		t.Fatalf("BuildSyntheticTree series: %v", err)
	}
	if series.ExpectedItems != 4 {
		t.Fatalf("series ExpectedItems=%d want 4", series.ExpectedItems)
	}
	// 4*8 = 32 episodes, minus 1 because show 0 combines S01E01-E02 into one file -> 31 files.
	if len(series.Files) != 31 {
		t.Fatalf("series files=%d want 31", len(series.Files))
	}
}

func TestReportRoundTripAndCompare(t *testing.T) {
	corpus, err := scanbench.LoadDefaultMatchCorpus()
	if err != nil {
		t.Fatal(err)
	}
	corpus.Cases = corpus.Cases[:1]
	base := scanbench.NewReport(scanbench.ReportKindMatch, "base", time.Now())
	base.Match, err = scanbench.RunMatchSuite(corpus, 1)
	if err != nil {
		t.Fatal(err)
	}
	cand := scanbench.NewReport(scanbench.ReportKindMatch, "cand", time.Now())
	cand.Match, err = scanbench.RunMatchSuite(corpus, 2)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	basePath := filepath.Join(dir, "base.json")
	candPath := filepath.Join(dir, "cand.json")
	if err := scanbench.WriteReport(basePath, base); err != nil {
		t.Fatalf("WriteReport base: %v", err)
	}
	if err := scanbench.WriteReport(candPath, cand); err != nil {
		t.Fatalf("WriteReport cand: %v", err)
	}
	gotBase, err := scanbench.LoadReport(basePath)
	if err != nil {
		t.Fatalf("LoadReport base: %v", err)
	}
	gotCand, err := scanbench.LoadReport(candPath)
	if err != nil {
		t.Fatalf("LoadReport cand: %v", err)
	}
	rows, err := scanbench.CompareReports(gotBase, gotCand)
	if err != nil {
		t.Fatalf("CompareReports: %v", err)
	}
	if len(rows) == 0 {
		t.Fatal("expected non-empty compare rows")
	}
	out := scanbench.FormatCompare(gotBase, gotCand, rows, true)
	if out == "" {
		t.Fatal("expected markdown compare output")
	}
}

func TestCompareMatchReportsRejectsChangedInputs(t *testing.T) {
	corpus, err := scanbench.LoadDefaultMatchCorpus()
	if err != nil {
		t.Fatal(err)
	}
	run := func() *scanbench.Report {
		t.Helper()
		report, err := scanbench.RunMatchSuite(corpus, 1)
		if err != nil {
			t.Fatal(err)
		}
		return &scanbench.Report{Kind: scanbench.ReportKindMatch, Match: report}
	}
	base := run()
	// Keep the name, version, case IDs, expectations and counts unchanged.
	corpus.Cases[0].FilePath = "/media/movies/Another Film (1999)/Another Film (1999).mkv"
	changed := run()
	missing, unavailable := *base.Match, *base.Match
	missing.CorpusSHA256 = ""
	unavailable.RuntimeUnavailable++
	for _, tc := range []struct {
		name  string
		match *scanbench.MatchReport
	}{
		{"different cases", changed.Match},
		{"missing fingerprint", &missing},
		{"different runtime coverage", &unavailable},
	} {
		candidate := &scanbench.Report{Kind: scanbench.ReportKindMatch, Match: tc.match}
		if rows, err := scanbench.CompareReports(base, candidate); err == nil || len(rows) > 0 {
			t.Errorf("%s: got %d comparison rows and error %v", tc.name, len(rows), err)
		}
	}
}

func TestComparePipelineReportsRequiresSameScenarios(t *testing.T) {
	base := &scanbench.Report{Kind: scanbench.ReportKindPipeline, Pipeline: &scanbench.PipelineReport{
		Scenarios: []scanbench.PipelineScenarioResult{{Name: "movies-first"}, {Name: "movies-noop"}},
	}}
	candidate := &scanbench.Report{Kind: scanbench.ReportKindPipeline, Pipeline: &scanbench.PipelineReport{
		Scenarios: []scanbench.PipelineScenarioResult{{Name: "movies-first"}, {Name: "series-first"}},
	}}
	rows, err := scanbench.CompareReports(base, candidate)
	if err == nil || !strings.Contains(err.Error(), `missing from baseline ["series-first"]`) ||
		!strings.Contains(err.Error(), `missing from candidate ["movies-noop"]`) || len(rows) != 0 {
		t.Fatalf("comparison returned rows %+v, error %v; want both missing scenarios and no rows", rows, err)
	}
}

func TestComparePipelineRequiresSameWorkload(t *testing.T) {
	base := &scanbench.Report{Kind: scanbench.ReportKindPipeline, Pipeline: &scanbench.PipelineReport{
		Config:    scanbench.PipelineConfigSummary{Movies: 100, Workers: 4},
		Scenarios: []scanbench.PipelineScenarioResult{{Name: "movies_first", Accuracy: &scanbench.PipelineAccuracy{ExpectedItems: 100}}},
	}}
	cand := &scanbench.Report{Kind: scanbench.ReportKindPipeline, Pipeline: &scanbench.PipelineReport{
		Config:    scanbench.PipelineConfigSummary{Movies: 100, Workers: 8},
		Scenarios: []scanbench.PipelineScenarioResult{{Name: "movies_first", Accuracy: &scanbench.PipelineAccuracy{ExpectedItems: 100}}},
	}}
	if _, err := scanbench.CompareReports(base, cand); err != nil {
		t.Fatal(err)
	}
	cand.Pipeline.Config.Movies = 10
	if _, err := scanbench.CompareReports(base, cand); err == nil {
		t.Fatal("accepted a smaller workload")
	}
	cand.Pipeline.Config.Movies = 100
	cand.Pipeline.Scenarios[0].Accuracy.ExpectedItems = 10
	if _, err := scanbench.CompareReports(base, cand); err == nil {
		t.Fatal("accepted different title totals")
	}
}

func TestComparePipelineReportsIncludesWrongMatchesAndEpisodeLinks(t *testing.T) {
	base := &scanbench.Report{Kind: scanbench.ReportKindPipeline, Pipeline: &scanbench.PipelineReport{
		Scenarios: []scanbench.PipelineScenarioResult{{
			Name: "series-first",
			Accuracy: &scanbench.PipelineAccuracy{
				ExpectedItems:   10,
				MatchedItems:    10,
				MatchPct:        100,
				ExpectedEpFiles: 100,
				LinkedEpFiles:   100,
			},
		}},
	}}
	cand := &scanbench.Report{Kind: scanbench.ReportKindPipeline, Pipeline: &scanbench.PipelineReport{
		Scenarios: []scanbench.PipelineScenarioResult{{
			Name: "series-first",
			Accuracy: &scanbench.PipelineAccuracy{
				ExpectedItems:   10,
				MatchedItems:    9,
				WrongItems:      1,
				MatchPct:        90,
				ExpectedEpFiles: 100,
				LinkedEpFiles:   80,
			},
		}},
	}}
	rows, err := scanbench.CompareReports(base, cand)
	if err != nil {
		t.Fatal(err)
	}
	byMetric := make(map[string]scanbench.CompareRow, len(rows))
	for _, row := range rows {
		byMetric[row.Metric] = row
	}
	if row, ok := byMetric["series-first wrong"]; !ok || row.Candidate != 1 || row.DirectionFlag != "worse" {
		t.Fatalf("wrong-items row = %+v (present=%v), want regression to 1", row, ok)
	}
	if row, ok := byMetric["series-first ep link%"]; !ok || row.Base != 100 || row.Candidate != 80 || row.DirectionFlag != "worse" {
		t.Fatalf("ep link%% row = %+v (present=%v), want regression 100->80", row, ok)
	}
	if row, ok := byMetric["series-first eps linked"]; !ok || row.Base != 100 || row.Candidate != 80 || row.DirectionFlag != "worse" {
		t.Fatalf("eps linked row = %+v (present=%v), want regression 100->80", row, ok)
	}
}

func TestCompareLiveAccuracyRejectsDifferentScope(t *testing.T) {
	makeReport := func(hash string, n int) *scanbench.Report {
		return &scanbench.Report{Kind: scanbench.ReportKindLive, Live: &scanbench.LiveReport{Workload: scanbench.LiveWorkload{FilesSHA256: "same"}, Accuracy: &scanbench.LiveAccuracyReport{
			ManifestSHA256: hash, Movies: &scanbench.LiveAccuracyKind{Total: 2, MissingFolders: n},
		}}}
	}
	base := makeReport("one", 0)
	for _, cand := range []*scanbench.Report{makeReport("one", 1), makeReport("two", 0)} {
		if rows, err := scanbench.CompareReports(base, cand); err == nil || len(rows) != 0 {
			t.Fatalf("incompatible live reports compared: %+v", rows)
		}
	}
}
