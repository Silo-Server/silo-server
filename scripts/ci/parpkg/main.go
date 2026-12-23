// Command parpkg compiles one Go package's test binary once and runs its
// top-level tests across parallel OS processes on the same host.
//
// Packages with hundreds of sequential tests that do not call t.Parallel()
// leave most CPU cores idle under plain `go test`. Running disjoint subsets of
// the compiled test binary in separate processes preserves full process
// isolation while using all cores, and verifies that every listed top-level
// test ran and completed.
package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var (
	topLevelResult = regexp.MustCompile(`^--- (PASS|FAIL|SKIP): (\S+) \(`)
	listedTestName = regexp.MustCompile(`^(Test|Example|Fuzz)[A-Za-z0-9_]*$`)
)

type workerOutcome struct {
	index   int
	names   []string
	results map[string]string
	output  string
	err     error
}

func main() {
	os.Exit(runMain(os.Args[1:]))
}

func runMain(argv []string) int {
	fs := flag.NewFlagSet("parpkg", flag.ContinueOnError)
	workers := fs.Int("workers", 4, "number of parallel test processes")
	timeout := fs.Duration("timeout", 10*time.Minute, "per-worker test timeout")
	shard := fs.String("shard", "all", "test shard to run: all or index/total (one-based)")
	if err := fs.Parse(argv); err != nil {
		return 2
	}
	if *workers < 1 {
		fmt.Fprintln(os.Stderr, "parpkg: -workers must be at least 1")
		return 2
	}
	shardIdx, shardTotal, err := parseShardSpec(*shard)
	if err != nil {
		fmt.Fprintf(os.Stderr, "parpkg: %v\n", err)
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "parpkg: usage: parpkg [-workers N] [-timeout D] [-shard all|I/N] <package>")
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := runPackage(ctx, fs.Arg(0), *workers, *timeout, shardIdx, shardTotal); err != nil {
		fmt.Fprintf(os.Stderr, "parpkg: %v\n", err)
		return 1
	}
	return 0
}

func parseShardSpec(spec string) (index, total int, err error) {
	if spec == "" || spec == "all" {
		return 0, 1, nil
	}
	part, countStr, ok := strings.Cut(spec, "/")
	if !ok {
		return 0, 0, fmt.Errorf("invalid -shard %q: want all or index/total", spec)
	}
	idx, errIdx := strconv.Atoi(part)
	tot, errTot := strconv.Atoi(countStr)
	if errIdx != nil || errTot != nil || idx < 1 || tot < 1 || idx > tot {
		return 0, 0, fmt.Errorf("invalid -shard %q: want all or index/total", spec)
	}
	return idx - 1, tot, nil
}

func selectNameShard(names []string, shardIdx, shardTotal int) []string {
	if shardTotal <= 1 {
		return names
	}
	selected := make([]string, 0, (len(names)+shardTotal-1)/shardTotal)
	for i, name := range names {
		if i%shardTotal == shardIdx {
			selected = append(selected, name)
		}
	}
	return selected
}

