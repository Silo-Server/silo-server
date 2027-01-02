package watchstate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/clientclock"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

type LeafWatchTarget struct {
	MediaItemID     string
	DurationSeconds float64
	// RecordRewatch lets a completed target with a resume position (a rewatch
	// in progress) record another play and clear the position. Without it that
	// target is a no-op like any completed one.
	RecordRewatch bool
}

type Service struct {
	storeProvider      userstore.UserStoreProvider
	identity           *StableIdentityResolver
	completionObserver CompletionObserver
}

// CompletionObserver is notified after a watch is recorded as completed via a
// local action (manual mark-watched, playback completion, or a Jellyfin-compat
// mark-played). It powers cross-cutting reactions such as removing watched
// items from the watchlist. It is invoked best-effort and must not block the
// recording path.
type CompletionObserver interface {
	HandleWatchedCompleted(ctx context.Context, userID int, profileID string, mediaItemIDs []string)
}

type PlaybackStopResult struct {
	MediaItemID           string
	DurationSeconds       float64
	FinalPositionSeconds  float64
	ProgressWritten       bool
	WatchStateErr         error
	Completed             bool
	SkippedBelowMinResume bool
	HistoryID             string
	// AlreadyRecorded reports a RecordPlaybackStopOnce call whose play was
	// already in watch history, so it wrote nothing.
	AlreadyRecorded bool
	// Spanned is the history the play added for the episodes of a multi-episode
	// file other than the one played: MediaItemID, or the later episode a
	// Jellyfin client opened. Later episodes watched before are not in it.
	Spanned []userstore.WatchHistoryEntry
}

type ManualMarkResult struct {
	Entries []userstore.WatchHistoryEntry
}

func NewService(storeProvider userstore.UserStoreProvider) *Service {
	return &Service{storeProvider: storeProvider}
}

func (s *Service) WithStableIdentityResolver(identity *StableIdentityResolver) *Service {
	if s == nil {
		return nil
	}
	s.identity = identity
	return s
}

func (s *Service) WithCompletionObserver(observer CompletionObserver) *Service {
	if s == nil {
		return nil
	}
	s.completionObserver = observer
	return s
}

func (s *Service) notifyWatchedCompleted(ctx context.Context, userID int, profileID string, mediaItemIDs []string) {
	if s == nil || s.completionObserver == nil || len(mediaItemIDs) == 0 {
		return
	}
	s.completionObserver.HandleWatchedCompleted(ctx, userID, profileID, mediaItemIDs)
}

func (s *Service) RecordManualMarkWatched(ctx context.Context, userID int, profileID string, targets []LeafWatchTarget, watchedAt time.Time) error {
	_, err := s.RecordManualMarkWatchedWithResult(ctx, userID, profileID, targets, watchedAt)
	return err
}

func (s *Service) RecordManualMarkWatchedWithResult(ctx context.Context, userID int, profileID string, targets []LeafWatchTarget, watchedAt time.Time) (ManualMarkResult, error) {
	return s.recordMarkWatched(ctx, userID, profileID, targets, watchedAt, userstore.WatchHistorySourceManual)
}

// RecordSpannedEpisodesWatched marks the later episodes of a completed
// multi-episode file watched, recorded as playback like the play of its first
// episode. Episodes the profile already completed are left alone.
func (s *Service) RecordSpannedEpisodesWatched(ctx context.Context, userID int, profileID string, targets []LeafWatchTarget, watchedAt time.Time) ([]userstore.WatchHistoryEntry, error) {
	if len(targets) == 0 {
		return nil, nil
	}
	result, err := s.recordMarkWatched(ctx, userID, profileID, targets, watchedAt, userstore.WatchHistorySourcePlayback)
	return result.Entries, err
}

// RecordManualMarkUnwatched clears the targets' watched state and resume
// position and keeps their plays in watch history. Nothing goes to watch
// providers, so their history keeps the plays too.
func (s *Service) RecordManualMarkUnwatched(ctx context.Context, userID int, profileID string, targetIDs []string) error {
	return s.recordMarkUnwatched(ctx, userID, profileID, targetIDs)
}

