package scanbench

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// passMetric is one figure of a pass, per operation. Lower is better for all.
type passMetric struct {
	name string
	// noisy figures vary from run to run even when nothing changed: times, and
	// counters that include autovacuum.
	noisy bool
	// neutral figures say who did the work. Less of them is no gain.
	neutral bool
	unit    string
	value   func(s *PipelineScenarioResult) (float64, bool)
}

// needsQuiet reports whether other work on the machine or on the database
// server is part of the figure.
func (m passMetric) needsQuiet() bool { return m.unit == "ms" || m.name == walMetric }

func (m passMetric) format(v float64) string {
	switch m.unit {
	case "ms":
		if v >= 10_000 {
			return fmt.Sprintf("%.1f s", v/1000)
		}
		return fmt.Sprintf("%.0f ms", v)
	case "MB":
		if v < 1 {
			return fmt.Sprintf("%.0f KB", v*1024)
		}
		return fmt.Sprintf("%.1f MB", v)
	}
	if m.unit == "%" {
		return fmt.Sprintf("%.1f%%", v)
	}
	if v != math.Trunc(v) && v < 1000 {
		return fmt.Sprintf("%.1f", v)
	}
	return fmt.Sprintf("%.0f", v)
}

func perOperation(get func(s *PipelineScenarioResult) float64) func(*PipelineScenarioResult) (float64, bool) {
	return func(s *PipelineScenarioResult) (float64, bool) {
		if s.Cost == nil {
			return 0, false
		}
		return get(s) / float64(max(s.Operations, 1)), true
	}
}

func storageMetric(name string) func(*PipelineScenarioResult) (float64, bool) {
	return func(s *PipelineScenarioResult) (float64, bool) {
		if s.Cost == nil || s.Cost.Storage == nil {
			return 0, false
		}
		return float64(s.Cost.Storage[name]) / float64(max(s.Operations, 1)), true
	}
}

func poolMetric(get func(p *PoolCost) float64) func(*PipelineScenarioResult) (float64, bool) {
	return func(s *PipelineScenarioResult) (float64, bool) {
		if s.Cost == nil || s.Cost.Pool == nil {
			return 0, false
		}
		return get(s.Cost.Pool), true
	}
}

const (
	megabyte  = 1 << 20
	walMetric = "write-ahead log"
)

