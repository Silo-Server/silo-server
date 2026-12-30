// Command dbpins runs the DB-backed tests named in one or more lists, such
// as scripts/ci/db-pins.txt, and fails unless every one of them ran and
// passed.
//
// A DB-backed test skips when SILO_TEST_DATABASE_URL is unset or the database
// has not been migrated, and go test counts a skip as success. A budget that
// skips guards nothing, so this command fails on a listed test that is
// missing, skipped or failing, and on any skipped subtest.
//
// Each package runs against its own copy of the database (see clone.go), so
// the database must have no other sessions; -shared runs every package
// against it directly instead. -unit also runs every package's tests without a
// database (see unit.go).
//
// Usage (the repository root is the cwd; SILO_TEST_DATABASE_URL names a
// migrated, disposable database):
//
//	go run ./scripts/ci/dbpins -list scripts/ci/db-pins.txt -list scripts/ci/db-contracts.txt -list scripts/ci/db-contracts
//
// A -list that names a directory reads one list per package from it: the tests
// of ./internal/catalog are in internal/catalog.txt under that directory.
package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	backupPackage = "./internal/backup"
	apiv2Package  = "./internal/apiv2"
)

// packageWeights records approximate total CPU-seconds per package, counting
// the compile of its tests where that is large, so sharding balances runners
// without splitting moderate packages across every shard, and heavy packages
// start first on isolated databases.
var packageWeights = map[string]int{
	backupPackage:                   105,
	"./internal/api/handlers":       55,
	"./internal/metadata":           30,
	"./internal/catalog":            27,
	"./internal/auth":               23,
	"./internal/scanner":            23,
	"./cmd/silo":                    20,
	"./internal/jellycompat":        15,
	"./internal/notifications":      11,
	"./internal/playback/planstore": 11,
	apiv2Package:                    9,
	"./internal/historyimport":      6,
}

// isAPIV2Group reports whether the package is internal/apiv2 or imports it.
func isAPIV2Group(dir string) bool {
	switch dir {
	case apiv2Package, "./cmd/silo", "./internal/api", "./cmd/apiv2-contract-diff", "./cmd/apiv2-openapi",
		"./internal/contractspec", "./internal/plugins/eventcontract":
		return true
	default:
		return false
	}
}

// apiv2Shards returns how many of the first shards run only the internal/apiv2
// group. Compiling internal/apiv2 takes most of a shard's time, and its own
// tests need a second build of it. With six or more shards each build gets a
// runner: shard 1 tests its importers and shard 2 tests internal/apiv2 itself.
// Every shard needs a listed test, so a part of the group without one gets no
// shard of its own.
func apiv2Shards(pins []pin, count int) int {
	var own, importers, others bool
	for _, p := range pins {
		switch {
		case p.dir == apiv2Package:
			own = true
		case isAPIV2Group(p.dir):
			importers = true
		default:
			others = true
		}
	}
	switch {
	case count < 3 || !others || (!own && !importers):
		return 0
	case count >= 6 && own && importers:
		return 2
	default:
		return 1
	}
}

// apiv2Shard returns the index of the shard that runs a package of the
// internal/apiv2 group when the first dedicated shards run only that group.
func apiv2Shard(dir string, dedicated int) int {
	if dir == apiv2Package {
		return dedicated - 1
	}
	return 0
}

func packageWeight(dir string, pinCount int) int {
	if w, ok := packageWeights[dir]; ok {
		return w
	}
	return max(1, (pinCount+3)/4)
}

// listFlag collects every -list.
type listFlag []string

func (l *listFlag) String() string { return strings.Join(*l, ",") }

func (l *listFlag) Set(path string) error {
	*l = append(*l, path)
	return nil
}

// pin is one listed test: a package directory such as ./internal/catalog and
// a top-level test name.
type pin struct {
	dir, test string
}

var testName = regexp.MustCompile(`^Test[A-Za-z0-9_]*$`)

func main() {
	os.Exit(runMain())
}

