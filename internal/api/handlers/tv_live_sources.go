package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/ingest"
	"github.com/Silo-Server/silo-server/internal/livetv/sourcestore"
	"github.com/Silo-Server/silo-server/internal/taskmanager"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// LiveSourceAdmin is the admin source service of live TV channels:
// livetv.SourceAdmin over the source store and the adapters. It reads its
// neighbors (the adapters, discovery, the job runner, the guide publisher,
// the hub, the live switch) from parts on every call, so it can be built
// before them.
type LiveSourceAdmin struct {
	store  *sourcestore.Store
	parts  *livetv.Parts
	events *tv.Events
	now    func() time.Time
	// channelsChanged cues viewers that channels changed (events'
	// ChannelsChanged), and sourceChanged that many channels of a source did
	// (SourceChannelsChanged).
	channelsChanged func(ctx context.Context, ids ...string)
	sourceChanged   func(ctx context.Context, ids ...string)
	// logos signs the logos of a page of channels; nil gives none.
	logos func(ctx context.Context, channels []tv.Channel) map[string]string
}

var _ livetv.SourceAdmin = (*LiveSourceAdmin)(nil)

// NewLiveSourceAdmin returns the service over store. Every write of store
// is audited and announced from then on.
func NewLiveSourceAdmin(store *sourcestore.Store, parts *livetv.Parts, events *tv.Events) *LiveSourceAdmin {
	a := &LiveSourceAdmin{store: store, parts: parts, events: events, now: time.Now, channelsChanged: events.ChannelsChanged,
		sourceChanged: events.SourceChannelsChanged}
	store.Audit = recordTVSource
	store.ChannelsChanged = func(ctx context.Context, ids []string) { events.ChannelsChanged(ctx, ids...) }
	store.SourceChanged = func(ctx context.Context, id string) { events.SourceChannelsChanged(ctx, id) }
	// A refresh's removal moves the collections that listed a channel it
	// deleted; their uploaded logos go through the collector
	// (TVChannelImageBlobNamespace).
	store.CollectionsChanged = func(ctx context.Context, ids []string) { events.CollectionsChanged(ctx, ids...) }
	// Channels a refresh added turned on, or following a group turned on,
	// are handed on as a switch's are.
	store.TurnedOn = func(ctx context.Context, sourceID string, ids []string) {
		if turnedOn := parts.ChannelsTurnedOn; turnedOn != nil {
			turnedOn(ctx, livetv.TurnedOn{ChannelIDs: ids, Source: sourceID})
		}
	}
	return a
}

// recordTVSource records a source write inside its transaction, through the
// contract's helper, which is never given an address.
func recordTVSource(ctx context.Context, tx pgx.Tx, w sourcestore.Write) (func(), error) {
	entry, err := livetv.RecordSource(ctx, tx, w.Before, w.After)
	if err != nil {
		return nil, err
	}
	return func() { auditmutation.CommitMutation(ctx, entry) }, nil
}

func (a *LiveSourceAdmin) adapter(kind tv.SourceKind) (livetv.Adapter, error) {
	if a.parts.Adapters == nil {
		return nil, livetv.ErrNotAvailable
	}
	adapter, ok := a.parts.Adapters.Adapter(kind)
	if !ok {
		return nil, &livetv.FieldError{Field: "kind", Detail: "must be tuner or playlist"}
	}
	return adapter, nil
}

func (a *LiveSourceAdmin) ListSources(ctx context.Context) ([]livetv.Source, error) {
	return a.store.ListSources(ctx)
}

func (a *LiveSourceAdmin) GetSource(ctx context.Context, id string) (livetv.Source, error) {
	return a.store.GetSource(ctx, id)
}

// resolveDevice fills a tuner config named by a discovered device's id with
// the address discovery found it at, and refuses a device another source
// has. except is the source being edited.
func (a *LiveSourceAdmin) resolveDevice(ctx context.Context, config *livetv.SourceConfig, except string) error {
	if config == nil || config.Tuner == nil || config.Tuner.DeviceID == "" {
		return nil
	}
	id := config.Tuner.DeviceID
	sources, err := a.store.ListSources(ctx)
	if err != nil {
		return err
	}
	for _, s := range sources {
		if s.DeviceID == id && s.ID != except {
			return livetv.ErrDeviceInUse
		}
	}
	if !config.Tuner.BaseURL.IsZero() {
		return nil
	}
	if a.parts.Discoverer == nil {
		return livetv.ErrNotAvailable
	}
	found, err := a.parts.Discoverer.Discover(ctx)
	if err != nil {
		return err
	}
	for _, t := range found {
		if t.DeviceID == id {
			resolved := *config.Tuner
			resolved.BaseURL = t.BaseURL
			config.Tuner = &resolved
			return nil
		}
	}
	return &livetv.FieldError{Field: "tuner.device_id", Detail: "no tuner with this id answered discovery"}
}

