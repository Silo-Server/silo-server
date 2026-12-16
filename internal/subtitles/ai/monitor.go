package ai

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// MonitoredJob omits provider diagnostics, file paths and worker messages.
type MonitoredJob struct {
	ID          int64
	MediaFileID int
	Kind        JobKind
	Status      JobStatus
	Progress    float64
	Language    string
	UpdatedAt   time.Time
	Total       int
	Title       string
	Season      *int
	Episode     *int
	Requester   string
}

type LanguageCount struct {
	Language  string
	Completed int
}

type JobHistory struct {
	Recent    []MonitoredJob
	Completed int
	Failed    int
	Languages []LanguageCount
}

// Transcription has an optional hint, which can be empty even after detection.
// A chained job counts once under its translation target.
const requestedLanguage = `CASE WHEN kind = 'transcribe' THEN COALESCE(NULLIF(source_language, ''), target_language)
	ELSE target_language END`

// Limit the job rows before joining the catalog. Deleted files and accounts
// must not make jobs disappear or prevent cancellation.
const monitorColumns = `SELECT j.id, j.media_file_id, j.kind, j.status, j.progress, j.language,
	j.updated_at, j.total, COALESCE(mi.title, ''), e.season_number, e.episode_number, COALESCE(u.username, '')
	FROM jobs j
	LEFT JOIN media_files f ON f.id = j.media_file_id
	LEFT JOIN episodes e ON e.content_id = f.episode_id
	LEFT JOIN media_items mi ON mi.content_id = COALESCE(e.series_id, f.content_id)
	LEFT JOIN users u ON u.id = j.requested_by`

func (r *PgJobRepository) ActiveJobs(ctx context.Context, after int64, limit int) ([]MonitoredJob, error) {
	// Only the first page reports a total. Let later pages stop at the limit.
	total := "0"
	if after == 0 {
		total = "count(*) OVER ()"
	}
	rows, err := r.pool.Query(ctx, `
	WITH jobs AS (
		SELECT id, media_file_id, kind, status, progress, `+requestedLanguage+` AS language,
			updated_at, requested_by, `+total+` AS total
		FROM subtitle_ai_jobs WHERE status IN ('pending','running') AND id > $1
		ORDER BY id LIMIT $2
	) `+monitorColumns+` ORDER BY j.id`, after, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[MonitoredJob])
}

func (r *PgJobRepository) JobHistory(ctx context.Context, period time.Duration) (JobHistory, error) {
	var history JobHistory
	// Use one snapshot so a job cannot appear in the recent list before
	// it is counted (or vice versa).
	err := pgx.BeginTxFunc(ctx, r.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
		WITH jobs AS (
			SELECT id, media_file_id, kind, status, progress, `+requestedLanguage+` AS language,
				updated_at, requested_by, 0 AS total
			FROM subtitle_ai_jobs
			WHERE status IN ('completed','failed') AND updated_at >= now() - $1::interval
			ORDER BY updated_at DESC, id DESC LIMIT 5
		) `+monitorColumns+` ORDER BY j.updated_at DESC, j.id DESC`, period)
		if err != nil {
			return err
		}
		history.Recent, err = pgx.CollectRows(rows, pgx.RowToStructByPos[MonitoredJob])
		if err != nil {
			return err
		}

		rows, err = tx.Query(ctx, `
			SELECT `+requestedLanguage+` AS language,
				count(*) FILTER (WHERE status = 'completed') AS completed,
				count(*) FILTER (WHERE status = 'failed')
			FROM subtitle_ai_jobs
			WHERE status IN ('completed','failed') AND updated_at >= now() - $1::interval
			GROUP BY language ORDER BY completed DESC, language`, period)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var count LanguageCount
			var failed int
			if err := rows.Scan(&count.Language, &count.Completed, &failed); err != nil {
				return err
			}
			history.Completed += count.Completed
			history.Failed += failed
			if count.Completed > 0 && len(history.Languages) < 5 {
				history.Languages = append(history.Languages, count)
			}
		}
		return rows.Err()
	})
	return history, err
}
