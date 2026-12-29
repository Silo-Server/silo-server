package audiobooks

import (
	"context"
	"encoding/json"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
)

// reportedPlayTestDB is an account and an audiobook to report plays of.
func reportedPlayTestDB(t *testing.T) (context.Context, *pgxpool.Pool, int, string) {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	unique := "abs-report-" + uuid.NewString()
	var account int
	if err := pool.QueryRow(ctx, `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, unique).Scan(&account); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO media_items(content_id,type,title) VALUES($1,'audiobook','Book')`, unique); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM abs_playback_sessions WHERE user_id=$1`, account)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id=$1`, unique)
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id=$1`, account)
	})
	return ctx, pool, account, unique
}

// TestLocalSessionUploadsRecordEachSessionOnceDB pins how synced local
// sessions become session rows: an upload adds one closed, report-only row
// under the client's id with the session's details and times; a resent copy
// grows that row, and an older copy arriving late leaves it; an upload of a
// session first seen live lands on its reported play, which stays open on
// its report times; and an id that is another profile's session is refused
// and left as it is.
func TestLocalSessionUploadsRecordEachSessionOnceDB(t *testing.T) {
	ctx, pool, account, unique := reportedPlayTestDB(t)
	f := &localSessionFixture{
		pool: pool, store: &ABSPlaybackSessionStore{Pool: pool}, account: account, uid: strconv.Itoa(account), book: unique,
		started: time.Now().Add(-26 * time.Hour).Truncate(time.Millisecond),
	}
	t.Run("an upload is one row, grown by a resent copy", f.testUploadAndResend)
	t.Run("an upload of a session first seen live lands on its play", f.testLiveThenUploaded)
	t.Run("another profile's session id is refused", f.testAnotherProfilesID)
	listed, total, err := f.store.ListListeningSessions(ctx, abs.ListeningSessionQuery{UserID: f.uid, ProfileID: "p-1"})
	if err != nil || total != 2 || listed[0].ID != f.liveID || listed[1].ID != "offline-1" {
		t.Fatalf("listening sessions = %+v (%d), %v; want the uploaded sessions, latest first", listed, total, err)
	}
}

type localSessionFixture struct {
	pool    *pgxpool.Pool
	store   *ABSPlaybackSessionStore
	account int
	uid     string
	book    string
	started time.Time
	liveID  string // the reported play the live session started
}

// localSessionDetails are every uploaded test session's details.
var localSessionDetails = abs.LocalSessionDetails{
	LibraryID: "7", DeviceInfo: json.RawMessage(`{"id":"d-1","deviceId":"phone-1","clientName":"Abs Android"}`),
	MediaPlayer: "exo-player", PlayMethod: abs.PlayMethodLocal, StartTimeSeconds: 100.5, DurationSeconds: 3600,
}

// upload records a local session of the fixture's book for profile and
// reports whether it was recorded.
func (f *localSessionFixture) upload(t *testing.T, profile, id string, listening, position float64, updated time.Time) bool {
	t.Helper()
	owned, err := f.store.RecordLocalSession(t.Context(), abs.LocalSession{
		UserID: f.uid, ProfileID: profile, ID: id, ContentID: f.book, PositionSeconds: position, ListeningSeconds: listening,
		StartedAt: f.started, UpdatedAt: updated, Details: localSessionDetails,
	})
	if err != nil {
		t.Fatal(err)
	}
	return owned
}

// rows counts the account's rows for a client session.
func (f *localSessionFixture) rows(t *testing.T, clientSession string) int {
	t.Helper()
	var n int
	if err := f.pool.QueryRow(t.Context(), `SELECT COUNT(*) FROM abs_playback_sessions WHERE user_id = $1 AND (id = $2 OR client_session_id = $2)`,
		f.account, clientSession).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (f *localSessionFixture) get(t *testing.T, id string) abs.ABSPlaybackSession {
	t.Helper()
	got, err := f.store.GetPlaybackSession(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func (f *localSessionFixture) testUploadAndResend(t *testing.T) {
	updated := f.started.Add(10 * time.Minute)
	if !f.upload(t, "p-1", "offline-1", 37.25, 137.75, updated) {
		t.Fatal("upload refused")
	}
	got := f.get(t, "offline-1")
	d := localSessionDetails
	if !got.ReportOnly || got.ClosedAt == nil || got.TimeListeningSeconds != 37 || got.CurrentPositionSeconds != 137.75 ||
		!got.StartedAt.Equal(f.started) || !got.LastSyncAt.Equal(updated) {
		t.Fatalf("uploaded session = %+v; want a closed report-only row with the session's listening, position and times", got)
	}
	if got.PlayMethod != d.PlayMethod || got.MediaPlayer != d.MediaPlayer || got.LibraryID != d.LibraryID || len(got.DeviceInfo) == 0 ||
		got.StartTimeSeconds != d.StartTimeSeconds || got.DurationSeconds != d.DurationSeconds {
		t.Fatalf("uploaded session = %+v; want its details", got)
	}
	updated = updated.Add(30 * time.Second)
	f.upload(t, "p-1", "offline-1", 60.5, 161, updated)
	f.upload(t, "p-1", "offline-1", 50, 150, updated.Add(-15*time.Second)) // an older copy, late
	if got := f.get(t, "offline-1"); got.TimeListeningSeconds != 60 || got.CurrentPositionSeconds != 161 ||
		!got.LastSyncAt.Equal(updated) || f.rows(t, "offline-1") != 1 {
		t.Fatalf("resent session = %+v (%d rows); want one row at 161 s with 60 s listened", got, f.rows(t, "offline-1"))
	}
}

func (f *localSessionFixture) testLiveThenUploaded(t *testing.T) {
	// The client reported the session live from a running total of 15 s.
	live, err := f.store.StartReportedPlay(t.Context(), abs.ReportedPlay{
		UserID: f.uid, ProfileID: "p-1", ClientSessionID: "live-1", ContentID: f.book, PositionSeconds: 20, ListeningSeconds: 15,
	}, uuid.NewString(), 10)
	if err != nil || live.ID == "" {
		t.Fatalf("start reported play = %+v, %v", live, err)
	}
	f.liveID = live.ID
	before := f.get(t, live.ID)
	if !f.upload(t, "p-1", "live-1", 75, 80, time.Now()) {
		t.Fatal("upload of a session first seen live refused")
	}
	got := f.get(t, live.ID)
	if f.rows(t, "live-1") != 1 || got.TimeListeningSeconds != 60 || got.CurrentPositionSeconds != 80 {
		t.Fatalf("live then uploaded = %+v (%d rows); want its reported play with 60 s listened", got, f.rows(t, "live-1"))
	}
	if got.ClosedAt != nil || !got.LastSyncAt.Equal(before.LastSyncAt) || got.LibraryID != "7" || got.MediaPlayer != "exo-player" {
		t.Fatalf("live then uploaded = %+v; want the play open on its report times, with the session's details", got)
	}
}

func (f *localSessionFixture) testAnotherProfilesID(t *testing.T) {
	updated := f.started.Add(time.Hour)
	if !f.upload(t, "p-2", "theirs", 30, 40, updated) {
		t.Fatal("upload refused")
	}
	if f.upload(t, "p-1", "theirs", 90, 200, updated.Add(time.Minute)) {
		t.Fatal("upload of another profile's session was recorded")
	}
	if got := f.get(t, "theirs"); got.ProfileID != "p-2" || got.TimeListeningSeconds != 30 || got.CurrentPositionSeconds != 40 {
		t.Fatalf("another profile's session = %+v; want it unchanged", got)
	}
}
