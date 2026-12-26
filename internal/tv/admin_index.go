package tv

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unique"

	"github.com/jackc/pgx/v5"
)

// The admin channel list is read from an index of every channel, held as
// the viewers' shared base is held (lineupBase): one snapshot of the
// lineup, laid out by the lineup's own order (compareKeys) and searched by
// the lineup's own search (lineupSearch), so an administrator's list is in
// the order and answers the search a viewer's does, by construction and not
// by a second copy of either rule.
//
// It differs from the viewers' base in what it holds: every channel of
// every source, the ones turned off and the ones a source no longer lists
// included, and of each only what a list filters, orders and searches by
// (id, source, number, name, call sign, on or off, when it was created).
// The rows a page shows are read from the database by id when the page is
// asked for, so what is shown is never the index's copy.

// Bounds of the admin channel index.
const (
	// AdminIndexTTL is the longest an index is served without being read
	// again. It is a backstop: every write that changes a channel, a
	// collection or a source publishes a cue that drops the index at once.
	AdminIndexTTL = LineupCacheTTL
	// AdminIndexMaxBytes is the most an index may hold and be kept. One
	// that holds more is used for the read that built it and let go, so
	// every read builds it again: slow, never wrong, and never at the
	// viewers' cost, since it is counted apart from the lineup cache and
	// takes nothing from that cache's budget. At about 480 bytes a channel
	// it keeps an index of half a million channels.
	AdminIndexMaxBytes = 256 << 20
	// AdminIndexIdle is how long an index is kept after the last read of
	// it: an administrator who leaves the list gives its memory back.
	AdminIndexIdle = 2 * time.Minute
	// adminIndexRebuildDelay is how long after a cue a warm index is built
	// again in the background. A refresh of a large source publishes many
	// cues; the build waits for them to stop.
	adminIndexRebuildDelay = 300 * time.Millisecond
	// adminIndexBuildTimeout bounds one build.
	adminIndexBuildTimeout = time.Minute
	// adminIndexEntryBytes is what one channel costs beside its strings:
	// its place in the three orders, its mark, and its part of the search
	// index's bookkeeping. The strings and the Channel itself are counted
	// by channelBytes.
	adminIndexEntryBytes = 40
)

// adminIndex is one snapshot of every channel.
type adminIndex struct {
	// base holds the channels in lineup order with the collections and
	// their members, and the search index: a place is a channel's rank by
	// number.
	base *lineupBase
	// enabled is how many of the channels are turned on.
	enabled int
	// collected marks the places some collection holds.
	collected []uint64
	// byName and byCreated are the places in the two other orders. They
	// are built with the index, not by the first read that asks for one:
	// at two hundred thousand channels an order is a tenth of a second.
	byName, byCreated []int32
	// bytes is what the index holds beside its base: its orders and
	// collected.
	bytes int
	// mostly is what each channel mostly shows, once a list is narrowed by it.
	mostly adminMostly
}

// cost is what the index holds now.
func (x *adminIndex) cost() int {
	return x.bytes + x.base.cost()
}

func (x *adminIndex) channel(place int32) *Channel { return &x.base.channels[place] }

// nameOrder is the places by name as the lineup compares names
// (compareNames), then id.
func (x *adminIndex) nameOrder() []int32 { return x.byName }

// createdOrder is the places oldest first, then id.
func (x *adminIndex) createdOrder() []int32 { return x.byCreated }

// layOut builds the two orders. By name is compareNames on names folded
// once each, not at every comparison.
func (x *adminIndex) layOut() {
	n := len(x.base.channels)
	lower := make([]string, n)
	for i := range x.base.channels {
		lower[i] = strings.ToLower(x.base.channels[i].Name)
	}
	x.byName = x.sorted(func(a, b int32) int {
		ca, cb := x.channel(a), x.channel(b)
		return cmp.Or(cmp.Compare(lower[a], lower[b]), cmp.Compare(ca.Name, cb.Name), cmp.Compare(ca.ID, cb.ID))
	})
	x.byCreated = x.sorted(func(a, b int32) int {
		ca, cb := x.channel(a), x.channel(b)
		return cmp.Or(ca.CreatedAt.Compare(cb.CreatedAt), cmp.Compare(ca.ID, cb.ID))
	})
}

func (x *adminIndex) sorted(compare func(a, b int32) int) []int32 {
	order := make([]int32, len(x.base.channels))
	for i := range order {
		order[i] = int32(i)
	}
	slices.SortFunc(order, compare)
	return order
}

