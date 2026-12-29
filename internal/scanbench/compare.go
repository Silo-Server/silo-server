package scanbench

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
)

// CompareRow represents one metric comparison between base and candidate reports.
type CompareRow struct {
	Metric        string  `json:"metric"`
	Unit          string  `json:"unit,omitempty"`
	Base          float64 `json:"base"`
	Candidate     float64 `json:"candidate"`
	Delta         float64 `json:"delta"`
	DeltaPct      float64 `json:"delta_pct"`
	HigherIsGood  bool    `json:"higher_is_good"`
	DirectionFlag string  `json:"direction"` // "better", "worse", "same"
}

const fileUnit = "files"

type compareBuilder struct {
	rows []CompareRow
}

func (cb *compareBuilder) add(metric, unit string, base, cand float64, higherGood bool) {
	delta := cand - base
	pct := 0.0
	if base != 0 {
		pct = 100 * delta / math.Abs(base)
	}
	dir := "same"
	if math.Abs(delta) > 1e-6 {
		if (delta > 0) == higherGood {
			dir = "better"
		} else {
			dir = "worse"
		}
	}
	cb.rows = append(cb.rows, CompareRow{
		Metric:        metric,
		Unit:          unit,
		Base:          base,
		Candidate:     cand,
		Delta:         delta,
		DeltaPct:      pct,
		HigherIsGood:  higherGood,
		DirectionFlag: dir,
	})
}

// CompareReports compares two scanbench Reports of the same kind and returns
// row-by-row deltas.
func CompareReports(base, cand *Report) ([]CompareRow, error) {
	if base == nil || cand == nil {
		return nil, errors.New("both base and candidate reports are required")
	}
	if base.Kind != cand.Kind {
		return nil, fmt.Errorf("report kinds differ: base=%q candidate=%q", base.Kind, cand.Kind)
	}
	var cb compareBuilder
	switch base.Kind {
	case ReportKindMatch:
		if err := compareMatchReports(&cb, base.Match, cand.Match); err != nil {
			return nil, err
		}
	case ReportKindPipeline:
		if err := comparePipelineReports(&cb, base.Pipeline, cand.Pipeline); err != nil {
			return nil, err
		}
	case ReportKindLive:
		if err := compareLiveReports(&cb, base.Live, cand.Live); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("unsupported report kind %q", base.Kind)
	}
	return cb.rows, nil
}

func compareMatchReports(cb *compareBuilder, bm, cm *MatchReport) error {
	if bm == nil || cm == nil {
		return errors.New("missing match payload")
	}
	if bm.CorpusSHA256 == "" || cm.CorpusSHA256 == "" {
		return errors.New("missing match corpus fingerprint: regenerate both reports with scanbench match")
	}
	if bm.CorpusName != cm.CorpusName || bm.CorpusVersion != cm.CorpusVersion || bm.CorpusSHA256 != cm.CorpusSHA256 ||
		bm.TotalCases != cm.TotalCases || bm.PositiveCases != cm.PositiveCases || bm.NegativeCases != cm.NegativeCases {
		return errors.New("match corpora differ: use the same corpus and case inputs for both runs")
	}
	if bm.RuntimeUnavailable != cm.RuntimeUnavailable {
		return fmt.Errorf("movie runtime validation coverage differs: unavailable for %d vs %d cases", bm.RuntimeUnavailable, cm.RuntimeUnavailable)
	}
	if bm.RuntimeUnavailable > 0 {
		cb.add("Runtime unavailable", "cases", float64(bm.RuntimeUnavailable), float64(cm.RuntimeUnavailable), false)
	}
	cb.add("Parse passed", "cases", float64(bm.ParsePassed), float64(cm.ParsePassed), true)
	cb.add("Match correct", "cases", float64(bm.Correct), float64(cm.Correct), true)
	cb.add("Match wrong", "cases", float64(bm.Wrong), float64(cm.Wrong), false)
	cb.add("Match unmatched", "cases", float64(bm.Unmatched), float64(cm.Unmatched), false)
	cb.add("False positives", "cases", float64(bm.FalsePositives), float64(cm.FalsePositives), false)
	cb.add("Precision", "%", bm.Precision*100, cm.Precision*100, true)
	cb.add("Recall", "%", bm.Recall*100, cm.Recall*100, true)
	cb.add("F1", "%", bm.F1*100, cm.F1*100, true)
	cb.add("Overall pass", "%", bm.OverallPassPct, cm.OverallPassPct, true)
	cb.add("Eval speed", "us/case", bm.NSPerCase/1000, cm.NSPerCase/1000, false)
	return nil
}

