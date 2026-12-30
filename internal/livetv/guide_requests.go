package livetv

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"time"
)

// GuideRequestFloor is the least time between two refreshes of one guide
// source that the server asked for by itself. An administrator's own
// refresh is not held to it.
const GuideRequestFloor = 5 * time.Minute

// GuideRequests asks for a guide source to be refreshed soon, because
// something changed that only a refresh shows: an administrator mapped a
// channel by hand, or a lineup refresh added channels that a guide may
// know. Without it such a change waits for the guide source's own schedule,
// twelve hours by default.
//
// The server keeps no copy of a guide document, so the only way to give a
// channel its programs is to read the document again: a request queues an
// ordinary refresh of the whole guide source through GuideAdmin, which runs
// it through the job runner. Two things bound it. The job runner folds a
// request into a refresh already queued or running. And a guide source is
// refreshed on request at most once every GuideRequestFloor: a request
// inside the floor queues nothing now and is answered false, and is kept:
// one refresh runs when the floor ends, however many requests fell inside
// it, so a change made after the earlier refresh had already read the
// mappings still reaches the guide, GuideRequestFloor later at most. A
// hundred channels mapped by hand in a minute cost two refreshes, not a
// hundred.
//
// It is made by the server (Parts.GuideRequests) and reads Parts.GuideAdmin
// when called, so it does nothing in a build without a guide part.
//
// Who calls what:
//
//   - the guide part, from GuideAdmin.SetChannelGuide after it stored the
//     mapping: Request with the guide source the mapping names, and for a
//     mapping set back to automatic, RequestServing with the channel's live
//     source;
//   - the guide part, from GuideAdmin.UpdateGuideSource: RequestServing with
//     the live sources whose channels an edit of a scope, or turning a
//     limited guide source off, left to others, and the guide source itself;
//   - the source part, after a SourceStore.ApplyLineup that added a channel
//     or brought one back: RequestServing with that source, and the guide
//     sources an administrator chose for those brought back, once per
//     refresh, not per channel;
//   - the guide part, from GuideAdmin.ChannelsTurnedOn: RequestSettled with
//     the guide sources that could carry the channels turned on.
type GuideRequests struct {
	// Admin gives the guide part's service, or nil when there is none.
	Admin func() GuideAdmin
	// Now is the clock; time.Now when nil.
	Now func() time.Time
	// Context gives the context a kept request runs under when its floor
	// ends: the server's, which ends at shutdown. Background when nil.
	Context func() context.Context
	// After runs f once d has passed; time.AfterFunc when nil.
	After func(d time.Duration, f func())

	mu   sync.Mutex
	last map[string]time.Time
	// pending is when each kept request is to be made (keepLocked).
	pending map[string]time.Time
	// settling are the guide sources RequestSettled holds, asked for first
	// at settleFirst and last at settleLast; settleArmed, while a timer is
	// set for them.
	settling                map[string]bool
	settleFirst, settleLast time.Time
	settleArmed             bool
}

func (g *GuideRequests) now() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

// Request queues a refresh of one guide source, unless one was requested
// within GuideRequestFloor. It reports whether it queued one. A guide
// source that is turned off, or does not exist, is not refreshed. A request
// that finds a refresh of the source already running is not folded into
// it: one more refresh runs once it is over.
func (g *GuideRequests) Request(ctx context.Context, guideSourceID string) (bool, error) {
	if g == nil || g.Admin == nil || guideSourceID == "" {
		return false, nil
	}
	admin := g.Admin()
	if admin == nil {
		return false, nil
	}
	source, err := admin.GetGuideSource(ctx, guideSourceID)
	if err != nil || !source.Enabled {
		return false, ignoreNotFound(err)
	}
	now := g.now()
	g.mu.Lock()
	if at, asked := g.last[guideSourceID]; asked && now.Sub(at) < GuideRequestFloor {
		g.keepLocked(guideSourceID, GuideRequestFloor-now.Sub(at))
		g.mu.Unlock()
		return false, nil
	}
	if g.last == nil {
		g.last = map[string]time.Time{}
	}
	g.last[guideSourceID] = now
	g.mu.Unlock()
	job, err := admin.RefreshGuideSource(ctx, guideSourceID)
	if err != nil {
		// Not asked after all: the next request may try again.
		g.mu.Lock()
		delete(g.last, guideSourceID)
		g.mu.Unlock()
		return false, err
	}
	if job.State == JobRunning {
		// The job runner answered a refresh that was already running, which
		// may have read the lineup and the mappings before what this request
		// is for. One more runs after it, whatever the floor: the request is
		// kept, and asked again every GuideTrailingWait until it starts a
		// refresh of its own.
		g.mu.Lock()
		delete(g.last, guideSourceID)
		g.keepLocked(guideSourceID, GuideTrailingWait)
		g.mu.Unlock()
	}
	return true, nil
}

