package notifications

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/watchlist"
)

// WrapUserStoreProvider decorates the shared user-store provider so every
// watch-progress, watch-history, and Next Up removal mutation —
// regardless of which path performed it (REST handlers, jellycompat, history
// imports, playback stop, watch sync) — queues an interest recompute. Hooking
// the lowest shared layer keeps the seven-plus mutation call sites hook-free
// and drift-free.
//
// Progress writes queue only on state *transitions* (a row appearing, the
// in-progress flag flipping, completion crossing, rows being cleared) and on
// the first write of a new watch session: progress sync ticks fire
// continuously during playback on a busy server, and recomputing interest on
// every tick would be a pointless hot write path.
func WrapUserStoreProvider(inner userstore.UserStoreProvider, system *System) userstore.UserStoreProvider {
	if inner == nil || system == nil {
		return inner
	}
	tracked := &interestTrackingProvider{inner: inner, system: system}
	if profiles, ok := inner.(transactionalProfileCreator); ok {
		return &interestTrackingProviderWithProfileTransaction{interestTrackingProvider: tracked, transactionalProfileCreator: profiles}
	}
	return tracked
}

// Account creation probes this whole-provider capability before inserting its
// default profile. Preserve it only when the selected backend can join that
// PostgreSQL transaction; advertising it for SQLite would change its fallback.
type transactionalProfileCreator interface {
	CreateProfileInTransaction(context.Context, pgx.Tx, int, userstore.Profile) error
}

type interestTrackingProviderWithProfileTransaction struct {
	*interestTrackingProvider
	transactionalProfileCreator
}

type interestTrackingProvider struct {
	inner  userstore.UserStoreProvider
	system *System
}

// ListAllSectionOverrides preserves the optional account-wide enumeration
// capability of the wrapped store.
func (s *interestTrackingStore) ListAllSectionOverrides(ctx context.Context) ([]userstore.SectionOverride, error) {
	enumerator, ok := s.UserStore.(userstore.SectionOverrideEnumerator)
	if !ok {
		return nil, errors.New("section override enumeration is not supported")
	}
	return enumerator.ListAllSectionOverrides(ctx)
}

// ManualCollectionsHolding preserves Add to collection's membership read;
// both backing stores implement it.
func (s *interestTrackingStore) ManualCollectionsHolding(ctx context.Context, creatorProfileID, mediaItemID string) ([]string, error) {
	reader, ok := s.UserStore.(userstore.CollectionMembershipReader)
	if !ok {
		return nil, errors.New("collection membership reads are not supported")
	}
	return reader.ManualCollectionsHolding(ctx, creatorProfileID, mediaItemID)
}

// CollectionsHolding preserves the title page's "Also in" membership read.
func (s *interestTrackingStore) CollectionsHolding(ctx context.Context, mediaItemID string) ([]string, error) {
	reader, ok := s.UserStore.(userstore.CollectionMembershipReader)
	if !ok {
		return nil, errors.New("collection membership reads are not supported")
	}
	return reader.CollectionsHolding(ctx, mediaItemID)
}

func (p *interestTrackingProvider) ForUser(ctx context.Context, userID int) (userstore.UserStore, error) {
	store, err := p.inner.ForUser(ctx, userID)
	if err != nil || store == nil {
		return store, err
	}
	return p.track(store, userID), nil
}

// BindSession forwards the wrapped provider's session binding and gives the
// bound store the same tracking ForUser gives its stores, so every hook still
// runs. It reports false when the wrapped provider cannot bind.
func (p *interestTrackingProvider) BindSession(pool *pgxpool.Pool, conn *pgx.Conn, userID int) (userstore.UserStore, bool) {
	binder, ok := p.inner.(userstore.SessionBinder)
	if !ok {
		return nil, false
	}
	store, ok := binder.BindSession(pool, conn, userID)
	if !ok || store == nil {
		return nil, false
	}
	return p.track(store, userID), true
}

// track wraps one of the provider's stores with the interest hooks and the
// capabilities the backing store has.
func (p *interestTrackingProvider) track(store userstore.UserStore, userID int) userstore.UserStore {
	tracked := &interestTrackingStore{UserStore: store, userID: userID, system: p.system, updater: p.system.Interest}
	tracked.externalWatchlist = !p.StoresAccountsIn(p.system.pool)
	// Preserve the interface upgrades callers probe for. These are conditional
	// on the backing store: advertising a capability it does not have would
	// send callers down a fast path that can only fail.
	registry, hasDevices := store.(userstore.DeviceRegistry)
	rollup, hasRollup := store.(userstore.SeriesEpisodeRollupStore)
	var wrapped userstore.UserStore = tracked
	switch {
	case hasDevices && hasRollup:
		wrapped = &interestTrackingStoreWithDevicesAndRollup{
			interestTrackingStore:    tracked,
			DeviceRegistry:           registry,
			SeriesEpisodeRollupStore: rollup,
		}
	case hasDevices:
		wrapped = &interestTrackingStoreWithDevices{
			interestTrackingStore: tracked,
			DeviceRegistry:        registry,
		}
	case hasRollup:
		wrapped = &interestTrackingStoreWithRollup{
			interestTrackingStore:    tracked,
			SeriesEpisodeRollupStore: rollup,
		}
	}
	return preserveDeviceSettings(wrapped, store)
}

func (p *interestTrackingProvider) Close() error {
	return p.inner.Close()
}

type interestTrackingStore struct {
	userstore.UserStore
	userID            int
	system            *System
	updater           *InterestUpdater
	externalWatchlist bool
}

