package recommendations

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	taskrepository "github.com/Silo-Server/silo-server/internal/taskmanager/repository"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// Two workers on separate pools stand in for two API servers sharing one
// database: while one runs a job the other skips it, and only finished runs
// are recorded in task_executions.
func TestRecommendationJobRunsOnOneServerPostgres(t *testing.T) {
	pool := newEngineTestPool(t)
	ctx := t.Context()
	otherPool, err := pgxpool.New(ctx, os.Getenv("SILO_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(otherPool.Close)

	var lastID int64
	if err := pool.QueryRow(ctx, `SELECT COALESCE(MAX(id), 0) FROM task_executions`).Scan(&lastID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM task_executions WHERE id > $1 AND task_key LIKE 'recommendations.%'`, lastID)
	})

	serverA := newJobTestWorker(pgJobLocker{pool: pool}, taskrepository.NewPgExecutionRepository(pool))
	serverB := newJobTestWorker(pgJobLocker{pool: otherPool}, taskrepository.NewPgExecutionRepository(otherPool))

	started := make(chan struct{})
	finish := make(chan struct{})
	doneA := make(chan error, 1)
	go func() {
		doneA <- serverA.runJob(job{name: JobCowatch, timeout: time.Minute, run: func(context.Context, clusterLock) (jobResult, error) {
			close(started)
			<-finish
			return countsResult{Done: 1}, nil
		}}, false)
	}()
	select {
	case <-started:
	case err := <-doneA:
		t.Fatalf("server A did not start the job: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("server A did not start the job")
	}

	ranB := false
	err = serverB.runJob(job{name: JobCowatch, timeout: time.Minute, run: func(context.Context, clusterLock) (jobResult, error) {
		ranB = true
		return countsResult{}, nil
	}}, false)
	if !errors.Is(err, ErrJobRunningElsewhere) || ranB {
		t.Fatalf("server B while A runs: err=%v ran=%v; want ErrJobRunningElsewhere", err, ranB)
	}
	// Other jobs are not blocked by this one.
	if err := serverB.runJob(job{name: JobTasteProfiles, timeout: time.Minute, run: func(context.Context, clusterLock) (jobResult, error) {
		return countsResult{}, nil
	}}, false); err != nil {
		t.Fatalf("a different job on server B: %v", err)
	}

	close(finish)
	if err := <-doneA; err != nil {
		t.Fatalf("server A run: %v", err)
	}
	// A released the lock when its run returned, so B can take the job now.
	if err := serverB.runJob(job{name: JobCowatch, timeout: time.Minute, run: func(context.Context, clusterLock) (jobResult, error) {
		ranB = true
		return countsResult{Done: 4, Failed: 2}, errors.New("co-watch upsert failed")
	}}, false); err != nil || !ranB {
		t.Fatalf("server B after A finished: err=%v ran=%v", err, ranB)
	}

	rows, err := pool.Query(ctx, `
		SELECT status, COALESCE(error_message, ''), result_data::text
		FROM task_executions
		WHERE id > $1 AND task_key = $2
		ORDER BY id`, lastID, cowatchTaskKey)
	if err != nil {
		t.Fatal(err)
	}
	type recorded struct{ status, errMsg, data string }
	var runs []recorded
	for rows.Next() {
		var r recorded
		if err := rows.Scan(&r.status, &r.errMsg, &r.data); err != nil {
			t.Fatal(err)
		}
		runs = append(runs, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := []recorded{
		{runStatusCompleted, "", `{"done": 1, "failed": 0}`},
		{runStatusFailed, "co-watch upsert failed", `{"done": 4, "failed": 2}`},
	}
	if len(runs) != len(want) {
		t.Fatalf("recorded co-watch runs = %+v, want %+v (the skipped run must not be recorded)", runs, want)
	}
	for i := range want {
		if runs[i] != want[i] {
			t.Fatalf("run %d = %+v, want %+v", i, runs[i], want[i])
		}
	}

	last, err := serverA.LastRuns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if run := last[JobCowatch].Full; run == nil || run.Status != runStatusFailed || run.ErrorMessage != "co-watch upsert failed" {
		t.Fatalf("last co-watch run = %+v", run)
	}
	if run := last[JobTasteProfiles].Full; run == nil || run.Status != runStatusCompleted {
		t.Fatalf("last taste profile run = %+v", run)
	}
}

// The scheduled taste job skips a profile another server holds: it read its
// signals earlier than that holder and could overwrite the newer taste
// profile. The skipped profile is marked stale, and a later run with the lock
// free rebuilds it.
func TestTasteProfileJobSkipsAProfileRefreshingElsewherePostgres(t *testing.T) {
	pool := newEngineTestPool(t)
	ctx := t.Context()
	userID, profile := newTasteTestAccount(t, pool, "taste-job-busy-")
	repo := NewRepo(pool)
	stored := time.Now().Add(-time.Hour).UTC().Truncate(time.Microsecond)
	if err := repo.UpsertTasteProfile(ctx, userID, profile, axisVector(1800, nil), tasteTerms{}, map[string]int{}, "", stored); err != nil {
		t.Fatal(err)
	}
	updatedAt := func() time.Time {
		t.Helper()
		var at time.Time
		if err := pool.QueryRow(ctx, `SELECT updated_at FROM user_taste_profiles WHERE user_id = $1 AND profile_id = $2`, userID, profile).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at.UTC()
	}
	engine := NewEngine(pool, catalog.NewRatingsRepo(pool), catalog.NewItemRepository(pool), nil, pgstore.NewPostgresProvider(pool), config.RecommendationsConfig{})

	busy := newJobTestWorker(&keyedLocker{held: map[int64]bool{profileRefreshLock(userID, profile): true}}, nil)
	busy.engine = engine
	busy.staleMarker = engine.repo
	res, err := busy.doTasteProfiles(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Busy < 1 || !updatedAt().Equal(stored) {
		t.Fatalf("taste job with the profile locked elsewhere: busy %d, updated_at %v; want it skipped and left at %v", res.Busy, updatedAt(), stored)
	}
	// The holder may be the cache job, which does not rebuild the taste
	// profile, so the skipped profile is left for the stale sweep.
	var pending bool
	if err := pool.QueryRow(ctx, `SELECT stale_at > updated_at FROM user_taste_profiles WHERE user_id = $1 AND profile_id = $2`, userID, profile).Scan(&pending); err != nil || !pending {
		t.Fatalf("skipped profile pending = %v, %v; want it marked stale", pending, err)
	}

	free := newJobTestWorker(&fakeLocker{}, nil)
	free.engine = engine
	if _, err := free.doTasteProfiles(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if updatedAt().Equal(stored) {
		t.Fatal("taste job with the lock free did not rebuild the profile")
	}
}

// A job whose lock session dies stops instead of failing every remaining
// profile without its cluster lock, which another server may now hold.
func TestTasteProfileJobStopsWhenItsLockSessionDiesPostgres(t *testing.T) {
	pool := newEngineTestPool(t)
	ctx := t.Context()
	repo := NewRepo(pool)
	for _, name := range []string{"lock-lost-a-", "lock-lost-b-"} {
		userID, profile := newTasteTestAccount(t, pool, name)
		if err := repo.UpsertTasteProfile(ctx, userID, profile, axisVector(1800, nil), tasteTerms{}, map[string]int{}, "", time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	// A key of its own, so the test never contends with a real job's lock.
	const lockLostTestKey int64 = 0x53494C4F4C4F5354 // "SILOLOST"
	held, acquired, err := pgJobLocker{pool: pool}.TryLock(ctx, lockLostTestKey)
	if err != nil || !acquired {
		t.Fatalf("TryLock = (%v, %v), want acquired", acquired, err)
	}
	defer held.Release()
	var pid int
	if err := held.(pgClusterLock).lock.Conn().QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `SELECT pg_terminate_backend($1)`, pid); err != nil {
		t.Fatal(err)
	}

	w := newJobTestWorker(&fakeLocker{}, nil)
	w.engine = NewEngine(pool, catalog.NewRatingsRepo(pool), catalog.NewItemRepository(pool), nil, pgstore.NewPostgresProvider(pool), config.RecommendationsConfig{})
	res, err := w.doTasteProfiles(ctx, held)
	if !errors.Is(err, errJobLockLost) {
		t.Fatalf("taste job error = %v, want errJobLockLost", err)
	}
	if res.Profiles < 2 || res.Remaining != res.Profiles || res.Failed != 0 {
		t.Fatalf("taste job = %+v, want it stopped at the first profile", res)
	}
}
