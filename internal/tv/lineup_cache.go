package tv

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	evt "github.com/Silo-Server/silo-server/internal/events"
)

// Bounds of the lineup cache.
const (
	// LineupCacheTTL is the longest a cached lineup is served without a look
	// at the database. A change the cache is told of (InvalidateLineups)
	// drops it at once; this bounds one it is not told of.
	LineupCacheTTL = 30 * time.Second
	// lineupCacheIdleAfter is how long the cache holds the shared base and
	// profile views without a lookup before dropping them to release memory.
	lineupCacheIdleAfter = 30 * time.Minute
	// DefaultLineupCacheBytes is the budget of the cached lineups when the
	// server sets none (tv.lineup_cache_mib): the shared base and every
	// profile's view counted together (lineupBase.cost, lineup.cost).
	DefaultLineupCacheBytes = DefaultLineupCacheMiB << 20
)

// lineupCache keeps profiles' lineups for a short while, so that the pages
// of one read of the channel list, the guide and On Now do not each read
// and build the whole lineup again. It keeps the shared base (lineupBase)
// once, and each profile's view of it: with tens of thousands of live
// channels a base is a large part of a second and of a hundred megabytes to
// read, and a view of it milliseconds and a few kilobytes.
//
// A view is cached under everything it is built from that a request
// carries (lineupKey: the account, the profile, its limits and libraries,
// whether live channels are offered), so a profile is only ever served a
// lineup built for it; the base under whether live channels are offered.
// What either is built from in the database changes only through writes
// that publish a TV cue, and every cue, from this server or another, drops
// what it makes stale (CueDropOf): one about a profile's own state (its
// favorites, hidden collections, grants, child flag) every view, and any
// other that may change a lineup the base with every view. LineupCacheTTL
// bounds what no cue reaches: after it a view is built again, and the shared
// base is kept for as long again if the database still has the generation it
// was read at (sharedBase), so that its indexes, and what each open events
// connection holds of them (LineupMark), are made once for a lineup that
// does not change. A view is served only while the cache keeps its base.
//
// It keeps one shared base at a time: of the mode the last read asked for
// (whether live channels are offered), which is the server's. A read asks
// that once, and its key, its view and its base are all of that mode
// (lineupKey, viewLineup), so a switch turned during a build never caches
// one mode's lineup under the other's key. A base the cache lets go, for
// the other mode, a change or a smaller budget, takes its views with it.
//
// The base, the programs search looks through (upcoming) and the views
// count against one budget in bytes (budget): the base first, the programs
// after it in at most half of what it leaves (upcomingRoom), then the views,
// the least recently read going first. A base over the budget is not kept,
// and neither is a view of it.
//
// A tune, a connection's mark and a profile's own writes always verify the
// cached projection in a database snapshot (withVerifiedLineup). Live access
// reads its inputs directly.
type lineupCache struct {
	ttl       time.Duration
	idleAfter time.Duration
	budget    func() int
	now       func() time.Time

	// grow is what a base the cache keeps calls when it, or a view of it,
	// holds more than it did (lineupBase.grew): trim, counting it.
	grow func()
	// warn says the budget is too small for the shared base (slog.Warn),
	// once every overBudgetWarnEvery at most (warnLocked).
	warn   func(msg string, args ...any)
	warned time.Time

	mu      sync.Mutex
	epoch   uint64
	entries map[string]*list.Element // of *lineupEntry, most recent first
	order   list.List
	bytes   int
	loading map[string]*lineupLoad

	// shared is the shared base, with its own epoch: a cue about a
	// profile drops views alone. Bases are read by mode (whether live
	// channels are offered); the one kept is the mode of the last read.
	baseEpoch   uint64
	shared      *baseEntry
	baseLoading map[bool]*baseLoad
	// upcoming is the projector's snapshot of what is coming up, which every
	// base is searched with; baseBytes counts it with the shared base.
	upcoming  *upcomingHolder
	baseBytes int

	lastUsed  time.Time
	idleTimer *time.Timer
	idleGen   uint64
}

type lineupEntry struct {
	key   string
	l     lineup
	epoch uint64
	at    time.Time
}

// cost is what the entry counts against the budget: the view, and a base of
// its own when it is not the shared one, each with what it has built since
// it was kept (its groups, the base's indexes).
func (e *lineupEntry) cost() int {
	size := e.l.cost()
	if base := e.l.base; base != nil && !base.shared {
		size += base.cost()
	}
	return size
}