func runMain() int {
	var lists listFlag
	flag.Var(&lists, "list", "file naming the pinned tests, or a directory with one such file per package; repeat to run several lists in one pass")
	shared := flag.Bool("shared", false, "run every package against SILO_TEST_DATABASE_URL instead of a copy of it")
	shard := flag.String("shard", "all", "package shard to run: all or index/total (one-based)")
	unit := flag.Bool("unit", false, "also run the shard's share of every package's tests, without a database")
	flag.Parse()
	if len(lists) == 0 {
		lists = listFlag{"scripts/ci/db-pins.txt"}
	}

	pins, err := readLists(lists)
	if err != nil {
		fmt.Fprintf(os.Stderr, "dbpins: %v\n", err)
		return 1
	}
	allPins := pins
	pins, err = selectShard(allPins, *shard)
	if err != nil {
		fmt.Fprintln(os.Stderr, "dbpins:", err)
		return 1
	}
	// GOWORK=off: in a workspace, go list -m prints every module.
	listModule := exec.CommandContext(context.Background(), "go", "list", "-m")
	listModule.Env = append(os.Environ(), "GOWORK=off")
	module, err := listModule.Output()
	if err != nil {
		fmt.Fprintf(os.Stderr, "dbpins: go list -m: %v\n", err)
		return 1
	}

	moduleName := strings.TrimSpace(string(module))
	template := os.Getenv("SILO_TEST_DATABASE_URL")
	// Keep SIGINT/SIGTERM trapped across every mode (including -shared and
	// unset-URL, because runGoTest isolates go test in its own process group)
	// and through dropRunClones so an interrupt reaches active wrappers and
	// lets them exit before sweeping any leftover database copies.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var units unitTests
	compile := compileBinaries
	if *unit {
		if template == "" || *shared {
			fmt.Fprintln(os.Stderr, "dbpins: -unit needs SILO_TEST_DATABASE_URL and cannot run with -shared")
			return 1
		}
		if err := units.runUnlisted(ctx, moduleName, allPins, *shard); err != nil {
			fmt.Fprintf(os.Stderr, "dbpins: %v\n", err)
			return 1
		}
		compile = units.compile
	}

	var (
		res     *results
		waitErr error
		readErr error
	)
	switch {
	case template == "":
		fmt.Println("dbpins: SILO_TEST_DATABASE_URL is not set, so every pin will skip")
		res, waitErr, readErr = runGoTest(ctx, goTestArgs(pins, *shared), os.Environ())
	case *shared:
		res, waitErr, readErr = runGoTest(ctx, goTestArgs(pins, true), os.Environ())
	default:
		run, setupErr := setUpClones(ctx, template)
		if run != "" {
			defer func() {
				if dropErr := dropRunClones(template, run); dropErr != nil {
					fmt.Fprintf(os.Stderr, "dbpins: %v\n", dropErr)
				}
			}()
		}
		if setupErr != nil {
			fmt.Fprintf(os.Stderr, "dbpins: %v\n", setupErr)
			return 1
		}
		res, waitErr, readErr = runParallelPins(ctx, pins, moduleName, template, run, max(1, runtime.NumCPU()), compile)
		readErr = errors.Join(readErr, units.wait())
	}
	if readErr != nil {
		fmt.Fprintf(os.Stderr, "dbpins: %v\n", readErr)
		return 1
	}

	report, problems := summarizeRun(res, pins, moduleName, waitErr)
	fmt.Print(report)
	if units.failed.Load() {
		fmt.Println("\n::error::a test failed without a database; its output is above the database tests")
	}
	if len(problems) > 0 {
		fmt.Printf("\n::error::%d problem(s) running the pins in %s; a missing or skipped test fails like a failing one\n", len(problems), strings.Join(lists, " and "))
		for _, problem := range problems {
			fmt.Println("  " + problem)
		}
		return 1
	}
	fmt.Printf("\ndbpins: all %d pins passed\n", len(pins))
	if units.failed.Load() {
		return 1
	}
	return 0
}

