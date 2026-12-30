package handlers

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// What an admin request may spend on timelines before it answers. The server
// stops writing a response two minutes after it read the request, so every
// budget stays well under that: a request that outlives it answers nobody.
const (
	// tvRebuildBudget bounds the rebuild, or the preview, of one channel's
	// timeline.
	tvRebuildBudget = 20 * time.Second
	// tvBulkRebuildBudget bounds all the rebuilds of one write that turns
	// several channels on.
	tvBulkRebuildBudget = 45 * time.Second
	// tvConcurrentRebuilds is how many requests rebuild or preview timelines
	// at a time. Each holds a database connection while it does.
	tvConcurrentRebuilds = 2
	// tvCountBudget bounds a count-only preview, which is one statement.
	tvCountBudget = 5 * time.Second
	// tvConcurrentCounts is how many count-only previews run at a time.
	tvConcurrentCounts = 4
)

// errTVRebuildSkipped means a timeline was not rebuilt in the request: the
// server was rebuilding as many as it does at once, or the request's budget
// was spent.
var errTVRebuildSkipped = errors.New("tv: rebuild left to a background run")

// tvRebuildOutcome is how one channel's rebuild in a request ended.
type tvRebuildOutcome struct {
	result tv.MaterializeResult
	// err is nil for a finished build, tv.ErrNotFound for a channel that has
	// no rule or no longer exists, and anything else for a build that did
	// not finish.
	err error
}

// warnings are what the administrator is told about the channel's timeline.
// A channel without a rule has none to build, and nothing to be told.
func (o tvRebuildOutcome) warnings() []tv.ScheduleWarning {
	switch {
	case errors.Is(o.err, tv.ErrNotFound):
		return nil
	case o.err != nil:
		return []tv.ScheduleWarning{tv.WarningScheduleNotBuilt}
	}
	return o.result.ScheduleWarnings()
}

// changedTVSchedules lists, in the order of channelIDs, the channels whose
// rebuild finished and changed what a viewer of the guide sees.
func changedTVSchedules(channelIDs []string, rebuilt map[string]tvRebuildOutcome) []string {
	var changed []string
	for _, id := range channelIDs {
		if outcome := rebuilt[id]; outcome.err == nil && outcome.result.Changed() {
			changed = append(changed, id)
		}
	}
	return changed
}

// acquireRebuild takes one of the places for a request that rebuilds or
// previews timelines, without waiting. release gives it back.
func (h *TVAdminHandler) acquireRebuild() (release func(), ok bool) {
	select {
	case h.rebuilds <- struct{}{}:
		return func() { <-h.rebuilds }, true
	default:
		return nil, false
	}
}

// rebuildAll brings each channel's timeline in line with its rule, one after
// the other, spending at most budget in all and h.rebuildBudget on each. The
// rebuilds outlive the client: the write is stored, and a client that went
// away still gets its guide; the budget is what bounds them.
//
// A channel that is not rebuilt, because the budget ran out, the server was
// rebuilding as many timelines as it does at once, or the build failed, is
// left to a background run, which is started.
func (h *TVAdminHandler) rebuildAll(ctx context.Context, channelIDs []string, budget time.Duration) map[string]tvRebuildOutcome {
	return h.rebuildWith(ctx, channelIDs, budget, (*tv.Materializer).Materialize)
}

