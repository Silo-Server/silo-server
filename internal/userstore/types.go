package userstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ProfileName is a profile's ID and name, as a name check reads them.
type ProfileName struct {
	ID   string
	Name string
}

// Profile represents a user profile.
type Profile struct {
	ID               string
	Name             string
	Avatar           string
	PINHash          string
	IsChild          bool
	IsPrimary        bool
	MaxContentRating string
	// MaxAdvisoryAge is the profile's advisory-age limit (see
	// access.MaturityLimits.MaxAdvisoryAge); 0 means no limit and is stored
	// as NULL.
	MaxAdvisoryAge int
	// PINRevision advances whenever this profile's PIN is set, changed or
	// cleared. Profile verification tokens are bound to it, so a PIN change
	// invalidates the profile's outstanding tokens while edits to any other
	// field, or to another profile, leave them valid.
	PINRevision int64
	// RequireAdvisoryAge hides titles with no advisory age from the profile
	// (see access.MaturityLimits.RequireAdvisoryAge). It only takes effect
	// with a MaxAdvisoryAge limit.
	RequireAdvisoryAge bool
	// RequestsBlocked keeps the profile out of requests and request discovery
	// even when its account may request. Stored as a block, not an allow, so
	// the zero value of a profile built anywhere keeps today's behavior.
	RequestsBlocked bool
	// ExcludedTags are custom tags the profile may not see: a movie or series
	// carrying one is hidden from it (see access.MaturityLimits.ExcludedTags).
	// Stored as normalized by access.NormalizeTags; empty means none.
	ExcludedTags               []string
	QualityPreference          string
	Language                   string
	PreferredMetadataLanguage  string // ISO 639-1; "" = inherit library metadata language
	SubtitleLanguage           string
	SubtitleMode               string
	AutoSkipIntro              bool
	AutoSkipCredits            bool
	AutoSkipRecap              bool
	AutoPlayNextPreview        bool
	ShowForcedSubtitles        bool
	LibraryRestrictionsEnabled bool
	AllowedLibraryIDs          []int
	// AllowedTitleIDs are the movies and series the profile may watch above
	// its maturity limits (access.MaturityLimits.AllowedTitleIDs): its title
	// allowances plus the titles of its live-allowed collections, sorted.
	// Read-only here; only single-profile reads fill it, and the allowance
	// service writes the rows.
	AllowedTitleIDs    []string
	MaxPlaybackQuality string
	// SyncID is the profile's shared ID: a lower-case UUID that is the same
	// for this profile on every server its person uses; "" when it has none.
	SyncID string
	// AvatarSourceSHA256 is the lower-case hex SHA-256 that names an uploaded
	// avatar: the hash the uploader supplied, or of the bytes this server
	// received. It is "" when the avatar is not an upload, and for an upload
	// that predates the column until profileAvatarSourceSHA256 in the
	// handlers records the hash of the stored original, a re-encoded file.
	AvatarSourceSHA256 string
	CreatedAt          string
	UpdatedAt          string
}

// DeviceSettingEntry is a server-managed setting override scoped to one
// durable app/device identity for one profile within a user.
type DeviceSettingEntry struct {
	ProfileID      string
	DeviceID       string
	DeviceName     string
	DevicePlatform string
	Key            string
	Value          string
	UpdatedAt      string
}

// DeviceEntry is a durable app/device identity observed for one profile
// within a user. It lets admins configure a device before it has overrides.
type DeviceEntry struct {
	ProfileID      string
	DeviceID       string
	DeviceName     string
	DevicePlatform string
	// LastSeenAt is an RFC3339 timestamp. Every store formats it the same way so
	// callers can parse it and compare it against other RFC3339 timestamps.
	LastSeenAt string
}