// Onboarding progress is forwarded explicitly: the decorator intercepts no
// onboarding write, and both backing stores (SQLite and Postgres) implement it.
func (s *interestTrackingStore) ReadOnboardingProgress(ctx context.Context, profileID, tourID string) (*userstore.OnboardingProgress, error) {
	progress, ok := s.UserStore.(userstore.OnboardingProgressStore)
	if !ok {
		return nil, errors.New("onboarding progress is unavailable on the backing store")
	}
	return progress.ReadOnboardingProgress(ctx, profileID, tourID)
}
func (s *interestTrackingStore) SaveOnboardingProgress(ctx context.Context, state userstore.OnboardingState, expected int64) (*userstore.OnboardingProgress, error) {
	progress, ok := s.UserStore.(userstore.OnboardingProgressStore)
	if !ok {
		return nil, errors.New("onboarding progress is unavailable on the backing store")
	}
	return progress.SaveOnboardingProgress(ctx, state, expected)
}

type interestTrackingStoreWithDevices struct {
	*interestTrackingStore
	userstore.DeviceRegistry
}

// interestTrackingStoreWithRollup adds the series-rollup capability only when
// the backing store actually has it. Unlike the other capabilities, this one
// cannot be forwarded unconditionally: the per-user SQLite backend has no
// catalog tables and genuinely cannot answer the query, and callers treat
// "implements the interface" as "can do this". Advertising it anyway would
// send every jellycompat series request down the fast path to fail, logging a
// warning each time before falling back — turning an expected capability
// absence into recurring noise on successful requests.
type interestTrackingStoreWithRollup struct {
	*interestTrackingStore
	userstore.SeriesEpisodeRollupStore
}

type interestTrackingStoreWithDevicesAndRollup struct {
	*interestTrackingStore
	userstore.DeviceRegistry
	userstore.SeriesEpisodeRollupStore
}

var _ userstore.SettingValueCompareAndSetter = (*interestTrackingStore)(nil)
var _ userstore.SettingMutationTransactioner = (*interestTrackingStore)(nil)
var _ userstore.SettingValueCompareAndSetter = (*interestTrackingStoreWithDevices)(nil)
var _ userstore.SettingMutationTransactioner = (*interestTrackingStoreWithDevices)(nil)

// Optional store capabilities must survive the decorator. Embedding the
// UserStore interface promotes only that interface's methods, so each of these
// needs an explicit forward below; the assertions make a missing one a compile
// error instead of a silent production slowdown.
//
// SeriesEpisodeRollupStore is conditional on the backing store, so it lives
// on the wrapper types above rather than being forwarded unconditionally.
var _ userstore.WatchedBatchWriter = (*interestTrackingStore)(nil)
var _ userstore.WatchedBatchApplier = (*interestTrackingStore)(nil)
var _ userstore.ItemViewerStateQueuer = (*interestTrackingStore)(nil)
var _ userstore.VisibleHistoryAdder = (*interestTrackingStore)(nil)
var _ userstore.HistoryVisibilityStore = (*interestTrackingStore)(nil)
var _ userstore.ImportedWatchChecker = (*interestTrackingStore)(nil)
var _ userstore.WatchedBatchWriter = (*interestTrackingStoreWithDevices)(nil)
var _ userstore.WatchedBatchApplier = (*interestTrackingStoreWithDevices)(nil)
var _ userstore.VisibleHistoryAdder = (*interestTrackingStoreWithDevices)(nil)
var _ userstore.HistoryVisibilityStore = (*interestTrackingStoreWithDevices)(nil)
var _ userstore.ImportedWatchChecker = (*interestTrackingStoreWithDevices)(nil)
var _ userstore.ItemUserFlagStore = (*interestTrackingStore)(nil)
var _ userstore.FavoritesBatchUpdater = (*interestTrackingStore)(nil)
var _ userstore.FavoritesBatchUpdater = (*interestTrackingStoreWithDevices)(nil)
var _ userstore.WatchlistBatchUpdater = (*interestTrackingStore)(nil)
var _ userstore.WatchlistBatchUpdater = (*interestTrackingStoreWithDevices)(nil)
var _ userstore.NotInterestedBatchUpdater = (*interestTrackingStore)(nil)
var _ userstore.NotInterestedBatchUpdater = (*interestTrackingStoreWithDevices)(nil)
var _ userstore.CollectionItemsAppender = (*interestTrackingStore)(nil)
var _ userstore.CollectionItemsPatcher = (*interestTrackingStore)(nil)
var _ userstore.CollectionSortPreferenceLister = (*interestTrackingStore)(nil)
var _ userstore.AudioPreferenceBatchReader = (*interestTrackingStore)(nil)
var _ userstore.SeriesEpisodeRollupStore = (*interestTrackingStoreWithRollup)(nil)
var _ userstore.SeriesEpisodeRollupStore = (*interestTrackingStoreWithDevicesAndRollup)(nil)
var _ userstore.DeviceRegistry = (*interestTrackingStoreWithDevicesAndRollup)(nil)

// WithPreferenceSettingsTransaction preserves the optional atomic-settings
// capability of the wrapped store. Preference writes do not affect interest
// signals, so the transaction can pass through unchanged; keeping the method
// on the decorator is what lets settings handlers reach the real backend's
// transaction boundary in production.
func (s *interestTrackingStore) WithPreferenceSettingsTransaction(
	ctx context.Context,
	fn func(userstore.PreferenceSettingsWriter) error,
) error {
	transactioner, ok := s.UserStore.(userstore.PreferenceSettingsTransactioner)
	if !ok {
		return fmt.Errorf("wrapped user store does not support atomic preference settings synchronization")
	}
	return transactioner.WithPreferenceSettingsTransaction(ctx, fn)
}

// AppendCollectionItems preserves the wrapped store's batch collection add.
// Collection membership does not affect notification interests.
func (s *interestTrackingStore) AppendCollectionItems(ctx context.Context, collectionID string, mediaItemIDs []string) ([]string, error) {
	appender, ok := s.UserStore.(userstore.CollectionItemsAppender)
	if !ok {
		return nil, errors.New("wrapped user store does not support adding several collection items at once")
	}
	return appender.AppendCollectionItems(ctx, collectionID, mediaItemIDs)
}

