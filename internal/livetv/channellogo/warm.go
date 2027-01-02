package channellogo

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"
	"time"
)

// Warming: the server fetches the logos of the channels viewers can see
// before anyone asks, so a guide that opens cold finds them stored. It runs
// at start and after each refresh of a source or guide source, through the
// fetcher and its limits, behind every viewer: a fetch nobody waits for
// takes at most half of each limit (fetcher.dispatch), and warming has room
// of its own in the queue, so it never takes a viewer's.
//
// Each server warms its own cache: a refresh on one server is seen by every
// server's warmer, through the stamps in the database.
const (
	// warmCheck is how often the warmer reads the stamps of the sources and
	// guide sources: a refresh is warmed within about this long.
	warmCheck = time.Minute
	// warmStep is how many fetches warming queues at a time; it waits for
	// them before the next. It is warming's whole room in the fetcher's
	// queue.
	warmStep = 16
	// warmRead is how many channels warming reads at once, what they name
	// and what of it is stored: a pass over a source whose logos are stored
	// costs two reads a warmRead channels.
	warmRead = 256
)

// WarmReader answers what warming needs (Store).
type WarmReader interface {
	// WarmStamps answers a stamp for each source and guide source that is
	// turned on, keyed "source:<id>" or "guide:<id>". A stamp changes when
	// the source is refreshed or its settings change.
	WarmStamps(ctx context.Context) (map[string]string, error)
	// WarmChannels answers the channels whose logos a refresh of key may
	// have changed, those a viewer can see, in about the order a guide
	// lists them.
	WarmChannels(ctx context.Context, key string) ([]string, error)
}

// warmer is the loop that warms one service's cache.
type warmer struct {
	s      *Service
	reader WarmReader
	every  time.Duration
	wake   chan struct{}

	// The loop's own state, touched by its goroutine alone: the stamp each
	// key was last warmed under, the keys with channels left to warm in
	// the order their changes were seen, and those channels.
	seen    map[string]string
	order   []string
	left    map[string][]string
	polled  time.Time
	fetched map[string]int
	stopped bool
	// cur is the batch being warmed.
	cur *warmBatch
	// lease is held while this server warms for the deployment, with a
	// shared store.
	lease HeldLease
}

func newWarmer(s *Service, reader WarmReader, every time.Duration) *warmer {
	if every <= 0 {
		every = warmCheck
	}
	return &warmer{s: s, reader: reader, every: every, wake: make(chan struct{}, 1),
		seen: map[string]string{}, left: map[string][]string{}, fetched: map[string]int{}}
}

// nudge has the loop read the switch and the stamps at once.
func (w *warmer) nudge() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// run warms until ctx ends. With a shared store every server reads the
// stamps, but only one warms at a time: the one holding the lease, which it
// takes when it has warming to do and gives up when it has none. One that
// finds the lease held keeps what it has to warm and tries again each
// check; what the holder stored meanwhile it passes over.
func (w *warmer) run(ctx context.Context) {
	defer w.release(ctx)
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		if w.hasWork() && w.s.live() && w.leading(ctx) {
			if time.Since(w.polled) >= w.every {
				// What it finds may leave nothing to warm: look again.
				w.poll(ctx)
				continue
			}
			if !w.step(ctx) {
				return
			}
			continue
		}
		// Nothing to warm here now: no lease is held while idle.
		w.release(ctx)
		select {
		case <-ctx.Done():
			return
		case <-w.wake:
		case <-timer.C:
		}
		w.poll(ctx)
		timer.Reset(w.every)
	}
}

// leading reports whether this server warms: always without a shared
// store, else while it holds the lease, which it tries for here.
func (w *warmer) leading(ctx context.Context) bool {
	if w.s.shared == nil || w.lease != nil {
		return true
	}
	held, ok, err := w.s.shared.Lease.TryAcquire(ctx, "warm:"+w.s.shared.kind)
	if err != nil || !ok {
		return false
	}
	w.lease = held
	return true
}

// release gives the lease up: when this server has nothing to warm, when
// the lease was lost, and at shutdown.
func (w *warmer) release(ctx context.Context) {
	if w.lease == nil {
		return
	}
	_ = w.lease.Release(context.WithoutCancel(ctx))
	w.lease = nil
}

// reset forgets every stamp: live channels were turned off, and turning
// them on warms everything again (what is stored is passed over).
func (w *warmer) reset() {
	clear(w.seen)
	clear(w.left)
	clear(w.fetched)
	w.order = nil
	w.cur = nil
}