func (a *LiveSourceAdmin) CreateSource(ctx context.Context, kind tv.SourceKind, edit livetv.SourceEdit) (livetv.Source, error) {
	if err := a.resolveDevice(ctx, edit.Config, ""); err != nil {
		return livetv.Source{}, err
	}
	source, err := a.store.CreateSource(ctx, kind, edit)
	if err != nil {
		return livetv.Source{}, err
	}
	a.events.SourceUpdated(ctx, tv.UpdatedSource, source.ID, false)
	return source, nil
}

// UpdateSource ends the source's streams when its config is replaced or it
// is turned off, and drops the connections of the config it had.
func (a *LiveSourceAdmin) UpdateSource(ctx context.Context, id string, revision int64, edit livetv.SourceEdit) (livetv.Source, error) {
	if err := a.resolveDevice(ctx, edit.Config, id); err != nil {
		return livetv.Source{}, err
	}
	before, err := a.store.GetPlaybackSource(ctx, id)
	if err != nil {
		return livetv.Source{}, err
	}
	after, err := a.store.UpdateSource(ctx, id, revision, edit)
	if err != nil {
		return livetv.Source{}, err
	}
	if edit.Config != nil || (before.Enabled && !after.Enabled) {
		a.endStreams(ctx, before)
	}
	if before.Enabled != after.Enabled || edit.InferProgramKinds != nil {
		// A source's switch takes its channels into or out of every
		// lineup and guide, and what it infers of their programs changes
		// the guides that show them: one cue names the source. before does
		// not say whether it inferred kinds (GetPlaybackSource).
		a.sourceChanged(ctx, id)
	}
	if !before.Enabled && after.Enabled {
		// Channels it turned on while it was off (added on, or by a
		// followed group) were given no guide work then: they get it now,
		// as a switch's channels do.
		if turnedOn := a.parts.ChannelsTurnedOn; turnedOn != nil {
			turnedOn(ctx, livetv.TurnedOn{Sources: []string{id}})
		}
	}
	a.events.SourceUpdated(ctx, tv.UpdatedSource, id, false)
	// Every old locator belongs to the previous generation. A source
	// edited while off gets the same refresh when it comes back on.
	if after.Enabled && after.ConfigPresent && a.parts.Jobs != nil &&
		(edit.Config != nil || (!before.Enabled && after.ChannelCount > 0 && after.Status == livetv.SourceNeverRefreshed)) {
		a.startRefresh(after, false)
	}
	return after, nil
}

func (a *LiveSourceAdmin) DeleteSource(ctx context.Context, id string, revision int64) error {
	before, err := a.store.GetPlaybackSource(ctx, id)
	if err != nil {
		return err
	}
	// The channels the delete took with it, as its transaction locked
	// them, so viewers are told of exactly those.
	removed, err := a.store.DeleteSourceChannels(ctx, id, revision)
	if err != nil {
		return err
	}
	switch {
	case len(removed) > tv.MaxCueIDs:
		a.sourceChanged(ctx, id)
	case len(removed) > 0:
		a.channelsChanged(ctx, removed...)
	}
	a.endStreams(ctx, before)
	a.events.SourceUpdated(ctx, tv.UpdatedSource, id, true)
	return nil
}

// endStreams ends the ingests of a source's channels on this server and
// closes the connections of its config.
func (a *LiveSourceAdmin) endStreams(ctx context.Context, source livetv.Source) {
	if hub := a.parts.Hub; hub != nil {
		for _, ingest := range hub.Ingests() {
			if ingest.SourceID != source.ID {
				continue
			}
			if err := hub.EndChannel(ctx, ingest.ChannelID); err != nil {
				slog.WarnContext(ctx, "a live channel's stream was not ended with its source", "component", "tv", "source_id", source.ID,
					"channel_id", ingest.ChannelID, "error", err)
			}
		}
	}
	if adapter, err := a.adapter(source.Kind); err == nil {
		adapter.Forget(livetv.SourceRef{ID: source.ID, ConfigGeneration: source.ConfigGeneration})
	}
}