func (s *interestTrackingStore) PatchCollectionItems(ctx context.Context, collectionID string, addIDs, removeIDs []string) (int, int, error) {
	patcher, ok := s.UserStore.(userstore.CollectionItemsPatcher)
	if !ok {
		return 0, 0, errors.New("wrapped user store does not support patching collection items in bulk")
	}
	return patcher.PatchCollectionItems(ctx, collectionID, addIDs, removeIDs)
}

// UpdateFavoritesBatch forwards the wrapped store's atomic favorites batch
// mutation. Favorites membership does not trigger series-interest recomputes.
func (s *interestTrackingStore) UpdateFavoritesBatch(
	ctx context.Context,
	profileID string,
	addIDs, removeIDs []string,
	addedAt time.Time,
) ([]string, []string, error) {
	updater, ok := s.UserStore.(userstore.FavoritesBatchUpdater)
	if !ok {
		return nil, nil, errors.New("wrapped user store does not support atomic favorites batch updates")
	}
	return updater.UpdateFavoritesBatch(ctx, profileID, addIDs, removeIDs, addedAt)
}

// UpdateNotInterestedBatch forwards the wrapped store's atomic Not interested
// batch update. Not interested marks do not affect series notification interests.
func (s *interestTrackingStore) UpdateNotInterestedBatch(
	ctx context.Context,
	profileID string,
	addIDs, removeIDs []string,
	addedAt time.Time,
) ([]string, []string, error) {
	updater, ok := s.UserStore.(userstore.NotInterestedBatchUpdater)
	if !ok {
		return nil, nil, errors.New("wrapped user store does not support atomic not-interested batch updates")
	}
	return updater.UpdateNotInterestedBatch(ctx, profileID, addIDs, removeIDs, addedAt)
}

// ListCollectionSortPreferences preserves the wrapped store's sort
// preference list.
func (s *interestTrackingStore) ListCollectionSortPreferences(ctx context.Context, profileID string) ([]userstore.CollectionSortPreference, error) {
	lister, ok := s.UserStore.(userstore.CollectionSortPreferenceLister)
	if !ok {
		return nil, errors.New("wrapped user store does not list collection sort preferences")
	}
	return lister.ListCollectionSortPreferences(ctx, profileID)
}

// CompareAndSetSettingValue preserves the semantic-document CAS capability of
// the wrapped store. Settings writes do not affect notification interests, so
// this decorator must not intercept or downgrade the backend primitive.
func (s *interestTrackingStore) CompareAndSetSettingValue(
	ctx context.Context,
	id userstore.SettingIdentity,
	value json.RawMessage,
	expectedRevision int64,
) (*userstore.SettingValue, error) {
	cas, ok := s.UserStore.(userstore.SettingValueCompareAndSetter)
	if !ok {
		return nil, fmt.Errorf("wrapped user store does not support atomic setting updates")
	}
	return cas.CompareAndSetSettingValue(ctx, id, value, expectedRevision)
}

// WithSettingMutationTransaction preserves the durable setting+receipt
// transaction used by mutation IDs. Passing the transaction-scoped writer
// through unchanged keeps both operations on the concrete backend transaction.
func (s *interestTrackingStore) WithSettingMutationTransaction(
	ctx context.Context,
	mutationID string,
	fn func(userstore.SettingMutationWriter) error,
) error {
	transactioner, ok := s.UserStore.(userstore.SettingMutationTransactioner)
	if !ok {
		return fmt.Errorf("wrapped user store does not support atomic idempotent setting mutations")
	}
	return transactioner.WithSettingMutationTransaction(ctx, mutationID, fn)
}

// Preserve coherent preference reads when the store is wrapped for notifications.
func (s *interestTrackingStore) WithPreferenceSettingsSnapshot(ctx context.Context, fn func(userstore.PreferenceSettingsReader) error) error {
	reader, ok := s.UserStore.(userstore.PreferenceSettingsSnapshotter)
	if !ok {
		return fmt.Errorf("wrapped user store does not support preference snapshots")
	}
	return reader.WithPreferenceSettingsSnapshot(ctx, fn)
}

// progressState is the transition-relevant projection of a progress row.
type progressState struct {
	exists     bool
	inProgress bool
	completed  bool
	// updatedAt is the stored row's stamp, zero when unknown. It is not part
	// of the transition comparison.
	updatedAt time.Time
}

// progressSessionGap separates watch sessions. A progress write that lands
// more than this long after the stored row's stamp, by its own stamp or by
// the clock, queues a recompute even without a state transition: resuming
// playback, or a late import, lifts an active series drop and can make an
// episode partly watched since the Next Up anchor, while playback ticks
// within one session stay free.
const progressSessionGap = 10 * time.Minute

func (s *interestTrackingStore) currentProgressState(ctx context.Context, profileID, mediaItemID string) progressState {
	entry, err := s.GetProgress(ctx, profileID, mediaItemID)
	if err != nil || entry == nil {
		return progressState{}
	}
	updatedAt, _ := time.Parse(time.RFC3339, entry.UpdatedAt)
	return progressState{
		exists:     true,
		inProgress: !entry.Completed && entry.PositionSeconds > 0,
		completed:  entry.Completed,
		updatedAt:  updatedAt,
	}
}

func progressStateFromValues(position, duration float64, thresholds userstore.ProgressThresholds) progressState {
	completed := thresholds.Watched(position, duration)
	return progressState{
		exists:     true,
		inProgress: !completed && position > 0,
		completed:  completed,
	}
}