// UpdateProfileInput holds optional fields for updating a profile.
type UpdateProfileInput struct {
	Name *string
	// Avatar replaces the avatar reference. It also clears the avatar's
	// source hash unless AvatarSourceSHA256 comes with it, so a hash never
	// outlives the picture it names.
	Avatar *string
	// AvatarSourceSHA256 is the source hash of an uploaded avatar, written
	// only together with Avatar; Profile.AvatarSourceSHA256 says what it is.
	AvatarSourceSHA256 *string
	// PINHash replaces the profile's PIN: a bcrypt hash the caller made
	// (passwordhash.Generate) before opening any transaction, or "" to remove
	// the PIN.
	PINHash          *string
	IsChild          *bool
	MaxContentRating *string
	// MaxAdvisoryAge: nil leaves the limit untouched, 0 clears it, and a
	// positive age sets it.
	MaxAdvisoryAge *int
	// RequireAdvisoryAge: nil leaves it untouched.
	RequireAdvisoryAge *bool
	// RequestsBlocked: nil leaves it untouched.
	RequestsBlocked *bool
	// ExcludedTags: nil leaves them untouched, and an empty list clears them.
	ExcludedTags               *[]string
	QualityPreference          *string
	Language                   *string
	PreferredMetadataLanguage  *string
	SubtitleLanguage           *string
	SubtitleMode               *string
	AutoSkipIntro              *bool
	AutoSkipCredits            *bool
	AutoSkipRecap              *bool
	AutoPlayNextPreview        *bool
	ShowForcedSubtitles        *bool
	LibraryRestrictionsEnabled *bool
	AllowedLibraryIDs          *[]int
	MaxPlaybackQuality         *string
}

// ProgressKey is the keyset position ListProgressPage resumes after: the
// (UpdatedAt, MediaItemID) of the last row a caller already holds, copied
// verbatim from a WatchProgress that ListProgressPage returned. The pair is
// unique per profile (media_item_id is in the primary key), so together with
// the fixed ORDER BY updated_at DESC, media_item_id DESC it orders every row
// totally. UpdatedAt keeps whatever sub-second precision the store keeps, so
// a round trip through the string compares equal to the stored value.
type ProgressKey struct {
	UpdatedAt   string
	MediaItemID string
}

// ListKey is the keyset position ListFavoritesPage, ListWatchlistPage and
// ListNotInterestedPage resume after: the (AddedAt, MediaItemID) of the last
// row a caller already holds, copied verbatim from an entry the page
// returned. media_item_id is unique per profile in each table, so with the fixed
// ORDER BY added_at DESC, media_item_id DESC the pair orders every row
// totally, and a row added or removed between pages neither repeats nor
// hides another.
type ListKey struct {
	AddedAt     string
	MediaItemID string
}

// HistoryKey is the keyset position of one visible history row in
// (watched_at DESC, id DESC) order, in the store's own string form.
type HistoryKey struct {
	WatchedAt string
	ID        string
}

// WatchProgress represents watch progress for a media item.
type WatchProgress struct {
	ProfileID       string
	MediaItemID     string
	PositionSeconds float64
	DurationSeconds float64
	Completed       bool
	UpdatedAt       string
	// UpdatedAtTime is UpdatedAt at the store's full precision, which
	// UpdatedAt's whole seconds can lose. Zero when the store sets only
	// UpdatedAt.
	UpdatedAtTime  time.Time
	LastFileID     *int
	LastResolution *string
	LastHDR        *bool
	LastCodecVideo *string
	LastEditionKey *string
}

const (
	HomeSurfaceContinueWatching = "continue_watching"
	HomeSurfaceNextUp           = "next_up"
)

type HomeItemDismissal struct {
	ProfileID         string
	Surface           string
	MediaItemID       string
	SeriesID          *string
	ProgressUpdatedAt *string
	DismissedAt       string
}

// VersionHints stores the file version traits from the last playback session.
type VersionHints struct {
	FileID     int
	Resolution string
	HDR        bool
	CodecVideo string
	EditionKey string
}

// WatchHistoryEntry represents a single watch history record.
type WatchHistorySource string

const (
	WatchHistorySourceLegacy      WatchHistorySource = "legacy"
	WatchHistorySourceManual      WatchHistorySource = "manual"
	WatchHistorySourcePlayback    WatchHistorySource = "playback"
	WatchHistorySourceImport      WatchHistorySource = "import"
	WatchHistorySourceJellycompat WatchHistorySource = "jellycompat"
	WatchHistorySourceTrakt       WatchHistorySource = "trakt"
	WatchHistorySourceSimkl       WatchHistorySource = "simkl"
	WatchHistorySourceMDBList     WatchHistorySource = "mdblist"
)

// pluginWatchSource is the source of plays a watch-sync plugin imported:
// plugin:<installation id>:<capability id>, the plugin provider key
// (watchsync.PluginProviderKey). A watch-sync capability id is a lowercase
// path-safe slug, as the plugin manifest requires.
var pluginWatchSource = regexp.MustCompile(`^plugin:([1-9][0-9]{0,9}):([a-z0-9]+(?:[._-][a-z0-9]+)*)$`)

// maxPluginCapabilityID bounds a plugin watch source's capability id.
const maxPluginCapabilityID = 128