var passMetrics = []passMetric{
	{name: "wall time", noisy: true, unit: "ms", value: func(s *PipelineScenarioResult) (float64, bool) { return median(s.OperationMS), len(s.OperationMS) > 0 }},
	{name: "until quiet, after that", noisy: true, unit: "ms", value: perOperation(func(s *PipelineScenarioResult) float64 { return s.Cost.SettleMS })},
	{name: "first title matched after", noisy: true, unit: "ms", value: func(s *PipelineScenarioResult) (float64, bool) { return s.FirstMatchMS, s.FirstMatchMS > 0 }},
	{name: "Go CPU", noisy: true, unit: "ms", value: perOperation(func(s *PipelineScenarioResult) float64 { return s.Cost.GoCPUMS })},
	{name: "FFprobe CPU", noisy: true, unit: "ms", value: perOperation(func(s *PipelineScenarioResult) float64 { return s.Cost.ProbeCPUMS })},
	{name: "PostgreSQL CPU", noisy: true, unit: "ms", value: func(s *PipelineScenarioResult) (float64, bool) {
		if s.Cost == nil || s.Cost.PostgresCPUMS == 0 {
			return 0, false
		}
		return s.Cost.PostgresCPUMS / float64(max(s.Operations, 1)), true
	}},
	{name: "plugin CPU", noisy: true, unit: "ms", value: perOperation(func(s *PipelineScenarioResult) float64 { return s.Cost.PluginCPUMS })},
	{name: "peak memory", noisy: true, unit: "MB", value: func(s *PipelineScenarioResult) (float64, bool) {
		if s.Cost == nil || s.Cost.PeakRSSBytes == 0 {
			return 0, false
		}
		return float64(s.Cost.PeakRSSBytes) / megabyte, true
	}},
	{name: "PostgreSQL peak memory", noisy: true, unit: "MB", value: func(s *PipelineScenarioResult) (float64, bool) {
		if s.Cost == nil || s.Cost.PostgresPeakBytes == 0 {
			return 0, false
		}
		return float64(s.Cost.PostgresPeakBytes) / megabyte, true
	}},
	{name: "statements", value: perOperation(func(s *PipelineScenarioResult) float64 { return float64(s.DBStatementsTotal) })},
	{name: "waits for a connection", noisy: true, value: func(s *PipelineScenarioResult) (float64, bool) {
		waits, ok := poolMetric(func(p *PoolCost) float64 { return float64(p.Waits) })(s)
		return waits / float64(max(s.Operations, 1)), ok
	}},
	{name: "pool full", noisy: true, unit: "%", value: poolMetric(func(p *PoolCost) float64 { return p.FullPercent })},
	{name: "most connections in use", noisy: true, value: poolMetric(func(p *PoolCost) float64 { return float64(p.Busiest) })},
	{name: "page, median", noisy: true, unit: "ms", value: poolMetric(func(p *PoolCost) float64 { return median(p.PagesMS) })},
	{name: "page, slowest 5%", noisy: true, unit: "ms", value: poolMetric(func(p *PoolCost) float64 { return slowest(p.PagesMS, 0.95) })},
	{name: "page on its own pool, median", noisy: true, unit: "ms", value: poolMetric(func(p *PoolCost) float64 { return median(p.OwnPagesMS) })},
	{name: "page on its own pool, slowest 5%", noisy: true, unit: "ms", value: poolMetric(func(p *PoolCost) float64 { return slowest(p.OwnPagesMS, 0.95) })},
	{name: "waiting for locks, all sessions", noisy: true, unit: "ms", value: perOperation(func(s *PipelineScenarioResult) float64 { return s.Cost.LockWaitMS })},
	{name: "deadlocks", noisy: true, value: perOperation(func(s *PipelineScenarioResult) float64 { return float64(s.Cost.Deadlocks) })},
	{name: "files matched by the second server", noisy: true, neutral: true, value: perOperation(func(s *PipelineScenarioResult) float64 { return float64(s.Cost.SecondMatched) })},
	{name: "transactions", noisy: true, value: perOperation(func(s *PipelineScenarioResult) float64 { return float64(s.Cost.Commits) })},
	{name: "rows written", value: perOperation(func(s *PipelineScenarioResult) float64 { return float64(s.DBTuplesWritten) })},
	{name: "rows read", noisy: true, value: perOperation(func(s *PipelineScenarioResult) float64 { return float64(s.Cost.RowsRead) })},
	{name: "database pages", noisy: true, value: func(s *PipelineScenarioResult) (float64, bool) {
		if s.Cost == nil || s.Cost.StatementPages == 0 {
			return 0, false
		}
		return float64(s.Cost.StatementPages) / float64(max(s.Operations, 1)), true
	}},
	{name: walMetric, noisy: true, unit: "MB", value: perOperation(func(s *PipelineScenarioResult) float64 { return float64(s.Cost.WALBytes) / megabyte })},
	{name: "files opened", value: storageMetric("opens")},
	{name: "folders listed", value: storageMetric("listings")},
	{name: "stats", value: storageMetric("stats")},
	{name: "reads", value: storageMetric("reads")},
	{name: "bytes read", unit: "MB", value: func(s *PipelineScenarioResult) (float64, bool) {
		bytes, ok := storageMetric("bytes")(s)
		return bytes / megabyte, ok
	}},
	{name: "FFprobe starts", value: perOperation(func(s *PipelineScenarioResult) float64 { return float64(s.Probes) })},
	{name: "plugin calls", value: perOperation(func(s *PipelineScenarioResult) float64 { return float64(sumCounts(s.Cost.PluginRPCs)) })},
	{name: "provider requests", value: perOperation(func(s *PipelineScenarioResult) float64 { return float64(s.Cost.UpstreamTotal()) })},
	{name: "allocated", unit: "MB", value: perOperation(func(s *PipelineScenarioResult) float64 { return float64(s.GoAllocBytes) / megabyte })},
	{name: "allocations", value: perOperation(func(s *PipelineScenarioResult) float64 { return float64(s.GoMallocs) })},
}