// readAdminIndex reads the index in one snapshot.
func (r *Repository) readAdminIndex(ctx context.Context) (*adminIndex, error) {
	var (
		channels    []Channel
		collections []Collection
		members     []CollectionChannel
	)
	err := r.snapshot(ctx, func(tx *Repository) error {
		// A source's id is one string however many channels it has.
		sources := map[string]string{}
		rows, err := tx.db.Query(ctx, `SELECT id, source_id, number, name, callsign, enabled, created_at, source_group, present,
			program_kind, source_id = ANY (ARRAY(SELECT s.id FROM tv_sources s WHERE NOT s.infer_program_kinds)) FROM tv_channels`)
		if err != nil {
			return storeError(err)
		}
		channels, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (Channel, error) {
			var c Channel
			if err := row.Scan(&c.ID, &c.SourceID, &c.Number, &c.Name, &c.Callsign, &c.Enabled, &c.CreatedAt, &c.SourceGroup, &c.Present,
				&c.ProgramKind, &c.KindsStatedOnly); err != nil {
				return Channel{}, err
			}
			if kept, ok := sources[c.SourceID]; ok {
				c.SourceID = kept
			} else {
				sources[c.SourceID] = c.SourceID
			}
			// So is a group, as scanChannel reads it.
			if c.SourceID == ScheduledSourceID {
				c.SourceGroup = ""
			} else if c.SourceGroup != "" {
				c.SourceGroup = unique.Make(c.SourceGroup).Value()
			}
			return c, nil
		})
		if err != nil {
			return storeError(err)
		}
		if collections, err = tx.ListCollections(ctx, CollectionFilter{All: true}); err != nil {
			return err
		}
		members, err = tx.ListAllCollectionChannels(ctx)
		return err
	})
	if err != nil {
		return nil, err
	}
	x := &adminIndex{base: newLineupBaseOf(channels, collections, members, false, false)}
	n := len(x.base.channels)
	x.collected = make([]uint64, (n+63)/64)
	for _, places := range x.base.members {
		for _, place := range places {
			x.collected[place/64] |= 1 << (place % 64)
		}
	}
	for i := range x.base.channels {
		if x.base.channels[i].Enabled {
			x.enabled++
		}
	}
	x.layOut()
	// The index map, the marks and the two orders.
	x.bytes = n*(adminIndexEntryBytes+2*4) + len(x.collected)*8
	return x, nil
}

// AdminChannels reads the admin channel list. It keeps the index between
// reads when told to (Keep), which a server does once cues reach it: a kept
// index is only as fresh as the cues that drop it.
//
// It owns everything the index starts: its builds, the timer that builds a
// warm index again after a cue, and the timer that lets an idle one go.
// Close ends them all.
type AdminChannels struct {
	repo *Repository
	now  func() time.Time
	// read builds an index; readAdminIndex unless a test sets it.
	read func(ctx context.Context) (*adminIndex, error)

	keep atomic.Bool
	// builds counts the builds started, for the tests and the log.
	builds atomic.Int64

	mu sync.Mutex
	// maxBytes is the most an index may hold and be kept, and rebuildDelay
	// how long after a drop a warm one is built again.
	maxBytes     int
	rebuildDelay time.Duration
	// epoch counts the drops: an index, or a build, of an earlier epoch
	// may predate a write.
	epoch    uint64
	kept     *adminIndex
	keptAt   time.Time
	building *adminBuild
	// running are the builds in progress, the superseded ones that a
	// reader still waits for among them: Close cancels them all.
	running  map[*adminBuild]struct{}
	lastRead time.Time
	// overBound is set when the last build held more than maxBytes: a cue
	// then builds nothing in the background, since it could not be kept.
	overBound bool
	closed    bool
	// rebuild builds a warm index again a moment after a drop, and idle
	// lets a kept one go when nobody reads it.
	rebuild, idle *time.Timer
}

// adminBuild is one build of the index and those waiting for it.
type adminBuild struct {
	epoch  uint64
	done   chan struct{}
	cancel context.CancelFunc
	// held is set for a build a reader was promised whatever follows: a
	// drop does not cancel it. Its result is answered, and kept only if no
	// drop came.
	held  bool
	index *adminIndex
	err   error
}

