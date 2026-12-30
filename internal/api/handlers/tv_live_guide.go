package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/epg"
	"github.com/Silo-Server/silo-server/internal/taskmanager"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// TVLiveGuide is livetv.GuideAdmin: what the admin guide routes call. Its
// writes announce tv.source_updated, and a change to what a channel's guide
// row shows announces tv.guide_changed for that channel. A refresh runs as
// a job of the live core's job runner, whoever asks for it.
type TVLiveGuide struct {
	Store     *epg.Store
	Refresher livetv.GuideRefresher
	Jobs      livetv.Jobs
	// Events may be nil: nothing is announced.
	Events *tv.Events
	Logger *slog.Logger
	// Requests asks for guide refreshes the server needs by itself, at
	// most once every livetv.GuideRequestFloor a source. Nil asks none.
	Requests *livetv.GuideRequests

	// names keeps the guide sources' names suggestions read.
	names livetv.GuideNamesCache

	// turn lets one refresh run at a time (refreshWork).
	turnOnce sync.Once
	turn     chan struct{}
}

var _ livetv.GuideAdmin = (*TVLiveGuide)(nil)

// ChannelsTurnedOn is livetv.GuideAdmin.ChannelsTurnedOn. It asks for the
// refreshes of the guide sources that could publish the channels' programs
// (epg.Store.GuideSourcesFor), made once channels stop being turned on
// (GuideRequests.RequestSettled), so a burst is one refresh a source.
func (g *TVLiveGuide) ChannelsTurnedOn(ctx context.Context, turned livetv.TurnedOn) {
	channelIDs := turned.ChannelIDs
	wholeSource := turned.All || len(turned.Sources) > 0
	if wholeSource {
		shown, err := g.Store.ShownChannelsOf(ctx, turned.Sources, turned.All)
		if err != nil {
			g.logger().WarnContext(ctx, "the channels of sources turned on were not read; the scheduled passes give them their guide",
				"component", "tv", "error", err)
		}
		channelIDs = append(slices.Clone(channelIDs), shown...)
		slices.Sort(channelIDs)
		channelIDs = slices.Compact(channelIDs)
	}
	if len(channelIDs) == 0 {
		return
	}
	if sources, err := g.Store.GuideSourcesFor(ctx, channelIDs, wholeSource); err != nil {
		g.logger().WarnContext(ctx, "the guide sources of channels turned on were not read; their scheduled refresh publishes them",
			"component", "tv", "error", err)
	} else {
		g.Requests.RequestSettled(sources)
	}
}

func (g *TVLiveGuide) ListGuideSources(ctx context.Context) ([]livetv.GuideSource, error) {
	return g.Store.ListGuideSources(ctx)
}

func (g *TVLiveGuide) GetGuideSource(ctx context.Context, id string) (livetv.GuideSource, error) {
	return g.Store.GetGuideSource(ctx, id)
}

func (g *TVLiveGuide) CreateGuideSource(ctx context.Context, edit livetv.GuideSourceEdit) (livetv.GuideSource, error) {
	source, err := g.Store.CreateGuideSource(ctx, edit)
	if err == nil {
		g.Events.SourceUpdated(ctx, tv.UpdatedGuideSource, source.ID, false)
	}
	return source, err
}

func (g *TVLiveGuide) UpdateGuideSource(ctx context.Context, id string, revision int64, edit livetv.GuideSourceEdit) (livetv.GuideSource, error) {
	source, change, err := g.Store.UpdateGuideSourceScope(ctx, id, revision, edit)
	if err != nil {
		return source, err
	}
	if !source.Enabled {
		// Its names offer nothing while it is off.
		g.names.Forget(id)
	}
	g.Events.SourceUpdated(ctx, tv.UpdatedGuideSource, source.ID, false)
	if len(change.Released) > 0 {
		g.scheduleChanged(ctx, change.Released)
	}
	// A limited guide source goes before the others only while it is on, so one
	// read while it was off has channels to take now, and one turned off
	// leaves its own to them.
	if change.Changed || len(change.Freed) > 0 || edit.Enabled != nil && *edit.Enabled && source.Scope.Limited {
		if _, err := g.Requests.RequestServing(ctx, change.Freed, id); err != nil {
			g.logger().WarnContext(ctx, "the guides were not asked to refresh after an edit of a guide source; one with no schedule needs a refresh by hand",
				"component", "tv", "guide_source_id", id, "error", err)
		}
	}
	return source, nil
}

