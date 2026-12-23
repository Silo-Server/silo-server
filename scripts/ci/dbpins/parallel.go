package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

type workItem struct {
	dir        string
	importPath string
	binary     string
	pins       []pin
	weight     int
}

func newResults() *results {
	return &results{
		tests:          map[testKey]*testResult{},
		failedPackages: map[string]bool{},
	}
}

// runParallelPins compiles each package in the shard once and runs its pins
// across up to workers concurrent processes, each against its own cloned
// database and isolated TMPDIR. Heavy packages split across multiple workers
// while sharing the single compiled test binary.
func runParallelPins(ctx context.Context, pins []pin, module, template, run string, workers int, compile compileFunc) (*results, error, error) {
	test2jsonPath, err := resolveTest2JSON(ctx)
	if err != nil {
		return nil, nil, err
	}
	binDir, err := os.MkdirTemp("", "dbpins-bins-*")
	if err != nil {
		return nil, nil, fmt.Errorf("create binary temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(binDir) }()

	compileStart := time.Now()
	dirs := packageDirs(pins, false)
	binaries, err := compilePackages(ctx, binDir, dirs, compile)
	if err != nil {
		return nil, nil, err
	}
	fmt.Printf("dbpins: compiled %d package(s) in %.2fs\n", len(dirs), time.Since(compileStart).Seconds())

	items := buildWorkItems(pins, module, binaries, workers)
	workerCount := min(max(1, workers), len(items))
	queue := make(chan workItem, len(items))
	for _, item := range items {
		queue <- item
	}
	close(queue)

	var (
		mu       sync.Mutex
		merged   = newResults()
		waitErrs []error
		wg       sync.WaitGroup
	)
	for range workerCount {
		wg.Go(func() {
			for item := range queue {
				if ctx.Err() != nil {
					return
				}
				itemRes, summary, itemErr := runWorkItem(ctx, test2jsonPath, template, run, item)
				mu.Lock()
				if summary != "" {
					fmt.Print(summary)
				}
				if itemRes != nil {
					mergeResults(merged, itemRes)
				}
				if itemErr != nil {
					markPackageFailed(merged, item.importPath)
					if summary == "" {
						fmt.Fprintf(os.Stderr, "dbpins: %s: %v\n", item.dir, itemErr)
					}
					waitErrs = append(waitErrs, itemErr)
				}
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(waitErrs) == 0 && ctx.Err() != nil {
		waitErrs = append(waitErrs, ctx.Err())
	}
	return merged, combineWorkerErrors(waitErrs), nil
}

// combineWorkerErrors preserves any non-ExitError or signal-kill error ahead of
// ordinary failing-test exit errors so summarizeRun never drops a clone or
// crash failure behind another worker's test failure.
func combineWorkerErrors(errs []error) error {
	if len(errs) == 0 {
		return nil
	}
	var nonExit []error
	for _, err := range errs {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() < 0 {
			nonExit = append(nonExit, err)
		}
	}
	if len(nonExit) > 0 {
		return errors.Join(nonExit...)
	}
	return errs[0]
}

func resolveTest2JSON(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, "go", "tool", "-n", "test2json").Output()
	if err != nil {
		return "", fmt.Errorf("resolve go tool test2json: %w", err)
	}
	path := strings.TrimSpace(string(out))
	if path == "" {
		return "", errors.New("go tool -n test2json returned empty path")
	}
	return path, nil
}

func groupByUniqueBase(dirs []string) [][]string {
	var batches [][]string
	for _, dir := range dirs {
		base := filepath.Base(dir)
		placed := false
		for i := range batches {
			conflict := false
			for _, existing := range batches[i] {
				if filepath.Base(existing) == base {
					conflict = true
					break
				}
			}
			if !conflict {
				batches[i] = append(batches[i], dir)
				placed = true
				break
			}
		}
		if !placed {
			batches = append(batches, []string{dir})
		}
	}
	return batches
}

// compileFunc writes each package's test binary to binDir as <base name>.test.
type compileFunc func(ctx context.Context, binDir string, dirs []string) error

func compileBinaries(ctx context.Context, binDir string, dirs []string) error {
	args := append([]string{"test", "-c", "-ldflags=-s -w", "-o", binDir + string(os.PathSeparator)}, dirs...)
	cmd := exec.CommandContext(ctx, "go", args...) //nolint:gosec // fixed go executable compiling repository packages, no shell
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func compilePackages(ctx context.Context, binDir string, dirs []string, compile compileFunc) (map[string]string, error) {
	binaries := make(map[string]string, len(dirs))
	for i, batch := range groupByUniqueBase(dirs) {
		subDir := filepath.Join(binDir, fmt.Sprintf("b%d", i))
		if err := os.MkdirAll(subDir, 0o700); err != nil {
			return nil, fmt.Errorf("create compile dir: %w", err)
		}
		if err := compile(ctx, subDir, batch); err != nil {
			return nil, fmt.Errorf("compile test binaries: %w", err)
		}
		for _, dir := range batch {
			binPath := filepath.Join(subDir, filepath.Base(dir)+".test")
			if _, err := os.Stat(binPath); err != nil {
				return nil, fmt.Errorf("expected compiled test binary for %s: %w", dir, err)
			}
			binaries[dir] = binPath
		}
	}
	return binaries, nil
}

func buildWorkItems(pins []pin, module string, binaries map[string]string, workers int) []workItem {
	byDir := make(map[string][]pin)
	for _, p := range pins {
		byDir[p.dir] = append(byDir[p.dir], p)
	}
	dirs := packageDirs(pins, false)
	var items []workItem
	for _, dir := range dirs {
		pkgPins := byDir[dir]
		pkgW := packageWeight(dir, len(pkgPins))
		subBatches := 1
		if len(pkgPins) >= 2 && (pkgW >= 20 || len(dirs) < workers) {
			subBatches = min(len(pkgPins), max(1, workers))
		}
		parts := splitPinsBalanced(pkgPins, subBatches)
		importPath := module + "/" + strings.TrimPrefix(dir, "./")
		for _, part := range parts {
			w := batchWeight(part, pkgW, len(pkgPins))
			items = append(items, workItem{
				dir:        dir,
				importPath: importPath,
				binary:     binaries[dir],
				pins:       part,
				weight:     w,
			})
		}
	}
	slices.SortStableFunc(items, func(a, b workItem) int {
		return cmp.Compare(b.weight, a.weight)
	})
	return items
}

func batchWeight(part []pin, pkgWeight, totalPkgPins int) int {
	sum := 0
	for _, p := range part {
		if w := slowPinWeights[p.test]; w > 0 {
			sum += w
		} else {
			sum++
		}
	}
	scaled := 0
	if totalPkgPins > 0 {
		scaled = (pkgWeight*len(part) + totalPkgPins - 1) / totalPkgPins
	}
	return max(sum, scaled, 1)
}

func runWorkItem(ctx context.Context, test2jsonPath, template, run string, item workItem) (*results, string, error) {
	start := time.Now()
	absDir, err := filepath.Abs(item.dir)
	if err != nil {
		return nil, "", fmt.Errorf("resolve %s: %w", item.dir, err)
	}
	clone, cloneURL, err := cloneDatabase(ctx, template, run, absDir)
	if err != nil {
		return nil, "", err
	}
	defer func() {
		if dropErr := dropDatabase(context.Background(), template, clone); dropErr != nil {
			fmt.Fprintf(os.Stderr, "dbpins: %v\n", dropErr)
		}
	}()

	tmpDir, err := os.MkdirTemp("", "dbpins-tmp-*")
	if err != nil {
		return nil, "", fmt.Errorf("create worker temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	baseEnv := append(os.Environ(), cloneRunEnv+"="+run)
	env := withTempDir(cloneEnv(baseEnv, template, cloneURL), tmpDir)

	res, passthrough, runErr := executeBinaryWithTest2JSON(ctx, test2jsonPath, item, env)
	elapsed := time.Since(start).Seconds()
	var out strings.Builder
	if passthrough != "" {
		out.WriteString(passthrough)
	}
	if runErr != nil {
		fmt.Fprintf(&out, "FAIL\t%s\t%.3fs (%d pins)\n", item.importPath, elapsed, len(item.pins))
	} else {
		fmt.Fprintf(&out, "ok  \t%s\t%.3fs (%d pins)\n", item.importPath, elapsed, len(item.pins))
	}
	return res, out.String(), runErr
}

func executeBinaryWithTest2JSON(ctx context.Context, test2jsonPath string, item workItem, env []string) (*results, string, error) {
	names := make([]string, 0, len(item.pins))
	for _, p := range item.pins {
		if !slices.Contains(names, p.test) {
			names = append(names, p.test)
		}
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, "", fmt.Errorf("create test2json pipe: %w", err)
	}

	t2jCmd := exec.CommandContext(ctx, test2jsonPath, "-t", "-p", item.importPath) //nolint:gosec // resolved go tool test2json path, no shell
	t2jCmd.Stdin = pr
	t2jCmd.Stderr = os.Stderr
	t2jOut, err := t2jCmd.StdoutPipe()
	if err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return nil, "", err
	}

	testArgs := []string{
		"-test.v=test2json",
		"-test.count=1",
		"-test.timeout=10m",
		"-test.paniconexit0=true",
		"-test.run", "^(" + strings.Join(names, "|") + ")$",
	}
	testCmd := exec.CommandContext(ctx, item.binary, testArgs...) //nolint:gosec // compiled test binary from go test -c, no shell
	testCmd.Dir = filepath.Clean(item.dir)
	testCmd.Env = env
	testCmd.Stdout = pw
	testCmd.Stderr = pw
	configureProcessGroup(testCmd)
	testCmd.WaitDelay = 5 * time.Second

	if err := t2jCmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return nil, "", fmt.Errorf("start test2json: %w", err)
	}
	_ = pr.Close()

	if err := testCmd.Start(); err != nil {
		_ = pw.Close()
		_ = t2jCmd.Wait()
		return nil, "", fmt.Errorf("start %s: %w", item.binary, err)
	}
	_ = pw.Close()

	done := make(chan struct{})
	go func() {
		select {
		case <-done:
			return
		case <-ctx.Done():
			timer := time.NewTimer(testCmd.WaitDelay)
			defer timer.Stop()
			select {
			case <-done:
				return
			case <-timer.C:
				killProcessGroup(testCmd)
			}
		}
	}()

	var passthrough strings.Builder
	res, readErr := readEvents(t2jOut, func(line string) {
		if line != "PASS\n" && line != "FAIL\n" {
			passthrough.WriteString(line)
		}
	})
	if readErr != nil {
		_, _ = io.Copy(io.Discard, t2jOut)
	}
	testWaitErr := testCmd.Wait()
	close(done)
	if ctx.Err() != nil {
		killProcessGroup(testCmd)
	}
	t2jWaitErr := t2jCmd.Wait()
	if readErr != nil {
		return res, passthrough.String(), readErr
	}
	if testWaitErr != nil {
		return res, passthrough.String(), testWaitErr
	}
	return res, passthrough.String(), t2jWaitErr
}

func withTempDir(env []string, tmpDir string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if strings.HasPrefix(kv, "TMPDIR=") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "TMPDIR="+tmpDir)
}

func mergeResults(dst, src *results) {
	for _, key := range src.order {
		if _, exists := dst.tests[key]; !exists {
			dst.order = append(dst.order, key)
		}
		dst.tests[key] = src.tests[key]
	}
	for _, pkg := range src.failedPkgOrder {
		markPackageFailed(dst, pkg)
	}
}

func markPackageFailed(res *results, pkg string) {
	if pkg == "" || res.failedPackages[pkg] {
		return
	}
	res.failedPackages[pkg] = true
	res.failedPkgOrder = append(res.failedPkgOrder, pkg)
}