// ClearResumePosition sets the profile's visible resume position on a leaf
// item to zero and reports whether there was one. Unlike mark unwatched it
// keeps the watched latch and the known duration. Like it, it keeps watch
// history and sends nothing to watch providers. The write is stamped now, so delta sync carries
// it to other devices and an older provider resume point cannot restore it.
func (s *Service) ClearResumePosition(ctx context.Context, userID int, profileID, mediaItemID string) (bool, error) {
	store, err := s.storeForUser(ctx, userID)
	if err != nil {
		return false, err
	}
	return store.ClearResumePosition(ctx, profileID, mediaItemID, time.Now().UTC())
}

// RecordPlaybackStop records a stop that no durable receipt identifies, so a
// repeated one records another play. sample orders its position as an expiry's;
// nil applies it as it arrives.
func (s *Service) RecordPlaybackStop(
	ctx context.Context,
	userID int,
	profileID, targetID string,
	duration, position float64,
	watchedAt time.Time,
	sample *userstore.PlaybackSample,
	hints userstore.VersionHints,
	thresholds userstore.ProgressThresholds,
) (PlaybackStopResult, error) {
	now := time.Now().UTC()
	if watchedAt.IsZero() {
		watchedAt = now
	}
	return s.RecordFinalPlaybackStop(ctx, userID, profileID, targetID, duration, position, watchedAt, now, sample, nil, hints, thresholds, uuid.NewString(), nil)
}

// RecordFinalPlaybackStop persists the watch state for an arbitrated native
// stop. The stop identity and its sample survive lease takeover and reply loss.
// expiry is set for an expired session and stop for an explicit stop (see
// userstore.PlaybackStopWrite).
func (s *Service) RecordFinalPlaybackStop(
	ctx context.Context,
	userID int,
	profileID, targetID string,
	duration, position float64,
	watchedAt, replayUntil time.Time,
	expiry, stop *userstore.PlaybackSample,
	hints userstore.VersionHints,
	thresholds userstore.ProgressThresholds,
	historyID string,
	spannedTargets []LeafWatchTarget,
) (PlaybackStopResult, error) {
	result := PlaybackStopResult{MediaItemID: targetID, DurationSeconds: duration, FinalPositionSeconds: position}
	_, completed, skip := userstore.ResolveProgressState(position, duration, thresholds)
	if skip {
		result.SkippedBelowMinResume = true
		return result, nil
	}
	store, err := s.storeForUser(ctx, userID)
	if err != nil {
		return result, err
	}
	// A starting offset alone is not evidence that the viewer finished.
	historyOnly := expiry != nil && expiry.Sequence == 0
	if historyOnly {
		completed = false
		spannedTargets = nil
	}
	entry := userstore.WatchHistoryEntry{
		ID: historyID, ProfileID: profileID, MediaItemID: targetID,
		WatchedAt: formatWatchedAt(watchedAt), DurationSeconds: duration,
		Completed: completed, Source: userstore.WatchHistorySourcePlayback,
	}
	s.applyStableIdentity(ctx, &entry)
	spannedIDs := make([]string, 0, len(spannedTargets))
	for _, target := range spannedTargets {
		spannedIDs = append(spannedIDs, target.MediaItemID)
	}
	targets, entries := s.markWatchedBatchEntries(ctx, profileID, spannedIDs, watchedAt, userstore.WatchHistorySourcePlayback, false)
	for i := range entries {
		entries[i].ID = spannedHistoryID(historyID, entries[i].MediaItemID)
	}
	spanned, alreadyRecorded, err := userstore.CommitPlaybackStop(ctx, store, userstore.PlaybackStopWrite{
		Entry: entry, ReplayUntil: replayUntil, PositionSeconds: position, Thresholds: thresholds, Hints: hints, SpannedTargets: targets, SpannedHistory: entries,
		Expiry: expiry, Stop: stop,
	})
	if err != nil {
		return result, err
	}
	if alreadyRecorded {
		// The server that recorded the stop may have died before it told watch
		// providers, so the repeat reports the same episodes.
		// It repeats one from at most the marker's lifetime ago.
		since := watchedAt.Add(watchedAt.Sub(replayUntil))
		spanned, err = recordedSpannedHistory(ctx, store, profileID, historyID, spannedIDs, since)
		if err != nil {
			return result, err
		}
	}
	result.Completed = completed
	result.AlreadyRecorded = alreadyRecorded
	result.ProgressWritten = !historyOnly
	result.HistoryID = historyID
	result.Spanned = spanned
	if completed && !alreadyRecorded {
		ids := []string{targetID}
		for _, episode := range spanned {
			ids = append(ids, episode.MediaItemID)
		}
		s.notifyWatchedCompleted(ctx, userID, profileID, ids)
	}
	return result, nil
}