// SetLogos installs where the logos of a source's channels are signed.
func (a *LiveSourceAdmin) SetLogos(logos func(ctx context.Context, channels []tv.Channel) map[string]string) {
	a.logos = logos
}

// SourceAt is the store's.
func (a *LiveSourceAdmin) SourceAt(ctx context.Context, address livetv.Secret) (string, error) {
	return a.store.SourceAt(ctx, address)
}

// TestSource reads a stored source's or a draft's lineup and opens no
// stream. A stored source restored without its address cannot be reached.
func (a *LiveSourceAdmin) TestSource(ctx context.Context, test livetv.SourceTest) (livetv.TestResult, error) {
	if test.SourceID != "" {
		return a.testStored(ctx, test.SourceID)
	}
	if test.Config == nil {
		return livetv.TestResult{}, &livetv.FieldError{Field: string(test.Kind), Detail: "is required"}
	}
	draft := *test.Config
	if err := a.resolveDevice(ctx, &draft, ""); err != nil {
		return livetv.TestResult{}, err
	}
	if err := sourcestore.ValidateConfig(test.Kind, draft); err != nil {
		return livetv.TestResult{}, err
	}
	adapter, err := a.adapter(test.Kind)
	if err != nil {
		return livetv.TestResult{}, err
	}
	return adapter.Test(ctx, livetv.SourceRef{}, draft)
}

func (a *LiveSourceAdmin) testStored(ctx context.Context, id string) (livetv.TestResult, error) {
	source, err := a.store.GetPlaybackSource(ctx, id)
	if err != nil {
		return livetv.TestResult{}, err
	}
	config, generation, err := a.store.Config(ctx, id)
	if errors.Is(err, livetv.ErrNotFound) {
		return livetv.TestResult{Failure: livetv.FailureUnreachable}, nil
	}
	if err != nil {
		return livetv.TestResult{}, err
	}
	adapter, err := a.adapter(source.Kind)
	if err != nil {
		return livetv.TestResult{}, err
	}
	return adapter.Test(ctx, livetv.SourceRef{ID: source.ID, ConfigGeneration: generation}, config)
}

// RefreshSource queues a lineup refresh an administrator asked for and
// answers its job at once. The channels the server found it cannot play are
// tried again.
func (a *LiveSourceAdmin) RefreshSource(ctx context.Context, id string) (livetv.Job, error) {
	if err := a.store.ClearMarks(ctx, id); err != nil {
		return livetv.Job{}, err
	}
	return a.queueRefresh(ctx, id)
}

// queueRefresh queues a refresh of the server's own.
func (a *LiveSourceAdmin) queueRefresh(ctx context.Context, id string) (livetv.Job, error) {
	source, err := a.store.GetPlaybackSource(ctx, id)
	if err != nil {
		return livetv.Job{}, err
	}
	if a.parts.Jobs == nil {
		return livetv.Job{}, livetv.ErrNotAvailable
	}
	return a.startRefresh(source, false), nil
}

// ForceRefreshSource records the administrator's word in the audit log and
// queues a refresh that applies what it reads past the shrink gate. The
// force is that job's alone (Job.Forced): it does not join a refresh
// running unforced, and a forced refresh that fails leaves nothing armed.
func (a *LiveSourceAdmin) ForceRefreshSource(ctx context.Context, id string) (livetv.Job, error) {
	if a.parts.Jobs == nil {
		return livetv.Job{}, livetv.ErrNotAvailable
	}
	source, err := a.store.GetPlaybackSource(ctx, id)
	if err != nil {
		return livetv.Job{}, err
	}
	if err := a.store.RecordForcedRefresh(ctx, id); err != nil {
		return livetv.Job{}, err
	}
	if err := a.store.ClearMarks(ctx, id); err != nil {
		return livetv.Job{}, err
	}
	return a.startRefresh(source, true), nil
}

