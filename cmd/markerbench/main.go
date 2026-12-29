// Command markerbench replays Silo's intro and credits detection over exported
// evidence, without a database or media, and scores the result:
//
//   - run:      replay detection and write a run directory
//   - score:    score one run against its truth
//   - compare:  score run B against run A over the same files
//   - fidelity: check a replay run against the markers the server holds
//   - labels:   write a run's truth as a labels file to correct
//
// See internal/markerbench/README.md.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"runtime"
	"time"

	"github.com/Silo-Server/silo-server/internal/markerbench"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	commands := map[string]func([]string) error{
		"run": replay, "score": score, "compare": compare, "fidelity": fidelity, "labels": labels,
	}
	name := os.Args[1]
	command, ok := commands[name]
	if !ok {
		usage()
		if name == "-h" || name == "--help" || name == "help" {
			return
		}
		os.Exit(2)
	}
	switch err := command(os.Args[2:]); {
	case errors.Is(err, flag.ErrHelp):
	case err != nil:
		fmt.Fprintf(os.Stderr, "markerbench %s: %v\n", name, err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `Usage:
  markerbench run      -mode hidden|replay|renamed -seasons FILE [-movies FILE] [-series LIST] -out DIR
  markerbench score    [-labels CSV] [-series LIST] [-cases CSV] DIR
  markerbench compare  [-labels CSV] [-series LIST] DIR_A DIR_B
  markerbench fidelity DIR
  markerbench labels   DIR

Run "markerbench <subcommand> -h" for its flags.
`)
}

// paths is a flag that can be given more than once.
type paths []string

func (p *paths) String() string { return fmt.Sprint(*p) }

func (p *paths) Set(value string) error {
	*p = append(*p, value)
	return nil
}

func replay(args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	var seasons, movies paths
	fs.Var(&seasons, "seasons", "seasons export (.jsonl or .jsonl.gz); repeat for more than one")
	fs.Var(&movies, "movies", "movies export; repeat for more than one")
	modeName := fs.String("mode", string(markerbench.ModeHidden), "hidden, replay or renamed")
	seriesPath := fs.String("series", "", "file naming the series to include, one per line (default all)")
	workers := fs.Int("workers", min(16, runtime.NumCPU()), "seasons to replay at once")
	out := fs.String("out", "", "directory to write the run to (required)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *out == "" || len(seasons)+len(movies) == 0 {
		return errors.New("-out and at least one of -seasons and -movies are required")
	}
	mode, err := markerbench.ParseMode(*modeName)
	if err != nil {
		return err
	}
	series, err := markerbench.ReadList(*seriesPath)
	if err != nil {
		return err
	}
	started := time.Now()
	run, err := markerbench.Execute(markerbench.RunOptions{
		Mode: mode, Seasons: seasons, Movies: movies, Series: series, Workers: *workers,
	})
	if err != nil {
		return err
	}
	if err := run.Write(*out); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "%s: %d seasons, %d movies, %d files, %d markers in %.1f s\n",
		mode, run.Info.Seasons, run.Info.Movies, run.Info.Files, len(run.Markers), time.Since(started).Seconds())
	if n := run.Info.ChaptersMisread; n > 0 {
		fmt.Fprintf(os.Stderr, "warning: the chapters of %d files do not give the exported intro, credits or recap\n", n)
	}
	if n := run.Info.RefusedFingerprints; n > 0 {
		fmt.Fprintf(os.Stderr, "warning: %d complete fingerprints are not for the current format or window and were not used\n", n)
	}
	return nil
}

// scoring holds the flags score and compare share.
type scoring struct {
	labels, series *string
}

func scoringFlags(fs *flag.FlagSet) scoring {
	return scoring{
		labels: fs.String("labels", "", "frozen labels CSV (default the exported truth)"),
		series: fs.String("series", "", "file naming the series to score, one per line (default all)"),
	}
}

func (s scoring) load(dir string) (*markerbench.Run, []markerbench.Case, int, error) {
	series, err := markerbench.ReadList(*s.series)
	if err != nil {
		return nil, nil, 0, err
	}
	run, err := markerbench.Load(dir, series)
	if err != nil {
		return nil, nil, 0, err
	}
	var labels markerbench.Labels
	if *s.labels != "" {
		if labels, err = markerbench.ReadLabels(*s.labels, run); err != nil {
			return nil, nil, 0, err
		}
	}
	cases, unlabeled := markerbench.Cases(run, labels)
	return run, cases, unlabeled, nil
}

func score(args []string) error {
	fs := flag.NewFlagSet("score", flag.ContinueOnError)
	inputs := scoringFlags(fs)
	casesPath := fs.String("cases", "", "also write one line per scored file to this CSV")
	if err := parse(fs, args, 1); err != nil {
		return err
	}
	run, cases, unlabeled, err := inputs.load(fs.Arg(0))
	if err != nil {
		return err
	}
	if *casesPath != "" {
		file, err := os.OpenFile(*casesPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		if err := errors.Join(markerbench.WriteCases(file, cases), file.Close()); err != nil {
			return err
		}
	}
	return markerbench.WriteScore(os.Stdout, run, cases, unlabeled)
}

func compare(args []string) error {
	fs := flag.NewFlagSet("compare", flag.ContinueOnError)
	inputs := scoringFlags(fs)
	if err := parse(fs, args, 2); err != nil {
		return err
	}
	runA, a, unlabeled, err := inputs.load(fs.Arg(0))
	if err != nil {
		return err
	}
	runB, b, _, err := inputs.load(fs.Arg(1))
	if err != nil {
		return err
	}
	fmt.Printf("A is a %s run, B a %s run\n", runA.Info.Mode, runB.Info.Mode)
	if unlabeled > 0 {
		fmt.Printf("%d scored files are not in the labels file and use the exported truth\n", unlabeled)
	}
	names, differences, err := markerbench.Compare(a, b)
	if err != nil {
		return err
	}
	return markerbench.WriteComparison(os.Stdout, names, differences)
}

func fidelity(args []string) error {
	fs := flag.NewFlagSet("fidelity", flag.ContinueOnError)
	if err := parse(fs, args, 1); err != nil {
		return err
	}
	run, err := markerbench.Load(fs.Arg(0), nil)
	if err != nil {
		return err
	}
	return markerbench.WriteFidelity(os.Stdout, run)
}

func labels(args []string) error {
	fs := flag.NewFlagSet("labels", flag.ContinueOnError)
	if err := parse(fs, args, 1); err != nil {
		return err
	}
	run, err := markerbench.Load(fs.Arg(0), nil)
	if err != nil {
		return err
	}
	return markerbench.WriteLabels(os.Stdout, run)
}

// parse reads args, of which want must be left as run directories.
func parse(fs *flag.FlagSet, args []string, want int) error {
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != want {
		return fmt.Errorf("want %d run directories, got %d", want, fs.NArg())
	}
	return nil
}
