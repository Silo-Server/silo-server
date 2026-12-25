package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

// With -unit, a shard also runs its packages' tests without a database, as
// make test-go does. A package's unit and database tests then share one
// compiled binary, and compiling is most of what a CI shard does.

// testPackage is a package directory and its number of test files. One without
// tests still counts: go test builds and vets it.
type testPackage struct {
	dir   string
	files int
	// startsTools marks a package whose tests start go, git or node. Go's test
	// cache cannot see the files a child process reads, so it always reruns.
	startsTools bool
}

var startsTools = regexp.MustCompile(`(exec\.Command(Context)?\(([^,\n]+, )?"(go|git|node)"|LookPath\("(go|git|node)"\))`)

func listPackages(ctx context.Context, module string) ([]testPackage, error) {
	cmd := exec.CommandContext(ctx, "go", "list", "-f",
		`{{.ImportPath}}{{range .TestGoFiles}} {{.}}{{end}}{{range .XTestGoFiles}} {{.}}{{end}}`, "./...")
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %w", err)
	}
	var packages []testPackage
	for line := range strings.Lines(string(out)) {
		fields := strings.Fields(line)
		p := testPackage{dir: "." + strings.TrimPrefix(fields[0], module), files: len(fields) - 1}
		for _, name := range fields[1:] {
			src, err := os.ReadFile(p.dir + "/" + name) //nolint:gosec // go list names the repository's own test files
			if err != nil {
				return nil, err
			}
			if startsTools.Match(src) {
				p.startsTools = true
				break
			}
		}
		packages = append(packages, p)
	}
	return packages, nil
}

// shardPackages returns the packages without listed database tests that belong
// to the shard: the internal/apiv2 group on the first shards, and the others
// spread over the remaining shards by their number of test files.
func shardPackages(packages []testPackage, pins []pin, shard string) ([]testPackage, error) {
	number, count, err := parseShard(shard)
	if err != nil {
		return nil, err
	}
	listed := make(map[string]bool)
	for _, p := range pins {
		listed[p.dir] = true
	}
	rest := slices.DeleteFunc(slices.Clone(packages), func(p testPackage) bool { return listed[p.dir] })
	slices.SortStableFunc(rest, func(a, b testPackage) int { return cmp.Compare(b.files, a.files) })
	first := apiv2Shards(pins, count)
	loads := make([]int, count)
	var mine []testPackage
	for _, p := range rest {
		target := first
		for i := first + 1; i < count; i++ {
			if loads[i] < loads[target] {
				target = i
			}
		}
		if first > 0 && isAPIV2Group(p.dir) {
			target = apiv2Shard(p.dir, first)
		}
		loads[target] += p.files + 1
		if target == number-1 {
			mine = append(mine, p)
		}
	}
	return mine, nil
}

// unitTests runs the tests that need no database.
type unitTests struct {
	packages []testPackage
	// deferred packages run beside the database tests, once the first packages
	// with database tests are compiled.
	deferred []testPackage
	// background receives the result of the deferred packages, and is nil until
	// they start.
	background chan error
	failed     atomic.Bool
}

// runUnlisted tests the shard's packages that have no listed database test. It
// defers those that import internal/apiv2, so the packages with database tests
// compile first and those tests start sooner.
func (u *unitTests) runUnlisted(ctx context.Context, module string, pins []pin, shard string) error {
	packages, err := listPackages(ctx, module)
	if err != nil {
		return err
	}
	u.packages = packages
	unlisted, err := shardPackages(packages, pins, shard)
	if err != nil {
		return err
	}
	var cached, uncached []testPackage
	for _, p := range unlisted {
		switch {
		case isAPIV2Group(p.dir):
			u.deferred = append(u.deferred, p)
		case p.startsTools:
			uncached = append(uncached, p)
		default:
			cached = append(cached, p)
		}
	}
	return errors.Join(u.run(ctx, cached), u.run(ctx, uncached, "-count=1"))
}

// compile is a compileFunc that also tests the packages it compiles. It reruns
// cached results: the binaries have to be linked either way.
func (u *unitTests) compile(ctx context.Context, binDir string, dirs []string) error {
	packages := slices.DeleteFunc(slices.Clone(u.packages), func(p testPackage) bool { return !slices.Contains(dirs, p.dir) })
	if err := u.run(ctx, packages, "-count=1", "-ldflags=-s -w", "-o", binDir+string(os.PathSeparator)); err != nil {
		return err
	}
	if len(u.deferred) > 0 {
		deferred, background := u.deferred, make(chan error, 1)
		u.deferred, u.background = nil, background
		go func() { background <- u.run(ctx, deferred, "-count=1", "-ldflags=-s -w") }()
	}
	return nil
}

// wait returns once the deferred packages have finished.
func (u *unitTests) wait() error {
	if u.background == nil {
		return nil
	}
	return <-u.background
}

func (u *unitTests) run(ctx context.Context, packages []testPackage, flags ...string) error {
	if len(packages) == 0 {
		return nil
	}
	args := append([]string{"test"}, flags...)
	for _, p := range packages {
		args = append(args, p.dir)
	}
	cmd := exec.CommandContext(ctx, "go", args...) //nolint:gosec // fixed go executable testing repository packages, no shell
	cmd.Env = withoutDatabase(os.Environ())
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	configureProcessGroup(cmd)
	cmd.WaitDelay = 5 * time.Second
	err := cmd.Run()
	if ctx.Err() != nil {
		killProcessGroup(cmd)
		return ctx.Err()
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() >= 0 {
		u.failed.Store(true)
		return nil
	}
	return err
}

func withoutDatabase(env []string) []string {
	return slices.DeleteFunc(slices.Clone(env), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return slices.Contains(databaseURLEnvs, name)
	})
}
