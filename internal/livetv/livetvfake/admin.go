package livetvfake

import (
	"context"
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/tv"
)

var (
	_ livetv.SourceAdmin = (*Admin)(nil)
	_ livetv.GuideAdmin  = (*Admin)(nil)
	_ livetv.StreamAdmin = (*Admin)(nil)
)

// Admin is the admin services over the fakes: sources in a SourceStore read
// through one Adapter, guide sources in a GuideStore read from Document. A
// refresh runs at once, so its job is finished when it is answered.
type Admin struct {
	*SourceStore
	Guide    *GuideStore
	Adapter  *Adapter
	Document GuideDocument
	Hub      *Hub
	Sessions *Sessions

	// Jobs runs the refreshes; NewAdmin gives it a MemoryJobs.
	Jobs livetv.Jobs
	// Forced lists the sources and guide sources a forced refresh was
	// asked for, in order.
	Forced []string

	// names is the suggestions' cache, as the server's.
	names livetv.GuideNamesCache
}

// SetClock fixes the clock of the admin and its stores.
func (a *Admin) SetClock(now func() time.Time) { a.Now, a.Guide.Now = now, now }

func NewAdmin(adapter *Adapter) *Admin {
	return &Admin{SourceStore: NewSourceStore(), Guide: NewGuideStore(), Adapter: adapter, Jobs: livetv.NewMemoryJobs(context.Background())}
}

func (a *Admin) TestSource(ctx context.Context, test livetv.SourceTest) (livetv.TestResult, error) {
	config := livetv.SourceConfig{}
	if test.SourceID != "" {
		stored, _, err := a.Config(ctx, test.SourceID)
		if err != nil {
			return livetv.TestResult{}, err
		}
		config = stored
	} else if test.Config == nil {
		return livetv.TestResult{}, &livetv.FieldError{Field: string(test.Kind), Detail: "is required"}
	}
	return a.Adapter.Test(ctx, livetv.SourceRef{ID: test.SourceID}, config)
}

func (a *Admin) RefreshSource(ctx context.Context, id string) (livetv.Job, error) {
	return a.refreshSource(ctx, id, false)
}

// startJob is Jobs.Start or Jobs.StartForced.
type startJob func(kind livetv.JobKind, targetID string, work func(context.Context) (livetv.JobOutcome, error)) livetv.Job

func (a *Admin) refreshSource(ctx context.Context, id string, force bool) (livetv.Job, error) {
	config, generation, err := a.Config(ctx, id)
	if err != nil {
		return livetv.Job{}, err
	}
	ref := livetv.SourceRef{ID: id, ConfigGeneration: generation}
	return a.Jobs.StartSource(ref, force, func(ctx context.Context) (livetv.JobOutcome, error) {
		lineup, _ := a.Adapter.Lineup(ctx, ref, config)
		result, err := a.ApplyLineup(ctx, id, generation, lineup)
		if err != nil {
			return livetv.JobOutcome{}, &livetv.RefreshError{Code: livetv.FailureUnreachable}
		}
		return livetv.JobOutcome{Refresh: &result}, nil
	}), nil
}

// ForceRefreshSource is RefreshSource as a forced job: the fake holds no
// refresh.
func (a *Admin) ForceRefreshSource(ctx context.Context, id string) (livetv.Job, error) {
	a.Forced = append(a.Forced, id)
	return a.refreshSource(ctx, id, true)
}

func (a *Admin) DiscoverTuners(ctx context.Context) ([]livetv.DiscoveredTuner, error) {
	return a.Adapter.Discover(ctx)
}

func (a *Admin) ListGuideSources(ctx context.Context) ([]livetv.GuideSource, error) {
	return a.Guide.ListGuideSources(ctx)
}

func (a *Admin) GetGuideSource(ctx context.Context, id string) (livetv.GuideSource, error) {
	return a.Guide.GetGuideSource(ctx, id)
}

