package userdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/settingscontract"
	"github.com/Silo-Server/silo-server/internal/settingsresolve"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// SQLiteUserStore implements userstore.UserStore using a per-user SQLite database.
type SQLiteUserStore struct {
	playbackClock     func(context.Context) (time.Time, error)
	offlineClockFloor *atomic.Pointer[time.Time]
	userID            int
	cleanup           *partyCleanup
	db                *sql.DB
	profileDefaults   settingsresolve.ServerSettings
	// books tells which item keeps an item's place in the lists; see books.go.
	books BookMoves
}

func (s *SQLiteUserStore) WithProfileDefaults(reader settingsresolve.ServerSettings) *SQLiteUserStore {
	s.profileDefaults = reader
	return s
}

// NewSQLiteUserStore wraps an existing *sql.DB as a UserStore.
func NewSQLiteUserStore(db *sql.DB) *SQLiteUserStore {
	return &SQLiteUserStore{db: db, offlineClockFloor: new(atomic.Pointer[time.Time])}
}

// Compile-time interface check.
var _ userstore.UserStore = (*SQLiteUserStore)(nil)
var _ userstore.DeviceRegistry = (*SQLiteUserStore)(nil)
var _ userstore.WatchedBatchWriter = (*SQLiteUserStore)(nil)
var _ userstore.PlaybackStopWriter = (*SQLiteUserStore)(nil)
var _ userstore.SectionOverrideEnumerator = (*SQLiteUserStore)(nil)

// ListAllSectionOverrides exposes the account-wide read capability used by
// scheduled section maintenance.
func (s *SQLiteUserStore) ListAllSectionOverrides(ctx context.Context) ([]userstore.SectionOverride, error) {
	return ListAllSectionOverrides(ctx, s.db)
}

// --- Profiles ---

func (s *SQLiteUserStore) CreateProfile(ctx context.Context, p userstore.Profile) error {
	return s.WithPreferenceSettingsTransaction(ctx, func(tx userstore.PreferenceSettingsWriter) error {
		_, err := userstore.CreateProfileWithSubtitles(ctx, tx, p, nil)
		return err
	})
}

func (s *SQLiteUserStore) GetProfile(_ context.Context, id string) (*userstore.Profile, error) {
	return GetProfile(s.db, id)
}

func (s *SQLiteUserStore) ListProfiles(_ context.Context) ([]userstore.Profile, error) {
	return ListProfiles(s.db)
}

func (s *SQLiteUserStore) UpdateProfile(_ context.Context, id string, u userstore.UpdateProfileInput) error {
	return UpdateProfile(s.db, id, u)
}

func (s *SQLiteUserStore) DeleteProfile(ctx context.Context, id string) ([]string, error) {
	collections, err := deleteProfile(ctx, s.db, id, s.cleanup != nil)
	if err == nil && s.cleanup != nil {
		// The profile handler may still hold a PostgreSQL avatar lock.
		s.cleanup.schedule(s.userID)
	}
	return collections, err
}

// --- Progress ---

func (s *SQLiteUserStore) UpdateProgress(ctx context.Context, profileID, mediaItemID string, position, duration float64, thresholds userstore.ProgressThresholds) error {
	return s.SetProgress(ctx, profileID, mediaItemID, position, duration, thresholds)
}

func (s *SQLiteUserStore) SetProgress(ctx context.Context, profileID, mediaItemID string, position, duration float64, thresholds userstore.ProgressThresholds) error {
	if _, _, skip := userstore.ResolveProgressState(position, duration, thresholds); skip {
		return nil
	}
	return s.withPlaybackWrite(ctx, func(tx preferenceSettingsExecutor, at time.Time) error {
		_, err := setPlaybackProgress(tx, profileID, mediaItemID, position, duration, thresholds, playbackOrder{}, nil, at)
		return err
	})
}

