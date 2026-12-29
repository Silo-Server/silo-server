package livetv

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
)

// Bounds of GuideNamesCache.
const (
	// GuideNamesIdle is how long the cache keeps a guide source's names no
	// suggestion has used.
	GuideNamesIdle = 10 * time.Minute
	// GuideNamesMaxBytes bounds the names the cache holds, all guide sources
	// together: about the names of ten guides of 50,000 channels
	// (MaxGuideChannels). It bounds memory, not guide sources: a server that
	// holds more of them answers Partial once their names do not fit.
	GuideNamesMaxBytes = 256 << 20
	// guideNamesBuildTimeout bounds one build: the read of a guide's
	// channels and their parsing.
	guideNamesBuildTimeout = 2 * time.Minute
	// guideNamesBytesPerChannel is what one guide channel's names are
	// counted at before its guide source has been read once: about what a
	// guide channel of two names holds.
	guideNamesBytesPerChannel = 500
)

// GuideChannelReader reads a guide source's stored channels (GuideStore):
// every one, or those a guide id names.
type GuideChannelReader interface {
	AllGuideChannels(ctx context.Context, id string) ([]GuideChannel, error)
	// GuideChannelsByKey answers the guide channels whose key is key, or is
	// key but for case.
	GuideChannelsByKey(ctx context.Context, id, key string) ([]GuideChannel, error)
}

// GuideSuggestions are a channel's suggestions (SuggestGuideChannels).
// Partial says a guide source's names were not compared: they would not
// fit in the cache's bound, alone or beside those in use; from it only the
// guide channel the channel's guide id names is offered.
type GuideSuggestions struct {
	Items   []GuideSuggestion
	Partial bool
}

// GuideNamesCache keeps guide sources' GuideNames while suggestions read
// them, within one bound on the bytes they hold together (MaxBytes): built
// once for each channel list a refresh stored (ChannelsGeneration), one
// build at a time in the whole cache, apart from the request that asked
// for it; let go least recently used first when room is needed, once no
// suggestion has used them for Idle, or when Forget is told their guide
// source is gone or off. Names a request is using, or waits for, are never
// let go under it, and nothing is let go for names that will not fit. The
// zero value is ready to use.
type GuideNamesCache struct {
	// Idle, MaxBytes: GuideNamesIdle and GuideNamesMaxBytes when zero.
	Idle     time.Duration
	MaxBytes int64
	// Now is the clock; time.Now when nil.
	Now func() time.Time

	once     sync.Once
	building chan struct{}

	mu      sync.Mutex
	entries map[string]*guideNamesEntry
	used    int64
	// perChannel is, by guide source, what one of its guide channels'
	// names held when it was last read.
	perChannel map[string]int64
	swept      bool
}

type guideNamesEntry struct {
	generation int64
	// ready is closed once the build ends: names or err are then set.
	ready    chan struct{}
	names    *GuideNames
	err      error
	lastUsed time.Time
	// users are the requests using the names or waiting for them.
	users int
	// counted is what the entry is counted at in used: its estimate while it
	// builds, then its names' bytes.
	counted int64
	// retired marks names taken out of the cache while a request still
	// uses them: they stay counted until the last one is done.
	retired bool
	// forgotten marks a build whose guide source Forget let go of: it reads
	// nothing more and keeps nothing. cancel stops its read.
	forgotten bool
	cancel    context.CancelFunc
}

var errGuideTooLarge = errors.New("livetv: a guide's names do not fit beside those in use")

func (c *GuideNamesCache) init() {
	c.once.Do(func() { c.building = make(chan struct{}, 1) })
}

func (c *GuideNamesCache) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *GuideNamesCache) idle() time.Duration {
	if c.Idle > 0 {
		return c.Idle
	}
	return GuideNamesIdle
}

func (c *GuideNamesCache) maxBytes() int64 {
	if c.MaxBytes > 0 {
		return c.MaxBytes
	}
	return GuideNamesMaxBytes
}

// Suggest answers a live channel's suggestions (SuggestGuideChannels) over
// the guide sources among sources that can publish to it: turned on, with
// a channel list stored. A guide source whose names do not fit is answered
// by its guide channel the guide id names (Partial); one deleted while it
// is read is passed over. A request whose ctx ends stops waiting at once.
func (c *GuideNamesCache) Suggest(ctx context.Context, channel MappableChannel, sources []GuideSource, limit int,
	read GuideChannelReader) (GuideSuggestions, error) {
	var out GuideSuggestions
	var guides []*GuideNames
	var using []*guideNamesEntry
	defer func() { c.release(using) }()
	for _, source := range sources {
		if !source.Enabled || source.ChannelsGeneration == 0 {
			continue
		}
		entry, err := c.names(ctx, source, read)
		switch {
		case err == nil:
			using = append(using, entry)
			guides = append(guides, entry.names)
			continue
		case errors.Is(err, ErrNotFound):
			continue
		case !errors.Is(err, errGuideTooLarge):
			return GuideSuggestions{}, err
		}
		out.Partial = true
		if strings.TrimSpace(channel.GuideID) == "" {
			continue
		}
		keyed, err := read.GuideChannelsByKey(ctx, source.ID, BoundKey(strings.TrimSpace(channel.GuideID)))
		switch {
		case errors.Is(err, ErrNotFound):
		case err != nil:
			return GuideSuggestions{}, err
		default:
			guides = append(guides, NewGuideNames(source.ID, keyed))
		}
	}
	var sharedIn string
	if channel.Current.Match == GuideMatchSharedID {
		sharedIn = channel.Current.GuideSourceID
	}
	out.Items = SuggestGuideChannels(SuggestionFor{Name: channel.Name, GuideID: channel.GuideID, SharedIn: sharedIn}, limit, guides...)
	return out, nil
}