// NewAdminChannels reads the admin channel list of repo's database. Until
// Keep it holds nothing between reads and starts no timer.
func NewAdminChannels(repo *Repository) *AdminChannels {
	a := &AdminChannels{repo: repo, now: time.Now, maxBytes: AdminIndexMaxBytes, rebuildDelay: adminIndexRebuildDelay,
		running: map[*adminBuild]struct{}{}}
	if repo != nil {
		a.read = repo.readAdminIndex
	}
	return a
}

// Keep lets the index be kept between reads. Call it only where every
// write's cue reaches Drop: this server's before it is published
// (Events.OnPublish), the other servers' through the hub (WatchLineupCues).
// Whoever calls it calls Close when the server stops.
func (a *AdminChannels) Keep() {
	// A projector made without NewProjector has no index to keep.
	if a != nil {
		a.keep.Store(true)
	}
}

// Close lets go of the index and ends what it started: the timers are
// stopped and every build in progress is canceled. A read after Close
// still answers, from a build of its own that is not kept.
func (a *AdminChannels) Close() {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.closed = true
	a.keep.Store(false)
	a.kept = nil
	a.epoch++
	if a.rebuild != nil {
		a.rebuild.Stop()
	}
	if a.idle != nil {
		a.idle.Stop()
	}
	for build := range a.running {
		build.cancel()
	}
}

// warmLocked reports that the list was read lately enough for its index to
// be worth holding.
func (a *AdminChannels) warmLocked() bool {
	return !a.lastRead.IsZero() && a.now().Sub(a.lastRead) < AdminIndexIdle
}

// Drop tells the index that a channel, a collection or a source changed:
// what is kept is let go, and a build in progress is canceled unless a
// reader holds it, since it may predate the change. If the list was read
// lately, and its index is one that can be kept, it is built again in the
// background a moment later, so the next read does not wait for it.
func (a *AdminChannels) Drop() {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.dropLocked()
}

func (a *AdminChannels) dropLocked() {
	a.epoch++
	a.kept = nil
	if build := a.building; build != nil && !build.held {
		build.cancel()
		a.building = nil
	}
	if a.closed || !a.keep.Load() || a.overBound || !a.warmLocked() {
		return
	}
	if a.rebuild != nil {
		a.rebuild.Stop()
	}
	a.rebuild = time.AfterFunc(a.rebuildDelay, func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		// Nobody has read the list for a while, or it is closed, or a
		// reader already asked: nothing to build behind anyone.
		if a.closed || !a.keep.Load() || a.overBound || !a.warmLocked() || a.kept != nil {
			return
		}
		if a.building == nil || a.building.epoch != a.epoch {
			a.startLocked(context.Background(), false)
		}
	})
}

// dropIndex lets go of x if it is the index kept: a read found it too far
// behind the database to answer from.
func (a *AdminChannels) dropIndex(x *adminIndex) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.kept == x {
		a.dropLocked()
	}
}

// index returns an index no older than the last drop the caller could have
// seen. Concurrent callers share one build; a caller whose context ends
// stops waiting, and the build goes on for the others: it runs on a context
// of its own, never the first caller's.
func (a *AdminChannels) index(ctx context.Context) (*adminIndex, error) {
	for attempt := 0; ; attempt++ {
		// A reader who has left is built nothing: the build would run to
		// its own limit behind nobody.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		a.mu.Lock()
		a.touchLocked()
		if a.kept != nil && a.now().Sub(a.keptAt) < AdminIndexTTL {
			x := a.kept
			a.mu.Unlock()
			return x, nil
		}
		a.kept = nil
		build := a.building
		if build == nil || build.epoch != a.epoch {
			// None in progress, or one that began before a write this
			// caller may have made: it is not waited for. After two
			// builds lost to drops, the third is held for this reader,
			// so a source that never stops changing cannot hold a read
			// for ever.
			build = a.startLocked(ctx, attempt >= 2)
		} else if attempt >= 2 {
			build.held = true // another reader's, held for this one all the same
		}
		a.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-build.done:
		}
		a.mu.Lock()
		superseded, held := build.epoch != a.epoch, build.held
		a.mu.Unlock()
		switch {
		case build.err == nil && (!superseded || held):
			return build.index, nil
		case superseded && attempt < 2:
			// A drop during the build: it was canceled, or holds what
			// may predate the write. Read again.
			continue
		case build.err != nil:
			return nil, build.err
		default:
			return build.index, nil
		}
	}
}

