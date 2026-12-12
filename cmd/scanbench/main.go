// Command scanbench tests and benchmarks Silo's scanning, probing, matching,
// and artwork-caching pipelines across three layers:
//
//   - match:    offline parsing + candidate-selection accuracy and speed
//   - pipeline: in-process Scanner + MatchWorker + Executor against Postgres
//   - live:     end-to-end phase-split benchmark against a running Silo server
//   - compare:  diff two JSON reports from any subcommand
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"runtime/pprof"
	"strings"
	"syscall"
	"time"

	"github.com/Silo-Server/silo-server/internal/scanbench"
)

func main() {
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

func runPipeline(args []string) error {
	cfg := scanbench.DefaultPipelineConfig()
	fs := flag.NewFlagSet("pipeline", flag.ContinueOnError)
	dbURL := fs.String("db", "", "PostgreSQL DSN (falls back to SILO_BENCH_DATABASE_URL / SILO_TEST_DATABASE_URL)")
	fs.IntVar(&cfg.Movies, "movies", cfg.Movies, "number of synthetic movies")
	fs.IntVar(&cfg.Series, "series", cfg.Series, "number of synthetic TV series")
	fs.IntVar(&cfg.EpisodesPerSeries, "episodes-per-series", cfg.EpisodesPerSeries, "episodes per series")
	fs.IntVar(&cfg.Workers, "workers", cfg.Workers, "scanner worker goroutines")
	fs.IntVar(&cfg.MatchWorkers, "match-workers", cfg.MatchWorkers, "match worker goroutines")
	fs.IntVar(&cfg.TiePct, "tie-pct", cfg.TiePct, "percentage of untagged movies with same-title+year TMDB ties")
	fs.BoolVar(&cfg.RealProbe, "real-probe", false, "generate real MKV clips and run real ffprobe")
	fs.StringVar(&cfg.FFmpegPath, "ffmpeg", cfg.FFmpegPath, "ffmpeg binary path (used with -real-probe)")
	fs.StringVar(&cfg.FFprobePath, "ffprobe", cfg.FFprobePath, "ffprobe binary path (used with -real-probe)")
	fs.DurationVar(&cfg.ProviderDelay, "provider-delay", 0, "simulated per-RPC provider latency")
	fs.BoolVar(&cfg.KeepDB, "keep-db", false, "retain temporary benchmark database after exit")
	scenarios := fs.String("scenarios", "movies,series", "comma-separated library kinds (movies,series)")
	cpuProf := fs.String("cpuprofile", "", "write Go CPU profile to path")
	memProf := fs.String("memprofile", "", "write Go heap profile to path")
	label := fs.String("label", "", "optional label stored in JSON report")
	outPath := fs.String("out", "", "write JSON report to path (use - for stdout)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg.DatabaseURL = strings.TrimSpace(*dbURL)
	if cfg.DatabaseURL == "" {
		cfg.DatabaseURL = strings.TrimSpace(os.Getenv("SILO_BENCH_DATABASE_URL"))
	}
	if cfg.DatabaseURL == "" {
		cfg.DatabaseURL = strings.TrimSpace(os.Getenv("SILO_TEST_DATABASE_URL"))
	}
	if s := strings.TrimSpace(*scenarios); s != "" {
		for _, part := range strings.Split(s, ",") {
			if p := strings.TrimSpace(part); p != "" {
				cfg.Scenarios = append(cfg.Scenarios, p)
			}
		}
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
