package metadata

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/pathscope"
	scannerrepo "github.com/Silo-Server/silo-server/internal/scanner"
)

// MovieMatchQueueRepository queues movie files for matching, one row per file.
type MovieMatchQueueRepository struct {
	matchQueue
	fileRepo     *scannerrepo.FileRepository
	attachExtras func(context.Context, models.MovieExtraBatch) error
}

func NewMovieMatchQueueRepository(pool *pgxpool.Pool, fileRepo *scannerrepo.FileRepository) *MovieMatchQueueRepository {
	return &MovieMatchQueueRepository{
		matchQueue: matchQueue{pool: pool, table: "movie_match_queue", revision: movieMatcherRevision},
		fileRepo:   fileRepo,
	}
}

// movieQueueFileBaseEligibleCond is what every file in the movie match queue
// must satisfy. Queries embedding it must alias media_files as mf,
// media_folders as folders, and media_items as mi.
//
// Files beneath a root skipped as misplaced series are excluded durably:
// their content_id is never set, so without the exclusion every library sync
// would re-enqueue them only for the worker to skip them again. Files of an
// item an admin ignored are excluded the same way, even for a requested
// rerun, so syncs drop their rows instead of keeping them pending or parked.
const movieQueueFileBaseEligibleCond = `folders.enabled = true
	  AND mi.match_ignored_at IS NULL
	  AND (
		lower(trim(folders.type)) IN ('movie', 'movies') OR
		(lower(trim(folders.type)) = 'mixed' AND lower(trim(mf.base_type)) = 'movie')
	  )
	  AND mf.missing_since IS NULL AND mf.extra_id IS NULL
	  AND NOT EXISTS (
		SELECT 1
		FROM skipped_media_roots sr
		WHERE sr.media_folder_id = mf.media_folder_id
		  AND sr.reason = '` + skippedReasonSeriesInMovieLibrary + `'
		  AND strpos(mf.file_path, sr.root_path || '/') = 1
	  )`

const movieQueueClaimEligibleCond = movieQueueFileBaseEligibleCond + `
	  AND (q.rerun_requested OR q.lease_forced_rerun OR
	       (q.deferred_extra_paths IS NOT NULL AND (q.state = 'pending' OR q.extra_attempts > 0)) OR
	       ` + matchQueueFileNeedsMatchSQL + `)`

// A worker can die after committing the match but before it starts attachment.
// Explicit reruns and files that still need matching take precedence.
const movieQueueExtrasOnly = `q.deferred_extra_paths IS NOT NULL AND NOT ` + matchQueueFileNeedsMatchSQL

// movieQueueDue is the FROM and WHERE of the rows Claim takes. A due row can
// stay behind that nothing may claim, such as one of a disabled library.
//
// OFFSET 0 checks eligibility row by row. Joined in, its conditions make
// Postgres expect almost no due rows, so it reads and sorts the whole backlog
// where it could walk the claim order index and stop at the limit.
const movieQueueDue = `
			FROM movie_match_queue q
			JOIN media_files mf ON mf.id = q.media_file_id
			CROSS JOIN LATERAL (
				SELECT (` + movieQueueExtrasOnly + `) AS extras_only
				FROM media_folders folders
				LEFT JOIN media_items mi ON mi.content_id = mf.content_id
				WHERE folders.id = mf.media_folder_id
				  AND ` + movieQueueClaimEligibleCond + `
				OFFSET 0
			) eligible
			WHERE q.state = 'pending'
			  AND q.available_at <= NOW()
			  AND mf.missing_since IS NULL AND mf.extra_id IS NULL`

const movieQueueClaimOrder = `
			ORDER BY q.available_at ASC, q.last_attempted_at ASC NULLS FIRST, q.media_file_id ASC`

// movieQueueInputs selects what wake needs from the queued files.
var movieQueueInputs = `
			SELECT q.media_file_id, mf.media_folder_id, (` + movieQueueExtrasOnly + `) AS extras_only,
				` + movieQueueFingerprintSQL + ` AS input_fingerprint
			FROM movie_match_queue q
			JOIN media_files mf ON mf.id = q.media_file_id
			JOIN media_folders folders ON folders.id = mf.media_folder_id
			LEFT JOIN media_items mi ON mi.content_id = mf.content_id`

var movieQueueFingerprintSQL = matchQueueInputFingerprintSQL(movieMatchQueueFileIdentitySQL, "'movie'", "mf.media_folder_id", "folders.metadata_language", movieMatcherRevision)

