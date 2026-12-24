package userstore

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// PlaybackSample identifies the accepted heartbeat independently of when a
// replica persists it. A replay carries the same identity and acceptance time.
// AcceptedAt is when the session last played: a heartbeat that only repeats a
// paused position keeps the time of the one before it.
type PlaybackSample struct {
	SessionID  string
	Sequence   int64
	AcceptedAt time.Time
	// StopID allows the winning stop to save a remote transfer checkpoint.
	// Ordinary heartbeats cannot write after the attempt has stopped.
	StopID string
	// HoldUntil protects a saved point the server could not resume from: the
	// play started over without the viewer asking for it, so it saves nothing
	// until it passes this position. Zero holds nothing.
	HoldUntil float64
	// Paused marks a paused client's sample, which can repeat an old position.
	Paused bool
}

// Holds reports whether a write at position must leave the resume point alone.
// Finishing the item always counts.
func (s *PlaybackSample) Holds(position float64, completed bool) bool {
	return s != nil && !completed && position < s.HoldUntil
}

// SequencedPlaybackProgressWriter commits an ordered heartbeat and its file
// hints together. A skipped sample has no side effects.
type SequencedPlaybackProgressWriter interface {
	WriteSequencedPlaybackProgress(ctx context.Context, sample PlaybackSample, profileID, mediaItemID string,
		position, duration float64, thresholds ProgressThresholds, hints VersionHints) (written, completed bool, err error)
}

// ErrPlaybackSampleNotLatest reports a sample whose attempt has accepted a
// newer one or ended. Nothing was written.
var ErrPlaybackSampleNotLatest = errors.New("playback sample is no longer its attempt's latest")

// PlaybackSampleOrderer is a store whose WriteSequencedPlaybackProgress writes
// a sample only while it is still its attempt's latest, whichever replica
// accepted the newer one. It returns ErrPlaybackSampleNotLatest otherwise, also
// for a sample it would not have written anyway.
type PlaybackSampleOrderer interface {
	OrdersPlaybackSamples() bool
}

// OrdersPlaybackSamples reports whether a write that store returned without an
// error was of its attempt's latest sample.
func OrdersPlaybackSamples(store UserStore) bool {
	orderer, ok := store.(PlaybackSampleOrderer)
	return ok && orderer.OrdersPlaybackSamples()
}

func WritePlaybackProgress(ctx context.Context, store UserStore, sample PlaybackSample, profileID, mediaItemID string,
	position, duration float64, thresholds ProgressThresholds, hints VersionHints) (written, completed bool, err error) {
	if writer, ok := store.(SequencedPlaybackProgressWriter); ok {
		return writer.WriteSequencedPlaybackProgress(ctx, sample, profileID, mediaItemID, position, duration, thresholds, hints)
	}
	if _, _, skip := ResolveProgressState(position, duration, thresholds); skip {
		return false, false, nil
	}
	completed, err = UpdateProgressReportingCompletion(ctx, store, profileID, mediaItemID, position, duration, thresholds)
	if err != nil {
		return false, false, err
	}
	return true, completed, store.UpdateProgressHints(ctx, profileID, mediaItemID, hints)
}

// PlaybackReport is a position from a client whose reports carry no order, such
// as a Jellyfin app. The latest to arrive applies, and the row remembers its
// session, so that another session's late stop gives way to it.
type PlaybackReport struct {
	ProfileID, MediaItemID string
	Position, Duration     float64
	Thresholds             ProgressThresholds
	// Hints name the file and the position inside it for a part of a multipart
	// item. Nil keeps the stored file.
	Hints *VersionHints
	// Session names the play, and its AcceptedAt is when the play started.
	Session PlaybackSample
	// Stop and Paused mark a report that may repeat an old position. It applies
	// while the row still holds this play's position, or no other session has
	// saved since the play started. Reports carry no time of last play, but a
	// play that moved more recently than the other session has saved since, so
	// it owns the row. A paused report also gives way to a change a person made
	// since the play started, which a stop doesn't.
	Stop, Paused bool
}