// PluginWatchSource is the source of a play a watch-sync plugin capability
// of an installation imported.
func PluginWatchSource(installationID int, capabilityID string) WatchHistorySource {
	return WatchHistorySource(fmt.Sprintf("plugin:%d:%s", installationID, capabilityID))
}

// ParsePluginWatchSource reads PluginWatchSource; false for anything else,
// including a zero or overflowing installation id and an overlong or
// malformed capability id.
func ParsePluginWatchSource(source string) (installationID int, capabilityID string, ok bool) {
	m := pluginWatchSource.FindStringSubmatch(source)
	if m == nil || len(m[2]) > maxPluginCapabilityID {
		return 0, "", false
	}
	id, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || id <= 0 || id > math.MaxInt32 {
		return 0, "", false
	}
	return int(id), m[2], true
}

// WatchIdentity is the write-once archive payload stored with each history
// row so that StableIdentityResolver can re-resolve a content ID after a
// rescan or catalog rebind without hitting the catalog at query time.
type WatchIdentity struct {
	StableType        string            `json:"stable_type,omitempty"`
	ProviderIDs       map[string]string `json:"provider_ids,omitempty"`
	SeriesProviderIDs map[string]string `json:"series_provider_ids,omitempty"`
	Season            *int              `json:"season,omitempty"`
	Episode           *int              `json:"episode,omitempty"`
}

type WatchHistoryEntry struct {
	ID          string
	ProfileID   string
	MediaItemID string
	WatchedAt   string
	// WatchedAtTime is WatchedAt at the store's full precision, which
	// WatchedAt's whole seconds can lose. Zero when the store sets only
	// WatchedAt.
	WatchedAtTime   time.Time
	DurationSeconds float64
	Completed       bool
	Source          WatchHistorySource
	Identity        WatchIdentity
}

// CompletedHistoryKey is the keyset position ListCompletedHistory resumes
// after: the last row a caller already holds, in the fixed (watched_at ASC,
// id ASC) order. Build it with WatchHistoryEntry.CompletedHistoryKey so
// WatchedAt keeps the store's full precision; a whole-second key would
// repeat or skip rows that share its second.
type CompletedHistoryKey struct {
	WatchedAt string
	ID        string
}

// CompletedHistoryKey returns the keyset position of e, a row
// ListCompletedHistory returned.
func (e WatchHistoryEntry) CompletedHistoryKey() *CompletedHistoryKey {
	watchedAt := e.WatchedAt
	if !e.WatchedAtTime.IsZero() {
		watchedAt = e.WatchedAtTime.Format(time.RFC3339Nano)
	}
	return &CompletedHistoryKey{WatchedAt: watchedAt, ID: e.ID}
}

type CompletedHistoryQuery struct {
	ProfileID      string
	MediaItemIDs   []string
	IncludeSources []WatchHistorySource
	ExcludeSources []WatchHistorySource
	// After, when set, starts the page after this row. Paging by key reads
	// only the page; Offset re-reads every row before it, and a row added or
	// hidden mid-walk shifts later pages.
	After  *CompletedHistoryKey
	Limit  int
	Offset int
}

type CompletedHistoryItemQuery struct {
	ProfileID      string
	MediaItemIDs   []string
	IncludeSources []WatchHistorySource
	ExcludeSources []WatchHistorySource
}

// CompletedHistoryItem is one item's visible completed plays:
// ListCompletedHistoryItems sets WatchedAt to the latest play and PlayCount to
// how many plays it has.
type CompletedHistoryItem struct {
	MediaItemID string
	WatchedAt   string
	PlayCount   int
}

// Favorite represents a favorited media item.
type Favorite struct {
	ProfileID   string
	MediaItemID string
	AddedAt     string
}

// WatchlistEntry represents a watchlist item.
type WatchlistEntry struct {
	// Version identifies the row for a conditional delete. Only GetWatchlistEntry fills it.
	Version     string `json:"-"`
	ProfileID   string
	MediaItemID string
	AddedAt     string
}

// NotInterestedEntry is a movie or series a profile marked Not interested.
type NotInterestedEntry struct {
	ProfileID   string
	MediaItemID string
	AddedAt     string
}

