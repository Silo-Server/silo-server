package playback

import (
	"context"
	"strconv"
	"strings"
	"sync"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

// Bounded like the letterbox cache, so a long-lived server with a large
// library cannot accumulate an entry per file forever.
const maxSourceProbeEntries = 4096

// sourceProbeCache remembers a yes/no answer FFmpeg gave about a source file,
// and lets concurrent callers share one running probe. The zero value is
// ready to use.
type sourceProbeCache struct {
	// endAbandoned stops a probe once no caller waits for it. Otherwise it runs
	// on, for the next start.
	endAbandoned bool

	mu       sync.Mutex
	results  map[string]bool
	order    []string
	inflight map[string]*sourceProbeCall
}

// sourceProbeCall is one in-flight probe that concurrent callers for the same
// source share instead of each spawning their own ffmpeg.
type sourceProbeCall struct {
	done    chan struct{}
	ok      bool
	callers int // still waiting
	cancel  context.CancelFunc
}

// ask answers for key, calling run if no answer is cached. It fails open: a
// run that is not conclusive answers true and is not cached, because a probe
// that timed out on a cold mount says nothing about the file. The callers wait
// for run to return, so it must not write to a log, which can block. The report
// it returns can: that is called once they have the answer.
func (c *sourceProbeCache) ask(ctx context.Context, key string, run func(context.Context) (ok, conclusive bool, report func())) bool {
	c.mu.Lock()
	if ok, cached := c.results[key]; cached {
		c.mu.Unlock()
		return ok
	}
	call, running := c.inflight[key]
	if !running {
		if c.results == nil {
			c.results = make(map[string]bool)
		}
		if c.inflight == nil {
			c.inflight = make(map[string]*sourceProbeCall)
		}
		// Detached from the caller: the probe runs on behalf of every caller
		// that joins it, so the first one's client giving up must not turn a
		// verdict the others are waiting on into an inconclusive fail-open. run
		// bounds itself with a timeout.
		probeCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		call = &sourceProbeCall{done: make(chan struct{}), ok: true, cancel: cancel}
		c.inflight[key] = call
		go c.probe(probeCtx, key, call, run)
	}
	call.callers++
	c.mu.Unlock()

	select {
	case <-call.done:
		return call.ok
	case <-ctx.Done():
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if call.callers--; call.callers == 0 && c.endAbandoned {
		call.cancel()
		c.forgetCallLocked(key, call) // a later caller needs a probe that runs
	}
	return true
}

func (c *sourceProbeCache) probe(ctx context.Context, key string, call *sourceProbeCall, run func(context.Context) (ok, conclusive bool, report func())) {
	defer call.cancel()
	ok, conclusive, report := run(ctx)
	call.ok = ok || !conclusive

	c.mu.Lock()
	c.forgetCallLocked(key, call)
	if conclusive {
		c.rememberLocked(key, call.ok)
	}
	c.mu.Unlock()
	close(call.done)
	report()
}

// forgetCallLocked ends the sharing of call, unless another one took its place.
func (c *sourceProbeCache) forgetCallLocked(key string, call *sourceProbeCall) {
	if c.inflight[key] == call {
		delete(c.inflight, key)
	}
}

// known returns the cached answer for key, if there is one.
func (c *sourceProbeCache) known(key string) (ok, cached bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ok, cached = c.results[key]
	return ok, cached
}

// remember stores an answer reached outside ask.
func (c *sourceProbeCache) remember(key string, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rememberLocked(key, ok)
}

func (c *sourceProbeCache) rememberLocked(key string, ok bool) {
	if c.results == nil {
		c.results = make(map[string]bool)
	}
	if _, exists := c.results[key]; !exists {
		c.order = append(c.order, key)
	}
	c.results[key] = ok
	// Oldest first. A wrong eviction costs one extra probe of a file
	// nobody has played in a long time.
	for len(c.order) > maxSourceProbeEntries {
		delete(c.results, c.order[0])
		c.order = c.order[1:]
	}
}

// sourceProbeKey identifies a probe result. Keyed on the file's revision as
// well as its path so a file replaced in place is re-probed rather than
// inheriting the old verdict, even when a copy kept the size and modification
// time, and on the binary because a different ffmpeg build can read a
// different set of files. The error is that of a file that cannot be stat'd.
func sourceProbeKey(ctx context.Context, bin, inputPath string) (string, error) {
	info, err := fspath.StatContext(ctx, inputPath)
	if err != nil {
		return "", err
	}
	revision, _, ok := fspath.FileRevision(nil, info)
	if !ok && !fspath.IsRelayed(inputPath) { // a relay URL serves one revision only
		// Windows needs an open file for it.
		if revision, err = fspath.CurrentFileRevision(ctx, inputPath); err != nil {
			return "", err
		}
	}
	return strings.Join([]string{
		bin,
		inputPath,
		strconv.FormatInt(info.Size(), 10),
		strconv.FormatInt(info.ModTime().UnixNano(), 10),
		revision, // empty on a platform without one
	}, "|"), nil
}