// queueOnTransition queues a recompute when a write changes the row's state,
// when it starts a new watch session (see progressSessionGap), or when it is
// the row's first write since the profile last changed Home on this node: a
// resume right after a removal lifts it at once, before the removal's
// deferred recompute runs. writtenAt is the stamp the write records.
func (s *interestTrackingStore) queueOnTransition(profileID, mediaItemID string, before, after progressState, writtenAt time.Time) {
	resumed := before.exists && !before.updatedAt.IsZero() &&
		(writtenAt.Sub(before.updatedAt) > progressSessionGap || time.Since(before.updatedAt) > progressSessionGap ||
			s.updater.changedHomeSince(s.userID, profileID, before.updatedAt))
	before.updatedAt, after.updatedAt = time.Time{}, time.Time{}
	if before != after || resumed {
		s.updater.QueueItemMutation(s.userID, profileID, mediaItemID)
	}
	if after.completed && !before.completed {
		s.noteCompletion(profileID)
	}
}

// noteCompletion marks that the profile finished an episode. A completion
// moves Home's Next Up anchor, which decides whether an older partly watched
// episode keeps its series off Next Up (partlyWatchedSinceAnchor). Noting it
// like a Home change makes the next write to such an episode queue a
// recompute even inside the session gap, where a position-only write would
// otherwise queue none.
func (s *interestTrackingStore) noteCompletion(profileID string) {
	s.updater.noteHomeChange(s.userID, profileID, time.Now())
}

// --- Home dismissals: a card removed from Next Up stops the next_up reason
// (see homeHides). Continue Watching removals change no interest.

func (s *interestTrackingStore) UpsertHomeDismissal(ctx context.Context, dismissal userstore.HomeItemDismissal) error {
	err := s.UserStore.UpsertHomeDismissal(ctx, dismissal)
	if err == nil && dismissal.Surface != userstore.HomeSurfaceContinueWatching {
		s.updater.queueHomeChange(s.userID, dismissal.ProfileID, dismissal.MediaItemID)
	}
	return err
}

func (s *interestTrackingStore) DeleteHomeDismissal(ctx context.Context, profileID, surface, mediaItemID string) error {
	err := s.UserStore.DeleteHomeDismissal(ctx, profileID, surface, mediaItemID)
	if err == nil && surface != userstore.HomeSurfaceContinueWatching {
		s.updater.queueHomeChange(s.userID, profileID, mediaItemID)
	}
	return err
}

// RemoveFromWatchlist also forgets the record of a title entry promoted onto
// the item, so the watchlist arrival notice does not tell a profile about a
// title it took off its watchlist, whichever path removed it. A failed
// cleanup leaves a record that can tell the profile once, inside the fanout
// staleness horizon; retention then removes it.
func (s *interestTrackingStore) RemoveFromWatchlist(ctx context.Context, profileID, mediaItemID string) (bool, error) {
	removed, err := s.UserStore.RemoveFromWatchlist(ctx, profileID, mediaItemID)
	return s.afterWatchlistRemoval(ctx, profileID, mediaItemID, removed, err)
}

func (s *interestTrackingStore) RemoveSyncedWatchlistEntry(ctx context.Context, profileID, mediaItemID, connectionID string) (bool, error) {
	removed, err := s.UserStore.RemoveSyncedWatchlistEntry(ctx, profileID, mediaItemID, connectionID)
	return s.afterWatchlistRemoval(ctx, profileID, mediaItemID, removed, err)
}

func (s *interestTrackingStore) RemoveObservedWatchlistEntry(ctx context.Context, profileID, mediaItemID, version string) (bool, error) {
	removed, err := s.UserStore.RemoveObservedWatchlistEntry(ctx, profileID, mediaItemID, version)
	return s.afterWatchlistRemoval(ctx, profileID, mediaItemID, removed, err)
}

func (s *interestTrackingStore) afterWatchlistRemoval(ctx context.Context, profileID, mediaItemID string, removed bool, err error) (bool, error) {
	if err == nil && removed && s.system != nil && s.system.pool != nil {
		if forgetErr := watchlist.ForgetPromotion(ctx, s.system.pool, s.userID, profileID, mediaItemID); forgetErr != nil {
			slog.WarnContext(ctx, "forget watchlist promotion failed", "component", "notifications",
				"user_id", s.userID, "profile_id", profileID, "error", forgetErr)
		}
	}
	return removed, err
}

// --- Progress: queue on transitions and new watch sessions only.

func (s *interestTrackingStore) UpdateProgress(ctx context.Context, profileID, mediaItemID string, position, duration float64, thresholds userstore.ProgressThresholds) error {
	before := s.currentProgressState(ctx, profileID, mediaItemID)
	err := s.UserStore.UpdateProgress(ctx, profileID, mediaItemID, position, duration, thresholds)
	if err == nil {
		s.queueOnTransition(profileID, mediaItemID, before, progressStateFromValues(position, duration, thresholds), time.Now())
	}
	return err
}

var _ userstore.SequencedPlaybackProgressWriter = (*interestTrackingStore)(nil)

func (s *interestTrackingStore) WriteSequencedPlaybackProgress(
	ctx context.Context, sample userstore.PlaybackSample, profileID, mediaItemID string,
	position, duration float64, thresholds userstore.ProgressThresholds, hints userstore.VersionHints,
) (written, completed bool, err error) {
	before := s.currentProgressState(ctx, profileID, mediaItemID)
	written, completed, err = userstore.WritePlaybackProgress(ctx, s.UserStore, sample, profileID, mediaItemID, position, duration, thresholds, hints)
	if written {
		s.queueOnTransition(profileID, mediaItemID, before, progressStateFromValues(position, duration, thresholds), time.Now())
	}
	return written, completed, err
}

// OrdersPlaybackSamples answers for the wrapped store, which does the write.
func (s *interestTrackingStore) OrdersPlaybackSamples() bool {
	return userstore.OrdersPlaybackSamples(s.UserStore)
}

var _ userstore.PlaybackStopWriter = (*interestTrackingStore)(nil)

func (s *interestTrackingStore) CommitPlaybackStop(ctx context.Context, stop userstore.PlaybackStopWrite) ([]userstore.WatchHistoryEntry, bool, error) {
	spanned, alreadyRecorded, err := userstore.CommitPlaybackStop(ctx, s.UserStore, stop)
	if err == nil && !alreadyRecorded {
		s.updater.QueueItemMutation(s.userID, stop.Entry.ProfileID, stop.Entry.MediaItemID)
		if stop.Entry.Completed {
			s.queueItemMutations(stop.Entry.ProfileID, spanned)
		}
	}
	return spanned, alreadyRecorded, err
}