func runGoTest(ctx context.Context, args, env []string) (*results, error, error) {
	cmd := exec.CommandContext(ctx, "go", args...) //nolint:gosec // fixed go executable with separate arguments, no shell
	cmd.Env = env
	cmd.Stderr = os.Stderr
	configureProcessGroup(cmd)
	// Fit forced kill + database clone cleanup inside CI cancel grace windows.
	cmd.WaitDelay = 5 * time.Second

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	// If a descendant ignores SIGINT and holds stdout open, readEvents would
	// block before cmd.Wait; force-kill the process group once the grace period
	// expires so stdout reaches EOF and cleanup runs.
	done := make(chan struct{})
	go func() {
		select {
		case <-done:
			return
		case <-ctx.Done():
			timer := time.NewTimer(cmd.WaitDelay)
			defer timer.Stop()
			select {
			case <-done:
				return
			case <-timer.C:
				killProcessGroup(cmd)
			}
		}
	}()
	res, readErr := readEvents(stdout, func(line string) { fmt.Print(line) })
	if readErr != nil {
		// Keep draining, or a go test still writing blocks on the full pipe
		// and Wait never returns.
		_, _ = io.Copy(io.Discard, stdout)
	}
	waitErr := cmd.Wait()
	close(done)
	if ctx.Err() != nil {
		// Ensure no wrapper or test binary outlives WaitDelay into dropRunClones.
		killProcessGroup(cmd)
	}
	if readErr != nil {
		return nil, nil, readErr
	}
	return res, waitErr, nil
}

func summarizeRun(res *results, pins []pin, module string, waitErr error) (string, []string) {
	report, problems := res.check(pins, module)
	if waitErr != nil {
		var exitErr *exec.ExitError
		if !errors.As(waitErr, &exitErr) || exitErr.ExitCode() < 0 || len(problems) == 0 {
			// Surface non-exit errors, signal kills (ExitCode < 0), and
			// unexpected non-zero exits without a failing test to show for them.
			problems = append(problems, "go test: "+waitErr.Error())
		}
	}
	return report, problems
}

// listFile is one list to read. dir is the only package it may name, or empty
// for a list that names any package.
type listFile struct {
	path, dir string
}

// listFiles replaces each directory among paths with the package lists in it.
func listFiles(paths []string) ([]listFile, error) {
	var files []listFile
	for _, root := range paths {
		info, err := os.Stat(root)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			files = append(files, listFile{path: root})
			continue
		}
		err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			rel, err := filepath.Rel(root, path)
			if err != nil || rel == "README.md" {
				return err
			}
			// Skipping a misnamed list would leave its tests out of CI unnoticed.
			if filepath.Ext(path) != ".txt" {
				return fmt.Errorf("%s: name a package's list <package>.txt", path)
			}
			dir := "./" + filepath.ToSlash(strings.TrimSuffix(rel, ".txt"))
			files = append(files, listFile{path: path, dir: dir})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return files, nil
}

// readLists parses each list and merges them; a test may be listed once
// across all of them.
func readLists(paths []string) ([]pin, error) {
	var pins []pin
	listedIn := map[pin]string{}
	files, err := listFiles(paths)
	if err != nil {
		return nil, err
	}
	for _, file := range files {
		path := file.path
		data, err := os.ReadFile(path) //nolint:gosec // paths come from the -list flags of the make target or the developer
		if err != nil {
			return nil, err
		}
		listed, err := parseList(string(data))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		for _, p := range listed {
			if file.dir != "" && p.dir != file.dir {
				return nil, fmt.Errorf("%s lists %s %s, but holds only the tests of %s", path, p.dir, p.test, file.dir)
			}
		}
		for _, p := range listed {
			if other, ok := listedIn[p]; ok {
				return nil, fmt.Errorf("%s %s is listed in both %s and %s", p.dir, p.test, other, path)
			}
			listedIn[p] = path
			pins = append(pins, p)
		}
	}
	return pins, nil
}