// checkScope refuses a scope as the database store does: one that names
// something other than a live source of the fake.
func (a *Admin) checkScope(ctx context.Context, edit *livetv.GuideSourceEdit) error {
	if edit.Scope == nil {
		return nil
	}
	scope, err := edit.Scope.Checked()
	if err != nil {
		return err
	}
	for _, id := range scope.SourceIDs {
		if _, err := a.GetSource(ctx, id); err != nil {
			return livetv.UnknownScopeSource()
		}
	}
	edit.Scope = &scope
	return nil
}

// DeleteSource is SourceStore.DeleteSource, which also takes the source out
// of the scopes that name it.
func (a *Admin) DeleteSource(ctx context.Context, id string, revision int64) error {
	if err := a.SourceStore.DeleteSource(ctx, id, revision); err != nil {
		return err
	}
	a.Guide.forgetLiveSource(id)
	return nil
}

func (a *Admin) CreateGuideSource(ctx context.Context, edit livetv.GuideSourceEdit) (livetv.GuideSource, error) {
	if err := a.checkScope(ctx, &edit); err != nil {
		return livetv.GuideSource{}, err
	}
	return a.Guide.CreateGuideSource(ctx, edit)
}

func (a *Admin) UpdateGuideSource(ctx context.Context, id string, revision int64, edit livetv.GuideSourceEdit) (livetv.GuideSource, error) {
	if err := a.checkScope(ctx, &edit); err != nil {
		return livetv.GuideSource{}, err
	}
	source, err := a.Guide.UpdateGuideSource(ctx, id, revision, edit)
	if err == nil && !source.Enabled {
		a.names.Forget(id)
	}
	return source, err
}

func (a *Admin) DeleteGuideSource(ctx context.Context, id string, revision int64) error {
	err := a.Guide.DeleteGuideSource(ctx, id, revision)
	if err == nil {
		a.names.Forget(id)
	}
	return err
}

func (a *Admin) ListGuideChannels(ctx context.Context, id string, query livetv.GuideChannelQuery) (livetv.GuideChannelPage, error) {
	return a.Guide.ListGuideChannels(ctx, id, query)
}

// ForceRefreshGuideSource is RefreshGuideSource as a forced job: the fake
// holds no refresh.
func (a *Admin) ForceRefreshGuideSource(ctx context.Context, id string) (livetv.Job, error) {
	a.Forced = append(a.Forced, id)
	return a.refreshGuideSource(ctx, id, a.Jobs.StartForced)
}

func (a *Admin) RefreshGuideSource(ctx context.Context, id string) (livetv.Job, error) {
	return a.refreshGuideSource(ctx, id, a.Jobs.Start)
}

func (a *Admin) refreshGuideSource(ctx context.Context, id string, start startJob) (livetv.Job, error) {
	source, err := a.Guide.GetGuideSource(ctx, id)
	if err != nil {
		return livetv.Job{}, err
	}
	return start(livetv.JobGuideRefresh, id, func(ctx context.Context) (livetv.JobOutcome, error) {
		_ = a.Guide.ReplaceGuideChannels(ctx, id, source.ConfigGeneration, a.Document.Channels)
		mappable, _ := a.Guide.Mappable(ctx)
		mappable = slices.DeleteFunc(mappable, func(c livetv.MappableChannel) bool {
			return !source.Scope.Serves(c.SourceID) && c.Current.GuideSourceID != id
		})
		_ = a.Guide.SetMappings(ctx, livetv.MatchGuide(id, mappable, a.Document.Channels))
		stats := livetv.GuideStats{Channels: len(a.Document.Channels), Programs: len(a.Document.Programs)}
		_ = a.Guide.RecordGuideRefresh(ctx, id, livetv.SourceOK, "", stats)
		return livetv.JobOutcome{Publish: &livetv.PublishResult{Channels: stats.Channels, Programs: stats.Programs}}, nil
	}), nil
}