// PlaybackReportWriter saves a report and reports whether it marked the item
// watched. A stop that gives way to another session still does when it finishes
// the item.
type PlaybackReportWriter interface {
	WritePlaybackReport(ctx context.Context, report PlaybackReport) (completed bool, err error)
}

// SavePlaybackReport writes report and reports whether it marked the item
// watched, as UpdateProgressReportingCompletion does.
func SavePlaybackReport(ctx context.Context, store UserStore, report PlaybackReport) (completed bool, err error) {
	writer, ok := store.(PlaybackReportWriter)
	if !ok {
		return UpdateProgressReportingCompletion(ctx, store, report.ProfileID, report.MediaItemID, report.Position, report.Duration, report.Thresholds)
	}
	return writer.WritePlaybackReport(ctx, report)
}

// PlaybackStopWrite is the final progress, version hints, and history for one
// stop, including episodes covered by the same file. Entry.ID identifies the
// stop. Keep its commit marker until ReplayUntil, after retries can no longer
// reach the writer.
type PlaybackStopWrite struct {
	Entry           WatchHistoryEntry
	ReplayUntil     time.Time
	PositionSeconds float64
	Thresholds      ProgressThresholds
	Hints           VersionHints
	SpannedTargets  []MarkWatchedTarget
	SpannedHistory  []WatchHistoryEntry
	// Expiry is nil for explicit stops. An expiry with no reported sample
	// (sequence zero) records history only: start may have read a resume
	// position before another device finished the item.
	Expiry *PlaybackSample
	// Stop names an explicit stop's session and when it last played before the
	// stop. When another playback session has saved since, that session keeps
	// the resume point; this stop still records history and completion. Nil
	// orders the stop by its arrival.
	Stop *PlaybackSample
}

// Order returns the sample that orders the stop's position against other
// writes, and whether it belongs to an explicit stop. A nil sample always
// applies.
func (w PlaybackStopWrite) Order() (sample *PlaybackSample, explicit bool) {
	if w.Expiry != nil {
		return w.Expiry, false
	}
	if w.Stop != nil && !w.Stop.AcceptedAt.IsZero() {
		return w.Stop, true
	}
	return nil, false
}

type PlaybackStopWriter interface {
	CommitPlaybackStop(context.Context, PlaybackStopWrite) (spanned []WatchHistoryEntry, alreadyRecorded bool, err error)
}

func CommitPlaybackStop(ctx context.Context, store UserStore, stop PlaybackStopWrite) ([]WatchHistoryEntry, bool, error) {
	writer, ok := store.(PlaybackStopWriter)
	if !ok {
		return nil, false, errors.New("user store must commit playback stops atomically")
	}
	return writer.CommitPlaybackStop(ctx, stop)
}

type HistoryVisibilityStore interface {
	VisibleHistoryTimestamps(ctx context.Context, profileID string, mediaItemIDs []string, at time.Time) (map[string]string, error)
}

// ErrHistoryEntryExists reports that a history entry with the given ID is
// already stored. Random IDs never collide; a caller that derives the ID from
// a play uses it to record that play once. A completed entry repeating an ID
// stored incomplete is not refused: it marks the stored entry completed.
var ErrHistoryEntryExists = errors.New("watch history entry already exists")

type VisibleHistoryAdder interface {
	AddVisibleHistory(ctx context.Context, entry WatchHistoryEntry) (WatchHistoryEntry, error)
}

