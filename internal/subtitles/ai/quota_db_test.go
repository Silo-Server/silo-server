package ai

import (
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// A translate job that fails or is canceled at progress 0 may already have
// made billed model calls, so the hourly cap counts it. Only a job the runner
// canceled before it started is refunded.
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
	result_subtitle_id int, error_message text, idempotency_key text, requested_by int,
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
	quota := &JobQuota{UserID: 7, Kind: JobKindTranslate, Limit: 5, Since: time.Now().Add(-time.Hour), Period: QuotaPeriodHour}
	newJob := func() *Job {
		requestedBy := 7
		return &Job{MediaFileID: 1, Kind: JobKindTranslate, TargetLanguage: "de", Model: "chat", RequestedBy: &requestedBy}
	}

	// Counted: completed, failed at 0, user-canceled at 0, running
	// transcribe_translate. Not counted: canceled before start, outside the
	// window, another user, plain transcribe.
	if err := repo.InsertJob(t.Context(), newJob(), quota); err != nil {
		t.Fatalf("InsertJob with 4 of 5 used: %v", err)
	}
	err = repo.InsertJob(t.Context(), newJob(), quota)
	var qe *QuotaExceededError
	if !errors.As(err, &qe) || qe.Used != 5 || qe.Kind != JobKindTranslate {
		t.Fatalf("InsertJob at the limit err = %v, want QuotaExceededError with Used=5 Kind=translate", err)
	}
}