// GuideTrailingWait is how often a request that found its guide source's
// refresh already running asks again, until that refresh is over and one
// of its own starts.
const GuideTrailingWait = 15 * time.Second

// keepLocked arranges the one refresh that runs when the floor ends, for
// every request that fell inside it, or sooner when wait asks for sooner
// than the one already kept: the kept request is made at the earlier time,
// and the timer of the later one, which cannot be stopped, asks nothing.
// The caller holds g.mu.
func (g *GuideRequests) keepLocked(guideSourceID string, wait time.Duration) {
	due := g.now().Add(wait)
	if at, kept := g.pending[guideSourceID]; kept && !at.After(due) {
		return
	}
	if g.pending == nil {
		g.pending = map[string]time.Time{}
	}
	g.pending[guideSourceID] = due
	g.after(wait, func() {
		g.mu.Lock()
		if at, kept := g.pending[guideSourceID]; !kept || !at.Equal(due) {
			// Made already at an earlier time, or kept again for one.
			g.mu.Unlock()
			return
		}
		delete(g.pending, guideSourceID)
		g.mu.Unlock()
		ctx := g.context()
		if ctx.Err() != nil {
			return
		}
		// Its own failure is the next request's or the schedule's to cover.
		_, _ = g.Request(ctx, guideSourceID)
	})
}

func (g *GuideRequests) after(d time.Duration, f func()) {
	if g.After != nil {
		g.After(d, f)
		return
	}
	time.AfterFunc(d, f)
}

// context is the context a request made later runs under.
func (g *GuideRequests) context() context.Context {
	if g.Context != nil {
		if given := g.Context(); given != nil {
			return given
		}
	}
	return context.Background()
}

// Bounds of RequestSettled.
const (
	// GuideSettleWait is how long RequestSettled waits for no more
	// requests before it asks.
	GuideSettleWait = 5 * time.Second
	// GuideSettleMost is the longest it holds a request that more keep
	// following.
	GuideSettleMost = 30 * time.Second
)

// RequestSettled is Request for each of guideSourceIDs, made once requests
// have stopped coming for GuideSettleWait, and GuideSettleMost after the
// first at the latest. An administrator turning channels on group by
// group asks each guide source once, not once a group: a request that
// found its source's refresh running would otherwise ask for another after
// it, and one inside the floor for another when the floor ends. It returns
// at once.
func (g *GuideRequests) RequestSettled(guideSourceIDs []string) {
	if g == nil || g.Admin == nil || len(guideSourceIDs) == 0 {
		return
	}
	now := g.now()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.settling == nil {
		g.settling = map[string]bool{}
	}
	if len(g.settling) == 0 {
		g.settleFirst = now
	}
	g.settleLast = now
	for _, id := range guideSourceIDs {
		if id != "" {
			g.settling[id] = true
		}
	}
	if !g.settleArmed {
		g.settleArmed = true
		g.after(GuideSettleWait, g.settled)
	}
}

// settled asks for the guide sources RequestSettled holds once they have
// settled, or waits on.
func (g *GuideRequests) settled() {
	g.mu.Lock()
	now := g.now()
	if wait := min(g.settleLast.Add(GuideSettleWait).Sub(now), g.settleFirst.Add(GuideSettleMost).Sub(now)); wait > 0 {
		g.after(wait, g.settled)
		g.mu.Unlock()
		return
	}
	ids := slices.Sorted(maps.Keys(g.settling))
	clear(g.settling)
	g.settleArmed = false
	g.mu.Unlock()
	ctx := g.context()
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		// Its own failure is the next request's or the schedule's to cover.
		_, _ = g.Request(ctx, id)
	}
}

// RequestServing is Request for every guide source that is turned on and
// serves one of the live sources (GuideScope.Serves), and for those of also,
// each once. It reports how many refreshes it queued, and the first error it
// met.
func (g *GuideRequests) RequestServing(ctx context.Context, liveSourceIDs []string, also ...string) (int, error) {
	if g == nil || g.Admin == nil {
		return 0, nil
	}
	admin := g.Admin()
	if admin == nil {
		return 0, nil
	}
	sources, err := admin.ListGuideSources(ctx)
	if err != nil {
		return 0, err
	}
	queued := 0
	var first error
	for _, source := range sources {
		if !slices.Contains(also, source.ID) && !slices.ContainsFunc(liveSourceIDs, source.Scope.Serves) {
			continue
		}
		ok, err := g.Request(ctx, source.ID)
		if ok {
			queued++
		}
		if err != nil && first == nil {
			first = err
		}
	}
	return queued, first
}

func ignoreNotFound(err error) error {
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}