type baseEntry struct {
	base *lineupBase
	// offered is the mode it was read for: whether live channels are
	// offered. It never serves a read of the other.
	offered bool
	epoch   uint64
	at      time.Time
}

// baseLoad is a base being read, that other requests wait for.
type baseLoad struct {
	done  chan struct{}
	epoch uint64
	base  *lineupBase
	err   error
}

// lineupLoad is a build in flight that other requests for the same lineup,
// in the same epoch, wait for.
type lineupLoad struct {
	done  chan struct{}
	epoch uint64
	l     lineup
	err   error
}

// errLineupBuildPanicked is what those waiting for a build are told when it
// panicked; the panic itself goes on up its own request.
var errLineupBuildPanicked = errors.New("tv: the lineup build panicked")

func newLineupCache(ttl time.Duration, budget func() int) *lineupCache {
	c := &lineupCache{ttl: ttl, idleAfter: lineupCacheIdleAfter, budget: budget, now: time.Now, entries: map[string]*list.Element{}, loading: map[string]*lineupLoad{},
		baseLoading: map[bool]*baseLoad{}}
	c.grow, c.warn = c.trim, slog.Warn
	return c
}

// touchIdleLocked notes a use at now and arms the idle expiry timer while the
// cache holds anything. The caller holds c.mu.
func (c *lineupCache) touchIdleLocked(now time.Time) {
	c.lastUsed = now
	if c.idleAfter <= 0 || c.idleTimer != nil || (c.shared == nil && len(c.entries) == 0) {
		return
	}
	gen := c.idleGen
	c.idleTimer = time.AfterFunc(c.idleAfter, func() { c.expireIdle(gen) })
}

// stopIdleLocked disarms the idle expiry timer when the cache is empty. The
// caller holds c.mu.
func (c *lineupCache) stopIdleLocked() {
	if c.idleTimer != nil {
		c.idleTimer.Stop()
		c.idleTimer = nil
		c.idleGen++
	}
}

// expireIdle drops the shared base and every cached view once no lookup has
// arrived for idleAfter.
func (c *lineupCache) expireIdle(gen uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.idleGen != gen || c.idleTimer == nil {
		return
	}
	if c.shared == nil && len(c.entries) == 0 {
		c.idleTimer = nil
		return
	}
	if len(c.loading) > 0 || len(c.baseLoading) > 0 {
		c.idleTimer.Reset(c.idleAfter)
		return
	}
	if left := c.idleAfter - c.now().Sub(c.lastUsed); left > 0 {
		c.idleTimer.Reset(left)
		return
	}
	c.releaseBaseLocked()
	c.invalidateViewsLocked()
	c.entries = map[string]*list.Element{}
	c.idleTimer = nil
}

// invalidate drops every cached lineup and base, and every build in flight
// from being cached.
func (c *lineupCache) invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.baseEpoch++
	c.releaseBaseLocked()
	c.invalidateViewsLocked()
	c.stopIdleLocked()
}

// invalidateViews drops every cached view and keeps the bases: a change to
// one profile's own state changes no base.
func (c *lineupCache) invalidateViews() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.invalidateViewsLocked()
}

func (c *lineupCache) invalidateViewsLocked() {
	c.epoch++
	for _, elem := range c.entries {
		entry, _ := elem.Value.(*lineupEntry) // every element is one
		entry.forget()
	}
	clear(c.entries)
	c.order.Init()
	c.bytes = 0
	if c.shared == nil {
		c.stopIdleLocked()
	}
}

// base answers the shared base for whether live channels are offered,
// reading it with load when it is not cached or its time is up, once for
// the requests that ask meanwhile, as get does for a view. load is given the
// base whose time is up, and answers it again when it still holds.
func (c *lineupCache) base(ctx context.Context, offered bool, load func(kept *lineupBase) (*lineupBase, error)) (*lineupBase, error) {
	for attempt := 0; ; attempt++ {
		c.mu.Lock()
		if c.shared != nil && c.shared.offered == offered && c.freshLocked(c.shared) {
			base := c.shared.base
			c.touchIdleLocked(c.now())
			c.mu.Unlock()
			return base, nil
		}
		inflight, building := c.baseLoading[offered]
		if !building || inflight.epoch != c.baseEpoch {
			return c.leadBase(offered, load)
		}
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-inflight.done:
		}
		if inflight.err == nil {
			return inflight.base, nil
		}
		if attempt > 0 {
			return load(nil)
		}
	}
}

