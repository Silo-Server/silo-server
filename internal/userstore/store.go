package userstore

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/settingscontract"
)

var ErrCollectionGroupNotFound = errors.New("collection group not found")

// PreferenceSettingsReader reads track identity and canonical overrides from
// one committed snapshot so an atomic preference update cannot be torn apart.
type PreferenceSettingsReader interface {
	GetAudioPreference(context.Context, string, string) (*AudioPreference, error)
	GetSubtitlePreference(context.Context, string, string) (*SubtitlePreference, error)
	GetSettingValue(context.Context, SettingIdentity) (*SettingValue, error)
}

type PreferenceSettingsSnapshotter interface {
	WithPreferenceSettingsSnapshot(context.Context, func(PreferenceSettingsReader) error) error
}

// PreferenceSettingsWriter is the subset of the user store that participates
// in legacy-preference/canonical-setting synchronization. Implementations pass
// a transaction-scoped writer to WithPreferenceSettingsTransaction so callers
// can commit the legacy row and every canonical row as one unit.
type PreferenceSettingsWriter interface {
	// CheckProfilePINRevision compares the acting profile's revision and
	// serializes PIN writes until this transaction ends. Missing rows fail.
	CheckProfilePINRevision(ctx context.Context, id string, revision int64) (bool, error)
	NewProfileSubtitles(ctx context.Context) (string, error)
	CreateProfile(ctx context.Context, profile Profile) error
	ListSettings(ctx context.Context) ([]SettingEntry, error)
	// ListProfileIDs reads the current household membership inside the same
	// transaction as a legacy account-setting mutation. This closes the
	// create/write window where a newly committed profile could miss fan-out.
	ListProfileIDs(ctx context.Context) ([]string, error)
	// ListProfileNames reads every profile's ID and name inside the
	// transaction. A create or rename checks the name against it after the
	// account lock, so two overlapping writes can't both take one name.
	ListProfileNames(ctx context.Context) ([]ProfileName, error)
	// UpdateProfile writes the legacy profile preference columns that shipped
	// clients still mutate during the canonical-settings cutover.
	UpdateProfile(ctx context.Context, id string, u UpdateProfileInput) error
	SetSubtitlePreference(ctx context.Context, pref SubtitlePreference) error
	DeleteSubtitlePreference(ctx context.Context, profileID, seriesID string) error
	SetAudioPreference(ctx context.Context, pref AudioPreference) error
	DeleteAudioPreference(ctx context.Context, profileID, seriesID string) error
	UpsertLibraryPlaybackPreference(ctx context.Context, pref LibraryPlaybackPreference) error
	DeleteLibraryPlaybackPreference(ctx context.Context, profileID string, libraryID int) error
	SetSetting(ctx context.Context, key, value string) error
	DeleteSetting(ctx context.Context, key string) error
	SetDeviceSetting(ctx context.Context, entry DeviceSettingEntry) error
	DeleteDeviceSetting(ctx context.Context, profileID, deviceID, key string) error
	// UpsertSettingValue writes one explicit value and increments its revision.
	UpsertSettingValue(ctx context.Context, id SettingIdentity, value json.RawMessage) (*SettingValue, error)
	// DeleteSettingValue removes one explicit value and reports whether it existed.
	DeleteSettingValue(ctx context.Context, id SettingIdentity) (bool, error)
	// GetSettingValue reads one explicit value inside the transaction, so a
	// partial legacy update can merge onto the canonical rows it is about to
	// rewrite without a window for another writer between read and write.
	GetSettingValue(ctx context.Context, id SettingIdentity) (*SettingValue, error)
}

// PreferenceSettingsTransactioner is implemented by stores that can atomically
// synchronize a shipped legacy preference row with its canonical values.
// The callback runs after serialization with other preference plans and
// canonical SettingMutationTransactioner writes for this account.
type PreferenceSettingsTransactioner interface {
	WithPreferenceSettingsTransaction(ctx context.Context, fn func(PreferenceSettingsWriter) error) error
}

// AuditedProfileWriter is implemented by a PreferenceSettingsWriter that runs
// in the server's PostgreSQL transaction. A domain audit row recorded through
// AuditTx commits or rolls back with the profile write, and GetProfile reads
// the profile inside that transaction. The SQLite backend has no such
// transaction, so its profile writes record no domain audit rows.
type AuditedProfileWriter interface { //nolint:iface // implemented by pgstore, asserted by the profile handlers
	AuditTx() pgx.Tx
	GetProfile(ctx context.Context, id string) (*Profile, error)
}

