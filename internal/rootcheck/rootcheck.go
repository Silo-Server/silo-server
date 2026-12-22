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
	return probePath(path, func() {})
}

// probePath is Probe with a hook that runs once stat has found a directory,
// before the directory is opened and listed.
func probePath(path string, statAnswered func()) Result {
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
	return res
}

type probeCall struct {
	done chan struct{}
	// statAnswered is closed once stat has found a directory and the probe
	// is opening and listing it.
	statAnswered chan struct{}
	result       Result
}

type probeCoordinator struct {
	mu       sync.Mutex
	inFlight map[string]*probeCall
}

func newProbeCoordinator() *probeCoordinator {
	return &probeCoordinator{inFlight: make(map[string]*probeCall)}
}

var sharedProbes = newProbeCoordinator()

// ProbeWithTimeout runs Probe but gives up once timeout elapses or ctx is
// done, reporting the root unreachable with ErrCodeTimeout. Concurrent calls
// for the same path share one underlying syscall so a wedged mount cannot
// accumulate one blocked goroutine per scan or mount check.
func ProbeWithTimeout(ctx context.Context, path string, timeout time.Duration) Result {
	return sharedProbes.probe(ctx, path, timeout, timeout, probePath)
}

func (c *probeCoordinator) probe(
	ctx context.Context,
	path string,
	timeout time.Duration,
	listTimeout time.Duration,
	probe func(path string, statAnswered func()) Result,
) Result {
	if timeout <= 0 {
		timeout = DefaultProbeTimeout
	}
	c.mu.Lock()
	call := c.inFlight[path]
	if call == nil {
		call = &probeCall{done: make(chan struct{}), statAnswered: make(chan struct{})}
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

	return awaitProbe(ctx, timeout, listTimeout, call)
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
	return sharedProbes.probe(ctx, path, DefaultProbeTimeout, DefaultListTimeout, probePath)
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
func awaitProbe(ctx context.Context, timeout, listTimeout time.Duration, call *probeCall) Result {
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
		return timeoutResult()
	case <-timer.C:
	}

	select {
	case <-call.statAnswered:
	default:
		return timeoutResult()
	}
	if listTimeout <= timeout {
		return listTimeoutResult()
	}
	timer.Reset(listTimeout - timeout)
	select {
	case <-call.done:
		return call.result
	case <-ctxDone:
	case <-timer.C:
	}
	return listTimeoutResult()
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