func runPackage(ctx context.Context, pkg string, workers int, timeout time.Duration, shardIdx, shardTotal int) error {
	start := time.Now()
	importPath, pkgDir, err := inspectPackage(ctx, pkg)
	if err != nil {
		return err
	}
	tmpDir, err := os.MkdirTemp("", "parpkg-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	binPath := filepath.Join(tmpDir, "pkg.test")
	compileStart := time.Now()
	if err := compileTestBinary(ctx, pkg, binPath); err != nil {
		return err
	}
	compileDur := time.Since(compileStart)
	if _, err := os.Stat(binPath); errors.Is(err, os.ErrNotExist) {
		fmt.Printf("?   \t%s\t[no test files]\n", importPath)
		return nil
	}
	allNames, err := listTests(ctx, binPath, pkgDir)
	if err != nil {
		return err
	}
	var names, examples []string
	for _, n := range allNames {
		if strings.HasPrefix(n, "Example") {
			examples = append(examples, n)
		} else {
			names = append(names, n)
		}
	}
	if len(names) == 0 && len(examples) == 0 {
		if shardIdx > 0 {
			return nil
		}
		return runUnsharded(ctx, binPath, pkgDir, timeout)
	}
	if len(examples) > 0 && shardIdx == 0 {
		if err := runExamples(ctx, binPath, pkgDir, timeout); err != nil {
			return err
		}
	}
	names = selectNameShard(names, shardIdx, shardTotal)
	if len(names) == 0 {
		fmt.Printf("ok  \t%s\t%.3fs (shard %d/%d: 0 tests)\n", importPath, time.Since(start).Seconds(), shardIdx+1, shardTotal)
		return nil
	}
	runStart := time.Now()
	shards := partitionNames(names, workers)
	outcomes := runShards(ctx, binPath, pkgDir, shards, timeout)
	runDur := time.Since(runStart)
	passCount, skipCount, problems := verifyOutcomes(names, outcomes)
	if len(problems) > 0 {
		for _, out := range outcomes {
			if out.err != nil || hasProblem(out) {
				fmt.Fprint(os.Stderr, out.output)
			}
		}
		for _, problem := range problems {
			fmt.Fprintln(os.Stderr, "parpkg:", problem)
		}
		return fmt.Errorf("%s failed (%d problem(s))", importPath, len(problems))
	}
	fmt.Printf("ok  \t%s\t%.3fs (compile %.2fs, run %.2fs; %d tests across %d workers: %d pass, %d skip)\n",
		importPath, time.Since(start).Seconds(), compileDur.Seconds(), runDur.Seconds(), len(names), len(shards), passCount, skipCount)
	return nil
}

func inspectPackage(ctx context.Context, pkg string) (string, string, error) {
	cmd := exec.CommandContext(ctx, "go", "list", "-f", "{{.ImportPath}}\n{{.Dir}}", pkg) //nolint:gosec // fixed go binary, package argument from CI target
	// Kept apart from the answer: go lists the modules it downloads there.
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", "", fmt.Errorf("go list %s: %w\n%s", pkg, err, stderr.String())
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 2 {
		return "", "", fmt.Errorf("go list %s: unexpected output %q", pkg, string(out))
	}
	return lines[0], lines[1], nil
}

func compileTestBinary(ctx context.Context, pkg, binPath string) error {
	cmd := exec.CommandContext(ctx, "go", "test", "-c", "-ldflags=-s -w", "-o", binPath, pkg) //nolint:gosec // fixed go binary, package argument from CI target
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("compile %s: %w", pkg, err)
	}
	return nil
}

func listTests(ctx context.Context, binPath, pkgDir string) ([]string, error) {
	cmd := exec.CommandContext(ctx, binPath, "-test.list", "^(Test|Example|Fuzz)")
	cmd.Dir = pkgDir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("list tests: %w\n%s", err, stderr.String())
	}
	return parseTestList(string(out)), nil
}

func parseTestList(raw string) []string {
	var names []string
	seen := make(map[string]bool)
	reader := bufio.NewReader(strings.NewReader(raw))
	for {
		line, err := reader.ReadString('\n')
		trimmed := strings.TrimSpace(line)
		if listedTestName.MatchString(trimmed) && !seen[trimmed] {
			seen[trimmed] = true
			names = append(names, trimmed)
		}
		if errors.Is(err, io.EOF) {
			break
		}
	}
	slices.Sort(names)
	return names
}