func (g *TVLiveGuide) DeleteGuideSource(ctx context.Context, id string, revision int64) error {
	channels, err := g.Store.DeleteGuideSourceChannels(ctx, id, revision)
	if err != nil {
		return err
	}
	g.names.Forget(id)
	g.Events.SourceUpdated(ctx, tv.UpdatedGuideSource, id, true)
	g.scheduleChanged(ctx, channels)
	return nil
}

// scheduleChanged tells viewers the schedules of channelIDs changed: by
// name, or for more than a cue names, as their live sources in one cue.
func (g *TVLiveGuide) scheduleChanged(ctx context.Context, channelIDs []string) {
	if len(channelIDs) > tv.MaxCueIDs {
		sources, err := g.Store.LiveSourcesOf(ctx, channelIDs)
		if err == nil {
			g.Events.SourceSchedulesChanged(ctx, sources...)
			return
		}
		g.logger().WarnContext(ctx, "the sources of channels whose schedules changed were not read; the channels are told by name",
			"component", "tv", "channels", len(channelIDs), "error", err)
	}
	g.Events.ScheduleChanged(ctx, channelIDs)
}

// RefreshGuideSource is livetv.GuideAdmin.RefreshGuideSource. It runs for a
// source that is turned off too: an administrator reads a source before
// turning it on.
func (g *TVLiveGuide) RefreshGuideSource(ctx context.Context, id string) (livetv.Job, error) {
	if _, err := g.Store.GetGuideSource(ctx, id); err != nil {
		return livetv.Job{}, err
	}
	if g.Jobs == nil || g.Refresher == nil {
		return livetv.Job{}, livetv.ErrNotAvailable
	}
	return g.Jobs.Start(livetv.JobGuideRefresh, id, g.refreshWork(id, false)), nil
}

// ForceRefreshGuideSource is livetv.GuideAdmin.ForceRefreshGuideSource:
// the administrator's word is recorded in the audit log, and a refresh is
// queued that publishes what it reads past the shrink gate. The force is
// that job's alone (livetv.Job.Forced).
func (g *TVLiveGuide) ForceRefreshGuideSource(ctx context.Context, id string) (livetv.Job, error) {
	if g.Jobs == nil || g.Refresher == nil {
		return livetv.Job{}, livetv.ErrNotAvailable
	}
	if err := g.Store.RecordForcedRefresh(ctx, id); err != nil {
		return livetv.Job{}, err
	}
	return g.Jobs.StartForced(livetv.JobGuideRefresh, id, g.refreshWork(id, true)), nil
}

// refreshWork is one refresh as a job runs it.
//
// One refresh runs at a time, whatever source it is for, and the others
// wait their turn as running jobs: a refresh holds the programs of the
// guide channels the lineup maps until it publishes them, up to about half
// a gibibyte for a document at the bounds, and refreshes of several
// sources at once would hold that each.
//
// force publishes what it reads past the shrink gate, for this read only.
func (g *TVLiveGuide) refreshWork(id string, force bool) func(context.Context) (livetv.JobOutcome, error) {
	g.turnOnce.Do(func() { g.turn = make(chan struct{}, 1) })
	return func(ctx context.Context) (livetv.JobOutcome, error) {
		select {
		case g.turn <- struct{}{}:
		case <-ctx.Done():
			return livetv.JobOutcome{}, ctx.Err()
		}
		defer func() { <-g.turn }()
		result, err := g.Refresher.Refresh(ctx, id, force)
		if held, ok := errors.AsType[*livetv.HeldError](err); ok {
			// Nothing was published: the source's status says what the
			// refresh read.
			g.Events.SourceUpdated(ctx, tv.UpdatedGuideSource, id, false)
			return livetv.JobOutcome{Held: held}, nil
		}
		if err != nil && !errors.Is(err, livetv.ErrNotFound) {
			if _, coded := errors.AsType[*livetv.RefreshError](err); !coded {
				// Not the source's fault, and not one the refresher named:
				// its text is logged here.
				g.logger().WarnContext(ctx, "guide refresh did not finish", "component", "tv", "guide_source_id", id, "error", err)
			}
		}
		g.Events.SourceUpdated(ctx, tv.UpdatedGuideSource, id, errors.Is(err, livetv.ErrNotFound))
		if err != nil {
			return livetv.JobOutcome{}, err
		}
		return livetv.JobOutcome{Publish: &result}, nil
	}
}

func (g *TVLiveGuide) ListGuideChannels(ctx context.Context, id string, query livetv.GuideChannelQuery) (livetv.GuideChannelPage, error) {
	return g.Store.ListGuideChannels(ctx, id, query)
}

