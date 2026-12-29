// Command scanbench tests and benchmarks Silo's scanning, probing, matching,
// and artwork-caching pipelines across three layers:
//
//   - match:    offline parsing + candidate-selection accuracy and speed
//   - pipeline: in-process Scanner + MatchWorker + Executor against Postgres
//   - live:     end-to-end phase-split benchmark against a running Silo server
//   - compare:  diff two JSON reports from any subcommand
//   - ab:       alternate two builds over one workload and compare them
//   - parity:   compare the catalogs two builds make of random libraries
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/Silo-Server/silo-server/internal/scanbench"
)

func main() {
	scanbench.RunStubPluginIfRequested()
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	sub := os.Args[1]
	args := os.Args[2:]
	var err error
	switch sub {
	case "match":
		err = runMatch(args)
	case "pipeline":
		err = runPipeline(args)
	case "live":
		err = runLive(args)
	case "compare":
		err = runCompare(args)
	case "ab":
		err = runAB(args)
	case "parity":
		err = runParity(args)
	case "random":
		err = runRandom(args)
	case "template":
		err = runTemplate(args)
	case "version":
		err = runVersion()
	case "second-server":
		err = runSecondServer()
	case "-h", "--help", "help":
		usage()
		return
	default:
		fmt.Fprintf(os.Stderr, "scanbench: unknown subcommand %q\n\n", sub)
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "scanbench %s: %v\n", sub, err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, `Usage: scanbench <subcommand> [flags]

Subcommands:
  match     Run offline parsing & matching accuracy + speed suite
  pipeline  Run in-process Scanner + MatchWorker + Executor benchmark against Postgres
  live      Run phase-split end-to-end benchmark against a running Silo server
  compare   Compare two JSON reports produced by match, pipeline, or live
  ab        Alternate two builds over one pipeline workload and compare cost and catalog
  parity    Compare the catalogs two builds make of random libraries
  random    Scan one random library and dump its catalog (used by parity)
  template  Migrate the database that runs copy (used by ab and parity)
  version   Describe this build (used by ab and parity)

Run "scanbench <subcommand> -h" for subcommand flags.
`)
}

func printSummary(reportPath, summary string) {
	output := os.Stdout
	if reportPath == "-" {
		output = os.Stderr
	}
	_, _ = fmt.Fprint(output, summary)
}

func runMatch(args []string) error {
	fs := flag.NewFlagSet("match", flag.ContinueOnError)
	corpusPath := fs.String("corpus", "", "path to match corpus JSON (defaults to embedded corpus)")
	iters := fs.Int("iters", 200, "timing iterations over corpus")
	label := fs.String("label", "", "optional label stored in JSON report")
	outPath := fs.String("out", "", "write JSON report to path (use - for stdout)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	started := time.Now()
	corpus, err := scanbench.LoadMatchCorpus(*corpusPath)
	if err != nil {
		return err
	}
	res, err := scanbench.RunMatchSuite(corpus, *iters)
	if err != nil {
		return err
	}
	printSummary(*outPath, scanbench.FormatMatchSummary(res))
	if *outPath != "" {
		rep := scanbench.NewReport(scanbench.ReportKindMatch, *label, started)
		rep.FinishedAt = time.Now().UTC()
		rep.Match = res
		if err := scanbench.WriteReport(*outPath, rep); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "wrote report: %s\n", *outPath)
	}
	return nil
}

