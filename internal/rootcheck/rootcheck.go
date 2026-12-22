// Package rootcheck probes library root paths for reachability: a root is
// reachable when it exists, is a directory, and can be listed. It is shared
// by the scanner's dead-root protection and the admin mount-check endpoint so
// both agree on what "unreachable" means.
package rootcheck

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

// Error codes reported by Probe. They are part of the admin mount-check API
// response contract.
const (
	ErrCodeNotFound         = "not_found"
	ErrCodePermissionDenied = "permission_denied"
	ErrCodeNotDirectory     = "not_directory"
	ErrCodeReadFailed       = "read_failed"
	ErrCodeStatFailed       = "stat_failed"
	ErrCodeTimeout          = "probe_timeout"
)

// DefaultProbeTimeout bounds how long a single probe may block. A dead mount
// usually errors within milliseconds, but a hung network filesystem
// (hard-mounted NFS, wedged SMB/FUSE) blocks stat/readdir indefinitely —
// probes run on scan and request hot paths, so a hung mount must degrade
// into "unreachable" rather than stall the caller.
const DefaultProbeTimeout = 5 * time.Second

// DefaultListTimeout bounds how long a library-root probe waits for the
// directory listing once stat has answered for a directory. A filesystem
// that answered stat is responding, but some shares list a large directory
// slowly: Docker Desktop's file sharing on macOS has taken around ten seconds
// to list a movie library's root, and longer while a scan of every library
// reads the same share. Calling such a root unreachable takes a working
// library offline, so root checks give the listing this longer bound. A
// mount that does not answer stat at all still times out after
// DefaultProbeTimeout.
const DefaultListTimeout = 30 * time.Second

// DefaultProbeConcurrency bounds the number of distinct roots started by one
// batch. Repeated probes for the same path are also coalesced process-wide.
const DefaultProbeConcurrency = 8

// Result describes the outcome of probing a single root path.
type Result struct {
	Reachable bool
	// Empty is set for a reachable directory with zero entries. A completely
	// empty root is the on-disk signature of a lost mount (the mountpoint
	// directory remains, its contents vanished with the mount), which a
	// reachability check alone cannot detect.
	Empty        bool
	ErrorCode    string // empty when Reachable
	ErrorMessage string // empty when Reachable
}

// Probe checks that path exists, is a directory, and can be listed. path is
// fspath-encoded.
func Probe(path string) Result {
	return probeDirectory(path, func() {}).result
}

// directorySample is a probed directory's result with the stat it came from.
type directorySample struct {
	result Result
	info   os.FileInfo
}

// probeDirectory is Probe with a hook that runs once stat has found a
// directory, before the directory is opened and listed.
func probeDirectory(path string, statAnswered func()) directorySample {
	res := Result{Reachable: true}
	info, err := fspath.Stat(path)
	switch {
	case err != nil:
		res.Reachable = false
		res.ErrorCode, res.ErrorMessage = classify(err, false)
	case !info.IsDir():
		res.Reachable = false
		res.ErrorCode, res.ErrorMessage = ErrCodeNotDirectory, "Path is not a directory"
	default:
		statAnswered()
		dir, err := fspath.Open(path)
		if err == nil {
			_, err = dir.Readdirnames(1)
			_ = dir.Close()
		}
		if errors.Is(err, io.EOF) {
			res.Empty = true
		} else if err != nil {
			res.Reachable = false
			res.ErrorCode, res.ErrorMessage = classify(err, true)
		}
	}
	return directorySample{result: res, info: info}
}

type probeCall[T any] struct {
	done chan struct{}
	// statAnswered is closed once stat has found a directory and the probe
	// is opening and listing it.
	statAnswered chan struct{}
	result       T
}

type probeCoordinator[T any] struct {
	mu       sync.Mutex
	inFlight map[string]*probeCall[T]
}

func newProbeCoordinator[T any]() *probeCoordinator[T] {
	return &probeCoordinator[T]{inFlight: make(map[string]*probeCall[T])}
}

var sharedProbes = newProbeCoordinator[directorySample]()

// ProbeWithTimeout runs Probe but gives up once timeout elapses or ctx is
// done, reporting the root unreachable with ErrCodeTimeout. Concurrent calls
// for the same path share one underlying syscall so a wedged mount cannot
// accumulate one blocked goroutine per scan or mount check.
func ProbeWithTimeout(ctx context.Context, path string, timeout time.Duration) Result {
	return probeDirectoryWithTimeout(ctx, path, timeout, timeout).result
}