// Collection represents a user-created collection. CreatorProfileID owns it:
// only that profile changes it. IsShared shows it to every profile on the
// login, including profiles added later; otherwise only its creator sees it.
type Collection struct {
	ID                         string
	ProfileID                  string
	CreatorProfileID           string
	Name                       string
	Description                string
	CollectionType             string
	IsShared                   bool
	QueryDefinition            string
	SortConfig                 string
	SourceURL                  string
	SourceConfig               string
	SyncSchedule               *string
	NextSyncAt                 *time.Time
	LastSyncAt                 *time.Time
	LastSyncStatus             string
	LastSyncMessage            string
	DisplayQueryDefinition     string
	ItemCount                  int
	IncludeInServerCollections bool
	PosterURL                  string
	PosterThumbhash            string
	SortOrder                  int
	GroupID                    *string
	CreatedAt                  string
	UpdatedAt                  string
}

// VisibleTo reports whether profileID, a profile on the collection's login,
// may read the collection: it created it, or the collection is shared. Stores
// only return collections of the login they serve, so this never crosses
// logins.
func (c *Collection) VisibleTo(profileID string) bool {
	return c != nil && profileID != "" && (c.CreatorProfileID == profileID || c.IsShared)
}

type GroupSortMode string

const (
	GroupSortManual    GroupSortMode = "manual"
	GroupSortNameAsc   GroupSortMode = "name_asc"
	GroupSortNameDesc  GroupSortMode = "name_desc"
	GroupSortRecent    GroupSortMode = "recent"
	GroupSortMostItems GroupSortMode = "most_items"
)

// CollectionGroup is a per-user bucket that groups personal collections in the
// gallery view. A nil group_id on a collection means it falls into the implicit
// "Ungrouped" section (no row in this table).
type CollectionGroup struct {
	ID              string
	Name            string
	Slug            string
	DefaultSortMode GroupSortMode
	SortOrder       int
	CreatedAt       string
	UpdatedAt       string
}

type CreateCollectionInput struct {
	CreatorProfileID           string
	Name                       string
	Description                string
	CollectionType             string
	IsShared                   bool
	QueryDefinition            string
	SortConfig                 string
	SourceURL                  string
	SourceConfig               string
	SyncSchedule               *string
	NextSyncAt                 *time.Time
	DisplayQueryDefinition     string
	IncludeInServerCollections bool
	PosterURL                  string
}

type UpdateCollectionInput struct {
	// ExpectedRevision, when set, is atomically checked in the mutation transaction.
	ExpectedRevision *int64
	ID               string
	RequestProfileID string
	Name             *string
	Description      *string
	IsShared         *bool
	QueryDefinition  *string
	SortConfig       *string
	SourceURL        *string
	SourceConfig     *string
	// SourceConfigPatch atomically merges only present top-level source config members.
	// Imported collections are supported only by the PostgreSQL store.
	SourceConfigPatch          *string
	SyncSchedule               *string
	ClearSyncSchedule          bool
	NextSyncAt                 *time.Time
	ClearNextSyncAt            bool
	DisplayQueryDefinition     *string
	IncludeInServerCollections *bool
	PosterURL                  *string
	PosterThumbhash            *string
	GroupID                    **string
}

type UpdateCollectionSyncStateInput struct {
	ID         string
	Status     string
	Message    string
	ItemCount  int
	LastSyncAt time.Time
	NextSyncAt *time.Time
	// ScheduleAtStart and NextSyncAtAtStart are the collection's sync_schedule
	// and next_sync_at when the sync began. NextSyncAt is written only while
	// the stored row still holds both, so a schedule edited during the sync,
	// on any node, keeps the next_sync_at the edit wrote, even when the edit
	// saved the same cadence again. The rest of the sync state is written
	// either way.
	ScheduleAtStart   *string
	NextSyncAtAtStart *time.Time
	// RequireLastSyncAt writes nothing unless the stored last_sync_at still
	// equals LastSyncAtAtStart (nil for never synced). A failed sync sets
	// it, so it never overwrites a sync that started later and finished
	// first.
	RequireLastSyncAt bool
	LastSyncAtAtStart *time.Time
}

type CollectionItemReplacement struct {
	MediaItemID string
	Position    int
}

// CollectionItem represents an item within a collection.
type CollectionItem struct {
	CollectionID string
	MediaItemID  string
	Position     int
	AddedAt      string
}

// SettingEntry represents a key-value setting.
type SettingEntry struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// OnboardingState is one profile's progress through one onboarding tour.
// Timestamps are RFC3339 strings, empty when unset, matching the store's
// other per-profile tables.
type OnboardingState struct {
	ProfileID   string
	TourID      string
	LastStep    string
	CompletedAt string
	SkippedAt   string
	UpdatedAt   string
}