func (a *LiveSourceAdmin) startRefresh(source livetv.Source, force bool) livetv.Job {
	ref := livetv.SourceRef{ID: source.ID, ConfigGeneration: source.ConfigGeneration}
	return a.parts.Jobs.StartSource(ref, force, func(ctx context.Context) (livetv.JobOutcome, error) {
		result, err := a.refresh(ctx, source, force)
		if held, ok := errors.AsType[*livetv.HeldError](err); ok {
			return livetv.JobOutcome{Held: held}, nil
		}
		if _, coded := errors.AsType[*livetv.RefreshError](err); err != nil && !coded {
			// A failure of the server's own (the database, most likely):
			// the job shows "unreachable", so the operator's detail is
			// here. None of these errors carries an address.
			slog.WarnContext(ctx, "a live source's refresh failed", "component", "tv", "source_id", source.ID, "error", err)
		}
		if err != nil {
			return livetv.JobOutcome{}, err
		}
		return livetv.JobOutcome{Refresh: &result}, nil
	})
}

// refresh reads a source's lineup and applies it. A source that cannot be
// read records its failure code, which is all an administrator, a log line
// or a job is told: the adapter's errors carry no address, and nothing of
// them but the code is kept.
//
// force applies what it reads past the shrink gate, for this read only.
func (a *LiveSourceAdmin) refresh(ctx context.Context, source livetv.Source, force bool) (livetv.RefreshResult, error) {
	id, generation := source.ID, source.ConfigGeneration
	fail := func(code string) (livetv.RefreshResult, error) {
		if err := a.store.RecordFailureAt(ctx, id, generation, code); err != nil && !errors.Is(err, livetv.ErrNotFound) {
			slog.WarnContext(ctx, "a live source's refresh failure was not recorded", "component", "tv", "source_id", id, "error", err)
		}
		slog.InfoContext(ctx, "a live source could not be read", "component", "tv", "source_id", id, "kind", string(source.Kind),
			"failure", code)
		a.events.SourceUpdated(ctx, tv.UpdatedSource, id, false)
		return livetv.RefreshResult{}, &livetv.RefreshError{Code: code}
	}
	config, read, err := a.store.Config(ctx, id)
	if errors.Is(err, livetv.ErrNotFound) {
		// Restored without its address: there is nothing to read until an
		// administrator enters it again.
		return fail(livetv.FailureUnreachable)
	}
	if err != nil {
		return livetv.RefreshResult{}, err
	}
	if read != generation {
		// This job was queued before the edit. Even a forced refresh
		// applies only to the configuration it was requested for.
		return livetv.RefreshResult{}, &livetv.RefreshError{Code: livetv.FailureUnreachable}
	}
	adapter, err := a.adapter(source.Kind)
	if err != nil {
		return livetv.RefreshResult{}, err
	}
	lineup, err := adapter.Lineup(ctx, livetv.SourceRef{ID: id, ConfigGeneration: generation}, config)
	if err != nil {
		return fail(ingest.FailureCode(err))
	}
	result, applied, err := a.store.ApplyLineupReturning(ctx, id, generation, lineup, force)
	if held, ok := errors.AsType[*livetv.HeldError](err); ok {
		// Nothing was applied: the source keeps its lineup, and its status
		// says what the refresh read. Logged when the hold starts and once
		// a day while it lasts, not on every refresh it holds.
		if held.Report {
			slog.InfoContext(ctx, "a live source's refresh was held: it would mark most of its channels absent", "component", "tv",
				"source_id", id, "code", held.Code, "present", held.From, "listed", held.To, "absent", held.Absent, "new", held.New,
				"held_since", held.Since)
		}
		a.events.SourceUpdated(ctx, tv.UpdatedSource, id, false)
		return livetv.RefreshResult{}, held
	}
	if force && err == nil {
		slog.InfoContext(ctx, "a forced refresh was applied past the shrink gate", "component", "tv", "source_id", id,
			"absent", result.Absent, "added", result.Added)
	}
	switch {
	case errors.Is(err, livetv.ErrUnsupportedSource):
		// A stream key conflicts with a saved station.
		return fail(livetv.FailureUnsupportedFormat)
	case errors.Is(err, livetv.ErrDeviceInUse):
		// A tuner another source already has.
		return fail(livetv.FailureDenied)
	case errors.Is(err, livetv.ErrStale):
		// The config changed while the lineup was read; the lineup of the
		// old one is not applied, and the new one's refresh will be.
		return livetv.RefreshResult{}, &livetv.RefreshError{Code: livetv.FailureUnreachable}
	case err != nil:
		// The source answered and the server could not keep what it said.
		// The error is the database's, which carries no address.
		slog.WarnContext(ctx, "a live source's lineup could not be stored", "component", "tv", "source_id", id, "error", err)
		return fail(livetv.FailureStoreFailed)
	}
	if !applied.SourceOff && (result.Added > 0 || applied.Returned > 0) {
		// Channels a guide may know: it is read again soon, at most once
		// every few minutes a guide source.
		if _, err := a.parts.GuideRequests.RequestServing(ctx, []string{id}, applied.ReturnedGuides...); err != nil {
			slog.WarnContext(ctx, "the guide was not asked to refresh after a live source's refresh", "component", "tv", "source_id", id,
				"error", err)
		}
	}
	a.events.SourceUpdated(ctx, tv.UpdatedSource, id, false)
	return result, nil
}