// metricsOf returns the figures that some run of a pass has. A counting program
// can add its own storage counters, such as a share's requests by kind.
func metricsOf(runs []*Report, pass string) []passMetric {
	known := map[string]bool{"opens": true, "listings": true, "stats": true, "reads": true, "bytes": true}
	extra := make(map[string]bool)
	for _, run := range runs {
		for _, s := range run.Pipeline.Scenarios {
			if s.Name == pass && s.Cost != nil {
				for name := range s.Cost.Storage {
					extra[name] = extra[name] || !known[name]
				}
			}
		}
	}
	metrics := slices.Clone(passMetrics)
	for _, name := range slices.Sorted(maps.Keys(extra)) {
		if extra[name] {
			// What goes over the wire depends on when attributes expire.
			metrics = append(metrics, passMetric{name: name, noisy: true, value: storageMetric(name)})
		}
	}
	return metrics
}

func median(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := slices.Sorted(slices.Values(values))
	mid := len(sorted) / 2
	if len(sorted)%2 == 1 {
		return sorted[mid]
	}
	return (sorted[mid-1] + sorted[mid]) / 2
}

// ABConfig describes a comparison of two scanbench binaries built from two
// revisions of the server with the same harness.
type ABConfig struct {
	Base, Head string   // binaries
	Rounds     int      // runs of each
	FirstRound int      // number of the first round, when several processes share the rounds
	OutDir     string   // receives every report and dump
	Args       []string // flags for scanbench pipeline
	Progress   io.Writer
}

// PrepareAB does what a comparison needs that takes time and isn't measured:
// the generated files, and both databases to copy.
func PrepareAB(ctx context.Context, cfg ABConfig) error {
	if err := cfg.checkArgs(); err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.OutDir, 0o750); err != nil {
		return err
	}
	builds, err := prepareBuilds(ctx, cfg.Base, cfg.Head, cfg.OutDir, cfg.Args)
	if err != nil {
		return err
	}
	args := append([]string{"pipeline", "-prepare", "-shared-migrations", builds.shared}, cfg.Args...)
	if out, err := gentleCommand(ctx, cfg.Head, args...).CombinedOutput(); err != nil {
		return fmt.Errorf("generate the library: %w\n%s", err, lastLines(out, 5))
	}
	return nil
}

// checkArgs refuses flags that ab sets itself, and runs without a common
// library: the paths in their catalogs would differ.
func (cfg *ABConfig) checkArgs() error {
	for _, name := range []string{"out", "label", "dump-dir"} {
		if _, ok := forwardedFlag(cfg.Args, name); ok {
			return fmt.Errorf("-%s is set by scanbench ab", name)
		}
	}
	if dir, _ := forwardedFlag(cfg.Args, "library-dir"); dir == "" {
		return errors.New("-library-dir is required after the --, so that all runs scan the same files")
	}
	return nil
}