// SetChannelGuide is livetv.GuideAdmin.SetChannelGuide. The channel's guide
// row changes at once: programs of a guide channel it no longer follows go
// from now on. A channel set back to automatic is matched at once, as a
// refresh would match it (matchNow). An override's own programs, and those
// of a channel matched so, come with a refresh the mapping asks for
// (requestFor).
func (g *TVLiveGuide) SetChannelGuide(ctx context.Context, channelID string, channelRevision int64, mapping livetv.GuideMapping) (livetv.SourceChannel, error) {
	var entries []*auditmutation.Entry
	blankChanged := false
	channel, err := g.Store.SetChannelMapping(ctx, channelID, channelRevision, mapping, &epg.MappingAudit{
		Lock: auditmutation.LockActors,
		Record: func(ctx context.Context, tx pgx.Tx, before, after livetv.SourceChannel) error {
			blankChanged = (before.Guide.Placeholder == 0) != (after.Guide.Placeholder == 0)
			var err error
			entries, err = tvAuditEntries(auditmutation.RecordMutation(ctx, tx, auditmutation.ActionTVChannelUpdated, auditmutation.TargetTVChannel,
				channelID, http.StatusOK, auditmutation.Changes(tvGuideMappingAuditValues(before.Guide), tvGuideMappingAuditValues(after.Guide))))
			return err
		},
	})
	if err != nil {
		return livetv.SourceChannel{}, err
	}
	for _, entry := range entries {
		auditmutation.CommitMutation(ctx, entry)
	}
	if mapping.Match == livetv.GuideMatchNone {
		if matched, err := g.matchNow(ctx, channelID); err != nil {
			g.logger().WarnContext(ctx, "a channel set back to automatic was not matched at once; a guide refresh matches it",
				"component", "tv", "channel_id", channelID, "error", err)
		} else if matched != nil {
			channel = *matched
		}
	}
	if blankChanged {
		// The cached lineups hold it with the channel.
		g.Events.ChannelsChanged(ctx, channelID)
	}
	g.Events.ScheduleChanged(ctx, []string{channelID})
	g.requestFor(ctx, channel.SourceID, mapping)
	return channel, nil
}

// sameNameReads is how many guide channels of a channel's very name matchNow
// reads: two of one guide already say that the name matches neither.
const sameNameReads = 25

// matchNow matches one channel to the guide channels the guide sources that
// are on listed when they were last read, by the rules of a refresh
// (livetv.MatchGuide) over the whole lineup, so a guide id other channels
// share is judged as it is there. The guide id wins over the name, whichever
// guide source has it, and either from a guide source limited to the
// channel's live source over both from one that serves every live source, as
// refreshes would settle it. It answers the channel as matched, or nil when
// nothing matches it.
func (g *TVLiveGuide) matchNow(ctx context.Context, channelID string) (*livetv.SourceChannel, error) {
	lineup, err := g.Store.Mappable(ctx)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(lineup, func(c livetv.MappableChannel) bool { return c.ID == channelID })
	if i < 0 {
		return nil, livetv.ErrNotFound
	}
	sources, err := g.Store.ListGuideSources(ctx)
	if err != nil {
		return nil, err
	}
	rank := map[livetv.GuideMatch]int{livetv.GuideMatchSharedID: 1, livetv.GuideMatchName: 2, livetv.GuideMatchID: 3}
	of := func(m livetv.GuideMapping) int {
		if m.Match.Matched() && lineup[i].Scopes.First(m.GuideSourceID, lineup[i].SourceID) {
			return rank[m.Match] + len(rank)
		}
		return rank[m.Match]
	}
	var best livetv.GuideMapping
	for _, source := range sources {
		if !source.Enabled || source.ChannelsGeneration == 0 || !source.Scope.Serves(lineup[i].SourceID) {
			continue
		}
		// What its guide id and its name can reach, not the whole guide.
		keys := []string{livetv.BoundKey(strings.TrimSpace(lineup[i].GuideID))}
		// Each guide's own names: those of another must not use up the reads
		// that would tell this one's apart.
		named, err := g.names.Suggest(ctx, lineup[i], []livetv.GuideSource{source}, sameNameReads, g.Store)
		if err != nil {
			return nil, err
		}
		for _, item := range named.Items {
			if item.GuideSourceID == source.ID && item.Reason == livetv.GuideSuggestedBySameName {
				keys = append(keys, item.ChannelKey)
			}
		}
		var guide []livetv.GuideChannel
		for _, key := range keys {
			if key == "" {
				continue
			}
			read, err := g.Store.GuideChannelsByKey(ctx, source.ID, key)
			if err != nil {
				return nil, err
			}
			for _, c := range read {
				if !slices.ContainsFunc(guide, func(have livetv.GuideChannel) bool { return have.Key == c.Key }) {
					guide = append(guide, c)
				}
			}
		}
		if mapping := livetv.MatchGuide(source.ID, lineup, guide)[channelID]; of(mapping) > of(best) {
			best = mapping
		}
	}
	if of(best) == 0 {
		return nil, nil
	}
	if _, err := g.Store.SetMatched(ctx, lineup[i:i+1], map[string]livetv.GuideMapping{channelID: best}); err != nil {
		return nil, err
	}
	channel, err := g.Store.SourceChannel(ctx, channelID)
	if err != nil {
		return nil, err
	}
	return &channel, nil
}