// spannedHistoryID names the history row a stop writes for a later episode of
// its file, so a repeat of the stop finds the row again.
func spannedHistoryID(historyID, mediaItemID string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("spanned:"+historyID+":"+mediaItemID)).String()
}

// recordedSpannedHistory returns the rows an earlier stop with historyID wrote
// for the later episodes mediaItemIDs after since, leaving out any marked
// unwatched meanwhile.
func recordedSpannedHistory(ctx context.Context, store userstore.UserStore, profileID, historyID string, mediaItemIDs []string, since time.Time) ([]userstore.WatchHistoryEntry, error) {
	if len(mediaItemIDs) == 0 {
		return nil, nil
	}
	rows, err := store.ListCompletedHistory(ctx, userstore.CompletedHistoryQuery{
		ProfileID: profileID, MediaItemIDs: mediaItemIDs, IncludeSources: []userstore.WatchHistorySource{userstore.WatchHistorySourcePlayback},
		After: &userstore.CompletedHistoryKey{WatchedAt: formatWatchedAt(since)},
	})
	if err != nil {
		return nil, fmt.Errorf("list spanned episode history: %w", err)
	}
	return slices.DeleteFunc(rows, func(row userstore.WatchHistoryEntry) bool {
		return row.ID != spannedHistoryID(historyID, row.MediaItemID)
	}), nil
}

// RecordPlaybackStopOnce records a play that more than one stop may report,
// such as copies of one session on several replicas, in watch history once.
// historyID names the play's row: the first stop that can record the play
// writes it, and a later stop changes nothing (AlreadyRecorded) unless it
// completes a row stored incomplete. A stop below the minimum resume
// threshold, or one whose write fails, leaves the row to the next stop.
//
// It writes no resume progress. The caller's client reports its position and
// file as the play goes, in order with other sessions, and a stale copy's stop
// would only move them back.
func (s *Service) RecordPlaybackStopOnce(
	ctx context.Context,
	userID int,
	profileID, targetID string,
	duration, position float64,
	watchedAt time.Time,
	thresholds userstore.ProgressThresholds,
	historyID string,
) (PlaybackStopResult, error) {
	result := PlaybackStopResult{
		MediaItemID:          targetID,
		DurationSeconds:      duration,
		FinalPositionSeconds: position,
	}
	if _, _, skip := userstore.ResolveProgressState(position, duration, thresholds); skip {
		result.SkippedBelowMinResume = true
		return result, nil
	}
	store, err := s.storeForUser(ctx, userID)
	if err != nil {
		return result, err
	}
	if watchedAt.IsZero() {
		watchedAt = time.Now().UTC()
	}
	entry := userstore.WatchHistoryEntry{
		ID:              historyID,
		ProfileID:       profileID,
		MediaItemID:     targetID,
		WatchedAt:       formatWatchedAt(watchedAt),
		DurationSeconds: duration,
		Completed:       thresholds.Watched(position, duration),
		Source:          userstore.WatchHistorySourcePlayback,
	}
	s.applyStableIdentity(ctx, &entry)
	entry, err = userstore.AddVisibleHistory(ctx, store, entry)
	if errors.Is(err, userstore.ErrHistoryEntryExists) {
		result.AlreadyRecorded = true
		return result, nil
	}
	if err != nil {
		return result, err
	}
	result.Completed = entry.Completed
	result.HistoryID = historyID
	if entry.Completed {
		s.notifyWatchedCompleted(ctx, userID, profileID, []string{targetID})
	}
	return result, nil
}

func (s *Service) RecordImportedWatch(
	ctx context.Context,
	userID int,
	profileID, targetID string,
	duration, position float64,
	completed bool,
	updatedAt time.Time,
	watchedAt *time.Time,
) (bool, error) {
	return s.RecordImportedWatchWithSource(ctx, userID, profileID, targetID, duration, position, completed, updatedAt, watchedAt, userstore.WatchHistorySourceImport)
}