func (a *Admin) SetChannelGuide(ctx context.Context, channelID string, revision int64, mapping livetv.GuideMapping) (livetv.SourceChannel, error) {
	if mapping.Placeholder < 0 {
		mapping.Placeholder = time.Hour
	}
	channel, err := a.Guide.SetOverride(ctx, channelID, revision, mapping)
	if err != nil {
		return livetv.SourceChannel{}, err
	}
	return livetv.SourceChannel{Channel: tv.Channel{ID: channel.ID, Name: channel.Name, Enabled: true, Present: true, Revision: revision},
		KeyMethod: livetv.KeyNumber, Guide: mapping}, nil
}

// SuggestGuideChannels is livetv.GuideAdmin.SuggestGuideChannels over the
// fake guide's channels, through the server's cache. A channel of the
// scheduled source, which has no guide mapping, is not found, as the
// server's live channel read finds none.
func (a *Admin) SuggestGuideChannels(ctx context.Context, channelID string, limit int) (livetv.GuideSuggestions, error) {
	channels, err := a.Guide.Mappable(ctx)
	if err != nil {
		return livetv.GuideSuggestions{}, err
	}
	i := slices.IndexFunc(channels, func(c livetv.MappableChannel) bool { return c.ID == channelID && c.SourceID != tv.ScheduledSourceID })
	if i < 0 {
		return livetv.GuideSuggestions{}, livetv.ErrNotFound
	}
	sources, err := a.Guide.ListGuideSources(ctx)
	if err != nil {
		return livetv.GuideSuggestions{}, err
	}
	return a.names.Suggest(ctx, channels[i], sources, limit, a.Guide)
}

// ChannelsTurnedOn is livetv.GuideAdmin.ChannelsTurnedOn: the fake guide
// keeps no rows, so there is nothing to fill.
func (a *Admin) ChannelsTurnedOn(context.Context, livetv.TurnedOn) {}

// StopStream is livetv.StreamAdmin.StopStream, through the fake hub.
func (a *Admin) StopStream(ctx context.Context, ingestID string) (livetv.IngestStatus, error) {
	if a.Hub == nil {
		return livetv.IngestStatus{}, livetv.ErrNotFound
	}
	return a.Hub.StopIngest(ctx, ingestID)
}

// Standings answers that nothing is ranked.
func (*Admin) Standings(context.Context) livetv.Standings { return livetv.Standings{} }

// Resting is livetv.StreamAdmin.Resting, through the fake hub.
func (a *Admin) Resting(ctx context.Context) []livetv.RestingChannel {
	if a.Hub == nil {
		return nil
	}
	return a.Hub.Resting(ctx)
}

func (a *Admin) Streams(ctx context.Context) ([]livetv.IngestStatus, []livetv.Session, livetv.ScratchUsage, error) {
	if a.Hub == nil || a.Sessions == nil {
		return nil, nil, livetv.ScratchUsage{}, nil
	}
	sessions, err := a.Sessions.List(ctx)
	return a.Hub.Ingests(), sessions, livetv.ScratchUsage{}, err
}

// SourceAt is livetv.SourceAdmin.SourceAt over the fake's configs.
func (a *Admin) SourceAt(ctx context.Context, address livetv.Secret) (string, error) {
	sources, err := a.ListSources(ctx)
	if err != nil {
		return "", err
	}
	for _, source := range sources {
		config, _, err := a.Config(ctx, source.ID)
		if err != nil {
			continue
		}
		if p := config.Playlist; p != nil && livetv.SameAddress(p.Location.URL, address) {
			return source.ID, nil
		}
		if t := config.Tuner; t != nil && livetv.SameAddress(t.BaseURL, address) {
			return source.ID, nil
		}
	}
	return "", nil
}

// GuideSourceAt is livetv.GuideAdmin.GuideSourceAt over the fake's configs.
func (a *Admin) GuideSourceAt(ctx context.Context, address livetv.Secret) (string, error) {
	sources, err := a.Guide.ListGuideSources(ctx)
	if err != nil {
		return "", err
	}
	for _, source := range sources {
		if config, _, err := a.Guide.Config(ctx, source.ID); err == nil && livetv.SameAddress(config.Location.URL, address) {
			return source.ID, nil
		}
	}
	return "", nil
}
