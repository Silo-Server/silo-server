package ai

import (
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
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