// pipelineFlags adds the flags pipeline and random share.
func pipelineFlags(fs *flag.FlagSet, cfg *scanbench.PipelineConfig) (finish func()) {
	fs.StringVar(&cfg.DatabaseURL, "db", "", "PostgreSQL DSN (falls back to SILO_BENCH_DATABASE_URL / SILO_TEST_DATABASE_URL)")
	fs.IntVar(&cfg.Workers, "workers", cfg.Workers, "scanner worker goroutines")
	fs.IntVar(&cfg.MatchWorkers, "match-workers", cfg.MatchWorkers, "match worker goroutines")
	fs.StringVar(&cfg.FFmpegPath, "ffmpeg", cfg.FFmpegPath, "ffmpeg binary that generates the clips")
	fs.StringVar(&cfg.FFprobePath, "ffprobe", cfg.FFprobePath, "ffprobe binary the scanner starts; use the one Silo ships")
	fs.DurationVar(&cfg.Provider.Median, "provider-delay", 0, "median wait per provider request")
	fs.Float64Var(&cfg.Provider.Spread, "provider-spread", 0.8, "how much provider waits vary (sigma of a log-normal distribution, 0 = all equal)")
	fs.Float64Var(&cfg.Provider.Rate, "provider-rate", 0, "requests a second TMDB allows, and four times what TVDB does (0 = unlimited; the real plugins send 40 and 10)")
	fs.BoolVar(&cfg.KeepDB, "keep-db", false, "retain the benchmark database after exit")
	fs.StringVar(&cfg.SecondServer, "second-server", "", "what another server on the same database does during every scan: match (runs the match task) or scan (scans the TV library while this one scans the movies)")
	fs.StringVar(&cfg.SharedMigrations, "shared-migrations", "", "file listing the migrations shared with the other build (set by ab and parity)")
	return func() {
		cfg.DatabaseURL = cmp.Or(strings.TrimSpace(cfg.DatabaseURL), strings.TrimSpace(os.Getenv("SILO_BENCH_DATABASE_URL")),
			strings.TrimSpace(os.Getenv("SILO_TEST_DATABASE_URL")))
		if cfg.Provider.Median == 0 {
			cfg.Provider.Spread = 0
		}
	}
}

// quietLogs drops Silo's own log lines, which would be a large part of a small
// scan's output and none of its result.
func quietLogs(verbose bool) {
	handler := slog.DiscardHandler
	if verbose {
		// Not the default one: countWarnings wraps it, and it would then wait for
		// itself with the first line.
		handler = slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug})
	}
	slog.SetDefault(slog.New(handler))
}

func splitList(value string) []string {
	return strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ' ' })
}

func runPipeline(args []string) error {
	cfg := scanbench.DefaultPipelineConfig()
	fs := flag.NewFlagSet("pipeline", flag.ContinueOnError)
	finish := pipelineFlags(fs, &cfg)
	workload := fs.String("workload", "tiny", "library size: "+strings.Join(slices.Sorted(maps.Keys(scanbench.Workloads)), ", "))
	movies := fs.Int("movies", -1, "override the workload's number of movies")
	episodes := fs.Int("episodes", -1, "override the workload's number of episodes")
	folders := fs.Int("folders", 0, "root folders each library is spread over, which are matched side by side")
	kinds := fs.String("kinds", "", "comma-separated library kinds (movies,series; empty = both)")
	passes := fs.String("passes", "", "comma-separated passes ("+strings.Join(scanbench.PipelinePasses, ",")+"; empty = all)")
	fs.StringVar(&cfg.LibraryDir, "library-dir", "", "keep the generated files here for the next run (empty = temporary)")
	fs.StringVar(&cfg.LibraryView, "library-view", "", "network mount of -library-dir to scan through")
	fs.DurationVar(&cfg.Idle, "idle", 0, "wait before every scan, so a mount's cached attributes expire (more than 60s)")
	fs.StringVar(&cfg.TurnFile, "turn-file", "", "ask for the machine before every scan through <path>.want and <path>.go")
	repeat := fs.Int("repeat", 0, "scans per pass after the first, instead of the workload's own numbers")
	fs.StringVar(&cfg.FromDatabase, "from-db", "", "copy this prepared catalog instead of scanning first")
	fs.BoolVar(&cfg.Browse, "browse", false, "read library pages during every pass and report how long they take")
	fs.BoolVar(&cfg.Settled, "settled", false, "VACUUM ANALYZE between passes, as after a quiet night")
	fs.StringVar(&cfg.PostgresCPUStat, "pg-cpu-stat", "", "cpu.stat file of PostgreSQL's control group, to report its CPU time")
	fs.StringVar(&cfg.StorageCounters, "storage-counters", "", "file kept current with storage call counts (see storage.bt)")
	fs.StringVar(&cfg.DumpDir, "dump-dir", "", "write the catalog after each pass here, for the parity check")
	cpuProf := fs.String("cpuprofile", "", "write Go CPU profile to path")
	fs.StringVar(&cfg.PassProfiles, "pass-profiles", "", "write a Go CPU profile of each pass into this folder, or a folder in it named like -label")
	memProf := fs.String("memprofile", "", "write Go heap profile to path")
	label := fs.String("label", "", "optional label stored in JSON report")
	outPath := fs.String("out", "", "write JSON report to path (use - for stdout)")
	logs := fs.Bool("logs", false, "print Silo's log")
	prepare := fs.Bool("prepare", false, "only generate the library in -library-dir and migrate the template database")
	if err := fs.Parse(args); err != nil {
		return err
	}
	finish()
	quietLogs(*logs)
	size, ok := scanbench.Workloads[*workload]
	if !ok {
		return fmt.Errorf("unknown workload %q", *workload)
	}
	cfg.Workload = size
	if *movies >= 0 {
		cfg.Library.Movies = *movies
	}
	if *episodes >= 0 {
		cfg.Library.Episodes = *episodes
	}
	cfg.Library.Folders = *folders
	if *repeat > 0 {
		cfg.Repeat = make(map[string]int)
		for _, pass := range scanbench.PipelinePasses {
			cfg.Repeat[pass] = *repeat
		}
		delete(cfg.Repeat, scanbench.PipelinePasses[0]) // The second scan of an empty library would be a rescan.
	}
	cfg.Kinds, cfg.Passes = splitList(*kinds), splitList(*passes)
	if cfg.PassProfiles != "" && *label != "" { // The runs of a comparison share the flag.
		cfg.PassProfiles = filepath.Join(cfg.PassProfiles, *label)
	}

	if *cpuProf != "" {
		f, err := os.Create(*cpuProf)
		if err != nil {
			return fmt.Errorf("create cpuprofile: %w", err)
		}
		if err := pprof.StartCPUProfile(f); err != nil {
			_ = f.Close()
			return fmt.Errorf("start cpuprofile: %w", err)
		}
		defer func() {
			pprof.StopCPUProfile()
			_ = f.Close()
		}()
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if *prepare {
		return scanbench.PreparePipeline(ctx, cfg)
	}
	started := time.Now()
	res, err := scanbench.RunPipelineBenchmark(ctx, cfg)
	if err != nil {
		return err
	}

	if *memProf != "" {
		runtime.GC()
		f, err := os.Create(*memProf)
		if err != nil {
			return fmt.Errorf("create memprofile: %w", err)
		}
		if err := pprof.WriteHeapProfile(f); err != nil {
			_ = f.Close()
			return fmt.Errorf("write memprofile: %w", err)
		}
		_ = f.Close()
	}

	printSummary(*outPath, scanbench.FormatPipelineSummary(res))
	if *outPath != "" {
		rep := scanbench.NewReport(scanbench.ReportKindPipeline, *label, started)
		rep.FinishedAt = time.Now().UTC()
		rep.Pipeline = res
		if err := scanbench.WriteReport(*outPath, rep); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "wrote report: %s\n", *outPath)
	}
	return nil
}