func comparePipelineReports(cb *compareBuilder, bp, cp *PipelineReport) error {
	if bp == nil || cp == nil {
		return errors.New("missing pipeline payload")
	}
	// Worker counts are tuning knobs. The input files, probe and provider
	// behavior must represent the same work on both sides.
	baseConfig, candidateConfig := bp.Config, cp.Config
	baseConfig.Workers, baseConfig.MatchWorkers = 0, 0
	candidateConfig.Workers, candidateConfig.MatchWorkers = 0, 0
	if baseConfig != candidateConfig {
		return fmt.Errorf("pipeline workloads differ: %+v vs %+v", bp.Config, cp.Config)
	}
	candByName := make(map[string]PipelineScenarioResult, len(cp.Scenarios))
	for _, s := range cp.Scenarios {
		candByName[s.Name] = s
	}
	baseNames := make(map[string]bool, len(bp.Scenarios))
	var missingFromCandidate []string
	for _, bs := range bp.Scenarios {
		baseNames[bs.Name] = true
		cs, ok := candByName[bs.Name]
		if !ok {
			missingFromCandidate = append(missingFromCandidate, bs.Name)
			continue
		}
		if bs.Operations != cs.Operations { // The figures below are totals.
			return fmt.Errorf("%s ran %d times in one report and %d times in the other", bs.Name, bs.Operations, cs.Operations)
		}
		if (bs.Accuracy == nil) != (cs.Accuracy == nil) || (bs.Accuracy != nil &&
			(bs.Accuracy.ExpectedItems != cs.Accuracy.ExpectedItems || bs.Accuracy.ExpectedEpFiles != cs.Accuracy.ExpectedEpFiles)) {
			return fmt.Errorf("expected titles or episodes differ for %s", bs.Name)
		}
		cb.add(bs.Name+" wall", "ms", bs.WallMS, cs.WallMS, false)
		cb.add(bs.Name+" throughput", "files/s", bs.FilesPerSec, cs.FilesPerSec, true)
		cb.add(bs.Name+" probes", "calls", float64(bs.Probes), float64(cs.Probes), false)
		if bs.Cost != nil && cs.Cost != nil {
			cb.add(bs.Name+" provider requests", "calls", float64(bs.Cost.UpstreamTotal()), float64(cs.Cost.UpstreamTotal()), false)
			cb.add(bs.Name+" Go CPU", "ms", bs.Cost.GoCPUMS, cs.Cost.GoCPUMS, false)
			cb.add(bs.Name+" WAL", "MB", float64(bs.Cost.WALBytes)/megabyte, float64(cs.Cost.WALBytes)/megabyte, false)
		}
		cb.add(bs.Name+" DB stmts", "stmts", float64(bs.DBStatementsTotal), float64(cs.DBStatementsTotal), false)
		cb.add(bs.Name+" DB writes", "tuples", float64(bs.DBTuplesWritten), float64(cs.DBTuplesWritten), false)
		cb.add(bs.Name+" Go alloc", "MB", float64(bs.GoAllocBytes)/(1024*1024), float64(cs.GoAllocBytes)/(1024*1024), false)
		comparePipelineAccuracy(cb, bs.Name, bs.Accuracy, cs.Accuracy)
	}
	var missingFromBaseline []string
	for name := range candByName {
		if !baseNames[name] {
			missingFromBaseline = append(missingFromBaseline, name)
		}
	}
	if len(missingFromCandidate) > 0 || len(missingFromBaseline) > 0 {
		slices.Sort(missingFromBaseline)
		slices.Sort(missingFromCandidate)
		return fmt.Errorf("pipeline scenarios differ: missing from baseline %q, missing from candidate %q", missingFromBaseline, missingFromCandidate)
	}
	return nil
}