// RunAB alternates the two binaries and returns the comparison. The order
// flips every round, so a machine that slows down or a cache that warms up
// favors neither side. Processes that run at the same time need consecutive
// first rounds for that.
func RunAB(ctx context.Context, cfg ABConfig) (*ABResult, error) {
	if err := cfg.checkArgs(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.OutDir, 0o750); err != nil {
		return nil, err
	}
	builds, err := prepareBuilds(ctx, cfg.Base, cfg.Head, cfg.OutDir, cfg.Args)
	if err != nil {
		return nil, err
	}
	result := new(ABResult)
	first := max(cfg.FirstRound, 1)
	for round := first; round < first+max(cfg.Rounds, 1); round++ {
		order := []string{"base", "head"}
		if round%2 == 0 {
			order = []string{"head", "base"}
		}
		for _, side := range order {
			label := fmt.Sprintf("%s-%d", side, round)
			out := filepath.Join(cfg.OutDir, label+".json")
			args := append([]string{"pipeline", "-label", label, "-out", out,
				"-dump-dir", filepath.Join(cfg.OutDir, label+"-catalog"), "-shared-migrations", builds.shared}, cfg.Args...)
			binary := map[string]string{"base": cfg.Base, "head": cfg.Head}[side]
			started := time.Now()
			output, err := gentleCommand(ctx, binary, args...).CombinedOutput()
			_ = os.WriteFile(filepath.Join(cfg.OutDir, label+".log"), output, 0o600)
			if err != nil {
				return nil, fmt.Errorf("%s: %w\n%s", label, err, lastLines(output, 5))
			}
			report, err := LoadReport(out)
			if err != nil {
				return nil, err
			}
			if side == "base" {
				result.Base = append(result.Base, report)
			} else {
				result.Head = append(result.Head, report)
			}
			_, _ = fmt.Fprintf(cfg.Progress, "%s finished in %s\n", label, time.Since(started).Round(time.Second))
		}
	}
	err = result.compareCatalogs(cfg.OutDir)
	return result, err
}

// compareCatalogs compares the catalogs of the runs r holds. Every head run
// has to match a base run: the generated library gives one build the same
// catalog each time, and a mistake that shows only now and then counts.
func (r *ABResult) compareCatalogs(dir string) error {
	if err := r.check(); err != nil {
		return err
	}
	catalogs := func(runs []*Report) []string {
		var dirs []string
		for _, run := range runs {
			dirs = append(dirs, filepath.Join(dir, run.Label+"-catalog"))
		}
		return dirs
	}
	var err error
	r.Parity, err = compareRuns(catalogs(r.Base), catalogs(r.Head), true)
	return err
}

// gentleCommand is stopped with an interrupt when ctx ends, which lets the
// benchmark drop its database and delete its files.
func gentleCommand(ctx context.Context, binary string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, binary, args...) //nolint:gosec // Binaries named by the operator.
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 20 * time.Second
	return cmd
}

func lastLines(output []byte, count int) string {
	lines := strings.Split(strings.TrimSpace(string(output)), "\n")
	return strings.Join(lines[max(0, len(lines)-count):], "\n")
}

// ABResult holds the runs of a comparison.
type ABResult struct {
	Base, Head []*Report
	Parity     *RunDiff
	// CountsOnly leaves out what other work on the machine changes. Set it for
	// runs that didn't have the machine to themselves.
	CountsOnly bool
}

// LoadAB reads the reports RunAB left in dir.
func LoadAB(dir string) (*ABResult, error) {
	result := new(ABResult)
	for _, side := range []struct {
		name string
		runs *[]*Report
	}{{"base", &result.Base}, {"head", &result.Head}} {
		paths, err := filepath.Glob(filepath.Join(dir, side.name+"-*.json"))
		if err != nil {
			return nil, err
		}
		for _, path := range paths {
			report, err := LoadReport(path)
			if err != nil {
				return nil, err
			}
			*side.runs = append(*side.runs, report)
		}
	}
	if len(result.Base) == 0 || len(result.Head) == 0 {
		return nil, fmt.Errorf("%s has no finished runs of both sides", dir)
	}
	err := result.compareCatalogs(dir)
	return result, err
}

type spread struct{ low, mid, high float64 }

func (s spread) format(m passMetric) string {
	low, mid, high := m.format(s.low), m.format(s.mid), m.format(s.high)
	if low == high {
		return mid
	}
	return fmt.Sprintf("%s (%s to %s)", mid, low, high)
}

func (r *ABResult) spreadOf(runs []*Report, pass string, m passMetric) (spread, bool) {
	var values []float64
	for _, run := range runs {
		for i := range run.Pipeline.Scenarios {
			if s := &run.Pipeline.Scenarios[i]; s.Name == pass {
				if v, ok := m.value(s); ok {
					values = append(values, v)
				}
			}
		}
	}
	if len(values) == 0 {
		return spread{}, false
	}
	return spread{slices.Min(values), median(values), slices.Max(values)}, true
}