// leadBase reads the base for those who ask meanwhile. The caller holds
// c.mu; leadBase releases it.
func (c *lineupCache) leadBase(offered bool, load func(kept *lineupBase) (*lineupBase, error)) (*lineupBase, error) {
	epoch := c.baseEpoch
	var kept *lineupBase
	if c.shared != nil && c.shared.offered == offered {
		kept = c.shared.base
	}
	inflight := &baseLoad{done: make(chan struct{}), epoch: epoch}
	c.baseLoading[offered] = inflight
	c.mu.Unlock()
	finished := false
	defer func() {
		if !finished {
			inflight.err = errLineupBuildPanicked
		}
		c.mu.Lock()
		if c.baseLoading[offered] == inflight {
			delete(c.baseLoading, offered)
		}
		// A base read while the cache was told of a change may predate it:
		// it is answered, and not kept. One kept takes the place of the
		// base before it, of either mode.
		if inflight.err == nil && epoch == c.baseEpoch {
			c.keepBaseLocked(&baseEntry{base: inflight.base, offered: offered, epoch: epoch, at: c.now()})
		}
		c.mu.Unlock()
		close(inflight.done)
	}()
	inflight.base, inflight.err = load(kept)
	finished = true
	return inflight.base, inflight.err
}

// keepBaseLocked keeps entry's base in place of the one before it, unless
// its channels alone are over the budget. The same base again keeps its
// views.
func (c *lineupCache) keepBaseLocked(entry *baseEntry) {
	if c.shared == nil || c.shared.base != entry.base {
		c.releaseBaseLocked()
		entry.base.grew.Store(&c.grow)
	}
	c.shared = entry
	c.evictLocked()
	if c.shared != nil || len(c.entries) > 0 {
		c.touchIdleLocked(entry.at)
	}
}

// baseKeptLocked reports whether a view built on base may be kept and
// served: one built on a base of its own (or on none) may, and one built on
// a shared base only while the cache keeps that base, within its time. So a
// view lives no longer than its base, and every base a view holds is
// counted once against the budget: as the shared one, or with the view.
func (c *lineupCache) baseKeptLocked(base *lineupBase) bool {
	if base == nil || !base.shared {
		return true
	}
	return c.shared != nil && c.shared.base == base && c.freshLocked(c.shared)
}

func (c *lineupCache) freshLocked(entry *baseEntry) bool {
	return entry.epoch == c.baseEpoch && c.now().Sub(entry.at) < c.ttl
}

// release lets base go, if it is the shared one, with its views: the
// database has moved on from it.
func (c *lineupCache) release(base *lineupBase) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.shared != nil && c.shared.base == base {
		c.releaseBaseLocked()
	}
}

// releaseBaseLocked lets the shared base go, with its views.
func (c *lineupCache) releaseBaseLocked() {
	if c.shared == nil {
		return
	}
	base := c.shared.base
	c.shared = nil
	c.baseBytes = c.sharedCostLocked()
	base.grew.Store(nil)
	c.dropViewsOfLocked(base)
	if len(c.entries) == 0 {
		c.stopIdleLocked()
	}
}

// trim lets go what no longer fits the budget, which may have shrunk, or
// what the cache holds may have grown (evictLocked).
func (c *lineupCache) trim() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.evictLocked()
}

// dropViewsOfLocked drops the views built on a shared base the cache lets
// go.
func (c *lineupCache) dropViewsOfLocked(base *lineupBase) {
	for _, elem := range c.entries {
		if entry, _ := elem.Value.(*lineupEntry); entry.l.base == base { // every element is one
			c.removeLocked(elem)
		}
	}
}

// get answers the lineup under key, building it with load when it is not
// cached, once for the requests that ask while it is built.
//
// Only a build begun since the last invalidation is shared: a request after
// a change never gets a lineup read before it. A request waits for a build
// in flight until its own ctx ends; callers hold no database connection
// while they ask (Projector.withLineup), so waiting cannot hold the pool. A
// build that fails for its own request (its context ended) is begun again
// by one of those that waited, and the others wait for that one.
func (c *lineupCache) get(ctx context.Context, key string, load func() (lineup, error)) (lineup, error) {
	for attempt := 0; ; attempt++ {
		c.mu.Lock()
		if elem, ok := c.entries[key]; ok {
			entry, _ := elem.Value.(*lineupEntry) // every element is one
			if entry.epoch == c.epoch && c.now().Sub(entry.at) < c.ttl && c.baseKeptLocked(entry.l.base) {
				c.order.MoveToFront(elem)
				c.touchIdleLocked(c.now())
				c.mu.Unlock()
				return entry.l, nil
			}
			c.removeLocked(elem)
		}
		inflight, building := c.loading[key]
		if !building || inflight.epoch != c.epoch {
			return c.lead(key, load)
		}
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return lineup{}, ctx.Err()
		case <-inflight.done:
		}
		if inflight.err == nil {
			return inflight.l, nil
		}
		if attempt > 0 {
			return load()
		}
	}
}

