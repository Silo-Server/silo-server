package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/tonemap"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/worker"
)

type finishHistoryReplica struct {
	mgr     *playback.SessionManager
	handler *PlaybackHandler
}

// newFinishHistoryReplica builds one API replica's playback handler over the
// user store and admin log every replica shares.
func newFinishHistoryReplica(store userstore.UserStore, admin PlaybackAdminStore, file *models.MediaFile) finishHistoryReplica {
	mgr := playback.NewSessionManager(0, 0)
	handler := newKeyedPlaybackHandler(mgr, testPlaybackFileResolver{file: file})
	handler.StoreProvider = testUserStoreProvider{store: store}
	handler.AdminStore = admin
	return finishHistoryReplica{mgr: mgr, handler: handler}
}

// holdCopy registers this replica's copy of a session at the position the
// reports that reached this replica left it at.
func (r finishHistoryReplica) holdCopy(t *testing.T, session playback.Session, position float64) *playback.Session {
	t.Helper()
	r.mgr.RegisterReconstructed(&session)
	if err := r.mgr.UpdateProgress(session.ID, position, false); err != nil {
		t.Fatalf("UpdateProgress: %v", err)
	}
	held, err := r.mgr.GetSession(session.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	return held
}

// expire finalizes this replica's copy the way idle cleanup does.
func (r finishHistoryReplica) expire(session *playback.Session) {
	r.handler.finalizeSessionStopWithResult(context.Background(), session, false, "", "")
}

func compatFinishSession() playback.Session {
	return playback.Session{
		ID:               "compat-upstream-1",
		UserID:           1,
		ProfileID:        "profile-1",
		MediaFileID:      42,
		IsJellyfinCompat: true,
		StartedAt:        time.Now().Add(-time.Hour),
	}
}

func finishHistoryFile() *models.MediaFile {
	return &models.MediaFile{ID: 42, ContentID: "movie-1", Duration: 3600}
}

func listFinishHistory(t *testing.T, store userstore.UserStore) []userstore.WatchHistoryEntry {
	t.Helper()
	history, err := store.ListHistory(context.Background(), "profile-1", 100, 0)
	if err != nil {
		t.Fatalf("ListHistory: %v", err)
	}
	return history
}

func assertOneCompletedPlay(t *testing.T, store userstore.UserStore) {
	t.Helper()
	history := listFinishHistory(t, store)
	if len(history) != 1 {
		t.Fatalf("watch history rows = %d, want 1", len(history))
	}
	if got := history[0]; got.MediaItemID != "movie-1" || !got.Completed || got.Source != userstore.WatchHistorySourcePlayback {
		t.Fatalf("watch history = %+v, want a completed playback row for movie-1", got)
	}
}

// reportWatched writes the progress a Jellyfin client's final report leaves:
// the play is watched and its resume point cleared.
func reportWatched(t *testing.T, store userstore.UserStore) {
	t.Helper()
	if err := store.UpdateProgress(context.Background(), "profile-1", "movie-1", 3500, 3600, userstore.ProgressThresholds{}); err != nil {
		t.Fatalf("UpdateProgress: %v", err)
	}
}

// assertStillWatched checks the finished play's progress: watched, with the
// resume point cleared rather than moved back to a stale copy's position.
func assertStillWatched(t *testing.T, store userstore.UserStore) {
	t.Helper()
	progress, err := store.GetProgress(context.Background(), "profile-1", "movie-1")
	if err != nil || progress == nil {
		t.Fatalf("GetProgress: %v, %v", progress, err)
	}
	if !progress.Completed || progress.PositionSeconds != 0 {
		t.Fatalf("progress = completed %v at %v, want completed at 0", progress.Completed, progress.PositionSeconds)
	}
}

// TestFinishedJellyfinPlayIsRecordedOnce covers issue #1738: a Jellyfin play
// finished through FinishSession gains one watch-history row and an admin
// row. A retried finish adds nothing, and neither does another replica
// expiring its older copy of the same session, which must not move the
// resume point back either.
func TestFinishedJellyfinPlayIsRecordedOnce(t *testing.T) {
	store := newPlaybackTestStore(t)
	admin := &recordingPlaybackAdminStore{}
	stopped := newFinishHistoryReplica(store, admin, finishHistoryFile())
	stale := newFinishHistoryReplica(store, admin, finishHistoryFile())
	session := compatFinishSession()
	stopped.holdCopy(t, session, 3500)
	staleCopy := stale.holdCopy(t, session, 1800)
	reportWatched(t, store)

	if err := stopped.mgr.FinishSession(context.Background(), session.ID); err != nil {
		t.Fatalf("FinishSession: %v", err)
	}
	if err := stopped.mgr.FinishSession(context.Background(), session.ID); !errors.Is(err, playback.ErrSessionNotFound) {
		t.Fatalf("retried FinishSession: err = %v, want ErrSessionNotFound", err)
	}
	stale.expire(staleCopy)

	assertOneCompletedPlay(t, store)
	assertStillWatched(t, store)
	if len(admin.history) == 0 || admin.history[0].EndPositionSeconds != 3500 || !admin.history[0].Completed {
		t.Fatalf("admin history = %+v, want the finished play first, at 3500 and completed", admin.history)
	}
}

// TestStaleJellyfinCopyCannotBlockThePlay covers a copy that expires first
// but could not record the play itself: one that never received a progress
// report, and one whose reports stopped below the minimum resume threshold.
// The copy that saw the play still records it.
func TestStaleJellyfinCopyCannotBlockThePlay(t *testing.T) {
	for _, tc := range []struct {
		name          string
		stalePosition float64
	}{
		{name: "no position", stalePosition: 0},
		{name: "below minimum resume", stalePosition: 60},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newPlaybackTestStore(t)
			admin := &recordingPlaybackAdminStore{}
			stale := newFinishHistoryReplica(store, admin, finishHistoryFile())
			live := newFinishHistoryReplica(store, admin, finishHistoryFile())
			session := compatFinishSession()
			staleCopy := stale.holdCopy(t, session, tc.stalePosition)
			liveCopy := live.holdCopy(t, session, 3500)

			stale.expire(staleCopy)
			live.expire(liveCopy)

			assertOneCompletedPlay(t, store)
		})
	}
}

// TestFurtherJellyfinCopyCompletesThePlay covers copies that expire out of
// order: an older copy past the minimum resume threshold records the play
// incomplete, and the copy that saw it finish completes the same row.
func TestFurtherJellyfinCopyCompletesThePlay(t *testing.T) {
	store := newPlaybackTestStore(t)
	admin := &recordingPlaybackAdminStore{}
	older := newFinishHistoryReplica(store, admin, finishHistoryFile())
	further := newFinishHistoryReplica(store, admin, finishHistoryFile())
	session := compatFinishSession()
	olderCopy := older.holdCopy(t, session, 1800)
	furtherCopy := further.holdCopy(t, session, 3500)

	older.expire(olderCopy)
	if history := listFinishHistory(t, store); len(history) != 1 || history[0].Completed {
		t.Fatalf("history after the older copy = %+v, want one incomplete row", history)
	}
	further.expire(furtherCopy)

	assertOneCompletedPlay(t, store)
}

// failingHistoryStore fails the first history insert, as a dropped database
// connection would.
type failingHistoryStore struct {
	userstore.UserStore
	failures int
}

func (s *failingHistoryStore) AddVisibleHistory(ctx context.Context, entry userstore.WatchHistoryEntry) (userstore.WatchHistoryEntry, error) {
	if s.failures > 0 {
		s.failures--
		return entry, errors.New("connection reset")
	}
	return userstore.AddVisibleHistory(ctx, s.UserStore, entry)
}

// TestFailedJellyfinHistoryWriteIsRecoveredByAnotherCopy covers a stop whose
// watch-history write fails after its admin row is stored: another replica's
// copy of the session still records the play when it expires.
func TestFailedJellyfinHistoryWriteIsRecoveredByAnotherCopy(t *testing.T) {
	sqlite := newPlaybackTestStore(t)
	store := &failingHistoryStore{UserStore: sqlite, failures: 1}
	admin := &recordingPlaybackAdminStore{}
	stopped := newFinishHistoryReplica(store, admin, finishHistoryFile())
	other := newFinishHistoryReplica(store, admin, finishHistoryFile())
	session := compatFinishSession()
	stopped.holdCopy(t, session, 3500)
	otherCopy := other.holdCopy(t, session, 3400)

	if err := stopped.mgr.FinishSession(context.Background(), session.ID); err != nil {
		t.Fatalf("FinishSession: %v", err)
	}
	if got := len(listFinishHistory(t, sqlite)); got != 0 {
		t.Fatalf("watch history rows after the failed write = %d, want 0", got)
	}
	other.expire(otherCopy)

	assertOneCompletedPlay(t, sqlite)
}

// failingHintsStore fails version-hint writes, as a dropped database
// connection after the history insert would.
type failingHintsStore struct{ userstore.UserStore }

func (s failingHintsStore) AddVisibleHistory(ctx context.Context, entry userstore.WatchHistoryEntry) (userstore.WatchHistoryEntry, error) {
	return userstore.AddVisibleHistory(ctx, s.UserStore, entry)
}

func (failingHintsStore) UpdateProgressHints(context.Context, string, string, userstore.VersionHints) error {
	return errors.New("connection reset")
}

// TestRecordedJellyfinPlayRefreshesProfileDespiteFailedHints covers a stop
// whose history row commits and whose hints write then fails: the profile is
// still refreshed for the new play, once, since later copies find the play
// already recorded.
func TestRecordedJellyfinPlayRefreshesProfileDespiteFailedHints(t *testing.T) {
	sqlite := newPlaybackTestStore(t)
	store := failingHintsStore{sqlite}
	admin := &recordingPlaybackAdminStore{}
	stopped := newFinishHistoryReplica(store, admin, finishHistoryFile())
	stale := newFinishHistoryReplica(store, admin, finishHistoryFile())
	notifier := &countingSignalsNotifier{}
	stopped.handler.SetSignalsChangedNotifier(notifier)
	stale.handler.SetSignalsChangedNotifier(notifier)
	session := compatFinishSession()
	stopped.holdCopy(t, session, 3500)
	staleCopy := stale.holdCopy(t, session, 1800)

	if err := stopped.mgr.FinishSession(context.Background(), session.ID); err != nil {
		t.Fatalf("FinishSession: %v", err)
	}
	stale.expire(staleCopy)

	assertOneCompletedPlay(t, sqlite)
	if notifier.calls != 1 {
		t.Fatalf("profile refreshes = %d, want 1", notifier.calls)
	}
}