func (s *Service) RecordImportedWatchWithSource(
	ctx context.Context,
	userID int,
	profileID, targetID string,
	duration, position float64,
	completed bool,
	updatedAt time.Time,
	watchedAt *time.Time,
	source userstore.WatchHistorySource,
) (bool, error) {
	store, err := s.storeForUser(ctx, userID)
	if err != nil {
		return false, err
	}
	// History first: adding it again for the same watched time is a no-op,
	// and progress is what callers compare a redelivered event against
	// (webhook sync's stale check). If the history write fails, progress
	// stays as it was, so the event still looks new and its retry writes
	// both (#5525). A provider that stamps events on receipt (Plex) gives a
	// retry a new watched time, so only same-second dedup applies to it.
	added, err := s.addImportedHistoryIfMissingWithSource(ctx, store, profileID, targetID, duration, completed, watchedAt, source)
	if err != nil {
		return false, err
	}
	if err := store.SetProgressAt(ctx, profileID, targetID, position, duration, completed, updatedAt); err != nil {
		return false, err
	}
	return added, nil
}

func (s *Service) RecordImportedWatchIfNewerWithSource(
	ctx context.Context,
	userID int,
	profileID, targetID string,
	duration, position float64,
	completed bool,
	updatedAt time.Time,
	watchedAt *time.Time,
	source userstore.WatchHistorySource,
) (bool, error) {
	store, err := s.storeForUser(ctx, userID)
	if err != nil {
		return false, err
	}
	if _, err := store.SetProgressIfNewer(ctx, profileID, targetID, position, duration, completed, updatedAt); err != nil {
		return false, err
	}
	return s.addImportedHistoryIfMissingWithSource(ctx, store, profileID, targetID, duration, completed, watchedAt, source)
}

func (s *Service) RecordImportedHistory(
	ctx context.Context,
	userID int,
	profileID, targetID string,
	duration float64,
	completed bool,
	watchedAt *time.Time,
) (bool, error) {
	return s.RecordImportedHistoryWithSource(ctx, userID, profileID, targetID, duration, completed, watchedAt, userstore.WatchHistorySourceImport)
}

func (s *Service) RecordImportedHistoryWithSource(
	ctx context.Context,
	userID int,
	profileID, targetID string,
	duration float64,
	completed bool,
	watchedAt *time.Time,
	source userstore.WatchHistorySource,
) (bool, error) {
	store, err := s.storeForUser(ctx, userID)
	if err != nil {
		return false, err
	}
	return s.addImportedHistoryIfMissingWithSource(ctx, store, profileID, targetID, duration, completed, watchedAt, source)
}

// RecordImportedMarkUnplayed marks the item unwatched unless keep, shown the
// progress that would be removed, refuses. It reports whether it did.
func (s *Service) RecordImportedMarkUnplayed(
	ctx context.Context,
	userID int,
	profileID, targetID string,
	updatedAt time.Time,
	keep func(*userstore.WatchProgress) (bool, error),
) (bool, error) {
	store, err := s.storeForUser(ctx, userID)
	if err != nil {
		return false, err
	}
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	return store.ClearWatchedStateUnless(ctx, profileID, targetID, updatedAt, keep)
}

// Progress returns the profile's watch progress for targetID, or nil when it
// has none, read from the same user store watch-state writes go to. User
// stores report UpdatedAt as RFC 3339 in UTC, whole seconds.
func (s *Service) Progress(ctx context.Context, userID int, profileID, targetID string) (*userstore.WatchProgress, error) {
	store, err := s.storeForUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	return store.GetProgress(ctx, profileID, targetID)
}

func (s *Service) SetFavorite(
	ctx context.Context,
	userID int,
	profileID, targetID string,
	favorite bool,
) error {
	store, err := s.storeForUser(ctx, userID)
	if err != nil {
		return err
	}
	if favorite {
		_, err = store.AddFavorite(ctx, profileID, targetID)
		return err
	}
	_, err = store.RemoveFavorite(ctx, profileID, targetID)
	return err
}