// lead builds the lineup under key for the requests that ask meanwhile.
// The caller holds c.mu; lead releases it. A build that panics is taken out
// of the builds in flight and its waiters are answered before the panic
// goes on up.
func (c *lineupCache) lead(key string, load func() (lineup, error)) (lineup, error) {
	epoch := c.epoch
	inflight := &lineupLoad{done: make(chan struct{}), epoch: epoch}
	c.loading[key] = inflight
	c.mu.Unlock()
	finished := false
	defer func() {
		if !finished {
			inflight.err = errLineupBuildPanicked
		}
		c.mu.Lock()
		if c.loading[key] == inflight {
			delete(c.loading, key)
		}
		// A lineup built while the cache was told of a change may predate
		// it: it is answered, and not kept. Nor is a view of a shared base
		// the cache no longer keeps (baseKeptLocked).
		if inflight.err == nil && epoch == c.epoch && c.baseKeptLocked(inflight.l.base) {
			entry := &lineupEntry{key: key, l: inflight.l, epoch: epoch, at: c.now()}
			if base := entry.l.base; entry.cost()+c.sharedCostLocked() <= c.budget() {
				if base != nil && !base.shared {
					base.grew.Store(&c.grow)
				}
				c.addLocked(entry)
			}
		}
		c.mu.Unlock()
		close(inflight.done)
	}()
	inflight.l, inflight.err = load()
	finished = true
	return inflight.l, inflight.err
}

func (c *lineupCache) addLocked(entry *lineupEntry) {
	c.entries[entry.key] = c.order.PushFront(entry)
	c.evictLocked()
	if c.shared != nil || len(c.entries) > 0 {
		c.touchIdleLocked(entry.at)
	}
}

// sharedCostLocked is what the shared base and the snapshot of what is
// coming up hold now.
func (c *lineupCache) sharedCostLocked() int {
	size := int(c.upcoming.cost())
	if c.shared != nil {
		size += c.shared.base.cost()
	}
	return size
}

// upcomingRoom is what a snapshot of what is coming up may hold when it is
// read: half of what the shared base, without its search rankings, leaves of
// the budget. The views have the other half.
func (c *lineupCache) upcomingRoom() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	left := c.budget()
	if c.shared != nil {
		left -= c.shared.base.cost() - int(c.shared.base.rankingBytes())
	}
	return int64(max(left/2, 0))
}

// overBudgetWarnEvery is how often at most the cache warns that its budget
// is too small for the shared base.
const overBudgetWarnEvery = 10 * time.Minute

// warnLocked warns that the budget is too small, and what would do.
func (c *lineupCache) warnLocked(msg string, needed int) {
	if c.now().Sub(c.warned) < overBudgetWarnEvery {
		return
	}
	c.warned = c.now()
	c.warn(msg, "component", "tv", "budget_mib", c.budget()>>20, "needed_mib", (needed+1<<20-1)>>20)
}