func comparePipelineAccuracy(cb *compareBuilder, name string, base, cand *PipelineAccuracy) {
	if base == nil || cand == nil {
		return
	}
	cb.add(name+" match%", "%", base.MatchPct, cand.MatchPct, true)
	if base.WrongItems > 0 || cand.WrongItems > 0 {
		cb.add(name+" wrong", "items", float64(base.WrongItems), float64(cand.WrongItems), false)
	}
	if base.UnexpectedMatches > 0 || cand.UnexpectedMatches > 0 {
		cb.add(name+" unexpected matches", fileUnit, float64(base.UnexpectedMatches), float64(cand.UnexpectedMatches), false)
	}
	if base.WrongEpFiles > 0 || cand.WrongEpFiles > 0 {
		cb.add(name+" wrong episode links", fileUnit, float64(base.WrongEpFiles), float64(cand.WrongEpFiles), false)
	}
	if base.ExpectedEpFiles == 0 && cand.ExpectedEpFiles == 0 {
		return
	}
	cb.add(name+" ep link%", "%", pipelineEpLinkPct(base), pipelineEpLinkPct(cand), true)
	cb.add(name+" eps linked", fileUnit, float64(base.LinkedEpFiles), float64(cand.LinkedEpFiles), true)
}

func pipelineEpLinkPct(acc *PipelineAccuracy) float64 {
	if acc == nil || acc.ExpectedEpFiles == 0 {
		return 0
	}
	return 100 * float64(acc.LinkedEpFiles) / float64(acc.ExpectedEpFiles)
}

func compareLiveReports(cb *compareBuilder, bl, cl *LiveReport) error {
	if bl == nil || cl == nil {
		return errors.New("missing live payload")
	}
	if bl.Workload.FilesSHA256 == "" || cl.Workload.FilesSHA256 == "" {
		return errors.New("missing live workload fingerprint: regenerate both reports with scanbench live")
	}
	// The fingerprint covers the selected libraries. ScanSummary includes the entire server.
	if bl.Workload != cl.Workload ||
		(bl.ArtworkCache == nil) != (cl.ArtworkCache == nil) || (bl.PeoplePhase == nil) != (cl.PeoplePhase == nil) || (bl.NoopRescan == nil) != (cl.NoopRescan == nil) {
		return errors.New("live workloads differ: use the same files, libraries and benchmark phases")
	}
	if err := validateLiveAccuracy(bl.Accuracy, cl.Accuracy); err != nil {
		return err
	}
	cb.add("Scan+Match wall", "s", bl.ScanAndMatch.WallS, cl.ScanAndMatch.WallS, false)
	cb.add("Scan+Match CPU", "s", bl.ScanAndMatch.CPUSec, cl.ScanAndMatch.CPUSec, false)
	cb.add("Scan+Match peak unrec", "MiB", bl.ScanAndMatch.PeakUnreclaimMiB, cl.ScanAndMatch.PeakUnreclaimMiB, false)
	cb.add("Scan+Match probes", "exits", float64(bl.ScanAndMatch.ProbeExits), float64(cl.ScanAndMatch.ProbeExits), false)
	cb.add("Scan+Match DB writes", "tuples", float64(bl.ScanAndMatch.DBTuplesWritten), float64(cl.ScanAndMatch.DBTuplesWritten), false)
	cb.add("Scan failures", "runs", float64(bl.ScanSummary.ScanRunsFailed), float64(cl.ScanSummary.ScanRunsFailed), false)
	if (bl.Artwork == nil) != (cl.Artwork == nil) || (bl.ArtworkCache != nil && bl.Artwork == nil) {
		return errors.New("artwork comparison requires job outcomes for both runs")
	}
	if bl.Artwork != nil && cl.Artwork != nil {
		if bl.Artwork.NonPersonScope != artworkOutcomeScope || cl.Artwork.NonPersonScope != artworkOutcomeScope {
			return errors.New("artwork outcomes require selected library counts: regenerate both reports with scanbench live")
		}
		cb.add("Artwork succeeded", "jobs", float64(bl.Artwork.NonPersonSucceeded), float64(cl.Artwork.NonPersonSucceeded), true)
		cb.add("Artwork failed", "jobs", float64(bl.Artwork.NonPersonFailed), float64(cl.Artwork.NonPersonFailed), false)
		cb.add("Artwork disk", "MiB", bl.Artwork.ArtworkDiskMiB, cl.Artwork.ArtworkDiskMiB, false)
	}
	if bl.ArtworkCache != nil && cl.ArtworkCache != nil {
		cb.add("Artwork wall", "s", bl.ArtworkCache.WallS, cl.ArtworkCache.WallS, false)
		cb.add("Artwork CPU", "s", bl.ArtworkCache.CPUSec, cl.ArtworkCache.CPUSec, false)
		cb.add("Artwork peak unrec", "MiB", bl.ArtworkCache.PeakUnreclaimMiB, cl.ArtworkCache.PeakUnreclaimMiB, false)
		cb.add("Artwork net RX", "MiB", bl.ArtworkCache.NetRXMiB, cl.ArtworkCache.NetRXMiB, false)
	}
	if bl.People != nil && cl.People != nil {
		cb.add("People rate", "/min", bl.People.ObservedPerMin, cl.People.ObservedPerMin, true)
	}
	if bl.NoopRescan != nil && cl.NoopRescan != nil {
		cb.add("No-op rescan wall", "s", bl.NoopRescan.WallS, cl.NoopRescan.WallS, false)
		cb.add("No-op rescan CPU", "s", bl.NoopRescan.CPUSec, cl.NoopRescan.CPUSec, false)
		cb.add("No-op rescan DB writes", "tuples", float64(bl.NoopRescan.DBTuplesWritten), float64(cl.NoopRescan.DBTuplesWritten), false)
	}
	if bl.Accuracy != nil {
		compareLiveAccuracy(cb, bl.Accuracy, cl.Accuracy)
	}
	return nil
}