// verdict says how far a difference can be trusted. When nothing changed, all
// of one side's n runs still beat all of the other's with probability
// 2/C(2n,n): 1 in 3 for two runs, 1 in 10 for three, 1 in 35 for four, 1 in
// 126 for five. A table has some two hundred rows, so a lone small difference
// means little even then. Counts repeat almost exactly, which is why a large
// difference in one needs no more than a run.
func verdict(m passMetric, base, head spread, runs int) string {
	const (
		negligible = 0.01
		largeCount = 0.05
		enoughRuns = 4
	)
	change := math.Abs(head.mid-base.mid) / max(base.mid, head.mid)
	switch {
	case m.neutral:
		return "no cost"
	case base == head:
		return "same"
	case change < negligible:
		return "under 1%"
	case head.low <= base.high && base.low <= head.high:
		return "within the spread"
	case runs < enoughRuns && (m.noisy || change < largeCount):
		return "apart, too few runs"
	case head.mid < base.mid:
		return "**better**"
	default:
		return "**worse**"
	}
}

// passLoad is the machine's load around one pass of a run, its own included.
func passLoad(run *Report, pass string) (float64, bool) {
	for _, s := range run.Pipeline.Scenarios {
		if s.Name == pass && s.Cost != nil && s.Cost.LoadAfter > 0 {
			return (s.Cost.LoadBefore + s.Cost.LoadAfter) / 2, true
		}
	}
	return 0, false
}

// unevenRounds names the rounds whose two runs of a pass saw very different
// load, so that their times say more about the machine than about the builds.
func (r *ABResult) unevenRounds(pass string) []string {
	const (
		ratio = 1.5
		least = 4 // a quiet machine doubles its load easily
	)
	var out []string
	for i := range min(len(r.Base), len(r.Head)) {
		base, ok := passLoad(r.Base[i], pass)
		head, alsoOK := passLoad(r.Head[i], pass)
		if ok && alsoOK && max(base, head) > ratio*min(base, head) && math.Abs(base-head) > least {
			out = append(out, fmt.Sprintf("round %d (%.0f and %.0f)", i+1, base, head))
		}
	}
	return out
}

func (r *ABResult) check() error {
	first := r.Base[0]
	for _, side := range [][]*Report{r.Base, r.Head} {
		for _, run := range side {
			if run.Revision != side[0].Revision {
				return fmt.Errorf("%s was built from %s and %s from %s: use a new -out-dir for another comparison",
					side[0].Label, side[0].Revision, run.Label, run.Revision)
			}
		}
	}
	for _, run := range slices.Concat(r.Base, r.Head) {
		if run.Pipeline == nil {
			return errors.New("not a pipeline report")
		}
		if run.Harness != first.Harness {
			return fmt.Errorf("the binaries hold different harnesses (%q and %q): build both with the same one", first.Harness, run.Harness)
		}
		if run.Pipeline.Config != first.Pipeline.Config {
			return fmt.Errorf("the runs measured different workloads: %+v and %+v", first.Pipeline.Config, run.Pipeline.Config)
		}
	}
	return nil
}