// parseList reads one "<package dir> <TestName>" pair per line, ignoring blank
// lines and # comments.
func parseList(data string) ([]pin, error) {
	var pins []pin
	for i, line := range strings.Split(data, "\n") {
		text, _, _ := strings.Cut(line, "#")
		fields := strings.Fields(text)
		if len(fields) == 0 {
			continue
		}
		if len(fields) != 2 || !strings.HasPrefix(fields[0], "./") || !testName.MatchString(fields[1]) {
			return nil, fmt.Errorf("line %d: want \"./<package dir> Test<Name>\", got %q", i+1, line)
		}
		p := pin{dir: strings.TrimSuffix(fields[0], "/"), test: fields[1]}
		if slices.Contains(pins, p) {
			return nil, fmt.Errorf("line %d: %s %s is listed twice", i+1, p.dir, p.test)
		}
		pins = append(pins, p)
	}
	if len(pins) == 0 {
		return nil, errors.New("lists no tests")
	}
	return pins, nil
}

// slowPinWeights spreads the longest-running tests across distinct shards and
// worker batches using greedy load balancing so no single worker stacks several
// slow tests serially on one core.
var slowPinWeights = map[string]int{
	"TestFullRestoreCarriesAppKeysOnlyOntoTheSameAccountDB":     24,
	"TestFullRestoreCarriesCredentialsOnlyOntoTheSameAccountDB": 22,
	"TestUserRestoreDB":                                   20,
	"TestFullRestoreOntoAnotherServerDB":                  16,
	"TestRestorePluginProvisioningDB":                     15,
	"TestNodeWritesReachEveryCredentialRegistryDB":        15,
	"TestBeforeUpgradeRetriesDB":                          11,
	"TestEncryptedS3RoundTripDB":                          7,
	"TestPreparedPartyActivationDB":                       7,
	"TestFullRestoreOntoTheSameServerDB":                  6,
	"TestFullRestoreLeavingOutCredentialsKeepsNoAppKeyDB": 6,
	"TestSelectiveRestoreDB":                              6,
	"TestOverlaySummariesReadWinnersFromRankIndexDB":      6,
	"TestRecentTVListNewestReadsRecentArrivalsOnly":       6,
	"TestBackupCommandsReadS3DB":                          5,
	"TestBeforeMigrateBackupOnAnOldSchemaDB":              4,
}

type pkgChunk struct {
	dir    string
	pins   []pin
	weight int
}

// Spread packages across runners after validating both complete lists. When
// apiv2-importing packages are present alongside others, the first apiv2Shards
// run those packages alone, so the rest never compile internal/apiv2.
// Remaining packages only split when a single package exceeds the per-shard
// target weight, avoiding redundant compilation of moderate packages across
// every runner.
func selectShard(pins []pin, shard string) ([]pin, error) {
	if shard == "all" {
		return pins, nil
	}
	number, count, err := parseShard(shard)
	if err != nil {
		return nil, err
	}
	var apiv2Pins, otherPins []pin
	for _, p := range pins {
		if isAPIV2Group(p.dir) {
			apiv2Pins = append(apiv2Pins, p)
		} else {
			otherPins = append(otherPins, p)
		}
	}
	dedicated := apiv2Shards(pins, count)
	var group []pin
	switch {
	case number <= dedicated:
		group = slices.DeleteFunc(apiv2Pins, func(p pin) bool { return apiv2Shard(p.dir, dedicated) != number-1 })
	case dedicated > 0:
		group = packShards(otherPins, count-dedicated)[number-dedicated-1]
	default:
		group = packShards(pins, count)[number-1]
	}
	if len(group) == 0 {
		return nil, fmt.Errorf("shard %s has no tests", shard)
	}
	return group, nil
}

func parseShard(shard string) (number, count int, err error) {
	if shard == "all" {
		return 1, 1, nil
	}
	part, total, _ := strings.Cut(shard, "/")
	number, errNumber := strconv.Atoi(part)
	count, errCount := strconv.Atoi(total)
	if errNumber != nil || errCount != nil || number < 1 || number > count {
		return 0, 0, fmt.Errorf("invalid shard %q: want all or index/total", shard)
	}
	return number, count, nil
}