// RefreshRestored starts a refresh of every enabled source that has a
// present channel waiting for an address after a restore or edit. The source
// part registers it to run when live channels are turned on
// (liveTV.OnLiveEnabled), so they play at once; the scheduled task does the
// same on its own pass, live channels on or off.
func (a *LiveSourceAdmin) RefreshRestored(ctx context.Context) {
	if a.parts.Jobs == nil {
		return
	}
	missing, err := a.store.MissingLocators(ctx)
	if err != nil {
		slog.WarnContext(ctx, "restored live sources were not looked up", "component", "tv", "error", err)
		return
	}
	for _, id := range missing {
		if _, err := a.queueRefresh(ctx, id); err != nil && !errors.Is(err, livetv.ErrNotFound) {
			slog.WarnContext(ctx, "a live source waiting for addresses could not be refreshed", "component", "tv", "source_id", id, "error", err)
		}
	}
}

// DiscoverTuners looks for tuners on the server's network and marks the
// ones a source already has.
func (a *LiveSourceAdmin) DiscoverTuners(ctx context.Context) ([]livetv.DiscoveredTuner, error) {
	if a.parts.Discoverer == nil {
		return nil, livetv.ErrNotAvailable
	}
	found, err := a.parts.Discoverer.Discover(ctx)
	if err != nil {
		return nil, err
	}
	sources, err := a.store.ListSources(ctx)
	if err != nil {
		return nil, err
	}
	for i := range found {
		for _, s := range sources {
			if s.DeviceID != "" && s.DeviceID == found[i].DeviceID {
				found[i].AlreadyAdded = s.ID
			}
		}
	}
	return found, nil
}

func (a *LiveSourceAdmin) ListSourceChannels(ctx context.Context, sourceID string) ([]livetv.SourceChannel, error) {
	return a.store.ListSourceChannels(ctx, sourceID)
}

func (a *LiveSourceAdmin) ListSourceChannelPage(ctx context.Context, sourceID string, query livetv.SourceChannelQuery) (livetv.SourceChannelPage, error) {
	page, err := a.store.ListSourceChannelPage(ctx, sourceID, query)
	if err != nil || a.logos == nil || len(page.Channels) == 0 {
		return page, err
	}
	plain := make([]tv.Channel, len(page.Channels))
	for i, channel := range page.Channels {
		plain[i] = channel.Channel
	}
	urls := a.logos(ctx, plain)
	for i := range page.Channels {
		page.Channels[i].LogoURL = urls[page.Channels[i].ID]
	}
	return page, nil
}

func (a *LiveSourceAdmin) ListSourceGroups(ctx context.Context, sourceID string, query livetv.SourceGroupQuery) (livetv.SourceGroupPage, error) {
	return a.store.ListSourceGroups(ctx, sourceID, query)
}

// RemovalDueAt is the store's.
func (a *LiveSourceAdmin) RemovalDueAt(ctx context.Context, sourceID string, days int) (int, error) {
	return a.store.RemovalDueAt(ctx, sourceID, days)
}

// SwitchSourceChannels turns channels on or off (the store announces the
// change to viewers), tells administrators the source changed, since its
// enabled count did, and hands the channels it turned on to the core
// (Parts.ChannelsTurnedOn), which starts their guide apart from the
// request.
func (a *LiveSourceAdmin) SwitchSourceChannels(ctx context.Context, sourceID string, change livetv.ChannelSwitch) (livetv.SwitchResult, error) {
	result, err := a.store.SwitchSourceChannels(ctx, sourceID, change)
	if err != nil {
		return livetv.SwitchResult{}, err
	}
	if result.Changed > 0 {
		a.events.SourceUpdated(ctx, tv.UpdatedSource, sourceID, false)
	}
	if turnedOn := a.parts.ChannelsTurnedOn; turnedOn != nil && len(result.TurnedOn) > 0 {
		turnedOn(ctx, livetv.TurnedOn{ChannelIDs: result.TurnedOn, Source: sourceID})
	}
	return result, nil
}