// TestFinishedSessionWithoutPositionRecordsNothing covers a Jellyfin start
// that failed to route or transcode: it never played, so it is no play.
func TestFinishedSessionWithoutPositionRecordsNothing(t *testing.T) {
	store := newPlaybackTestStore(t)
	admin := &recordingPlaybackAdminStore{}
	replica := newFinishHistoryReplica(store, admin, finishHistoryFile())
	session := compatFinishSession()
	replica.mgr.RegisterReconstructed(&session)

	if err := replica.mgr.FinishSession(context.Background(), session.ID); err != nil {
		t.Fatalf("FinishSession: %v", err)
	}
	if got := len(listFinishHistory(t, store)); len(admin.history) != 0 || got != 0 {
		t.Fatalf("admin rows = %d, watch rows = %d, want none", len(admin.history), got)
	}
}

// TestNativeSessionKeepsHistoryRowPerStop guards the native rule the
// Jellyfin row ID leaves alone: a native session resumed after expiry under
// the same id records each stretch in watch history.
func TestNativeSessionKeepsHistoryRowPerStop(t *testing.T) {
	file := finishHistoryFile()
	store := newPlaybackTestStore(t)
	replica := newFinishHistoryReplica(store, &recordingPlaybackAdminStore{}, file)
	session := &playback.Session{
		ID: "native-1", UserID: 1, ProfileID: "profile-1", MediaFileID: file.ID,
		Position: 1800, StartedAt: time.Now().Add(-time.Hour),
	}

	replica.handler.finalizeSessionStopWithResult(context.Background(), session, false, "", "")
	session.Position = 3500
	replica.handler.finalizeSessionStopWithResult(context.Background(), session, false, "", PlaybackEndStopped)

	if got := len(listFinishHistory(t, store)); got != 2 {
		t.Fatalf("watch history rows = %d, want 2", got)
	}
}