// names answers source's names, in use by the caller until release, built
// when none are kept for its channel list or a later one. The caller holds
// them from the moment it asks, while it waits for a build under way or for
// its own, until ctx ends.
func (c *GuideNamesCache) names(ctx context.Context, source GuideSource, read GuideChannelReader) (*guideNamesEntry, error) {
	c.init()
	c.mu.Lock()
	now := c.now()
	c.sweepLocked(now)
	entry := c.entries[source.ID]
	if entry == nil || entry.generation < source.ChannelsGeneration {
		var ok bool
		if entry, ok = c.startLocked(ctx, source, now, read); !ok {
			c.mu.Unlock()
			return nil, errGuideTooLarge
		}
	}
	entry.users++
	entry.lastUsed = now
	c.mu.Unlock()
	select {
	case <-entry.ready:
	case <-ctx.Done():
		c.release([]*guideNamesEntry{entry})
		return nil, ctx.Err()
	}
	// Set before ready closed, never after.
	if entry.err != nil {
		c.release([]*guideNamesEntry{entry})
		return nil, entry.err
	}
	return entry, nil
}

// startLocked starts the build of source's names when its estimate fits,
// counted at that estimate while it builds so another build cannot take its
// room; older names of the source no request uses give their room to it.
func (c *GuideNamesCache) startLocked(ctx context.Context, source GuideSource, now time.Time, read GuideChannelReader) (*guideNamesEntry, bool) {
	estimate := c.estimateLocked(source)
	if old := c.entries[source.ID]; old != nil && c.idleLocked(old) {
		c.dropLocked(source.ID)
	}
	if !c.roomLocked(estimate, source.ID) {
		return nil, false
	}
	c.dropLocked(source.ID)
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	entry := &guideNamesEntry{generation: source.ChannelsGeneration, ready: make(chan struct{}), lastUsed: now,
		counted: estimate, cancel: cancel}
	if c.entries == nil {
		c.entries = map[string]*guideNamesEntry{}
	}
	c.entries[source.ID] = entry
	c.used += estimate
	c.armSweepLocked()
	go c.build(ctx, source.ID, entry, read)
	return entry, true
}