// evictLocked counts what the cache holds as it is now, its bases and views
// having grown since they were kept, and lets go what is over the budget:
// the kept search rankings first, then the snapshot of what is coming up if
// the shared base has grown until there is no room beside it, then the least
// recently read views, and the shared base only when its channels alone are
// over the budget, never for its own indexes. A base let go, or kept over
// the budget by its indexes, is warned of. The rankings may then use what
// the budget has left.
//
// So the cache holds at most the budget, or the shared base with its
// indexes and what is on air when they alone are more
// (TestTheDefaultBudgetHoldsALargeBaseWithItsIndexes logs how much that is
// for 200,000 channels).
func (c *lineupCache) evictLocked() {
	budget := c.budget()
	if c.shared != nil {
		if needed := c.shared.base.coreCost(); needed > budget {
			c.warnLocked("the TV lineup cache budget is too small for the server's channels, so every page of a channel list or guide reads them all; raise tv.lineup_cache_mib", needed)
			c.releaseBaseLocked()
		}
	}
	c.recountLocked()
	var base *lineupBase
	if c.shared != nil {
		base = c.shared.base
	}
	if c.bytes+c.baseBytes > budget {
		if base != nil && base.rankingBytes() > 0 {
			base.dropRankings()
		}
		if titles := c.upcoming.rankings(); titles != nil {
			titles.dropRecent()
		}
		c.recountLocked()
	}
	if c.baseBytes > budget && c.upcoming.letGo() {
		c.recountLocked()
	}
	for c.bytes+c.baseBytes > budget && c.order.Len() > 0 {
		c.removeLocked(c.order.Back())
	}
	if base == nil {
		if len(c.entries) == 0 {
			c.stopIdleLocked()
		}
		return
	}
	if c.baseBytes > budget {
		c.warnLocked("the TV lineup cache budget is too small for the server's channels with their search index; raise tv.lineup_cache_mib", c.baseBytes)
	}
	// What the budget has left is the rankings' room: the name rankings' and,
	// with a snapshot of what is on air, half of it the program rankings'.
	left := int64(max(budget-c.bytes-c.baseBytes, 0))
	programs := base.now.rankings()
	if programs == nil {
		base.search.room.Store(base.search.recentBytes.Load() + left)
		return
	}
	base.search.room.Store(base.search.recentBytes.Load() + left/2)
	programs.room.Store(programs.recentBytes.Load() + left/2)
}

// recountLocked counts what the views and the shared base hold now.
func (c *lineupCache) recountLocked() {
	c.bytes, c.baseBytes = 0, c.sharedCostLocked()
	for _, elem := range c.entries {
		entry, _ := elem.Value.(*lineupEntry) // every element is one
		c.bytes += entry.cost()
	}
}

func (c *lineupCache) removeLocked(elem *list.Element) {
	entry, _ := elem.Value.(*lineupEntry) // every element is one
	c.order.Remove(elem)
	delete(c.entries, entry.key)
	c.bytes -= entry.cost()
	entry.forget()
	if c.shared == nil && len(c.entries) == 0 {
		c.stopIdleLocked()
	}
}

// forget stops a base of the entry's own, which the cache lets go with it,
// from telling the cache when it grows.
func (e *lineupEntry) forget() {
	if base := e.l.base; base != nil && !base.shared {
		base.grew.Store(nil)
	}
}

// lineupKey is what a lineup is built from that the request carries, and
// offered, whether live channels are offered, as the request asked once.
func lineupKey(scope access.Scope, offered bool) string {
	key := struct {
		UserID             int
		ProfileID          string
		Limits             access.MaturityLimits
		Restricted         bool
		AllowedLibraries   []int
		DisabledLibraries  []int
		MaxPlaybackQuality string
		LiveOffered        bool
	}{
		UserID: scope.UserID, ProfileID: scope.ProfileID, Limits: scope.MaturityLimits,
		Restricted:         scope.AllowedLibraryIDs != nil,
		AllowedLibraries:   slices.Sorted(slices.Values(scope.AllowedLibraryIDs)),
		DisabledLibraries:  slices.Sorted(slices.Values(scope.DisabledLibraryIDs)),
		MaxPlaybackQuality: scope.MaxPlaybackQuality, LiveOffered: offered,
	}
	// Marshal cannot fail: the key holds only strings, numbers and booleans.
	data, _ := json.Marshal(key)
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

// EnableLineupCache makes the projector serve the reads that list and page
// (the channel list, a channel, the collections, the guide, On Now, a
// program) from a cache of profiles' lineups (see lineupCache). The caller
// must call Drop (CueDropOf) on every TV cue, from this server and every other
// (WatchLineupCues), and InvalidateLineups on any it may have missed; without
// such a source of cues the cache must stay off.
//
// Its budget is DefaultLineupCacheBytes until SetLineupCacheBudget sets
// another.
func (p *Projector) EnableLineupCache() {
	p.cache = newLineupCache(LineupCacheTTL, p.lineupCacheBudget)
	p.cache.upcoming = &p.upcoming
	// The cues that keep the cache true keep the admin index true.
	p.admin.Keep()
}

// SetLineupCacheBudget sets what tells the cache its budget in bytes: the
// server's tv.lineup_cache_mib. It is asked at every insertion, so it must
// answer from memory; an answer of 0 or less is DefaultLineupCacheBytes.
// What the budget no longer holds is let go at once (TrimLineupCache).
func (p *Projector) SetLineupCacheBudget(budget func() int) {
	p.budget.Store(&budget)
	p.TrimLineupCache()
}

// TrimLineupCache lets go what the cache's budget no longer holds, after
// the budget has shrunk. Safe to call with no cache.
func (p *Projector) TrimLineupCache() {
	if p != nil && p.cache != nil {
		p.cache.trim()
	}
}

func (p *Projector) lineupCacheBudget() int {
	if budget := p.budget.Load(); budget != nil {
		if n := (*budget)(); n > 0 {
			return n
		}
	}
	return DefaultLineupCacheBytes
}

// WatchLineupCacheBudget keeps the projector's lineup cache budget at the
// server's tv.lineup_cache_mib, read now and every interval until ctx
// ends, so that every server takes a change within one interval. A read
// that fails keeps the budget it had.
func WatchLineupCacheBudget(ctx context.Context, settings *SettingsReader, p *Projector, interval time.Duration) {
	var budget atomic.Int64
	budget.Store(DefaultLineupCacheBytes)
	p.SetLineupCacheBudget(func() int { return int(budget.Load()) })
	read := func() {
		if s, err := settings.Settings(ctx); err == nil {
			if budget.Swap(int64(s.LineupCacheMiB)<<20) > int64(s.LineupCacheMiB)<<20 {
				p.TrimLineupCache()
			}
		}
	}
	read()
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				read()
			}
		}
	}()
}

