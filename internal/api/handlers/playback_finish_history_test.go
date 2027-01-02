package handlers

import (
	"context"
	"errors"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/userstore"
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

// TestRecordedJellyfinPlayRefreshesProfileOnce covers two copies of one play:
// the stop records it and refreshes the profile, and the copy that expires
// later finds the play recorded and doesn't refresh it again.
func TestRecordedJellyfinPlayRefreshesProfileOnce(t *testing.T) {
	store := newPlaybackTestStore(t)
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

	assertOneCompletedPlay(t, store)
	if notifier.calls != 1 {
		t.Fatalf("profile refreshes = %d, want 1", notifier.calls)
	}
}

// TestHeartbeatThatFinishesReplacesTheHomeMarker covers a play whose stop never
// arrives: the report that marks the item watched changes the viewer's Home
// marker, and the position reports around it do not.
func TestHeartbeatThatFinishesReplacesTheHomeMarker(t *testing.T) {
	store := newPlaybackTestStore(t)
	replica := newFinishHistoryReplica(store, nil, finishHistoryFile())
	hub := evt.NewHub("node", nil)
	replica.handler.EventsHub = hub
	session := compatFinishSession()
	session.IsJellyfinCompat = false
	held := replica.holdCopy(t, session, 1800)
	for i, tc := range []struct {
		position float64
		changes  bool
	}{{1800, false}, {3500, true}, {3510, false}} {
		before := hub.UserStateMarker(1, "profile-1")
		replica.handler.persistProgress(t.Context(), held, playback.ProgressSampleV3{Sequence: int64(i + 1), Position: tc.position}, time.Now(), 0)
		if changed := hub.UserStateMarker(1, "profile-1") != before; changed != tc.changes {
			t.Errorf("report at %v: marker changed = %v, want %v", tc.position, changed, tc.changes)
		}
	}
	progress, err := store.GetProgress(t.Context(), "profile-1", "movie-1")
	if err != nil || progress == nil || !progress.Completed {
		t.Fatalf("progress = %+v, %v; want the movie watched", progress, err)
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
	// The media transport follows the latest route facts: a play that moved
	// off Silo Direct is regular, and a delayed copy from before the move
	// doesn't bring direct back.
	direct, moved := "direct-"+suffix, "moved-"+suffix
	onPath := func(id, transport string) AdminPlaybackHistoryEntry {
		return AdminPlaybackHistoryEntry{SessionID: id, MediaTransport: transport, RouteFactsRecorded: true}
	}
	finalize(300, 10*time.Minute, onPath(direct, playback.MediaTransportDirectV3))
	finalize(300, 10*time.Minute, onPath(moved, playback.MediaTransportDirectV3))
	finalize(300, 12*time.Minute, onPath(moved, playback.MediaTransportRegularV3))
	finalize(300, 11*time.Minute, onPath(moved, playback.MediaTransportDirectV3))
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
	for transport, want := range map[string]string{playback.MediaTransportDirectV3: direct, playback.MediaTransportRegularV3: moved} {
		page, err := admin.ListAdminPlaybackHistoryPage(ctx, AdminPlaybackHistoryFilter{UserID: account, MediaTransport: transport}, nil, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Items) != 1 || page.Items[0].SessionID != want || page.Items[0].MediaTransport == nil || *page.Items[0].MediaTransport != transport {
			t.Errorf("media_transport=%s lists %+v, want only %s", transport, page.Items, want)
		}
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

// originAdminStore also says whether its row is a live one or the start row.
type originAdminStore struct {
	liveRowAdminStore
	fromLiveRow bool
}

func (s *originAdminStore) LiveSessionWithOrigin(ctx context.Context, sessionID string) (*playback.Session, bool, error) {
	live, err := s.LiveSession(ctx, sessionID)
	return live, s.fromLiveRow, err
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

// A transcode a node runs keeps its encoder when this server restarts and
// rebuilds the session from the stream token, which leaves the encoder out
// (#6889). A crash leaves the live row, which names its plan. A clean shutdown
// leaves only the start row. When a later plan can have moved the transcode to
// another encoder, the name is unknown.
func TestReconstructedNodeTranscodeKeepsItsEncoder(t *testing.T) {
	for name, tc := range map[string]struct {
		plan        string
		fromLiveRow bool
		want        string
	}{
		"start row, first plan": {plan: "plan-1", want: "qsv"},
		"start row, replanned":  {plan: "plan-2"},
		"live row, its plan":    {plan: "plan-2", fromLiveRow: true, want: "qsv"},
		"live row, older plan":  {plan: "plan-3", fromLiveRow: true},
	} {
		t.Run(name, func(t *testing.T) {
			sessions := playback.NewSessionManager(0, 0)
			h := newKeyedPlaybackHandler(sessions)
			h.AdminStore = &originAdminStore{fromLiveRow: tc.fromLiveRow, liveRowAdminStore: liveRowAdminStore{live: &playback.Session{
				ID: "token-session", UserID: 7, ProfileID: "profile", PlanID: "plan-2", PlayMethod: playback.PlayTranscode, TranscodeHWAccel: "qsv",
			}}}
			replan := ""
			if tc.plan != "plan-1" {
				replan = "replan-of-" + tc.plan
			}
			plans := playback.NewMemoryPlanStoreV3()
			h.PlanStoreV3 = plans
			if err := plans.SaveAttempt(t.Context(), playback.AttemptRecordV3{
				PlaybackAttemptID: "attempt-1", SessionID: "token-session", UserID: 7, ProfileID: "profile",
				CurrentPlanID: tc.plan, CurrentReplanRequestID: replan, ExpiresAt: time.Now().Add(time.Hour),
			}); err != nil {
				t.Fatal(err)
			}
			sent := playback.NewRecipeCard(7, "profile", 9, "http://node.test", playback.TranscodeOpts{
				SessionID: "token-session", InputPath: "/media/movie.mkv", TargetCodecVideo: "h264", TargetCodecAudio: "aac",
				SegmentDuration: 2, AudioTrackIndex: -1, SubtitleTrackIndex: -1, HWAccel: "qsv",
			}).ToClaims()
			card := playback.RecipeCardFromClaims(&sent)

			got, _, _ := h.tm.LoadOrReconstructTranscode(t.Context(), sessions.GetSession, card.SessionID, 7, -1, &card)
			if got == nil {
				t.Fatal("the token's recipe was not reconstructed")
			}
			if got.TranscodeHWAccel != tc.want {
				t.Errorf("encoder = %q, want %q", got.TranscodeHWAccel, tc.want)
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

// committedPlanStore answers with one attempt, whose plan another server's
// replan committed.
type committedPlanStore struct {
	playback.PlanStoreV3
	record playback.AttemptRecordV3
}

func (s committedPlanStore) GetAttempt(context.Context, string) (*playback.AttemptRecordV3, error) {
	record := s.record
	return &record, nil
}

// A server whose copy missed a replan records the media path the replan
// committed, not the one its copy still holds.
func TestHistoryRecordsTheCommittedMediaTransport(t *testing.T) {
	admin := &liveRowAdminStore{}
	replica := newFinishHistoryReplica(newPlaybackTestStore(t), admin, finishHistoryFile())
	id := uuid.NewString()
	replica.handler.PlanStoreV3 = committedPlanStore{record: playback.AttemptRecordV3{
		SessionID: id, UserID: 1, ProfileID: "profile-1", CurrentPlanID: "plan-2",
		CurrentPlan: playback.PlanV3{PlanID: "plan-2", MediaTransport: playback.MediaTransportRegularV3},
	}}
	held := replica.holdCopy(t, playback.Session{ID: id, UserID: 1, ProfileID: "profile-1", MediaFileID: 42, MediaTransport: playback.MediaTransportDirectV3}, 1800)
	if err := replica.handler.recordAdminStopHistory(t.Context(), held, PlaybackEndStopped); err != nil {
		t.Fatal(err)
	}
	if len(admin.history) != 1 || admin.history[0].MediaTransport != playback.MediaTransportRegularV3 {
		t.Fatalf("admin history = %+v, want one regular play", admin.history)
	}
}

// TestAdminPlaybackHistorySeriesPageBudgetDB pins what one series page reads:
// one play per played episode, then at most a page of plays from a page of
// episodes, however many plays the server has. It also checks that merging the
// episodes keeps the log's order, ties included, and that the cursor continues it.
func TestAdminPlaybackHistorySeriesPageBudgetDB(t *testing.T) {
	ctx := t.Context()
	config := insightsTestPool(t).Config()
	config.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	playsRead := func() (n int) {
		t.Helper()
		exec(`SELECT pg_stat_force_next_flush()`)
		if err := pool.QueryRow(ctx, `SELECT t.seq_tup_read + (SELECT sum(idx_tup_read)::bigint FROM pg_stat_user_indexes i WHERE i.relid = t.relid)
			FROM pg_stat_user_tables t WHERE t.relid = 'admin_playback_history'::regclass`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// Nobody played most of the episodes.
	const page, played = 10, 30
	exec(`INSERT INTO episodes (content_id, series_id, season_number, episode_number) SELECT 'ep-' || e, 'show', 1, e FROM generate_series(1, 200) e`)
	from, to := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 3, 11, 0, 0, 0, 0, time.UTC)
	filter := AdminPlaybackHistoryFilter{SeriesID: "show", EndedAfter: &from, EndedBefore: &to}
	h := &AdminHandler{pool: pool}
	// With few titles, PostgreSQL finds it cheap to walk all plays by date for each
	// episode. With many, it expects few plays per episode and sorts them all.
	for _, films := range []int{2, 1000} {
		// The series was played before all films. Plays end six at a time, of six
		// different episodes.
		exec(`TRUNCATE admin_playback_history`)
		exec(`INSERT INTO admin_playback_history (session_id, user_id, profile_id, media_item_id, media_file_id, play_method, started_at, ended_at)
			SELECT md5(g::text), 1, 'p', CASE WHEN g > 1000 THEN 'ep-' || (1 + g % 30) ELSE 'film-' || g % $1::int END, 0, 'direct', now(), '2026-03-10'::timestamptz - g / 6 * interval '1 minute'
			FROM generate_series(1, 2000) g`, films)
		exec(`ANALYZE episodes, admin_playback_history`)
		var want, got []string
		if err := pool.QueryRow(ctx, `SELECT array_agg(session_id) FROM (SELECT session_id FROM admin_playback_history WHERE media_item_id LIKE 'ep-%' ORDER BY ended_at DESC, session_id DESC LIMIT $1) newest`, 2*page).Scan(&want); err != nil {
			t.Fatal(err)
		}
		var after *AdminPlaybackHistoryPageKey
		for range 2 {
			// Eight runs take the connection past the five after which a plan may
			// be kept.
			const runs = 8
			var result AdminPlaybackHistoryPage
			before := playsRead()
			for range runs {
				if result, err = h.ListAdminPlaybackHistoryPage(ctx, filter, after, page); err != nil {
					t.Fatal(err)
				}
			}
			// Ties are between six different episodes: they add up to five episodes to
			// the pick. Each index read goes at most one play past what it needs.
			const budget = 2*played + (page+1+5)*(page+1+1)
			if read := (playsRead() - before) / runs; read == 0 || read > budget {
				t.Errorf("beside %d films, a page of %d read %d plays, want at most %d", films, page, read, budget)
			}
			if len(result.Items) != page || !result.HasMore {
				t.Fatalf("page has %d plays, more=%v; want %d and more", len(result.Items), result.HasMore, page)
			}
			for _, item := range result.Items {
				got = append(got, item.SessionID)
			}
			last := result.Items[page-1]
			after = &AdminPlaybackHistoryPageKey{EndedAt: last.EndedAt, SessionID: last.SessionID}
		}
		if !slices.Equal(got, want) {
			t.Errorf("beside %d films, two pages list %v, want %v", films, got, want)
		}
	}
}