// build reads and parses one guide source's names under the cache's one
// build turn, apart from the request that asked: one that stops waiting
// leaves it running for the next. Forget stops it.
func (c *GuideNamesCache) build(ctx context.Context, id string, entry *guideNamesEntry, read GuideChannelReader) {
	defer entry.cancel()
	select {
	case c.building <- struct{}{}:
	case <-ctx.Done():
		c.mu.Lock()
		defer c.mu.Unlock()
		defer close(entry.ready)
		c.discardLocked(id, entry)
		entry.err = ErrNotFound
		return
	}
	// The turn covers the read, the parse and the fit, so one guide's
	// channels and names are held at a time.
	defer func() { <-c.building }()
	readCtx, cancel := context.WithTimeout(ctx, guideNamesBuildTimeout)
	channels, err := read.AllGuideChannels(readCtx, id)
	cancel()
	var names *GuideNames
	if err == nil {
		names = NewGuideNames(id, channels)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	defer close(entry.ready)
	if entry.forgotten {
		// Off or deleted while it built: it offers nothing.
		c.discardLocked(id, entry)
		entry.err = ErrNotFound
		return
	}
	if err != nil {
		c.discardLocked(id, entry)
		entry.err = err
		return
	}
	if len(channels) > 0 {
		if c.perChannel == nil {
			c.perChannel = map[string]int64{}
		}
		c.perChannel[id] = max(1, names.Bytes()/int64(len(channels)))
	}
	// Decide the fit first: idle names are let go only for names kept.
	c.used -= entry.counted
	entry.counted = 0
	if c.entries[id] != entry && entry.users == 0 {
		// Replaced by a later list while it built, and no request waits.
		c.discardLocked(id, entry)
		return
	}
	// A build replaced by a later list while it built is used by its
	// requests, which asked before that list, when it fits; it stays
	// counted until they are done.
	if !c.roomLocked(names.Bytes(), id) {
		// Larger than it was counted at, and letting go of what is idle
		// would not make room: not kept. Its requests get the partial
		// answer, and its next read is counted at what it held.
		c.discardLocked(id, entry)
		entry.err = errGuideTooLarge
		return
	}
	c.used += names.Bytes()
	entry.counted, entry.names = names.Bytes(), names
}

// discardLocked takes names that hold nothing a request reads out of the
// cache, and their room with them.
func (c *GuideNamesCache) discardLocked(id string, entry *guideNamesEntry) {
	if c.entries[id] == entry {
		delete(c.entries, id)
	}
	c.used -= entry.counted
	entry.counted, entry.retired, entry.names = 0, false, nil
}

// release ends the caller's use of entries.
func (c *GuideNamesCache) release(entries []*guideNamesEntry) {
	if len(entries) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	for _, entry := range entries {
		entry.users--
		entry.lastUsed = now
		if entry.users == 0 && entry.retired {
			// Taken out of the cache while in use: its room is free now.
			c.used -= entry.counted
			entry.counted, entry.retired = 0, false
		}
	}
	c.evictLocked("")
}

// Forget lets go of a guide source's names, and stops their build: it was
// deleted or turned off.
func (c *GuideNamesCache) Forget(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry := c.entries[id]; entry != nil && entry.names == nil {
		entry.forgotten = true
		entry.cancel()
	}
	c.dropLocked(id)
	delete(c.perChannel, id)
}

// estimateLocked is what a guide source's names are counted at before they
// are built: by what its channels' names held when it was last read.
func (c *GuideNamesCache) estimateLocked(source GuideSource) int64 {
	per := c.perChannel[source.ID]
	if per == 0 {
		per = guideNamesBytesPerChannel
	}
	return per * int64(max(source.ChannelCount, 1))
}

// roomLocked makes room for bytes more, letting go of names no request
// uses, least recently used first; it reports false, letting go of
// nothing, when even that would not make room.
func (c *GuideNamesCache) roomLocked(bytes int64, keep string) bool {
	limit := c.maxBytes()
	if bytes > limit {
		return false
	}
	free := limit - c.used
	for id, entry := range c.entries {
		if id != keep && c.idleLocked(entry) {
			free += entry.counted
		}
	}
	if free < bytes {
		return false
	}
	for c.used+bytes > limit {
		if !c.evictOneLocked(keep) {
			return false
		}
	}
	return true
}

// evictLocked lets go of names no request uses, least recently used first,
// until the cache is within its bound.
func (c *GuideNamesCache) evictLocked(keep string) {
	for c.used > c.maxBytes() && c.evictOneLocked(keep) {
	}
}

func (c *GuideNamesCache) evictOneLocked(keep string) bool {
	var oldest string
	var at time.Time
	for id, entry := range c.entries {
		if id == keep || !c.idleLocked(entry) {
			continue
		}
		if oldest == "" || entry.lastUsed.Before(at) {
			oldest, at = id, entry.lastUsed
		}
	}
	if oldest == "" {
		return false
	}
	c.dropLocked(oldest)
	return true
}

// idleLocked reports built names no request is using.
func (c *GuideNamesCache) idleLocked(entry *guideNamesEntry) bool {
	if entry.users > 0 || entry.names == nil {
		return false
	}
	select {
	case <-entry.ready:
		return true
	default:
		return false
	}
}

// dropLocked takes a guide source's names out of the cache. A build under
// way finds it is no longer the cache's and keeps nothing; a request using
// them keeps them until it is done, and they stay counted until then.
func (c *GuideNamesCache) dropLocked(id string) {
	entry := c.entries[id]
	if entry == nil {
		return
	}
	delete(c.entries, id)
	if entry.users > 0 {
		entry.retired = true
		return
	}
	c.used -= entry.counted
	entry.counted = 0
}

// sweepLocked lets go of names no request has used for Idle.
func (c *GuideNamesCache) sweepLocked(now time.Time) {
	for id, entry := range c.entries {
		if c.idleLocked(entry) && now.Sub(entry.lastUsed) >= c.idle() {
			c.dropLocked(id)
		}
	}
}

// armSweepLocked has the cache swept once Idle has passed, so names no one
// asks for again are let go without a request. What is let go is decided
// by the times kept under the lock, never by which timer fired.
func (c *GuideNamesCache) armSweepLocked() {
	if c.swept {
		return
	}
	c.swept = true
	time.AfterFunc(c.idle(), func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.swept = false
		c.sweepLocked(c.now())
		if len(c.entries) > 0 {
			c.armSweepLocked()
		}
	})
}

// bytes is what the cache counts it holds.
func (c *GuideNamesCache) bytes() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.used
}

// kept reports whether a guide source's names are in the cache.
func (c *GuideNamesCache) kept(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.entries[id]
	return ok
}