// rebuildWith is rebuildAll with the build that brings each timeline in line.
func (h *TVAdminHandler) rebuildWith(ctx context.Context, channelIDs []string, budget time.Duration,
	build func(*tv.Materializer, context.Context, string, time.Time) (tv.MaterializeResult, error)) map[string]tvRebuildOutcome {
	out := make(map[string]tvRebuildOutcome, len(channelIDs))
	if len(channelIDs) == 0 {
		return out
	}
	left := false
	defer func() {
		if left && h.startSchedules != nil {
			h.startSchedules()
		}
	}()
	release, ok := h.acquireRebuild()
	if !ok || h.materializer == nil {
		if ok {
			release()
		}
		slog.WarnContext(ctx, "TV channel schedules not rebuilt in the request; left to a background run", "component", "tv",
			"channels", len(channelIDs), "busy", !ok)
		for _, id := range channelIDs {
			out[id] = tvRebuildOutcome{err: errTVRebuildSkipped}
		}
		left = true
		return out
	}
	defer release()

	all, cancel := context.WithTimeout(context.WithoutCancel(ctx), budget)
	defer cancel()
	for _, id := range channelIDs {
		if all.Err() != nil {
			out[id] = tvRebuildOutcome{err: errTVRebuildSkipped}
			left = true
			continue
		}
		one, cancelOne := context.WithTimeout(all, h.rebuildBudget)
		result, err := build(h.materializer, one, id, h.now())
		cancelOne()
		out[id] = tvRebuildOutcome{result: result, err: err}
		if err != nil && !errors.Is(err, tv.ErrNotFound) {
			left = true
			slog.WarnContext(ctx, "TV channel schedule not rebuilt after an admin write; left to a background run", "component", "tv",
				"tv_channel_id", id, "error", err)
		}
	}
	return out
}

// PreviewAdminTVScheduleRule answers what edit would schedule from now on, on
// a channel that has aired nothing, and writes nothing. The selector is
// checked as a rule write checks it. A preview takes one of the places
// rebuilds take and the time one rebuild may: with none free, or out of
// time, it answers tv.ErrBusy.
//
// With opts.CountOnly it counts the titles the rule selects and lays nothing
// out: one statement, which takes none of the rebuilds' places. It has
// places and a budget of its own (tvConcurrentCounts, tvCountBudget) and
// answers tv.ErrBusy past either.
func (h *TVAdminHandler) PreviewAdminTVScheduleRule(ctx context.Context, edit tv.RuleEdit, opts tv.PreviewOptions) (tv.RulePreview, error) {
	if edit.Seed == nil {
		// A preview stores nothing, so it has no seed to keep or to draw.
		edit.Seed = new(int64)
	}
	rule, err := h.ruleOf(ctx, "", edit, nil)
	if err != nil {
		return tv.RulePreview{}, err
	}
	if opts.CountOnly {
		return h.countTVTitles(ctx, rule)
	}
	release, ok := h.acquireRebuild()
	if !ok || h.materializer == nil {
		if ok {
			release()
		}
		return tv.RulePreview{}, tv.ErrBusy
	}
	defer release()
	// Unlike a rebuild, a preview is of no use to a client that went away.
	ctx, cancel := context.WithTimeout(ctx, h.rebuildBudget)
	defer cancel()
	preview, err := h.materializer.Preview(ctx, rule, h.now(), opts)
	if err != nil && ctx.Err() != nil {
		return tv.RulePreview{}, tv.ErrBusy
	}
	return preview, err
}

// countTVTitles answers how many movies and series a validated rule selects.
func (h *TVAdminHandler) countTVTitles(ctx context.Context, rule tv.Rule) (tv.RulePreview, error) {
	content, err := tv.ParseRuleContent(rule.Selector)
	if err != nil || h.materializer == nil {
		return tv.RulePreview{}, err
	}
	select {
	case h.counts <- struct{}{}:
		defer func() { <-h.counts }()
	default:
		return tv.RulePreview{}, tv.ErrBusy
	}
	return h.countTVTitlesHeld(ctx, content.Content)
}

// countTVTitlesHeld counts for a caller that holds one of the counts' places.
func (h *TVAdminHandler) countTVTitlesHeld(ctx context.Context, content tv.Content) (tv.RulePreview, error) {
	ctx, cancel := context.WithTimeout(ctx, h.countBudget)
	defer cancel()
	movies, series, err := h.materializer.CountTitles(ctx, content)
	if err != nil {
		if ctx.Err() != nil {
			return tv.RulePreview{}, tv.ErrBusy
		}
		return tv.RulePreview{}, err
	}
	now := h.now().UTC().Truncate(time.Second)
	return tv.RulePreview{CountOnly: true, Titles: movies + series, Movies: movies, Series: series, From: now, To: now.Add(tv.PreviewWindow)}, nil
}