func (s *interestTrackingStore) SetProgress(ctx context.Context, profileID, mediaItemID string, position, duration float64, thresholds userstore.ProgressThresholds) error {
	before := s.currentProgressState(ctx, profileID, mediaItemID)
	err := s.UserStore.SetProgress(ctx, profileID, mediaItemID, position, duration, thresholds)
	if err == nil {
		s.queueOnTransition(profileID, mediaItemID, before, progressStateFromValues(position, duration, thresholds), time.Now())
	}
	return err
}

// timestampedAfter is the state a timestamped write leaves. Both stores keep
// completion sticky on these writes, so a rewatch tick with completed=false
// leaves a completed row completed.
func timestampedAfter(before progressState, position float64, completed bool) progressState {
	completed = completed || before.completed
	return progressState{exists: true, inProgress: !completed && position > 0, completed: completed}
}

func (s *interestTrackingStore) SetProgressAt(ctx context.Context, profileID, mediaItemID string, position, duration float64, completed bool, updatedAt time.Time) error {
	before := s.currentProgressState(ctx, profileID, mediaItemID)
	err := s.UserStore.SetProgressAt(ctx, profileID, mediaItemID, position, duration, completed, updatedAt)
	if err == nil {
		s.queueOnTransition(profileID, mediaItemID, before, timestampedAfter(before, position, completed), updatedAt)
	}
	return err
}

func (s *interestTrackingStore) ListJellycompatProgressDates(ctx context.Context, profileID string, ids []string) (map[string]string, error) {
	reader, ok := s.UserStore.(interface {
		ListJellycompatProgressDates(context.Context, string, []string) (map[string]string, error)
	})
	if !ok {
		return nil, nil
	}
	return reader.ListJellycompatProgressDates(ctx, profileID, ids)
}

func (s *interestTrackingStore) ListJellycompatPlayedByDate(ctx context.Context, profileID string, types []string, libraryID *int, ascending bool, limit, offset int) ([]userstore.WatchProgress, error) {
	return userstore.ListJellycompatPlayedByDate(ctx, s.UserStore, profileID, types, libraryID, ascending, limit, offset)
}

func (s *interestTrackingStore) SetProgressIfNewer(ctx context.Context, profileID, mediaItemID string, position, duration float64, completed bool, updatedAt time.Time) (bool, error) {
	before := s.currentProgressState(ctx, profileID, mediaItemID)
	applied, err := s.UserStore.SetProgressIfNewer(ctx, profileID, mediaItemID, position, duration, completed, updatedAt)
	if err == nil && applied {
		s.queueOnTransition(profileID, mediaItemID, before, timestampedAfter(before, position, completed), updatedAt)
	}
	return applied, err
}

func (s *interestTrackingStore) LatchCompletion(ctx context.Context, profileID, mediaItemID string, completedAt time.Time) (bool, error) {
	latched, err := s.UserStore.LatchCompletion(ctx, profileID, mediaItemID, completedAt)
	if err == nil && latched {
		s.updater.QueueItemMutation(s.userID, profileID, mediaItemID)
		s.noteCompletion(profileID)
	}
	return latched, err
}

func (s *interestTrackingStore) MarkWatched(ctx context.Context, profileID, mediaItemID string, duration float64) error {
	before := s.currentProgressState(ctx, profileID, mediaItemID)
	err := s.UserStore.MarkWatched(ctx, profileID, mediaItemID, duration)
	if err == nil {
		s.queueOnTransition(profileID, mediaItemID, before, progressState{exists: true, completed: true}, time.Now())
	}
	return err
}

func (s *interestTrackingStore) MarkProgressBatch(ctx context.Context, profileID string, mediaItemIDs []string, updatedAt time.Time) error {
	beforeStates, _ := s.ListProgressByMediaItems(ctx, profileID, mediaItemIDs)
	err := s.UserStore.MarkProgressBatch(ctx, profileID, mediaItemIDs, updatedAt)
	if err == nil {
		for _, mediaItemID := range mediaItemIDs {
			if entry, ok := beforeStates[mediaItemID]; ok && entry.Completed {
				continue // already completed: no transition
			}
			s.updater.QueueItemMutation(s.userID, profileID, mediaItemID)
		}
		s.noteCompletion(profileID)
	}
	return err
}

func (s *interestTrackingStore) ClearProgress(ctx context.Context, profileID, mediaItemID string) error {
	err := s.UserStore.ClearProgress(ctx, profileID, mediaItemID)
	if err == nil {
		s.updater.QueueItemMutation(s.userID, profileID, mediaItemID)
	}
	return err
}

func (s *interestTrackingStore) ClearResumePosition(ctx context.Context, profileID, mediaItemID string, at time.Time) (bool, error) {
	cleared, err := s.UserStore.ClearResumePosition(ctx, profileID, mediaItemID, at)
	if err == nil && cleared {
		s.updater.QueueItemMutation(s.userID, profileID, mediaItemID)
	}
	return cleared, err
}

// queueItems queues each item after a change to all of them.
func (s *interestTrackingStore) queueItems(profileID string, mediaItemIDs []string) {
	for _, mediaItemID := range mediaItemIDs {
		s.updater.QueueItemMutation(s.userID, profileID, mediaItemID)
	}
}

func (s *interestTrackingStore) ClearProgressBatch(ctx context.Context, profileID string, mediaItemIDs []string, updatedAt time.Time) error {
	err := s.UserStore.ClearProgressBatch(ctx, profileID, mediaItemIDs, updatedAt)
	if err == nil {
		s.queueItems(profileID, mediaItemIDs)
	}
	return err
}