func packShards(pins []pin, workerCount int) [][]pin {
	if workerCount <= 1 {
		return [][]pin{slices.Clone(pins)}
	}
	byDir := make(map[string][]pin)
	for _, p := range pins {
		byDir[p.dir] = append(byDir[p.dir], p)
	}
	dirs := packageDirs(pins, false)
	totalWeight := 0
	for _, dir := range dirs {
		totalWeight += packageWeight(dir, len(byDir[dir]))
	}
	avg := (totalWeight + workerCount - 1) / workerCount
	chunkTarget := max(avg, 78)

	var chunks []pkgChunk
	for _, dir := range dirs {
		pkgPins := byDir[dir]
		w := packageWeight(dir, len(pkgPins))
		n := 1
		if w > chunkTarget && len(pkgPins) >= 2 {
			n = min(workerCount, len(pkgPins), (w+chunkTarget-1)/chunkTarget)
		}
		parts := splitPinsBalanced(pkgPins, n)
		chunkW := max(1, (w+len(parts)-1)/len(parts))
		for _, part := range parts {
			chunks = append(chunks, pkgChunk{dir: dir, pins: part, weight: chunkW})
		}
	}
	slices.SortStableFunc(chunks, func(a, b pkgChunk) int {
		return cmp.Compare(b.weight, a.weight)
	})

	const pkgCompileWeight = 4
	loads := make([]int, workerCount)
	buckets := make([][]pin, workerCount)
	for _, ch := range chunks {
		best := 0
		for i := 1; i < workerCount; i++ {
			if loads[i] < loads[best] {
				best = i
			}
		}
		buckets[best] = append(buckets[best], ch.pins...)
		loads[best] += ch.weight + pkgCompileWeight
	}
	return buckets
}

func splitPinsBalanced(pins []pin, n int) [][]pin {
	if n <= 1 || len(pins) <= 1 {
		return [][]pin{slices.Clone(pins)}
	}
	if n > len(pins) {
		n = len(pins)
	}
	ordered := slices.Clone(pins)
	slices.SortStableFunc(ordered, func(a, b pin) int {
		return cmp.Compare(slowPinWeights[b.test], slowPinWeights[a.test])
	})
	loads := make([]int, n)
	parts := make([][]pin, n)
	for _, p := range ordered {
		w := slowPinWeights[p.test]
		if w == 0 {
			if p.dir == backupPackage {
				w = 2
			} else {
				w = 1
			}
		}
		best := 0
		for i := 1; i < n; i++ {
			if loads[i] < loads[best] {
				best = i
			}
		}
		parts[best] = append(parts[best], p)
		loads[best] += w
	}
	return parts
}

func packageDirs(pins []pin, shared bool) []string {
	var dirs []string
	pinCounts := make(map[string]int)
	for _, p := range pins {
		if pinCounts[p.dir] == 0 {
			dirs = append(dirs, p.dir)
		}
		pinCounts[p.dir]++
	}
	// Give slower packages and packages with many pins an early slot on their
	// isolated databases. A caller using a shared database keeps manifest order.
	if !shared {
		slices.SortStableFunc(dirs, func(a, b string) int {
			if c := cmp.Compare(packageWeight(b, pinCounts[b]), packageWeight(a, pinCounts[a])); c != 0 {
				return c
			}
			return cmp.Compare(pinCounts[b], pinCounts[a])
		})
	}
	return dirs
}

// goTestArgs runs exactly the pinned tests, uncached: the test cache cannot
// see the database the results depend on.
func goTestArgs(pins []pin, shared bool) []string {
	var names []string
	for _, p := range pins {
		if !slices.Contains(names, p.test) {
			names = append(names, p.test)
		}
	}
	dirs := packageDirs(pins, shared)
	return append([]string{"test", "-count=1", "-json", "-run", "^(" + strings.Join(names, "|") + ")$"}, dirs...)
}