// GuideSourceAt is the store's.
func (g *TVLiveGuide) GuideSourceAt(ctx context.Context, address livetv.Secret) (string, error) {
	return g.Store.GuideSourceAt(ctx, address)
}

// SuggestGuideChannels is livetv.GuideAdmin.SuggestGuideChannels. Each
// guide source's names are parsed once a refresh and kept while
// suggestions read them (livetv.GuideNamesCache).
func (g *TVLiveGuide) SuggestGuideChannels(ctx context.Context, channelID string, limit int) (livetv.GuideSuggestions, error) {
	channel, err := g.Store.MappableChannel(ctx, channelID)
	if err != nil {
		return livetv.GuideSuggestions{}, err
	}
	sources, err := g.Store.ListGuideSources(ctx)
	if err != nil {
		return livetv.GuideSuggestions{}, err
	}
	return g.names.Suggest(ctx, channel, sources, limit, g.Store)
}

// requestFor asks for the guide refresh a stored mapping needs, so the
// channel gets its programs within livetv.GuideRequestFloor and not at the
// guide source's next scheduled refresh: an override's own guide source,
// and for a mapping set back to automatic every one that serves the
// channel's live source, since any may match it. Off needs none.
// The mapping is stored either way, so a request that fails is logged.
func (g *TVLiveGuide) requestFor(ctx context.Context, liveSourceID string, mapping livetv.GuideMapping) {
	var err error
	switch mapping.Match {
	case livetv.GuideMatchOverride:
		_, err = g.Requests.Request(ctx, mapping.GuideSourceID)
	case livetv.GuideMatchNone:
		_, err = g.Requests.RequestServing(ctx, []string{liveSourceID})
	default:
		// Off needs none; an administrator never sets guide_id, name or
		// shared_id, which only a refresh decides.
	}
	if err != nil {
		g.logger().WarnContext(ctx, "a guide refresh for a channel's new mapping was not asked for; it comes with the next scheduled one",
			"component", "tv", "match", string(mapping.Match), "error", err)
	}
}

// tvGuideMappingAuditValues is a channel's guide mapping as an audit row
// shows it.
func tvGuideMappingAuditValues(m livetv.GuideMapping) map[string]any {
	return map[string]any{
		"guide_match": string(m.Match), "guide_source_id": m.GuideSourceID, "guide_channel_key": m.ChannelKey,
		"placeholder_seconds": int(m.Placeholder / time.Second),
	}
}

func (g *TVLiveGuide) logger() *slog.Logger {
	if g.Logger != nil {
		return g.Logger
	}
	return slog.Default()
}

// TVGuideRefreshTaskKey is the task manager key of TVGuideRefreshTask.
const TVGuideRefreshTaskKey = "refresh_tv_guide_sources"

// due lists the enabled guide sources to read at now: those whose schedule
// says so (epg.Store.Due), and those a restore left without the programs they
// had published (backup.PGLoader.InterruptWork). The latter are read again
// even when they refresh only by hand, and after a failure as any other is,
// until one works.
func (g *TVLiveGuide) due(ctx context.Context, now time.Time) ([]string, error) {
	due, err := g.Store.Due(ctx, now)
	if err != nil {
		return nil, err
	}
	sources, err := g.Store.ListGuideSources(ctx)
	if err != nil {
		return nil, err
	}
	for _, source := range sources {
		emptied := source.PublishedGeneration > 0 && source.LastSuccessAt == nil &&
			(source.Status == livetv.SourceNeverRefreshed || source.Status == livetv.SourceFailed)
		if !emptied || !source.Enabled || !source.ConfigPresent || slices.Contains(due, source.ID) {
			continue
		}
		if last := source.LastRefreshAt; last == nil || !last.Add(livetv.RefreshRetry(source.Failures)).After(now) {
			due = append(due, source.ID)
		}
	}
	return due, nil
}