func (s *Service) ToggleFavorite(ctx context.Context, userID int, profileID, targetID string) (bool, error) {
	store, err := s.storeForUser(ctx, userID)
	if err != nil {
		return false, err
	}
	current, err := store.IsFavorite(ctx, profileID, targetID)
	if err != nil {
		return false, err
	}
	next := !current
	if next {
		_, err = store.AddFavorite(ctx, profileID, targetID)
	} else {
		_, err = store.RemoveFavorite(ctx, profileID, targetID)
	}
	return next, err
}

func (s *Service) RecordJellycompatMarkPlayed(ctx context.Context, userID int, profileID, targetID string, watchedAt time.Time) error {
	watchedAt = clientclock.Clamp(watchedAt, time.Now().UTC())
	_, err := s.recordMarkWatched(ctx, userID, profileID, []LeafWatchTarget{{MediaItemID: targetID}}, watchedAt, userstore.WatchHistorySourceJellycompat)
	return err
}

func (s *Service) RecordJellycompatMarkUnplayed(ctx context.Context, userID int, profileID, targetID string) error {
	return s.recordMarkUnwatched(ctx, userID, profileID, []string{targetID})
}

// RecordJellycompatMarkPlayedBatch marks all the given media items as played in
// a single batch upsert and writes corresponding history entries. Used by
// jellycompat's series-mark-played path to collapse a per-episode loop into
// one progress upsert plus per-episode history inserts (audit 2026-05-01 §2.7).
// With recordRewatch, a target already watched that has a resume position
// records another play and loses the position, as RecordRewatch does for a
// manual mark; jellycompat sets it for a movie or episode, never a parent.
func (s *Service) RecordJellycompatMarkPlayedBatch(ctx context.Context, userID int, profileID string, targetIDs []string, watchedAt time.Time, recordRewatch bool) error {
	watchedAt = clientclock.Clamp(watchedAt, time.Now().UTC())
	return s.recordMarkWatchedBatch(ctx, userID, profileID, targetIDs, watchedAt, userstore.WatchHistorySourceJellycompat, recordRewatch)
}

// RecordJellycompatMarkUnplayedBatch clears the watched state and progress of
// all targets in a single store operation, keeping their history.
func (s *Service) RecordJellycompatMarkUnplayedBatch(ctx context.Context, userID int, profileID string, targetIDs []string) error {
	return s.recordMarkUnwatched(ctx, userID, profileID, targetIDs)
}

func (s *Service) storeForUser(ctx context.Context, userID int) (userstore.UserStore, error) {
	if s == nil || s.storeProvider == nil {
		return nil, fmt.Errorf("watch state store provider is not configured")
	}
	store, err := s.storeProvider.ForUser(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("open user store: %w", err)
	}
	if store == nil {
		return nil, fmt.Errorf("user store not found")
	}
	return store, nil
}