// touchLocked notes a read and puts off letting the index go.
func (a *AdminChannels) touchLocked() {
	a.lastRead = a.now()
	a.armIdleLocked()
}

// armIdleLocked sets the timer that lets a kept index go once nobody has
// read the list for AdminIndexIdle. It is set again whenever an index is
// kept, so no index is ever kept with nothing to let it go.
func (a *AdminChannels) armIdleLocked() {
	if a.closed || !a.keep.Load() {
		return
	}
	if a.idle != nil {
		a.idle.Stop()
	}
	a.idle = time.AfterFunc(AdminIndexIdle, func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if !a.warmLocked() {
			a.kept = nil
			if a.rebuild != nil {
				a.rebuild.Stop()
			}
		}
	})
}

// grew is told that the index kept holds more than it did: its search index
// was built, or a search's ranking kept. The rankings are given the room the
// bound has left beside everything else, and are the first thing to go: an
// index that is past the bound without them is let go, and one that is past
// it only with them lets them go.
func (a *AdminChannels) grew(x *adminIndex) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.kept != x {
		return
	}
	a.roomLocked(x)
	if x.cost() > a.maxBytes {
		a.kept, a.overBound = nil, true
		slog.Warn("TV admin channel index grew too large to keep; every read of the admin channel list builds it again",
			"component", "tv", "bytes", x.cost(), "limit_bytes", a.maxBytes, "channels", len(x.base.channels))
	}
}

// roomLocked gives x's rankings the bytes the bound has left once
// everything else x holds is counted, and lets go the rankings already kept
// if they are more than that. The caller holds a.mu.
func (a *AdminChannels) roomLocked(x *adminIndex) {
	search := x.base.search
	room := max(a.maxBytes-(x.cost()-int(search.recentBytes.Load())), 0)
	search.room.Store(int64(room))
	if int(search.recentBytes.Load()) > room {
		search.dropRecent()
	}
}

// startLocked starts a build for the current epoch. It runs on a context of
// its own, shared by every reader who asks meanwhile; once the index is
// closed it is the build of the one read that asked (reader), shared with
// nobody and ended when that read ends. The caller holds a.mu.
func (a *AdminChannels) startLocked(reader context.Context, held bool) *adminBuild {
	parent := context.Background()
	if a.closed {
		parent, held = reader, true
	}
	ctx, cancel := context.WithTimeout(parent, adminIndexBuildTimeout)
	build := &adminBuild{epoch: a.epoch, done: make(chan struct{}), cancel: cancel, held: held}
	if !a.closed {
		a.building = build
	}
	a.running[build] = struct{}{}
	a.builds.Add(1)
	go func() {
		defer cancel()
		started := time.Now()
		func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					build.err = fmt.Errorf("tv: admin channel index: %v", recovered)
				}
			}()
			build.index, build.err = a.read(ctx)
		}()
		a.mu.Lock()
		delete(a.running, build)
		if a.building == build {
			a.building = nil
		}
		switch {
		case build.err != nil:
			if !errors.Is(build.err, context.Canceled) {
				slog.WarnContext(ctx, "TV admin channel index could not be built", "component", "tv", "error", build.err)
			}
		case a.closed || build.epoch != a.epoch || !a.keep.Load():
			// May predate a write, or nothing is kept: answered, not kept.
		case build.index.cost() > a.maxBytes:
			a.overBound = true
			slog.WarnContext(ctx, "TV admin channel index is too large to keep; every read of the admin channel list builds it again",
				"component", "tv", "bytes", build.index.cost(), "limit_bytes", a.maxBytes, "channels", len(build.index.base.channels))
		case !a.warmLocked():
			// Built behind a list nobody reads any more: not held.
			a.overBound = false
		default:
			a.overBound = false
			x := build.index
			a.kept, a.keptAt = x, a.now()
			// What it builds later counts too: its search index and the
			// rankings it keeps, which get no more room than the bound
			// has left.
			a.roomLocked(x)
			grew := func() { a.grew(x) }
			x.base.grew.Store(&grew)
			a.armIdleLocked()
			slog.DebugContext(ctx, "TV admin channel index built", "component", "tv", "channels", len(x.base.channels),
				"bytes", x.cost(), "duration_ms", time.Since(started).Milliseconds())
		}
		a.mu.Unlock()
		close(build.done)
	}()
	return build
}
