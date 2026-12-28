package livetv

import (
	"context"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// Bounds of a source.
const (
	// MaxSources is how many live sources a server holds.
	MaxSources = 20
	// MaxPlaylistBytes, MaxPlaylistLineBytes and MaxPlaylistEntries bound a
	// playlist document, so that a hostile or broken one costs a bounded
	// amount of memory and work. They do not bound how many channels a
	// source has: a document within them is read whole, and one past any of
	// them is refused as too_large, never cut, so a source always has every
	// channel its document lists or keeps what it had.
	//
	// Bytes and entries are counted without the stored video files a document
	// lists beside its channels, which are never channels: a provider's whole
	// catalog of films and episodes can be many times the size of its channel
	// list. MaxPlaylistDocumentBytes bounds the document with them.
	//
	// 64 MiB is ten times the largest real list seen (16,016 channels in
	// 6 MiB, about 390 bytes an entry), so it holds about 170,000 entries
	// of that size; it is also the guide file's bound. MaxPlaylistEntries
	// bounds what a document of short entries could make of those bytes:
	// 200,000 entries, about 200 MiB of memory at the most while they are
	// keyed.
	MaxPlaylistBytes         = 64 << 20
	MaxPlaylistDocumentBytes = 1 << 30
	MaxPlaylistLineBytes     = 16 << 10
	MaxPlaylistEntries       = 200_000
	// MaxStreamLimit is the largest connection limit a playlist source takes.
	MaxStreamLimit = 16
	// DefaultStreamLimit is a playlist source's limit when none is given:
	// one connection, the limit most accounts of that kind have. The limit
	// is counted per source: two sources made from one account each count
	// their own, so together they can open more connections than the
	// account allows. The admin interface says so beside the field.
	DefaultStreamLimit = 1
	// DefaultRefreshInterval is how often a source's lineup is read again.
	DefaultRefreshInterval = 6 * time.Hour
)

// Location is where a playlist or a guide document is read from: exactly one
// of an address the server fetches, or a file in the server's TV import
// directory (SILO_TV_IMPORT_DIR, a read-only mount; the path is relative to
// it, and containment and symlinks are checked when the file is opened).
type Location struct {
	URL  Secret
	File string
}

// TunerConfig reaches a network tuner that answers the discovery documents
// discover.json and lineup.json and serves a channel as a transport stream
// over HTTP. BaseURL includes the device's optional path prefix. A tuner may
// be on a private network without any switch. Remote devices can serve
// streams on other ports. The adapter refuses lineup addresses outside
// BaseURL's host (SameDevice, RejectOtherHost) and makes its client with
// AddressPolicy.DeviceHost. AddressPolicy has the whole rule.
//
// A device that discovery found is added by its DeviceID; its address is
// then the one the discovery reply came from, never one the reply names, so
// a device cannot point the server at another host.
type TunerConfig struct {
	BaseURL Secret
	// DeviceID, on a create or an edit that gives no BaseURL, names a device
	// discovery found: the server looks its address up itself, so an
	// administrator never has to read one. It is not stored.
	DeviceID string
}

// PlaylistConfig is an extended playlist of channels, each an HTTP address
// of a transport stream or of an HLS playlist of transport stream segments
// (clear, or AES-128 with the key itself), with channel id, name, number,
// logo and group attributes. There is no discovery: the document is the
// lineup.
type PlaylistConfig struct {
	Location Location
	// Headers are sent with every request to the source.
	Headers map[string]Secret
	// AllowPrivate lets the source reach addresses on private networks:
	// any of them, not only the one its address names, since a redirect
	// may lead anywhere. Without it only public addresses are reached.
	// Loopback, link-local and metadata addresses are always refused. On
	// this server only the configured host and port can qualify (AddressPolicy).
	AllowPrivate bool
}

// SourceConfig is how a source is reached: Tuner for a tuner source and
// Playlist for a playlist source, by the source's kind. It is stored
// encrypted, whole, in tv_sources.config_ciphertext.
type SourceConfig struct {
	Tuner    *TunerConfig
	Playlist *PlaylistConfig
}

// SourceStatus is the outcome of a source's last refresh.
type SourceStatus string

const (
	SourceNeverRefreshed SourceStatus = "never_refreshed"
	SourceOK             SourceStatus = "ok"
	// SourceFailed carries one of the refresh failure codes below in
	// Source.StatusCode. No message from the source is kept.
	SourceFailed SourceStatus = "failed"
)

// Refresh and test failure codes: why a source could not be read.
const (
	FailureUnreachable = "unreachable"
	// FailureTimedOut is a source that did not begin to answer in time, and
	// FailureDownloadTimedOut one whose document had not all arrived in time.
	FailureTimedOut          = "timed_out"
	FailureDownloadTimedOut  = "download_timed_out"
	FailureDenied            = "denied"
	FailureBlockedAddress    = "blocked_address"
	FailureUnsupportedFormat = "unsupported_format"
	FailureTooLarge          = "too_large"
	FailureNoChannels        = "no_channels"
	FailureFileNotFound      = "file_not_found"
	// FailureStoreFailed is a refresh that read its document and could not
	// store what it read: a guide whose publication failed, a lineup that
	// could not be applied. The source answered; the server did not keep it.
	FailureStoreFailed = "store_failed"
)

// NumberMode says what a refresh does with the numbers a source gives.
type NumberMode string

const (
	// NumberModeSource gives each imported channel the source's number
	// unless an administrator set one.
	NumberModeSource NumberMode = "source"
	// NumberModeIgnore leaves imported channels without a number.
	NumberModeIgnore NumberMode = "ignore"
	// NumberModeListOrder numbers the source's channels itself, by their
	// place in its list, from the source's NumberStart. A number once given
	// stays with its channel: a refresh that reorders the list gives none
	// again, and a channel listed for the first time gets the next number
	// free after the highest the source gave, in list order. A number an
	// administrator set (number_overridden) is kept, and the numbers given
	// pass over the whole numbers set by hand in the source. Turning the mode
	// on, or changing NumberStart while it is on, numbers every channel the
	// administrator did not number again, in the order the channels were
	// added. Numbers of two sources may be the same.
	NumberModeListOrder NumberMode = "list_order"
)

// Bounds of Source.NumberStart, and of the numbers NumberModeListOrder
// gives: a renumber that would pass MaxListNumber is refused, and a
// channel a refresh would number past it stays without a number.
const (
	MinNumberStart = 1
	MaxNumberStart = 1_000_000
	MaxListNumber  = 99_999_999
)

// NewChannels says what a refresh does with a channel a source lists for
// the first time.
type NewChannels string

const (
	// NewChannelsOff adds it turned off: an administrator turns it on.
	NewChannelsOff NewChannels = "off"
	// NewChannelsOn adds it turned on.
	NewChannelsOn NewChannels = "on"
	// NewChannelsGroups adds it turned on when its group is one the source
	// follows (Source.FollowedGroups), and off otherwise. Following a group
	// also turns on the channels it has, once; a channel of it turned off
	// afterwards stays off. A group no longer followed turns nothing off.
	NewChannelsGroups NewChannels = "groups"
)

// MaxFollowedGroups bounds Source.FollowedGroups, as MaxSwitchGroups bounds
// a switch.
const MaxFollowedGroups = MaxSwitchGroups

// Bounds of Source.RemoveUnlistedAfterDays.
const (
	// DefaultRemoveUnlistedAfterDays is how long a new source keeps a
	// channel it stopped listing: long enough that a provider's bad day or
	// a renamed group does not take favorites, hand-set names and numbers,
	// collections and mappings with it.
	DefaultRemoveUnlistedAfterDays = 7
	MaxRemoveUnlistedAfterDays     = 365
)

// RemovalStalledAfter is how many refreshes since a source's removal clock
// last moved must have failed or been held before the source says its
// removal is stalled (Source.RemovalStalled).
const RemovalStalledAfter = 3

// Source is a live source: the row every source has (tv.Source) and what
// only a tuner or playlist source has. It never carries its config; whether
// one is stored is ConfigPresent.
type Source struct {
	tv.Source
	ConfigPresent bool
	// AddressOrigin is AddressOrigin of the stored address, set by the reads
	// and writes an administrator is answered from; empty for a file, and
	// when no address is stored or it cannot be read.
	AddressOrigin string
	// AddressFile is the import-directory path the source is read from, set
	// where AddressOrigin is; empty for a web address.
	AddressFile string
	// ConfigGeneration counts changes of the config. A connection pool, an
	// ingest and a stored locator belong to one generation.
	ConfigGeneration int64
	// StreamLimit is how many upstream connections the source allows at
	// once. For a tuner it is the device's tuner count, read at refresh.
	StreamLimit int
	NumberMode  NumberMode
	// NumberStart is the first number NumberModeListOrder gives; 1 unless
	// set.
	NumberStart int
	// NewChannels is what a refresh does with a channel listed for the first
	// time; NewChannelsOff unless set. FollowedGroups are the groups
	// NewChannelsGroups keeps on, by their name in the source (an empty name
	// is the channels in no group).
	NewChannels    NewChannels
	FollowedGroups []string
	// TurnedOn is, in the answer of an edit, how many channels the edit
	// turned on by following groups; 0 elsewhere.
	TurnedOn int
	// RefreshInterval is how often the lineup is read; 0 means only when an
	// administrator asks, apart from recovery after a restore or an edit.
	RefreshInterval time.Duration
	// RemoveUnlistedAfterDays is how many days a channel the source stopped
	// listing is kept before it is deleted, counted from the first applied
	// refresh that did not list it; past them it goes once two refreshes
	// that count have not listed it, and at 0 at the first that counts.
	// Within them, a channel listed again is as it was. Only time the
	// source is on and refreshing successfully counts, a day at most for
	// one gap between two refreshes (two refresh intervals when that is
	// less), and only a refresh that follows a successful one while the
	// source is on, and that the shrink gate judged, counts and deletes:
	// so not the first after the source is turned on, after a refresh that
	// failed or was held, after its address, refresh interval, window or
	// ChangesHeavily changed, or after a backup was restored.
	RemoveUnlistedAfterDays int
	// ChangesHeavily keeps the shrink gate from holding the source's
	// refreshes that mark most of its channels absent (HeldShrank); a list
	// whose channels all changed identity (HeldRekeyed) is still held.
	ChangesHeavily bool
	// InferProgramKinds works out what a program on the source's channels
	// is where the guide does not say (internal/tv/programkind).
	InferProgramKinds bool
	// DeviceID is a tuner's own id, by which a second source for the same
	// device is refused. Empty for a playlist.
	DeviceID   string
	Status     SourceStatus
	StatusCode string
	// Held is what the last refresh read when it was held (Status
	// SourceHeld), nil otherwise.
	Held *HeldRefresh
	// LastRefreshAt is the last refresh, whatever came of it.
	LastRefreshAt *time.Time
	RefreshHealth
	// ChannelCount, PresentCount and EnabledCount count the source's
	// channels, those the last refresh still listed, and those turned on.
	ChannelCount, PresentCount, EnabledCount int
	// PresentEnabledCount counts channels that are both listed and on.
	PresentEnabledCount int
	// MappedCount counts the channels a guide maps (by override, guide id
	// or name); UnmappedCount those the last refresh listed that no guide
	// maps and that are not set to no guide (off); SharedGuideIDCount those
	// of the unmapped that are so because their guide id is used for
	// unrelated channels, by other channels of the source or by the guide
	// (GuideMatchSharedID).
	MappedCount, UnmappedCount, SharedGuideIDCount int
	// RemovalDue counts the channels the source no longer lists whose days
	// are up (SourceChannel.RemovalIn 0) and that one refresh that moved the
	// removal clock has already not listed (any, at a window of 0): the
	// source deletes them by its second successful refresh from now, unless
	// it lists them.
	RemovalDue int
	// RemovalStalled says the source, on and with channels it no longer
	// lists, removes none of them because its refreshes keep failing or
	// being held: RemovalStalledAfter of them were since its removal clock
	// last moved. The next refresh that moves the clock ends it.
	RemovalStalled bool
}

// SourceEdit creates or changes a source. A nil member keeps what is stored;
// Config replaces the whole config and starts a new generation.
type SourceEdit struct {
	Name        *string
	Enabled     *bool
	Config      *SourceConfig
	StreamLimit *int
	NumberMode  *NumberMode
	NumberStart *int
	NewChannels *NewChannels
	// FollowedGroups replaces the followed groups whole; nil keeps them.
	FollowedGroups          *[]string
	RefreshInterval         *time.Duration
	RemoveUnlistedAfterDays *int
	ChangesHeavily          *bool
	InferProgramKinds       *bool
}

// KeyMethod says which attribute a channel's key was made from.
type KeyMethod string

const (
	// KeyChannelID is the entry's own channel id attribute: the stable case.
	KeyChannelID KeyMethod = "channel_id"
	// KeyLocator is the stream id: a digest of the last path segment of the
	// entry's address. The usual case for a playlist.
	KeyLocator KeyMethod = "locator"
	// KeyNumber is the entry's number, for an address with no last segment.
	KeyNumber KeyMethod = "number"
	// KeyGuideID is the entry's guide id, when it has nothing else.
	KeyGuideID KeyMethod = "guide_id"
	// KeyTuner is a tuner channel's guide number.
	KeyTuner KeyMethod = "tuner"
)

// LineupChannel is one channel a source lists, as a refresh reads it.
type LineupChannel struct {
	// Key is the channel's identity within its source
	// (tv.Channel.SourceChannelID). The same key is the same channel across
	// refreshes, whatever else about the entry changed. At most 512 bytes.
	Key       string
	KeyMethod KeyMethod
	// LegacyKey is a query-only locator key an older import could have
	// assigned to this stream or another one. It never identifies a row
	// without checking that row's stored address.
	LegacyKey string
	// BaseKey is the unqualified locator key when Key was host-disambiguated
	// because entries on different hosts shared BaseKey. Empty otherwise. It
	// never identifies a stored row without checking that row's stored address.
	BaseKey string
	// HostKey is the host-qualified locator key for a KeyLocator entry whose
	// address has a host. It allows a refresh to keep a channel on its
	// existing host-qualified row after a colliding peer on another host is
	// removed.
	HostKey string
	// GuideID is the id a guide document knows the channel by; several
	// channels may share one. Empty when the source gives none.
	GuideID string
	Name    string
	Number  string
	Group   string
	Logo    Secret
	// Locator is what the source's adapter opens to get the channel's
	// transport stream. For a playlist it is the entry's address.
	Locator Secret
	// Codecs, when the source declares them (a tuner's lineup does).
	VideoCodec, AudioCodec string
	// Unsupported is "unsupported_source" for a channel the source marks as
	// one the server cannot package (encrypted, or a codec it refuses).
	Unsupported string
}

// Lineup is what a source lists now.
type Lineup struct {
	Channels []LineupChannel
	// Capacity is how many streams the source can serve at once when the
	// source itself says (a tuner's tuner count); 0 when it does not.
	Capacity int
	// DeviceID is a tuner's id.
	DeviceID string
	// Rejected counts entries left out, by reason.
	Rejected map[RejectReason]int
}

// RejectReason says why a playlist entry is not a channel.
type RejectReason string

const (
	RejectNoAddress RejectReason = "no_address"
	RejectScheme    RejectReason = "unsupported_scheme"
	RejectNotStream RejectReason = "not_a_transport_stream"
	// RejectStoredFile is a stored video file, a film or an episode, listed
	// beside the channels.
	RejectStoredFile RejectReason = "stored_file"
	RejectDuplicate  RejectReason = "duplicate"
	// RejectConflictingID makes the adapter refuse the entire document.
	RejectConflictingID RejectReason = "conflicting_id"
	RejectNoName        RejectReason = "no_name"
	// RejectOtherHost is a tuner lineup entry whose address is not on the
	// device's own host. The port is not compared.
	RejectOtherHost RejectReason = "other_host"
)

// SourceChannel is a channel of a live source as an administrator maps it:
// the lineup row (tv.Channel, whose number, name and enabled flag are what
// viewers get) and what the source said last.
type SourceChannel struct {
	tv.Channel
	// LogoURL is where the channel's logo can be fetched now: the one an
	// administrator uploaded, else its source's. The store leaves it empty.
	LogoURL   string
	KeyMethod KeyMethod
	// SourceName, SourceNumber and SourceGroup are what the last refresh
	// read. A refresh writes them always, and writes the channel's own name
	// and number only where an administrator has not set one
	// (NameOverridden, NumberOverridden).
	SourceName, SourceNumber, SourceGroup string
	NameOverridden, NumberOverridden      bool
	GuideID                               string
	LastSeenAt                            *time.Time
	// RemovalIn is, for a channel the source no longer lists, the time the
	// source must still be on and refreshing successfully before a refresh
	// deletes it (Source.RemoveUnlistedAfterDays), 0 when it is up; nil for
	// a channel listed now.
	RemovalIn              *time.Duration
	VideoCodec, AudioCodec string
	Unsupported            string
	// UnsupportedAt is when Unsupported was found at open (Playability);
	// nil when the source's lineup marks the channel, or it has no mark.
	UnsupportedAt *time.Time
	Guide         GuideMapping
}

// Bounds of the admin reads and writes of a source's channels: a source
// has no bound of its own on how many it has, so they are paged, and a
// switch of many names them by group or as all of them.
const (
	// DefaultSourceChannelPage and MaxSourceChannelPage are the default and
	// the largest page of a source's channels.
	DefaultSourceChannelPage = 500
	MaxSourceChannelPage     = 1000
	// DefaultSourceGroupPage and MaxSourceGroupPage page a source's groups.
	DefaultSourceGroupPage = 500
	MaxSourceGroupPage     = 1000
	// MaxSwitchChannelIDs and MaxSwitchGroups bound one ChannelSwitch.
	MaxSwitchChannelIDs = 10000
	MaxSwitchGroups     = 500
	// MaxChannelSearchBytes bounds SourceChannelQuery.Search.
	MaxChannelSearchBytes = 200
	// MaxGroupBytes bounds a group a query or a switch names, as the
	// playlist parser bounds an entry's group (2,048 bytes). A channel id
	// is bounded by MaxIDBytes.
	MaxGroupBytes = 2048
)

// SourceChannelFilter keeps some of a source's channels; the zero value
// keeps them all.
type SourceChannelFilter struct {
	// Group keeps the channels whose source group is this one; an empty
	// string keeps those with none.
	Group   *string
	Enabled *bool
	Present *bool
	// Matched keeps the channels a guide maps (by override, guide id or
	// name), or those none does. Match keeps those with this one match, and
	// none when Matched contradicts it.
	Matched *bool
	Match   GuideMatch
	// Playable keeps the channels that can be played, or those their
	// source said or the server found cannot (an unsupported reason).
	Playable *bool
	// Search keeps the channels whose name, source name, number, group or
	// guide id holds it, compared without case.
	Search string
}

// Narrows reports a filter that can keep less than every channel.
func (f SourceChannelFilter) Narrows() bool {
	f.Search = strings.TrimSpace(f.Search)
	return f != SourceChannelFilter{}
}

// SourceChannelQuery asks for a page of a source's channels, in the order
// they were added.
type SourceChannelQuery struct {
	SourceChannelFilter
	// ChannelID selects one channel of the source by its lineup id.
	ChannelID string
	// After is the id of the last channel of the page before; empty starts
	// at the first.
	After string
	// Limit is at most MaxSourceChannelPage; 0 is DefaultSourceChannelPage.
	Limit int
}

// SourceChannelPage is a page of a source's channels; More says another
// page follows.
type SourceChannelPage struct {
	Channels []SourceChannel
	More     bool
	// Matching is how many channels the query keeps in all, on a first page
	// (no After) alone; nil on the others.
	Matching *int
}

// SourceGroupQuery asks for a page of a source's groups, by name.
type SourceGroupQuery struct {
	// Names keeps only exact matches, including the empty group name.
	Names []string
	// After is the last group of the page before; nil starts at the first.
	After *string
	// Limit is at most MaxSourceGroupPage; 0 is DefaultSourceGroupPage.
	Limit int
	// Search, when set, keeps the groups whose name holds it, whatever the
	// case: a picker finds a group without reading every page.
	Search string
}

// MaxSourceGroupSearchBytes bounds SourceGroupQuery.Search.
const MaxSourceGroupSearchBytes = 200

// SourceGroup is one group of a source's channels, as the source names it
// (SourceChannel.SourceGroup; empty for channels in none), with how many
// channels it has, how many the last refresh listed, and how many are on.
type SourceGroup struct {
	Name                       string
	Channels, Present, Enabled int
}

// SourceGroupPage is a page of a source's groups.
type SourceGroupPage struct {
	Groups []SourceGroup
	More   bool
}

// ChannelSwitch turns channels of one source on or off: all of them, those
// of some groups, or some by id. Exactly one of All, Groups and ChannelIDs
// is given. An id that is not a channel of the source is passed over.
type ChannelSwitch struct {
	Enabled    bool
	All        bool
	Groups     []string
	ChannelIDs []string
	// Filter selects the channels it keeps; it must narrow.
	Filter *SourceChannelFilter
	// Expected is how many channels the caller was shown the switch selects,
	// by any way but ChannelIDs. It is counted under the locks the switch
	// writes under: when it selects another number then, as after a refresh
	// that added channels, the switch changes nothing and is
	// tv.ErrSwitchCountChanged.
	Expected *int
}

// SwitchResult says how many channels a switch selected, and how many of
// them it changed (the others already were as asked).
type SwitchResult struct {
	Matched, Changed int
	// TurnedOn are the ids of the channels it turned on.
	TurnedOn []string
}

// RefreshResult is what a refresh did to a source's channels.
type RefreshResult struct {
	Added, Updated, Absent, Unchanged int
	// Removed counts the channels the refresh deleted: absent for longer
	// than the source keeps them (Source.RemoveUnlistedAfterDays).
	Removed  int
	Rejected map[RejectReason]int
}

// SourceStore is what the live core reads of the stored sources, and what a
// feed records of a channel it opened (tv_sources, tv_channels and
// tv_channel_locators). A config and each locator are stored encrypted, and
// given back only through Config and the locator reads. An administrator's
// reads and writes are SourceAdmin's.
type SourceStore interface {
	// GetPlaybackSource reads the source row without aggregating channel
	// counts. It supplies the switch, generation, limit and cooldown state.
	GetPlaybackSource(ctx context.Context, id string) (Source, error)
	// Config decrypts a source's config for its adapter.
	Config(ctx context.Context, id string) (SourceConfig, int64, error)
	// EnabledConfig reads the switch and configuration together. It returns
	// ErrNotAvailable when a source has been turned off.
	EnabledConfig(ctx context.Context, id string) (SourceConfig, int64, error)
	// LocatorVersion decrypts a channel's stream address for its adapter, with
	// the config generation it was stored under and its version, which changes
	// with the address. A channel with no address stored answers
	// ErrUpstreamUnavailable, not ErrNotFound: the channel exists and its
	// address is coming. That is the state every live channel is in after a
	// restore, which carries no address (MissingLocators).
	LocatorVersion(ctx context.Context, channelID string) (Secret, int64, time.Time, error)
	// Locator is LocatorVersion without the version.
	Locator(ctx context.Context, channelID string) (Secret, int64, error)
	// MarkUnplayableIf is Playability.MarkUnplayable for a mark an open found,
	// made only if the channel still has the address of version: a late mark
	// must not lock a new address out.
	MarkUnplayableIf(ctx context.Context, channelID string, mark Unplayable, version time.Time) error
	// ClearUnplayable clears a mark made at open on a channel whose stream has
	// just played from the address of version, with the codecs it found.
	ClearUnplayable(ctx context.Context, channelID, video, audio string, version time.Time) error
	// MissingLocators lists the enabled sources that have a present channel
	// without an address or still using an obsolete configuration. The
	// source part refreshes each of them when
	// the server starts, whatever its refresh interval, so a restored server
	// plays again without an administrator's help.
	MissingLocators(ctx context.Context) ([]string, error)
	ListSourceChannels(ctx context.Context, sourceID string) ([]SourceChannel, error)
}