func AddVisibleHistory(ctx context.Context, store UserStore, entry WatchHistoryEntry) (WatchHistoryEntry, error) {
	if adder, ok := store.(VisibleHistoryAdder); ok {
		return adder.AddVisibleHistory(ctx, entry)
	}
	entryTimes, err := VisibleHistoryTimestamps(ctx, store, entry.ProfileID, []string{entry.MediaItemID}, parseHistoryTimestamp(entry.WatchedAt))
	if err != nil {
		return entry, err
	}
	if entryTime := entryTimes[entry.MediaItemID]; entryTime != "" {
		entry.WatchedAt = entryTime
	}
	if err := store.AddHistory(ctx, entry); err != nil {
		return entry, err
	}
	return entry, nil
}

// UpdateProgressReportingCompletion writes one playback sample through
// UpdateProgress and reports whether that write marked the item watched.
// Only a sample past the watched threshold can, so the prior row is read for
// those samples alone. A failed read does not block the write; it reports
// completion, so the caller errs toward treating the sample as a change.
func UpdateProgressReportingCompletion(ctx context.Context, store UserStore, profileID, mediaItemID string, position, duration float64, thresholds ProgressThresholds) (completed bool, err error) {
	if _, pastThreshold, skip := ResolveProgressState(position, duration, thresholds); skip || !pastThreshold {
		return false, store.UpdateProgress(ctx, profileID, mediaItemID, position, duration, thresholds)
	}
	prior, err := store.GetProgress(ctx, profileID, mediaItemID)
	wasCompleted := err == nil && prior != nil && prior.Completed
	if err := store.UpdateProgress(ctx, profileID, mediaItemID, position, duration, thresholds); err != nil {
		return false, err
	}
	return !wasCompleted, nil
}

// MarkWatchedTarget is one leaf item to mark watched, carrying the duration
// that belongs on its progress row.
type MarkWatchedTarget struct {
	MediaItemID     string
	DurationSeconds float64
	// EventAt preserves an explicitly supplied progress date while the write
	// timestamp advances independently. Nil retains normal manual-mark timing.
	EventAt *time.Time
	// RecordRewatch marks a completed target that has a resume position again,
	// recording its play; otherwise a completed target is left as it is.
	RecordRewatch bool
}

// WatchedBatchWriter is an optional store capability: mark every target
// watched and insert its history row in a single transaction, so a canceled
// request leaves nothing marked instead of a partial subset. Marking a large
// series is the motivating case — the per-target fallback below commits each
// episode independently, so losing the request mid-loop strands the series
// half-watched.
//
// Implementations preserve per-target duration on the progress
// row; already-completed visible targets produce no history or returned entry.
// The completed-state check and writes are atomic. Both respect the
// hidden-history watermark the single-row MarkWatched/AddVisibleHistory paths
// apply. The returned entries carry the resolved (possibly watermark-adjusted)
// WatchedAt, in the order given.
type WatchedBatchWriter interface {
	MarkWatchedBatch(ctx context.Context, profileID string, targets []MarkWatchedTarget, entries []WatchHistoryEntry) ([]WatchHistoryEntry, error)
}

// MarkWatchedBatch marks every target watched and records its history entry,
// atomically where the store supports it. targets and entries are parallel:
// entries[i] is the history row for targets[i].
func MarkWatchedBatch(ctx context.Context, store UserStore, profileID string, targets []MarkWatchedTarget, entries []WatchHistoryEntry) ([]WatchHistoryEntry, error) {
	if len(targets) == 0 {
		return nil, nil
	}
	if writer, ok := store.(WatchedBatchWriter); ok {
		return writer.MarkWatchedBatch(ctx, profileID, targets, entries)
	}
	for _, target := range targets {
		if target.EventAt != nil {
			return nil, fmt.Errorf("explicit dated marks require transactional batch support")
		}
	}
	written := make([]WatchHistoryEntry, 0, len(entries))
	for i, target := range targets {
		if err := store.MarkWatched(ctx, profileID, target.MediaItemID, target.DurationSeconds); err != nil {
			return written, err
		}
		if i >= len(entries) {
			continue
		}
		entry, err := AddVisibleHistory(ctx, store, entries[i])
		if err != nil {
			return written, err
		}
		written = append(written, entry)
	}
	return written, nil
}