func probeDirectoryWithTimeout(ctx context.Context, path string, timeout, listTimeout time.Duration) directorySample {
	return sharedProbes.probe(ctx, path, timeout, listTimeout, probeDirectory,
		func(res Result) directorySample { return directorySample{result: res} })
}

type fileAncestor struct {
	path string
	info os.FileInfo
}

var fileAncestorProbes = newProbeCoordinator[fileAncestor]()

// DirectoryProbeCache shares directory listing results for one scan. Like
// ProbeRoot, it gives a directory that answers stat DefaultListTimeout to
// list, so a slow share does not count as unreachable.
// The zero value is ready to use. All callers share the scan context.
type DirectoryProbeCache struct {
	mu      sync.Mutex
	results map[string]*directoryProbe
}

type directoryProbe struct{ get func() directorySample }

func (c *DirectoryProbeCache) Probe(ctx context.Context, path string) Result {
	return c.probe(ctx, path, nil).result
}

func (c *DirectoryProbeCache) probe(ctx context.Context, path string, observed os.FileInfo) directorySample {
	c.mu.Lock()
	if c.results == nil {
		c.results = make(map[string]*directoryProbe)
	}
	cached := c.results[path]
	if cached == nil {
		cached = &directoryProbe{get: sync.OnceValue(func() directorySample {
			return probeDirectoryWithTimeout(ctx, path, DefaultProbeTimeout, DefaultListTimeout)
		})}
		c.results[path] = cached
	}
	c.mu.Unlock()

	sample := cached.get()
	// A move probe has a fresh Lstat from walking the missing path. An
	// unmounted directory can have a different identity at the same path.
	stale := observed != nil && sample.info != nil &&
		(!os.SameFile(observed, sample.info) || !observed.ModTime().Equal(sample.info.ModTime()))
	if stale || !sample.result.Reachable {
		c.mu.Lock()
		if c.results[path] == cached {
			delete(c.results, path)
		}
		c.mu.Unlock()
	}
	if stale {
		return probeDirectoryWithTimeout(ctx, path, DefaultProbeTimeout, DefaultListTimeout)
	}
	return sample
}

// FileAbsence checks that the old path is missing beneath a listable
// directory within root. If an ancestor below root is empty, its file info
// is returned so the caller can use its mtime to rule out a lost mount.
// An empty root or an empty or dangling symlink target is inconclusive.
func (c *DirectoryProbeCache) FileAbsence(ctx context.Context, path, root string) (missing bool, emptyAncestor os.FileInfo) {
	ancestor := fileAncestorProbes.probe(ctx, path, DefaultProbeTimeout, DefaultProbeTimeout,
		func(path string, _ func()) fileAncestor { return nearestFileAncestor(path) },
		func(Result) fileAncestor { return fileAncestor{} })
	if ancestor.path == "" {
		return false, nil
	}
	rel, err := filepath.Rel(root, ancestor.path)
	if err != nil || !filepath.IsLocal(rel) {
		return false, nil
	}
	symlink := ancestor.info.Mode()&os.ModeSymlink != 0
	var dir directorySample
	if symlink {
		// The symlink's identity says nothing about its target.
		dir = probeDirectoryWithTimeout(ctx, ancestor.path, DefaultProbeTimeout, DefaultListTimeout)
	} else {
		dir = c.probe(ctx, ancestor.path, ancestor.info)
	}
	if !dir.result.Reachable || (dir.result.Empty && (rel == "." || symlink || dir.info == nil)) {
		return false, nil
	}
	if dir.result.Empty {
		return true, dir.info
	}
	return true, nil
}

func nearestFileAncestor(path string) fileAncestor {
	for current := path; ; current = filepath.Dir(current) {
		info, err := fspath.Lstat(current)
		if err == nil {
			if current == path {
				return fileAncestor{}
			}
			return fileAncestor{path: current, info: info}
		}
		if !errors.Is(err, os.ErrNotExist) || current == filepath.Dir(current) {
			return fileAncestor{}
		}
	}
}