// poll reads the switch and the stamps, and queues the channels of each key
// whose stamp changed. A key whose channels are still being warmed starts
// again from its new list, so a source refreshed twice is warmed once.
func (w *warmer) poll(ctx context.Context) {
	w.polled = time.Now()
	if w.lease != nil && w.lease.Check(ctx) != nil {
		// Another server may hold it now.
		w.release(ctx)
		return
	}
	if !w.s.live() {
		w.reset()
		return
	}
	stamps, err := w.reader.WarmStamps(ctx)
	if err != nil {
		// Read again at the next check; what is queued goes on.
		return
	}
	for key := range w.seen {
		if _, on := stamps[key]; !on {
			w.forget(key)
		}
	}
	// Sources first: a playlist's logo comes before a guide's icon.
	keys := slices.SortedFunc(maps.Keys(stamps), func(a, b string) int {
		return cmp.Or(cmpBool(strings.HasPrefix(b, warmSourcePrefix), strings.HasPrefix(a, warmSourcePrefix)), cmp.Compare(a, b))
	})
	for _, key := range keys {
		if w.seen[key] == stamps[key] {
			continue
		}
		ids, err := w.reader.WarmChannels(ctx, key)
		if err != nil {
			continue
		}
		w.seen[key] = stamps[key]
		w.stopped = false
		w.dropBatchOf(key)
		if len(ids) == 0 {
			continue
		}
		if _, queued := w.left[key]; !queued {
			w.order = append(w.order, key)
		}
		w.left[key] = ids
	}
}

func (w *warmer) forget(key string) {
	delete(w.seen, key)
	delete(w.left, key)
	delete(w.fetched, key)
	w.order = slices.DeleteFunc(w.order, func(k string) bool { return k == key })
	w.dropBatchOf(key)
}

// dropBatchOf drops the batch of key: the key changed or went.
func (w *warmer) dropBatchOf(key string) {
	if w.cur != nil && w.cur.key == key {
		w.cur = nil
	}
}

func cmpBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return 1
	}
	return -1
}

// warmBatch is the channels of a key read at once, with what is stored of
// them: a step queues the fetches of the next few.
type warmBatch struct {
	key      string
	views    []channelView
	storedAt func(string) (time.Time, bool)
	now      time.Time
}

// hasWork reports whether there are channels left to warm.
func (w *warmer) hasWork() bool {
	return len(w.order) > 0 || w.cur != nil && len(w.cur.views) > 0
}

// step queues the fetches of up to warmStep channels of the batch, reading
// the next warmRead channels of the first key when the batch is done, and
// waits for them. It answers false when ctx has ended.
func (w *warmer) step(ctx context.Context) bool {
	cache := w.s.cache.Load()
	if cache == nil {
		// Closing.
		return w.pause(ctx)
	}
	if (w.cur == nil || len(w.cur.views) == 0) && !w.read(ctx, cache) {
		// Try again after a check.
		return w.pause(ctx)
	}
	b := w.cur
	var jobs []*job
	var asked []channelView // the channel of each job
	taken := 0
	for _, v := range b.views {
		if len(jobs) >= warmStep {
			break
		}
		j, ok := w.warmChannel(cache, v, b.storedAt, b.now, len(jobs))
		if !ok {
			break
		}
		taken++
		if j != nil {
			jobs, asked = append(jobs, j), append(asked, v)
		}
	}
	if taken == 0 && len(b.views) > 0 {
		// The cache is at warming's share of it: warming stops until a
		// source changes, unless programs that are over make room.
		if !w.makeRoom(cache) {
			w.stop()
		}
		return ctx.Err() == nil
	}
	b.views = b.views[taken:]
	w.await(ctx, b.key, jobs)
	if ctx.Err() != nil {
		return false
	}
	if w.cur != b {
		return true // its key changed or went meanwhile
	}
	// A channel whose logo failed is shown the next it has: that one is warmed
	// too.
	var again []channelView
	for i, j := range jobs {
		if j.err != nil && len(asked[i].candidates) > 1 && w.s.fetcher.failedNow(j.digest, j.candidate) {
			again = append(again, asked[i])
		}
	}
	b.views = append(again, b.views...)
	if len(b.views) == 0 {
		w.cur = nil
		if _, more := w.left[b.key]; !more {
			w.passed(b.key)
		}
	}
	return true
}

// read takes the next warmRead channels of the first key into the batch:
// one read of what they name, and one of what is stored.
func (w *warmer) read(ctx context.Context, cache *diskCache) bool {
	if len(w.order) == 0 {
		return false
	}
	key := w.order[0]
	ids := w.left[key]
	batch := ids[:min(warmRead, len(ids))]
	candidates, err := w.s.cfg.Candidates.Candidates(ctx, batch)
	if err != nil {
		return false
	}
	if rest := ids[len(batch):]; len(rest) > 0 {
		w.left[key] = rest
	} else {
		delete(w.left, key)
		w.order = w.order[1:]
	}
	now := w.s.cfg.Now()
	views := make([]channelView, len(batch))
	for i, id := range batch {
		views[i] = w.s.remember(id, candidates[id], now)
	}
	w.cur = &warmBatch{key: key, views: views, storedAt: w.storedAt(ctx, cache, views, now), now: now}
	return true
}