// ImportedWatch is a completed watch a provider reported.
type ImportedWatch struct {
	MediaItemID string
	WatchedAt   time.Time
}

// ImportedWatchState reports which writes of an ImportedWatch would change
// nothing.
type ImportedWatchState struct {
	// ProgressSettled means SetProgressIfNewer would not write: the item's
	// progress is as new or newer, or its removal hides the watch.
	ProgressSettled bool
	// HistorySettled means AddHistoryIfMissing would not write: the play is
	// recorded, or its removal hides it.
	HistorySettled bool
}

// ImportedWatchChecker is an optional store capability: compare many imported
// watches with the stored state in one read. A provider returns the same
// history on every sync, and writing each watch again to learn that it is
// already stored costs several statements per watch.
type ImportedWatchChecker interface {
	CheckImportedWatches(ctx context.Context, profileID string, watches []ImportedWatch) ([]ImportedWatchState, error)
}

// CheckImportedWatches returns each watch's state, by index. A store without
// the capability settles none, so the caller writes every watch.
func CheckImportedWatches(ctx context.Context, store UserStore, profileID string, watches []ImportedWatch) ([]ImportedWatchState, error) {
	checker, ok := store.(ImportedWatchChecker)
	if !ok || len(watches) == 0 {
		return make([]ImportedWatchState, len(watches)), nil
	}
	return checker.CheckImportedWatches(ctx, profileID, watches)
}

func VisibleHistoryTimestamps(ctx context.Context, store UserStore, profileID string, mediaItemIDs []string, at time.Time) (map[string]string, error) {
	mediaItemIDs = compactHistoryMediaItemIDs(mediaItemIDs)
	result := make(map[string]string, len(mediaItemIDs))
	if len(mediaItemIDs) == 0 {
		return result, nil
	}
	if visibilityStore, ok := store.(HistoryVisibilityStore); ok {
		return visibilityStore.VisibleHistoryTimestamps(ctx, profileID, mediaItemIDs, at)
	}
	timestamp := at.UTC().Format(time.RFC3339)
	if at.IsZero() {
		timestamp = time.Now().UTC().Format(time.RFC3339)
	}
	for _, mediaItemID := range mediaItemIDs {
		result[mediaItemID] = timestamp
	}
	return result, nil
}

func parseHistoryTimestamp(value string) time.Time {
	if value == "" {
		return time.Time{}
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}
	}
	return parsed
}

// SeriesWatchCounts is the aggregate episode watch state for one series or
// season, as computed by SeriesEpisodeRollupStore.
type SeriesWatchCounts struct {
	TotalEpisodes   int
	WatchedCount    int
	InProgressCount int
}

// ProgressRatio is how far a profile is into the series, the value the
// catalog's progress sort (seriesProgressJoin) orders a series by: watched
// episodes over available ones. An episode part way through counts as started
// but not as watched, so the ratio can be 0. ok is false when the profile has
// started no available episode or watched them all, as a movie without a
// resume point has no progress.
func (c SeriesWatchCounts) ProgressRatio() (ratio float64, ok bool) {
	if c.WatchedCount+c.InProgressCount == 0 || c.WatchedCount >= c.TotalEpisodes {
		return 0, false
	}
	return float64(c.WatchedCount) / float64(c.TotalEpisodes), true
}

// EpisodeCondition renders a further SQL condition on the episode whose content
// ID is the SQL expression episodeExpr. bind records a value and returns its
// placeholder position. The catalog owns which episodes a viewer sees, so it
// builds the condition (catalog.EpisodeCeilingCondition); nil means none.
type EpisodeCondition func(episodeExpr string, bind func(any) int) string