// EnqueueMovieFile queues one file if it needs a match, and drops its row if
// it no longer does.
func (r *MovieMatchQueueRepository) EnqueueMovieFile(ctx context.Context, fileID int) error {
	return r.EnqueueMovieFiles(ctx, []int{fileID})
}

// EnqueueMovieFiles is EnqueueMovieFile for several files in one transaction.
func (r *MovieMatchQueueRepository) EnqueueMovieFiles(ctx context.Context, fileIDs []int) error {
	if len(fileIDs) == 0 {
		return nil
	}
	fileIDs = slices.Compact(slices.Sorted(slices.Values(fileIDs)))
	if err := requirePositiveID("file id", fileIDs[0]); err != nil {
		return err
	}
	return r.syncFiles(ctx, movieQueueScope{files: `mf.id = ANY($1::int[])`, rows: `q.media_file_id = ANY($1::int[])`}, fileIDs)
}

// SyncForFolder brings the queue in line with a whole library.
func (r *MovieMatchQueueRepository) SyncForFolder(ctx context.Context, folderID int) error {
	if err := requirePositiveID("folder id", folderID); err != nil {
		return err
	}
	return r.syncFiles(ctx, movieQueueScope{files: `mf.media_folder_id = $1`, rows: `q.media_folder_id = $1`}, folderID)
}

// SyncInScope brings the queue in line with one directory of a library.
func (r *MovieMatchQueueRepository) SyncInScope(ctx context.Context, folderID int, scopePath string) error {
	if err := requirePositiveID("folder id", folderID); err != nil {
		return err
	}
	if strings.TrimSpace(scopePath) == "" {
		return errors.New("scope path is required")
	}
	scopePath = filepath.Clean(scopePath)
	return r.syncFiles(ctx, movieQueueScope{
		files: `mf.media_folder_id = $1 AND (mf.file_path = $2 OR mf.file_path LIKE $3 ESCAPE '\')`,
		rows: `q.media_folder_id = $1 AND (
				EXISTS (
					SELECT 1 FROM media_files scoped
					WHERE scoped.id = q.media_file_id AND (scoped.file_path = $2 OR scoped.file_path LIKE $3 ESCAPE '\')
				)
				OR NOT EXISTS (SELECT 1 FROM media_files gone WHERE gone.id = q.media_file_id)
			)`,
		joined: `q.media_folder_id = $1 AND (mf.file_path = $2 OR mf.file_path LIKE $3 ESCAPE '\')`,
	}, folderID, scopePath, pathscope.PrefixLike(scopePath))
}

// movieQueueScope is one part of the queue in the forms a sync needs.
type movieQueueScope struct {
	files string // the files (mf) in scope
	rows  string // the rows (q) in scope, including those whose file is gone
	// joined, when set, is rows for a query that has joined each row's file.
	// Testing its path directly lets Postgres find a directory by index.
	joined string
}

// syncFiles syncs one scope, whose placeholders number args from $1. It writes
// files in ID order, so that overlapping syncs lock their rows alike.
//
// Identify can merge away a provisional movie and its extras while matching
// is parked. The prune recovers missing attachments in the same snapshot. Jobs
// parked by the attachment retry limit still need a manual retry.
func (r *MovieMatchQueueRepository) syncFiles(ctx context.Context, scope movieQueueScope, args ...any) error {
	return r.sync(ctx, queueFilter{`
		INSERT INTO movie_match_queue (media_file_id, media_folder_id, input_fingerprint, matcher_revision, available_at, updated_at)
		SELECT mf.id, mf.media_folder_id, ` + movieQueueFingerprintSQL + `, ` + strconv.Itoa(movieMatcherRevision) + `, NOW(), NOW()
		FROM media_files mf
		JOIN media_folders folders ON folders.id = mf.media_folder_id
		LEFT JOIN media_items mi ON mi.content_id = mf.content_id
		WHERE ` + movieQueueFileBaseEligibleCond + `
		  AND ` + matchQueueFileNeedsMatchSQL + `
		  AND ` + scope.files + `
		ORDER BY mf.id` + r.upsertSQL("media_file_id", "media_folder_id = EXCLUDED.media_folder_id,"), args}, queueFilter{`
		WITH recovered AS (
			UPDATE movie_match_queue q
			SET ` + matchQueueResetSQL + `, available_at = NOW(), rerun_requested = false
			FROM media_files mf
			JOIN media_folders folders ON folders.id = mf.media_folder_id
			LEFT JOIN media_items mi ON mi.content_id = mf.content_id
			WHERE mf.id = q.media_file_id AND q.state = 'parked' AND q.extra_attempts = 0
			  AND ` + movieQueueFileBaseEligibleCond + `
			  AND ` + movieQueueExtrasOnly + `
			  AND EXISTS (
				SELECT 1 FROM unnest(q.deferred_extra_paths) AS path(name)
				WHERE NOT EXISTS (
					SELECT 1 FROM media_files clip
					JOIN media_extras e ON e.content_id = clip.extra_id
					WHERE clip.media_folder_id = mf.media_folder_id AND clip.file_path = path.name
					  AND e.parent_id = mf.content_id
				)
			  )
			  AND ` + cmp.Or(scope.joined, scope.rows) + `
			RETURNING q.media_file_id
		)
		DELETE FROM movie_match_queue q
		WHERE ` + scope.rows + `
		  AND q.media_file_id NOT IN (SELECT media_file_id FROM recovered)
		  AND NOT EXISTS (
			SELECT 1
			FROM media_files mf
			JOIN media_folders folders ON folders.id = mf.media_folder_id
			LEFT JOIN media_items mi ON mi.content_id = mf.content_id
			WHERE mf.id = q.media_file_id
			  AND ` + movieQueueClaimEligibleCond + `
		  )`, args})
}