// --- Watch history: history imports and watch-provider syncs may record a
// completed watch without any progress write, so the progress hooks alone
// would never see them. AddHistory (the live playback path) is deliberately
// not hooked: playback always writes progress alongside it, and those writes
// already queue on transitions.

func (s *interestTrackingStore) AddHistoryIfMissing(ctx context.Context, entry userstore.WatchHistoryEntry) (bool, error) {
	created, err := s.UserStore.AddHistoryIfMissing(ctx, entry)
	if err == nil && created && entry.Completed {
		s.updater.QueueItemMutation(s.userID, entry.ProfileID, entry.MediaItemID)
	}
	return created, err
}

func (s *interestTrackingStore) RemoveHistoryItems(ctx context.Context, profileID string, mediaItemIDs []string, removedAt time.Time) error {
	return s.RemoveHistoryWithBookmarks(ctx, profileID, mediaItemIDs, mediaItemIDs, removedAt)
}

func (s *interestTrackingStore) RemoveHistoryWithBookmarks(ctx context.Context, profileID string, mediaItemIDs, partyIDs []string, removedAt time.Time) error {
	err := s.UserStore.RemoveHistoryWithBookmarks(ctx, profileID, mediaItemIDs, partyIDs, removedAt)
	if err == nil {
		s.queueItems(profileID, mediaItemIDs)
	}
	return err
}

func (s *interestTrackingStore) ClearWatchedState(ctx context.Context, profileID string, mediaItemIDs []string, clearedAt time.Time) error {
	err := s.UserStore.ClearWatchedState(ctx, profileID, mediaItemIDs, clearedAt)
	if err == nil {
		s.queueItems(profileID, mediaItemIDs)
	}
	return err
}

func (s *interestTrackingStore) ClearWatchedStateUnless(ctx context.Context, profileID, mediaItemID string, clearedAt time.Time, keep func(*userstore.WatchProgress) (bool, error)) (bool, error) {
	cleared, err := s.UserStore.ClearWatchedStateUnless(ctx, profileID, mediaItemID, clearedAt, keep)
	if err == nil && cleared {
		s.updater.QueueItemMutation(s.userID, profileID, mediaItemID)
	}
	return cleared, err
}

// --- Optional store capabilities.
//
// This decorator embeds the userstore.UserStore *interface*, which promotes
// only the methods declared on that interface. Any optional capability the
// backing store implements is invisible through the wrapper unless it is
// forwarded explicitly here — and because callers reach these via type
// assertion with a working fallback, a missing forward is silent: no error, no
// test failure, just a much slower path in production. Marking a series
// watched regressed exactly this way. When adding a new optional capability to
// userstore, forward it here and extend the compile-time assertions below.

// MarkWatchedBatch forwards the transactional batch mark-watched write, whose
// whole purpose is that a large series commits as one unit. Falling through to
// the per-target loop would restore the partial-write window it removes.
func (s *interestTrackingStore) MarkWatchedBatch(
	ctx context.Context,
	profileID string,
	targets []userstore.MarkWatchedTarget,
	entries []userstore.WatchHistoryEntry,
) ([]userstore.WatchHistoryEntry, error) {
	writer, ok := s.UserStore.(userstore.WatchedBatchWriter)
	if !ok {
		// The helper runs against the inner store, so this decorator's own
		// MarkWatched hook never fires; queue here or the recompute is lost.
		// A mid-loop error still leaves earlier targets written, so queue
		// regardless of err — a redundant queue only costs one recompute,
		// while a missing one leaves profile_series_interest stale until some
		// unrelated mutation or the rebuild task touches the series.
		written, err := userstore.MarkWatchedBatch(ctx, s.UserStore, profileID, targets, entries)
		s.queueTargetMutations(profileID, targets)
		return written, err
	}
	written, err := writer.MarkWatchedBatch(ctx, profileID, targets, entries)
	// The batch write is one transaction: on error nothing landed, so there is
	// nothing to recompute.
	if err == nil {
		s.queueItemMutations(profileID, written)
	}
	return written, err
}

// ApplyWatchedBatch forwards an atomic mixed watched/unwatched write and
// queues series-interest recomputes for every changed watched leaf and every
// unwatched leaf once the transaction commits.
func (s *interestTrackingStore) ApplyWatchedBatch(
	ctx context.Context,
	profileID string,
	watchedTargets []userstore.MarkWatchedTarget,
	watchedEntries []userstore.WatchHistoryEntry,
	resolve userstore.ResolveUnwatched,
	clearedAt time.Time,
) (userstore.WatchedBatchResult, error) {
	applier, ok := s.UserStore.(userstore.WatchedBatchApplier)
	if !ok {
		return userstore.WatchedBatchResult{}, errors.New("wrapped user store does not support atomic mixed watched batches")
	}
	result, err := applier.ApplyWatchedBatch(ctx, profileID, watchedTargets, watchedEntries, resolve, clearedAt)
	if err == nil {
		if len(result.Entries) > 0 {
			s.queueItemMutations(profileID, result.Entries)
		}
		for _, mediaItemID := range result.ClearedIDs {
			s.updater.QueueItemMutation(s.userID, profileID, mediaItemID)
		}
	}
	return result, err
}

// queueItemMutations records one interest mutation per written entry, matching
// what the per-target path queues through MarkWatched.
func (s *interestTrackingStore) queueItemMutations(profileID string, entries []userstore.WatchHistoryEntry) {
	for _, entry := range entries {
		s.updater.QueueItemMutation(s.userID, profileID, entry.MediaItemID)
	}
	s.noteCompletion(profileID)
}

// queueTargetMutations queues by requested target rather than written entry,
// for the non-transactional path where a partial write may have occurred.
func (s *interestTrackingStore) queueTargetMutations(profileID string, targets []userstore.MarkWatchedTarget) {
	for _, target := range targets {
		s.updater.QueueItemMutation(s.userID, profileID, target.MediaItemID)
	}
	s.noteCompletion(profileID)
}