// testEvent is the part of a go test -json event this command reads.
type testEvent struct {
	Action     string
	Package    string
	ImportPath string
	Test       string
	Output     string
	Elapsed    float64
}

type testKey struct{ pkg, test string }

type testResult struct {
	action  string // pass, fail or skip; empty until the test ends
	elapsed float64
	output  []string
}

func (r *testResult) passed() bool {
	return r != nil && r.action == "pass"
}

func (r *testResult) status() string {
	switch {
	case r == nil:
		return "MISSING"
	case r.action == "":
		return "UNFINISHED"
	}
	return strings.ToUpper(r.action)
}

type results struct {
	tests          map[testKey]*testResult
	order          []testKey
	failedPackages map[string]bool
	failedPkgOrder []string
}

// readEvents records the outcome and output of every test in a go test -json
// stream. Package-level output (build errors, ok and FAIL lines) and lines
// that are not events go straight to passthrough.
func readEvents(r io.Reader, passthrough func(string)) (*results, error) {
	res := &results{
		tests:          map[testKey]*testResult{},
		failedPackages: map[string]bool{},
	}
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		var ev testEvent
		if err := json.Unmarshal(scanner.Bytes(), &ev); err != nil || ev.Action == "" {
			passthrough(scanner.Text() + "\n")
			continue
		}
		if ev.Test == "" {
			if ev.Action == "fail" || ev.Action == "build-fail" {
				pkg := ev.Package
				if pkg == "" {
					pkg = ev.ImportPath
				}
				if pkg != "" && !res.failedPackages[pkg] {
					res.failedPackages[pkg] = true
					res.failedPkgOrder = append(res.failedPkgOrder, pkg)
				}
			}
			passthrough(ev.Output)
			continue
		}
		key := testKey{ev.Package, ev.Test}
		result := res.tests[key]
		if result == nil {
			result = &testResult{}
			res.tests[key] = result
			res.order = append(res.order, key)
		}
		switch ev.Action {
		case "output":
			result.output = append(result.output, ev.Output)
		case "pass", "fail", "skip":
			result.action = ev.Action
			result.elapsed = ev.Elapsed
		}
	}
	return res, scanner.Err()
}

// check reports the status of every pin and the output of every test that
// did not pass, and returns the problems: each pin that did not pass, each
// other test (a subtest, or another test the name pattern matched) that
// skipped or failed, and any package that failed outside a recorded test
// (such as a build error, clone failure in -exec, or TestMain crash). A
// skipped subtest leaves its parent passing, which is why those count on
// their own.
func (res *results) check(pins []pin, module string) (string, []string) {
	var report strings.Builder
	var problems []string
	pinned := map[testKey]bool{}
	report.WriteString("\n")
	for _, p := range pins {
		key := testKey{module + "/" + strings.TrimPrefix(p.dir, "./"), p.test}
		pinned[key] = true
		result := res.tests[key]
		if result.passed() {
			fmt.Fprintf(&report, "PASS       %s %s (%.2fs)\n", p.dir, p.test, result.elapsed)
			continue
		}
		problems = append(problems, fmt.Sprintf("%s %s %s", result.status(), p.dir, p.test))
		fmt.Fprintf(&report, "%-10s %s %s\n", result.status(), p.dir, p.test)
	}
	pkgHasNonPassingTest := map[string]bool{}
	for _, key := range res.order {
		result := res.tests[key]
		if result.passed() {
			continue
		}
		pkgHasNonPassingTest[key.pkg] = true
		if !pinned[key] {
			problems = append(problems, fmt.Sprintf("%s %s %s", result.status(), key.pkg, key.test))
		}
		fmt.Fprintf(&report, "\n--- %s %s %s\n%s", result.status(), key.pkg, key.test, strings.Join(result.output, ""))
	}
	for _, pkg := range res.failedPkgOrder {
		if !pkgHasNonPassingTest[pkg] {
			problems = append(problems, fmt.Sprintf("FAIL %s (package failed outside tests)", pkg))
		}
	}
	return report.String(), problems
}
