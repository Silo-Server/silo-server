package planstore

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

const day = 24 * time.Hour

// outcomeCleanupFixture is one account and file, and the helpers that seed
// plan rows, refusal rows and history rows at an age relative to the database
// clock, which is the clock the cleanup uses.
type outcomeCleanupFixture struct {
	pool   *pgxpool.Pool
	store  *Postgres
	user   int
	file   int
	prefix string
}

func newOutcomeCleanupFixture(t *testing.T) *outcomeCleanupFixture {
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
	f := &outcomeCleanupFixture{pool: pool, store: NewPostgres(pool), prefix: "outcome-cleanup-" + uuid.NewString() + "-"}
	var folder int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name) VALUES('movies',$1) RETURNING id`, f.prefix).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, f.prefix).Scan(&f.user); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// The user cascades plan rows, refusals and history; the folder cascades the file.
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, f.user)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folder)
	})
	if err := pool.QueryRow(ctx, `INSERT INTO media_files(media_folder_id,file_path) VALUES($1,$2) RETURNING id`, folder, "/fixtures/"+f.prefix+".mkv").Scan(&f.file); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *outcomeCleanupFixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := f.pool.Exec(t.Context(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

// cursorAgo moves the cleanup cursor to a point age before the database's now.
func (f *outcomeCleanupFixture) cursorAgo(t *testing.T, age time.Duration) {
	t.Helper()
	f.exec(t, `INSERT INTO playback_plan_outcome_cleanup_cursor DEFAULT VALUES ON CONFLICT DO NOTHING`)
	f.exec(t, `UPDATE playback_plan_outcome_cleanup_cursor SET checked_to = now() - make_interval(secs => $1)`, age.Seconds())
}

// plan seeds a plan row created age ago.
func (f *outcomeCleanupFixture) plan(t *testing.T, session string, age time.Duration) {
	t.Helper()
	f.exec(t, `INSERT INTO playback_plan_outcomes(session_id, plan_id, user_id, created_at) VALUES ($1, 'plan-1', $2, now() - make_interval(secs => $3))`,
		f.prefix+session, f.user, age.Seconds())
}

func (f *outcomeCleanupFixture) history(t *testing.T, session string) {
	t.Helper()
	f.exec(t, `INSERT INTO admin_playback_history(session_id, user_id, profile_id, media_file_id, play_method, started_at, ended_at) VALUES ($1, $2, 'profile-1', $3, 'direct_play', now(), now())`,
		f.prefix+session, f.user, f.file)
}

// refusal seeds a refusal row refused age ago and returns its device model, the
// handle the test finds it by.
func (f *outcomeCleanupFixture) refusal(t *testing.T, name string, age time.Duration) string {
	t.Helper()
	model := f.prefix + name
	f.exec(t, `INSERT INTO playback_start_refusals(user_id, profile_id, media_file_id, reason, device_model, refused_at) VALUES ($1, 'profile-1', $2, 'source_unreadable', $3, now() - make_interval(secs => $4))`,
		f.user, f.file, model, age.Seconds())
	return model
}

func (f *outcomeCleanupFixture) planCount(t *testing.T, sessionLike string) int {
	t.Helper()
	var n int
	if err := f.pool.QueryRow(t.Context(), `SELECT count(*) FROM playback_plan_outcomes WHERE session_id LIKE $1`, f.prefix+sessionLike).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (f *outcomeCleanupFixture) refusalCount(t *testing.T, model string) int {
	t.Helper()
	var n int
	if err := f.pool.QueryRow(t.Context(), `SELECT count(*) FROM playback_start_refusals WHERE device_model = $1`, model).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// cursorAge reads how long before the database's now the cursor sits.
func (f *outcomeCleanupFixture) cursorAge(t *testing.T) time.Duration {
	t.Helper()
	var secs float64
	if err := f.pool.QueryRow(t.Context(), `SELECT extract(epoch FROM now() - checked_to) FROM playback_plan_outcome_cleanup_cursor`).Scan(&secs); err != nil {
		t.Fatal(err)
	}
	return time.Duration(secs * float64(time.Second))
}

func (f *outcomeCleanupFixture) cleanup(t *testing.T) {
	t.Helper()
	if _, err := f.store.CleanupExpired(t.Context(), time.Now()); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
}

// TestPlanOutcomeCleanupDB pins what the retention deletes and keeps: plan rows
// with no history row and refusal rows, both past 90 days, and nothing else;
// the cursor so each row is checked once; and the claim that one replica works
// at a time.
func TestPlanOutcomeCleanupDB(t *testing.T) {
	t.Run("only_old_orphans_and_old_refusals_go", testOnlyOldOrphansAndOldRefusalsGo)
	t.Run("the_cursor_resumes_where_the_last_run_stopped", testCursorResumes)
	t.Run("rows_tied_at_a_batch_boundary_go_together", testTiesStayInOneBatch)
	t.Run("an_emptied_cursor_table_is_restored", testEmptiedCursorIsRestored)
	t.Run("a_replica_that_cannot_take_the_cursor_does_nothing", testLockedCursorIsSkipped)
}

func testOnlyOldOrphansAndOldRefusalsGo(t *testing.T) {
	f := newOutcomeCleanupFixture(t)
	f.cursorAgo(t, 200*day)
	f.plan(t, "old-orphan", 100*day)
	f.plan(t, "old-with-history", 100*day)
	f.history(t, "old-with-history")
	f.plan(t, "recent-orphan", 10*day)
	oldRefusal := f.refusal(t, "old", 100*day)
	recentRefusal := f.refusal(t, "recent", 10*day)

	f.cleanup(t)

	for session, want := range map[string]int{"old-orphan": 0, "old-with-history": 1, "recent-orphan": 1} {
		if got := f.planCount(t, session); got != want {
			t.Errorf("plan rows for %s = %d, want %d", session, got, want)
		}
	}
	if got := f.refusalCount(t, oldRefusal); got != 0 {
		t.Errorf("old refusal rows = %d, want 0", got)
	}
	if got := f.refusalCount(t, recentRefusal); got != 1 {
		t.Errorf("recent refusal rows = %d, want 1", got)
	}
	if age := f.cursorAge(t); age < 89*day || age > 91*day {
		t.Errorf("cursor is %s behind now, want about 90 days", age)
	}

	f.cleanup(t)
	for session, want := range map[string]int{"old-with-history": 1, "recent-orphan": 1} {
		if got := f.planCount(t, session); got != want {
			t.Errorf("after a second run, plan rows for %s = %d, want %d", session, got, want)
		}
	}
}

// A row created before the cursor has been checked and is not looked at again,
// and a row after it is: the cursor is where a run starts.
func testCursorResumes(t *testing.T) {
	f := newOutcomeCleanupFixture(t)
	f.cursorAgo(t, 120*day)
	f.plan(t, "before-cursor", 150*day)
	f.plan(t, "after-cursor", 100*day)

	f.cleanup(t)

	if got := f.planCount(t, "before-cursor"); got != 1 {
		t.Errorf("a row before the cursor: %d rows, want it left alone", got)
	}
	if got := f.planCount(t, "after-cursor"); got != 0 {
		t.Errorf("a row after the cursor: %d rows, want it deleted", got)
	}
}

// A batch ends at the created_at of its 5,000th row. Rows sharing that
// timestamp belong to the same batch; a cleanup that cut at 5,000 rows would
// leave the rest behind the cursor for good.
func testTiesStayInOneBatch(t *testing.T) {
	f := newOutcomeCleanupFixture(t)
	f.cursorAgo(t, 101*day)
	f.exec(t, `INSERT INTO playback_plan_outcomes(session_id, plan_id, user_id, created_at)
		SELECT $1::text || g::text, 'plan-1', $2, now() - make_interval(days => 100) FROM generate_series(1, $3::int) g`,
		f.prefix+"tie-", f.user, outcomeCleanupBatch+2)

	f.cleanup(t)

	if got := f.planCount(t, "tie-%"); got != 0 {
		t.Errorf("%d tied rows left after the cleanup, want 0", got)
	}
}

// The migration inserts the cursor's one row. If it is ever gone, the cleanup
// restores it instead of treating the empty table as another replica at work.
func testEmptiedCursorIsRestored(t *testing.T) {
	f := newOutcomeCleanupFixture(t)
	f.cursorAgo(t, 200*day)
	f.plan(t, "old-orphan", 100*day)
	f.exec(t, `DELETE FROM playback_plan_outcome_cleanup_cursor`)

	f.cleanup(t)

	if got := f.planCount(t, "old-orphan"); got != 0 {
		t.Errorf("old orphan rows = %d, want 0 after the cursor row was restored", got)
	}
}

// While another replica holds the cursor row, a second one returns at once and
// deletes nothing, so two replicas never check the same rows.
func testLockedCursorIsSkipped(t *testing.T) {
	f := newOutcomeCleanupFixture(t)
	f.cursorAgo(t, 200*day)
	f.plan(t, "old-orphan", 100*day)
	other, err := f.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Rollback(context.Background()) }()
	if _, err := other.Exec(t.Context(), `SELECT 1 FROM playback_plan_outcome_cleanup_cursor FOR UPDATE`); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, err := f.store.CleanupExpired(ctx, time.Now()); err != nil {
		t.Fatalf("cleanup against a held cursor: %v", err)
	}

	if got := f.planCount(t, "old-orphan"); got != 1 {
		t.Errorf("old orphan rows = %d, want 1: the replica without the cursor must not delete", got)
	}
}
