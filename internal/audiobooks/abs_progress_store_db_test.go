package audiobooks

import (
	"context"
	"encoding/json"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// TestABSPlaybackProgressDB pins how Audiobookshelf playback saves progress:
// the first sync of a stream creates the row with the book's duration, a
// later sync moves it back as well as forward, the finish threshold and
// un-finishing follow Audiobookshelf, a play that began before a reset cannot
// bring the progress back, concurrent first syncs leave one row, the emitted
// progress id resolves to its book for its profile only, a late offline
// upload does not overwrite newer progress, and a late native completion does
// not finish a book marked not finished since. It also pins the session row a
// play stores and the open state syncs and closes depend on.
func TestABSPlaybackProgressDB(t *testing.T) {
	f := newProgressFixture(t)
	t.Run("first sync creates progress and a rewind is kept", f.testFirstSyncAndRewind)
	t.Run("finish threshold and un-finishing", f.testFinishing)
	t.Run("a play begun before a reset does not bring progress back", f.testReset)
	t.Run("concurrent first syncs leave one row", f.testConcurrentFirstSyncs)
	t.Run("progress id resolves for its profile only", f.testProgressID)
	t.Run("a late offline upload does not overwrite newer progress", f.testLateUpload)
	t.Run("offline uploads compare with the time progress was written", f.testUploadWriteTimes)
	t.Run("a late native completion does not undo un-finishing", f.testLateNativeCompletion)
	t.Run("session row keeps its play details and open state", f.testSessionRow)
}

// progressTestDuration is every test book's duration.
const progressTestDuration = 3600.0

type progressFixture struct {
	pool    *pgxpool.Pool
	store   *ABSProgressStore
	account int
	uid     string
	profile string
	unique  string
}

func newProgressFixture(t *testing.T) *progressFixture {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	f := &progressFixture{profile: "p-1", unique: "abs-progress-" + uuid.NewString()}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	f.pool, f.store = pool, &ABSProgressStore{Pool: pool}
	if err := pool.QueryRow(t.Context(), `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, f.unique).Scan(&f.account); err != nil {
		t.Fatal(err)
	}
	f.uid = strconv.Itoa(f.account)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id=$1`, f.account)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1`, f.unique+"%")
	})
	return f
}

func (f *progressFixture) newBook(t *testing.T) string {
	t.Helper()
	id := f.unique + "-" + uuid.NewString()
	if _, err := f.pool.Exec(t.Context(), `INSERT INTO media_items(content_id,type,title) VALUES($1,'audiobook','Book')`, id); err != nil {
		t.Fatal(err)
	}
	return id
}

// apply applies a patch for the fixture's profile.
func (f *progressFixture) apply(t *testing.T, book string, p abs.ProgressPatch) *abs.ProgressRow {
	t.Helper()
	p.UserID, p.ProfileID, p.ContentID = f.uid, f.profile, book
	row, err := f.store.ApplyProgress(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	return row
}

// sync applies a stream sync like mirrorSessionSync does.
func (f *progressFixture) sync(t *testing.T, book string, position float64, sessionStart time.Time) *abs.ProgressRow {
	t.Helper()
	duration := progressTestDuration
	return f.apply(t, book, abs.ProgressPatch{CurrentTime: &position, Duration: &duration, NotResetSince: sessionStart})
}

func (f *progressFixture) get(t *testing.T, book string) *abs.ProgressRow {
	t.Helper()
	row, err := f.store.GetProgress(t.Context(), f.uid, f.profile, book)
	if err != nil {
		t.Fatal(err)
	}
	return row
}

func (f *progressFixture) testFirstSyncAndRewind(t *testing.T) {
	book := f.newBook(t)
	start := time.Now()
	f.sync(t, book, 1500, start)
	if got := f.get(t, book); got == nil || got.CurrentSeconds != 1500 || got.DurationSeconds != progressTestDuration || got.IsFinished {
		t.Fatalf("after first sync = %+v; want position 1500 of %v", got, progressTestDuration)
	}
	f.sync(t, book, 10, start)
	if got := f.get(t, book); got == nil || got.CurrentSeconds != 10 {
		t.Fatalf("after rewind = %+v; want position 10", got)
	}
}

func (f *progressFixture) testFinishing(t *testing.T) {
	book := f.newBook(t)
	start := time.Now()
	f.sync(t, book, 100, start)
	f.sync(t, book, progressTestDuration-5, start)
	if got := f.get(t, book); got == nil || !got.IsFinished || got.CurrentSeconds != 0 || got.ProgressPct != 1 {
		t.Fatalf("within the finish threshold = %+v; want finished", got)
	}
	// Listening again from the middle un-finishes the book.
	f.sync(t, book, 200, start)
	if got := f.get(t, book); got == nil || got.IsFinished || got.CurrentSeconds != 200 {
		t.Fatalf("re-listen = %+v; want unfinished at 200", got)
	}
	// Marking finished and then not finished leaves it at 0: un-finishing
	// ignores the payload's position.
	yes, no, at := true, false, 900.0
	f.apply(t, book, abs.ProgressPatch{IsFinished: &yes})
	f.apply(t, book, abs.ProgressPatch{IsFinished: &no, CurrentTime: &at})
	if got := f.get(t, book); got == nil || got.IsFinished || got.CurrentSeconds != 0 {
		t.Fatalf("finish then un-finish = %+v; want unfinished at 0", got)
	}
}

func (f *progressFixture) testReset(t *testing.T) {
	book := f.newBook(t)
	before := time.Now()
	f.sync(t, book, 300, before)
	if err := f.store.DeleteProgress(t.Context(), f.uid, f.profile, book); err != nil {
		t.Fatal(err)
	}
	if row := f.sync(t, book, 320, before); row != nil || f.get(t, book) != nil {
		t.Fatalf("sync of a play begun before the reset = %+v; want no progress", row)
	}
	f.sync(t, book, 40, time.Now())
	if got := f.get(t, book); got == nil || got.CurrentSeconds != 40 {
		t.Fatalf("sync of a play begun after the reset = %+v; want position 40", got)
	}
	var visible bool
	if err := f.pool.QueryRow(t.Context(), `SELECT p.updated_at > h.hidden_before
		FROM user_watch_progress p JOIN user_history_hidden_items h USING (user_id, profile_id, media_item_id)
		WHERE p.user_id=$1 AND p.profile_id=$2 AND p.media_item_id=$3`, f.account, f.profile, book).Scan(&visible); err != nil || !visible {
		t.Fatalf("progress after the reset is hidden from native reads (%v)", err)
	}
}

func (f *progressFixture) testConcurrentFirstSyncs(t *testing.T) {
	book := f.newBook(t)
	start := time.Now()
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := range 8 {
		wg.Go(func() {
			position, duration := float64(100+i), progressTestDuration
			_, err := f.store.ApplyProgress(t.Context(), abs.ProgressPatch{
				UserID: f.uid, ProfileID: f.profile, ContentID: book, CurrentTime: &position, Duration: &duration, NotResetSince: start,
			})
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	var rows int
	if err := f.pool.QueryRow(t.Context(), `SELECT COUNT(*) FROM user_watch_progress WHERE user_id=$1 AND media_item_id=$2`, f.account, book).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("rows = %d (%v); want 1", rows, err)
	}
	if got := f.get(t, book); got == nil || got.CurrentSeconds < 100 || got.CurrentSeconds > 107 || got.DurationSeconds != progressTestDuration {
		t.Fatalf("after concurrent syncs = %+v; want one of their positions", got)
	}
}

func (f *progressFixture) testProgressID(t *testing.T) {
	book := f.newBook(t)
	f.sync(t, book, 60, time.Now())
	id := abs.ProgressID(f.uid, f.profile, book)
	if got, err := f.store.ResolveProgressID(t.Context(), f.uid, f.profile, id); err != nil || got != book {
		t.Fatalf("resolve = %q, %v; want %q", got, err, book)
	}
	if got, err := f.store.ResolveProgressID(t.Context(), f.uid, "p-2", id); err != nil || got != "" {
		t.Fatalf("resolve for another profile = %q, %v; want none", got, err)
	}
}

func (f *progressFixture) testLateUpload(t *testing.T) {
	book := f.newBook(t)
	f.sync(t, book, 500, time.Now())
	position, duration := 50.0, progressTestDuration
	if row := f.apply(t, book, abs.ProgressPatch{
		CurrentTime: &position, Duration: &duration, LastUpdate: time.Now().Add(-time.Hour), SkipIfStoredNewer: true,
	}); row != nil {
		t.Fatalf("stale upload = %+v; want skipped", row)
	}
	if got := f.get(t, book); got == nil || got.CurrentSeconds != 500 {
		t.Fatalf("after stale upload = %+v; want position 500", got)
	}
}

// testUploadWriteTimes verifies offline sync ordering: the first upload keeps
// its session's updatedAt so a newer offline session uploaded second still
// advances progress, while an older out-of-order upload is skipped.
func (f *progressFixture) testUploadWriteTimes(t *testing.T) {
	book := f.newBook(t)
	upload := func(position float64, updated time.Time) *abs.ProgressRow {
		t.Helper()
		duration := progressTestDuration
		return f.apply(t, book, abs.ProgressPatch{
			CurrentTime: &position, Duration: &duration, LastUpdate: updated, NotResetSince: updated, SkipIfStoredNewer: true,
		})
	}
	written := time.Now().Truncate(time.Microsecond)
	firstAt := written.Add(-2 * time.Hour)
	if row := upload(145, firstAt); row == nil || !row.UpdatedAt.Equal(firstAt) {
		t.Fatalf("first upload = %+v; want updatedAt %v", row, firstAt)
	}
	secondAt := written.Add(-time.Hour)
	if row := upload(175, secondAt); row == nil || !row.UpdatedAt.Equal(secondAt) {
		t.Fatalf("newer second offline upload = %+v; want progress updated at %v", row, secondAt)
	}
	if row := upload(160, written.Add(-90*time.Minute)); row != nil {
		t.Fatalf("older out-of-order upload = %+v; want skipped", row)
	}
	later := written.Add(-10 * time.Minute)
	if row := upload(200, later); row == nil || !row.UpdatedAt.Equal(later) {
		t.Fatalf("upload of a newer session = %+v; want progress updated at its updatedAt", row)
	}
	if got := f.get(t, book); got == nil || got.CurrentSeconds != 200 || !got.UpdatedAt.Equal(later) {
		t.Fatalf("progress = %+v; want 200 s as of %v", got, later)
	}
}

// Un-finishing raises no history cutoff, so the native offline-sync latch has to
// leave audiobooks alone.
func (f *progressFixture) testLateNativeCompletion(t *testing.T) {
	book := f.newBook(t)
	finishedAt := time.Now().Add(-time.Hour)
	yes, no := true, false
	f.apply(t, book, abs.ProgressPatch{IsFinished: &yes})
	f.apply(t, book, abs.ProgressPatch{IsFinished: &no})
	native, err := pgstore.NewPostgresProvider(f.pool).ForUser(t.Context(), f.account)
	if err != nil {
		t.Fatal(err)
	}
	if latched, err := native.LatchCompletion(t.Context(), f.profile, book, finishedAt); err != nil || latched {
		t.Fatalf("late completion = %v, %v; want it ignored", latched, err)
	}
	if got := f.get(t, book); got == nil || got.IsFinished {
		t.Fatalf("after a late completion = %+v; want unfinished", got)
	}
}

func (f *progressFixture) testSessionRow(t *testing.T) {
	book := f.newBook(t)
	sessions := &ABSPlaybackSessionStore{Pool: f.pool}
	id := uuid.NewString()
	if err := sessions.InsertPlaybackSession(t.Context(), abs.ABSPlaybackSession{
		ID: id, UserID: f.uid, ProfileID: f.profile, ContentID: book, CurrentPositionSeconds: 42,
		LibraryID: "7", DeviceInfo: json.RawMessage(`{"id":"d-1","deviceId":"phone","clientName":"Abs Android"}`),
		MediaPlayer: "exo-player", DurationSeconds: progressTestDuration,
	}); err != nil {
		t.Fatal(err)
	}
	got, err := sessions.GetPlaybackSession(t.Context(), id)
	if err != nil || got.LibraryID != "7" || got.MediaPlayer != "exo-player" || got.StartTimeSeconds != 42 ||
		got.DurationSeconds != progressTestDuration || len(got.DeviceInfo) == 0 {
		t.Fatalf("session = %+v, %v; want its play details", got, err)
	}
	listed := func() int {
		t.Helper()
		_, total, err := sessions.ListListeningSessions(t.Context(), abs.ListeningSessionQuery{UserID: f.uid, ProfileID: f.profile, ContentID: book})
		if err != nil {
			t.Fatal(err)
		}
		return total
	}
	if n := listed(); n != 0 {
		t.Fatalf("listening sessions before any listening = %d; want 0", n)
	}
	if open, err := sessions.SyncPlaybackSession(t.Context(), id, 60, 18); err != nil || !open {
		t.Fatalf("sync open session = %v, %v; want open", open, err)
	}
	if n := listed(); n != 1 {
		t.Fatalf("listening sessions after listening = %d; want 1", n)
	}
	if closed, err := sessions.ClosePlaybackSession(t.Context(), id, nil); err != nil || !closed {
		t.Fatalf("close = %v, %v", closed, err)
	}
	if open, err := sessions.SyncPlaybackSession(t.Context(), id, 70, 5); err != nil || open {
		t.Fatalf("sync after close = %v, %v; want not open", open, err)
	}
}