// SQLite changes data_version when another connection commits. Compare it on
// the same connection around the remote clock read, taking the writer only for
// the second check and the write. A heartbeat that committed in between must
// precede the timestamp we save, or its replay could undo the explicit write.
func (s *SQLiteUserStore) withPlaybackWrite(ctx context.Context, write func(preferenceSettingsExecutor, time.Time) error) error {
	if s.playbackClock == nil {
		return s.withImmediateSettingsTransaction(ctx, func(tx preferenceSettingsExecutor) error {
			return write(tx, time.Now())
		})
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	// Bound retries even when unrelated writes keep changing this database.
	changed := errors.New("SQLite database changed during playback clock lookup")
	for range 5 {
		var before, after int64
		if err := conn.QueryRowContext(ctx, "PRAGMA data_version").Scan(&before); err != nil {
			return err
		}
		at, err := s.playbackClock(ctx)
		if err != nil {
			return err
		}
		err = withImmediateTransaction(ctx, conn, func(tx preferenceSettingsExecutor) error {
			if err := tx.QueryRowContext(ctx, "PRAGMA data_version").Scan(&after); err != nil {
				return err
			}
			if before != after {
				return changed
			}
			return write(tx, at)
		})
		if !errors.Is(err, changed) {
			return err
		}
	}
	return changed
}

// WriteSequencedPlaybackProgress commits the position and file hints together.
// The attempt lives in Postgres, so use the acceptance time on its receipt.
func (s *SQLiteUserStore) WriteSequencedPlaybackProgress(ctx context.Context, sample userstore.PlaybackSample, profileID, mediaItemID string, position, duration float64, thresholds userstore.ProgressThresholds, hints userstore.VersionHints) (bool, bool, error) {
	_, completed, skip := userstore.ResolveProgressState(position, duration, thresholds)
	if skip {
		return false, false, nil
	}
	// Read before opening the write transaction so a competing writer
	// cannot leave us trying to upgrade a stale WAL snapshot.
	var wasCompleted bool
	if completed {
		prior, err := s.GetProgress(ctx, profileID, mediaItemID)
		if err != nil {
			return false, false, err
		}
		wasCompleted = prior != nil && prior.Completed
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, false, err
	}
	defer func() { _ = tx.Rollback() }()
	written, err := setPlaybackProgress(tx, profileID, mediaItemID, position, duration, thresholds, playbackOrder{sample: &sample, late: sample.Paused}, &hints, time.Time{})
	if err != nil || (!written && !completed) {
		return false, false, err
	}
	if !written {
		if changed, err := completePlaybackSample(ctx, tx, profileID, mediaItemID, sample); err != nil || !changed {
			return false, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, false, err
	}
	return true, completed && !wasCompleted, nil
}

func (s *SQLiteUserStore) WritePlaybackReport(ctx context.Context, report userstore.PlaybackReport) (bool, error) {
	_, completed, skip := userstore.ResolveProgressState(report.Position, report.Duration, report.Thresholds)
	if skip {
		return false, nil
	}
	var wasCompleted bool
	if completed {
		prior, err := s.GetProgress(ctx, report.ProfileID, report.MediaItemID)
		if err != nil {
			return false, err
		}
		wasCompleted = prior != nil && prior.Completed
	}
	sample := report.Session
	order := playbackOrder{sample: &sample, stop: (report.Stop || report.Paused) && !sample.AcceptedAt.IsZero(), late: report.Paused && !report.Stop}
	if !order.stop {
		order.always, sample.AcceptedAt = true, time.Time{}
	}
	var written bool
	err := s.withPlaybackWrite(ctx, func(tx preferenceSettingsExecutor, at time.Time) error {
		var err error
		written, err = setPlaybackProgress(tx, report.ProfileID, report.MediaItemID, report.Position, report.Duration, report.Thresholds, order, report.Hints, at)
		if err == nil && !written && completed {
			written, err = completePlaybackSample(ctx, tx, report.ProfileID, report.MediaItemID, sample)
		}
		return err
	})
	return err == nil && written && completed && !wasCompleted, err
}

func (s *SQLiteUserStore) CommitPlaybackStop(ctx context.Context, stop userstore.PlaybackStopWrite) ([]userstore.WatchHistoryEntry, bool, error) {
	var spanned []userstore.WatchHistoryEntry
	var recorded bool
	write := func(tx preferenceSettingsExecutor, at time.Time) error {
		var err error
		spanned, recorded, err = commitPlaybackStop(ctx, tx, stop, at)
		return err
	}
	var err error
	if stop.Expiry != nil && (len(stop.SpannedTargets) == 0 || !stop.Expiry.AcceptedAt.IsZero()) {
		// An expiry already carries its sample time.
		err = s.withImmediateSettingsTransaction(ctx, func(tx preferenceSettingsExecutor) error {
			return write(tx, stop.Expiry.AcceptedAt)
		})
	} else {
		// A replay can succeed even if the attempt clock is unavailable.
		if err := s.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM playback_stop_commits WHERE id = ?)", stop.Entry.ID).Scan(&recorded); err != nil || recorded {
			return nil, recorded, err
		}
		err = s.withPlaybackWrite(ctx, write)
	}
	if err != nil {
		return nil, false, err
	}
	return spanned, recorded, nil
}