// TestAdminPlaybackWatchTimeDB proves a resumed play counts what was watched,
// not where it ended: the measured watch time survives a later finalization
// of another copy that never saw progress, and the watch summary sums it with
// the capped estimate for a play recorded before measurement existed.
func TestAdminPlaybackWatchTimeDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	suffix := uuid.NewString()
	var account int
	if err = pool.QueryRow(ctx, `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, "watch-time-"+suffix).Scan(&account); err != nil {
		t.Fatal(err)
	}
	// Deleting the account cascades to its playback history.
	defer func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id=$1`, account) }()

	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	started, ended := now.Add(-15*time.Minute), now.Add(-time.Minute)
	store := NewPGPlaybackAdminStore(pool, nil)
	finalize := func(position float64, completed bool, watch playback.WatchTime) {
		t.Helper()
		if err := store.RecordHistory(ctx, AdminPlaybackHistoryEntry{
			SessionID: "resumed-" + suffix, UserID: account, ProfileID: "p-1", PlayMethod: "direct_play",
			StartedAt: started.Format(time.RFC3339Nano), EndedAt: ended.Format(time.RFC3339Nano),
			EndPositionSeconds: position, Completed: completed, Watch: watch,
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Resumed at 1:30:00, watched two minutes; then a copy on another replica
	// that only served media finalizes further along with no measurement. A
	// copy that recorded completion short of that position marks the play
	// completed without moving it back, and an incomplete copy can't clear it.
	finalize(5520, false, playback.WatchTime{Measured: true, StartPosition: 5400, PlayedSeconds: 120, PausedSeconds: 30})
	finalize(5600, false, playback.WatchTime{})
	finalize(5500, true, playback.WatchTime{})
	finalize(5590, false, playback.WatchTime{})
	// A one-minute play recorded before measurement, ending at 100 seconds.
	if _, err = pool.Exec(ctx, `INSERT INTO admin_playback_history(session_id,user_id,profile_id,media_file_id,play_method,started_at,ended_at,watched_seconds)
		VALUES($1,$2,'p-1',0,'direct_play',$3,$4,100)`, "legacy-"+suffix, account, now.Add(-2*time.Hour), now.Add(-2*time.Hour+time.Minute)); err != nil {
		t.Fatal(err)
	}

	var watched, played float64
	var measured, completed bool
	if err = pool.QueryRow(ctx, `SELECT watched_seconds, played_seconds, measured, completed FROM admin_playback_history WHERE session_id=$1`, "resumed-"+suffix).Scan(&watched, &played, &measured, &completed); err != nil {
		t.Fatal(err)
	}
	if watched != 5600 || played != 120 || !measured || !completed {
		t.Fatalf("resumed row = watched %v, played %v, measured %v, completed %v; want 5600, 120, measured, completed", watched, played, measured, completed)
	}
	got, err := (&AdminHandler{pool: pool}).ReadAdminWatchSummary(ctx, AdminWatchSummaryQuery{UserID: account, Days: 7, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if got.Plays != 2 || got.WatchedSeconds != 180 {
		t.Fatalf("summary = %d plays, %v seconds; want 2 plays, 180 seconds (120 measured + 60 capped)", got.Plays, got.WatchedSeconds)
	}

	// A session finalized, rebuilt under the same id and finalized again
	// watched two stretches; a copy that overlaps one of them, or the same
	// copy finalized twice, is not another stretch.
	rebuilt := "rebuilt-" + suffix
	stretch := func(from, to time.Duration, played float64) {
		t.Helper()
		if err := store.RecordHistory(ctx, AdminPlaybackHistoryEntry{
			SessionID: rebuilt, UserID: account, ProfileID: "p-1", PlayMethod: "direct_play",
			StartedAt: started.Format(time.RFC3339Nano), EndedAt: started.Add(to).Format(time.RFC3339Nano),
			EndPositionSeconds: played, Watch: playback.WatchTime{Measured: true, PlayedSeconds: played, Since: started.Add(from), Until: started.Add(to)},
		}); err != nil {
			t.Fatal(err)
		}
	}
	stretch(0, 2*time.Minute, 120)
	stretch(5*time.Minute, 8*time.Minute, 180)
	stretch(5*time.Minute, 8*time.Minute, 180)
	stretch(time.Minute, 7*time.Minute, 200)
	if err = pool.QueryRow(ctx, `SELECT played_seconds FROM admin_playback_history WHERE session_id=$1`, rebuilt).Scan(&played); err != nil {
		t.Fatal(err)
	}
	if played != 300 {
		t.Fatalf("rebuilt session played = %v, want 300 (two stretches of 120 and 180)", played)
	}
}

// TestAdminPlaybackHistoryFactsDB proves the device, client and stream
// decisions are filled once whether or not a finalization advanced the
// counters, the end reason and subtitle follow the latest finalization, and
// the listing windows ended_at inclusive below and exclusive above.
func TestAdminPlaybackHistoryFactsDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	suffix := uuid.NewString()
	var account int
	if err = pool.QueryRow(ctx, `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, "history-facts-"+suffix).Scan(&account); err != nil {
		t.Fatal(err)
	}
	// Deleting the account cascades to its playback history.
	defer func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id=$1`, account) }()

	started := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	store := NewPGPlaybackAdminStore(pool, nil)
	session := "facts-" + suffix
	finalize := func(position float64, ended time.Duration, entry AdminPlaybackHistoryEntry) {
		t.Helper()
		if entry.SessionID == "" {
			entry.SessionID = session
		}
		entry.UserID, entry.ProfileID, entry.PlayMethod = account, "p-1", "direct_play"
		entry.StartedAt, entry.EndedAt = started.Format(time.RFC3339Nano), started.Add(ended).Format(time.RFC3339Nano)
		entry.EndPositionSeconds = position
		if err := store.RecordHistory(ctx, entry); err != nil {
			t.Fatal(err)
		}
	}
	// A copy that knew nothing about the device expires first. A later copy
	// that did not get further still records the facts, and a third, with
	// other values, replaces none of them. A stop after the expiry replaces
	// its reason; an admin terminate and a delayed expiry recorded with
	// earlier ends do not replace the stop.
	finalize(600, 10*time.Minute, AdminPlaybackHistoryEntry{EndReason: PlaybackEndExpired})
	finalize(500, 9*time.Minute, AdminPlaybackHistoryEntry{DeviceID: "tv-1", DevicePlatform: "tvOS", ClientName: "Silo tvOS", ClientVersion: "2.1.0", ClientBuild: "31", VideoDecision: "direct", AudioDecision: "transcode"})
	finalize(700, 12*time.Minute, AdminPlaybackHistoryEntry{DeviceID: "tv-2", DevicePlatform: "iOS", ClientName: "Other", ClientVersion: "9", ClientBuild: "90", VideoDecision: "transcode", AudioDecision: "direct", EndReason: PlaybackEndStopped})
	finalize(700, 11*time.Minute, AdminPlaybackHistoryEntry{EndReason: PlaybackEndTerminated})
	// The same holds when the stop got no further, so ended_at never moved
	// past the expiry.
	stalled := "stalled-" + suffix
	finalize(300, 10*time.Minute, AdminPlaybackHistoryEntry{SessionID: stalled, EndReason: PlaybackEndExpired})
	finalize(300, 12*time.Minute, AdminPlaybackHistoryEntry{SessionID: stalled, EndReason: PlaybackEndStopped})
	finalize(300, 11*time.Minute, AdminPlaybackHistoryEntry{SessionID: stalled, EndReason: PlaybackEndExpired})
	var stalledReason string
	if err = pool.QueryRow(ctx, `SELECT end_reason FROM admin_playback_history WHERE session_id=$1`, stalled).Scan(&stalledReason); err != nil {
		t.Fatal(err)
	}
	if stalledReason != string(PlaybackEndStopped) {
		t.Errorf("stalled play end_reason = %s, want stopped: a delayed earlier expiry must not replace a later stop", stalledReason)
	}
	// The subtitle is the latest finalization's too, whatever order they
	// land in, and never moves ended_at. A play shows A, switches to B and
	// back to A; its three finalizations get no further and land first,
	// last, then second.
	subA := &playback.SessionSubtitle{TrackID: "file:7:subtitle:0", Source: "embedded", Delivery: "sidecar"}
	subB := &playback.SessionSubtitle{TrackID: "file:7:subtitle:1", Source: "embedded", Delivery: "sidecar"}
	switched, turnedOff := "switched-"+suffix, "off-"+suffix
	finalize(300, 10*time.Minute, AdminPlaybackHistoryEntry{SessionID: switched, Subtitle: subA})
	finalize(300, 12*time.Minute, AdminPlaybackHistoryEntry{SessionID: switched, Subtitle: subA})
	finalize(300, 11*time.Minute, AdminPlaybackHistoryEntry{SessionID: switched, Subtitle: subB})
	// A later finalization that only turned the subtitle off records that,
	// and leaves the end where the play stopped advancing.
	finalize(300, 10*time.Minute, AdminPlaybackHistoryEntry{SessionID: turnedOff, Subtitle: subA})
	finalize(300, 12*time.Minute, AdminPlaybackHistoryEntry{SessionID: turnedOff})
	// A row recorded before the subtitle had its own order keeps its
	// subtitle against an earlier finalization and takes a later one's.
	recordedEarlier, recordedLater := "before-order-"+suffix, "before-order-later-"+suffix
	for _, id := range []string{recordedEarlier, recordedLater} {
		if _, err = pool.Exec(ctx, `INSERT INTO admin_playback_history(session_id,user_id,profile_id,media_file_id,play_method,started_at,ended_at,watched_seconds,subtitle)
			VALUES($1,$2,'p-1',0,'direct_play',$3,$4,300,$5)`, id, account, started, started.Add(10*time.Minute), subB); err != nil {
			t.Fatal(err)
		}
	}
	finalize(300, 9*time.Minute, AdminPlaybackHistoryEntry{SessionID: recordedEarlier, Subtitle: subA})
	finalize(300, 11*time.Minute, AdminPlaybackHistoryEntry{SessionID: recordedLater, Subtitle: subA})
	for id, want := range map[string]*playback.SessionSubtitle{switched: subA, turnedOff: nil, recordedEarlier: subB, recordedLater: subA} {
		var got *playback.SessionSubtitle
		var ended time.Time
		if err = pool.QueryRow(ctx, `SELECT subtitle, ended_at FROM admin_playback_history WHERE session_id=$1`, id).Scan(&got, &ended); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) || !ended.Equal(started.Add(10*time.Minute)) {
			t.Errorf("%s: subtitle %+v ended %v; want %+v ended at 10m, the last advancing finalization", id, got, ended, want)
		}
	}
	// A play recorded before any of these facts existed.
	legacy := "legacy-" + suffix
	if _, err = pool.Exec(ctx, `INSERT INTO admin_playback_history(session_id,user_id,profile_id,media_file_id,play_method,started_at,ended_at,watched_seconds)
		VALUES($1,$2,'p-1',0,'direct_play',$3,$4,100)`, legacy, account, started, started.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	// An expiring stale copy reads the recorded end to stay out of it.
	for id, want := range map[string]PlaybackEndReason{stalled: PlaybackEndStopped, legacy: "", "missing-" + suffix: ""} {
		if got, err := store.HistoryEndReason(ctx, id); err != nil || got != want {
			t.Errorf("HistoryEndReason(%s) = %q, %v; want %q", id, got, err, want)
		}
	}

	admin := &AdminHandler{pool: pool}
	list := func(after, before time.Time) []AdminPlaybackHistoryRow {
		t.Helper()
		page, err := admin.ListAdminPlaybackHistoryPage(ctx, AdminPlaybackHistoryFilter{UserID: account, EndedAfter: &after, EndedBefore: &before}, nil, 10)
		if err != nil {
			t.Fatal(err)
		}
		return page.Items
	}
	rows := list(started.Add(12*time.Minute), started.Add(time.Hour))
	if len(rows) != 1 || rows[0].SessionID != session {
		t.Fatalf("window [12m, 1h) = %+v, want only the finalized play (ended_after inclusive, ended_before exclusive)", rows)
	}
	got := rows[0]
	text := func(v *string) string {
		if v == nil {
			return "<nil>"
		}
		return *v
	}
	for _, check := range []struct{ field, got, want string }{
		{"device_id", text(got.DeviceID), "tv-1"},
		{"device_platform", text(got.DevicePlatform), "tvOS"},
		{"client_name", text(got.ClientName), "Silo tvOS"},
		{"client_version", text(got.ClientVersion), "2.1.0"},
		{"client_build", text(got.ClientBuild), "31"},
		{"video_decision", text(got.VideoDecision), "direct"},
		{"audio_decision", text(got.AudioDecision), "transcode"},
		{"end_reason", text(got.EndReason), "stopped"},
	} {
		if check.got != check.want {
			t.Errorf("%s = %s, want %s", check.field, check.got, check.want)
		}
	}
	if !got.EndedAt.Equal(started.Add(12*time.Minute)) || got.EndPositionSeconds != 700 {
		t.Errorf("ended_at %v watched %v, want the furthest finalization", got.EndedAt, got.EndPositionSeconds)
	}

	rows = list(started.Add(time.Hour), started.Add(2*time.Hour))
	if len(rows) != 1 || rows[0].SessionID != legacy {
		t.Fatalf("window [1h, 2h) = %+v, want only the legacy play", rows)
	}
	if old := rows[0]; old.DeviceID != nil || old.ClientName != nil || old.VideoDecision != nil || old.EndReason != nil || old.Measured || old.StartPositionSeconds != nil || old.ClientIP != nil {
		t.Errorf("legacy row = %+v, want unknown facts as nil", old)
	}
}

// liveRowAdminStore is the admin log with one shared live row, which a
// replica synced before the play ended somewhere without its copy.
type liveRowAdminStore struct {
	recordingPlaybackAdminStore
	live *playback.Session
}

func (s *liveRowAdminStore) LiveSession(_ context.Context, sessionID string) (*playback.Session, error) {
	if s.live == nil || s.live.ID != sessionID {
		return nil, playback.ErrSessionNotFound
	}
	live := *s.live
	return &live, nil
}

// A session rebuilt from a stream token, whose card carries no client, takes
// back the client its live row kept, never one from another account's row.
func TestReconstructedSessionRestoresItsClient(t *testing.T) {
	for name, tc := range map[string]struct {
		rowOwner               int
		wantClient, wantDevice string
	}{
		"own row":               {rowOwner: 7, wantClient: "Silo Android", wantDevice: "device-1"},
		"another account's row": {rowOwner: 8},
	} {
		t.Run(name, func(t *testing.T) {
			h := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
			h.AdminStore = &liveRowAdminStore{live: &playback.Session{
				ID: "token-session", UserID: tc.rowOwner, ProfileID: "profile",
				ClientName: "Silo Android", DeviceID: "device-1",
			}}
			card := playback.NewDirectRecipeCard("token-session", 7, "profile", 9)

			got := h.tm.ReconstructSession(t.Context(), card.SessionID, 7, card)
			if got == nil {
				t.Fatal("the token's recipe was not reconstructed")
			}
			if got.ClientName != tc.wantClient || got.DeviceID != tc.wantDevice {
				t.Fatalf("client = %q, device = %q, want %q, %q", got.ClientName, got.DeviceID, tc.wantClient, tc.wantDevice)
			}
		})
	}
}

// TestEveryEndRecordsTheAdminLog covers ends that wrote no admin history: an
// abort, a Jellyfin method switch, and a stop that reached a replica without
// the session's copy. Each records one row with its reason; a replaced play
// adds no watch history, since it continues under the session that replaced
// it, and a detached snapshot takes its start and client from the live row.
func TestEveryEndRecordsTheAdminLog(t *testing.T) {
	started := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	live := compatFinishSession()
	live.StartedAt, live.ClientName, live.DeviceID = started, "Jellyfin Web", "browser-1"
	for _, tc := range []struct {
		name        string
		end         func(r finishHistoryReplica, held *playback.Session)
		wantReason  PlaybackEndReason
		wantWatched int
		wantClient  string
	}{{
		name: "abort",
		end: func(r finishHistoryReplica, held *playback.Session) {
			if err := r.handler.abortPlaybackSession(context.Background(), held); err != nil {
				t.Fatal(err)
			}
		},
		wantReason: PlaybackEndAborted,
	}, {
		name: "method switch",
		end: func(r finishHistoryReplica, held *playback.Session) {
			_ = r.mgr.StopSession(held.ID)
			r.mgr.FinishDetached(playback.WithEndReason(context.Background(), playback.EndReasonReplaced), *held)
		},
		wantReason: PlaybackEndReplaced,
	}, {
		name: "stop without the copy",
		end: func(r finishHistoryReplica, held *playback.Session) {
			_ = r.mgr.StopSession(held.ID)
			// The stop's own snapshot: identity and the final position only.
			r.mgr.FinishDetached(context.Background(), playback.Session{
				ID: held.ID, UserID: held.UserID, ProfileID: held.ProfileID,
				MediaFileID: held.MediaFileID, Position: held.Position, IsJellyfinCompat: true,
			})
		},
		wantReason:  PlaybackEndStopped,
		wantWatched: 1,
		wantClient:  "Jellyfin Web",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			store := newPlaybackTestStore(t)
			admin := &liveRowAdminStore{live: &live}
			replica := newFinishHistoryReplica(store, admin, finishHistoryFile())
			held := replica.holdCopy(t, compatFinishSession(), 1800)
			tc.end(replica, held)

			if len(admin.history) != 1 {
				t.Fatalf("admin history = %+v, want one row", admin.history)
			}
			row := admin.history[0]
			if row.EndReason != tc.wantReason || row.EndPositionSeconds != 1800 {
				t.Fatalf("admin row = reason %q at %v, want %q at 1800", row.EndReason, row.EndPositionSeconds, tc.wantReason)
			}
			if tc.wantClient != "" && (row.ClientName != tc.wantClient || row.DeviceID != "browser-1" || row.StartedAt != started.Format(time.RFC3339Nano)) {
				t.Fatalf("admin row = client %q device %q started %s, want the live row's", row.ClientName, row.DeviceID, row.StartedAt)
			}
			if got := len(listFinishHistory(t, store)); got != tc.wantWatched {
				t.Fatalf("watch history rows = %d, want %d", got, tc.wantWatched)
			}
		})
	}
	// A Jellyfin snapshot with no position never saw the play: it records
	// nothing, whatever the reason.
	store := newPlaybackTestStore(t)
	admin := &liveRowAdminStore{}
	replica := newFinishHistoryReplica(store, admin, finishHistoryFile())
	replica.mgr.FinishDetached(playback.WithEndReason(context.Background(), playback.EndReasonReplaced), compatFinishSession())
	if len(admin.history) != 0 {
		t.Fatalf("admin history = %+v, want none for a copy without progress", admin.history)
	}
	held := replica.holdCopy(t, compatFinishSession(), 0)
	if err := replica.handler.abortPlaybackSession(context.Background(), held); err != nil {
		t.Fatal(err)
	}
	if len(admin.history) != 0 {
		t.Fatalf("admin history = %+v, want none for an aborted copy without progress", admin.history)
	}
}

// TestLiveSessionReadsTheSyncedRowDB pins the columns a detached end and a
// rebuilt session read from the shared live row, including a row that never
// recorded a start, and from the start row once no live row is left. The
// subtitle round-trips through both, which is how it outlives a restart.
func TestLiveSessionReadsTheSyncedRowDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	suffix := uuid.NewString()
	var account int
	if err = pool.QueryRow(ctx, `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, "live-row-"+suffix).Scan(&account); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id=$1`, account) }()
	started := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	synced, bare := "synced-"+suffix, "bare-"+suffix
	if _, err = pool.Exec(ctx, `INSERT INTO playback_sessions_sync
		(session_id, user_id, profile_id, media_file_id, requested_media_file_id, play_method, plan_id, started_at, client_ip,
		 client_name, client_version, device_id, device_platform, transcode_audio, target_video_codec,
		 target_resolution, target_audio_codec, target_audio_channels, output_container, output_protocol,
		 target_bitrate_kbps, transcode_hw_accel, tone_map_mode, reporting_node, stream_location,
		 routing_execution, routing_execution_node_id, routing_egress, routing_egress_node_id,
		 position_seconds, compat_origin, adaptation_reasons, subtitle)
		VALUES ($1, $2, 'p-1', 7, 8, 'transcode', 'plan-sync-1', $3, '203.0.113.9', 'Jellyfin Web', '10.9', 'browser-1', 'web', TRUE, 'h264',
			'1080p', 'aac', 2, 'fmp4', 'hls', 8000, 'vaapi', 'hardware', 'api-1', 'remote',
			'remote_transcode', 11, 'proxy', 12,
			1800, TRUE, ARRAY['video_codec_unsupported','subtitle_burn_in'],
			'{"track_id":"file:7:subtitle:1","codec":"hdmv_pgs_subtitle","source":"embedded","delivery":"burn_in","forced":true,"hearing_impaired":false}')`,
		synced, account, started); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO playback_sessions_sync (session_id, user_id) VALUES ($1, $2)`, bare, account); err != nil {
		t.Fatal(err)
	}
	store := NewPGPlaybackAdminStore(pool, nil)
	live, err := store.LiveSession(ctx, synced)
	if err != nil {
		t.Fatal(err)
	}
	want := playback.Session{ID: synced, UserID: account, ProfileID: "p-1", MediaFileID: 7, RequestedMediaFileID: 8,
		PlayMethod: playback.PlayTranscode, PlanID: "plan-sync-1", StartedAt: started, ClientIP: "203.0.113.9", ClientName: "Jellyfin Web",
		ClientVersion: "10.9", DeviceID: "browser-1", DevicePlatform: "web", TranscodeAudio: true,
		TargetVideoCodec: "h264", TargetResolution: "1080p", TargetAudioCodec: "aac", TargetAudioChannels: 2,
		OutputContainer: "fmp4", OutputProtocol: "hls", TargetBitrateKbps: 8000, TranscodeHWAccel: "vaapi",
		ToneMapMode: "hardware", ReportingNode: "api-1", StreamLocation: "remote",
		RoutingExecution: "remote_transcode", RoutingExecutionNodeID: 11, RoutingEgress: "proxy", RoutingEgressNodeID: 12,
		Position: 1800, IsJellyfinCompat: true,
		AdaptationReasons: []string{"video_codec_unsupported", "subtitle_burn_in"},
		Subtitle:          &playback.SessionSubtitle{TrackID: "file:7:subtitle:1", Codec: "hdmv_pgs_subtitle", Source: "embedded", Delivery: "burn_in", Forced: true}}
	if live.StartedAt.Equal(started) {
		live.StartedAt = started
	}
	if !reflect.DeepEqual(*live, want) {
		t.Fatalf("live = %+v\nwant %+v", *live, want)
	}
	if live, err = store.LiveSession(ctx, bare); err != nil || !live.StartedAt.IsZero() || live.UserID != account {
		t.Fatalf("bare row = %+v, %v; want the account and no start", live, err)
	}
	if _, err = store.LiveSession(ctx, "missing-"+suffix); !errors.Is(err, playback.ErrSessionNotFound) {
		t.Fatalf("missing row: err = %v, want ErrSessionNotFound", err)
	}

	// Once no live row is left, as after a graceful restart, the session is
	// read from the row it stored when it started.
	startOnly := uuid.NewString()
	subtitle := &playback.SessionSubtitle{TrackID: "file:7:subtitle:0", Language: "fr", Codec: "subrip", Format: "vtt", Source: "external", Delivery: "sidecar"}
	row, err := worker.SessionSyncRowJSON(worker.SessionSync{
		SessionID: startOnly, UserID: account, ProfileID: "p-1", ClientName: "Silo Android TV",
		ClientUserAgent: "ktor-client", DeviceID: "device-1", DevicePlatform: "android-tv", Subtitle: subtitle,
	}, "node-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.StartLifecycle(ctx, LifecycleStart{
		SessionID: startOnly, Frontend: LifecycleFrontendNative, UserID: account, ProfileID: "p-1",
		MediaFileID: 7, RequestedMediaFileID: 7, StartedAt: started, LiveRow: row,
	}); err != nil || !ok {
		t.Fatalf("start lifecycle: ok=%v err=%v", ok, err)
	}
	if live, err = store.LiveSession(ctx, startOnly); err != nil || live.UserID != account || live.ProfileID != "p-1" ||
		live.ClientName != "Silo Android TV" || live.ClientUserAgent != "ktor-client" ||
		live.DeviceID != "device-1" || live.DevicePlatform != "android-tv" || !reflect.DeepEqual(live.Subtitle, subtitle) {
		t.Fatalf("start row = %+v, %v; want the client and subtitle the session started on", live, err)
	}
}

// TestDetachedSnapshotsKeepWhatTheyReported covers the position of a stop
// recorded from a snapshot: one the stop did not report is taken from the
// shared live row, along with the account a Jellyfin play row does not keep,
// and a reported zero stays zero, so a Jellyfin copy that saw no progress
// records nothing even when an older live row shows some.
func TestDetachedSnapshotsKeepWhatTheyReported(t *testing.T) {
	live := compatFinishSession()
	live.StartedAt, live.Position, live.ClientName, live.DeviceID = time.Now().Add(-time.Hour), 1500, "Jellyfin Web", "browser-1"
	for _, tc := range []struct {
		name     string
		position float64
		wantRows int
	}{
		{"unreported", playback.PositionUnknown, 1},
		{"reported zero", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			admin := &liveRowAdminStore{live: &live}
			replica := newFinishHistoryReplica(newPlaybackTestStore(t), admin, finishHistoryFile())
			replica.mgr.FinishDetached(context.Background(), playback.Session{ID: live.ID, MediaFileID: 42, Position: tc.position, IsJellyfinCompat: true})
			if len(admin.history) != tc.wantRows {
				t.Fatalf("admin history = %+v, want %d rows", admin.history, tc.wantRows)
			}
			if tc.wantRows == 1 && (admin.history[0].EndPositionSeconds != 1500 || admin.history[0].UserID != live.UserID) {
				t.Fatalf("row = %+v, want the live row's account and position", admin.history[0])
			}
		})
	}
	// A snapshot that knows its start (an Audiobookshelf close) still takes
	// the client and device only the live row has.
	admin := &liveRowAdminStore{live: &live}
	replica := newFinishHistoryReplica(newPlaybackTestStore(t), admin, finishHistoryFile())
	replica.mgr.FinishDetached(context.Background(), playback.Session{ID: live.ID, UserID: live.UserID, ProfileID: live.ProfileID, MediaFileID: 42, Position: 600, StartedAt: live.StartedAt})
	if len(admin.history) != 1 || admin.history[0].ClientName != "Jellyfin Web" || admin.history[0].DeviceID != "browser-1" || admin.history[0].EndPositionSeconds != 600 {
		t.Fatalf("admin history = %+v, want the live row's client and device at the reported 600", admin.history)
	}
}

type missingFileResolver struct{}

func (missingFileResolver) GetByID(context.Context, int) (*models.MediaFile, error) {
	return nil, playback.ErrFileNotFound
}

// TestEndRecordsAPlayWhoseFileLeftTheCatalog covers an end recorded after
// the play's media file was removed (a deleted library): the admin log
// still gets its row, without the item and duration only the file gave.
func TestEndRecordsAPlayWhoseFileLeftTheCatalog(t *testing.T) {
	admin := &recordingPlaybackAdminStore{}
	h := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0), missingFileResolver{})
	h.AdminStore = admin
	session := compatFinishSession()
	session.IsJellyfinCompat, session.Position = false, 900
	h.recordAdminStopHistory(context.Background(), &session, PlaybackEndExpired)
	if len(admin.history) != 1 || admin.history[0].EndReason != PlaybackEndExpired || admin.history[0].MediaItemID != "" || admin.history[0].DurationSeconds != nil || admin.history[0].EndPositionSeconds != 900 {
		t.Fatalf("admin history = %+v, want one expired row without an item or duration", admin.history)
	}
}

// endedAdminStore is the admin log that also answers which end it recorded.
type endedAdminStore struct {
	recordingPlaybackAdminStore
}

func (s *endedAdminStore) HistoryEndReason(_ context.Context, sessionID string) (PlaybackEndReason, error) {
	for _, entry := range s.history {
		if entry.SessionID == sessionID && entry.EndReason != "" {
			return entry.EndReason, nil
		}
	}
	return "", nil
}

// TestStaleJellyfinCopyKeepsAnotherReplicasEnd covers a Jellyfin play stopped
// on one replica while another still holds an older copy: when that copy
// expires, it records nothing over the stop.
func TestStaleJellyfinCopyKeepsAnotherReplicasEnd(t *testing.T) {
	store := newPlaybackTestStore(t)
	admin := &endedAdminStore{}
	stopped := newFinishHistoryReplica(store, admin, finishHistoryFile())
	stale := newFinishHistoryReplica(store, admin, finishHistoryFile())
	session := compatFinishSession()
	stopped.holdCopy(t, session, 3500)
	staleCopy := stale.holdCopy(t, session, 1800)
	if err := stopped.mgr.FinishSession(context.Background(), session.ID); err != nil {
		t.Fatalf("FinishSession: %v", err)
	}
	stale.handler.expireSessionCopy(context.Background(), staleCopy)
	if len(admin.history) != 1 || admin.history[0].EndReason != PlaybackEndStopped {
		t.Fatalf("admin history = %+v, want only the stop", admin.history)
	}

	// An expiry is not a definite end: when an older copy expires first, the
	// copy that saw further still records its progress over it.
	admin = &endedAdminStore{}
	older := newFinishHistoryReplica(store, admin, finishHistoryFile())
	newer := newFinishHistoryReplica(store, admin, finishHistoryFile())
	session = compatFinishSession()
	session.ID = "compat-upstream-2"
	olderCopy := older.holdCopy(t, session, 1800)
	newerCopy := newer.holdCopy(t, session, 3500)
	older.handler.expireSessionCopy(context.Background(), olderCopy)
	newer.handler.expireSessionCopy(context.Background(), newerCopy)
	if len(admin.history) != 2 || admin.history[1].EndPositionSeconds != 3500 {
		t.Fatalf("admin history = %+v, want the newer copy's 3500 recorded after the older expiry", admin.history)
	}
}

// TestRebuiltSessionTakesItsSubtitleFromTheAttempt pins that a session
// rebuilt from a stream token reports the subtitle its last replan committed,
// not the one its start row recorded: a restart can leave only that row.
func TestRebuiltSessionTakesItsSubtitleFromTheAttempt(t *testing.T) {
	h := NewPlaybackHandler(playback.NewSessionManager(0, 0))
	started := &playback.SessionSubtitle{TrackID: "file:7:subtitle:0", Source: "embedded", Delivery: "sidecar"}
	h.AdminStore = &liveRowAdminStore{live: &playback.Session{ID: "s-1", UserID: 7, ProfileID: "p-1", ClientName: "Silo Web", Subtitle: started}}
	plan := playback.PlanV3{Subtitle: playback.SubtitleDecisionV3{
		Mode: playback.SubtitleConvertV3, TrackID: "file:7:subtitle:2", Artifact: &playback.SubtitleArtifactV3{Format: "vtt"},
		Inventory: []playback.SubtitleInventoryItemV3{{TrackID: "file:7:subtitle:2", Source: "embedded", Language: "en"}},
	}}
	store := playback.NewMemoryPlanStoreV3()
	if err := store.SaveAttempt(t.Context(), playback.AttemptRecordV3{PlaybackAttemptID: "a-1", SessionID: "s-1", UserID: 7, ProfileID: "p-1",
		CurrentPlan: plan, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	h.PlanStoreV3 = store
	card := playback.RecipeCard{SessionID: "s-1", UserID: 7, ProfileID: "p-1"}
	h.restoreReconstructedClient(t.Context(), &card)
	if card.ClientName != "Silo Web" || card.Subtitle == nil || card.Subtitle.TrackID != "file:7:subtitle:2" {
		t.Fatalf("rebuilt card client %q subtitle %+v; want the live row's client and the attempt's subtitle", card.ClientName, card.Subtitle)
	}
}

// TestRecoveryCardTakesItsSubtitleFromThePlan pins that a header-authenticated
// recovery card reports the subtitle of the plan it is bound to: the card is
// frozen before the transport attaches a sidecar, so it holds none of its own.
func TestRecoveryCardTakesItsSubtitleFromThePlan(t *testing.T) {
	plan := playback.PlanV3{PlanID: "plan-1", Subtitle: playback.SubtitleDecisionV3{
		Mode: playback.SubtitleConvertV3, TrackID: "file:7:subtitle:2", Artifact: &playback.SubtitleArtifactV3{Format: "vtt"},
		Inventory: []playback.SubtitleInventoryItemV3{{TrackID: "file:7:subtitle:2", Source: "external", Language: "en"}},
	}}
	attempts := playback.NewMemoryPlanStoreV3()
	if err := attempts.SaveAttempt(t.Context(), playback.AttemptRecordV3{PlaybackAttemptID: "a-1", SessionID: "s-1", UserID: 7, ProfileID: "p-1",
		CurrentPlanID: "plan-1", CurrentPlan: plan, ExpiresAt: time.Now().Add(time.Hour),
		NormalizedRequest: playback.StartRequestV3{ClientFeatures: []string{playback.FeatureHeaderAuthenticatedMediaV3}}}); err != nil {
		t.Fatal(err)
	}
	recipes := &recordingRecipeCardStoreV3{cards: map[string]playback.RecipeCard{"s-1": {
		SessionID: "s-1", UserID: 7, ProfileID: "p-1", PlanID: "plan-1", RequireMediaAuthorization: true, ClientName: "Silo Web",
	}}}
	card, err := storedSessionRecipeV3(t.Context(), recipes, attempts, "s-1", 7)
	if err != nil || card == nil || card.Subtitle == nil || card.Subtitle.TrackID != "file:7:subtitle:2" || card.Subtitle.Delivery != "sidecar" {
		t.Fatalf("recovery card = %+v, %v; want the plan's sidecar subtitle", card, err)
	}
}

// TestLifecycleSweepRecordsTheAttemptsSubtitle pins that a sweep recording a
// play's end from its start row keeps the subtitle its last replan committed,
// not the one it started with: history keeps whichever end is later.
func TestLifecycleSweepRecordsTheAttemptsSubtitle(t *testing.T) {
	started := &playback.SessionSubtitle{TrackID: "file:42:subtitle:0", Source: "embedded", Delivery: "burn_in"}
	admin := &liveRowAdminStore{live: &playback.Session{ID: "s-1", UserID: 7, ProfileID: "p-1", MediaFileID: 42,
		PlayMethod: playback.PlayTranscode, StartedAt: time.Now().Add(-time.Hour), Position: 60, Subtitle: started}}
	h := newFinishHistoryReplica(newPlaybackTestStore(t), admin, finishHistoryFile()).handler
	store := playback.NewMemoryPlanStoreV3()
	if err := store.SaveAttempt(t.Context(), playback.AttemptRecordV3{PlaybackAttemptID: "a-1", SessionID: "s-1", UserID: 7, ProfileID: "p-1",
		CurrentPlanID: "plan-2", CurrentPlan: playback.PlanV3{Subtitle: playback.SubtitleDecisionV3{Mode: playback.SubtitleOffV3}},
		ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	h.PlanStoreV3 = store
	h.endLifecycleWith(t.Context(), nil, "s-1", PlaybackEndExpired, time.Now(), nil)
	if len(admin.history) != 1 || admin.history[0].Subtitle != nil {
		t.Fatalf("admin history = %+v, want one end with the subtitle turned off", admin.history)
	}
}

// TestAdminPlaybackHistoryRouteFactsDB verifies that delivered route facts
// persist on finalization, advance with later replans, fill missing columns on
// out-of-order finalizations without clobbering newer route facts, and keep
// pre-upgrade rows marked route_facts_recorded = false.
func TestAdminPlaybackHistoryRouteFactsDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	suffix := uuid.NewString()
	var account int
	if err = pool.QueryRow(ctx, `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, "route-facts-"+suffix).Scan(&account); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id=$1`, account) }()

	started := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	store := NewPGPlaybackAdminStore(pool, nil)
	sessionID := "route-" + suffix

	// First finalization lands without route facts (e.g. a detached replica before
	// sync), then an earlier-ending replica fills the missing route facts, then
	// a later replan updates the route facts to the final transcode target, and
	// a delayed older replica does not revert them.
	if err := store.RecordHistory(ctx, AdminPlaybackHistoryEntry{
		SessionID: sessionID, UserID: account, ProfileID: "p-1", PlayMethod: "transcode",
		StartedAt: started.Format(time.RFC3339Nano), EndedAt: started.Add(10 * time.Minute).Format(time.RFC3339Nano),
		EndPositionSeconds: 600,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordHistory(ctx, AdminPlaybackHistoryEntry{
		SessionID: sessionID, UserID: account, ProfileID: "p-1", PlayMethod: "transcode",
		StartedAt: started.Format(time.RFC3339Nano), EndedAt: started.Add(8 * time.Minute).Format(time.RFC3339Nano),
		EndPositionSeconds: 480,
		TargetVideoCodec:   "h264", TargetResolution: "1080p", TargetAudioCodec: "aac", TargetAudioChannels: 2,
		OutputContainer: "fmp4", OutputProtocol: "hls", TargetBitrateKbps: 8000,
		TranscodeHWAccel: "vaapi", ToneMapMode: "hardware",
		AdaptationReasons: []string{"video_codec_unsupported"},
		ReportingNode:     "api-1", StreamLocation: "remote", CompatOrigin: true,
		RoutingExecution: "remote_transcode", RoutingExecutionNodeID: 3,
		RoutingEgress: "proxy", RoutingEgressNodeID: 4,
		RouteFactsRecorded: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordHistory(ctx, AdminPlaybackHistoryEntry{
		SessionID: sessionID, UserID: account, ProfileID: "p-1", PlayMethod: "transcode",
		StartedAt: started.Format(time.RFC3339Nano), EndedAt: started.Add(12 * time.Minute).Format(time.RFC3339Nano),
		EndPositionSeconds: 720,
		TargetVideoCodec:   "hevc", TargetResolution: "720p", TargetAudioCodec: "aac", TargetAudioChannels: 2,
		OutputContainer: "fmp4", OutputProtocol: "hls", TargetBitrateKbps: 4000,
		TranscodeHWAccel: "qsv", ToneMapMode: "software",
		AdaptationReasons: []string{"bitrate_cap", "subtitle_burn_in"},
		ReportingNode:     "api-2", StreamLocation: "remote", CompatOrigin: true,
		RoutingExecution: "local", RoutingEgress: "api",
		RouteFactsRecorded: true,
	}); err != nil {
		t.Fatal(err)
	}
	// Delayed stale finalization must not overwrite the 12m replan's route facts.
	if err := store.RecordHistory(ctx, AdminPlaybackHistoryEntry{
		SessionID: sessionID, UserID: account, ProfileID: "p-1", PlayMethod: "transcode",
		StartedAt: started.Format(time.RFC3339Nano), EndedAt: started.Add(9 * time.Minute).Format(time.RFC3339Nano),
		EndPositionSeconds: 500,
		TargetVideoCodec:   "vp9", TargetResolution: "480p", TargetBitrateKbps: 1000,
		TranscodeHWAccel: "software", RouteFactsRecorded: true,
	}); err != nil {
		t.Fatal(err)
	}
	// Identical duplicate re-finalization at +15m must not bump ended_at.
	if err := store.RecordHistory(ctx, AdminPlaybackHistoryEntry{
		SessionID: sessionID, UserID: account, ProfileID: "p-1", PlayMethod: "transcode",
		StartedAt: started.Format(time.RFC3339Nano), EndedAt: started.Add(15 * time.Minute).Format(time.RFC3339Nano),
		EndPositionSeconds: 720,
		TargetVideoCodec:   "hevc", TargetResolution: "720p", TargetAudioCodec: "aac", TargetAudioChannels: 2,
		OutputContainer: "fmp4", OutputProtocol: "hls", TargetBitrateKbps: 4000,
		TranscodeHWAccel: "qsv", ToneMapMode: "software",
		AdaptationReasons: []string{"bitrate_cap", "subtitle_burn_in"},
		ReportingNode:     "api-2", StreamLocation: "remote", CompatOrigin: true,
		RoutingExecution: "local", RoutingEgress: "api",
		RouteFactsRecorded: true,
	}); err != nil {
		t.Fatal(err)
	}

	assertFinalRouteFactsDB(t, pool, sessionID, started.Add(12*time.Minute))
}

func assertFinalRouteFactsDB(t *testing.T, pool *pgxpool.Pool, sessionID string, wantEnded time.Time) {
	t.Helper()
	var videoCodec, resolution, audioCodec, container, protocol, hwAccel, toneMap, reportingNode, streamLoc, routingExec, routingEgress string
	var audioCh, bitrate int
	var execNodeID, egressNodeID *int
	var endedAt time.Time
	var reasons []string
	var compat, recorded bool
	if err := pool.QueryRow(t.Context(), `
		SELECT COALESCE(target_video_codec,''), COALESCE(target_resolution,''), COALESCE(target_audio_codec,''),
			COALESCE(target_audio_channels,0), COALESCE(output_container,''), COALESCE(output_protocol,''),
			COALESCE(target_bitrate_kbps,0), COALESCE(transcode_hw_accel,''), COALESCE(tone_map_mode,''),
			adaptation_reasons, COALESCE(reporting_node,''), COALESCE(stream_location,''),
			COALESCE(compat_origin, FALSE), COALESCE(routing_execution,''), routing_execution_node_id,
			COALESCE(routing_egress,''), routing_egress_node_id, route_facts_recorded, ended_at
		FROM admin_playback_history WHERE session_id = $1`, sessionID).Scan(
		&videoCodec, &resolution, &audioCodec, &audioCh, &container, &protocol,
		&bitrate, &hwAccel, &toneMap, &reasons, &reportingNode, &streamLoc,
		&compat, &routingExec, &execNodeID, &routingEgress, &egressNodeID, &recorded, &endedAt,
	); err != nil {
		t.Fatal(err)
	}
	if videoCodec != "hevc" || resolution != "720p" || audioCodec != "aac" || audioCh != 2 ||
		container != "fmp4" || protocol != "hls" || bitrate != 4000 || hwAccel != "qsv" ||
		toneMap != "software" || !reflect.DeepEqual(reasons, []string{"bitrate_cap", "subtitle_burn_in"}) ||
		reportingNode != "api-2" || streamLoc != "remote" || !compat ||
		routingExec != "local" || execNodeID != nil || routingEgress != "api" || egressNodeID != nil ||
		!recorded || !endedAt.Equal(wantEnded) {
		t.Fatalf("unexpected route facts: codec=%q res=%q audio=%q/%d container=%q proto=%q kbps=%d hw=%q tm=%q reasons=%v node=%q loc=%q compat=%v exec=%q/%v egress=%q/%v recorded=%v ended=%v",
			videoCodec, resolution, audioCodec, audioCh, container, protocol, bitrate, hwAccel, toneMap, reasons, reportingNode, streamLoc, compat, routingExec, execNodeID, routingEgress, egressNodeID, recorded, endedAt)
	}
}

// TestAdminPlaybackHistoryRouteFactsOrderDB pins that route facts keep their
// own freshness: copies that know no more watch time leave ended_at alone,
// so a delayed copy with older facts must not replace newer ones.
func TestAdminPlaybackHistoryRouteFactsOrderDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	suffix := uuid.NewString()
	var account int
	if err = pool.QueryRow(ctx, `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, "route-order-"+suffix).Scan(&account); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id=$1`, account) }()

	started := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	store := NewPGPlaybackAdminStore(pool, nil)
	// Each case records copies in arrival order; none knows more watch time.
	for _, tc := range []struct {
		name   string
		copies []struct {
			endedAfter time.Duration
			resolution string
		}
		want string
	}{
		{"newer facts, then a delayed older copy", []struct {
			endedAfter time.Duration
			resolution string
		}{{10 * time.Minute, "1080p"}, {15 * time.Minute, "720p"}, {12 * time.Minute, "480p"}}, "720p"},
		{"the same facts seen later, then a delayed older copy", []struct {
			endedAfter time.Duration
			resolution string
		}{{10 * time.Minute, "1080p"}, {15 * time.Minute, "1080p"}, {12 * time.Minute, "480p"}}, "1080p"},
	} {
		sessionID := "route-order-" + uuid.NewString()
		for _, c := range tc.copies {
			if err := store.RecordHistory(ctx, AdminPlaybackHistoryEntry{
				SessionID: sessionID, UserID: account, ProfileID: "p-1", PlayMethod: "transcode",
				StartedAt: started.Format(time.RFC3339Nano), EndedAt: started.Add(c.endedAfter).Format(time.RFC3339Nano),
				EndPositionSeconds: 600, TargetVideoCodec: "h264", TargetResolution: c.resolution,
				RouteFactsRecorded: true,
			}); err != nil {
				t.Fatal(err)
			}
		}
		var resolution string
		var endedAt time.Time
		if err := pool.QueryRow(ctx, `SELECT COALESCE(target_resolution, ''), ended_at FROM admin_playback_history WHERE session_id = $1`, sessionID).
			Scan(&resolution, &endedAt); err != nil {
			t.Fatal(err)
		}
		if resolution != tc.want || !endedAt.Equal(started.Add(10*time.Minute)) {
			t.Fatalf("%s: route facts = %q, ended %v; want %q and the recorded end", tc.name, resolution, endedAt, tc.want)
		}
	}
}

func TestApplyAttemptPlanFactsReplan(t *testing.T) {
	session := &playback.Session{
		PlayMethod:          playback.PlayDirect,
		OutputContainer:     "mkv",
		OutputProtocol:      "http",
		RoutingExecution:    "local",
		RoutingEgress:       "proxy",
		RoutingEgressNodeID: 9,
		TranscodeHWAccel:    "vaapi",
	}
	record := &playback.AttemptRecordV3{
		CurrentPlanID: "plan-2",
		CurrentPlan: playback.PlanV3{
			PlanID:   "plan-2",
			Delivery: playback.DeliveryTranscodeHLSV3,
			EffectiveRecipe: playback.EffectiveRecipeV3{
				SegmentContainer: "fmp4",
			},
			Subtitle: playback.SubtitleDecisionV3{
				Mode:    playback.SubtitleBurnInV3,
				TrackID: "file:1:subtitle:0",
				Inventory: []playback.SubtitleInventoryItemV3{{
					TrackID: "file:1:subtitle:0", Codec: "hdmv_pgs_subtitle", Source: "embedded",
				}},
			},
		},
		FrozenRecipe: playback.ExecutableRecipeV3{
			PlanID:              "plan-2",
			PlayMethod:          playback.PlayTranscode,
			TargetVideoCodec:    "h264",
			TargetResolution:    "1080p",
			TargetAudioCodec:    "aac",
			TargetAudioChannels: 2,
			TargetBitrateKbps:   8000,
			ToneMapMode:         tonemap.ModeHardware,
			AdaptationReasons:   []string{"subtitle_burn_in"},
		},
	}
	applyAttemptPlanFacts(session, record, true)
	if session.PlayMethod != playback.PlayTranscode || session.TargetVideoCodec != "h264" ||
		session.OutputProtocol != "hls" || session.OutputContainer != "fmp4" ||
		session.RoutingEgress != "" || session.RoutingEgressNodeID != 0 || session.TranscodeHWAccel != "" ||
		session.Subtitle == nil || session.Subtitle.Delivery != playback.SessionSubtitleDeliveryBurnIn ||
		!reflect.DeepEqual(session.AdaptationReasons, []string{"subtitle_burn_in"}) {
		t.Fatalf("unexpected replanned session: %+v", session)
	}
}

func TestApplyAttemptPlanFactsDetachedSameMethodReplan(t *testing.T) {
	session := &playback.Session{
		PlayMethod:          playback.PlayRemux,
		MediaFileID:         11,
		OutputContainer:     "mpegts",
		OutputProtocol:      "hls",
		RoutingExecution:    "transcode",
		RoutingEgress:       "proxy",
		RoutingEgressNodeID: 9,
		TranscodeHWAccel:    "vaapi",
	}
	audioIdx := 2
	record := &playback.AttemptRecordV3{
		CurrentPlanID:          "plan-3",
		CurrentReplanRequestID: "replan-3",
		CurrentPlan: playback.PlanV3{
			PlanID:               "plan-3",
			Delivery:             playback.DeliveryRemuxProgressiveV3,
			RequestedMediaFileID: 11,
			EffectiveMediaFileID: 77,
			SelectedTracks: playback.SelectedTracksV3{
				Audio: &playback.TrackIdentityV3{Index: &audioIdx},
			},
		},
		FrozenRecipe: playback.ExecutableRecipeV3{
			PlanID:           "plan-3",
			PlayMethod:       playback.PlayRemux,
			TargetResolution: "1080p",
		},
	}
	applyAttemptPlanFacts(session, record, false)
	if session.OutputContainer != playback.OutputContainerFMP4 || session.OutputProtocol != playback.OutputProtocolHTTP ||
		session.MediaFileID != 77 || session.RequestedMediaFileID != 11 || session.AudioTrackIndex != 2 ||
		session.RoutingExecution != "" || session.RoutingEgress != "" || session.RoutingEgressNodeID != 0 ||
		session.TranscodeHWAccel != "" || session.TargetResolution != "" {
		t.Fatalf("detached same-method replan left stale facts: %+v", session)
	}
}

func TestRecordHistoryReplanReplacesVideoAndAudioDecisionsDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	suffix := uuid.NewString()
	var account int
	if err = pool.QueryRow(ctx, `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, "replan-dec-"+suffix).Scan(&account); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id=$1`, account) }()

	store := NewPGPlaybackAdminStore(pool, nil)
	sessionID := "sess-replan-decisions-" + suffix
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM admin_playback_history WHERE session_id = $1`, sessionID)
	})

	start := time.Now().UTC().Add(-20 * time.Minute).Truncate(time.Second)
	if err := store.RecordHistory(ctx, AdminPlaybackHistoryEntry{
		SessionID: sessionID, UserID: account, ProfileID: "p-1", MediaItemID: "movie-1", MediaFileID: 1,
		PlayMethod: string(playback.PlayTranscode), VideoDecision: "transcode", AudioDecision: "transcode",
		TargetVideoCodec: "h264", TargetAudioCodec: "aac", TargetBitrateKbps: 6000,
		OutputContainer: "fmp4", OutputProtocol: "hls", RoutingExecution: "transcode", RoutingEgress: "proxy",
		StartedAt: start.Format(time.RFC3339Nano), EndedAt: start.Add(5 * time.Minute).Format(time.RFC3339Nano),
		RouteFactsRecorded: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordHistory(ctx, AdminPlaybackHistoryEntry{
		SessionID: sessionID, UserID: account, ProfileID: "p-1", MediaItemID: "movie-1", MediaFileID: 1,
		PlayMethod: string(playback.PlayDirect), VideoDecision: "direct", AudioDecision: "direct",
		OutputContainer: "mkv", OutputProtocol: "http", RoutingExecution: "local", RoutingEgress: "api",
		StartedAt: start.Format(time.RFC3339Nano), EndedAt: start.Add(15 * time.Minute).Format(time.RFC3339Nano),
		RouteFactsRecorded: true,
	}); err != nil {
		t.Fatal(err)
	}

	var playMethod, videoDec, audioDec, targetVideo, routingEgress string
	if err := pool.QueryRow(ctx, `
		SELECT play_method, COALESCE(video_decision,''), COALESCE(audio_decision,''),
		       COALESCE(target_video_codec,''), COALESCE(routing_egress,'')
		FROM admin_playback_history WHERE session_id = $1`, sessionID).Scan(
		&playMethod, &videoDec, &audioDec, &targetVideo, &routingEgress,
	); err != nil {
		t.Fatal(err)
	}
	if playMethod != "direct" || videoDec != "direct" || audioDec != "direct" ||
		targetVideo != "" || routingEgress != "api" {
		t.Fatalf("replanned decisions mismatch: method=%q video=%q audio=%q targetVideo=%q egress=%q",
			playMethod, videoDec, audioDec, targetVideo, routingEgress)
	}
}

func TestApplyAttemptPlanFactsStaleLivePlanClearsExecutor(t *testing.T) {
	record := &playback.AttemptRecordV3{
		CurrentPlanID:          "plan-2",
		CurrentReplanRequestID: "replan-2",
		CurrentPlan: playback.PlanV3{
			PlanID:   "plan-2",
			Delivery: playback.DeliveryTranscodeHLSV3,
			EffectiveRecipe: playback.EffectiveRecipeV3{
				SegmentContainer: playback.OutputContainerFMP4,
			},
		},
		FrozenRecipe: playback.ExecutableRecipeV3{
			PlanID:           "plan-2",
			PlayMethod:       playback.PlayTranscode,
			TargetVideoCodec: "h264",
			TargetResolution: "720p",
		},
	}

	// Same method/protocol/container as plan-2, but live row still belongs to plan-1:
	// stale executor and routing fields must be cleared rather than attributed to plan-2.
	staleLive := &playback.Session{
		PlanID:                 "plan-1",
		PlayMethod:             playback.PlayTranscode,
		OutputProtocol:         playback.OutputProtocolHLS,
		OutputContainer:        playback.OutputContainerFMP4,
		TranscodeHWAccel:       "vaapi",
		RoutingExecution:       "transcode",
		RoutingExecutionNodeID: 5,
		RoutingEgress:          "proxy",
		RoutingEgressNodeID:    6,
	}
	applyAttemptPlanFacts(staleLive, record, true)
	if staleLive.TranscodeHWAccel != "" || staleLive.RoutingExecution != "" ||
		staleLive.RoutingExecutionNodeID != 0 || staleLive.RoutingEgress != "" ||
		staleLive.RoutingEgressNodeID != 0 || staleLive.PlanID != "plan-2" {
		t.Fatalf("stale live plan kept old executor fields: %+v", staleLive)
	}

	// When the live row's PlanID already matches CurrentPlanID, executor facts are kept.
	freshLive := &playback.Session{
		PlanID:                 "plan-2",
		PlayMethod:             playback.PlayTranscode,
		OutputProtocol:         playback.OutputProtocolHLS,
		OutputContainer:        playback.OutputContainerFMP4,
		TranscodeHWAccel:       "qsv",
		RoutingExecution:       "transcode",
		RoutingExecutionNodeID: 8,
		RoutingEgress:          "proxy",
		RoutingEgressNodeID:    9,
	}
	applyAttemptPlanFacts(freshLive, record, true)
	if freshLive.TranscodeHWAccel != "qsv" || freshLive.RoutingExecutionNodeID != 8 || freshLive.RoutingEgressNodeID != 9 {
		t.Fatalf("matching live plan lost executor fields: %+v", freshLive)
	}
}

func TestFinishStopReadsLatestAttemptAfterReplan(t *testing.T) {
	admin := &recordingPlaybackAdminStore{}
	h := newFinishHistoryReplica(newPlaybackTestStore(t), admin, finishHistoryFile()).handler
	store := playback.NewMemoryPlanStoreV3()
	h.PlanStoreV3 = store

	staleRecord := &playback.AttemptRecordV3{
		PlaybackAttemptID:    "a-1",
		SessionID:            "sess-race-1",
		UserID:               7,
		ProfileID:            "p-1",
		RequestedMediaFileID: 42,
		EffectiveMediaFileID: 42,
		CurrentPlanID:        "plan-1",
		CurrentPlan:          playback.PlanV3{PlanID: "plan-1", Delivery: playback.DeliveryOriginalHTTPV3},
		FrozenRecipe:         playback.ExecutableRecipeV3{PlanID: "plan-1", PlayMethod: playback.PlayDirect},
		CreatedAt:            time.Now().Add(-10 * time.Minute),
		ExpiresAt:            time.Now().Add(time.Hour),
	}
	// Another replica committed plan-2 before StopAttempt sealed the attempt.
	latestRecord := *staleRecord
	latestRecord.CurrentPlanID = "plan-2"
	latestRecord.CurrentReplanRequestID = "replan-2"
	latestRecord.CurrentPlan = playback.PlanV3{
		PlanID:          "plan-2",
		Delivery:        playback.DeliveryTranscodeHLSV3,
		EffectiveRecipe: playback.EffectiveRecipeV3{SegmentContainer: playback.OutputContainerFMP4},
	}
	latestRecord.FrozenRecipe = playback.ExecutableRecipeV3{
		PlanID:            "plan-2",
		PlayMethod:        playback.PlayTranscode,
		TargetVideoCodec:  "h264",
		TargetResolution:  "1080p",
		TargetBitrateKbps: 6000,
		AdaptationReasons: []string{"bitrate_cap"},
	}
	if err := store.SaveAttempt(t.Context(), latestRecord); err != nil {
		t.Fatal(err)
	}

	if _, err := h.finishStop(t.Context(), staleRecord, latestRecord.SessionID, playback.StopReceiptV3{
		StopID:   "stop-1",
		Accepted: &playback.ProgressSampleV3{Sequence: 1, Position: 120},
	}); err != nil {
		t.Fatalf("finishStop: %v", err)
	}
	if len(admin.history) != 1 {
		t.Fatalf("history len = %d, want 1", len(admin.history))
	}
	got := admin.history[0]
	if got.PlayMethod != string(playback.PlayTranscode) || got.TargetVideoCodec != "h264" ||
		got.TargetResolution != "1080p" || got.TargetBitrateKbps != 6000 {
		t.Fatalf("finishStop recorded stale pre-replan facts: %+v", got)
	}
}

// TestStaleCopyRecordsTheAttemptsSubtitle pins that a copy still holding
// the subtitle from before another server's replan records the one the
// attempt committed, whether it tears down or ends: history keeps the
// subtitle recorded latest, so a stale copy would otherwise replace the real
// stop's.
func TestStaleCopyRecordsTheAttemptsSubtitle(t *testing.T) {
	id := uuid.NewString()
	stale := &playback.SessionSubtitle{TrackID: "file:42:subtitle:0", Source: "embedded", Delivery: "sidecar"}
	for _, reason := range []PlaybackEndReason{"", PlaybackEndExpired} {
		admin := &recordingPlaybackAdminStore{}
		h := newFinishHistoryReplica(newPlaybackTestStore(t), admin, finishHistoryFile()).handler
		store := playback.NewMemoryPlanStoreV3()
		if err := store.SaveAttempt(t.Context(), playback.AttemptRecordV3{PlaybackAttemptID: "a-1", SessionID: id, UserID: 7, ProfileID: "p-1",
			CurrentPlanID: "plan-2", CurrentPlan: playback.PlanV3{Subtitle: playback.SubtitleDecisionV3{Mode: playback.SubtitleOffV3}},
			ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		h.PlanStoreV3 = store
		session := &playback.Session{ID: id, UserID: 7, ProfileID: "p-1", MediaFileID: 42, PlayMethod: playback.PlayTranscode,
			StartedAt: time.Now().Add(-time.Hour), Position: 60, Subtitle: stale}
		if err := h.recordAdminStopHistory(t.Context(), session, reason); err != nil {
			t.Fatal(err)
		}
		if len(admin.history) != 1 || admin.history[0].Subtitle != nil {
			t.Errorf("reason %q: admin history = %+v, want one end with the committed plan's subtitle (off)", reason, admin.history)
		}
	}
}

// sweepSubtitleFixture ends plays through the lifecycle sweep with their
// attempts gone, so the sweep only has the subtitle the play's start or live
// row synced.
type sweepSubtitleFixture struct {
	t       *testing.T
	pool    *pgxpool.Pool
	admin   *PGPlaybackAdminStore
	h       *PlaybackHandler
	account int
	started time.Time
	// teardownEnd is when a recoverable teardown recorded a play.
	teardownEnd time.Time
}

var (
	sweepStartSubtitle    = &playback.SessionSubtitle{TrackID: "file:42:subtitle:0", Source: "embedded", Delivery: "sidecar"}
	sweepRecordedSubtitle = &playback.SessionSubtitle{TrackID: "file:42:subtitle:1", Source: "embedded", Delivery: "sidecar"}
	sweepLaterSubtitle    = &playback.SessionSubtitle{TrackID: "file:42:subtitle:2", Source: "embedded", Delivery: "sidecar"}
)

func newSweepSubtitleFixture(t *testing.T) *sweepSubtitleFixture {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	var account int
	if err = pool.QueryRow(t.Context(), `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, "sweep-subtitle-"+uuid.NewString()).Scan(&account); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id=$1`, account) })
	admin := NewPGPlaybackAdminStore(pool, nil)
	h := newFinishHistoryReplica(newPlaybackTestStore(t), admin, finishHistoryFile()).handler
	h.PlanStoreV3 = playback.NewMemoryPlanStoreV3() // the attempt is gone
	started := time.Now().Add(-time.Hour).UTC().Truncate(time.Microsecond)
	return &sweepSubtitleFixture{t: t, pool: pool, admin: admin, h: h, account: account, started: started, teardownEnd: started.Add(30 * time.Minute)}
}

// start records a play's start with the start subtitle, synced when the play
// started; withFacts false records a start row that kept no facts.
func (f *sweepSubtitleFixture) start(withFacts bool) string {
	f.t.Helper()
	id := uuid.NewString()
	var row json.RawMessage
	if withFacts {
		raw, err := worker.SessionSyncRowJSON(worker.SessionSync{SessionID: id, UserID: f.account, ProfileID: "p-1", Subtitle: sweepStartSubtitle}, "node-1")
		if err != nil {
			f.t.Fatal(err)
		}
		var facts map[string]any
		if err := json.Unmarshal(raw, &facts); err != nil {
			f.t.Fatal(err)
		}
		facts["last_sync_at"] = f.started
		if row, err = json.Marshal(facts); err != nil {
			f.t.Fatal(err)
		}
	}
	if _, ok, err := f.admin.StartLifecycle(f.t.Context(), LifecycleStart{SessionID: id, Frontend: LifecycleFrontendNative, UserID: f.account,
		ProfileID: "p-1", MediaFileID: 42, RequestedMediaFileID: 42, StartedAt: f.started, LiveRow: row}); err != nil || !ok {
		f.t.Fatalf("start lifecycle: ok=%v err=%v", ok, err)
	}
	return id
}

// tearDown records the play the way a teardown the client could have
// recovered from does: on the recorded subtitle, without ending it.
func (f *sweepSubtitleFixture) tearDown(id string) {
	f.t.Helper()
	if err := f.admin.RecordHistory(f.t.Context(), AdminPlaybackHistoryEntry{SessionID: id, UserID: f.account, ProfileID: "p-1",
		MediaFileID: 42, PlayMethod: "direct_play", StartedAt: f.started.Format(time.RFC3339Nano),
		EndedAt: f.teardownEnd.Format(time.RFC3339Nano), Subtitle: sweepRecordedSubtitle}); err != nil {
		f.t.Fatal(err)
	}
}

// sync leaves a live row that synced the later subtitle at position, after
// the teardown.
func (f *sweepSubtitleFixture) sync(id string, position float64) {
	f.t.Helper()
	if _, err := f.pool.Exec(f.t.Context(), `INSERT INTO playback_sessions_sync (session_id, user_id, profile_id, media_file_id, started_at, last_sync_at, position_seconds, subtitle)
		VALUES ($1, $2, 'p-1', 42, $3, $4, $5, $6)`, id, f.account, f.started, f.started.Add(40*time.Minute), position, sweepLaterSubtitle); err != nil {
		f.t.Fatal(err)
	}
}

// sweep ends the play and reads the subtitle and end its history row holds.
func (f *sweepSubtitleFixture) sweep(id string) (*playback.SessionSubtitle, time.Time) {
	f.t.Helper()
	f.h.endLifecycleWith(f.t.Context(), f.pool, id, PlaybackEndExpired, time.Now(), nil)
	var got *playback.SessionSubtitle
	var endedAt time.Time
	if err := f.pool.QueryRow(f.t.Context(), `SELECT subtitle, ended_at FROM admin_playback_history WHERE session_id=$1`, id).Scan(&got, &endedAt); err != nil {
		f.t.Fatal(err)
	}
	return got, endedAt
}

// TestLifecycleSweepKeepsARecordedSubtitleDB pins that a sweep ending a play
// whose attempt is gone orders the subtitle it read from the play's start row
// by when the play started: it never replaces the subtitle a finalization
// recorded, with or without the start's facts, nor moves the end to sweep
// time. A play the sweep is the first to record still gets the start's
// subtitle.
func TestLifecycleSweepKeepsARecordedSubtitleDB(t *testing.T) {
	f := newSweepSubtitleFixture(t)
	for name, withFacts := range map[string]bool{"start row": true, "start row without facts": false} {
		id := f.start(withFacts)
		f.tearDown(id)
		if got, endedAt := f.sweep(id); !reflect.DeepEqual(got, sweepRecordedSubtitle) || !endedAt.Equal(f.teardownEnd) {
			t.Errorf("%s: swept play = subtitle %+v ended %v; want the recorded %+v ended %v", name, got, endedAt, sweepRecordedSubtitle, f.teardownEnd)
		}
	}
	if got, _ := f.sweep(f.start(true)); !reflect.DeepEqual(got, sweepStartSubtitle) {
		t.Errorf("first record of a swept play = subtitle %+v, want the start's %+v", got, sweepStartSubtitle)
	}
}

// TestLifecycleSweepTakesALaterSyncedSubtitleDB pins that a live row synced
// after a finalization recorded the play replaces its subtitle when the sweep
// ends it: without moving the end when the play got no further, and on a
// row recorded before the subtitle had its own order when it did.
func TestLifecycleSweepTakesALaterSyncedSubtitleDB(t *testing.T) {
	f := newSweepSubtitleFixture(t)
	// The play came back under the same session, switched subtitles again
	// and synced that before its server went away.
	resumed := f.start(true)
	f.tearDown(resumed)
	f.sync(resumed, 0)
	if got, endedAt := f.sweep(resumed); !reflect.DeepEqual(got, sweepLaterSubtitle) || !endedAt.Equal(f.teardownEnd) {
		t.Errorf("swept resumed play = subtitle %+v ended %v; want the live row's %+v ended %v", got, endedAt, sweepLaterSubtitle, f.teardownEnd)
	}
	// Recorded before the subtitle had its own order, then got further.
	beforeOrder := f.start(true)
	if _, err := f.pool.Exec(t.Context(), `INSERT INTO admin_playback_history(session_id,user_id,profile_id,media_file_id,play_method,started_at,ended_at,watched_seconds,subtitle)
		VALUES($1,$2,'p-1',42,'direct_play',$3,$4,300,$5)`, beforeOrder, f.account, f.started, f.teardownEnd, sweepRecordedSubtitle); err != nil {
		t.Fatal(err)
	}
	f.sync(beforeOrder, 400)
	if got, _ := f.sweep(beforeOrder); !reflect.DeepEqual(got, sweepLaterSubtitle) {
		t.Errorf("swept play recorded before subtitle ordering = subtitle %+v, want the live row's %+v", got, sweepLaterSubtitle)
	}
}