// SeriesEpisodeRollupStore is an optional store capability: compute the
// per-series or per-season episode watch-state rollup (total / watched /
// in-progress episode counts) in SQL instead of materializing every episode
// and batching per-episode progress lookups through
// ListProgressWithCompletedHistory. Implemented by the Postgres store, where
// episodes and progress live in the same database; SQLite-backed stores fall
// back to the chunked in-memory path. Semantics must match
// ListProgressWithCompletedHistory + catalog.EpisodeRollupUserData: an episode
// counts when it is available (has library membership), is watched when its
// visible progress row is completed or a visible completed history row
// exists, and is in-progress when it is not watched and its visible progress
// row has position_seconds > 0. Parents without available episodes are
// absent from the result.
type SeriesEpisodeRollupStore interface {
	SeriesEpisodeWatchCounts(ctx context.Context, profileID string, seriesIDs []string) (map[string]SeriesWatchCounts, error)
	// SeriesSeasonWatchCounts groups one series' episodes by season number,
	// leaving out those that fail condition.
	SeriesSeasonWatchCounts(ctx context.Context, profileID, seriesID string, condition EpisodeCondition) (map[int]SeriesWatchCounts, error)
	// SeasonEpisodeWatchCounts groups episodes by their season row ID.
	SeasonEpisodeWatchCounts(ctx context.Context, profileID string, seasonIDs []string) (map[string]SeriesWatchCounts, error)
	// SeriesLatestViewedAt returns when the profile last finished an episode
	// of each series (RFC 3339, UTC): its latest visible completed history
	// row or completed progress row, the plays the catalog's date viewed sort
	// counts. Series without one are absent.
	SeriesLatestViewedAt(ctx context.Context, profileID string, seriesIDs []string) (map[string]string, error)
	// SeriesPlayCounts returns how many finished plays the episodes of each
	// series add up to, the number the catalog's plays sort orders by: an
	// episode's visible completed history rows, or one for a visible completed
	// progress row without any. Series without one are absent.
	SeriesPlayCounts(ctx context.Context, profileID string, seriesIDs []string) (map[string]int, error)
}

// HomeDismissalItemReader reads a profile's dismissals of specific items on
// one Home surface, so a caller that needs a series' episodes does not list
// every dismissal of the surface. Implemented by the Postgres store; callers
// fall back to ListHomeDismissals and filter.
type HomeDismissalItemReader interface {
	ListHomeDismissalsForItems(ctx context.Context, profileID, surface string, mediaItemIDs []string) ([]HomeItemDismissal, error)
}

// CompletedHistoryItemMap returns the latest completed-history item row for a
// scoped item query. Lookup failures degrade to an empty map so user-data
// enrichment can keep returning progress rows.
func CompletedHistoryItemMap(ctx context.Context, store ProgressCompletionStore, query CompletedHistoryItemQuery) map[string]CompletedHistoryItem {
	result := map[string]CompletedHistoryItem{}
	if store == nil || query.ProfileID == "" {
		return result
	}
	query.MediaItemIDs = compactHistoryMediaItemIDs(query.MediaItemIDs)
	if len(query.MediaItemIDs) == 0 {
		return result
	}
	items, err := store.ListCompletedHistoryItems(ctx, query)
	if err != nil {
		return result
	}
	for _, item := range items {
		if item.MediaItemID != "" {
			result[item.MediaItemID] = item
		}
	}
	return result
}

// GetProgressWithCompletedHistory returns normal progress overlaid with
// completed history for callers that present a single item's played state.
func GetProgressWithCompletedHistory(ctx context.Context, store UserStore, profileID, mediaItemID string) (*WatchProgress, error) {
	mediaItemID = strings.TrimSpace(mediaItemID)
	if store == nil || profileID == "" || mediaItemID == "" {
		return nil, nil
	}
	progress, err := store.GetProgress(ctx, profileID, mediaItemID)
	if err != nil {
		return nil, err
	}
	if progress != nil && progress.Completed {
		return progress, nil
	}
	completed := CompletedHistoryItemMap(ctx, store, CompletedHistoryItemQuery{
		ProfileID:    profileID,
		MediaItemIDs: []string{mediaItemID},
	})[mediaItemID]
	return WithCompletedHistory(progress, completed, profileID, mediaItemID), nil
}