// LiveSourceRefreshTaskKey is the task manager key of LiveSourceRefreshTask.
const LiveSourceRefreshTaskKey = "refresh_tv_live_sources"

// LiveSourceRefreshInterval is how often the task looks for sources to
// refresh: often enough that a source that failed is tried again when
// livetv.NextRefresh says. A look that finds none due runs nothing.
const LiveSourceRefreshInterval = time.Minute

// LiveSourceRefreshTask refreshes, while live channels are on, every enabled
// source whose next refresh has come (livetv.NextRefresh). Whether they are on or not, it
// refreshes every enabled source that has a channel without an address,
// which is the state of every live channel after a restore: so the addresses
// are back by the time an administrator turns live channels on, and a
// restored server does not wait for the next firing after that. It runs when the server starts and every
// LiveSourceRefreshInterval; each firing runs on one API server
// (ClaimsFirings), and its refreshes go through the job runner, so a
// refresh an administrator started meanwhile is not run twice.
type LiveSourceRefreshTask struct {
	admin *LiveSourceAdmin
}

func NewLiveSourceRefreshTask(admin *LiveSourceAdmin) *LiveSourceRefreshTask {
	return &LiveSourceRefreshTask{admin: admin}
}

func (t *LiveSourceRefreshTask) Key() string { return LiveSourceRefreshTaskKey }

// Name and Description are not shown: the task is hidden, as the scheduled
// channels' task is, until the feature has an interface label.
func (t *LiveSourceRefreshTask) Name() string { return "Refresh Live Sources" }
func (t *LiveSourceRefreshTask) Description() string {
	return "Reads the lineups of live TV sources again on their schedules."
}
func (t *LiveSourceRefreshTask) Category() taskmanager.TaskCategory {
	return taskmanager.TaskCategoryLibrary
}
func (t *LiveSourceRefreshTask) IsHidden() bool { return true }

func (t *LiveSourceRefreshTask) DefaultTriggers() []taskmanager.TriggerConfig {
	return []taskmanager.TriggerConfig{
		{Type: taskmanager.TriggerTypeStartup},
		{Type: taskmanager.TriggerTypeInterval, IntervalMs: LiveSourceRefreshInterval.Milliseconds()},
	}
}

// ClaimsFirings makes each scheduled firing run on one API server.
func (t *LiveSourceRefreshTask) ClaimsFirings() bool { return true }

// ShouldRun skips scheduled firings that would refresh nothing.
func (t *LiveSourceRefreshTask) ShouldRun(ctx context.Context) (bool, error) {
	enabled, err := t.liveEnabled(ctx)
	if err != nil {
		return false, err
	}
	due, err := t.Due(ctx, enabled)
	return len(due) > 0, err
}

func (t *LiveSourceRefreshTask) liveEnabled(ctx context.Context) (bool, error) {
	if t.admin.parts.LiveEnabled == nil {
		return false, nil
	}
	return t.admin.parts.LiveEnabled(ctx)
}

// Due lists the sources a run refreshes now: with live channels on, the ones
// whose next refresh has come and the ones waiting for current addresses;
// with them off, only the latter.
func (t *LiveSourceRefreshTask) Due(ctx context.Context, live bool) ([]string, error) {
	return t.admin.store.DueSources(ctx, t.admin.now(), live)
}

func (t *LiveSourceRefreshTask) Execute(ctx context.Context, progress taskmanager.ProgressReporter) error {
	enabled, err := t.liveEnabled(ctx)
	if err != nil {
		return err
	}
	if t.admin.parts.Jobs == nil {
		return nil
	}
	due, err := t.Due(ctx, enabled)
	if err != nil {
		return err
	}
	jobs := make([]string, 0, len(due))
	for _, id := range due {
		job, err := t.admin.queueRefresh(ctx, id)
		if errors.Is(err, livetv.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		jobs = append(jobs, job.ID)
	}
	// The run lasts as long as its refreshes, so its history says when
	// they ended.
	failed := 0
	for _, id := range jobs {
		job, err := waitForJob(ctx, t.admin.parts.Jobs, id)
		if err != nil {
			return err
		}
		if job.State == livetv.JobFailed {
			failed++
		}
	}
	data, _ := json.Marshal(map[string]int{"sources_refreshed": len(jobs) - failed, "sources_failed": failed}) // a map of ints always encodes
	progress.SetResultData(data)
	return nil
}
