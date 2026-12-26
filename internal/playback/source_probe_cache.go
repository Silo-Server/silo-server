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
	mu       sync.Mutex
	results  map[string]bool
	order    []string
	inflight map[string]*sourceProbeCall
}

// sourceProbeCall is one in-flight probe that concurrent callers for the same
// source share instead of each spawning their own ffmpeg.
type sourceProbeCall struct {
	done chan struct{}
	ok   bool
}

// ask answers for key, calling run if no answer is cached. It fails open: a
// run that is not conclusive answers true and is not cached, because a probe
// that timed out on a cold mount says nothing about the file. Other callers
// wait for run to return, so it must not write to a log, which can block.
func (c *sourceProbeCache) ask(ctx context.Context, key string, run func(context.Context) (ok, conclusive bool)) bool {
	c.mu.Lock()
	if ok, cached := c.results[key]; cached {
		c.mu.Unlock()
		return ok
	}
	if call, running := c.inflight[key]; running {
		c.mu.Unlock()
		select {
		case <-call.done:
			return call.ok
		case <-ctx.Done():
			return true
		}
	}
	if c.results == nil {
		c.results, c.inflight = make(map[string]bool), make(map[string]*sourceProbeCall)
	}
	call := &sourceProbeCall{done: make(chan struct{}), ok: true}
	c.inflight[key] = call
	c.mu.Unlock()

	// Detached from the caller: the leader is probing on behalf of every
	// follower queued behind it, so its own client giving up must not turn a
	// verdict the others are waiting on into an inconclusive fail-open. A
	// verdict reached after the leader has left is still worth caching for the
	// next start. run bounds itself with a timeout.
	ok, conclusive := run(context.WithoutCancel(ctx))
	call.ok = ok || !conclusive

	c.mu.Lock()
	delete(c.inflight, key)
	if conclusive {
		c.rememberLocked(key, call.ok)
	}
	c.mu.Unlock()
	close(call.done)
	return call.ok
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
		c.results, c.inflight = make(map[string]bool), make(map[string]*sourceProbeCall)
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
// different set of files. It reports false for a file that cannot be stat'd.
func sourceProbeKey(ctx context.Context, bin, inputPath string) (string, bool) {
	info, err := fspath.StatContext(ctx, inputPath)
	if err != nil {
		return "", false
	}
	revision, _, ok := fspath.FileRevision(nil, info)
	if !ok && !fspath.IsRelayed(inputPath) { // a relay URL serves one revision only
		// Windows needs an open file for it.
		if revision, err = fspath.CurrentFileRevision(ctx, inputPath); err != nil {
			return "", false
		}
	}
	return strings.Join([]string{
		bin,
		inputPath,
		strconv.FormatInt(info.Size(), 10),
		strconv.FormatInt(info.ModTime().UnixNano(), 10),
		revision, // empty on a platform without one
	}, "|"), true
}