// storedAt answers when an image was fetched, if it is stored: in the
// shared store when there is one (read once for the step, and the images
// found there written down as named), else on this server's disk.
func (w *warmer) storedAt(ctx context.Context, cache *diskCache, views []channelView, now time.Time) func(string) (time.Time, bool) {
	sh := w.s.shared
	if sh == nil {
		return cache.fetchedAt
	}
	var digests []string
	for _, v := range views {
		digests = append(digests, v.digests...)
	}
	rows := sh.stored(ctx, digests)
	var named []string
	for digest, row := range rows {
		if now.Sub(row.NamedAt) > namedEvery {
			named = append(named, digest)
		}
	}
	if len(named) > 0 {
		_ = sh.Index.Named(ctx, sh.kind, named, now)
	}
	return func(digest string) (time.Time, bool) {
		row, ok := rows[digest]
		return row.FetchedAt, ok
	}
}

// warmChannel queues the fetch of the logo a viewer of the channel would be
// shown, unless it is stored and fresh or failed within its horizon. It
// answers the job (nil for none) and false when the cache has no room for
// warming.
func (w *warmer) warmChannel(cache *diskCache, v channelView, storedAt func(string) (time.Time, bool), now time.Time, queued int) (*job, bool) {
	for i, c := range v.candidates {
		digest := v.digests[i]
		fetched, stored := storedAt(digest)
		if !c.MovedAt.IsZero() {
			// An address the image has left: nothing is fetched for it.
			if stored && c.keeps(fetched, now) {
				return nil, true
			}
			continue
		}
		failed := w.s.fetcher.failedNow(digest, c)
		switch {
		case failed && !stored:
			// Passed over, as a viewer's read passes over it.
			continue
		case failed, stored && now.Sub(fetched) <= RefreshAfter:
			return nil, true
		}
		if !w.room(cache, queued) {
			return nil, false
		}
		j, err := w.s.fetcher.enqueueWarm(digest, c)
		if err != nil {
			return nil, false
		}
		return j, true
	}
	return nil, true
}

// room reports whether the cache can take one more logo for warming:
// warming fills at most three quarters of the bound, below the nine tenths
// eviction leaves, so it never evicts what viewers look at.
func (w *warmer) room(cache *diskCache, queued int) bool {
	if w.s.shared != nil {
		// The shared store is bounded as posters are: by what is named.
		return true
	}
	logos, bytes := cache.stats()
	if logos == 0 {
		return true
	}
	return bytes+int64(queued+1)*(bytes/int64(logos)) <= cache.bound()/4*3
}

// makeRoom removes the program images nothing has named or asked for in
// programsAhead, and reports whether any went: each pass names those of the
// programs still to come, so these are of programs that are over. Without it
// one day's programs would keep the next day's out until forgetAfter.
func (w *warmer) makeRoom(cache *diskCache) bool {
	if w.s.cfg.Kind.Domain != ProgramImageKind.Domain || w.room(cache, 0) {
		return false
	}
	since := w.s.cfg.Now().Add(-programsAhead)
	return cache.drop(func(e *cacheEntry) bool { return e.used.Before(since) && e.named.Before(since) }) > 0
}

// stop ends warming until a stamp changes, and says so once.
func (w *warmer) stop() {
	clear(w.left)
	w.order = nil
	w.cur = nil
	if !w.stopped {
		w.stopped = true
		w.s.cfg.Log.Info("TV images are not warmed further: the cache is near its bound; the rest are fetched when viewers ask",
			"component", "tv", "kind", w.s.cfg.Kind.Name)
	}
}

// passed says that a key's channels have been warmed.
func (w *warmer) passed(key string) {
	n := w.fetched[key]
	delete(w.fetched, key)
	if n > 0 {
		w.s.cfg.Log.Info("TV images warmed", "component", "tv", "kind", w.s.cfg.Kind.Name, "for", key, "fetched", n)
	}
}

// await waits for a step's fetches. It reads the switch and the stamps
// meanwhile, every check and when nudged, and drops what is still queued
// when live channels or the key were turned off.
func (w *warmer) await(ctx context.Context, key string, jobs []*job) {
	ticker := time.NewTicker(w.every)
	defer ticker.Stop()
	for _, j := range jobs {
		for waiting := true; waiting; {
			select {
			case <-j.done:
				waiting = false
				if j.err == nil {
					w.fetched[key]++
					w.awaitUpload(ctx, j.digest)
				}
				continue
			case <-ctx.Done():
				return
			case <-w.wake:
			case <-ticker.C:
			}
			w.poll(ctx)
			if _, on := w.seen[key]; !on {
				w.s.fetcher.cancel(jobs)
				return
			}
		}
	}
}

// awaitUpload waits for the upload of an image warming fetched, so warming
// goes no faster than the shared store takes its images.
func (w *warmer) awaitUpload(ctx context.Context, digest string) {
	if w.s.shared == nil {
		return
	}
	if done := w.s.shared.uploadOf(digest); done != nil {
		select {
		case <-done:
		case <-ctx.Done():
		}
	}
}

// pause waits a check, or a nudge. It answers false when ctx has ended.
func (w *warmer) pause(ctx context.Context) bool {
	timer := time.NewTimer(w.every)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-w.wake:
	case <-timer.C:
	}
	w.poll(ctx)
	return true
}