// AddVisibleHistory forwards the watermark-aware history insert. The generic
// fallback needs two round-trips (timestamp lookup, then insert) to do the
// same job.
func (s *interestTrackingStore) AddVisibleHistory(ctx context.Context, entry userstore.WatchHistoryEntry) (userstore.WatchHistoryEntry, error) {
	adder, ok := s.UserStore.(userstore.VisibleHistoryAdder)
	if !ok {
		return userstore.AddVisibleHistory(ctx, s.UserStore, entry)
	}
	return adder.AddVisibleHistory(ctx, entry)
}

// VisibleHistoryTimestamps forwards the batched watermark lookup; without it
// callers assume a single wall-clock timestamp for every item.
func (s *interestTrackingStore) VisibleHistoryTimestamps(ctx context.Context, profileID string, mediaItemIDs []string, at time.Time) (map[string]string, error) {
	visibility, ok := s.UserStore.(userstore.HistoryVisibilityStore)
	if !ok {
		return userstore.VisibleHistoryTimestamps(ctx, s.UserStore, profileID, mediaItemIDs, at)
	}
	return visibility.VisibleHistoryTimestamps(ctx, profileID, mediaItemIDs, at)
}

// CheckImportedWatches forwards the batched import comparison; without it an
// import writes every watch again.
func (s *interestTrackingStore) CheckImportedWatches(ctx context.Context, profileID string, watches []userstore.ImportedWatch) ([]userstore.ImportedWatchState, error) {
	return userstore.CheckImportedWatches(ctx, s.UserStore, profileID, watches)
}

// ItemUserFlags forwards the one-statement list and played read, reporting
// false when the backing store has none so callers make the per-table reads.
func (s *interestTrackingStore) ItemUserFlags(ctx context.Context, profileID string, mediaItemIDs, playedIDs []string) (map[string]userstore.ItemUserFlags, bool, error) {
	reader, ok := s.UserStore.(userstore.ItemUserFlagStore)
	if !ok {
		return nil, false, nil
	}
	return reader.ItemUserFlags(ctx, profileID, mediaItemIDs, playedIDs)
}

// ListAudioPreferences forwards the batched audio preference read, reporting
// false when the backing store has none so callers read each preference.
func (s *interestTrackingStore) ListAudioPreferences(ctx context.Context, profileID string, seriesIDs []string) (map[string]*userstore.AudioPreference, bool, error) {
	reader, ok := s.UserStore.(userstore.AudioPreferenceBatchReader)
	if !ok {
		return nil, false, nil
	}
	return reader.ListAudioPreferences(ctx, profileID, seriesIDs)
}

func (s *interestTrackingStore) DeleteHistoryBySource(ctx context.Context, profileID string, mediaItemIDs []string, source userstore.WatchHistorySource) error {
	err := s.UserStore.DeleteHistoryBySource(ctx, profileID, mediaItemIDs, source)
	if err == nil {
		s.queueItems(profileID, mediaItemIDs)
	}
	return err
}

// DeleteProfile purges notification state alongside the profile itself;
// profiles may live outside Postgres, so no cascade covers these tables.
// The purge is best-effort: a failure is logged, never surfaced as a
// profile-deletion failure (the retention task prunes leftovers).
func (s *interestTrackingStore) DeleteProfile(ctx context.Context, id string) ([]string, error) {
	collectionIDs, err := s.UserStore.DeleteProfile(ctx, id)
	if err == nil {
		s.purgeProfile(ctx, id)
	}
	return collectionIDs, err
}

var _ userstore.DeferredProfileDeleter = (*interestTrackingStore)(nil)

// DeleteProfileDeferred deletes the profile row as DeleteProfileAudited does,
// but returns the notification purge instead of running it, so a caller that
// holds a lock can run it after release. It uses the wrapped store's audited
// delete when it has one (a nil audit records nothing), else its DeleteProfile
// whatever audit is.
func (s *interestTrackingStore) DeleteProfileDeferred(ctx context.Context, id string, audit func(pgx.Tx, *userstore.Profile) error) ([]string, func(context.Context), error) {
	var collectionIDs []string
	var err error
	if deleter, ok := s.UserStore.(userstore.AuditedProfileDeleter); ok {
		collectionIDs, err = deleter.DeleteProfileAudited(ctx, id, audit)
	} else {
		collectionIDs, err = s.UserStore.DeleteProfile(ctx, id)
	}
	if err != nil {
		return collectionIDs, nil, err
	}
	return collectionIDs, func(ctx context.Context) { s.purgeProfile(ctx, id) }, nil
}

func (s *interestTrackingStore) purgeProfile(ctx context.Context, id string) {
	purgeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if purgeErr := s.system.PurgeProfile(purgeCtx, s.userID, id); purgeErr != nil {
		slog.WarnContext(ctx, "notifications: profile purge failed", "component", "notifications", "profile_id", id, "error", purgeErr)
	}
}

// DeleteProfileAudited is DeleteProfile through the wrapped store's audited
// delete. A backend without one deletes the profile without an audit row.
func (s *interestTrackingStore) DeleteProfileAudited(ctx context.Context, id string, audit func(pgx.Tx, *userstore.Profile) error) ([]string, error) {
	deleter, ok := s.UserStore.(userstore.AuditedProfileDeleter)
	if !ok {
		return s.DeleteProfile(ctx, id)
	}
	collectionIDs, err := deleter.DeleteProfileAudited(ctx, id, audit)
	if err == nil {
		s.purgeProfile(ctx, id)
	}
	return collectionIDs, err
}

// RecordProfileAvatarSourceSHA256 forwards to the wrapped store; a backend
// that keeps no avatar hashes records nothing.
func (s *interestTrackingStore) RecordProfileAvatarSourceSHA256(ctx context.Context, id, avatar, sha string) (bool, error) {
	recorder, ok := s.UserStore.(userstore.ProfileAvatarHashRecorder)
	if !ok {
		return false, nil
	}
	return recorder.RecordProfileAvatarSourceSHA256(ctx, id, avatar, sha)
}