// WithCompletedHistory overlays one item's latest completed history entry on
// its progress row the way GetProgressWithCompletedHistory presents it. A
// completed row is returned as it is, and a zero entry (no completed watch)
// leaves progress unchanged.
func WithCompletedHistory(progress *WatchProgress, completed CompletedHistoryItem, profileID, mediaItemID string) *WatchProgress {
	if (progress != nil && progress.Completed) || completed.MediaItemID == "" {
		return progress
	}
	if progress == nil {
		return &WatchProgress{
			ProfileID:   profileID,
			MediaItemID: mediaItemID,
			Completed:   true,
			UpdatedAt:   completed.WatchedAt,
		}
	}
	progress.Completed = true
	if timestampAfter(completed.WatchedAt, progress.UpdatedAt) {
		progress.UpdatedAt = completed.WatchedAt
	}
	return progress
}

// ListProgressWithCompletedHistory returns progress for mediaItemIDs with
// completed history folded into the map. History is only queried for IDs that
// are not already completed by a progress row.
func ListProgressWithCompletedHistory(ctx context.Context, store ProgressCompletionStore, profileID string, mediaItemIDs []string) (map[string]WatchProgress, error) {
	mediaItemIDs = compactHistoryMediaItemIDs(mediaItemIDs)
	if store == nil || profileID == "" || len(mediaItemIDs) == 0 {
		return map[string]WatchProgress{}, nil
	}
	progressMap, err := store.ListProgressByMediaItems(ctx, profileID, mediaItemIDs)
	if err != nil {
		return nil, err
	}
	if progressMap == nil {
		progressMap = map[string]WatchProgress{}
	}

	candidates := make([]string, 0, len(mediaItemIDs))
	for _, mediaItemID := range mediaItemIDs {
		if progress, ok := progressMap[mediaItemID]; ok && progress.Completed {
			continue
		}
		candidates = append(candidates, mediaItemID)
	}
	if len(candidates) == 0 {
		return progressMap, nil
	}

	completed := CompletedHistoryItemMap(ctx, store, CompletedHistoryItemQuery{
		ProfileID:    profileID,
		MediaItemIDs: candidates,
	})
	for mediaItemID, completedItem := range completed {
		if progress, ok := progressMap[mediaItemID]; ok {
			progress.Completed = true
			if timestampAfter(completedItem.WatchedAt, progress.UpdatedAt) {
				progress.UpdatedAt = completedItem.WatchedAt
			}
			progressMap[mediaItemID] = progress
			continue
		}
		progressMap[mediaItemID] = WatchProgress{
			ProfileID:   profileID,
			MediaItemID: mediaItemID,
			Completed:   true,
			UpdatedAt:   completedItem.WatchedAt,
		}
	}
	return progressMap, nil
}

func compactHistoryMediaItemIDs(mediaItemIDs []string) []string {
	result := make([]string, 0, len(mediaItemIDs))
	seen := make(map[string]struct{}, len(mediaItemIDs))
	for _, mediaItemID := range mediaItemIDs {
		mediaItemID = strings.TrimSpace(mediaItemID)
		if mediaItemID == "" {
			continue
		}
		if _, ok := seen[mediaItemID]; ok {
			continue
		}
		seen[mediaItemID] = struct{}{}
		result = append(result, mediaItemID)
	}
	return result
}

func timestampAfter(left, right string) bool {
	if left == "" {
		return false
	}
	if right == "" {
		return true
	}
	leftTime, leftErr := time.Parse(time.RFC3339, left)
	rightTime, rightErr := time.Parse(time.RFC3339, right)
	if leftErr == nil && rightErr == nil {
		return leftTime.After(rightTime)
	}
	return left > right
}