func runAB(args []string) error {
	fs := flag.NewFlagSet("ab", flag.ContinueOnError)
	cfg := scanbench.ABConfig{Progress: os.Stderr}
	fs.StringVar(&cfg.Base, "base", "", "scanbench binary built from the base revision")
	fs.StringVar(&cfg.Head, "head", "", "scanbench binary built from the changed revision")
	fs.IntVar(&cfg.Rounds, "rounds", 5, "runs of each binary")
	fs.IntVar(&cfg.FirstRound, "first-round", 1, "number of the first round: even ones start with -head")
	fs.StringVar(&cfg.OutDir, "out-dir", "", "directory for the reports, logs and catalogs")
	prepare := fs.Bool("prepare", false, "only generate the library and migrate the databases")
	report := fs.Bool("report-only", false, "print the table for the runs already in -out-dir")
	counts := fs.Bool("counts-only", false, "leave out times and other figures that need a quiet machine")
	fs.Usage = func() {
		_, _ = fmt.Fprint(fs.Output(), "Usage: scanbench ab -base <binary> -head <binary> -out-dir <dir> [flags] -- [scanbench pipeline flags]\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg.Args = fs.Args()
	if cfg.OutDir == "" || (!*report && (cfg.Base == "" || cfg.Head == "")) {
		return errors.New("-base, -head and -out-dir are required")
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if *prepare {
		return scanbench.PrepareAB(ctx, cfg)
	}
	var result *scanbench.ABResult
	var err error
	if *report {
		result, err = scanbench.LoadAB(cfg.OutDir)
	} else {
		result, err = scanbench.RunAB(ctx, cfg)
	}
	if err != nil {
		return err
	}
	result.CountsOnly = *counts
	table, err := result.Format()
	if err != nil {
		return err
	}
	fmt.Print(table)
	return os.WriteFile(filepath.Join(cfg.OutDir, "result.md"), []byte(table), 0o600)
}

const filmsInShowsUsage = "also put films into shows' folders in the mixed library, at first and between scans"

func runRandom(args []string) error {
	cfg := scanbench.RandomRunConfig{Pipeline: scanbench.DefaultPipelineConfig(), Log: os.Stdout}
	fs := flag.NewFlagSet("random", flag.ContinueOnError)
	finish := pipelineFlags(fs, &cfg.Pipeline)
	fs.Uint64Var(&cfg.Seed, "seed", 1, "decides the library and every change to it")
	fs.IntVar(&cfg.Files, "files", 150, "about how many videos to start with")
	fs.IntVar(&cfg.Rounds, "rounds", 6, "scans, with changes before each but the first and the last")
	fs.StringVar(&cfg.Dir, "dir", "", "where to generate the library; must not exist")
	fs.StringVar(&cfg.ClipsDir, "clips-dir", "", "directory of the encoded clips, shared between runs")
	fs.StringVar(&cfg.DumpDir, "dump-dir", "", "write the catalog after each round here")
	fs.BoolVar(&cfg.FilmsInShows, "films-in-shows", false, filmsInShowsUsage)
	logs := fs.Bool("logs", false, "print Silo's log")
	if err := fs.Parse(args); err != nil {
		return err
	}
	finish()
	quietLogs(*logs)
	if cfg.Dir == "" || cfg.ClipsDir == "" || cfg.DumpDir == "" {
		return errors.New("-dir, -clips-dir and -dump-dir are required")
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return scanbench.RunRandomLibrary(ctx, cfg)
}

// runSecondServer is started by a run with -second-server, never by hand.
func runSecondServer() error {
	quietLogs(false)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return scanbench.RunSecondServer(ctx, os.Stdin, os.Stdout)
}

func runTemplate(args []string) error {
	cfg := scanbench.DefaultPipelineConfig()
	fs := flag.NewFlagSet("template", flag.ContinueOnError)
	finish := pipelineFlags(fs, &cfg)
	if err := fs.Parse(args); err != nil {
		return err
	}
	finish()
	quietLogs(false)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return scanbench.PrepareTemplate(ctx, cfg.DatabaseURL, cfg.SharedMigrations)
}

func runVersion() error {
	info, err := scanbench.ReadBuildInfo()
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(info)
}

func runParity(args []string) error {
	fs := flag.NewFlagSet("parity", flag.ContinueOnError)
	cfg := scanbench.ParityConfig{Progress: os.Stderr}
	fs.StringVar(&cfg.Base, "base", "", "scanbench binary built from the base revision")
	fs.StringVar(&cfg.Head, "head", "", "scanbench binary built from the changed revision")
	seeds := fs.Uint64("seeds", 8, "how many random libraries to compare")
	first := fs.Uint64("first-seed", 1, "seed of the first one")
	fs.IntVar(&cfg.Files, "files", 90, "about how many videos each starts with")
	fs.IntVar(&cfg.Rounds, "rounds", 6, "scans of each, with changes before each but the first and the last")
	fs.IntVar(&cfg.Tries, "tries", 3, "runs of each build before a difference counts; one build can differ from itself")
	fs.IntVar(&cfg.Parallel, "parallel", 4, "libraries to compare at once")
	fs.StringVar(&cfg.Dir, "dir", "", "directory for the libraries, logs and catalogs")
	fs.BoolVar(&cfg.FilmsInShows, "films-in-shows", false, filmsInShowsUsage)
	diff := fs.Bool("diff", false, "compare two existing dump directories given as arguments")
	fs.Usage = func() {
		_, _ = fmt.Fprint(fs.Output(), "Usage: scanbench parity -base <binary> -head <binary> -dir <dir> [flags] -- [scanbench random flags]\n"+
			"       scanbench parity -diff <base dumps> <head dumps>\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *diff {
		if fs.NArg() != 2 {
			return errors.New("-diff needs two directories")
		}
		result, err := scanbench.DiffDumpDirs(fs.Arg(0), fs.Arg(1))
		if err != nil {
			return err
		}
		fmt.Print((&scanbench.RunDiff{Diff: result, Same: result.Same()}).Format(20))
		if !result.Same() {
			return errors.New("the catalogs differ")
		}
		return nil
	}
	if cfg.Base == "" || cfg.Head == "" || cfg.Dir == "" {
		return errors.New("-base, -head and -dir are required")
	}
	for seed := *first; seed < *first+*seeds; seed++ {
		cfg.Seeds = append(cfg.Seeds, seed)
	}
	cfg.Args = fs.Args()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	results, err := scanbench.RunParity(ctx, cfg)
	if err != nil {
		return err
	}
	fmt.Print(results.Format())
	for _, r := range results.Seeds {
		if !r.Same && !r.Unstable {
			return errors.New("the catalogs differ")
		}
	}
	return nil
}

func runLive(args []string) error {
	cfg := scanbench.DefaultLiveConfig()
	fs := flag.NewFlagSet("live", flag.ContinueOnError)
	fs.StringVar(&cfg.BaseURL, "url", "", "Silo server base URL (e.g. http://127.0.0.1:8080)")
	fs.StringVar(&cfg.DatabaseURL, "db", "", "PostgreSQL DSN (optional when -container is set)")
	fs.StringVar(&cfg.Container, "container", "", "AIO Docker container name for psql + cgroup sampling")
	fs.StringVar(&cfg.MetricsURL, "metrics", "", "optional Prometheus /metrics URL")
	fs.StringVar(&cfg.DebugURL, "debug-url", "", "optional pprof listener URL (e.g. http://127.0.0.1:6060)")
	fs.StringVar(&cfg.PprofDir, "pprof-dir", "", "directory to save pprof captures when -debug-url is set")
	fs.StringVar(&cfg.Username, "user", cfg.Username, "admin username")
	fs.StringVar(&cfg.Password, "pass", "", "admin password (falls back to SILO_BENCH_PASSWORD)")
	fs.StringVar(&cfg.MoviesDir, "movies-dir", "", "container-visible movies media root path")
	fs.StringVar(&cfg.TVDir, "tv-dir", "", "container-visible TV media root path")
	fs.StringVar(&cfg.ManifestPath, "manifest", "", "ground-truth titles.json path for match accuracy scoring")
	fs.BoolVar(&cfg.SkipCreate, "skip-create", false, "rescan existing libraries instead of creating them")
	fs.BoolVar(&cfg.WaitArtwork, "wait-artwork", cfg.WaitArtwork, "wait for non-person metadata_image_cache_jobs to drain")
	fs.BoolVar(&cfg.WaitPeople, "wait-people", false, "wait for all person lookups to complete")
	fs.DurationVar(&cfg.PeopleSample, "people-sample", cfg.PeopleSample, "duration to observe person refresh throughput (0 to skip)")
	fs.BoolVar(&cfg.RunNoopRescan, "noop-rescan", cfg.RunNoopRescan, "run a no-op rescan after scan+artwork completes")
	fs.DurationVar(&cfg.Timeout, "timeout", cfg.Timeout, "overall run timeout")
	fs.DurationVar(&cfg.PollInterval, "poll", cfg.PollInterval, "queue polling interval")
	fs.StringVar(&cfg.ArtworkConfigOn, "config-dir", "", "host path to container /config directory for disk breakdown")
	label := fs.String("label", "", "optional label stored in JSON report")
	outPath := fs.String("out", "", "write JSON report to path (use - for stdout)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if cfg.Password == "" {
		cfg.Password = os.Getenv("SILO_BENCH_PASSWORD")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	started := time.Now()
	res, err := scanbench.RunLiveBenchmark(ctx, cfg)
	if err != nil {
		return err
	}
	printSummary(*outPath, scanbench.FormatLiveSummary(res))
	if *outPath != "" {
		rep := scanbench.NewReport(scanbench.ReportKindLive, *label, started)
		rep.FinishedAt = time.Now().UTC()
		rep.Live = res
		if err := scanbench.WriteReport(*outPath, rep); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "wrote report: %s\n", *outPath)
	}
	return nil
}

func runCompare(args []string) error {
	fs := flag.NewFlagSet("compare", flag.ContinueOnError)
	markdown := fs.Bool("markdown", false, "format diff table as Markdown")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 2 {
		return errors.New("usage: scanbench compare [-markdown] <base.json> <candidate.json>")
	}
	base, err := scanbench.LoadReport(fs.Arg(0))
	if err != nil {
		return err
	}
	cand, err := scanbench.LoadReport(fs.Arg(1))
	if err != nil {
		return err
	}
	rows, err := scanbench.CompareReports(base, cand)
	if err != nil {
		return err
	}
	fmt.Print(scanbench.FormatCompare(base, cand, rows, *markdown))
	return nil
}
