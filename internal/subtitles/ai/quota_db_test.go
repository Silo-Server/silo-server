package ai

import (
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/ai/jobrunner"
)

// A translate job that fails or is canceled at progress 0 may already have
// made billed model calls, so the hourly cap counts it. Only a job known to
// have stopped before it started is refunded.
func TestTranslateQuotaCountsBilledFailuresPostgres(t *testing.T) {
	dsn := os.Getenv("SILO_SUBTITLE_STORAGE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_SUBTITLE_STORAGE_TEST_DATABASE_URL must name a disposable PostgreSQL test database")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	// Temporary tables shadow the real ones for this connection only.
	if _, err := pool.Exec(t.Context(), `
CREATE TEMP TABLE subtitle_ai_jobs (
	id bigserial PRIMARY KEY, media_file_id int, kind text, source_index int, source_language text,
	target_language text, engine text, model text, status text, progress float8, progress_message text,
	result_subtitle_id int, error_message text DEFAULT '', idempotency_key text, requested_by int,
	start_guarded boolean NOT NULL DEFAULT false,
	created_at timestamptz DEFAULT now(), updated_at timestamptz DEFAULT now(), heartbeat_at timestamptz DEFAULT now());
INSERT INTO subtitle_ai_jobs (media_file_id, kind, status, progress, error_message, requested_by, created_at) VALUES
	(1, 'translate', 'completed', 1, '', 7, now()),
	(1, 'translate', 'failed', 0, 'The AI model returned a response that couldn''t be used.', 7, now()),
	(1, 'translate', 'cancelled', 0, 'cancelled', 7, now()),
	(1, 'transcribe_translate', 'running', 0, '', 7, now()),
	(1, 'translate', 'cancelled', 0, 'cancelled before start', 7, now()),
	(1, 'translate', 'completed', 1, '', 7, now() - interval '2 hours'),
	(1, 'translate', 'completed', 1, '', 8, now()),
	(1, 'transcribe', 'completed', 1, '', 7, now());`); err != nil {
		t.Fatal(err)
	}
	repo := NewPgJobRepository(pool)
	newJob := func() *Job {
		requestedBy := 7
		return &Job{MediaFileID: 1, Kind: JobKindTranslate, TargetLanguage: "de", Model: "chat", RequestedBy: &requestedBy}
	}
	since := time.Now().Add(-time.Hour)

	// With a transcription quota set, transcribe_translate jobs are bounded by
	// it and don't count here. Counted: completed, failed at 0, user-canceled
	// at 0. Not counted: canceled before start, outside the window, another
	// user, plain transcribe, the running transcribe_translate.
	translateOnly := &JobQuota{UserID: 7, Kind: JobKindTranslate, Limit: 4, Since: since, Period: QuotaPeriodHour}
	ctx := t.Context()
	svc := NewService(ctx, Config{}, repo, nil, nil, nil, nil, nil, nil, "", nil, nil)
	first := newJob()
	if err := repo.InsertJob(ctx, first, translateOnly); err != nil {
		t.Fatalf("translate-only InsertJob with 3 of 4 used: %v", err)
	}
	// Reject only the worker's start write. Recording the failure still
	// succeeds, and the next submission must be able to use that last slot.
	if _, err := pool.Exec(ctx, `ALTER TABLE subtitle_ai_jobs ADD CONSTRAINT reject_start CHECK (status <> 'running') NOT VALID`); err != nil {
		t.Fatal(err)
	}
	svc.run(ctx, first)
	// A rollback and re-upgrade recreate the guard column. The recorded
	// admission failure must still release the slot after that cycle.
	if _, err := pool.Exec(ctx, `
ALTER TABLE subtitle_ai_jobs DROP CONSTRAINT reject_start;
ALTER TABLE subtitle_ai_jobs DROP COLUMN start_guarded;
ALTER TABLE subtitle_ai_jobs ADD COLUMN start_guarded boolean NOT NULL DEFAULT false`); err != nil {
		t.Fatal(err)
	}
	if err := repo.InsertJob(ctx, newJob(), translateOnly); err != nil {
		t.Fatalf("retry after admission failure: %v", err)
	}
	err = repo.InsertJob(ctx, newJob(), translateOnly)
	var qe *QuotaExceededError
	if !errors.As(err, &qe) || qe.Used != 4 || qe.Kind != JobKindTranslate {
		t.Fatalf("translate-only InsertJob at the limit err = %v, want QuotaExceededError with Used=4 Kind=translate", err)
	}

	// Without a transcription quota the cap also admits and counts
	// transcribe_translate: the 4 translate jobs above plus the running one.
	shared := &JobQuota{UserID: 7, Kind: JobKindTranslate, CountsTranscribeTranslate: true, Limit: 6, Since: since, Period: QuotaPeriodHour}
	queued := newJob()
	queued.Kind = JobKindTranscribeTranslate
	if err := repo.InsertJob(t.Context(), queued, shared); err != nil {
		t.Fatalf("shared InsertJob with 5 of 6 used: %v", err)
	}
	// A remote cancellation before admission frees the last slot. After
	// admission, even zero progress can mean the first call has been billed.
	if err := svc.Cancel(ctx, queued.ID); err != nil {
		t.Fatal(err)
	}
	retry := newJob()
	if err := repo.InsertJob(ctx, retry, shared); err != nil {
		t.Fatalf("retry after queued cancellation: %v", err)
	}
	if err := repo.UpdateProgress(ctx, retry.ID, JobStatusRunning, 0, "Loading subtitle"); err != nil {
		t.Fatal(err)
	}
	if err := svc.Cancel(ctx, retry.ID); err != nil {
		t.Fatal(err)
	}
	err = repo.InsertJob(ctx, newJob(), shared)
	if !errors.As(err, &qe) || qe.Used != 6 {
		t.Fatalf("shared InsertJob at the limit err = %v, want QuotaExceededError with Used=6", err)
	}
}

