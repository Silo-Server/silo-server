package livetv

import (
	"context"
	"time"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// JobKind is a kind of background work an administrator starts.
type JobKind string

const (
	JobSourceRefresh JobKind = "source_refresh"
	JobGuideRefresh  JobKind = "guide_refresh"
)

// JobState is where a job is.
type JobState string

const (
	JobQueued    JobState = "queued"
	JobRunning   JobState = "running"
	JobSucceeded JobState = "succeeded"
	JobFailed    JobState = "failed"
)

// Job is one refresh. Two requests for the same target while one is queued
// or running get the same job (Jobs), but for a forced one (StartForced).
type Job struct {
	ID       string
	Kind     JobKind
	TargetID string
	// generation distinguishes a pending refresh after a source edit.
	generation int64
	// Forced is a refresh an administrator applies past the shrink gate,
	// whatever it reads. Failed, it applied nothing, and nothing of the
	// force is left for a later refresh.
	Forced bool
	State  JobState
	// FailureCode is one of the refresh failure codes when State is failed.
	FailureCode string
	CreatedAt   time.Time
	FinishedAt  *time.Time
	Refresh     *RefreshResult
	Publish     *PublishResult
	// Held is a refresh the shrink gate held (State succeeded).
	Held *HeldError
}

// SourceTest is a source config to test: a stored source's (SourceID), or a
// draft's (Kind and Config) before it is stored.
type SourceTest struct {
	SourceID string
	Kind     tv.SourceKind
	Config   *SourceConfig
}

// SourceAdmin is what the admin source routes call. Its writes are audited
// and announce tv.source_updated; none of its answers carries a Secret.
type SourceAdmin interface {
	ListSources(ctx context.Context) ([]Source, error)
	GetSource(ctx context.Context, id string) (Source, error)
	// CreateSource adds a source of kind, disabled unless the edit enables
	// it. One more than the server is set to hold is a *SourceLimitError and
	// a second source for one tuner device is ErrDeviceInUse; the API answers
	// 409 for both.
	CreateSource(ctx context.Context, kind tv.SourceKind, edit SourceEdit) (Source, error)
	// UpdateSource and DeleteSource end the ingests of the source's
	// channels when the config changes, the source is disabled, or it goes.
	// Both are for the source at revision alone (ErrStale). A delete takes
	// the source's channels with it, their programs, favorites and places in
	// collections.
	UpdateSource(ctx context.Context, id string, revision int64, edit SourceEdit) (Source, error)
	DeleteSource(ctx context.Context, id string, revision int64) error
	TestSource(ctx context.Context, test SourceTest) (TestResult, error)
	// RefreshSource queues a lineup refresh through Parts.Jobs and answers
	// its job at once. It is an administrator's: channels of the source that
	// were found unplayable are tried again (Playability).
	RefreshSource(ctx context.Context, id string) (Job, error)
	// ForceRefreshSource is RefreshSource with the administrator's word
	// that what it reads is applied past the shrink gate
	// (ShouldHoldLineup), recorded in the audit log. The force is that
	// job's (Job.Forced) alone: it never joins an unforced refresh, and
	// nothing of it outlives the job.
	ForceRefreshSource(ctx context.Context, id string) (Job, error)
	DiscoverTuners(ctx context.Context) ([]DiscoveredTuner, error)
	// SourceAt answers the id of the source read from a web address
	// (SameAddress), or "" when none is.
	SourceAt(ctx context.Context, address Secret) (string, error)
	// ListSourceChannelPage is a page of a source's channels; an unknown
	// source is ErrNotFound.
	ListSourceChannelPage(ctx context.Context, sourceID string, query SourceChannelQuery) (SourceChannelPage, error)
	// ListSourceGroups is a page of a source's groups.
	ListSourceGroups(ctx context.Context, sourceID string, query SourceGroupQuery) (SourceGroupPage, error)
	// SwitchSourceChannels turns the channels change selects on or off, in
	// one transaction, and records it as one update of the source (its
	// EnabledCount) in the audit log. It announces the change to viewers and
	// starts the guide of the channels it turned on. A channel turned off
	// leaves every lineup, and its sessions end at their next check, as with
	// any channel edit.
	SwitchSourceChannels(ctx context.Context, sourceID string, change ChannelSwitch) (SwitchResult, error)
	// RemovalDueAt counts the source's channels Source.RemovalDue would
	// count under a window of days: those a window lowered to days makes
	// due. An unknown source is ErrNotFound; days outside 0 to
	// MaxRemoveUnlistedAfterDays, a *FieldError.
	RemovalDueAt(ctx context.Context, sourceID string, days int) (int, error)
}

// GuideAdmin is what the admin guide routes call.
type GuideAdmin interface {
	ListGuideSources(ctx context.Context) ([]GuideSource, error)
	GetGuideSource(ctx context.Context, id string) (GuideSource, error)
	CreateGuideSource(ctx context.Context, edit GuideSourceEdit) (GuideSource, error)
	UpdateGuideSource(ctx context.Context, id string, revision int64, edit GuideSourceEdit) (GuideSource, error)
	DeleteGuideSource(ctx context.Context, id string, revision int64) error
	// RefreshGuideSource queues a refresh through Parts.Jobs and answers its
	// job at once.
	RefreshGuideSource(ctx context.Context, id string) (Job, error)
	// GuideSourceAt is SourceAdmin.SourceAt over the guide sources.
	GuideSourceAt(ctx context.Context, address Secret) (string, error)
	// ForceRefreshGuideSource is RefreshGuideSource past the shrink gate
	// (ShouldHoldGuide), recorded in the audit log, as ForceRefreshSource.
	ForceRefreshGuideSource(ctx context.Context, id string) (Job, error)
	ListGuideChannels(ctx context.Context, id string, query GuideChannelQuery) (GuideChannelPage, error)
	// SetChannelGuide stores an administrator's mapping for one channel:
	// an override, off, or back to automatic (Match none, which the next
	// refresh matches again).
	SetChannelGuide(ctx context.Context, channelID string, channelRevision int64, mapping GuideMapping) (SourceChannel, error)
	// SuggestGuideChannels offers a live channel, at most limit, the guide
	// channels of the enabled guide sources that could be its own
	// (SuggestGuideChannels), for an administrator to pick one, through a
	// GuideNamesCache: Partial when a guide source's names did not fit. It
	// writes nothing. A scheduled channel, which has no guide mapping, is
	// not found.
	SuggestGuideChannels(ctx context.Context, channelID string, limit int) (GuideSuggestions, error)
	// ChannelsTurnedOn is told of live channels an administrator turned on.
	// A guide writes rows only for channels that are on (MappableChannel),
	// so it asks (GuideRequests) for a refresh of each guide source that could publish their programs. It
	// returns once that is done; the caller runs it apart from the request
	// that turned the channels on.
	ChannelsTurnedOn(ctx context.Context, turned TurnedOn)
}

// MaxTurnedOnKept bounds the channel ids the server keeps for the guide
// part (Parts.ChannelsTurnedOn) while it works through earlier ones or
// live channels are off. Past it, a source's channels are kept as the
// source, and others as every channel.
const MaxTurnedOnKept = 20_000

// TurnedOn names live channels an administrator turned on, for the guide
// part (GuideAdmin.ChannelsTurnedOn): those listed, every channel that is
// on of the sources listed, or every live channel that is on.
type TurnedOn struct {
	ChannelIDs []string
	// Source, when set, is the live source of every one of ChannelIDs:
	// the server keeps the source in their place past MaxTurnedOnKept.
	Source string
	// Sources take every channel of theirs that is on as turned on.
	Sources []string
	// All takes every live channel that is on as turned on.
	All bool
}

// StreamAdmin is the admin stream list: what is being ingested and who is
// watching.
type StreamAdmin interface {
	Streams(ctx context.Context) ([]IngestStatus, []Session, ScratchUsage, error)
	// StopStream stops a stream at an administrator's word (Hub.StopIngest)
	// and records it in the audit log; ErrNotFound when no such stream runs
	// on this server.
	StopStream(ctx context.Context, ingestID string) (IngestStatus, error)
	// Resting lists the channels resting after they failed (Hub.Resting).
	Resting(ctx context.Context) []RestingChannel
	// Standings is how the running streams stand to each other (Hub.Standings).
	Standings(ctx context.Context) Standings
}