// AuditedProfileDeleter deletes a profile like UserStore.DeleteProfile and
// runs audit in the same PostgreSQL transaction, after the delete and before
// the commit; an audit error rolls the delete back. audit receives the
// profile as the transaction locked and deleted it, so a concurrent update
// that committed first is reflected. It returns the deleted personal
// collections' IDs as DeleteProfile does.
type AuditedProfileDeleter interface { //nolint:iface // implemented by pgstore, asserted by the profile handlers
	DeleteProfileAudited(ctx context.Context, id string, audit func(tx pgx.Tx, deleted *Profile) error) (deletedCollectionIDs []string, err error)
}

// ProfileAvatarHashRecorder stores the source hash of an avatar uploaded
// before the server kept one: RecordProfileAvatarSourceSHA256 writes sha only
// while the profile still shows avatar and has no hash, and reports whether
// it wrote. The SQLite backend keeps no avatar hashes.
type ProfileAvatarHashRecorder interface { //nolint:iface // implemented by pgstore, asserted by the profile handlers
	RecordProfileAvatarSourceSHA256(ctx context.Context, id, avatar, sha string) (bool, error)
}

// UserStore defines the interface for per-user data storage.
// Both SQLite and Postgres backends implement this interface.
type UserStore interface {
	// Profiles
	CreateProfile(ctx context.Context, p Profile) error
	GetProfile(ctx context.Context, id string) (*Profile, error)
	ListProfiles(ctx context.Context) ([]Profile, error)
	UpdateProfile(ctx context.Context, id string, u UpdateProfileInput) error
	// DeleteProfile deletes a profile and its rows and returns the IDs of the
	// personal collections it deleted with them, whose artwork the caller
	// removes once the delete has committed.
	DeleteProfile(ctx context.Context, id string) (deletedCollectionIDs []string, err error)

	// Progress
	UpdateProgress(ctx context.Context, profileID, mediaItemID string, position, duration float64, thresholds ProgressThresholds) error
	SetProgress(ctx context.Context, profileID, mediaItemID string, position, duration float64, thresholds ProgressThresholds) error
	SetProgressAt(ctx context.Context, profileID, mediaItemID string, position, duration float64, completed bool, updatedAt time.Time) error
	SetProgressIfNewer(ctx context.Context, profileID, mediaItemID string, position, duration float64, completed bool, updatedAt time.Time) (bool, error)
	// LatchCompletion marks the item's existing progress row watched for a
	// play finished at completedAt that lost SetProgressIfNewer to a newer
	// write, and reports whether that changed the row. The newer position and
	// its times stay. A play at or before a mark unwatched or history removal
	// changes nothing, nor does one when the newer progress is inside a part of a
	// multipart video. Postgres leaves out audiobooks and every multipart video.
	LatchCompletion(ctx context.Context, profileID, mediaItemID string, completedAt time.Time) (bool, error)
	UpdateProgressHints(ctx context.Context, profileID, mediaItemID string, hints VersionHints) error
	MarkWatched(ctx context.Context, profileID, mediaItemID string, duration float64) error
	MarkProgressBatch(ctx context.Context, profileID string, mediaItemIDs []string, updatedAt time.Time) error
	ClearProgressBatch(ctx context.Context, profileID string, mediaItemIDs []string, updatedAt time.Time) error
	ClearProgress(ctx context.Context, profileID, mediaItemID string) error
	// ClearResumePosition sets a visible resume position to 0 and reports
	// whether there was one. It keeps the watched latch, the duration and
	// watch history, never inserts a row, and stamps updated_at and event_at
	// no earlier than at, so delta sync carries the change and an older
	// provider resume point loses to it.
	ClearResumePosition(ctx context.Context, profileID, mediaItemID string, at time.Time) (bool, error)
	GetProgress(ctx context.Context, profileID, mediaItemID string) (*WatchProgress, error)
	ListProgress(ctx context.Context, profileID, status string, limit, offset int) ([]WatchProgress, error)
	// ListProgressPage is the keyset form of ListProgress: the same status
	// predicate and hidden-item exclusion, ordered by (updated_at DESC,
	// media_item_id DESC), returning at most limit rows strictly after the key
	// in that order (nil = from the newest row). Rows whose updated_at moves
	// past the key between calls are neither repeated nor cause gaps, which the
	// offset form cannot promise while playback keeps reordering the set.
	ListProgressPage(ctx context.Context, profileID, status string, after *ProgressKey, limit int) ([]WatchProgress, error)
	// ListProgressItemIDs returns the media item of every progress row the
	// full ListProgress listing would return, in no particular order, in one
	// read instead of one sorted read per page.
	ListProgressItemIDs(ctx context.Context, profileID string) ([]string, error)
	// ListCompletedProgressSince returns at most limit completed rows, with the
	// hidden-item exclusion, whose updated_at at whole-second precision (the
	// precision WatchProgress.UpdatedAt carries) is after since and, when until
	// is non-zero, not after until, newest first. It replaces offset paging for
	// walks bounded by a cutoff; until lets a walk extend to an older cutoff
	// without re-reading the rows it already holds.
	ListCompletedProgressSince(ctx context.Context, profileID string, since, until time.Time, limit int) ([]WatchProgress, error)
	// ListProgressFiltered is ListProgress with an additional SQL pre-filter on
	// the backing catalog item's type and/or library, so the watched-items path
	// no longer scans the whole status set before discarding non-matching rows.
	// types is matched case-insensitively against media_items.type ("episode"
	// resolves through the separate episodes table); a nil libraryID drops the
	// library predicate, and an empty types + nil libraryID degrades to the
	// plain status listing. It is a coarse pre-filter: callers still apply
	// access/parental exclusions over the returned rows.
	ListProgressFiltered(ctx context.Context, profileID, status string, types []string, libraryID *int, limit, offset int) ([]WatchProgress, error)
	ListProgressByMediaItems(ctx context.Context, profileID string, mediaItemIDs []string) (map[string]WatchProgress, error)
	// ListProgressSince returns rows whose server cursor exceeds the opaque
	// cursor token (empty = full delta), in cursor order, with the next cursor.
	// Cross-device delta delivery depends only on the server-assigned synced_seq.
	ListProgressSince(ctx context.Context, profileID, cursor string) ([]WatchProgress, string, error)
	AddHistory(ctx context.Context, entry WatchHistoryEntry) error
	AddHistoryIfMissing(ctx context.Context, entry WatchHistoryEntry) (bool, error)
	ListHistory(ctx context.Context, profileID string, limit, offset int) ([]WatchHistoryEntry, error)
	// ListHistoryPage is the keyset form of ListHistory: the same visible
	// rows ordered by (watched_at DESC, id DESC), returning at most limit rows
	// strictly after the key in that order (nil = from the newest row). A
	// watch recorded or hidden between two calls neither repeats nor skips a
	// row, and equal timestamps are ordered by the unique row id, which the
	// offset form cannot promise.
	ListHistoryPage(ctx context.Context, profileID string, after *HistoryKey, limit int) ([]WatchHistoryEntry, error)
	// LatestHistoryIDs returns the newest visible watch ID for each bounded
	// display group. Within one watched second a completed play beats a
	// partial one before the row id breaks the tie, so the witness need not
	// be the group's first row in ListHistoryPage order.
	LatestHistoryIDs(ctx context.Context, profileID string, groups map[string][]string) (map[string]string, error)
	ListCompletedHistory(ctx context.Context, query CompletedHistoryQuery) ([]WatchHistoryEntry, error)
	ListCompletedHistoryItems(ctx context.Context, query CompletedHistoryItemQuery) ([]CompletedHistoryItem, error)
	// RemoveHistoryItems removes the items' plays from history ("Remove from
	// history"): it deletes the plays dated at or before removedAt, or before
	// the newest play when that is later, hides any that arrive later with
	// such a date, and clears the items' watched state and progress.
	RemoveHistoryItems(ctx context.Context, profileID string, mediaItemIDs []string, removedAt time.Time) error
	// RemoveHistoryWithBookmarks also targets party bookmarks for fileless
	// episodes that have no personal watch or progress to hide.
	RemoveHistoryWithBookmarks(ctx context.Context, profileID string, mediaItemIDs, partyIDs []string, removedAt time.Time) error
	// ClearWatchedState marks the items unwatched: it deletes their progress
	// and stops their plays dated at or before clearedAt, or before the
	// newest play when that is later, from counting as watched or being
	// imported again. The plays stay in history.
	ClearWatchedState(ctx context.Context, profileID string, mediaItemIDs []string, clearedAt time.Time) error
	// ClearWatchedStateUnless is ClearWatchedState for one item, which keep
	// can refuse. keep sees the progress the clear would remove, nil when the
	// item has none. Live playback saves are serialized with the check and the
	// clear: each commits before keep's read or after the clear. keep runs
	// while they wait, so it must not call the store. It reports whether the
	// item was cleared.
	ClearWatchedStateUnless(ctx context.Context, profileID, mediaItemID string, clearedAt time.Time, keep func(*WatchProgress) (bool, error)) (bool, error)
	DeleteHistoryBySource(ctx context.Context, profileID string, mediaItemIDs []string, source WatchHistorySource) error
	ListHomeDismissals(ctx context.Context, profileID, surface string) ([]HomeItemDismissal, error)
	UpsertHomeDismissal(ctx context.Context, dismissal HomeItemDismissal) error
	DeleteHomeDismissal(ctx context.Context, profileID, surface, mediaItemID string) error

	// Favorites & Watchlist. Each add and remove reports whether it changed
	// a row: false for an item already on the list or already absent.
	AddFavorite(ctx context.Context, profileID, mediaItemID string) (bool, error)
	AddFavoriteAt(ctx context.Context, profileID, mediaItemID string, addedAt time.Time) (bool, error)
	// Synced adds change profile membership without acknowledging a listing
	// for any connection. The importing connection records its own result.
	AddSyncedFavorite(ctx context.Context, profileID, mediaItemID string, addedAt time.Time) (bool, error)
	AddSyncedWatchlistEntry(ctx context.Context, profileID, mediaItemID string, addedAt time.Time) (bool, error)
	// Reads for outbound sync exclude items with an uncanceled local removal
	// on this connection when the store records removals and re-adds atomically.
	ListFavoritesByMediaItemsForSync(ctx context.Context, profileID, connectionID string, mediaItemIDs []string) (map[string]bool, error)
	ListWatchlistByMediaItemsForSync(ctx context.Context, profileID, connectionID string, mediaItemIDs []string) (map[string]bool, error)
	RemoveFavorite(ctx context.Context, profileID, mediaItemID string) (bool, error)
	ListFavorites(ctx context.Context, profileID string, limit, offset int) ([]Favorite, error)
	// ListFavoritesPage is the keyset form of ListFavorites: ordered by
	// (added_at DESC, media_item_id DESC), returning at most limit rows
	// strictly after the key in that order (nil = from the newest row).
	ListFavoritesPage(ctx context.Context, profileID string, after *ListKey, limit int) ([]Favorite, error)
	ListFavoritesByMediaItems(ctx context.Context, profileID string, mediaItemIDs []string) (map[string]bool, error)
	IsFavorite(ctx context.Context, profileID, mediaItemID string) (bool, error)
	// GetFavorite answers the profile's favorite entry for the item, nil when
	// the item is not a favorite.
	GetFavorite(ctx context.Context, profileID, mediaItemID string) (*Favorite, error)
	AddToWatchlist(ctx context.Context, profileID, mediaItemID string) (bool, error)
	AddToWatchlistAt(ctx context.Context, profileID, mediaItemID string, addedAt time.Time) (bool, error)
	AddPromotedWatchlistEntry(ctx context.Context, profileID, mediaItemID string, addedAt time.Time, source string) (bool, error)
	RemoveObservedWatchlistEntry(ctx context.Context, profileID, mediaItemID, version string) (bool, error)
	RemoveFromWatchlist(ctx context.Context, profileID, mediaItemID string) (bool, error)
	// RemoveSyncedFavorite and RemoveSyncedWatchlistEntry apply a removal a
	// watch provider connection reported. The profile's other connections did
	// not see the item leave, so only that connection records the removal;
	// RemoveFavorite and RemoveFromWatchlist record the profile's own removal
	// for every connection, which sends it to each provider.
	RemoveSyncedFavorite(ctx context.Context, profileID, mediaItemID, connectionID string) (bool, error)
	RemoveSyncedWatchlistEntry(ctx context.Context, profileID, mediaItemID, connectionID string) (bool, error)
	// ReplaceWatchlistOrder mirrors a provider's watchlist order: the given ids
	// get sort_index 0..N-1 in order; all other rows reset to added_at ordering.
	ReplaceWatchlistOrder(ctx context.Context, profileID string, orderedMediaItemIDs []string) error
	ListWatchlist(ctx context.Context, profileID string, limit, offset int) ([]WatchlistEntry, error)
	// ListWatchlistPage is the keyset form of ListWatchlist ordered by
	// (added_at DESC, media_item_id DESC) only: a synced sort_index does not
	// take part, so the page is newest entry first, returning at most limit
	// rows strictly after the key in that order (nil = from the newest row).
	ListWatchlistPage(ctx context.Context, profileID string, after *ListKey, limit int) ([]WatchlistEntry, error)
	ListWatchlistByMediaItems(ctx context.Context, profileID string, mediaItemIDs []string) (map[string]bool, error)
	InWatchlist(ctx context.Context, profileID, mediaItemID string) (bool, error)
	// GetWatchlistEntry answers the profile's watchlist entry for the item,
	// nil when the item is not on the watchlist.
	GetWatchlistEntry(ctx context.Context, profileID, mediaItemID string) (*WatchlistEntry, error)
	// RemoveWatchedFromWatchlist reports the profile's preference for pruning
	// fully-watched entries from the watchlist (defaults true): movies are
	// removed outright on completion, while fully-watched series are only
	// hidden from display so they reappear when new episodes are added.
	RemoveWatchedFromWatchlist(ctx context.Context, profileID string) (bool, error)

	// Not interested. A mark keeps a movie or series out of the profile's
	// recommendations and counts against similar titles there; it leaves
	// every other surface alone. Mark and unmark report whether they changed
	// a row.
	MarkNotInterested(ctx context.Context, profileID, mediaItemID string) (bool, error)
	UnmarkNotInterested(ctx context.Context, profileID, mediaItemID string) (bool, error)
	// GetNotInterested answers the profile's mark on the item, nil when the
	// item is not marked.
	GetNotInterested(ctx context.Context, profileID, mediaItemID string) (*NotInterestedEntry, error)
	// ListNotInterestedPage pages the profile's marks like ListFavoritesPage.
	ListNotInterestedPage(ctx context.Context, profileID string, after *ListKey, limit int) ([]NotInterestedEntry, error)
	ListNotInterestedByMediaItems(ctx context.Context, profileID string, mediaItemIDs []string) (map[string]bool, error)

	// Collections
	CreateCollection(ctx context.Context, input CreateCollectionInput) (*Collection, error)
	GetCollection(ctx context.Context, id string) (*Collection, error)
	ListCollections(ctx context.Context, profileID string) ([]Collection, error)
	UpdateCollection(ctx context.Context, input UpdateCollectionInput) error
	DeleteCollection(ctx context.Context, id string) error
	AddCollectionItem(ctx context.Context, collectionID, mediaItemID string, position int) error
	RemoveCollectionItem(ctx context.Context, collectionID, mediaItemID string) error
	ListCollectionItems(ctx context.Context, collectionID string) ([]CollectionItem, error)
	ReplaceCollectionItems(ctx context.Context, collectionID string, items []CollectionItemReplacement) error
	ReorderCollectionItems(ctx context.Context, collectionID string, orderedMediaItemIDs []string) error
	// ReorderCollections replaces profileID's order of its own collections;
	// orderedIDs must name each of them exactly once.
	ReorderCollections(ctx context.Context, profileID string, orderedIDs []string) error
	UpdateCollectionSyncState(ctx context.Context, input UpdateCollectionSyncStateInput) error
	ListCollectionGroups(ctx context.Context) ([]CollectionGroup, error)
	EnsureCollectionGroup(ctx context.Context, id string) error
	CreateCollectionGroup(ctx context.Context, name, slug string, defaultSortMode GroupSortMode) (*CollectionGroup, error)
	UpdateCollectionGroup(ctx context.Context, id string, name *string, slug *string, defaultSortMode *GroupSortMode) (*CollectionGroup, error)
	DeleteCollectionGroup(ctx context.Context, id string) error
	ReorderCollectionGroups(ctx context.Context, orderedIDs []string) error

	// Section Overrides
	ListSectionOverrides(ctx context.Context, profileID, scope, libraryID string) ([]SectionOverride, error)
	// SaveSectionOverrides stores the profile's overrides for one page. A nil
	// listed replaces the whole page; otherwise it replaces only the entries
	// listed or named by a write (see MergeSectionOverrides) and keeps the rest.
	// A refused merge returns its sentinel and leaves the stored set unchanged.
	SaveSectionOverrides(ctx context.Context, profileID, scope, libraryID string, listed []string, overrides []SectionOverride) error
	ResetSectionOverrides(ctx context.Context, profileID, scope, libraryID string) error
	// RenameCollectionRows retitles the account's profile-built rows for one
	// collection (kind is CollectionKindLibrary or CollectionKindUser) whose
	// title still equals oldTitle; rows with any other title keep it. When
	// visibleTo is set, only rows of profiles it accepts are retitled.
	RenameCollectionRows(ctx context.Context, kind, collectionID, oldTitle, newTitle string, visibleTo func(profileID string) bool) error

	// Settings & Preferences
	GetSetting(ctx context.Context, key string) (string, error)
	SetSetting(ctx context.Context, key, value string) error
	DeleteSetting(ctx context.Context, key string) error
	ListSettings(ctx context.Context) ([]SettingEntry, error)
	GetDeviceSetting(ctx context.Context, profileID, deviceID, key string) (*DeviceSettingEntry, error)
	SetDeviceSetting(ctx context.Context, entry DeviceSettingEntry) error
	DeleteDeviceSetting(ctx context.Context, profileID, deviceID, key string) error
	DeleteAllDeviceSettings(ctx context.Context, profileID, deviceID string) error
	DeleteDeviceSettingsByKey(ctx context.Context, key string) error
	ListDeviceSettings(ctx context.Context, key string) ([]DeviceSettingEntry, error)
	ListAllDeviceSettings(ctx context.Context) ([]DeviceSettingEntry, error)
	SetSubtitlePreference(ctx context.Context, pref SubtitlePreference) error
	GetSubtitlePreference(ctx context.Context, profileID, seriesID string) (*SubtitlePreference, error)
	DeleteSubtitlePreference(ctx context.Context, profileID, seriesID string) error
	SetAudioPreference(ctx context.Context, pref AudioPreference) error
	GetAudioPreference(ctx context.Context, profileID, seriesID string) (*AudioPreference, error)
	DeleteAudioPreference(ctx context.Context, profileID, seriesID string) error
	SetSeriesPlaybackPreference(ctx context.Context, pref SeriesPlaybackPreference) error
	GetSeriesPlaybackPreference(ctx context.Context, profileID, seriesID string) (*SeriesPlaybackPreference, error)

	// Collection sort preferences
	SetCollectionSortPreference(ctx context.Context, pref CollectionSortPreference) error
	GetCollectionSortPreference(ctx context.Context, profileID, collectionKind, collectionID string) (*CollectionSortPreference, error)
	ClearCollectionSortPreference(ctx context.Context, profileID, collectionKind, collectionID string) error
	DeleteSeriesPlaybackPreference(ctx context.Context, profileID, seriesID string) error
	GetLibraryPlaybackPreference(ctx context.Context, profileID string, libraryID int) (*LibraryPlaybackPreference, error)
	ListLibraryPlaybackPreferences(ctx context.Context, profileID string) ([]LibraryPlaybackPreference, error)
	UpsertLibraryPlaybackPreference(ctx context.Context, pref LibraryPlaybackPreference) error
	DeleteLibraryPlaybackPreference(ctx context.Context, profileID string, libraryID int) error

	// Onboarding
	GetOnboardingState(ctx context.Context, profileID, tourID string) (*OnboardingState, error)
	UpsertOnboardingState(ctx context.Context, state OnboardingState) error

	// Jellyfin DisplayPreferences blobs, keyed by (prefs id, client) per user.
	// They are the jellycompat subsystem's storage rather than user settings —
	// the contract neither validates nor resolves them — so they live in the
	// dedicated jellycompat_displayprefs table and hold opaque Jellyfin client
	// JSON verbatim. Get returns "" when nothing is stored.
	GetJellycompatDisplayPrefs(ctx context.Context, prefsID, client string) (string, error)
	SetJellycompatDisplayPrefs(ctx context.Context, prefsID, client, value string) error

	// Canonical typed setting values (contracts/settings/v1).
	//
	// These back the settings contract's storage layer. The manifest remains
	// the schema; the store holds validated JSON keyed by scope identity, and
	// knows nothing about definitions, defaults or resolution order.

	// GetSettingValue returns the explicit value at exactly one scope, or nil
	// when that identity is unset. It does not resolve fallbacks.
	GetSettingValue(ctx context.Context, id SettingIdentity) (*SettingValue, error)
	// ListSettingValuesForResolution returns every candidate row for one
	// resolution request in a single query, unranked. The resolver applies each
	// definition's resolution order in Go; issuing one lookup per scope is a
	// rejected implementation.
	ListSettingValuesForResolution(ctx context.Context, query SettingResolutionQuery) ([]SettingValue, error)
	// ListAllSettingValues returns every explicit value this user has stored,
	// across all scopes, in a stable (key, scope, identity) order. It serves
	// the admin inspection surface; resolution reads keep going through
	// ListSettingValuesForResolution.
	ListAllSettingValues(ctx context.Context) ([]SettingValue, error)
	// ListSettingValuesByScope returns every explicit value one profile has
	// stored at one profile-anchored scope for the given keys, in the same
	// stable (key, scope, identity) order as ListAllSettingValues. It is the
	// read for a listing assembled from a fixed key set across every entity
	// at that scope (every library, every series) without a list of the
	// entities up front; the cost is bounded by the matching rows, not by
	// everything the account has stored. An empty key set returns nothing;
	// the account scope, which no profile anchors, is an
	// ErrInvalidSettingIdentity.
	ListSettingValuesByScope(ctx context.Context, profileID string, scope settingscontract.Scope, keys []string) ([]SettingValue, error)
	// UpsertSettingValue writes the explicit value at one scope and increments
	// that row's revision. Concurrent writes to one identity are
	// last-write-wins in server receipt order; there is no compare-and-set
	// precondition in v1.
	UpsertSettingValue(ctx context.Context, id SettingIdentity, value json.RawMessage) (*SettingValue, error)
	// DeleteSettingValue removes the explicit value at one scope — the `unset`
	// operation — and reports whether a row existed.
	DeleteSettingValue(ctx context.Context, id SettingIdentity) (bool, error)

	// The scoped deletes below are application-enforced cleanup for identities
	// this table cannot reference: the per-user SQLite store declares no foreign
	// keys, and libraries, series and devices are not FK targets in Postgres
	// either. Each removes only the rows scoped to the named entity.
	DeleteSettingValuesForProfile(ctx context.Context, profileID string) (int64, error)
	DeleteSettingValuesForDevice(ctx context.Context, profileID, deviceID string) (int64, error)
	DeleteSettingValuesForLibrary(ctx context.Context, libraryID int) (int64, error)
	DeleteSettingValuesForSeries(ctx context.Context, seriesID string) (int64, error)

	// GetSettingMutation returns a recorded idempotency receipt, or nil.
	GetSettingMutation(ctx context.Context, mutationID string) (*SettingMutationRecord, error)
	// PutSettingMutation records a receipt without ever overwriting one. When
	// the id is already recorded it returns the stored record with
	// inserted=false, so the caller compares request hashes and answers
	// already_applied or mutation_id_conflict.
	PutSettingMutation(ctx context.Context, record SettingMutationRecord) (SettingMutationRecord, bool, error)
	// DeleteExpiredSettingMutations removes receipts that expired before the
	// given instant and reports how many. expires_at is not self-enforcing.
	DeleteExpiredSettingMutations(ctx context.Context, before time.Time) (int64, error)
}

// DeviceRegistry is implemented by stores that track observed devices even
// when they do not currently have any device-scoped overrides.
type DeviceRegistry interface {
	RegisterDevice(ctx context.Context, entry DeviceEntry) error
	ListDevices(ctx context.Context) ([]DeviceEntry, error)
	// DeviceExists reports whether one device is registered to one profile. It
	// exists so a write naming a device can be authorized without scanning the
	// whole account's registry: ListDevices is account-wide by construction, so
	// filtering its result per write would read every household member's rows.
	DeviceExists(ctx context.Context, profileID, deviceID string) (bool, error)
	// ForgetDevice removes one profile's registry row for a device. Settings
	// are deleted separately through the scoped setting deletes, so forgetting
	// a device shared by two profiles leaves the other profile's row intact.
	ForgetDevice(ctx context.Context, profileID, deviceID string) error
}