// SectionOverride represents a per-profile section customization.
type SectionOverride struct {
	ID          string
	ProfileID   string
	Scope       string
	LibraryID   string
	SectionID   string // empty for user-added sections
	Position    *int
	Hidden      bool
	Removed     bool
	SectionType string
	Title       string
	Featured    *bool
	ItemLimit   *int
	Config      string // JSON string
	CreatedAt   string
	UpdatedAt   string

	// IsUserAdded marks this override as a profile-built recipe instance
	// rather than a customization of an admin section. When true, SectionID
	// is empty and UserSectionType / UserConfig / UserTitle take precedence
	// over the legacy SectionType / Config / Title fields.
	IsUserAdded     bool
	UserSectionType string
	UserConfig      string // JSON string
	UserTitle       string

	// Lock is the server's own record on an override of a server row. Clients
	// neither send nor receive it. Nil means the entry was saved before rows
	// could lock, or while its page had no such row, and has not been compared
	// with the server's row yet (see sections.NormalizeOverrides).
	Lock *SectionLock `json:",omitempty"`
}

// SectionLockVersion is the format of the SectionLock values written now.
const SectionLockVersion = 1

// SectionLock records how an override compared with the server's row.
type SectionLock struct {
	Version int `json:"version"`
	// Base is the server's row as it was when the profile first changed it. A
	// row with a base is locked: it shows the base with the profile's changes
	// and ignores the administrator's later edits. Nil means the override
	// changes nothing but the row's position, so the row follows the server.
	Base *SectionDefinition `json:"base,omitempty"`
}

// SectionDefinition is a stored copy of a server row's definition, without
// the row's id, page and position.
type SectionDefinition struct {
	SectionType string            `json:"section_type"`
	Title       string            `json:"title"`
	TitleKey    string            `json:"title_key,omitempty"`
	TitleArgs   map[string]string `json:"title_args,omitempty"`
	Featured    bool              `json:"featured,omitempty"`
	WebOnly     bool              `json:"web_only,omitempty"`
	ItemLimit   int               `json:"item_limit"`
	Config      json.RawMessage   `json:"config,omitempty"`
}

// SectionPage is what one profile has saved about one page.
type SectionPage struct {
	Overrides []SectionOverride
	// Freeze is the profile's freeze record as stored, empty while the profile
	// gets the server's updates. It covers every page, not only this one; see
	// sections.ParseFreeze.
	Freeze string
}

// SectionFreezeVersion is the format of the freeze records written now.
const SectionFreezeVersion = 1

// MaxSectionFreezeBytes bounds one encoded freeze record.
const MaxSectionFreezeBytes = 4 << 20

// SectionFreeze is a freeze record: the server's pages as they were when the
// profile turned off updates. Pages is keyed by SectionFreezePageKey.
type SectionFreeze struct {
	Version  int                        `json:"version"`
	FrozenAt time.Time                  `json:"frozen_at"`
	Pages    map[string][]FrozenSection `json:"pages" bound:"100000"`
}

// FrozenSection is one row of a frozen page.
type FrozenSection struct {
	ID       string `json:"id"`
	Position int    `json:"position"`
	SectionDefinition
}

const (
	sectionFreezeHomeKey       = "home"
	sectionFreezeLibraryPrefix = "library:"
)

// SectionFreezePageKey names a page in a freeze record, Home for no library.
func SectionFreezePageKey(libraryID *int) string {
	if libraryID == nil {
		return sectionFreezeHomeKey
	}
	return sectionFreezeLibraryPrefix + strconv.Itoa(*libraryID)
}

// ParseSectionFreezePageKey returns the library whose page a freeze record's
// key names, nil for Home. ok is false for any other key.
func ParseSectionFreezePageKey(key string) (libraryID *int, ok bool) {
	if key == sectionFreezeHomeKey {
		return nil, true
	}
	library, ok := strings.CutPrefix(key, sectionFreezeLibraryPrefix)
	id, err := strconv.Atoi(library)
	return &id, ok && err == nil
}

// CheckSectionFreeze refuses a freeze record of another format, or without
// Home. pages may still be undecoded.
func CheckSectionFreeze[P any](version int, pages map[string]P) error {
	if version != SectionFreezeVersion {
		return fmt.Errorf("a section freeze has unknown version %d", version)
	}
	if _, ok := pages[sectionFreezeHomeKey]; !ok {
		return errors.New("a section freeze has no home page")
	}
	return nil
}