// ReadProfileSet forwards to the wrapped store; a backend that cannot apply
// a profile set answers userstore.ErrProfileSetUnsupported.
func (s *interestTrackingStore) ReadProfileSet(ctx context.Context) (userstore.ProfileSetSnapshot, error) {
	inner, ok := s.UserStore.(userstore.ProfileSetStore)
	if !ok {
		return userstore.ProfileSetSnapshot{}, userstore.ErrProfileSetUnsupported
	}
	return inner.ReadProfileSet(ctx)
}

// WithProfileSetTransaction forwards to the wrapped store and, once the set
// commits, purges the notification state of every profile it removed, as
// DeleteProfile does for one.
func (s *interestTrackingStore) WithProfileSetTransaction(ctx context.Context, deleteIDs []string, fn func(userstore.ProfileSetWriter) error) error {
	inner, ok := s.UserStore.(userstore.ProfileSetStore)
	if !ok {
		return userstore.ErrProfileSetUnsupported
	}
	var deleted []string
	err := inner.WithProfileSetTransaction(ctx, deleteIDs, func(w userstore.ProfileSetWriter) error {
		deleted = nil
		return fn(&deletionRecordingWriter{ProfileSetWriter: w, deleted: &deleted})
	})
	if err != nil {
		return err
	}
	for _, id := range deleted {
		s.purgeProfile(ctx, id)
	}
	return nil
}

// deletionRecordingWriter records the profiles a profile set deletes.
type deletionRecordingWriter struct {
	userstore.ProfileSetWriter
	deleted *[]string
}

func (w *deletionRecordingWriter) DeleteProfile(ctx context.Context, id string) ([]string, error) {
	collections, err := w.ProfileSetWriter.DeleteProfile(ctx, id)
	if err == nil {
		*w.deleted = append(*w.deleted, id)
	}
	return collections, err
}

// Preserve the optional device settings capability without claiming support
// on backends that cannot page or atomically clear devices. Keep the existing
// concrete decorator so its other optional capabilities survive as well.
func preserveDeviceSettings(wrapped, inner userstore.UserStore) userstore.UserStore {
	devices, ok := inner.(userstore.DeviceSettingsStore)
	if !ok {
		return wrapped
	}
	switch w := wrapped.(type) {
	case *interestTrackingStoreWithDevicesAndRollup:
		return &struct {
			*interestTrackingStoreWithDevicesAndRollup
			userstore.DeviceSettingsStore
		}{w, devices}
	case *interestTrackingStoreWithDevices:
		return &struct {
			*interestTrackingStoreWithDevices
			userstore.DeviceSettingsStore
		}{w, devices}
	case *interestTrackingStoreWithRollup:
		return &struct {
			*interestTrackingStoreWithRollup
			userstore.DeviceSettingsStore
		}{w, devices}
	case *interestTrackingStore:
		return &struct {
			*interestTrackingStore
			userstore.DeviceSettingsStore
		}{w, devices}
	default:
		return wrapped
	}
}

// The notification decorator preserves the provider's storage for every account.
func (p *interestTrackingProvider) SupportsAtomicSectionProfileReset(pool *pgxpool.Pool) bool {
	provider, ok := p.inner.(userstore.SectionProfileResetProvider)
	return ok && provider.SupportsAtomicSectionProfileReset(pool)
}

// The decorator hooks writes only, so reading the shared tables directly
// misses nothing it does.
func (p *interestTrackingProvider) StoresAccountsIn(pool *pgxpool.Pool) bool {
	provider, ok := p.inner.(interface{ StoresAccountsIn(*pgxpool.Pool) bool })
	return ok && provider.StoresAccountsIn(pool)
}

func (s *interestTrackingStore) ListAdminSettingValuesPage(ctx context.Context, filter userstore.AdminSettingValueFilter, after userstore.SettingIdentity, limit int) ([]userstore.SettingValue, bool, error) {
	pager, ok := s.UserStore.(userstore.AdminSettingValuePager)
	if !ok {
		return nil, false, fmt.Errorf("administrator setting pagination is unsupported")
	}
	return pager.ListAdminSettingValuesPage(ctx, filter, after, limit)
}

// ApplyJellycompatProgress preserves the atomic leaf edit through the production
// decorator and queues derived state only after its transaction commits.
func (s *interestTrackingStore) ApplyJellycompatProgress(ctx context.Context, profileID string, edit userstore.JellycompatProgressEdit) error {
	writer, ok := s.UserStore.(userstore.JellycompatProgressEditor)
	if !ok {
		return fmt.Errorf("atomic user progress updates unavailable")
	}
	if err := writer.ApplyJellycompatProgress(ctx, profileID, edit); err != nil {
		return err
	}
	s.updater.QueueItemMutation(s.userID, profileID, edit.MediaItemID)
	return nil
}

// ApplyJellycompatParent queues parent and child interest changes only after
// their shared transaction commits.
func (s *interestTrackingStore) ApplyJellycompatParent(ctx context.Context, profileID string, edit userstore.JellycompatParentEdit) error {
	writer, ok := s.UserStore.(userstore.JellycompatParentEditor)
	if !ok {
		return fmt.Errorf("atomic parent user data updates unavailable")
	}
	if err := writer.ApplyJellycompatParent(ctx, profileID, edit); err != nil {
		return err
	}
	s.queueTargetMutations(profileID, edit.Targets)
	s.updater.QueueItemMutation(s.userID, profileID, edit.MediaItemID)
	return nil
}

// FlushPartyHistory preserves the SQLite store's private picker read barrier.
func (s *interestTrackingStore) FlushPartyHistory(ctx context.Context, profileID string) error {
	if flusher, ok := s.UserStore.(userstore.PartyHistoryFlusher); ok {
		return flusher.FlushPartyHistory(ctx, profileID)
	}
	return nil
}