// HasDue reports whether Claim could take a job.
func (r *MovieMatchQueueRepository) HasDue(ctx context.Context) (bool, error) {
	return r.hasDue(ctx, movieQueueDue)
}

func (r *MovieMatchQueueRepository) Claim(ctx context.Context, limit int) ([]models.MovieMatchJob, error) {
	return r.claim(ctx, limit, movieQueueClaimOrder)
}

// movieQueueInDirectory narrows a claim to a matchQueueDirectory.
const movieQueueInDirectory = `
			  AND q.media_folder_id = $1
			  AND (mf.file_path = $2 OR mf.file_path LIKE $3 ESCAPE '\')
			  AND ($4::timestamptz IS NULL OR q.last_attempted_at IS NULL OR q.last_attempted_at < $4)`

// ClaimsByFolderAndPathPrefix returns the claim for one drain of the due movies
// in a directory.
func (r *MovieMatchQueueRepository) ClaimsByFolderAndPathPrefix(ctx context.Context, folderID int, pathPrefix string, attemptBefore time.Time) matchQueueClaim[models.MovieMatchJob] {
	dir := matchQueueDirectory[int]{folderID: folderID, path: pathPrefix, attemptBefore: attemptBefore}
	return matchQueueClaims(dir.keptList(ctx), matchQueueSource[int, models.MovieMatchJob]{
		list: func(ctx context.Context) ([]int, error) {
			return dir.readDue(ctx, r.pool, `SELECT q.media_file_id`+movieQueueDue+movieQueueInDirectory+movieQueueClaimOrder)
		},
		lease: func(ctx context.Context, fileIDs []int) ([]models.MovieMatchJob, error) {
			return r.claimFirst(ctx, dir, fileIDs...)
		},
		key: func(job models.MovieMatchJob) int { return job.File.ID },
	})
}

// claimFirst leases the movie of the first of these files that is due in dir.
func (r *MovieMatchQueueRepository) claimFirst(ctx context.Context, dir matchQueueDirectory[int], fileIDs ...int) ([]models.MovieMatchJob, error) {
	args, err := dir.args()
	if err != nil {
		return nil, err
	}
	keys, arg := matchQueueKeys("q.media_file_id", "int", fileIDs)
	return r.claim(ctx, 1, movieQueueInDirectory+keys, append(args, arg)...)
}