func validateLiveAccuracy(ba, ca *LiveAccuracyReport) error {
	if ba == nil && ca == nil {
		return nil
	}
	if ba == nil || ca == nil || ba.ManifestSHA256 == "" || ba.ManifestSHA256 != ca.ManifestSHA256 {
		return errors.New("live accuracy requires the same manifest on both runs")
	}
	if ba.Movies.scopeMismatch() || ca.Movies.scopeMismatch() || ba.Series.scopeMismatch() || ca.Series.scopeMismatch() {
		return errors.New("live catalog and manifest differ in scope: check missing and unexpected files")
	}
	return nil
}

func compareLiveAccuracy(cb *compareBuilder, ba, ca *LiveAccuracyReport) {
	if ba.Movies != nil && ca.Movies != nil {
		cb.add("Movies accuracy", "%", ba.Movies.CorrectPct, ca.Movies.CorrectPct, true)
		cb.add("Movies wrong", "titles", float64(ba.Movies.Wrong), float64(ca.Movies.Wrong), false)
	}
	if ba.Series != nil && ca.Series != nil {
		cb.add("Series accuracy", "%", ba.Series.CorrectPct, ca.Series.CorrectPct, true)
		cb.add("Series wrong", "titles", float64(ba.Series.Wrong), float64(ca.Series.Wrong), false)
		cb.add("Wrong episode links", fileUnit, float64(ba.Series.WrongEpisodes), float64(ca.Series.WrongEpisodes), false)
	}
}

// FormatCompare renders comparison rows as aligned text or Markdown.
func FormatCompare(base, cand *Report, rows []CompareRow, markdown bool) string {
	var b strings.Builder
	baseLabel := base.Label
	if baseLabel == "" {
		baseLabel = base.Revision
	}
	candLabel := cand.Label
	if candLabel == "" {
		candLabel = cand.Revision
	}
	if markdown {
		fmt.Fprintf(&b, "| Metric | %s | %s | Delta | Change |\n", baseLabel, candLabel)
		fmt.Fprintf(&b, "|---|---:|---:|---:|---:|\n")
		for _, r := range rows {
			fmt.Fprintf(&b, "| %s (%s) | %.2f | %.2f | %+.2f | %+.1f%% (%s) |\n",
				r.Metric, r.Unit, r.Base, r.Candidate, r.Delta, r.DeltaPct, r.DirectionFlag)
		}
		return b.String()
	}

	fmt.Fprintf(&b, "Compare [%s]: %s (%s) -> %s (%s)\n", base.Kind, baseLabel, base.Revision, candLabel, cand.Revision)
	fmt.Fprintf(&b, "  %-30s %12s %12s %12s %10s  %s\n", "Metric", "Base", "Candidate", "Delta", "Delta%", "Status")
	for _, r := range rows {
		label := r.Metric
		if r.Unit != "" {
			label += " (" + r.Unit + ")"
		}
		fmt.Fprintf(&b, "  %-30s %12.2f %12.2f %+12.2f %+9.1f%%  %s\n",
			label, r.Base, r.Candidate, r.Delta, r.DeltaPct, r.DirectionFlag)
	}
	return b.String()
}