// InvalidateLineups drops every cached lineup and base, and every recent
// live access answer (LiveAccess). Safe to call with no cache.
func (p *Projector) InvalidateLineups() { p.Drop(DropAll) }

// Drop drops what a TV cue makes stale (CueDropOf): on every cue, the
// recent live access answers (LiveAccess), which what is on air decides for
// some profiles; then the cached views, or the views and the bases. Safe to
// call with no cache.
func (p *Projector) Drop(drop CueDrop) {
	liveAnswers.invalidate()
	if p == nil {
		return
	}
	// A guide refresh can change a program on air without its times
	// changing: the next snapshot of what is on air is read whole.
	p.guideCues.Add(1)
	// A change to a channel, a collection or a source is a change to the
	// admin channel list, whether the lineup cache is on or not.
	if drop == DropAll {
		p.admin.Drop()
	}
	if p.cache == nil {
		return
	}
	switch drop {
	case DropViews:
		p.cache.invalidateViews()
	case DropAll:
		p.cache.invalidate()
	}
}

// cachedLineup is the scope's lineup from the cache, built (viewLineup)
// when it is not there, or read whole from the database when the cache is
// off. The caller holds no database connection while it asks: it may wait
// for another request's build.
func (p *Projector) cachedLineup(ctx context.Context, scope access.Scope) (lineup, error) {
	if p.cache == nil {
		return p.lineup(ctx, scope)
	}
	// Asked once: the key, the view and its base are all of this mode.
	offered := liveChannelsOffered(ctx)
	return p.cache.get(ctx, lineupKey(scope, offered), func() (lineup, error) { return p.viewLineup(ctx, scope, offered) })
}

// sharedBase is the shared base of the mode offered from the cache, read in
// a snapshot of its own when it is not there, once for every request that
// asks meanwhile. One whose time is up is kept when nothing it was read from
// has changed.
func (p *Projector) sharedBase(ctx context.Context, offered bool) (*lineupBase, error) {
	load := func(kept *lineupBase) (*lineupBase, error) {
		var base *lineupBase
		err := p.repo.snapshot(ctx, func(tx *Repository) (err error) {
			var v viewer
			if err = tx.db.QueryRow(ctx, lineupGenerationSQL).Scan(&v.generation); err != nil {
				return storeError(err)
			}
			if kept != nil {
				if v.generation == kept.generation {
					base = kept
					return nil
				}
				p.cache.release(kept) // before another as large is read
			}
			base, err = tx.readBase(ctx, v, false, offered)
			return err
		})
		return base, err
	}
	if p.cache == nil {
		return load(nil)
	}
	return p.cache.base(ctx, offered, load)
}

// The set of current writer stamps changes in the transaction that edits
// a channel, source, collection or membership. Compare the entire set:
// writers can commit in a different order from their transaction ids.
const lineupGenerationSQL = `SELECT COALESCE(string_agg(writer::text, ',' ORDER BY writer), '') FROM tv_lineup_generation`