// SectionFreezePrefix starts the private account settings that hold freeze
// records. Generic settings reads leave these keys out.
const SectionFreezePrefix = "section_freeze:"

// SectionFreezeKey is the private setting holding profileID's freeze record.
func SectionFreezeKey(profileID string) string { return SectionFreezePrefix + profileID }

// SubtitlePreference stores per-series subtitle settings.
type SubtitlePreference struct {
	ProfileID              string                  `json:"profile_id"`
	SeriesID               string                  `json:"series_id"`
	SubtitleLanguage       string                  `json:"subtitle_language"`
	SubtitleTrackIndex     int                     `json:"subtitle_track_index"`
	ExternalSubtitlePath   string                  `json:"external_subtitle_path"`
	SubtitleMode           string                  `json:"subtitle_mode"`
	TrackSignature         *SubtitleTrackSignature `json:"track_signature,omitempty"`
	ShowForcedSubtitles    bool                    `json:"show_forced_subtitles"`
	HasShowForcedSubtitles bool                    `json:"-"`
	UpdatedAt              string                  `json:"updated_at"`
}

// AudioPreference stores per-series audio track settings.
type AudioPreference struct {
	ProfileID       string               `json:"profile_id"`
	SeriesID        string               `json:"series_id"`
	AudioTrackIndex int                  `json:"audio_track_index"`
	AudioLanguage   string               `json:"audio_language"`
	TrackSignature  *AudioTrackSignature `json:"track_signature,omitempty"`
	UpdatedAt       string               `json:"updated_at"`
}

// AudioPreferenceBatchReader reads, in one round trip, the profile's stored
// audio preferences for several series (or movies), each identical to what
// GetAudioPreference returns for it. Ids with no stored preference are absent.
// ok is false when the backing store cannot answer, and the caller reads each
// preference instead; a wrapper forwards the backing store's answer.
type AudioPreferenceBatchReader interface { //nolint:iface // implemented by pgstore, asserted by the catalog detail batch
	ListAudioPreferences(ctx context.Context, profileID string, seriesIDs []string) (prefs map[string]*AudioPreference, ok bool, err error)
}

// SeriesPlaybackPreference stores per-series file version traits.
type SeriesPlaybackPreference struct {
	ProfileID  string `json:"profile_id"`
	SeriesID   string `json:"series_id"`
	Resolution string `json:"resolution"`
	HDR        bool   `json:"hdr"`
	CodecVideo string `json:"codec_video"`
	// FileID and EditionKey name the exact version for a row keyed by a
	// movie's own content ID; series rows leave them empty.
	FileID     int    `json:"file_id,omitempty"`
	EditionKey string `json:"edition_key,omitempty"`
	UpdatedAt  string `json:"updated_at"`
}

// Collection kinds for CollectionSortPreference. Collection ids are unique
// within a kind, so the kind is part of the preference's identity. Personal
// list sources use PersonalSortPreferenceCollectionID because they have no
// collection resource id of their own.
const (
	CollectionKindLibrary   = "library"
	CollectionKindUser      = "user"
	CollectionKindWatchlist = "watchlist"
	CollectionKindFavorites = "favorites"

	PersonalSortPreferenceCollectionID = "personal"
)

// CollectionSortPreference records that a profile changed the sort order while
// browsing a collection or personal list. An empty SortField is a real choice
// to use source order and is distinct from having no preference row at all.
type CollectionSortPreference struct {
	ProfileID      string `json:"profile_id"`
	CollectionKind string `json:"collection_kind"`
	CollectionID   string `json:"collection_id"`
	SortField      string `json:"sort_field"`
	SortOrder      string `json:"sort_order"`
	UpdatedAt      string `json:"updated_at"`
}

// LibraryPlaybackPreference stores per-library playback settings.
type LibraryPlaybackPreference struct {
	ProfileID              string `json:"profile_id"`
	LibraryID              int    `json:"library_id"`
	AudioLanguage          string `json:"audio_language"`
	HasAudioLanguage       bool   `json:"-"`
	SubtitleLanguage       string `json:"subtitle_language"`
	HasSubtitleLanguage    bool   `json:"-"`
	SubtitleMode           string `json:"subtitle_mode"`
	HasSubtitleMode        bool   `json:"-"`
	ShowForcedSubtitles    bool   `json:"show_forced_subtitles"`
	HasShowForcedSubtitles bool   `json:"-"`
	UpdatedAt              string `json:"updated_at"`
}