// tvGuideRefreshCheck is how often the scheduled refresh looks for guide
// sources that are due: often enough that one that failed is tried again
// when livetv.NextRefresh says. A look that finds none due runs nothing.
const tvGuideRefreshCheck = time.Minute

// TVGuideRefreshTask refreshes every enabled guide source that is due
// (TVLiveGuide.due), one at a time, each through the job runner, so a
// refresh an administrator started meanwhile is the same job and not a
// second one. Every API server schedules it and one runs each firing
// (ClaimsFirings). It does nothing while live channels are turned off.
type TVGuideRefreshTask struct {
	Guide *TVLiveGuide
	// Enabled is livetv.Parts.LiveEnabled; nil counts as off.
	Enabled func(context.Context) (bool, error)
	// Now is the task's clock; time.Now unless a test sets it.
	Now func() time.Time
}

var (
	_ taskmanager.Task                     = (*TVGuideRefreshTask)(nil)
	_ taskmanager.ClusterFiringTask        = (*TVGuideRefreshTask)(nil)
	_ taskmanager.ScheduledConditionalTask = (*TVGuideRefreshTask)(nil)
)

func (t *TVGuideRefreshTask) Key() string { return TVGuideRefreshTaskKey }

// Name and Description are not shown: the task is hidden, as the scheduled
// channels' task is.
func (t *TVGuideRefreshTask) Name() string { return "Refresh Live Guide Sources" }
func (t *TVGuideRefreshTask) Description() string {
	return "Reads the guide sources of live TV channels again when their refresh interval has passed."
}
func (t *TVGuideRefreshTask) Category() taskmanager.TaskCategory {
	return taskmanager.TaskCategoryLibrary
}
func (t *TVGuideRefreshTask) IsHidden() bool { return true }

func (t *TVGuideRefreshTask) DefaultTriggers() []taskmanager.TriggerConfig {
	return []taskmanager.TriggerConfig{
		{Type: taskmanager.TriggerTypeStartup},
		{Type: taskmanager.TriggerTypeInterval, IntervalMs: tvGuideRefreshCheck.Milliseconds()},
	}
}

func (t *TVGuideRefreshTask) ClaimsFirings() bool { return true }

// ShouldRun skips scheduled firings that would refresh nothing.
func (t *TVGuideRefreshTask) ShouldRun(ctx context.Context) (bool, error) {
	on, err := t.enabled(ctx)
	if err != nil || !on {
		return false, err
	}
	due, err := t.Guide.due(ctx, t.now())
	return len(due) > 0, err
}

func (t *TVGuideRefreshTask) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

func (t *TVGuideRefreshTask) enabled(ctx context.Context) (bool, error) {
	if t.Enabled == nil {
		return false, nil
	}
	return t.Enabled(ctx)
}

func (t *TVGuideRefreshTask) Execute(ctx context.Context, progress taskmanager.ProgressReporter) error {
	on, err := t.enabled(ctx)
	if err != nil || !on {
		return err
	}
	due, err := t.Guide.due(ctx, t.now())
	if err != nil {
		return err
	}
	refreshed, failed := 0, 0
	for _, id := range due {
		// Turned off part way, the run stops there: not a failure.
		on, err := t.enabled(ctx)
		if err != nil {
			return err
		}
		if !on {
			break
		}
		job, err := t.Guide.RefreshGuideSource(ctx, id)
		if err != nil {
			if errors.Is(err, livetv.ErrNotFound) {
				continue
			}
			return err
		}
		finished, err := waitForJob(ctx, t.Guide.Jobs, job.ID)
		if err != nil {
			return err
		}
		if finished.State == livetv.JobSucceeded {
			refreshed++
		} else {
			failed++
		}
	}
	data, _ := json.Marshal(map[string]int{ // a map of ints always encodes
		"due": len(due), "refreshed": refreshed, string(livetv.JobFailed): failed,
	})
	progress.SetResultData(data)
	return nil
}

// waitForJob reads a job until it has finished. A job the runner no longer
// has is answered as failed.
func waitForJob(ctx context.Context, jobs livetv.Jobs, id string) (livetv.Job, error) {
	wait := 20 * time.Millisecond
	for {
		job, err := jobs.Get(id)
		if errors.Is(err, livetv.ErrNotFound) {
			return livetv.Job{ID: id, State: livetv.JobFailed}, nil
		}
		if err != nil {
			return livetv.Job{}, err
		}
		if job.FinishedAt != nil {
			return job, nil
		}
		select {
		case <-ctx.Done():
			return livetv.Job{}, ctx.Err()
		case <-time.After(wait):
		}
		wait = min(2*wait, time.Second)
	}
}