// sameProfile checks the projection inputs that come from the database.
// The key already covers the scope, including its maturity and library limits.
func (v viewer) sameProfile(other viewer) bool {
	return v.profileID == other.profileID && v.userID == other.userID &&
		v.isChild == other.isChild && v.admin == other.admin && v.noLive == other.noLive && v.restricted == other.restricted &&
		v.allowances == other.allowances && maps.Equal(v.granted, other.granted) &&
		maps.Equal(v.favorites, other.favorites) && maps.Equal(v.hidden, other.hidden)
}

// withVerifiedLineup is for decisions that cannot wait for an invalidation
// cue. The profile, its allowances and the base generation are read in the
// same snapshot as the requested slot. If they still describe the cached
// projection, its immutable index, membership and revision are current too.
// Otherwise discard just the stale entry and share the rebuild outside the
// transaction. Under continuous edits read the second snapshot directly.
func (p *Projector) withVerifiedLineup(ctx context.Context, scope access.Scope, fn func(*Repository, lineup) error) error {
	if p.cache == nil {
		return p.withLineup(ctx, scope, fn)
	}
	offered := liveChannelsOffered(ctx)
	key := lineupKey(scope, offered)
	for attempt := 0; ; attempt++ {
		l, err := p.cache.get(ctx, key, func() (lineup, error) { return p.viewLineup(ctx, scope, offered) })
		if err != nil {
			return err
		}
		var read ratings
		if attempt > 0 {
			read = p.repo.ratingsFor(ctx, scope.MaturityLimits)
		}
		retry := false
		err = p.repo.snapshot(ctx, func(tx *Repository) error {
			v, ok, err := tx.loadViewer(ctx, scope)
			if err != nil {
				return err
			}
			if !ok {
				return fn(tx, buildView(viewer{}, newLineupBase(nil, nil, nil, false), nil))
			}
			changed := v.generation != l.base.generation
			if !changed && v.sameProfile(l.viewer) {
				return fn(tx, l)
			}
			p.cache.discard(key, l, changed)
			if attempt == 0 {
				retry = true
				return nil
			}
			fresh, err := tx.lineupFor(ctx, v, offered, read)
			if err != nil {
				return err
			}
			return fn(tx, fresh)
		})
		if err != nil || !retry {
			return err
		}
	}
}

// A concurrent verifier may already have replaced the stale entry.
func (c *lineupCache) discard(key string, stale lineup, changed bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if changed && c.shared != nil && c.shared.base == stale.base {
		c.releaseBaseLocked()
		return
	}
	if elem := c.entries[key]; elem != nil {
		entry, _ := elem.Value.(*lineupEntry)
		if entry.l.base == stale.base && entry.l.viewer.sameProfile(stale.viewer) {
			c.removeLocked(elem)
		}
	}
}

// withLineup runs fn with the scope's lineup and one snapshot of the
// database to read the rest from. With the cache off the lineup is read in
// that snapshot. With it on, the lineup comes from the cache before the
// snapshot is opened, so requests that wait for one build hold no
// connection; the lineup may then be older than the snapshot, by a change
// whose cue has not yet arrived (see lineupCache).
func (p *Projector) withLineup(ctx context.Context, scope access.Scope, fn func(tx *Repository, l lineup) error) error {
	if p.cache == nil {
		read := p.repo.ratingsFor(ctx, scope.MaturityLimits)
		return p.repo.snapshot(ctx, func(tx *Repository) error {
			l, err := tx.loadLineup(ctx, scope, read)
			if err != nil {
				return err
			}
			return fn(tx, l)
		})
	}
	l, err := p.cachedLineup(ctx, scope)
	if err != nil {
		return err
	}
	return p.repo.snapshot(ctx, func(tx *Repository) error { return fn(tx, l) })
}

// withListLineup is withLineup for a read that lists query: the lineup
// carries what query's search finds by program now (withNow), worked out
// before the snapshot is opened when the cache is on, so a read that waits
// for what is on air holds no connection meanwhile.
func (p *Projector) withListLineup(ctx context.Context, scope access.Scope, query ChannelQuery, at time.Time, fn func(tx *Repository, l lineup) error) error {
	if p.cache == nil {
		read := p.repo.ratingsFor(ctx, scope.MaturityLimits)
		return p.repo.snapshot(ctx, func(tx *Repository) error {
			l, err := tx.loadLineup(ctx, scope, read)
			if err != nil {
				return err
			}
			if l, err = p.withNow(ctx, l, query, at); err != nil {
				return err
			}
			return fn(tx, l)
		})
	}
	l, err := p.cachedLineup(ctx, scope)
	if err != nil {
		return err
	}
	if l, err = p.withNow(ctx, l, query, at); err != nil {
		return err
	}
	return p.repo.snapshot(ctx, func(tx *Repository) error { return fn(tx, l) })
}