func (s *Service) recordMarkWatched(
	ctx context.Context,
	userID int,
	profileID string,
	targets []LeafWatchTarget,
	watchedAt time.Time,
	source userstore.WatchHistorySource,
) (ManualMarkResult, error) {
	store, err := s.storeForUser(ctx, userID)
	if err != nil {
		return ManualMarkResult{}, err
	}
	if watchedAt.IsZero() {
		watchedAt = time.Now().UTC()
	}
	// This preflight avoids identity lookups for sequential retries; the
	// store repeats the completed-state decision atomically with the write.
	// A mark is idempotent per leaf: a target the profile has already
	// completed gets no new history row and no new outbound play, so a
	// retried request (or a series mark over partly watched episodes)
	// records each play once. The exception is a RecordRewatch target with a
	// resume position: it records another play and clears the position, so a
	// repeat records again only if playback set a new position in between.
	// An unmark clears the completed state, so the next mark records again.
	targets, err = s.dropCompletedTargets(ctx, store, profileID, targets)
	if err != nil {
		return ManualMarkResult{}, err
	}
	if len(targets) == 0 {
		return ManualMarkResult{}, nil
	}
	// Resolve every identity up front: one episode query plus one provider-ID
	// query per distinct series, instead of two lookups per episode.
	completedIDs := make([]string, 0, len(targets))
	for _, target := range targets {
		completedIDs = append(completedIDs, target.MediaItemID)
	}
	identities := s.resolveStableIdentities(ctx, completedIDs)

	batchTargets := make([]userstore.MarkWatchedTarget, 0, len(targets))
	entries := make([]userstore.WatchHistoryEntry, 0, len(targets))
	for _, target := range targets {
		batchTargets = append(batchTargets, userstore.MarkWatchedTarget{
			MediaItemID:     target.MediaItemID,
			DurationSeconds: target.DurationSeconds,
			RecordRewatch:   target.RecordRewatch,
		})
		entries = append(entries, userstore.WatchHistoryEntry{
			ID:              uuid.NewString(),
			ProfileID:       profileID,
			MediaItemID:     target.MediaItemID,
			WatchedAt:       formatWatchedAt(watchedAt),
			DurationSeconds: target.DurationSeconds,
			Completed:       true,
			Source:          source,
			Identity:        identities[target.MediaItemID],
		})
	}

	// One transaction for the whole set: a canceled request rolls back to
	// "nothing marked" rather than leaving a series partially watched.
	written, err := userstore.MarkWatchedBatch(ctx, store, profileID, batchTargets, entries)
	result := ManualMarkResult{Entries: written}
	if err != nil {
		return result, err
	}
	completedIDs = completedIDs[:0]
	for _, entry := range written {
		completedIDs = append(completedIDs, entry.MediaItemID)
	}
	s.notifyWatchedCompleted(ctx, userID, profileID, completedIDs)
	return result, nil
}

// dropCompletedTargets returns the targets the profile has not yet completed,
// and the RecordRewatch targets it is rewatching (completed with a resume
// position), in their original order. The progress lookup honors the
// watched-state cutoff, so an unmarked item counts as not completed.
func (s *Service) dropCompletedTargets(ctx context.Context, store userstore.UserStore, profileID string, targets []LeafWatchTarget) ([]LeafWatchTarget, error) {
	if len(targets) == 0 {
		return targets, nil
	}
	ids := make([]string, 0, len(targets))
	for _, target := range targets {
		ids = append(ids, target.MediaItemID)
	}
	progress, err := store.ListProgressByMediaItems(ctx, profileID, ids)
	if err != nil {
		return nil, fmt.Errorf("checking completed targets: %w", err)
	}
	remaining := make([]LeafWatchTarget, 0, len(targets))
	for _, target := range targets {
		if current, ok := progress[target.MediaItemID]; ok && current.Completed && !(target.RecordRewatch && current.PositionSeconds > 0) {
			continue
		}
		remaining = append(remaining, target)
	}
	return remaining, nil
}

func (s *Service) recordMarkUnwatched(
	ctx context.Context,
	userID int,
	profileID string,
	targetIDs []string,
) error {
	if len(targetIDs) == 0 {
		return nil
	}
	store, err := s.storeForUser(ctx, userID)
	if err != nil {
		return err
	}
	return store.ClearWatchedState(ctx, profileID, targetIDs, time.Now().UTC())
}

func (s *Service) recordMarkWatchedBatch(
	ctx context.Context,
	userID int,
	profileID string,
	targetIDs []string,
	watchedAt time.Time,
	source userstore.WatchHistorySource,
	recordRewatch bool,
) error {
	if len(targetIDs) == 0 {
		return nil
	}
	store, err := s.storeForUser(ctx, userID)
	if err != nil {
		return err
	}
	if watchedAt.IsZero() {
		watchedAt = time.Now().UTC()
	}
	// Shares recordMarkWatched's transactional store path (audit 2026-05-01
	// §2.7 kept the progress upsert batched; this extends the same treatment
	// to history so the whole mark commits or rolls back as one). Identities
	// still resolve per episode, now in a single bulk lookup. No durations are
	// available here, and the store leaves a known duration in place when a
	// target supplies zero.
	batchTargets, entries := s.markWatchedBatchEntries(ctx, profileID, targetIDs, watchedAt, source, recordRewatch)
	if _, err := userstore.MarkWatchedBatch(ctx, store, profileID, batchTargets, entries); err != nil {
		return err
	}
	s.notifyWatchedCompleted(ctx, userID, profileID, targetIDs)
	return nil
}