func (c *probeCoordinator[T]) probe(
	ctx context.Context,
	path string,
	timeout time.Duration,
	listTimeout time.Duration,
	probe func(path string, statAnswered func()) T,
	onTimeout func(Result) T,
) T {
	if timeout <= 0 {
		timeout = DefaultProbeTimeout
	}
	c.mu.Lock()
	call := c.inFlight[path]
	if call == nil {
		call = &probeCall[T]{done: make(chan struct{}), statAnswered: make(chan struct{})}
		c.inFlight[path] = call
		go func() {
			call.result = probe(path, sync.OnceFunc(func() { close(call.statAnswered) }))
			// Forget the call before anyone sees it finish, so a caller that
			// probes again starts a new one.
			c.mu.Lock()
			delete(c.inFlight, path)
			c.mu.Unlock()
			close(call.done)
		}()
	}
	c.mu.Unlock()

	return awaitProbe(ctx, timeout, listTimeout, call, onTimeout)
}

// ProbeManyWithTimeout probes paths concurrently while preserving input order.
func ProbeManyWithTimeout(ctx context.Context, paths []string, timeout time.Duration) []Result {
	return probeMany(ctx, paths, timeout, DefaultProbeConcurrency, ProbeWithTimeout)
}

// ProbeRoot probes one library root. A root whose stat has not answered
// within DefaultProbeTimeout times out then; one whose stat found a directory
// gets DefaultListTimeout in all for the listing, so a share that lists
// slowly is not reported unreachable.
func ProbeRoot(ctx context.Context, path string) Result {
	return probeDirectoryWithTimeout(ctx, path, DefaultProbeTimeout, DefaultListTimeout).result
}

// ProbeRoots runs ProbeRoot on library roots concurrently while preserving
// input order.
func ProbeRoots(ctx context.Context, paths []string) []Result {
	return probeMany(ctx, paths, DefaultProbeTimeout, DefaultProbeConcurrency,
		func(ctx context.Context, path string, _ time.Duration) Result {
			return ProbeRoot(ctx, path)
		})
}

func probeMany(
	ctx context.Context,
	paths []string,
	timeout time.Duration,
	limit int,
	probe func(context.Context, string, time.Duration) Result,
) []Result {
	results := make([]Result, len(paths))
	if len(paths) == 0 {
		return results
	}
	if limit <= 0 || limit > len(paths) {
		limit = len(paths)
	}
	jobs := make(chan int)
	var workers sync.WaitGroup
	workers.Add(limit)
	for range limit {
		go func() {
			defer workers.Done()
			for i := range jobs {
				// Once the caller has given up, report the rest as timed
				// out without starting more filesystem calls.
				if ctx != nil && ctx.Err() != nil {
					results[i] = notProbedResult()
					continue
				}
				results[i] = probe(ctx, paths[i], timeout)
			}
		}()
	}
	for i := range paths {
		jobs <- i
	}
	close(jobs)
	workers.Wait()
	return results
}

// awaitProbe waits up to timeout for call to finish. When stat has answered
// for a directory by then and listTimeout is longer, it keeps waiting for the
// listing until listTimeout has passed in all.
func awaitProbe[T any](ctx context.Context, timeout, listTimeout time.Duration, call *probeCall[T], onTimeout func(Result) T) T {
	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-call.done:
		return call.result
	case <-ctxDone:
		return onTimeout(timeoutResult())
	case <-timer.C:
	}

	select {
	case <-call.statAnswered:
	default:
		return onTimeout(timeoutResult())
	}
	if listTimeout <= timeout {
		return onTimeout(listTimeoutResult())
	}
	timer.Reset(listTimeout - timeout)
	select {
	case <-call.done:
		return call.result
	case <-ctxDone:
	case <-timer.C:
	}
	return onTimeout(listTimeoutResult())
}

func timeoutResult() Result {
	return Result{
		Reachable:    false,
		ErrorCode:    ErrCodeTimeout,
		ErrorMessage: "Probe timed out; filesystem is not responding",
	}
}

func notProbedResult() Result {
	return Result{
		Reachable:    false,
		ErrorCode:    ErrCodeTimeout,
		ErrorMessage: "Check ran out of time before probing this root",
	}
}

func listTimeoutResult() Result {
	return Result{
		Reachable:    false,
		ErrorCode:    ErrCodeTimeout,
		ErrorMessage: "Probe timed out listing the directory; filesystem is responding too slowly",
	}
}

func classify(err error, isRead bool) (string, string) {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return ErrCodeNotFound, "Path does not exist"
	case errors.Is(err, os.ErrPermission):
		return ErrCodePermissionDenied, "Permission denied"
	case isRead:
		return ErrCodeReadFailed, "Failed to read directory"
	default:
		return ErrCodeStatFailed, "Failed to stat path"
	}
}