// CueDrop is what a TV cue makes stale in a lineup cache.
type CueDrop int

const (
	// DropAnswers drops the recent live access answers alone: a cue about
	// schedules, which change programs and no lineup.
	DropAnswers CueDrop = iota
	// DropViews drops the views too: a cue about one profile's own state
	// (its favorites, hidden collections, grants, child flag), which the
	// shared base does not hold.
	DropViews
	// DropAll drops the bases with the views: any other cue that may change
	// a lineup.
	DropAll
)

// CueDropOf reads what an event on the tv channel makes stale: nothing of
// a lineup for a session's end and a cue that names only schedules
// (ChannelIDs, ScheduleSources); the views for a cue that names nothing,
// which is about one profile's own state (Events.ProfileChanged,
// ProfileAccessChanged) or about allowances (Events.AccessChanged, which the
// shared base does not hold either); and everything for the rest. A cue that
// cannot be read may change anything.
func CueDropOf(event string, data json.RawMessage) CueDrop {
	if event == EventSessionEnded {
		return DropAnswers
	}
	var cue Cue
	if err := json.Unmarshal(data, &cue); err != nil {
		return DropAll
	}
	return cue.drop()
}

func (c Cue) drop() CueDrop {
	if len(c.Channels) > 0 || len(c.Collections) > 0 || len(c.Sources) > 0 || c.Everyone {
		return DropAll
	}
	if len(c.ChannelIDs) > 0 || len(c.ScheduleSources) > 0 {
		return DropAnswers
	}
	return DropViews
}

// adminCueChangesChannels reports an event of the admin channel that may
// change the admin channel list: the lineup changed while TV channels are
// off, or a source changed. A guide source's change does not.
func adminCueChangesChannels(event string, data json.RawMessage) bool {
	switch event {
	case EventAdminLineupChanged:
		return true
	case EventSourceUpdated:
		var updated SourceUpdated
		// One that cannot be read may be about anything.
		return json.Unmarshal(data, &updated) != nil || updated.Kind != UpdatedGuideSource
	}
	return false
}

// CueHub is the realtime hub, as WatchLineupCues reads it.
type CueHub interface {
	SubscribeNotifyDrops(watched ...evt.EventChannel) (envelopes <-chan evt.Envelope, dropped <-chan struct{}, unsubscribe func())
	// SourceID is the id the hub stamps on what this server publishes.
	SourceID() string
}

// WatchLineupCues subscribes to the hub's tv channel and then turns on the
// projector's lineup cache: every cue the hub delivers from another server
// drops what it makes stale (CueDropOf), and one it had to drop drops all,
// until ctx ends. This server's own cues are passed over: Events dropped
// what they make stale before publishing them (OnPublish). Its schedule cues
// are not, since the scheduled channels' task publishes them with no
// projector to tell. The cue that a cache must not miss is the one published
// between turning it on and subscribing, so the subscription comes first.
func WatchLineupCues(ctx context.Context, hub CueHub, p *Projector) {
	// The admin channel is watched for what changes the admin channel list
	// and no viewer's lineup: a source changed (its refresh can add
	// channels that are off), or the lineup changed while TV channels are
	// turned off. When the watch ends, so does what the index started.
	envelopes, dropped, unsubscribe := hub.SubscribeNotifyDrops(evt.ChannelTV, evt.ChannelTVAdmin)
	self := hub.SourceID()
	p.EnableLineupCache()
	go func() {
		defer unsubscribe()
		defer p.admin.Close()
		for {
			select {
			case <-ctx.Done():
				return
			case env, ok := <-envelopes:
				if !ok {
					return
				}
				own := self != "" && env.SourceID == self
				if env.Channel == evt.ChannelTVAdmin && !own && adminCueChangesChannels(env.Event, env.Data) {
					p.admin.Drop()
				}
				if env.Channel == evt.ChannelTV && env.Event != EventSessionEnded {
					if drop := CueDropOf(env.Event, env.Data); !own || drop == DropAnswers {
						p.Drop(drop)
					}
				}
			case <-dropped:
				p.InvalidateLineups()
			}
		}
	}()
}