// Format renders the comparison as Markdown, one table per pass.
func (r *ABResult) Format() (string, error) {
	if err := r.check(); err != nil {
		return "", err
	}
	var b strings.Builder
	c := r.Base[0].Pipeline.Config
	fmt.Fprintf(&b, "Base `%s`, head `%s`, harness `%s`. %d and %d runs, alternating. Every figure is per operation: median (lowest to highest).\n",
		r.Base[0].Revision, r.Head[0].Revision, r.Base[0].Harness, len(r.Base), len(r.Head))
	fmt.Fprintf(&b, "%d movies, %d episodes, %d/%d workers, provider wait %s (spread %.1f, %.0f requests/s), settled %t, PostgreSQL %s %s.%s%s\n",
		c.Library.Movies, c.Library.Episodes, c.Workers, c.MatchWorkers, c.Provider.Median, c.Provider.Spread, c.Provider.Rate, c.Settled, c.Postgres, c.Collation, c.shareNote(), c.secondNote())
	var loads []float64
	for _, run := range slices.Concat(r.Base, r.Head) {
		for _, s := range run.Pipeline.Scenarios {
			loads = append(loads, s.Cost.LoadBefore)
		}
	}
	if r.CountsOnly {
		b.WriteString("Counts only: the runs shared the machine, so times, CPU and write-ahead log are left out.\n\n")
	} else {
		host := r.Base[0].Host
		fmt.Fprintf(&b, "Load before the passes: median %.1f, highest %.1f, on %d cores, %d of them for the runs.\n\n",
			median(loads), slices.Max(loads), host.Cores, host.NumCPU)
		if busy := slices.Max(loads); busy > float64(host.Cores) {
			b.WriteString("**The machine was overloaded. Ignore every time and CPU figure below; the counts still hold.**\n\n")
		}
	}
	b.WriteString(r.Parity.Format(10))
	if base, head := formatWarnings(r.Base[0].Pipeline.Warnings), formatWarnings(r.Head[0].Pipeline.Warnings); base == head {
		b.WriteString(base)
	} else {
		fmt.Fprintf(&b, "\n**The first runs logged different warnings.**\n\nBase: %s\nHead: %s", cmp.Or(base, "none\n"), cmp.Or(head, "none\n"))
	}
	runs := min(len(r.Base), len(r.Head))
	for i := range r.Base[0].Pipeline.Scenarios {
		pass := &r.Base[0].Pipeline.Scenarios[i]
		fmt.Fprintf(&b, "\n### %s\n\n%d files, %d new, %d operations.", pass.Name, pass.FilesTotal, pass.FilesNew, pass.Operations)
		base, head := r.accuracy(r.Base, pass.Name), r.accuracy(r.Head, pass.Name)
		if len(base) == 1 && slices.Equal(base, head) {
			fmt.Fprintf(&b, " Both: %s.\n\n", base[0])
		} else {
			fmt.Fprintf(&b, "\n**Accuracy differs.** Base: %s. Head: %s.\n\n", strings.Join(base, "; "), strings.Join(head, "; "))
		}
		if uneven := r.unevenRounds(pass.Name); len(uneven) > 0 && !r.CountsOnly {
			fmt.Fprintf(&b, "**Uneven load, don't compare the times:** %s.\n\n", strings.Join(uneven, ", "))
		}
		b.WriteString("| | base | head | change | |\n|---|---|---|---|---|\n")
		load := passMetric{value: func(s *PipelineScenarioResult) (float64, bool) {
			return (s.Cost.LoadBefore + s.Cost.LoadAfter) / 2, s.Cost.LoadAfter > 0
		}}
		if base, ok := r.spreadOf(r.Base, pass.Name, load); ok && !r.CountsOnly {
			head, _ := r.spreadOf(r.Head, pass.Name, load)
			fmt.Fprintf(&b, "| load on the machine | %s | %s | | |\n", base.format(load), head.format(load))
		}
		for _, m := range metricsOf(slices.Concat(r.Base, r.Head), pass.Name) {
			if r.CountsOnly && m.needsQuiet() {
				continue
			}
			before, ok := r.spreadOf(r.Base, pass.Name, m)
			after, alsoOK := r.spreadOf(r.Head, pass.Name, m)
			if !ok || !alsoOK || (before == spread{} && after == spread{}) {
				continue
			}
			change := "new"
			if before.mid != 0 {
				change = fmt.Sprintf("%+.1f%%", 100*(after.mid-before.mid)/before.mid)
			}
			fmt.Fprintf(&b, "| %s | %s | %s | %s | %s |\n", m.name, before.format(m), after.format(m), change, verdict(m, before, after, runs))
		}
	}
	return b.String(), nil
}

func (r *ABResult) accuracy(runs []*Report, pass string) []string {
	var out []string
	for _, run := range runs {
		for _, s := range run.Pipeline.Scenarios {
			if s.Name == pass && !slices.Contains(out, s.Accuracy.summary()) {
				out = append(out, s.Accuracy.summary())
			}
		}
	}
	slices.Sort(out)
	return out
}