func (s *Service) addImportedHistoryIfMissingWithSource(
	ctx context.Context,
	store userstore.UserStore,
	profileID, targetID string,
	duration float64,
	completed bool,
	watchedAt *time.Time,
	source userstore.WatchHistorySource,
) (bool, error) {
	if watchedAt == nil || watchedAt.IsZero() {
		return false, nil
	}
	// The full time lets the store order the import against a history removal
	// in the same second; the store decides the precision it keeps.
	entry := userstore.WatchHistoryEntry{
		ProfileID:       profileID,
		MediaItemID:     targetID,
		WatchedAt:       watchedAt.UTC().Format(time.RFC3339Nano),
		DurationSeconds: duration,
		Completed:       completed,
		Source:          source,
	}
	s.applyStableIdentity(ctx, &entry)
	return store.AddHistoryIfMissing(ctx, entry)
}

// resolveStableIdentities resolves identities for many media items in one go,
// returning an empty map when no resolver is configured.
func (s *Service) resolveStableIdentities(ctx context.Context, mediaItemIDs []string) map[string]userstore.WatchIdentity {
	if s == nil || s.identity == nil || len(mediaItemIDs) == 0 {
		return nil
	}
	return s.identity.ResolveHistoryIdentities(ctx, mediaItemIDs)
}

func (s *Service) applyStableIdentity(ctx context.Context, entry *userstore.WatchHistoryEntry) {
	if s == nil || s.identity == nil || entry == nil {
		return
	}
	entry.Identity = s.identity.ResolveHistoryIdentity(ctx, entry.MediaItemID)
}

func formatWatchedAt(watchedAt time.Time) string {
	if watchedAt.IsZero() {
		return ""
	}
	return watchedAt.UTC().Format(time.RFC3339)
}

// RecordJellycompatProgress commits the leaf's explicit state and its optional
// played/unplayed history mutation before notifying watch providers. Like the
// mark-played path, a played mark adds history only when the leaf is not
// already completed.
func (s *Service) RecordJellycompatProgress(ctx context.Context, userID int, profileID string, edit userstore.JellycompatProgressEdit, played *bool) error {
	edit.EventAt = clientclock.Clamp(edit.EventAt, time.Now().UTC())
	store, err := s.storeForUser(ctx, userID)
	if err != nil {
		return err
	}
	writer, ok := store.(userstore.JellycompatProgressEditor)
	if !ok {
		return fmt.Errorf("atomic user progress updates unavailable")
	}
	if played != nil {
		edit.ClearWatched = !*played
		if *played {
			entry := userstore.WatchHistoryEntry{ProfileID: profileID, MediaItemID: edit.MediaItemID, WatchedAt: formatWatchedAt(edit.EventAt), Completed: true, Source: userstore.WatchHistorySourceJellycompat}
			s.applyStableIdentity(ctx, &entry)
			edit.History = &entry
		}
	}
	if err := writer.ApplyJellycompatProgress(ctx, profileID, edit); err != nil {
		return err
	}
	if played != nil && *played {
		s.notifyWatchedCompleted(ctx, userID, profileID, []string{edit.MediaItemID})
	}
	return nil
}

func (s *Service) markWatchedBatchEntries(ctx context.Context, profileID string, targetIDs []string, watchedAt time.Time, source userstore.WatchHistorySource, recordRewatch bool) ([]userstore.MarkWatchedTarget, []userstore.WatchHistoryEntry) {
	identities := s.resolveStableIdentities(ctx, targetIDs)
	batchTargets := make([]userstore.MarkWatchedTarget, 0, len(targetIDs))
	entries := make([]userstore.WatchHistoryEntry, 0, len(targetIDs))
	for _, targetID := range targetIDs {
		target := userstore.MarkWatchedTarget{MediaItemID: targetID, RecordRewatch: recordRewatch}
		if source == userstore.WatchHistorySourceJellycompat {
			target.EventAt = new(watchedAt)
		}
		batchTargets = append(batchTargets, target)
		entries = append(entries, userstore.WatchHistoryEntry{
			ProfileID:   profileID,
			MediaItemID: targetID,
			WatchedAt:   formatWatchedAt(watchedAt),
			Completed:   true,
			Source:      source,
			Identity:    identities[targetID],
		})
	}
	return batchTargets, entries
}