// A job can outlive its file and requester. Count terminal outcomes by finish
// time, including jobs that started before the selected period.
func TestAdminSubtitleJobMonitorPostgres(t *testing.T) {
	dsn := os.Getenv("SILO_SUBTITLE_STORAGE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_SUBTITLE_STORAGE_TEST_DATABASE_URL must name a disposable PostgreSQL test database")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 1
	ctx := t.Context()
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	_, err = pool.Exec(ctx, `
CREATE TEMP TABLE subtitle_ai_jobs (LIKE public.subtitle_ai_jobs INCLUDING DEFAULTS);
INSERT INTO subtitle_ai_jobs (id, media_file_id, idempotency_key, kind, source_language, target_language, status, created_at, updated_at) VALUES
(1, -1, 'a', 'translate', 'en', 'de', 'pending', now(), now()),
(2, -1, 'b', 'transcribe', '', '', 'running', now(), now()),
(3, -1, 'c', 'transcribe_translate', 'en', 'de', 'completed', now()-interval '2 days', now()-interval '1 hour'),
(4, -1, 'd', 'translate', 'en', 'de', 'failed', now(), now()),
(5, -1, 'e', 'translate', 'en', 'fr', 'completed', now()-interval '3 days', now()-interval '2 days'),
(6, -1, 'f', 'translate', 'en', 'de', 'cancelled', now(), now()),
(7, -1, 'g', 'transcribe', 'de', '', 'completed', now(), now())`)
	if err != nil {
		t.Fatal(err)
	}
	repo := NewPgJobRepository(pool)
	active, err := repo.ActiveJobs(ctx, 0, 1)
	if err != nil || len(active) != 1 || active[0].ID != 1 || active[0].Total != 2 {
		t.Fatalf("first page = %+v, %v", active, err)
	}
	active, err = repo.ActiveJobs(ctx, 1, 1)
	if err != nil || len(active) != 1 || active[0].ID != 2 {
		t.Fatalf("second page = %+v, %v", active, err)
	}
	history, err := repo.JobHistory(ctx, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if history.Completed != 2 || history.Failed != 1 || len(history.Recent) != 3 || history.Recent[0].ID != 7 ||
		len(history.Languages) != 1 || history.Languages[0].Language != "de" || history.Languages[0].Completed != 2 {
		t.Fatalf("history = %+v", history)
	}

	// A different server can cancel a job between listing it and the worker
	// getting a slot. The worker must learn that its start did not take effect.
	if err := repo.FailJob(ctx, 1, JobStatusCancelled, storedCancelled); err != nil {
		t.Fatal(err)
	}
	// An older worker inserted this row without declaring a start guard.
	// It can still call a provider after cancellation, so retain the charge.
	if job, err := repo.GetJob(ctx, 1); err != nil || job == nil || job.ErrorMessage != storedCancelled {
		t.Fatalf("legacy worker cancellation = %+v, %v", job, err)
	}
	for _, id := range []int64{1, 999} {
		if err := repo.UpdateProgress(ctx, id, JobStatusRunning, 0, "Loading subtitle"); !errors.Is(err, jobrunner.ErrJobTerminal) {
			t.Errorf("starting canceled or missing job %d returned %v, want terminal", id, err)
		}
	}
}