func runExamples(ctx context.Context, binPath, pkgDir string, timeout time.Duration) error {
	cmd := exec.CommandContext(ctx, binPath, "-test.count=1", "-test.paniconexit0=true", "-test.timeout="+timeout.String(), "-test.run=^Example") //nolint:gosec // binary just compiled by go test -c
	cmd.Dir = pkgDir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func runUnsharded(ctx context.Context, binPath, pkgDir string, timeout time.Duration) error {
	cmd := exec.CommandContext(ctx, binPath, "-test.count=1", "-test.paniconexit0=true", "-test.timeout="+timeout.String()) //nolint:gosec // binary just compiled by go test -c
	cmd.Dir = pkgDir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func partitionNames(names []string, workers int) [][]string {
	n := min(workers, len(names))
	shards := make([][]string, n)
	for i, name := range names {
		shards[i%n] = append(shards[i%n], name)
	}
	return shards
}

func buildRunPattern(names []string) string {
	escaped := make([]string, len(names))
	for i, name := range names {
		escaped[i] = regexp.QuoteMeta(name)
	}
	return "^(" + strings.Join(escaped, "|") + ")$"
}

func runShards(ctx context.Context, binPath, pkgDir string, shards [][]string, timeout time.Duration) []workerOutcome {
	outcomes := make([]workerOutcome, len(shards))
	var wg sync.WaitGroup
	for i, shard := range shards {
		wg.Add(1)
		go func(idx int, names []string) {
			defer wg.Done()
			outcomes[idx] = runOneShard(ctx, idx, binPath, pkgDir, names, timeout)
		}(i, shard)
	}
	wg.Wait()
	return outcomes
}

func runOneShard(ctx context.Context, idx int, binPath, pkgDir string, names []string, timeout time.Duration) workerOutcome {
	var buf bytes.Buffer
	pattern := buildRunPattern(names)
	workerTmp, tmpErr := os.MkdirTemp("", fmt.Sprintf("parpkg-w%d-*", idx))
	if tmpErr != nil {
		return workerOutcome{index: idx, names: names, err: tmpErr}
	}
	defer func() { _ = os.RemoveAll(workerTmp) }()
	cmd := exec.CommandContext(ctx, binPath, "-test.count=1", "-test.paniconexit0=true", "-test.timeout="+timeout.String(), "-test.v", "-test.run="+pattern) //nolint:gosec // binary just compiled by go test -c
	cmd.Dir = pkgDir
	cmd.Env = replaceEnv(os.Environ(), "TMPDIR", workerTmp)
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	raw := buf.String()
	return workerOutcome{
		index:   idx,
		names:   names,
		results: parseTopLevelResults(raw),
		output:  raw,
		err:     err,
	}
}

func replaceEnv(environ []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(environ)+1)
	for _, kv := range environ {
		if !strings.HasPrefix(kv, prefix) {
			out = append(out, kv)
		}
	}
	return append(out, prefix+value)
}

func parseTopLevelResults(raw string) map[string]string {
	res := make(map[string]string)
	reader := bufio.NewReader(strings.NewReader(raw))
	for {
		line, err := reader.ReadString('\n')
		matches := topLevelResult.FindStringSubmatch(strings.TrimRight(line, "\r\n"))
		if len(matches) == 3 {
			res[matches[2]] = matches[1]
		}
		if errors.Is(err, io.EOF) {
			break
		}
	}
	return res
}

func hasProblem(out workerOutcome) bool {
	for _, name := range out.names {
		status := out.results[name]
		if status != "PASS" && status != "SKIP" {
			return true
		}
	}
	return false
}

func verifyOutcomes(names []string, outcomes []workerOutcome) (int, int, []string) {
	combined := make(map[string]string, len(names))
	var problems []string
	for _, out := range outcomes {
		if out.err != nil {
			problems = append(problems, fmt.Sprintf("worker %d exited with error: %v", out.index, out.err))
		}
		for name, status := range out.results {
			if status == "FAIL" {
				problems = append(problems, "FAIL "+name)
			}
			combined[name] = status
		}
	}
	passCount, skipCount := 0, 0
	for _, name := range names {
		switch combined[name] {
		case "PASS":
			passCount++
		case "SKIP":
			skipCount++
		case "FAIL":
			// Already recorded above.
		default:
			problems = append(problems, "MISSING "+name)
		}
	}
	return passCount, skipCount, problems
}