// claim leases the next limit due rows of scope: further conditions on q and mf
// and the order, whose placeholders are numbered from $1 to match scopeArgs.
func (r *MovieMatchQueueRepository) claim(ctx context.Context, limit int, scope string, scopeArgs ...any) ([]models.MovieMatchJob, error) {
	if limit <= 0 {
		limit = 500
	}
	leaseToken := uuid.NewString()
	n := len(scopeArgs)

	rows, err := r.pool.Query(ctx, `
		WITH candidates AS (
			SELECT q.media_file_id, q.available_at, q.last_attempted_at,
				(q.rerun_requested OR q.lease_forced_rerun) AS rerun_requested,
				eligible.extras_only`+movieQueueDue+scope+`
			LIMIT $`+strconv.Itoa(n+1)+`
			FOR UPDATE OF q SKIP LOCKED
		),
		updated AS (
			UPDATE movie_match_queue q
			SET `+r.leaseSQL(n+2)+`
			FROM candidates c
			WHERE q.media_file_id = c.media_file_id
			RETURNING q.media_file_id
		)
		SELECT c.media_file_id, c.rerun_requested, c.extras_only
		FROM candidates c
		JOIN updated u ON u.media_file_id = c.media_file_id
		ORDER BY c.available_at ASC, c.last_attempted_at ASC NULLS FIRST, c.media_file_id ASC
	`, append(scopeArgs, limit, leaseToken)...)
	if err != nil {
		return nil, fmt.Errorf("claiming movie queue rows: %w", err)
	}
	type claimedMovie struct {
		FileID            int
		Rerun, ExtrasOnly bool
	}
	claimed, err := pgx.CollectRows(rows, pgx.RowToStructByPos[claimedMovie])
	if err != nil {
		return nil, r.releaseClaimAfterError(ctx, leaseToken, fmt.Errorf("reading claimed movie queue rows: %w", err))
	}
	ids := make([]int, len(claimed))
	for i, row := range claimed {
		ids[i] = row.FileID
	}
	files, err := r.loadClaimedFiles(ctx, ids, leaseToken)
	if err != nil {
		return nil, r.releaseClaimAfterError(ctx, leaseToken, err)
	}
	jobs := make([]models.MovieMatchJob, 0, len(claimed))
	for _, row := range claimed {
		if file := files[row.FileID]; file != nil {
			jobs = append(jobs, models.MovieMatchJob{
				File:           file,
				LeaseToken:     leaseToken,
				RerunRequested: row.Rerun,
				ExtrasOnly:     row.ExtrasOnly && !row.Rerun,
			})
		}
	}
	if len(jobs) == 0 && len(claimed) > 0 {
		// Every claimed file was just removed. No job must mean no work.
		return r.claim(ctx, limit, scope, scopeArgs...)
	}
	return jobs, nil
}

// loadClaimedFiles returns the claimed files by ID. A job whose file is gone is
// dropped from the queue.
func (r *MovieMatchQueueRepository) loadClaimedFiles(ctx context.Context, ids []int, leaseToken string) (map[int]*models.MediaFile, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	loaded, err := r.fileRepo.GetByIDs(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("loading queued movie files: %w", err)
	}
	files := make(map[int]*models.MediaFile, len(loaded))
	for _, file := range loaded {
		files[file.ID] = file
	}
	for _, id := range ids {
		if files[id] == nil {
			// Attaching here would hold up the rest of the claimed batch.
			// The next scan retries any extras this job carried.
			if err := r.completeMovie(ctx, id, leaseToken, true, false); err != nil {
				return nil, fmt.Errorf("deleting stale movie queue row %d: %w", id, err)
			}
		}
	}
	return files, nil
}

// Release makes one unfinished job due again.
func (r *MovieMatchQueueRepository) Release(ctx context.Context, mediaFileID int, leaseToken string) (int, error) {
	return r.releaseLease(ctx, leaseToken, ` AND media_file_id = $2`, mediaFileID)
}

func (r *MovieMatchQueueRepository) Delete(ctx context.Context, mediaFileID int, leaseToken string) error {
	return r.completeMovie(ctx, mediaFileID, leaseToken, false, false)
}

// Discard deletes an intentionally skipped file's job, even when a rerun was
// requested, without trying to attach extras to a movie that the matcher
// deliberately did not create. A sync queues the file again if it becomes
// eligible. Extras the job carried go to whichever sibling now owns them.
func (r *MovieMatchQueueRepository) Discard(ctx context.Context, mediaFileID int, leaseToken string) error {
	return r.completeMovie(ctx, mediaFileID, leaseToken, true, true)
}

// movieQueueExtrasReturning is what finishExtras scans.
const movieQueueExtrasReturning = `RETURNING media_folder_id, deferred_extra_paths, updated_at, lease_token, extra_former_owners`