func commitPlaybackStop(ctx context.Context, tx preferenceSettingsExecutor, stop userstore.PlaybackStopWrite, writtenAt time.Time) ([]userstore.WatchHistoryEntry, bool, error) {
	entry := stop.Entry
	// Reserve the stop identity independently of its removable history.
	marker, err := tx.ExecContext(ctx, `
		INSERT INTO playback_stop_commits (id, profile_id, expires_at)
		VALUES (?, ?, ?)
		ON CONFLICT (id) DO NOTHING`,
		entry.ID, entry.ProfileID, stop.ReplayUntil.Unix())
	if err != nil {
		return nil, false, err
	}
	if written, err := marker.RowsAffected(); err != nil {
		return nil, false, err
	} else if written == 0 {
		return nil, true, nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM playback_stop_commits WHERE expires_at <= ?`, time.Now().Unix()); err != nil {
		return nil, false, err
	}
	if _, err := addVisibleHistory(ctx, tx, entry); errors.Is(err, userstore.ErrHistoryEntryExists) {
		return nil, true, nil
	} else if err != nil {
		return nil, false, err
	}
	if err := commitStopProgress(ctx, tx, stop, writtenAt); err != nil {
		return nil, false, err
	}
	sample, explicit := stop.Order()
	spanned, err := markWatchedBatchTx(ctx, tx, entry.ProfileID, stop.SpannedTargets, stop.SpannedHistory, writtenAt, playbackOrder{sample: sample, stop: explicit, late: !explicit})
	if err != nil {
		return nil, false, err
	}
	return spanned, false, nil
}

func commitStopProgress(ctx context.Context, tx preferenceSettingsExecutor, stop userstore.PlaybackStopWrite, writtenAt time.Time) error {
	sample, explicit := stop.Order()
	if sample != nil && !explicit && sample.Sequence == 0 {
		return nil
	}
	entry := stop.Entry
	written, err := setPlaybackProgress(tx, entry.ProfileID, entry.MediaItemID, stop.PositionSeconds, entry.DurationSeconds, stop.Thresholds, playbackOrder{sample: sample, stop: explicit, late: !explicit}, &stop.Hints, writtenAt)
	if err != nil || written || sample == nil {
		return err
	}
	if _, completed, _ := userstore.ResolveProgressState(stop.PositionSeconds, entry.DurationSeconds, stop.Thresholds); !completed {
		return nil
	}
	_, err = completePlaybackSample(ctx, tx, entry.ProfileID, entry.MediaItemID, *sample)
	return err
}

// Reclassification clears this sample's position, never a later rewatch.
func completePlaybackSample(ctx context.Context, tx preferenceSettingsExecutor, profileID, mediaItemID string, sample userstore.PlaybackSample) (bool, error) {
	result, err := tx.ExecContext(ctx, `UPDATE watch_progress
		SET completed = 1, position_seconds = CASE
			WHEN resume_session_id = ?3 AND resume_at_ns = ?4 THEN 0 ELSE position_seconds END,
			last_file_position_seconds = CASE
			WHEN resume_session_id = ?3 AND resume_at_ns = ?4 THEN NULL ELSE last_file_position_seconds END
		WHERE profile_id = ?1 AND media_item_id = ?2
		  AND (completed = 0 OR (resume_session_id = ?3 AND resume_at_ns = ?4 AND position_seconds > 0))`,
		profileID, mediaItemID, sample.SessionID, resumeOrderNS(sample.AcceptedAt, &sample))
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}

func (s *SQLiteUserStore) UpdateProgressHints(ctx context.Context, profileID, mediaItemID string, hints userstore.VersionHints) error {
	return UpdateProgressHints(ctx, s.db, profileID, mediaItemID, hints)
}

func (s *SQLiteUserStore) ClearProgress(_ context.Context, profileID, mediaItemID string) error {
	return ClearProgress(s.db, profileID, mediaItemID)
}

func (s *SQLiteUserStore) ClearResumePosition(ctx context.Context, profileID, mediaItemID string, at time.Time) (bool, error) {
	var cleared bool
	err := s.withPlaybackWrite(ctx, func(tx preferenceSettingsExecutor, stamp time.Time) error {
		var err error
		cleared, err = clearResumePosition(tx, profileID, mediaItemID, at, stamp)
		return err
	})
	return cleared && err == nil, err
}

func (s *SQLiteUserStore) MarkProgressBatch(_ context.Context, profileID string, mediaItemIDs []string, updatedAt time.Time) error {
	return MarkProgressBatch(s.db, profileID, mediaItemIDs, updatedAt)
}

func (s *SQLiteUserStore) ClearProgressBatch(_ context.Context, profileID string, mediaItemIDs []string, updatedAt time.Time) error {
	return ClearProgressBatch(s.db, profileID, mediaItemIDs, updatedAt)
}

func (s *SQLiteUserStore) GetProgress(_ context.Context, profileID, mediaItemID string) (*userstore.WatchProgress, error) {
	return GetProgress(s.db, profileID, mediaItemID)
}

func (s *SQLiteUserStore) ListProgress(_ context.Context, profileID, status string, limit, offset int) ([]userstore.WatchProgress, error) {
	return ListProgress(s.db, profileID, status, limit, offset)
}

func (s *SQLiteUserStore) ListCompletedProgressSince(_ context.Context, profileID string, since, until time.Time, limit int) ([]userstore.WatchProgress, error) {
	return ListCompletedProgressSince(s.db, profileID, since, until, limit)
}

func (s *SQLiteUserStore) ListProgressItemIDs(ctx context.Context, profileID string) ([]string, error) {
	return ListProgressItemIDs(ctx, s.db, profileID)
}

func (s *SQLiteUserStore) ListProgressPage(_ context.Context, profileID, status string, after *userstore.ProgressKey, limit int) ([]userstore.WatchProgress, error) {
	return ListProgressPage(s.db, profileID, status, after, limit)
}

// ListProgressFiltered cannot push the type/library predicate down: the
// per-user SQLite store has no catalog tables (media_items/episodes/
// media_item_libraries live in the shared Postgres schema). It therefore
// returns the status page unfiltered — a valid coarse superset — and relies on
// the caller's in-memory type check and library-scoped hydration to narrow it.
func (s *SQLiteUserStore) ListProgressFiltered(_ context.Context, profileID, status string, _ []string, _ *int, limit, offset int) ([]userstore.WatchProgress, error) {
	return ListProgress(s.db, profileID, status, limit, offset)
}

func (s *SQLiteUserStore) ListProgressByMediaItems(_ context.Context, profileID string, mediaItemIDs []string) (map[string]userstore.WatchProgress, error) {
	return ListProgressByMediaItems(s.db, profileID, mediaItemIDs)
}

func (s *SQLiteUserStore) ListProgressSince(_ context.Context, profileID, cursor string) ([]userstore.WatchProgress, string, error) {
	c, _ := strconv.ParseInt(cursor, 10, 64) // empty/invalid cursor → 0 (full delta)
	rows, next, err := ListProgressSince(s.db, profileID, c, 0)
	if err != nil {
		return nil, cursor, err
	}
	return rows, strconv.FormatInt(next, 10), nil
}

func (s *SQLiteUserStore) AddHistory(_ context.Context, entry userstore.WatchHistoryEntry) error {
	return AddHistory(s.db, entry)
}

func (s *SQLiteUserStore) AddVisibleHistory(_ context.Context, entry userstore.WatchHistoryEntry) (userstore.WatchHistoryEntry, error) {
	return AddVisibleHistory(s.db, entry)
}

func (s *SQLiteUserStore) AddHistoryIfMissing(_ context.Context, entry userstore.WatchHistoryEntry) (bool, error) {
	return AddHistoryIfMissing(s.db, entry)
}

func (s *SQLiteUserStore) ListHistory(_ context.Context, profileID string, limit, offset int) ([]userstore.WatchHistoryEntry, error) {
	return ListHistory(s.db, profileID, limit, offset)
}

func (s *SQLiteUserStore) ListHistoryPage(_ context.Context, profileID string, after *userstore.HistoryKey, limit int) ([]userstore.WatchHistoryEntry, error) {
	return ListHistoryPage(s.db, profileID, after, limit)
}

func (s *SQLiteUserStore) ListCompletedHistory(_ context.Context, query userstore.CompletedHistoryQuery) ([]userstore.WatchHistoryEntry, error) {
	return ListCompletedHistory(s.db, query)
}

func (s *SQLiteUserStore) ListCompletedHistoryItems(_ context.Context, query userstore.CompletedHistoryItemQuery) ([]userstore.CompletedHistoryItem, error) {
	return ListCompletedHistoryItems(s.db, query)
}

func (s *SQLiteUserStore) VisibleHistoryTimestamps(_ context.Context, profileID string, mediaItemIDs []string, at time.Time) (map[string]string, error) {
	return VisibleHistoryTimestamps(s.db, profileID, mediaItemIDs, at)
}

func (s *SQLiteUserStore) RemoveHistoryItems(ctx context.Context, profileID string, mediaItemIDs []string, removedAt time.Time) error {
	return s.RemoveHistoryWithBookmarks(ctx, profileID, mediaItemIDs, mediaItemIDs, removedAt)
}

func (s *SQLiteUserStore) ClearWatchedState(_ context.Context, profileID string, mediaItemIDs []string, clearedAt time.Time) error {
	return ClearWatchedState(s.db, profileID, mediaItemIDs, clearedAt)
}

func (s *SQLiteUserStore) DeleteHistoryBySource(_ context.Context, profileID string, mediaItemIDs []string, source userstore.WatchHistorySource) error {
	return DeleteHistoryBySource(s.db, profileID, mediaItemIDs, source)
}

func (s *SQLiteUserStore) ListHomeDismissals(_ context.Context, profileID, surface string) ([]userstore.HomeItemDismissal, error) {
	return ListHomeDismissals(s.db, profileID, surface)
}

func (s *SQLiteUserStore) UpsertHomeDismissal(_ context.Context, dismissal userstore.HomeItemDismissal) error {
	return UpsertHomeDismissal(s.db, dismissal)
}

func (s *SQLiteUserStore) DeleteHomeDismissal(_ context.Context, profileID, surface, mediaItemID string) error {
	return DeleteHomeDismissal(s.db, profileID, surface, mediaItemID)
}

// --- Not interested ---

func (s *SQLiteUserStore) MarkNotInterested(ctx context.Context, profileID, mediaItemID string) (bool, error) {
	return s.changeOnBook(ctx, mediaItemID, func(tx preferenceSettingsExecutor, stateID string) (bool, error) {
		return MarkNotInterested(tx, profileID, stateID)
	})
}

func (s *SQLiteUserStore) UnmarkNotInterested(ctx context.Context, profileID, mediaItemID string) (bool, error) {
	return s.changeOnBook(ctx, mediaItemID, func(tx preferenceSettingsExecutor, stateID string) (bool, error) {
		return UnmarkNotInterested(tx, profileID, stateID)
	})
}

func (s *SQLiteUserStore) GetNotInterested(ctx context.Context, profileID, mediaItemID string) (*userstore.NotInterestedEntry, error) {
	state, _, err := s.syncBooks(ctx, mediaItemID)
	if err != nil {
		return nil, err
	}
	entry, err := GetNotInterested(s.db, profileID, state.Of(mediaItemID))
	if entry != nil {
		entry.MediaItemID = mediaItemID
	}
	return entry, err
}

func (s *SQLiteUserStore) ListNotInterestedPage(ctx context.Context, profileID string, after *userstore.ListKey, limit int) ([]userstore.NotInterestedEntry, error) {
	if _, _, err := s.syncBooks(ctx); err != nil {
		return nil, err
	}
	return ListNotInterestedPage(s.db, profileID, after, limit)
}

func (s *SQLiteUserStore) ListNotInterestedByMediaItems(ctx context.Context, profileID string, mediaItemIDs []string) (map[string]bool, error) {
	return s.listedOnBooks(ctx, mediaItemIDs, func(stateIDs []string) (map[string]bool, error) {
		return ListNotInterestedByMediaItems(s.db, profileID, stateIDs)
	})
}

// --- Favorites & Watchlist ---

func (s *SQLiteUserStore) AddFavorite(ctx context.Context, profileID, mediaItemID string) (bool, error) {
	return s.changeOnBook(ctx, mediaItemID, func(tx preferenceSettingsExecutor, stateID string) (bool, error) {
		return AddFavorite(tx, profileID, stateID)
	})
}

func (s *SQLiteUserStore) AddFavoriteAt(ctx context.Context, profileID, mediaItemID string, addedAt time.Time) (bool, error) {
	return s.changeOnBook(ctx, mediaItemID, func(tx preferenceSettingsExecutor, stateID string) (bool, error) {
		return AddFavoriteAt(tx, profileID, stateID, addedAt)
	})
}

func (s *SQLiteUserStore) RemoveFavorite(ctx context.Context, profileID, mediaItemID string) (bool, error) {
	return s.changeOnBook(ctx, mediaItemID, func(tx preferenceSettingsExecutor, stateID string) (bool, error) {
		return RemoveFavorite(tx, profileID, stateID)
	})
}

func (s *SQLiteUserStore) ListFavorites(ctx context.Context, profileID string, limit, offset int) ([]userstore.Favorite, error) {
	if _, _, err := s.syncBooks(ctx); err != nil {
		return nil, err
	}
	return ListFavorites(s.db, profileID, limit, offset)
}

func (s *SQLiteUserStore) ListFavoritesPage(ctx context.Context, profileID string, after *userstore.ListKey, limit int) ([]userstore.Favorite, error) {
	if _, _, err := s.syncBooks(ctx); err != nil {
		return nil, err
	}
	return ListFavoritesPage(s.db, profileID, after, limit)
}

func (s *SQLiteUserStore) ListFavoritesByMediaItems(ctx context.Context, profileID string, mediaItemIDs []string) (map[string]bool, error) {
	return s.listedOnBooks(ctx, mediaItemIDs, func(stateIDs []string) (map[string]bool, error) {
		return ListFavoritesByMediaItems(s.db, profileID, stateIDs)
	})
}

func (s *SQLiteUserStore) IsFavorite(ctx context.Context, profileID, mediaItemID string) (bool, error) {
	state, _, err := s.syncBooks(ctx, mediaItemID)
	if err != nil {
		return false, err
	}
	return IsFavorite(s.db, profileID, state.Of(mediaItemID))
}

func (s *SQLiteUserStore) GetFavorite(ctx context.Context, profileID, mediaItemID string) (*userstore.Favorite, error) {
	state, _, err := s.syncBooks(ctx, mediaItemID)
	if err != nil {
		return nil, err
	}
	entry, err := GetFavorite(s.db, profileID, state.Of(mediaItemID))
	if entry != nil {
		entry.MediaItemID = mediaItemID
	}
	return entry, err
}

func (s *SQLiteUserStore) GetWatchlistEntry(ctx context.Context, profileID, mediaItemID string) (*userstore.WatchlistEntry, error) {
	state, _, err := s.syncBooks(ctx, mediaItemID)
	if err != nil {
		return nil, err
	}
	entry, err := GetWatchlistEntry(s.db, profileID, state.Of(mediaItemID))
	if entry != nil {
		entry.MediaItemID = mediaItemID
	}
	return entry, err
}

func (s *SQLiteUserStore) AddToWatchlist(ctx context.Context, profileID, mediaItemID string) (bool, error) {
	return s.changeOnBook(ctx, mediaItemID, func(tx preferenceSettingsExecutor, stateID string) (bool, error) {
		return AddToWatchlist(tx, profileID, stateID)
	})
}

func (s *SQLiteUserStore) AddToWatchlistAt(ctx context.Context, profileID, mediaItemID string, addedAt time.Time) (bool, error) {
	return s.changeOnBook(ctx, mediaItemID, func(tx preferenceSettingsExecutor, stateID string) (bool, error) {
		return AddToWatchlistAt(tx, profileID, stateID, addedAt)
	})
}

func (s *SQLiteUserStore) AddPromotedWatchlistEntry(ctx context.Context, profileID, mediaItemID string, addedAt time.Time, source string) (bool, error) {
	return s.changeOnBook(ctx, mediaItemID, func(tx preferenceSettingsExecutor, stateID string) (bool, error) {
		return addWatchlistEntry(tx, profileID, stateID, addedAt, source)
	})
}

func (s *SQLiteUserStore) RemoveObservedWatchlistEntry(ctx context.Context, profileID, mediaItemID, version string) (bool, error) {
	return s.changeOnBook(ctx, mediaItemID, func(tx preferenceSettingsExecutor, stateID string) (bool, error) {
		result, err := tx.ExecContext(ctx, `DELETE FROM watchlist WHERE profile_id=? AND media_item_id=? AND COALESCE(entry_version,'legacy')=?`, profileID, stateID, version)
		if err != nil {
			return false, err
		}
		rows, err := result.RowsAffected()
		return rows > 0, err
	})
}

func (s *SQLiteUserStore) RemoveFromWatchlist(ctx context.Context, profileID, mediaItemID string) (bool, error) {
	return s.changeOnBook(ctx, mediaItemID, func(tx preferenceSettingsExecutor, stateID string) (bool, error) {
		return RemoveFromWatchlist(tx, profileID, stateID)
	})
}

func (s *SQLiteUserStore) ReplaceWatchlistOrder(_ context.Context, profileID string, orderedMediaItemIDs []string) error {
	return ReplaceWatchlistOrder(s.db, profileID, orderedMediaItemIDs)
}

func (s *SQLiteUserStore) ListWatchlist(ctx context.Context, profileID string, limit, offset int) ([]userstore.WatchlistEntry, error) {
	if _, _, err := s.syncBooks(ctx); err != nil {
		return nil, err
	}
	return ListWatchlist(s.db, profileID, limit, offset)
}

func (s *SQLiteUserStore) ListWatchlistPage(ctx context.Context, profileID string, after *userstore.ListKey, limit int) ([]userstore.WatchlistEntry, error) {
	if _, _, err := s.syncBooks(ctx); err != nil {
		return nil, err
	}
	return ListWatchlistPage(s.db, profileID, after, limit)
}

func (s *SQLiteUserStore) ListWatchlistByMediaItems(ctx context.Context, profileID string, mediaItemIDs []string) (map[string]bool, error) {
	return s.listedOnBooks(ctx, mediaItemIDs, func(stateIDs []string) (map[string]bool, error) {
		return ListWatchlistByMediaItems(s.db, profileID, stateIDs)
	})
}

func (s *SQLiteUserStore) InWatchlist(ctx context.Context, profileID, mediaItemID string) (bool, error) {
	state, _, err := s.syncBooks(ctx, mediaItemID)
	if err != nil {
		return false, err
	}
	return InWatchlist(s.db, profileID, state.Of(mediaItemID))
}

// RemoveWatchedFromWatchlist defaults on for the embedded sqlite backend, which
// does not persist the per-profile preference.
func (s *SQLiteUserStore) RemoveWatchedFromWatchlist(_ context.Context, _ string) (bool, error) {
	return true, nil
}

// --- Collections ---

func (s *SQLiteUserStore) CreateCollection(_ context.Context, input userstore.CreateCollectionInput) (*userstore.Collection, error) {
	return CreateCollection(s.db, input)
}

func (s *SQLiteUserStore) GetCollection(_ context.Context, id string) (*userstore.Collection, error) {
	return GetCollection(s.db, id)
}

func (s *SQLiteUserStore) ListCollections(_ context.Context, profileID string) ([]userstore.Collection, error) {
	return ListCollections(s.db, profileID)
}

func (s *SQLiteUserStore) UpdateCollection(_ context.Context, input userstore.UpdateCollectionInput) error {
	return UpdateCollection(s.db, input)
}

func (s *SQLiteUserStore) DeleteCollection(_ context.Context, id string) error {
	return DeleteCollection(s.db, id)
}

func (s *SQLiteUserStore) AddCollectionItem(ctx context.Context, collectionID, mediaItemID string, position int) error {
	return s.writeOnBooks(ctx, []string{mediaItemID}, func(tx preferenceSettingsExecutor, state userstore.BookState) error {
		return AddCollectionItem(tx, collectionID, state.Of(mediaItemID), position)
	})
}

var _ userstore.CollectionItemsAppender = (*SQLiteUserStore)(nil)

func (s *SQLiteUserStore) AppendCollectionItems(ctx context.Context, collectionID string, mediaItemIDs []string) ([]string, error) {
	var added []string
	err := s.writeOnBooks(ctx, mediaItemIDs, func(exec preferenceSettingsExecutor, state userstore.BookState) error {
		appended, err := AppendCollectionItems(ctx, exec, collectionID, state.All(mediaItemIDs))
		added = state.Named(mediaItemIDs, appended)
		return err
	})
	return added, err
}

func (s *SQLiteUserStore) RemoveCollectionItem(ctx context.Context, collectionID, mediaItemID string) error {
	return s.writeOnBooks(ctx, []string{mediaItemID}, func(tx preferenceSettingsExecutor, state userstore.BookState) error {
		return RemoveCollectionItem(tx, collectionID, state.Of(mediaItemID))
	})
}

func (s *SQLiteUserStore) ListCollectionItems(ctx context.Context, collectionID string) ([]userstore.CollectionItem, error) {
	if _, _, err := s.syncBooks(ctx); err != nil {
		return nil, err
	}
	return ListCollectionItems(s.db, collectionID)
}

// User-collection imports are Postgres-only; SQLite never receives sync writes.
func (s *SQLiteUserStore) ReplaceCollectionItems(_ context.Context, _ string, _ []userstore.CollectionItemReplacement) error {
	return fmt.Errorf("user collection imports are not supported on the SQLite user store")
}

func (s *SQLiteUserStore) ReorderCollectionItems(_ context.Context, _ string, _ []string) error {
	return fmt.Errorf("collection reordering is not supported on the SQLite user store")
}

func (s *SQLiteUserStore) ReorderCollections(_ context.Context, _ string, _ []string) error {
	return fmt.Errorf("collection reordering is not supported on the SQLite user store")
}

func (s *SQLiteUserStore) UpdateCollectionSyncState(_ context.Context, _ userstore.UpdateCollectionSyncStateInput) error {
	return fmt.Errorf("user collection imports are not supported on the SQLite user store")
}

func (s *SQLiteUserStore) ListCollectionGroups(_ context.Context) ([]userstore.CollectionGroup, error) {
	return nil, nil
}

func (s *SQLiteUserStore) EnsureCollectionGroup(_ context.Context, _ string) error {
	return nil
}

func (s *SQLiteUserStore) CreateCollectionGroup(_ context.Context, _, _ string, _ userstore.GroupSortMode) (*userstore.CollectionGroup, error) {
	return nil, fmt.Errorf("collection groups are not supported on the SQLite user store")
}

func (s *SQLiteUserStore) UpdateCollectionGroup(_ context.Context, _ string, _ *string, _ *string, _ *userstore.GroupSortMode) (*userstore.CollectionGroup, error) {
	return nil, fmt.Errorf("collection groups are not supported on the SQLite user store")
}

func (s *SQLiteUserStore) DeleteCollectionGroup(_ context.Context, _ string) error {
	return fmt.Errorf("collection groups are not supported on the SQLite user store")
}

func (s *SQLiteUserStore) ReorderCollectionGroups(_ context.Context, _ []string) error {
	return fmt.Errorf("collection groups are not supported on the SQLite user store")
}

// --- Section Overrides ---

func (s *SQLiteUserStore) ListSectionOverrides(_ context.Context, profileID, scope, libraryID string) ([]userstore.SectionOverride, error) {
	return ListSectionOverrides(s.db, profileID, scope, libraryID)
}

func (s *SQLiteUserStore) SaveSectionOverrides(ctx context.Context, profileID, scope, libraryID string, listed []string, overrides []userstore.SectionOverride) error {
	if listed == nil {
		return SaveSectionOverrides(s.db, profileID, scope, libraryID, overrides)
	}
	return s.saveScopedSectionOverrides(ctx, profileID, scope, libraryID, listed, overrides)
}

func (s *SQLiteUserStore) RenameCollectionRows(ctx context.Context, kind, collectionID, oldTitle, newTitle string, visibleTo func(profileID string) bool) error {
	return RenameCollectionRows(ctx, s.db, kind, collectionID, oldTitle, newTitle, visibleTo)
}

func (s *SQLiteUserStore) ResetSectionOverrides(_ context.Context, profileID, scope, libraryID string) error {
	return ResetSectionOverrides(s.db, profileID, scope, libraryID)
}

// --- Settings & Preferences ---

func (s *SQLiteUserStore) GetSetting(_ context.Context, key string) (string, error) {
	return GetSetting(s.db, key)
}

func (s *SQLiteUserStore) SetSetting(_ context.Context, key, value string) error {
	return SetSetting(s.db, key, value)
}

func (s *SQLiteUserStore) DeleteSetting(_ context.Context, key string) error {
	return DeleteSetting(s.db, key)
}

func (s *SQLiteUserStore) ListSettings(_ context.Context) ([]userstore.SettingEntry, error) {
	return ListSettings(s.db)
}

func (s *SQLiteUserStore) GetDeviceSetting(_ context.Context, profileID, deviceID, key string) (*userstore.DeviceSettingEntry, error) {
	return GetDeviceSetting(s.db, profileID, deviceID, key)
}

func (s *SQLiteUserStore) RegisterDevice(_ context.Context, entry userstore.DeviceEntry) error {
	return RegisterDevice(s.db, entry)
}

func (s *SQLiteUserStore) ListDevices(_ context.Context) ([]userstore.DeviceEntry, error) {
	return ListDevices(s.db)
}

func (s *SQLiteUserStore) DeviceExists(_ context.Context, profileID, deviceID string) (bool, error) {
	return DeviceExists(s.db, profileID, deviceID)
}

func (s *SQLiteUserStore) ForgetDevice(_ context.Context, profileID, deviceID string) error {
	return ForgetDevice(s.db, profileID, deviceID)
}

func (s *SQLiteUserStore) SetDeviceSetting(_ context.Context, entry userstore.DeviceSettingEntry) error {
	return SetDeviceSetting(s.db, entry)
}

func (s *SQLiteUserStore) DeleteDeviceSetting(_ context.Context, profileID, deviceID, key string) error {
	return DeleteDeviceSetting(s.db, profileID, deviceID, key)
}

func (s *SQLiteUserStore) DeleteAllDeviceSettings(_ context.Context, profileID, deviceID string) error {
	return DeleteAllDeviceSettings(s.db, profileID, deviceID)
}

func (s *SQLiteUserStore) DeleteDeviceSettingsByKey(_ context.Context, key string) error {
	return DeleteDeviceSettingsByKey(s.db, key)
}

func (s *SQLiteUserStore) ListDeviceSettings(_ context.Context, key string) ([]userstore.DeviceSettingEntry, error) {
	return ListDeviceSettings(s.db, key)
}

func (s *SQLiteUserStore) ListAllDeviceSettings(_ context.Context) ([]userstore.DeviceSettingEntry, error) {
	return ListAllDeviceSettings(s.db)
}

func (s *SQLiteUserStore) GetJellycompatDisplayPrefs(_ context.Context, prefsID, client string) (string, error) {
	return GetJellycompatDisplayPrefs(s.db, prefsID, client)
}

func (s *SQLiteUserStore) SetJellycompatDisplayPrefs(_ context.Context, prefsID, client, value string) error {
	return SetJellycompatDisplayPrefs(s.db, prefsID, client, value)
}

func (s *SQLiteUserStore) SetSubtitlePreference(_ context.Context, pref userstore.SubtitlePreference) error {
	return SetSubtitlePreference(s.db, pref)
}

func (s *SQLiteUserStore) GetSubtitlePreference(_ context.Context, profileID, seriesID string) (*userstore.SubtitlePreference, error) {
	return GetSubtitlePreference(s.db, profileID, seriesID)
}

func (s *SQLiteUserStore) DeleteSubtitlePreference(_ context.Context, profileID, seriesID string) error {
	return DeleteSubtitlePreference(s.db, profileID, seriesID)
}

func (s *SQLiteUserStore) SetAudioPreference(_ context.Context, pref userstore.AudioPreference) error {
	return SetAudioPreference(s.db, pref)
}

func (s *SQLiteUserStore) GetAudioPreference(_ context.Context, profileID, seriesID string) (*userstore.AudioPreference, error) {
	return GetAudioPreference(s.db, profileID, seriesID)
}

func (s *SQLiteUserStore) DeleteAudioPreference(_ context.Context, profileID, seriesID string) error {
	return DeleteAudioPreference(s.db, profileID, seriesID)
}

func (s *SQLiteUserStore) SetSeriesPlaybackPreference(_ context.Context, pref userstore.SeriesPlaybackPreference) error {
	return SetSeriesPlaybackPreference(s.db, pref)
}

func (s *SQLiteUserStore) GetSeriesPlaybackPreference(_ context.Context, profileID, seriesID string) (*userstore.SeriesPlaybackPreference, error) {
	return GetSeriesPlaybackPreference(s.db, profileID, seriesID)
}

func (s *SQLiteUserStore) DeleteSeriesPlaybackPreference(_ context.Context, profileID, seriesID string) error {
	return DeleteSeriesPlaybackPreference(s.db, profileID, seriesID)
}

func (s *SQLiteUserStore) SetCollectionSortPreference(_ context.Context, pref userstore.CollectionSortPreference) error {
	return SetCollectionSortPreference(s.db, pref)
}

func (s *SQLiteUserStore) GetCollectionSortPreference(_ context.Context, profileID, collectionKind, collectionID string) (*userstore.CollectionSortPreference, error) {
	return GetCollectionSortPreference(s.db, profileID, collectionKind, collectionID)
}

var _ userstore.CollectionSortPreferenceLister = (*SQLiteUserStore)(nil)

func (s *SQLiteUserStore) ListCollectionSortPreferences(ctx context.Context, profileID string) ([]userstore.CollectionSortPreference, error) {
	return ListCollectionSortPreferences(ctx, s.db, profileID)
}

func (s *SQLiteUserStore) ClearCollectionSortPreference(_ context.Context, profileID, collectionKind, collectionID string) error {
	return ClearCollectionSortPreference(s.db, profileID, collectionKind, collectionID)
}

func (s *SQLiteUserStore) GetLibraryPlaybackPreference(_ context.Context, profileID string, libraryID int) (*userstore.LibraryPlaybackPreference, error) {
	return GetLibraryPlaybackPreference(s.db, profileID, libraryID)
}

func (s *SQLiteUserStore) ListLibraryPlaybackPreferences(_ context.Context, profileID string) ([]userstore.LibraryPlaybackPreference, error) {
	return ListLibraryPlaybackPreferences(s.db, profileID)
}

func (s *SQLiteUserStore) UpsertLibraryPlaybackPreference(_ context.Context, pref userstore.LibraryPlaybackPreference) error {
	return UpsertLibraryPlaybackPreference(s.db, pref)
}

func (s *SQLiteUserStore) DeleteLibraryPlaybackPreference(_ context.Context, profileID string, libraryID int) error {
	return DeleteLibraryPlaybackPreference(s.db, profileID, libraryID)
}

// --- Onboarding ---

func (s *SQLiteUserStore) GetOnboardingState(_ context.Context, profileID, tourID string) (*userstore.OnboardingState, error) {
	return GetOnboardingState(s.db, profileID, tourID)
}

func (s *SQLiteUserStore) UpsertOnboardingState(_ context.Context, state userstore.OnboardingState) error {
	return UpsertOnboardingState(s.db, state)
}

// --- Canonical typed setting values ---

func (s *SQLiteUserStore) GetSettingValue(_ context.Context, id userstore.SettingIdentity) (*userstore.SettingValue, error) {
	return GetSettingValue(s.db, id)
}

func (s *SQLiteUserStore) ListSettingValuesForResolution(_ context.Context, query userstore.SettingResolutionQuery) ([]userstore.SettingValue, error) {
	return ListSettingValuesForResolution(s.db, query)
}

func (s *SQLiteUserStore) ListAllSettingValues(_ context.Context) ([]userstore.SettingValue, error) {
	return ListAllSettingValues(s.db)
}

func (s *SQLiteUserStore) ListSettingValuesByScope(_ context.Context, profileID string, scope settingscontract.Scope, keys []string) ([]userstore.SettingValue, error) {
	return ListSettingValuesByScope(s.db, profileID, scope, keys)
}

func (s *SQLiteUserStore) UpsertSettingValue(_ context.Context, id userstore.SettingIdentity, value json.RawMessage) (*userstore.SettingValue, error) {
	return UpsertSettingValue(s.db, id, value)
}

func (s *SQLiteUserStore) CompareAndSetSettingValue(ctx context.Context, id userstore.SettingIdentity, value json.RawMessage, expectedRevision int64) (*userstore.SettingValue, error) {
	return CompareAndSetSettingValue(ctx, s.db, id, value, expectedRevision)
}

func (s *SQLiteUserStore) DeleteSettingValue(_ context.Context, id userstore.SettingIdentity) (bool, error) {
	return DeleteSettingValue(s.db, id)
}

func (s *SQLiteUserStore) DeleteSettingValuesForProfile(_ context.Context, profileID string) (int64, error) {
	return DeleteSettingValuesForProfile(s.db, profileID)
}

func (s *SQLiteUserStore) DeleteSettingValuesForDevice(_ context.Context, profileID, deviceID string) (int64, error) {
	return DeleteSettingValuesForDevice(s.db, profileID, deviceID)
}

func (s *SQLiteUserStore) DeleteSettingValuesForLibrary(_ context.Context, libraryID int) (int64, error) {
	return DeleteSettingValuesForLibrary(s.db, libraryID)
}

func (s *SQLiteUserStore) DeleteSettingValuesForSeries(_ context.Context, seriesID string) (int64, error) {
	return DeleteSettingValuesForSeries(s.db, seriesID)
}

func (s *SQLiteUserStore) GetSettingMutation(_ context.Context, mutationID string) (*userstore.SettingMutationRecord, error) {
	return GetSettingMutation(s.db, mutationID)
}

func (s *SQLiteUserStore) PutSettingMutation(_ context.Context, record userstore.SettingMutationRecord) (userstore.SettingMutationRecord, bool, error) {
	return PutSettingMutation(s.db, record)
}

func (s *SQLiteUserStore) DeleteExpiredSettingMutations(_ context.Context, before time.Time) (int64, error) {
	return DeleteExpiredSettingMutations(s.db, before)
}

func (s *SQLiteUserStore) ListAdminSettingValuesPage(ctx context.Context, filter userstore.AdminSettingValueFilter, after userstore.SettingIdentity, limit int) ([]userstore.SettingValue, bool, error) {
	return listAdminSettingValuesPage(ctx, s.db, filter, after, limit)
}