func (r *MovieMatchQueueRepository) completeMovie(ctx context.Context, mediaFileID int, leaseToken string, attached, discard bool) error {
	if err := requireLeaseToken(leaseToken); err != nil {
		return err
	}
	row := r.pool.QueryRow(ctx, `
		WITH rerun AS (
			UPDATE movie_match_queue
			SET `+matchQueueHandBackSQL+`
			WHERE media_file_id = $1 AND lease_token = $2 AND rerun_requested AND NOT $4
			`+movieQueueExtrasReturning+`
		), attaching AS (
			UPDATE movie_match_queue
			SET extra_attempts = extra_attempts + 1, lease_forced_rerun = false
			WHERE media_file_id = $1 AND lease_token = $2 AND NOT rerun_requested
			  AND deferred_extra_paths IS NOT NULL AND NOT $3
			`+movieQueueExtrasReturning+`
		), finished AS (
			DELETE FROM movie_match_queue
			WHERE media_file_id = $1 AND lease_token = $2
			  AND (NOT rerun_requested OR $4)
			  AND (deferred_extra_paths IS NULL OR $3)
			`+movieQueueExtrasReturning+`
		)
		SELECT * FROM rerun UNION ALL SELECT * FROM finished UNION ALL SELECT * FROM attaching
	`, mediaFileID, leaseToken, attached, discard)
	return r.finishExtras(ctx, row, mediaFileID, attached, discard)
}

// UpdateError records a generic processing failure: a database error,
// interrupted work or a provider transport error. Those are retryable.
// Deterministic matcher outcomes use UpdateFailure with an explicit kind and
// are the only failures allowed to consume the parking budget.
func (r *MovieMatchQueueRepository) UpdateError(ctx context.Context, mediaFileID int, leaseToken, errText string) error {
	return r.UpdateFailure(ctx, mediaFileID, leaseToken, MatchFailure{Kind: MatchOutcomeProviderTransient, Message: errText})
}

func (r *MovieMatchQueueRepository) UpdateFailure(ctx context.Context, mediaFileID int, leaseToken string, failure MatchFailure) error {
	var extra map[string]any
	if normalizeMatchFailureKind(failure.Kind) == MatchOutcomeCandidateRejected && failure.Decision != nil {
		extra = map[string]any{"local_digest": failure.Decision.localMovieDigest}
	}
	args, err := matchFailureArgs(failure, movieQueueRetryDelay, leaseToken, extra)
	if err != nil {
		return err
	}
	row := r.pool.QueryRow(ctx, `
		UPDATE movie_match_queue
		SET extra_attempts = 0, `+matchQueueFailureSQL+`
		WHERE lease_token = $6 AND media_file_id = $7
		`+movieQueueExtrasReturning, append(args, mediaFileID)...)
	return r.finishExtras(ctx, row, mediaFileID, false, false)
}

// RetryNowByFolder explicitly wakes every queued row, including parked and
// future-backed-off work. Historical attempt_count remains available for audit.
func (r *MovieMatchQueueRepository) RetryNowByFolder(ctx context.Context, folderID int) (int, error) {
	if err := requirePositiveID("folder id", folderID); err != nil {
		return 0, err
	}
	return r.wake(ctx, movieQueueInputs+` WHERE q.media_folder_id = $1`,
		`media_folder_id = inputs.media_folder_id, extra_attempts = 0,
			rerun_requested = q.rerun_requested OR q.lease_token <> '' OR NOT inputs.extras_only`,
		`q.media_file_id = inputs.media_file_id`, folderID)
}

// WakeForChangedInputs wakes the rows whose match could now come out
// differently.
func (r *MovieMatchQueueRepository) WakeForChangedInputs(ctx context.Context) (int, error) {
	return r.wake(ctx, movieQueueInputs, `media_folder_id = inputs.media_folder_id, rerun_requested = true`,
		`q.media_file_id = inputs.media_file_id
		  AND (`+r.inputsChangedSQL()+` OR q.media_folder_id <> inputs.media_folder_id)`)
}

func (r *MovieMatchQueueRepository) ListByFolder(ctx context.Context, folderID, limit, offset int) ([]models.MovieMatchQueueEntry, int, error) {
	return listMatchQueue[models.MovieMatchQueueEntry](ctx, r.matchQueue, folderID, limit, offset, `
			q.media_file_id, q.media_folder_id, COALESCE(mf.file_path, ''), q.first_queued_at, q.available_at,
			q.last_attempted_at, q.attempt_count, q.last_error, q.state, q.failure_kind, q.failure_detail - 'local_digest',
			q.deterministic_attempt_count, q.input_fingerprint, q.matcher_revision, q.parked_at, q.updated_at`,
		`LEFT JOIN media_files mf ON mf.id = q.media_file_id`, `q.media_file_id`)
}
