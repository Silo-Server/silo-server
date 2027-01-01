package metadata

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/imagesize"
	"github.com/Silo-Server/silo-server/internal/models"
)

const (
	ImageCacheTargetItem               = "item"
	ImageCacheTargetItemLocalization   = "item_localization"
	ImageCacheTargetSeason             = "season"
	ImageCacheTargetSeasonLocalization = "season_localization"
	ImageCacheTargetEpisode            = "episode"
	ImageCacheTargetPerson             = "person"
	// ImageCacheTargetItemBackdrop is one media_item_backdrops row:
	// target_content_id is the row ID and series_id the item's content ID.
	ImageCacheTargetItemBackdrop = "item_backdrop"

	ImageCacheImagePoster   = "poster"
	ImageCacheImageBackdrop = "backdrop"
	ImageCacheImageLogo     = "logo"
	ImageCacheImageStill    = "still"
	ImageCacheImageProfile  = "profile"
	ImageCacheImageBanner   = "banner"
	ImageCacheImageThumb    = "thumb"
	ImageCacheImageClearArt = "clearart"
	ImageCacheImageDisc     = "disc"

	ImageCacheStatusQueued    = "queued"
	ImageCacheStatusRunning   = "running"
	ImageCacheStatusSucceeded = "succeeded"
	ImageCacheStatusFailed    = "failed"

	// ImageCacheLeaseDuration is stamped on every claimed row up front.
	// Exported so worker/claim-page sizing can assert a claimed page always
	// drains inside it (see internal/taskmanager/tasks).
	ImageCacheLeaseDuration = 15 * time.Minute
	imageCacheMaxAttempts   = 8
	imageCacheDeferredRetry = 7 * 24 * time.Hour

	// imageCacheFailedCooldown is how long a job that spent its attempt budget
	// (or its lease-expiry budget) stays parked in 'failed' before catalog
	// discovery may re-admit it. Long enough that permanently broken artwork
	// costs one retry cycle a week instead of one every couple of hours, short
	// enough that an hours-long provider or storage outage cannot tombstone the
	// whole queue.
	imageCacheFailedCooldown = 7 * 24 * time.Hour

	// imageCachePermanentPark parks a failure that cannot heal on its own: the
	// row is a deduplication tombstone and rediscovery must not pick it up
	// again. Recovery stays possible through the source_path-change branch of
	// the enqueue upsert, which is the only event that can make the artwork
	// usable again.
	imageCachePermanentPark = 100 * 365 * 24 * time.Hour

	imageCacheEmptyResolvedURLError = "image resolver returned empty URL"
)

type EnqueueImageCacheJobInput struct {
	TargetType        string
	TargetContentID   string
	TargetLanguage    string
	SeriesID          string
	SourcePath        string
	ProviderID        string
	ProviderContentID string
	ContentType       string
	ImageType         string
	SeasonNumber      *int
	EpisodeNumber     *int
	// RequeueSucceeded runs the job again even when an earlier job for the
	// same source succeeded. Callers set it when the target holds no cached
	// copy, for example after an item was rebuilt under the same content ID.
	RequeueSucceeded bool
	// Reread is an explicit request to read the source again, as an admin's
	// refresh makes for local artwork. It implies RequeueSucceeded, and a job
	// already running for the same source reads again after it finishes: the
	// running copy may have read the file before the request.
	Reread bool
}

type explicitRereadKey struct{}

// WithExplicitReread marks ctx as serving an admin's explicit request to read a
// title's local artwork again (item Refresh, Reset or Complete Refresh). The
// artwork jobs the refresh enqueues for local sources then carry Reread. A
// scan, the scheduled refresh and the library refresh job never set it.
func WithExplicitReread(ctx context.Context) context.Context {
	return context.WithValue(ctx, explicitRereadKey{}, true)
}

// ExplicitRereadRequested reports whether ctx was marked by WithExplicitReread.
func ExplicitRereadRequested(ctx context.Context) bool {
	requested, _ := ctx.Value(explicitRereadKey{}).(bool)
	return requested
}

// withReread returns inputs with Reread set on every local source. An image an
// NFO names by URL can change without its source changing, so only a reread
// notices. It copies the slice, so the caller's inputs stay as built.
func withReread(inputs []EnqueueImageCacheJobInput) []EnqueueImageCacheJobInput {
	out := slices.Clone(inputs)
	for i := range out {
		if isLocalImageSourcePath(out[i].SourcePath) {
			out[i].Reread = true
		}
	}
	return out
}

type ImageCacheJobRepository struct {
	pool *pgxpool.Pool
}

// The processor asks its store for the replay through an optional interface, so
// a drifted method would quietly skip it: the compiler holds the two together.
var _ localArtworkReplayer = (*ImageCacheJobRepository)(nil)

// Likewise, a drifted DiscardClaimed would quietly record a superseded job as
// succeeded.
var _ imageCacheJobDiscarder = (*ImageCacheJobRepository)(nil)

// ImageCacheBacklog is a point-in-time count of the non-terminal image cache
// queue: due queued jobs (next_attempt_at <= NOW()), future-scheduled queued
// jobs such as discovery holds and delayed retries (next_attempt_at > NOW()),
// and running jobs. It deliberately carries no succeeded/failed/total
// breakdown — those need an unindexed full-table aggregate, while every count
// here is served by the queue's partial status indexes.
type ImageCacheBacklog struct {
	Known    bool
	Queued   int64
	Deferred int64
	Running  int64
}

// Outstanding returns the due queued and running work this run can drain now.
// Future-scheduled jobs (discovery holds and delayed retries) sit in Deferred
// and are excluded so they do not inflate a run's progress denominator.
func (b ImageCacheBacklog) Outstanding() int64 {
	return b.Queued + b.Running
}

func NewImageCacheJobRepository(pool *pgxpool.Pool) *ImageCacheJobRepository {
	return &ImageCacheJobRepository{pool: pool}
}

// GetBacklog counts the non-terminal queue, splitting due queued rows from
// future-scheduled jobs (discovery holds and delayed retries) so a run can
// report progress against the work it set out to do. Keeping this query on the
// repository ensures callers do not duplicate queue status semantics or reach
// around the data layer. Callers should sample it once per run, not per batch.
func (r *ImageCacheJobRepository) GetBacklog(ctx context.Context) (ImageCacheBacklog, error) {
	var backlog ImageCacheBacklog
	if r == nil || r.pool == nil {
		return backlog, nil
	}
	err := r.pool.QueryRow(ctx, `
		SELECT
			(SELECT COUNT(*) FROM metadata_image_cache_jobs WHERE status = 'queued' AND next_attempt_at <= NOW()),
			(SELECT COUNT(*) FROM metadata_image_cache_jobs WHERE status = 'queued' AND next_attempt_at > NOW()),
			(SELECT COUNT(*) FROM metadata_image_cache_jobs WHERE status = 'running')
	`).Scan(&backlog.Queued, &backlog.Deferred, &backlog.Running)
	if err != nil {
		return ImageCacheBacklog{}, fmt.Errorf("counting outstanding metadata image cache jobs: %w", err)
	}
	backlog.Known = true
	return backlog, nil
}

func imageCacheRetryDelay(attempt int) time.Duration {
	if attempt <= 1 {
		return time.Minute
	}
	delay := time.Minute << min(attempt-1, 7)
	if delay > 2*time.Hour {
		return 2 * time.Hour
	}
	return delay
}

func imageCacheFailureRetryDelay(attempt int, errText string) time.Duration {
	if isStableProviderImageFailure(errText) {
		return imageCacheDeferredRetry
	}
	return imageCacheRetryDelay(attempt)
}

type imageCacheFailureDisposition struct {
	status     string
	attempt    int
	retryDelay time.Duration
}

// classifyImageCacheFailure decides what one failed attempt does to the row.
//
// A job that still has attempts left goes back to 'queued' with backoff. Once
// the attempt budget is spent the row parks in 'failed', and next_attempt_at
// decides whether it can ever come back: a failure that cannot heal unless the
// source path changes is parked past any recovery window and acts as a
// deduplication tombstone, while every other exhausted row parks for a cooldown
// so that a long outage does not permanently kill artwork caching.
//
// Note that an empty resolved URL is *not* treated as permanent: the resolver
// also returns "" while a plugin is disabled, upgrading, or still loading, and
// this layer cannot tell that apart from artwork the provider no longer has.
func classifyImageCacheFailure(attemptCount int, errText string) imageCacheFailureDisposition {
	nextAttempt := attemptCount + 1
	if nextAttempt < imageCacheMaxAttempts {
		return imageCacheFailureDisposition{
			status:     ImageCacheStatusQueued,
			attempt:    nextAttempt,
			retryDelay: imageCacheFailureRetryDelay(nextAttempt, errText),
		}
	}

	park := imageCacheFailedCooldown
	if isStableProviderImageFailure(errText) {
		park = imageCachePermanentPark
	}
	return imageCacheFailureDisposition{
		status:     ImageCacheStatusFailed,
		attempt:    nextAttempt,
		retryDelay: park,
	}
}

func isStableProviderImageFailure(errText string) bool {
	return strings.Contains(errText, "unexpected status 403") ||
		strings.Contains(errText, "unexpected status 404") ||
		strings.Contains(errText, "unexpected status 410") ||
		strings.Contains(errText, "unexpected status 418") ||
		// Local sidecar failures that will not heal on the normal backoff:
		// deleted files (ENOENT), unreadable files (EPERM), paths outside the
		// owning library's roots, and files that are structurally unusable
		// (non-regular or over the size cap) — these do not self-heal without an
		// on-disk change, so a hot retry loop is pointless; recovery is
		// refresh-driven. Other local read errors keep the standard retry
		// schedule. Texts match the processor's local branch.
		strings.Contains(errText, "local image missing") ||
		strings.Contains(errText, "local image forbidden") ||
		strings.Contains(errText, "local image path outside library roots") ||
		strings.Contains(errText, "local image is not a regular file") ||
		strings.Contains(errText, "local image exceeds")
}

// pendingCachedEpisodeStills checks the unique target key without locking
// jobs. A queued or running copy still needs the current destination. For a
// completed copy the cached path already works, even after renumbering.
func (r *ImageCacheJobRepository) pendingCachedEpisodeStills(ctx context.Context, cached []EnqueueImageCacheJobInput) ([]EnqueueImageCacheJobInput, error) {
	if r == nil || r.pool == nil {
		return cached, nil
	}
	var pending []EnqueueImageCacheJobInput
	for batch := range slices.Chunk(cached, 500) {
		ids, sources := make([]string, len(batch)), make([]string, len(batch))
		series, types := make([]string, len(batch)), make([]string, len(batch))
		providers, providerIDs := make([]string, len(batch)), make([]string, len(batch))
		seasons, episodes := make([]*int, len(batch)), make([]*int, len(batch))
		for i, input := range batch {
			job, _ := normalizeImageCacheJobInput(input)
			ids[i], sources[i] = job.TargetContentID, job.SourcePath
			series[i], types[i] = job.SeriesID, job.ContentType
			providers[i], providerIDs[i] = job.ProviderID, job.ProviderContentID
			seasons[i], episodes[i] = job.SeasonNumber, job.EpisodeNumber
		}
		rows, err := r.pool.Query(ctx, `
			SELECT input.ord
			FROM unnest($1::text[], $2::text[], $3::text[], $4::text[], $5::text[], $6::text[], $7::int[], $8::int[])
				WITH ORDINALITY AS input(content_id, source_path, series_id, content_type,
					provider_id, provider_content_id, season_number, episode_number, ord)
			WHERE input.source_path IS DISTINCT FROM (
				SELECT job.source_path FROM metadata_image_cache_jobs job
				WHERE job.target_type = 'episode' AND job.target_content_id = input.content_id
				  AND job.image_type = 'still' AND job.target_language = ''
				  AND (job.status <> 'failed' OR job.next_attempt_at > NOW())
				  AND (job.status NOT IN ('queued', 'running') OR
					(job.series_id, job.content_type, job.provider_id, job.provider_content_id, job.season_number, job.episode_number)
					IS NOT DISTINCT FROM
					(input.series_id, input.content_type, input.provider_id, input.provider_content_id, input.season_number, input.episode_number))
			)`, ids, sources, series, types, providers, providerIDs, seasons, episodes)
		if err != nil {
			return nil, fmt.Errorf("checking cached episode stills: %w", err)
		}
		positions, err := pgx.CollectRows(rows, pgx.RowTo[int])
		if err != nil {
			return nil, fmt.Errorf("reading cached episode stills: %w", err)
		}
		for _, position := range positions {
			pending = append(pending, batch[position-1])
		}
	}
	return pending, nil
}

func (r *ImageCacheJobRepository) Enqueue(ctx context.Context, in EnqueueImageCacheJobInput) error {
	_, err := r.EnqueueBatch(ctx, []EnqueueImageCacheJobInput{in})
	return err
}

func (r *ImageCacheJobRepository) EnqueueBatch(ctx context.Context, inputs []EnqueueImageCacheJobInput) (int, error) {
	return r.enqueueBatch(ctx, inputs, false)
}

func (r *ImageCacheJobRepository) enqueueBatch(ctx context.Context, inputs []EnqueueImageCacheJobInput, requeueSucceeded bool) (int, error) {
	return r.upsertImageCacheJobs(ctx, inputs, requeueSucceeded, 0, nil)
}

// upsertImageCacheJobs upserts jobs. A positive hold makes every row it queues
// or re-queues due only after the hold, so background drains leave it alone
// while the caller works through it (see enqueueHeldLocalJobs). When queued is
// non-nil, it also receives the target key and source of every row left
// queued.
func (r *ImageCacheJobRepository) upsertImageCacheJobs(ctx context.Context, inputs []EnqueueImageCacheJobInput, requeueSucceeded bool, hold time.Duration, queued *[]EnqueueImageCacheJobInput) (int, error) {
	if r == nil || r.pool == nil {
		return 0, nil
	}
	valid := make([]EnqueueImageCacheJobInput, 0, len(inputs))
	for _, in := range inputs {
		normalized, ok := normalizeImageCacheJobInput(in)
		if !ok {
			continue
		}
		valid = append(valid, normalized)
	}
	if len(valid) == 0 {
		return 0, nil
	}

	// The requeue and reread flags are statement parameters, so inputs that
	// ask for either go in their own statements.
	var plain, requeue, reread []EnqueueImageCacheJobInput
	for _, in := range valid {
		switch {
		case in.Reread:
			reread = append(reread, in)
		case requeueSucceeded || in.RequeueSucceeded:
			requeue = append(requeue, in)
		default:
			plain = append(plain, in)
		}
	}
	total := 0
	for _, group := range []struct {
		inputs  []EnqueueImageCacheJobInput
		requeue bool
		reread  bool
	}{{plain, false, false}, {requeue, true, false}, {reread, true, true}} {
		for start := 0; start < len(group.inputs); start += 250 {
			end := min(start+250, len(group.inputs))
			affected, err := r.enqueueBatchChunk(ctx, group.inputs[start:end], group.requeue, group.reread, hold, queued)
			if err != nil {
				return total, err
			}
			total += affected
		}
	}
	return total, nil
}

func normalizeImageCacheJobInput(in EnqueueImageCacheJobInput) (EnqueueImageCacheJobInput, bool) {
	in.SourcePath = strings.TrimSpace(in.SourcePath)
	in.TargetLanguage = strings.TrimSpace(in.TargetLanguage)
	if !isCacheableImageSourcePath(in.SourcePath) {
		return EnqueueImageCacheJobInput{}, false
	}
	if in.ContentType == "" {
		in.ContentType = "series"
	}
	if in.ProviderID == "" {
		in.ProviderID = imageCacheProviderIDFromSource(in.SourcePath, "")
	}
	if in.ProviderContentID == "" {
		in.ProviderContentID = firstNonEmpty(in.SeriesID, in.TargetContentID)
	}
	return in, true
}

// imageCacheEnqueueConflictSQL is the conflict clause of the enqueue upsert, a
// constant so enqueueBatchChunk stays short. Its placeholders are, in order, the
// requeue-succeeded flag seven times, the explicit re-read flag, and the
// requeue-succeeded flag again.
const imageCacheEnqueueConflictSQL = `
	ON CONFLICT (target_type, target_content_id, image_type, target_language) DO UPDATE SET
		series_id = EXCLUDED.series_id,
			source_path = EXCLUDED.source_path,
			provider_id = EXCLUDED.provider_id,
			provider_content_id = EXCLUDED.provider_content_id,
			content_type = EXCLUDED.content_type,
			season_number = EXCLUDED.season_number,
			episode_number = EXCLUDED.episode_number,
			status = CASE
				WHEN metadata_image_cache_jobs.source_path IS DISTINCT FROM EXCLUDED.source_path
					THEN 'queued'
				WHEN metadata_image_cache_jobs.status = 'failed'
					AND metadata_image_cache_jobs.next_attempt_at <= NOW()
					THEN 'queued'
				WHEN $%d::boolean
					AND metadata_image_cache_jobs.status = 'succeeded'
					THEN 'queued'
				WHEN metadata_image_cache_jobs.status = 'succeeded'
					THEN 'succeeded'
				ELSE metadata_image_cache_jobs.status
			END,
			attempt_count = CASE
				WHEN metadata_image_cache_jobs.source_path IS DISTINCT FROM EXCLUDED.source_path
					THEN 0
				WHEN metadata_image_cache_jobs.status = 'failed'
					AND metadata_image_cache_jobs.next_attempt_at <= NOW()
					THEN 0
				WHEN $%d::boolean
					AND metadata_image_cache_jobs.status = 'succeeded'
					THEN 0
				ELSE metadata_image_cache_jobs.attempt_count
			END,
			next_attempt_at = CASE
				WHEN metadata_image_cache_jobs.source_path IS DISTINCT FROM EXCLUDED.source_path
					THEN EXCLUDED.next_attempt_at
				WHEN metadata_image_cache_jobs.status = 'failed'
					AND metadata_image_cache_jobs.next_attempt_at <= NOW()
					THEN EXCLUDED.next_attempt_at
				WHEN $%d::boolean
					AND metadata_image_cache_jobs.status = 'succeeded'
					THEN EXCLUDED.next_attempt_at
				-- A held enqueue also holds a due job that has not failed
				-- (fresh, or deferred for missing storage), so the caller can
				-- claim it before other drains do; an active hold is kept.
				WHEN $1::interval > interval '0'
					AND metadata_image_cache_jobs.status = 'queued'
					AND metadata_image_cache_jobs.attempt_count = 0
					AND metadata_image_cache_jobs.next_attempt_at <= NOW()
					THEN EXCLUDED.next_attempt_at
				ELSE metadata_image_cache_jobs.next_attempt_at
			END,
			locked_at = CASE
				WHEN metadata_image_cache_jobs.source_path IS DISTINCT FROM EXCLUDED.source_path
					THEN NULL
				WHEN metadata_image_cache_jobs.status = 'failed'
					AND metadata_image_cache_jobs.next_attempt_at <= NOW()
					THEN NULL
				WHEN $%d::boolean
					AND metadata_image_cache_jobs.status = 'succeeded'
					THEN NULL
				ELSE metadata_image_cache_jobs.locked_at
			END,
			locked_by = CASE
				WHEN metadata_image_cache_jobs.source_path IS DISTINCT FROM EXCLUDED.source_path
					THEN ''
				WHEN metadata_image_cache_jobs.status = 'failed'
					AND metadata_image_cache_jobs.next_attempt_at <= NOW()
					THEN ''
				WHEN $%d::boolean
					AND metadata_image_cache_jobs.status = 'succeeded'
					THEN ''
				ELSE metadata_image_cache_jobs.locked_by
			END,
			last_error = CASE
				WHEN metadata_image_cache_jobs.source_path IS DISTINCT FROM EXCLUDED.source_path
					THEN ''
				WHEN metadata_image_cache_jobs.status = 'failed'
					AND metadata_image_cache_jobs.next_attempt_at <= NOW()
					THEN ''
				WHEN $%d::boolean
					AND metadata_image_cache_jobs.status = 'succeeded'
					THEN ''
				ELSE metadata_image_cache_jobs.last_error
			END,
			completed_at = CASE
				WHEN metadata_image_cache_jobs.source_path IS DISTINCT FROM EXCLUDED.source_path
					THEN NULL
				WHEN metadata_image_cache_jobs.status = 'failed'
					AND metadata_image_cache_jobs.next_attempt_at <= NOW()
					THEN NULL
				WHEN $%d::boolean
					AND metadata_image_cache_jobs.status = 'succeeded'
					THEN NULL
				ELSE metadata_image_cache_jobs.completed_at
			END,
			-- A running copy already holds its destination. Let it finish
			-- before publishing a still at new coordinates, just as an
			-- explicit re-read must publish after the current copy.
			rerun_requested = CASE
				WHEN metadata_image_cache_jobs.source_path IS DISTINCT FROM EXCLUDED.source_path
					THEN false
				WHEN metadata_image_cache_jobs.status = 'running' AND (
					$%d::boolean OR (EXCLUDED.target_type = 'episode' AND
						(metadata_image_cache_jobs.series_id, metadata_image_cache_jobs.content_type,
						 metadata_image_cache_jobs.provider_id, metadata_image_cache_jobs.provider_content_id,
						 metadata_image_cache_jobs.season_number, metadata_image_cache_jobs.episode_number)
						IS DISTINCT FROM
						(EXCLUDED.series_id, EXCLUDED.content_type, EXCLUDED.provider_id,
						 EXCLUDED.provider_content_id, EXCLUDED.season_number, EXCLUDED.episode_number))
				) THEN true
				ELSE metadata_image_cache_jobs.rerun_requested
			END,
			updated_at = NOW()
		WHERE metadata_image_cache_jobs.source_path IS DISTINCT FROM EXCLUDED.source_path
		   OR metadata_image_cache_jobs.status IN ('queued', 'running')
		   OR (
			   metadata_image_cache_jobs.status = 'failed'
			   AND metadata_image_cache_jobs.next_attempt_at <= NOW()
		   )
		   OR (
			   $%d::boolean
			   AND metadata_image_cache_jobs.status = 'succeeded'
		   )`

func (r *ImageCacheJobRepository) enqueueBatchChunk(ctx context.Context, inputs []EnqueueImageCacheJobInput, requeueSucceeded, reread bool, hold time.Duration, queued *[]EnqueueImageCacheJobInput) (int, error) {
	var sql strings.Builder
	args := make([]any, 0, len(inputs)*11+2)
	// Arg 1 is the hold. Rows re-queued by the conflict branch below take the
	// inserted row's next_attempt_at, so both paths honor it.
	args = append(args, intervalLiteral(max(hold, 0)))
	sql.WriteString(`
		INSERT INTO metadata_image_cache_jobs (
			target_type, target_content_id, target_language, series_id, source_path,
			provider_id, provider_content_id, content_type, image_type,
			season_number, episode_number, status, attempt_count,
			next_attempt_at, locked_at, locked_by, last_error,
			created_at, updated_at, completed_at
		) VALUES `)
	for i, in := range inputs {
		if i > 0 {
			sql.WriteString(", ")
		}
		base := len(args)
		fmt.Fprintf(&sql, `($%d, $%d, $%d, $%d, $%d, $%d, $%d, $%d, $%d, $%d, $%d, 'queued', 0, NOW() + $1::interval, NULL, '', '', NOW(), NOW(), NULL)`,
			base+1, base+2, base+3, base+4, base+5,
			base+6, base+7, base+8, base+9, base+10, base+11)
		args = append(args,
			in.TargetType, in.TargetContentID, strings.TrimSpace(in.TargetLanguage), in.SeriesID, in.SourcePath,
			in.ProviderID, in.ProviderContentID, in.ContentType, in.ImageType,
			in.SeasonNumber, in.EpisodeNumber,
		)
	}
	requeueSucceededArg := len(args) + 1
	args = append(args, requeueSucceeded)
	rereadArg := len(args) + 1
	args = append(args, reread)
	fmt.Fprintf(&sql, imageCacheEnqueueConflictSQL,
		requeueSucceededArg,
		requeueSucceededArg,
		requeueSucceededArg,
		requeueSucceededArg,
		requeueSucceededArg,
		requeueSucceededArg,
		requeueSucceededArg,
		rereadArg,
		requeueSucceededArg)

	if queued == nil {
		tag, err := r.pool.Exec(ctx, sql.String(), args...)
		if err != nil {
			return 0, fmt.Errorf("enqueuing metadata image cache jobs: %w", err)
		}
		return int(tag.RowsAffected()), nil
	}
	sql.WriteString(`
		RETURNING target_type, target_content_id, image_type, target_language, source_path, status`)
	rows, err := r.pool.Query(ctx, sql.String(), args...)
	if err != nil {
		return 0, fmt.Errorf("enqueuing metadata image cache jobs: %w", err)
	}
	defer rows.Close()
	affected := 0
	for rows.Next() {
		var in EnqueueImageCacheJobInput
		var status string
		if err := rows.Scan(&in.TargetType, &in.TargetContentID, &in.ImageType, &in.TargetLanguage, &in.SourcePath, &status); err != nil {
			return affected, fmt.Errorf("scanning enqueued metadata image cache job: %w", err)
		}
		affected++
		if status == ImageCacheStatusQueued {
			*queued = append(*queued, in)
		}
	}
	if err := rows.Err(); err != nil {
		return affected, fmt.Errorf("enqueuing metadata image cache jobs: %w", err)
	}
	return affected, nil
}

// imageCacheTargetScope matches every job an interactive refresh of one
// content ID is responsible for: the target's own rows plus the rows of its
// children. Season, episode, and localization jobs are enqueued under their
// own content ID with series_id pointing at the series, so a series-level
// refresh only reaches them through series_id. Item and item_localization
// rows carry series_id = the item's own content ID, so a movie or a
// season/episode target still matches on target_content_id alone. Person
// jobs stay out of scope: a photo an NFO names carries the title's content
// ID in series_id only to confine its read to that title's library roots.
func imageCacheTargetScope(param string) string {
	return "(target_content_id = " + param + " OR (series_id = " + param + " AND target_type <> '" + ImageCacheTargetPerson + "'))"
}

// recoverExpiredRunning releases jobs whose worker lease expired, burning one
// attempt each. A job that runs out of attempts this way parks for the failure
// cooldown rather than forever: repeated lease expiry means workers kept dying,
// which says nothing about whether the artwork itself is usable.
func (r *ImageCacheJobRepository) recoverExpiredRunning(ctx context.Context, targetContentID string) error {
	query := `
		UPDATE metadata_image_cache_jobs
		SET status = CASE
				WHEN attempt_count + 1 >= $2 THEN 'failed'
				ELSE 'queued'
			END,
			attempt_count = attempt_count + 1,
			next_attempt_at = CASE
				WHEN attempt_count + 1 >= $2 THEN NOW() + $3::interval
				ELSE NOW()
			END,
			locked_at = NULL,
			locked_by = '',
			last_error = CASE
				WHEN attempt_count + 1 >= $2 THEN left('worker lease expired too many times', 2000)
				ELSE last_error
			END,
			updated_at = NOW()
		WHERE status = 'running'
		  AND locked_at < NOW() - $1::interval
	`
	args := []any{
		intervalLiteral(ImageCacheLeaseDuration),
		imageCacheMaxAttempts,
		intervalLiteral(imageCacheFailedCooldown),
	}
	if targetContentID != "" {
		query += " AND " + imageCacheTargetScope("$4")
		args = append(args, targetContentID)
	}
	_, err := r.pool.Exec(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("recovering expired metadata image cache jobs: %w", err)
	}
	return nil
}

func (r *ImageCacheJobRepository) ClaimDue(ctx context.Context, workerID string, limit int) ([]*models.MetadataImageCacheJob, error) {
	if r == nil || r.pool == nil || limit <= 0 {
		return nil, nil
	}
	if err := r.recoverExpiredRunning(ctx, ""); err != nil {
		return nil, err
	}
	return r.claimDue(ctx, workerID, "", limit)
}

func (r *ImageCacheJobRepository) retryTargetNow(ctx context.Context, targetContentID string) error {
	if r == nil || r.pool == nil {
		return nil
	}
	targetContentID = strings.TrimSpace(targetContentID)
	if targetContentID == "" {
		return nil
	}
	if err := r.recoverExpiredRunning(ctx, targetContentID); err != nil {
		return err
	}
	// attempt_count is preserved: a manual refresh buys the target one
	// immediate retry, it does not reset the retry budget a background worker
	// already spent on artwork that keeps failing. Failed rows are requeued
	// regardless of their timer; queued rows are only pulled forward while
	// they are still deferred, or carry a missing-storage or artwork-store
	// deferral to start over, so the reset stays a small, one-off write.
	// CacheTargetArtwork runs this once per refresh, not once per poll.
	query := `
		UPDATE metadata_image_cache_jobs
		SET status = 'queued',
			next_attempt_at = NOW(),
			locked_at = NULL,
			locked_by = '',
			-- A deferral for missing storage, or for an artwork store that is
			-- full or not answering, starts over, so a refresh does not push
			-- it to the long repeat delay.
			last_error = CASE WHEN starts_with(last_error, $2) OR last_error = ANY($3) THEN '' ELSE last_error END,
			completed_at = NULL,
			updated_at = NOW()
		WHERE ` + imageCacheTargetScope("$1") + `
		  AND status IN ('queued', 'failed')
		  AND (status = 'failed' OR next_attempt_at > NOW() OR starts_with(last_error, $2) OR last_error = ANY($3))
		  AND NOT ` + heldLocalDiscoverySQL
	_, err := r.pool.Exec(ctx, query, targetContentID, localImageStorageUnavailable, imageCacheStorageWaits)
	if err != nil {
		return fmt.Errorf("retrying target metadata image cache jobs: %w", err)
	}
	return nil
}

func (r *ImageCacheJobRepository) claimDueForTarget(ctx context.Context, workerID, targetContentID string, limit int) ([]*models.MetadataImageCacheJob, error) {
	targetContentID = strings.TrimSpace(targetContentID)
	if targetContentID == "" {
		return nil, nil
	}
	return r.claimDue(ctx, workerID, targetContentID, limit)
}

func (r *ImageCacheJobRepository) targetHasRunningJobs(ctx context.Context, targetContentID string) (bool, error) {
	if r == nil || r.pool == nil {
		return false, nil
	}
	targetContentID = strings.TrimSpace(targetContentID)
	if targetContentID == "" {
		return false, nil
	}
	query := `
		SELECT EXISTS (
			SELECT 1
			FROM metadata_image_cache_jobs
			WHERE ` + imageCacheTargetScope("$1") + `
			  AND status = 'running'`
	var running bool
	if err := r.pool.QueryRow(ctx, query+")", targetContentID).Scan(&running); err != nil {
		return false, fmt.Errorf("checking running metadata image cache jobs: %w", err)
	}
	return running, nil
}

// claimDue claims due queued jobs, optionally only those for one target scope.
func (r *ImageCacheJobRepository) claimDue(ctx context.Context, workerID, targetContentID string, limit int) ([]*models.MetadataImageCacheJob, error) {
	if r == nil || r.pool == nil || limit <= 0 {
		return nil, nil
	}
	args := []any{limit, workerID}
	if targetContentID != "" {
		args = append(args, targetContentID, imageCacheStorageWaits)
	}
	rows, err := r.pool.Query(ctx, claimDueQuery(targetContentID != ""), args...)
	if err != nil {
		return nil, fmt.Errorf("claiming metadata image cache jobs: %w", err)
	}
	return scanClaimedImageCacheJobs(rows, limit)
}

// claimDueQuery claims up to $1 due jobs for worker $2, within target scope
// $3 when targeted, leaving out jobs whose last error is one of $4.
func claimDueQuery(targeted bool) string {
	due := "next_attempt_at <= NOW()"
	if targeted {
		// A refresh's own discoveries are its to copy now, hold or not.
		due = "(" + due + " OR " + heldLocalDiscoverySQL + ")"
	}
	query := `
		WITH due AS (
			SELECT id
			FROM metadata_image_cache_jobs
			WHERE status = 'queued'
			  AND ` + due + `
	`
	if targeted {
		// retryTargetNow cleared the waits of earlier attempts, so a job that
		// waits for the artwork store has had its try in this refresh. Taking
		// it again whenever it is due would keep the refresh going for as long
		// as an outage lasts.
		query += " AND " + imageCacheTargetScope("$3") + " AND last_error <> ALL($4)"
	}
	return query + `
			ORDER BY next_attempt_at ASC, id ASC
			LIMIT $1
			FOR UPDATE SKIP LOCKED
		)
		UPDATE metadata_image_cache_jobs j
		SET status = 'running',
			locked_at = NOW(),
			locked_by = $2,
			-- A copy claimed now reads the file after any re-read asked
			-- for while an earlier copy ran, so it answers that request.
			rerun_requested = false,
			updated_at = NOW()
		FROM due
		WHERE j.id = due.id
		RETURNING ` + imageCacheJobReturningColumns
}

const imageCacheJobReturningColumns = `
			j.id, j.target_type, j.target_content_id, j.target_language, j.series_id,
			j.source_path, j.provider_id, j.provider_content_id,
			j.content_type, j.image_type, j.season_number, j.episode_number,
			j.status, j.attempt_count, j.next_attempt_at, j.locked_at,
			j.locked_by, j.last_error, j.created_at, j.updated_at, j.completed_at
	`

func scanClaimedImageCacheJobs(rows pgx.Rows, sizeHint int) ([]*models.MetadataImageCacheJob, error) {
	defer rows.Close()
	jobs := make([]*models.MetadataImageCacheJob, 0, sizeHint)
	for rows.Next() {
		job := new(models.MetadataImageCacheJob)
		if err := rows.Scan(
			&job.ID, &job.TargetType, &job.TargetContentID, &job.TargetLanguage, &job.SeriesID,
			&job.SourcePath, &job.ProviderID, &job.ProviderContentID,
			&job.ContentType, &job.ImageType, &job.SeasonNumber, &job.EpisodeNumber,
			&job.Status, &job.AttemptCount, &job.NextAttemptAt, &job.LockedAt,
			&job.LockedBy, &job.LastError, &job.CreatedAt, &job.UpdatedAt, &job.CompletedAt,
		); err != nil {
			return nil, fmt.Errorf("scanning metadata image cache job: %w", err)
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating metadata image cache jobs: %w", err)
	}
	return jobs, nil
}

// MarkSucceeded finalizes a job only if the caller still owns the lease
// (status running, locked_by matches). EnqueueBatch can repurpose a running
// row with a new source and a cleared lease; the ownership guard stops a
// stale worker from marking that replacement job complete and dropping the
// new artwork.
//
// A row with rerun_requested set (an explicit re-read arrived while this copy
// ran, so it may have read the file before the request) goes back to the queue
// instead, as a fresh job: attempts reset, due now, lease and flag cleared. A
// worker claims the successor only after this update, so the successor's bytes
// publish last.
func (r *ImageCacheJobRepository) MarkSucceeded(ctx context.Context, id int64, lockedBy string) error {
	_, err := r.pool.Exec(ctx, `
		UPDATE metadata_image_cache_jobs
		SET status = CASE WHEN rerun_requested THEN 'queued' ELSE 'succeeded' END,
			attempt_count = CASE WHEN rerun_requested THEN 0 ELSE attempt_count END,
			next_attempt_at = CASE WHEN rerun_requested THEN NOW() ELSE next_attempt_at END,
			completed_at = CASE WHEN rerun_requested THEN NULL ELSE NOW() END,
			rerun_requested = false,
			locked_at = NULL,
			locked_by = '',
			last_error = '',
			updated_at = NOW()
		WHERE id = $1
		  AND status = 'running'
		  AND locked_by = $2
	`, id, lockedBy)
	if err != nil {
		return fmt.Errorf("marking metadata image cache job succeeded: %w", err)
	}
	return nil
}

// DiscardClaimed deletes a claimed job that ended without its source reaching
// the target, because the target shows another source by now. Recording it as
// succeeded would make a later enqueue of its source a no-op, although the
// target never got that source's copy. The lease guard matches MarkSucceeded,
// and so does a row with rerun_requested: it goes back to the queue.
func (r *ImageCacheJobRepository) DiscardClaimed(ctx context.Context, id int64, lockedBy string) error {
	tag, err := r.pool.Exec(ctx, `
		DELETE FROM metadata_image_cache_jobs
		WHERE id = $1
		  AND status = 'running'
		  AND locked_by = $2
		  AND NOT rerun_requested
	`, id, lockedBy)
	if err != nil {
		return fmt.Errorf("discarding superseded metadata image cache job: %w", err)
	}
	if tag.RowsAffected() > 0 {
		return nil
	}
	// The lease is lost, which MarkSucceeded ignores, or a re-read is
	// requested, which it queues.
	return r.MarkSucceeded(ctx, id, lockedBy)
}

// MarkFailed records a failed attempt, parking known-terminal failures and
// applying backoff to retryable failures. Lease ownership is guarded for the
// same reason as MarkSucceeded, and a row with rerun_requested returns to the
// queue as a fresh job in the same way: the failure belongs to a copy the
// explicit re-read has already outdated.
func (r *ImageCacheJobRepository) MarkFailed(ctx context.Context, id int64, attemptCount int, lockedBy string, errText string) error {
	disposition := classifyImageCacheFailure(attemptCount, errText)

	_, err := r.pool.Exec(ctx, `
		UPDATE metadata_image_cache_jobs
		SET status = CASE WHEN rerun_requested THEN 'queued' ELSE $2::text END,
			attempt_count = CASE WHEN rerun_requested THEN 0 ELSE $3::integer END,
			next_attempt_at = CASE WHEN rerun_requested THEN NOW() ELSE NOW() + $4::interval END,
			rerun_requested = false,
			locked_at = NULL,
			locked_by = '',
			last_error = CASE WHEN rerun_requested THEN '' ELSE left($5, 2000) END,
			updated_at = NOW()
		WHERE id = $1
		  AND status = 'running'
		  AND locked_by = $6
	`, id, disposition.status, disposition.attempt, intervalLiteral(disposition.retryDelay), errText, lockedBy)
	if err != nil {
		return fmt.Errorf("marking metadata image cache job failed: %w", err)
	}
	return nil
}

// localArtworkReplayHeartbeatWindow is how recent a heartbeat must be to count
// as a live node. A node beats every 15 s and only logs a failed beat, so an
// older node whose beats fail for a while (pool contention during a rollout)
// may still be draining; the window is far past that, and a later replay costs
// only the wait.
const localArtworkReplayHeartbeatWindow = "15 minutes"

// ReplayRefusedLocalArtwork requeues, once, the local artwork jobs that
// builds before the leaf and folder checks compared sizes and times refused
// for an inode change a network file system made on its own. Those builds
// parked the job for good under one of two texts (see
// isStableProviderImageFailure), and an older worker that is still running
// would park a requeued job again, so the replay waits until no node that
// heartbeated within localArtworkReplayHeartbeatWindow left build_revision
// empty, as every build before it did.
//
// It reports done once the one-time requeue has run, here or on another node;
// false means an older build is still live and the caller asks again later.
// The state row is locked, so two nodes cannot both requeue. Both clocks are
// the database's, so no clock of a replica is compared.
func (r *ImageCacheJobRepository) ReplayRefusedLocalArtwork(ctx context.Context) (bool, error) {
	if r == nil || r.pool == nil {
		return false, nil
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("beginning local artwork replay: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var done bool
	if err := tx.QueryRow(ctx, `
		SELECT done_at IS NOT NULL FROM local_artwork_replay_state WHERE id = 1 FOR UPDATE
	`).Scan(&done); err != nil {
		return false, fmt.Errorf("reading local artwork replay state: %w", err)
	}
	if done {
		return true, nil
	}
	var olderBuildLive bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM node_heartbeats
			WHERE updated_at > now() - interval '`+localArtworkReplayHeartbeatWindow+`'
			  AND build_revision IS NULL
		)
	`).Scan(&olderBuildLive); err != nil {
		return false, fmt.Errorf("checking for live older builds: %w", err)
	}
	if olderBuildLive {
		return false, nil
	}
	if _, err := tx.Exec(ctx, `
		UPDATE metadata_image_cache_jobs
		SET status = 'queued',
			attempt_count = 0,
			next_attempt_at = now(),
			locked_at = NULL,
			locked_by = '',
			last_error = '',
			updated_at = now()
		WHERE status IN ('queued', 'failed', 'running')
		  AND `+localImageCacheSourceSQL+`
		  AND (starts_with(last_error, $1) OR starts_with(last_error, $2))
	`, "local image is not a regular file", "local image path outside library roots"); err != nil {
		return false, fmt.Errorf("requeueing refused local artwork jobs: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE local_artwork_replay_state SET done_at = now() WHERE id = 1`); err != nil {
		return false, fmt.Errorf("recording local artwork replay: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("committing local artwork replay: %w", err)
	}
	return true, nil
}

// RequeueClaimed returns claimed-but-unprocessed jobs to the queue without
// burning a retry attempt. Used when a run is cancelled before its workers
// start, so the jobs do not sit locked until the lease expires.
func (r *ImageCacheJobRepository) RequeueClaimed(ctx context.Context, ids []int64, workerID string) error {
	if r == nil || r.pool == nil || len(ids) == 0 {
		return nil
	}
	_, err := r.pool.Exec(ctx, `
		UPDATE metadata_image_cache_jobs
		SET status = 'queued',
			-- A job claimed before it was due (a held discovery or a
			-- deferral) keeps its wait.
			next_attempt_at = GREATEST(next_attempt_at, NOW()),
			locked_at = NULL,
			locked_by = '',
			updated_at = NOW()
		WHERE id = ANY($1)
		  AND status = 'running'
		  AND locked_by = $2
	`, ids, workerID)
	if err != nil {
		return fmt.Errorf("requeueing claimed metadata image cache jobs: %w", err)
	}
	return nil
}

// CurrentTargetSourcePath reports the source path currently stored on the
// job's target row so the processor can confirm it still owns the artwork
// before uploading to the deterministic storage key. Returns ("", nil) when
// the row no longer exists or the target type is unknown.
func (r *ImageCacheJobRepository) CurrentTargetSourcePath(ctx context.Context, job *models.MetadataImageCacheJob) (string, error) {
	if r == nil || r.pool == nil || job == nil {
		return "", nil
	}
	query, args, ok := currentTargetSourceQuery(job)
	if !ok {
		return "", nil
	}
	var current string
	err := r.pool.QueryRow(ctx, query, args...).Scan(&current)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading current target source path: %w", err)
	}
	return current, nil
}

func currentTargetSourceQuery(job *models.MetadataImageCacheJob) (string, []any, bool) {
	switch job.TargetType {
	case ImageCacheTargetItem:
		col, ok := itemArtworkSourceColumn(job.ImageType)
		if !ok {
			col, ok = itemOnlyArtworkSourceColumn(job.ImageType)
		}
		if !ok {
			return "", nil, false
		}
		return fmt.Sprintf("SELECT %s FROM media_items WHERE content_id = $1", col),
			[]any{job.TargetContentID}, true
	case ImageCacheTargetItemBackdrop:
		return "SELECT source_path FROM media_item_backdrops WHERE id = $1::bigint",
			[]any{job.TargetContentID}, true
	case ImageCacheTargetItemLocalization:
		col, ok := itemArtworkSourceColumn(job.ImageType)
		if !ok {
			return "", nil, false
		}
		return fmt.Sprintf("SELECT %s FROM media_item_localizations WHERE content_id = $1 AND language = $2", col),
			[]any{job.TargetContentID, job.TargetLanguage}, true
	case ImageCacheTargetSeason:
		slot := ImageCacheImagePoster
		if job.ImageType == ImageCacheImageBackdrop {
			slot = ImageCacheImageBackdrop
		}
		return fmt.Sprintf("SELECT %s_source_path FROM seasons WHERE content_id = $1", slot),
			[]any{job.TargetContentID}, true
	case ImageCacheTargetSeasonLocalization:
		return "SELECT poster_source_path FROM season_localizations WHERE season_content_id = $1 AND language = $2",
			[]any{job.TargetContentID, job.TargetLanguage}, true
	case ImageCacheTargetEpisode:
		return "SELECT still_source_path FROM episodes WHERE content_id = $1",
			[]any{job.TargetContentID}, true
	case ImageCacheTargetPerson:
		return "SELECT photo_source_path FROM people WHERE id = $1::bigint",
			[]any{job.TargetContentID}, true
	default:
		return "", nil, false
	}
}

func itemArtworkSourceColumn(imageType string) (string, bool) {
	switch imageType {
	case ImageCacheImagePoster:
		return "poster_source_path", true
	case ImageCacheImageBackdrop:
		return "backdrop_source_path", true
	case ImageCacheImageLogo:
		return "logo_source_path", true
	default:
		return "", false
	}
}

// itemOnlyArtworkSlot is an item image slot that localizations do not carry.
type itemOnlyArtworkSlot struct {
	imageType    string
	sourceColumn string
	pathColumn   string
}

// itemOnlyArtworkSlots lists those slots in the order the provider-artwork
// backfill walks them.
var itemOnlyArtworkSlots = [...]itemOnlyArtworkSlot{
	{ImageCacheImageBanner, "banner_source_path", "banner_path"},
	{ImageCacheImageThumb, "thumb_source_path", "thumb_path"},
	{ImageCacheImageClearArt, "clearart_source_path", "clearart_path"},
	{ImageCacheImageDisc, "disc_source_path", "disc_path"},
}

// itemOnlyArtworkSourceColumn names the source column of the item slots that
// localizations do not carry.
func itemOnlyArtworkSourceColumn(imageType string) (string, bool) {
	for _, slot := range itemOnlyArtworkSlots {
		if slot.imageType == imageType {
			return slot.sourceColumn, true
		}
	}
	return "", false
}

// itemOnlyArtworkRepairBranches adds the item-only slots to
// enqueueArtworkRepair's candidates, one branch per slot as for the other
// columns, so a repair by path can use each slot's partial path index.
func itemOnlyArtworkRepairBranches() string {
	var b strings.Builder
	for _, slot := range itemOnlyArtworkSlots {
		fmt.Fprintf(&b, `
			UNION ALL
			SELECT
				'%[1]s'::text,
				'item'::text,
				mi.content_id,
				''::text,
				mi.content_id,
				mi.%[2]s,
				mi.type,
				NULL::integer,
				NULL::integer,
				mi.tmdb_id,
				mi.tvdb_id,
				mi.imdb_id
			FROM media_items mi
			WHERE mi.%[2]s LIKE '%%://%%'
			  AND lower(mi.%[2]s) NOT LIKE ALL (@recachableSchemes)
			  AND ((cardinality($2::text[]) = 0 AND (mi.%[3]s LIKE '%%://%%' OR mi.%[3]s = '')) OR (mi.%[3]s = ANY($2) AND mi.%[3]s <> ''))`,
			slot.imageType, slot.sourceColumn, slot.pathColumn)
	}
	return b.String()
}

// Walk the retention index in completion order. Once a retention period has
// passed, revisit earlier jobs whose targets may have changed or disappeared.
// Even a slow pass must reach every job already finished when it started,
// except one an enqueue holds locked, which waits for the next pass. New
// completions cannot keep that pass open forever.
const imageCacheRetentionCursorSQL = `
	SELECT c.*,
	       c.cycle_started_at < $1 AND NOT EXISTS (
	           SELECT 1 FROM metadata_image_cache_jobs
	           WHERE status = 'succeeded' AND completed_at < c.cycle_started_at
	             AND (completed_at, id) > (c.after_completed_at, c.after_id)
	       ) AS restart
	FROM metadata_image_cache_retention_cursor c`

const imageCacheRetentionPageSQL = `
	SELECT id, completed_at, target_type, target_content_id COLLATE "C" AS target_content_id,
	       image_type, target_language, source_path
	FROM metadata_image_cache_jobs
	WHERE status = 'succeeded' AND completed_at < $1
	  AND (completed_at, id) > (
	      SELECT CASE WHEN restart THEN '-infinity' ELSE after_completed_at END, after_id
	      FROM sweep
	  )`

// HasDrainWork reports whether any job is due, running (its lease may need
// recovery) or due for a retention check. Only the drain checks the targets.
func (r *ImageCacheJobRepository) HasDrainWork(ctx context.Context, succeededBefore time.Time) (bool, error) {
	var found bool
	err := r.pool.QueryRow(ctx, `
		WITH sweep AS (`+imageCacheRetentionCursorSQL+`)
		SELECT EXISTS (SELECT 1 FROM metadata_image_cache_jobs WHERE status = 'queued' AND next_attempt_at <= NOW())
			OR EXISTS (SELECT 1 FROM metadata_image_cache_jobs WHERE status = 'running')
			OR EXISTS (`+imageCacheRetentionPageSQL+`)`,
		succeededBefore).Scan(&found)
	if err != nil {
		return false, fmt.Errorf("checking for metadata image cache work: %w", err)
	}
	return found, nil
}

// A slot can already name a new source while still serving the previous
// image. Only a succeeded job for that source proves that its copy landed.
// Use reconciliation's key columns and stored-path checks. CASE probes just
// the job's slot, and OFFSET 0 keeps each lookup on the target's primary key
// instead of letting PostgreSQL hash the catalog for a small batch.
func imageCacheJobStillStoredSQL() string {
	var b strings.Builder
	b.WriteString("CASE")
	for _, slot := range artworkSweepSurfaces() {
		var target string
		image := strings.TrimSuffix(slot.pathCol, "_path")
		switch slot.table {
		case "media_items":
			target = ImageCacheTargetItem
		case "media_item_localizations":
			target = ImageCacheTargetItemLocalization
		case "media_item_backdrops":
			// Reconciliation clears local-only backdrops instead of
			// resetting them to a provider URL, so it omits the source.
			target, image, slot.sourceCol = ImageCacheTargetItemBackdrop, ImageCacheImageBackdrop, "source_path"
		case "seasons":
			target = ImageCacheTargetSeason
		case "season_localizations":
			target = ImageCacheTargetSeasonLocalization
		case "episodes":
			target = ImageCacheTargetEpisode
		case "people":
			target, image = ImageCacheTargetPerson, ImageCacheImageProfile
		default:
			continue
		}
		key := "d.target_content_id"
		if slot.keyCols[0].kind == artworkSweepKeyInt64 {
			key += "::bigint"
		}
		match := slot.keyCols[0].column + " = " + key
		if len(slot.keyCols) == 2 {
			match += " AND " + slot.keyCols[1].column + " = d.target_language"
		}
		fmt.Fprintf(&b, `
			WHEN d.target_type = '%s' AND d.image_type = '%s' THEN EXISTS (
				SELECT 1 FROM %s WHERE %s AND %s = d.source_path AND %s OFFSET 0
			)`, target, image, slot.table, match, slot.sourceCol, slot.cachedPredicate())
	}
	b.WriteString(" ELSE false END")
	return b.String()
}

// Locking the cursor serializes drains. Locking the page prevents deletion
// of a job a refresh has just requeued. Advance past the whole page, including
// retained jobs, without rewriting their completion times.
var pruneSucceededJobsSQL = `
	WITH sweep AS (` + imageCacheRetentionCursorSQL + `
		FOR UPDATE OF c SKIP LOCKED
	), due AS (` + imageCacheRetentionPageSQL + `
		ORDER BY completed_at, id
		LIMIT $2
		FOR UPDATE SKIP LOCKED
	), advanced AS (
		UPDATE metadata_image_cache_retention_cursor c
		SET after_completed_at = tail.completed_at, after_id = tail.id,
		    cycle_started_at = CASE WHEN sweep.restart THEN $3 ELSE sweep.cycle_started_at END
		FROM sweep, (SELECT completed_at, id FROM due ORDER BY completed_at DESC, id DESC LIMIT 1) tail
		WHERE c.singleton = sweep.singleton
	)
	DELETE FROM metadata_image_cache_jobs j
	USING due d
	WHERE j.id = d.id AND NOT (` + imageCacheJobStillStoredSQL() + `)`

// DeleteSucceededBefore checks at most limit old jobs and returns the number
// deleted. Use the same clock as the cutoff for the next retention check.
func (r *ImageCacheJobRepository) DeleteSucceededBefore(ctx context.Context, before time.Time, limit int) (int, error) {
	if r == nil || r.pool == nil || limit <= 0 {
		return 0, nil
	}
	tag, err := r.pool.Exec(ctx, pruneSucceededJobsSQL, before, limit, before.Add(imageCacheSucceededRetention))
	if err != nil {
		return 0, fmt.Errorf("deleting old succeeded metadata image cache jobs: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// EnqueueArtworkRepair regenerates confirmed missing cached revisions without
// replacing catalog pointers. Surviving variants keep serving during repair.
func (r *ImageCacheJobRepository) EnqueueArtworkRepair(ctx context.Context, paths []string, limit int) (int, error) {
	if len(paths) == 0 {
		return 0, nil
	}
	return r.enqueueArtworkRepair(ctx, limit, paths)
}

const imageCacheDiscoverySurfaceCount = 15
const imageCachePosterPathColumn = "poster_path"
const imageCacheBackdropPathColumn = "backdrop_path"
const imageCacheLogoPathColumn = "logo_path"

func (r *ImageCacheJobRepository) EnqueueExistingProviderArtwork(ctx context.Context, cursor imageCacheDiscoveryCursor, limit int) (imageCacheDiscoveryPage, error) {
	page := imageCacheDiscoveryPage{Next: cursor}
	if r == nil || r.pool == nil || limit <= 0 {
		page.Complete = true
		return page, nil
	}
	if cursor.Surface < 0 {
		cursor = imageCacheDiscoveryCursor{}
	}
	if cursor.Surface >= imageCacheDiscoverySurfaceCount {
		page.Next = cursor
		page.Complete = true
		return page, nil
	}

	// Query one source surface at a time and advance by its native primary key.
	// This avoids rebuilding and sorting the union of the full catalog for every
	// page. The explicit collation on the job key is required for PostgreSQL to
	// use an indexed job lookup when source IDs use C collation.
	query, args := imageCacheDiscoveryQuery(cursor, limit)
	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return page, fmt.Errorf("discovering existing provider artwork surface %d: %w", cursor.Surface, err)
	}
	defer rows.Close()

	inputs := make([]EnqueueImageCacheJobInput, 0, limit)
	next := cursor
	for rows.Next() {
		var in EnqueueImageCacheJobInput
		var tmdbID, tvdbID, imdbID string
		var eligible bool
		if err := rows.Scan(
			&in.ImageType,
			&in.TargetType,
			&in.TargetContentID,
			&in.TargetLanguage,
			&in.SeriesID,
			&in.SourcePath,
			&in.ContentType,
			&in.SeasonNumber,
			&in.EpisodeNumber,
			&tmdbID,
			&tvdbID,
			&imdbID,
			&next.Key,
			&next.Subkey,
			&next.NumericKey,
			&eligible,
		); err != nil {
			return page, fmt.Errorf("scanning existing provider artwork surface %d: %w", cursor.Surface, err)
		}
		page.Scanned++
		if eligible {
			fallbackProvider := imageCachePrimaryProvider(tmdbID, tvdbID, imdbID)
			in.ProviderID = imageCacheProviderIDFromSource(in.SourcePath, fallbackProvider)
			in.ProviderContentID = imageCacheProviderContentID(in.ProviderID, tmdbID, tvdbID, imdbID, firstNonEmpty(in.SeriesID, in.TargetContentID))
			in.ContentType = imageCacheContentType(in.ContentType)
			normalized, ok := normalizeImageCacheJobInput(in)
			if !ok {
				continue
			}
			inputs = append(inputs, normalized)
			page.Discovered++
		}
	}
	if err := rows.Err(); err != nil {
		return page, fmt.Errorf("iterating existing provider artwork surface %d: %w", cursor.Surface, err)
	}

	page.Enqueued, err = r.enqueueBatch(ctx, inputs, true)
	if err != nil {
		// Do not return the advanced cursor after a partial enqueue. Rows committed
		// by an earlier chunk are durable, and retrying from the old key is safe.
		return imageCacheDiscoveryPage{Next: cursor}, err
	}
	page.Next = next
	if page.Scanned < limit {
		page.Next = imageCacheDiscoveryCursor{Surface: cursor.Surface + 1}
		page.Complete = page.Next.Surface >= imageCacheDiscoverySurfaceCount
	}
	return page, nil
}

func imageCacheDiscoveryQuery(cursor imageCacheDiscoveryCursor, limit int) (string, []any) {
	sourceQuery, args := imageCacheDiscoverySourceQuery(cursor, limit)
	// Every row in the bounded key page is returned, including rows that are not
	// candidates, so the caller can advance past them. Only candidates probe the
	// job table, and only candidates can be eligible.
	query := strings.ReplaceAll(fmt.Sprintf(`
		WITH source_page AS (
			%s
		), scanned AS (
			SELECT c.*,
			       (c.candidate
			        AND (j.id IS NULL
			             OR j.source_path IS DISTINCT FROM c.source_path
			             OR j.status = 'succeeded'
			             OR (j.status = 'failed' AND j.next_attempt_at <= NOW()))) AS eligible
			FROM source_page c
			LEFT JOIN LATERAL (
				SELECT j.id, j.source_path, j.status, j.next_attempt_at
				FROM metadata_image_cache_jobs j
				WHERE c.candidate
				  AND j.target_type = c.target_type
				  AND j.target_content_id = c.target_content_id COLLATE "default"
				  AND j.image_type = c.image_type
				  AND j.target_language = c.target_language
				LIMIT 1
			) j ON true
		)
		SELECT image_type, target_type, target_content_id, target_language, series_id, source_path,
		       content_type, season_number, episode_number,
		       COALESCE(tmdb_id, ''), COALESCE(tvdb_id, ''), COALESCE(imdb_id, ''),
		       cursor_key, cursor_subkey, cursor_number, eligible
		FROM scanned
		ORDER BY cursor_number, cursor_key, cursor_subkey
	`, sourceQuery), "@nonProviderSchemes", nonProviderImageSchemesSQL)
	return query, args
}

// imageCacheDiscoverySourceQuery bounds each surface to a page of its native
// primary key before any artwork predicate or enrichment join. The key page is
// a plain index range scan, so each page reads at most limit source rows no
// matter how many rows are cached, already queued or parked. Predicates become
// the candidate flag instead of a filter, and joins are LEFT JOINs, so a page
// shorter than limit always means the surface is exhausted.
func imageCacheDiscoverySourceQuery(cursor imageCacheDiscoveryCursor, limit int) (string, []any) {
	candidate := func(sourceColumn, pathColumn string, joined ...string) string {
		parts := []string{
			sourceColumn + ` LIKE '%://%'`,
			`lower(` + sourceColumn + `) NOT LIKE ALL (@nonProviderSchemes)`,
			`(` + pathColumn + ` LIKE '%://%' OR coalesce(` + pathColumn + `, '') = '')`,
		}
		for _, column := range joined {
			parts = append(parts, column+` IS NOT NULL`)
		}
		return `COALESCE(` + strings.Join(parts, `
			         AND `) + `, false) AS candidate`
	}
	imageTypes := [...]string{ImageCacheImagePoster, ImageCacheImageBackdrop, ImageCacheImageLogo}
	sourceColumns := [...]string{"poster_source_path", "backdrop_source_path", "logo_source_path"}
	pathColumns := [...]string{imageCachePosterPathColumn, imageCacheBackdropPathColumn, imageCacheLogoPathColumn}
	textArgs := []any{limit, cursor.Key}
	localizedArgs := []any{limit, cursor.Key, cursor.Subkey}

	itemQuery := func(imageType, sourceColumn, pathColumn string) (string, []any) {
		return fmt.Sprintf(`
			SELECT '%s'::text AS image_type, 'item'::text AS target_type,
			       mi.content_id AS target_content_id, ''::text AS target_language,
			       mi.content_id AS series_id, COALESCE(mi.%s, '') AS source_path,
			       COALESCE(mi.type, '') AS content_type,
			       NULL::integer AS season_number, NULL::integer AS episode_number,
			       mi.tmdb_id, mi.tvdb_id, mi.imdb_id,
			       mi.content_id AS cursor_key, ''::text AS cursor_subkey, 0::bigint AS cursor_number,
			       %s
			FROM (
				SELECT *
				FROM media_items
				WHERE content_id > $2
				ORDER BY content_id
				LIMIT $1
			) mi
		`, imageType, sourceColumn, candidate("mi."+sourceColumn, "mi."+pathColumn)), textArgs
	}

	switch cursor.Surface {
	case 0, 1, 2:
		return itemQuery(imageTypes[cursor.Surface], sourceColumns[cursor.Surface], pathColumns[cursor.Surface])
	case 3, 4, 5:
		index := cursor.Surface - 3
		imageType := imageTypes[index]
		sourceColumn := sourceColumns[index]
		pathColumn := pathColumns[index]
		return fmt.Sprintf(`
			SELECT '%s'::text AS image_type, 'item_localization'::text AS target_type,
			       loc.content_id AS target_content_id, loc.language AS target_language,
			       loc.content_id AS series_id, COALESCE(loc.%s, '') AS source_path,
			       COALESCE(mi.type, '') AS content_type,
			       NULL::integer AS season_number, NULL::integer AS episode_number,
			       mi.tmdb_id, mi.tvdb_id, mi.imdb_id,
			       loc.content_id AS cursor_key, loc.language AS cursor_subkey, 0::bigint AS cursor_number,
			       %s
			FROM (
				SELECT *
				FROM media_item_localizations
				WHERE (content_id, language) > ($2, $3)
				ORDER BY content_id, language
				LIMIT $1
			) loc
			LEFT JOIN media_items mi ON mi.content_id = loc.content_id
		`, imageType, sourceColumn, candidate("loc."+sourceColumn, "loc."+pathColumn, "mi.content_id")), localizedArgs
	case 6, 14:
		// Season posters, and season backdrops after the item-only slots.
		// The image type names the column family: poster_* or backdrop_*.
		imageType := ImageCacheImagePoster
		if cursor.Surface == 14 {
			imageType = ImageCacheImageBackdrop
		}
		return fmt.Sprintf(`
			SELECT '%[1]s'::text AS image_type, 'season'::text AS target_type,
			       s.content_id AS target_content_id, ''::text AS target_language,
			       COALESCE(s.series_id, '') AS series_id, COALESCE(s.%[1]s_source_path, '') AS source_path,
			       'series'::text AS content_type,
			       s.season_number, NULL::integer AS episode_number,
			       mi.tmdb_id, mi.tvdb_id, mi.imdb_id,
			       s.content_id AS cursor_key, ''::text AS cursor_subkey, 0::bigint AS cursor_number,
			       %[2]s
			FROM (
				SELECT *
				FROM seasons
				WHERE content_id > $2
				ORDER BY content_id
				LIMIT $1
			) s
			LEFT JOIN media_items mi ON mi.content_id = s.series_id
		`, imageType, candidate("s."+imageType+"_source_path", "s."+imageType+"_path", "mi.content_id")), textArgs
	case 7:
		return fmt.Sprintf(`
			SELECT 'poster'::text AS image_type, 'season_localization'::text AS target_type,
			       loc.season_content_id AS target_content_id, loc.language AS target_language,
			       COALESCE(s.series_id, '') AS series_id, COALESCE(loc.poster_source_path, '') AS source_path,
			       'series'::text AS content_type,
			       s.season_number, NULL::integer AS episode_number,
			       mi.tmdb_id, mi.tvdb_id, mi.imdb_id,
			       loc.season_content_id AS cursor_key, loc.language AS cursor_subkey, 0::bigint AS cursor_number,
			       %s
			FROM (
				SELECT *
				FROM season_localizations
				WHERE (season_content_id, language) > ($2, $3)
				ORDER BY season_content_id, language
				LIMIT $1
			) loc
			LEFT JOIN seasons s ON s.content_id = loc.season_content_id
			LEFT JOIN media_items mi ON mi.content_id = s.series_id
		`, candidate("loc.poster_source_path", "loc.poster_path", "s.content_id", "mi.content_id")), localizedArgs
	case 8:
		return fmt.Sprintf(`
			SELECT 'still'::text AS image_type, 'episode'::text AS target_type,
			       e.content_id AS target_content_id, ''::text AS target_language,
			       COALESCE(e.series_id, '') AS series_id, COALESCE(e.still_source_path, '') AS source_path,
			       'series'::text AS content_type,
			       e.season_number, e.episode_number,
			       mi.tmdb_id, mi.tvdb_id, mi.imdb_id,
			       e.content_id AS cursor_key, ''::text AS cursor_subkey, 0::bigint AS cursor_number,
			       %s
			FROM (
				SELECT *
				FROM episodes
				WHERE content_id > $2
				ORDER BY content_id
				LIMIT $1
			) e
			LEFT JOIN media_items mi ON mi.content_id = e.series_id
		`, candidate("e.still_source_path", "e.still_path", "mi.content_id")), textArgs
	case 9:
		return fmt.Sprintf(`
			SELECT 'profile'::text AS image_type, 'person'::text AS target_type,
			       p.id::text AS target_content_id, ''::text AS target_language,
			       ''::text AS series_id, COALESCE(p.photo_source_path, '') AS source_path,
			       'people'::text AS content_type,
			       NULL::integer AS season_number, NULL::integer AS episode_number,
			       p.tmdb_id, p.tvdb_id, p.imdb_id,
			       ''::text AS cursor_key, ''::text AS cursor_subkey, p.id::bigint AS cursor_number,
			       %s
			FROM (
				SELECT *
				FROM people
				WHERE id > $2
				ORDER BY id
				LIMIT $1
			) p
		`, candidate("p.photo_source_path", "p.photo_path")), []any{limit, cursor.NumericKey}
	case 10, 11, 12, 13:
		// Banner, thumb, clear art and disc art, one surface each like 0-2.
		slot := itemOnlyArtworkSlots[cursor.Surface-10]
		return itemQuery(slot.imageType, slot.sourceColumn, slot.pathColumn)
	default:
		return `SELECT NULL WHERE false`, []any{limit}
	}
}

// ladderRecachableSchemesSQL lists the source schemes that the ladder backfill
// and the repair of missing images cannot re-download, for use as a NOT LIKE
// ALL guard. It deliberately differs from nonProviderImageSchemesSQL by
// omitting file:// and nfo+: local artwork IS re-cacheable (the processor's
// fetchLocalSource reads a sidecar back, confined to the owning library's
// roots), so excluding it would leave it on the old ladder forever, or missing.
const ladderRecachableSchemesSQL = `ARRAY['s3://%', 'local://%', 'upload://%', 'generated://%']`

// ladderRungLiteral renders the SQL LIKE pattern matching an object key at the
// rung this ladder version added for an image type. It is derived from the
// ladder rather than spelled out, so it cannot drift from
// artworkkey.VariantWidths.
//
// The pattern matches both key forms: revisioned ("…/w780.<revision>.webp") and
// legacy ("…/w780.webp"). Both contain "/w780." — matching only one of them
// would make the sweep never converge, so both are covered by test.
func ladderRungLiteral(imageType string) string {
	return "'%/" + imagesize.Variant(imageType, imagesize.Large) + ".%'"
}

// ladderMissingRungSQL is the artwork-state predicate behind the whole ladder
// backfill: true when nothing proves the cached artwork at pathColumn already
// carries the rung this ladder version added.
//
// The proof is the artwork revision manifest, which the cacher rewrites on every
// re-cache (imagecache.trackRevision runs before upload, whether or not any
// object actually needed uploading). A row whose manifest lists the new rung is
// done; a row whose manifest predates it, or that has no manifest at all —
// artwork cached before that table existed — still needs regenerating.
//
// Keying completion on artwork state rather than job bookkeeping is what makes
// the sweep safe to run on a cluster: a node that dies mid-batch, a node still
// running an older revision that regenerates only the old rungs, and a job that
// exhausted its retries all leave the manifest unchanged, so the row simply
// stays a candidate instead of being recorded as finished.
func ladderMissingRungSQL(pathColumn, rungPattern string) string {
	return fmt.Sprintf(`NOT EXISTS (
					SELECT 1
					FROM artwork_revision_gc_candidates m
					WHERE m.original_path = %s
					  AND EXISTS (
						  SELECT 1 FROM unnest(m.object_keys || m.published_keys) k WHERE k LIKE %s
					  )
				)`, pathColumn, rungPattern)
}

// ladderCandidateRowsSQL is the set of cached artwork still missing the rung its
// image type gained at the current artworkkey.LadderVersion.
//
// Only poster, still, backdrop, and logo appear: those are the types whose
// ladder has changed. Re-downloading headshots and the extended item artwork
// would spend the same bandwidth to produce byte-identical rungs. Revisit this
// list together with artworkkey.VariantWidths and ladderTypesWithAddedRung.
func ladderCandidateRowsSQL() string {
	return ladderCandidateRowsWhereSQL(ladderMissingRungSQL)
}

// ladderCandidateRowsWhereSQL is ladderCandidateRowsSQL with missing deciding,
// for a path column and rung pattern, which cached artwork is a candidate.
//
//nolint:funlen // one statement with a UNION arm per surface, moved from ladderCandidateRowsSQL
func ladderCandidateRowsWhereSQL(missing func(pathColumn, rungPattern string) string) string {
	return strings.NewReplacer(
		"@recachableSchemes", ladderRecachableSchemesSQL,
		"@posterRung", ladderRungLiteral(ImageCacheImagePoster),
		"@stillRung", ladderRungLiteral(ImageCacheImageStill),
		"@backdropRung", ladderRungLiteral(ImageCacheImageBackdrop),
		"@logoRung", ladderRungLiteral(ImageCacheImageLogo),
	).Replace(`
			SELECT
				'poster'::text AS image_type,
				'item'::text AS target_type,
				mi.content_id AS target_content_id,
				''::text AS target_language,
				mi.content_id AS series_id,
				mi.poster_source_path AS source_path,
				mi.type AS content_type,
				NULL::integer AS season_number,
				NULL::integer AS episode_number,
				mi.tmdb_id,
				mi.tvdb_id,
				mi.imdb_id
			FROM media_items mi
			WHERE mi.poster_source_path LIKE '%://%'
			  AND lower(mi.poster_source_path) NOT LIKE ALL (@recachableSchemes)
			  AND coalesce(mi.poster_path, '') <> ''
			  AND mi.poster_path NOT LIKE '%://%'
			  AND ` + missing("mi.poster_path", "@posterRung") + `
			UNION ALL
			SELECT
				'logo'::text,
				'item'::text,
				mi.content_id,
				''::text,
				mi.content_id,
				mi.logo_source_path,
				mi.type,
				NULL::integer,
				NULL::integer,
				mi.tmdb_id,
				mi.tvdb_id,
				mi.imdb_id
			FROM media_items mi
			WHERE mi.logo_source_path LIKE '%://%'
			  AND lower(mi.logo_source_path) NOT LIKE ALL (@recachableSchemes)
			  AND coalesce(mi.logo_path, '') <> ''
			  AND mi.logo_path NOT LIKE '%://%'
			  AND ` + missing("mi.logo_path", "@logoRung") + `
			UNION ALL
			SELECT
				'poster'::text,
				'item_localization'::text,
				loc.content_id,
				loc.language,
				loc.content_id,
				loc.poster_source_path,
				mi.type,
				NULL::integer,
				NULL::integer,
				mi.tmdb_id,
				mi.tvdb_id,
				mi.imdb_id
			FROM media_item_localizations loc
			JOIN media_items mi ON mi.content_id = loc.content_id
			WHERE loc.poster_source_path LIKE '%://%'
			  AND lower(loc.poster_source_path) NOT LIKE ALL (@recachableSchemes)
			  AND coalesce(loc.poster_path, '') <> ''
			  AND loc.poster_path NOT LIKE '%://%'
			  AND ` + missing("loc.poster_path", "@posterRung") + `
			UNION ALL
			SELECT
				'logo'::text,
				'item_localization'::text,
				loc.content_id,
				loc.language,
				loc.content_id,
				loc.logo_source_path,
				mi.type,
				NULL::integer,
				NULL::integer,
				mi.tmdb_id,
				mi.tvdb_id,
				mi.imdb_id
			FROM media_item_localizations loc
			JOIN media_items mi ON mi.content_id = loc.content_id
			WHERE loc.logo_source_path LIKE '%://%'
			  AND lower(loc.logo_source_path) NOT LIKE ALL (@recachableSchemes)
			  AND coalesce(loc.logo_path, '') <> ''
			  AND loc.logo_path NOT LIKE '%://%'
			  AND ` + missing("loc.logo_path", "@logoRung") + `
			UNION ALL
			SELECT
				'poster'::text,
				'season'::text,
				s.content_id AS target_content_id,
				''::text AS target_language,
				s.series_id,
				s.poster_source_path AS source_path,
				'series'::text AS content_type,
				s.season_number,
				NULL::integer AS episode_number,
				mi.tmdb_id,
				mi.tvdb_id,
				mi.imdb_id
			FROM seasons s
			JOIN media_items mi ON mi.content_id = s.series_id
			WHERE s.poster_source_path LIKE '%://%'
			  AND lower(s.poster_source_path) NOT LIKE ALL (@recachableSchemes)
			  AND coalesce(s.poster_path, '') <> ''
			  AND s.poster_path NOT LIKE '%://%'
			  AND ` + missing("s.poster_path", "@posterRung") + `
			UNION ALL
			SELECT
				'backdrop'::text,
				'season'::text,
				s.content_id,
				''::text,
				s.series_id,
				s.backdrop_source_path,
				'series'::text,
				s.season_number,
				NULL::integer,
				mi.tmdb_id,
				mi.tvdb_id,
				mi.imdb_id
			FROM seasons s
			JOIN media_items mi ON mi.content_id = s.series_id
			WHERE s.backdrop_source_path LIKE '%://%'
			  AND lower(s.backdrop_source_path) NOT LIKE ALL (@recachableSchemes)
			  AND coalesce(s.backdrop_path, '') <> ''
			  AND s.backdrop_path NOT LIKE '%://%'
			  AND ` + missing("s.backdrop_path", "@backdropRung") + `
			UNION ALL
			SELECT
				'poster'::text,
				'season_localization'::text,
				s.content_id,
				loc.language,
				s.series_id,
				loc.poster_source_path,
				'series'::text,
				s.season_number,
				NULL::integer,
				mi.tmdb_id,
				mi.tvdb_id,
				mi.imdb_id
			FROM season_localizations loc
			JOIN seasons s ON s.content_id = loc.season_content_id
			JOIN media_items mi ON mi.content_id = s.series_id
			WHERE loc.poster_source_path LIKE '%://%'
			  AND lower(loc.poster_source_path) NOT LIKE ALL (@recachableSchemes)
			  AND coalesce(loc.poster_path, '') <> ''
			  AND loc.poster_path NOT LIKE '%://%'
			  AND ` + missing("loc.poster_path", "@posterRung") + `
			UNION ALL
			SELECT
				'still'::text,
				'episode'::text,
				e.content_id,
				''::text,
				e.series_id,
				e.still_source_path,
				'series'::text,
				e.season_number,
				e.episode_number,
				mi.tmdb_id,
				mi.tvdb_id,
				mi.imdb_id
			FROM episodes e
			JOIN media_items mi ON mi.content_id = e.series_id
			WHERE e.still_source_path LIKE '%://%'
			  AND lower(e.still_source_path) NOT LIKE ALL (@recachableSchemes)
			  AND coalesce(e.still_path, '') <> ''
			  AND e.still_path NOT LIKE '%://%'
			  AND ` + missing("e.still_path", "@stillRung") + `
			UNION ALL
			SELECT
				'backdrop'::text,
				'item'::text,
				mi.content_id,
				''::text,
				mi.content_id,
				mi.backdrop_source_path,
				mi.type,
				NULL::integer,
				NULL::integer,
				mi.tmdb_id,
				mi.tvdb_id,
				mi.imdb_id
			FROM media_items mi
			WHERE mi.backdrop_source_path LIKE '%://%'
			  AND lower(mi.backdrop_source_path) NOT LIKE ALL (@recachableSchemes)
			  AND coalesce(mi.backdrop_path, '') <> ''
			  AND mi.backdrop_path NOT LIKE '%://%'
			  AND ` + missing("mi.backdrop_path", "@backdropRung") + `
			UNION ALL
			SELECT
				'backdrop'::text,
				'item_localization'::text,
				loc.content_id,
				loc.language,
				loc.content_id,
				loc.backdrop_source_path,
				mi.type,
				NULL::integer,
				NULL::integer,
				mi.tmdb_id,
				mi.tvdb_id,
				mi.imdb_id
			FROM media_item_localizations loc
			JOIN media_items mi ON mi.content_id = loc.content_id
			WHERE loc.backdrop_source_path LIKE '%://%'
			  AND lower(loc.backdrop_source_path) NOT LIKE ALL (@recachableSchemes)
			  AND coalesce(loc.backdrop_path, '') <> ''
			  AND loc.backdrop_path NOT LIKE '%://%'
			  AND ` + missing("loc.backdrop_path", "@backdropRung") + `
			UNION ALL
			SELECT
				'backdrop'::text,
				'item_backdrop'::text,
				b.id::text,
				''::text,
				b.content_id,
				b.source_path,
				mi.type,
				NULL::integer,
				NULL::integer,
				mi.tmdb_id,
				mi.tvdb_id,
				mi.imdb_id
			FROM media_item_backdrops b
			JOIN media_items mi ON mi.content_id = b.content_id
			WHERE b.source_path LIKE '%://%'
			  AND lower(b.source_path) NOT LIKE ALL (@recachableSchemes)
			  AND coalesce(b.path, '') <> ''
			  AND b.path NOT LIKE '%://%'
			  AND ` + missing("b.path", "@backdropRung") + `
`)
}

// ladderCandidateRowsSinceSQL is ladderCandidateRowsSQL for catalog rows written
// by a transaction that ladderWriteHorizon, passed as $1, had not yet seen end.
//
// Those are few, but PostgreSQL cannot tell and would read every manifest to
// join them. OFFSET 0 keeps the manifest check a lookup for each row.
func ladderCandidateRowsSinceSQL() string {
	return ladderCandidateRowsWhereSQL(func(pathColumn, rungPattern string) string {
		table, _, _ := strings.Cut(pathColumn, ".")
		missing := strings.TrimSuffix(ladderMissingRungSQL(pathColumn, rungPattern), ")") + "OFFSET 0)"
		return "age(" + table + ".xmin) <= age($1::text::xid) AND " + missing
	})
}

// ladderWriteHorizon returns the oldest transaction still running. Whatever an
// older one wrote is visible to every later statement.
func ladderWriteHorizon(ctx context.Context, pool *pgxpool.Pool) (string, error) {
	var horizon string
	if err := pool.QueryRow(ctx, `SELECT pg_snapshot_xmin(pg_current_snapshot())::xid::text`).Scan(&horizon); err != nil {
		return "", fmt.Errorf("reading the oldest running transaction: %w", err)
	}
	return horizon, nil
}

// ladderCandidateHeldSQL is true when ladder candidate ac already has a job for
// the same source that a batch must leave alone: one that is queued or running,
// or one that failed and is parked until its cooldown ends. The upsert counts a
// queued or running row as enqueued without making it due, so letting one into a
// batch would keep RunLadderBackfill enqueueing work it cannot drain, and parked
// rows could fill a batch and end the sweep before it reaches artwork it can
// enqueue.
//
// Only those jobs can hold a candidate, and on a cached catalog they are a few
// rows beside hundreds of thousands of succeeded ones. Looking for them alone
// keeps Postgres from hashing the whole job table on every batch, which spills
// to temporary files once that table outgrows work_mem.
const ladderCandidateHeldSQL = `EXISTS (
				SELECT 1
				FROM metadata_image_cache_jobs j
				WHERE j.target_type = ac.target_type
				  AND j.target_content_id = ac.target_content_id
				  AND j.image_type = ac.image_type
				  AND j.target_language = ac.target_language
				  AND j.source_path = ac.source_path
				  AND (
					  j.status IN ('queued', 'running')
					  OR (j.status = 'failed' AND j.next_attempt_at > NOW())
				  )
			)`

// ladderRemainingRowsSQL is candidates, ladder candidate rows, without the
// artwork whose job failed for good (imageCachePermanentPark): no sweep can help
// it. Nothing else may be left out. Once the version is recorded no sweep queues
// an image again after its job runs out of tries, and what one server cannot
// read, such as a file on storage it has not mounted, another may.
//
// The collation is the job table's own, not the one content IDs carry. Without
// it the unique index cannot look the target up, and with many images left out
// PostgreSQL compares every one of them with every such job.
func ladderRemainingRowsSQL(candidates string) string {
	return `
		SELECT ac.*
		FROM (` + candidates + `
		) ac
		WHERE NOT EXISTS (
			SELECT 1
			FROM metadata_image_cache_jobs j
			WHERE j.target_type = ac.target_type
			  AND j.target_content_id = ac.target_content_id COLLATE "default"
			  AND j.image_type = ac.image_type
			  AND j.target_language = ac.target_language
			  AND j.source_path = ac.source_path
			  AND j.status = 'failed'
			  AND j.next_attempt_at > NOW() + '` + intervalLiteral(imageCachePermanentPark/2) + `'::interval
		)`
}

// ladderBackfillBatchSQL selects the next EnqueueLadderBackfill batch: at most
// $1 ladder candidates that no job holds, in a stable order.
func ladderBackfillBatchSQL() string {
	return `
		WITH all_candidates AS (` + ladderCandidateRowsSQL() + `
		),
		candidates AS (
			SELECT ac.*
			FROM all_candidates ac
			WHERE NOT ` + ladderCandidateHeldSQL + `
			ORDER BY ac.target_type, ac.target_content_id, ac.target_language, ac.image_type
			LIMIT $1
		)
		SELECT image_type, target_type, target_content_id, target_language, series_id, source_path,
		       content_type, season_number, episode_number,
		       COALESCE(tmdb_id, '') AS tmdb_id,
		       COALESCE(tvdb_id, '') AS tvdb_id,
		       COALESCE(imdb_id, '') AS imdb_id
		FROM candidates
	`
}

// EnqueueLadderBackfill queues a bounded batch of cached artwork that is still
// missing the rung its image type gained at the current
// artworkkey.LadderVersion, so the cacher regenerates it.
//
// It is the mirror image of EnqueueExistingProviderArtwork: that sweep looks for
// artwork with no cached destination, this one looks for artwork whose
// destination exists but predates a rung.
//
// The batch's job check is deduplication only: it keeps a row whose job is queued,
// running, or parked after failing from being enqueued again. It is deliberately NOT the
// completion signal: a row held by another node's in-flight job is absent here
// but is not done. HasLadderBackfillRemaining answers that question instead.
func (r *ImageCacheJobRepository) EnqueueLadderBackfill(ctx context.Context, limit int) (int, error) {
	if r == nil || r.pool == nil || limit <= 0 {
		return 0, nil
	}
	rows, err := r.pool.Query(ctx, ladderBackfillBatchSQL(), limit)
	if err != nil {
		return 0, fmt.Errorf("enqueueing artwork ladder backfill: %w", err)
	}
	defer rows.Close()

	inputs := make([]EnqueueImageCacheJobInput, 0, limit)
	for rows.Next() {
		var in EnqueueImageCacheJobInput
		var tmdbID, tvdbID, imdbID string
		if err := rows.Scan(
			&in.ImageType,
			&in.TargetType,
			&in.TargetContentID,
			&in.TargetLanguage,
			&in.SeriesID,
			&in.SourcePath,
			&in.ContentType,
			&in.SeasonNumber,
			&in.EpisodeNumber,
			&tmdbID,
			&tvdbID,
			&imdbID,
		); err != nil {
			return 0, fmt.Errorf("scanning artwork ladder backfill candidates: %w", err)
		}
		fallbackProvider := imageCachePrimaryProvider(tmdbID, tvdbID, imdbID)
		in.ProviderID = imageCacheProviderIDFromSource(in.SourcePath, fallbackProvider)
		in.ProviderContentID = imageCacheProviderContentID(in.ProviderID, tmdbID, tvdbID, imdbID, firstNonEmpty(in.SeriesID, in.TargetContentID))
		in.ContentType = imageCacheContentType(in.ContentType)
		inputs = append(inputs, in)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("iterating artwork ladder backfill candidates: %w", err)
	}
	return r.enqueueBatch(ctx, inputs, true)
}

// HasLadderBackfillRemaining reports whether any cached artwork still lacks the
// rung its image type gained at the current ladder version.
//
// This is the completion signal, and it counts rows regardless of any job that
// may be queued, running, or parked against them: only artwork that actually
// carries the new rung is done. The one exception is artwork whose job failed for
// good (ladderRemainingRowsSQL): a single image whose source is gone would
// otherwise keep the backfill from ever finishing. It answers existence rather
// than a count so Postgres can stop at the first match instead of scanning the
// whole catalog.
func (r *ImageCacheJobRepository) HasLadderBackfillRemaining(ctx context.Context) (bool, error) {
	if r == nil || r.pool == nil {
		return false, nil
	}
	var remaining bool
	if err := r.pool.QueryRow(ctx, `SELECT EXISTS (`+ladderRemainingRowsSQL(ladderCandidateRowsSQL())+`)`).Scan(&remaining); err != nil {
		return false, fmt.Errorf("checking artwork ladder backfill remainder: %w", err)
	}
	return remaining, nil
}

// enqueueArtworkRepair finds the catalog targets whose stored path is one of a
// small set of confirmed missing cached revisions. Repair looks up specific
// paths, so it keeps the whole-catalog statement instead of the source-keyed
// pages that EnqueueExistingProviderArtwork walks for a manual backfill.
func (r *ImageCacheJobRepository) enqueueArtworkRepair(ctx context.Context, limit int, repairPaths []string) (int, error) {
	if r == nil || r.pool == nil || limit <= 0 {
		return 0, nil
	}
	// Each branch is restricted to sources a job can copy again. That includes
	// local artwork: an ordinary refresh skips it while its finished job is
	// kept, whether or not the stored copy still exists. A failed job is not
	// queued again before its next attempt is due (candidates below).
	// Each branch is also restricted to targets whose stored *_path is not already a
	// cached relative path. The destination check makes the cached row itself the
	// durable dedup marker, so pruning succeeded job rows does not cause the whole
	// catalog to be re-downloaded once the rows age out.
	query := strings.ReplaceAll(`
		WITH all_candidates AS (
			SELECT
				'poster'::text AS image_type,
				'item'::text AS target_type,
				mi.content_id AS target_content_id,
				''::text AS target_language,
				mi.content_id AS series_id,
				mi.poster_source_path AS source_path,
				mi.type AS content_type,
				NULL::integer AS season_number,
				NULL::integer AS episode_number,
				mi.tmdb_id,
				mi.tvdb_id,
				mi.imdb_id
			FROM media_items mi
			WHERE mi.poster_source_path LIKE '%://%'
			  AND lower(mi.poster_source_path) NOT LIKE ALL (@recachableSchemes)
			  AND ((cardinality($2::text[]) = 0 AND (mi.poster_path LIKE '%://%' OR coalesce(mi.poster_path, '') = '')) OR mi.poster_path = ANY($2))
			UNION ALL
			SELECT
				'backdrop'::text,
				'item'::text,
				mi.content_id,
				''::text,
				mi.content_id,
				mi.backdrop_source_path,
				mi.type,
				NULL::integer,
				NULL::integer,
				mi.tmdb_id,
				mi.tvdb_id,
				mi.imdb_id
			FROM media_items mi
			WHERE mi.backdrop_source_path LIKE '%://%'
			  AND lower(mi.backdrop_source_path) NOT LIKE ALL (@recachableSchemes)
			  AND ((cardinality($2::text[]) = 0 AND (mi.backdrop_path LIKE '%://%' OR coalesce(mi.backdrop_path, '') = '')) OR mi.backdrop_path = ANY($2))
			UNION ALL
			SELECT
				'logo'::text,
				'item'::text,
				mi.content_id,
				''::text,
				mi.content_id,
				mi.logo_source_path,
				mi.type,
				NULL::integer,
				NULL::integer,
				mi.tmdb_id,
				mi.tvdb_id,
				mi.imdb_id
			FROM media_items mi
			WHERE mi.logo_source_path LIKE '%://%'
			  AND lower(mi.logo_source_path) NOT LIKE ALL (@recachableSchemes)
			  AND ((cardinality($2::text[]) = 0 AND (mi.logo_path LIKE '%://%' OR coalesce(mi.logo_path, '') = '')) OR mi.logo_path = ANY($2))
			UNION ALL
			SELECT
				'poster'::text,
				'item_localization'::text,
				loc.content_id,
				loc.language,
				loc.content_id,
				loc.poster_source_path,
				mi.type,
				NULL::integer,
				NULL::integer,
				mi.tmdb_id,
				mi.tvdb_id,
				mi.imdb_id
			FROM media_item_localizations loc
			JOIN media_items mi ON mi.content_id = loc.content_id
			WHERE loc.poster_source_path LIKE '%://%'
			  AND lower(loc.poster_source_path) NOT LIKE ALL (@recachableSchemes)
			  AND ((cardinality($2::text[]) = 0 AND (loc.poster_path LIKE '%://%' OR coalesce(loc.poster_path, '') = '')) OR loc.poster_path = ANY($2))
			UNION ALL
			SELECT
				'backdrop'::text,
				'item_localization'::text,
				loc.content_id,
				loc.language,
				loc.content_id,
				loc.backdrop_source_path,
				mi.type,
				NULL::integer,
				NULL::integer,
				mi.tmdb_id,
				mi.tvdb_id,
				mi.imdb_id
			FROM media_item_localizations loc
			JOIN media_items mi ON mi.content_id = loc.content_id
			WHERE loc.backdrop_source_path LIKE '%://%'
			  AND lower(loc.backdrop_source_path) NOT LIKE ALL (@recachableSchemes)
			  AND ((cardinality($2::text[]) = 0 AND (loc.backdrop_path LIKE '%://%' OR coalesce(loc.backdrop_path, '') = '')) OR loc.backdrop_path = ANY($2))
			UNION ALL
			SELECT
				'logo'::text,
				'item_localization'::text,
				loc.content_id,
				loc.language,
				loc.content_id,
				loc.logo_source_path,
				mi.type,
				NULL::integer,
				NULL::integer,
				mi.tmdb_id,
				mi.tvdb_id,
				mi.imdb_id
			FROM media_item_localizations loc
			JOIN media_items mi ON mi.content_id = loc.content_id
			WHERE loc.logo_source_path LIKE '%://%'
			  AND lower(loc.logo_source_path) NOT LIKE ALL (@recachableSchemes)
			  AND ((cardinality($2::text[]) = 0 AND (loc.logo_path LIKE '%://%' OR coalesce(loc.logo_path, '') = '')) OR loc.logo_path = ANY($2))
			UNION ALL
			SELECT
				'poster'::text,
				'season'::text,
				s.content_id AS target_content_id,
				''::text AS target_language,
				s.series_id,
				s.poster_source_path AS source_path,
				'series'::text AS content_type,
				s.season_number,
				NULL::integer AS episode_number,
				mi.tmdb_id,
				mi.tvdb_id,
				mi.imdb_id
			FROM seasons s
			JOIN media_items mi ON mi.content_id = s.series_id
			WHERE s.poster_source_path LIKE '%://%'
			  AND lower(s.poster_source_path) NOT LIKE ALL (@recachableSchemes)
			  AND ((cardinality($2::text[]) = 0 AND (s.poster_path LIKE '%://%' OR coalesce(s.poster_path, '') = '')) OR s.poster_path = ANY($2))
			UNION ALL
			SELECT
				'backdrop'::text,
				'season'::text,
				s.content_id,
				''::text,
				s.series_id,
				s.backdrop_source_path,
				'series'::text,
				s.season_number,
				NULL::integer,
				mi.tmdb_id,
				mi.tvdb_id,
				mi.imdb_id
			FROM seasons s
			JOIN media_items mi ON mi.content_id = s.series_id
			WHERE s.backdrop_source_path LIKE '%://%'
			  AND lower(s.backdrop_source_path) NOT LIKE ALL (@recachableSchemes)
			  AND ((cardinality($2::text[]) = 0 AND (s.backdrop_path LIKE '%://%' OR coalesce(s.backdrop_path, '') = '')) OR s.backdrop_path = ANY($2))
			UNION ALL
			SELECT
				'poster'::text,
				'season_localization'::text,
				s.content_id,
				loc.language,
				s.series_id,
				loc.poster_source_path,
				'series'::text,
				s.season_number,
				NULL::integer,
				mi.tmdb_id,
				mi.tvdb_id,
				mi.imdb_id
			FROM season_localizations loc
			JOIN seasons s ON s.content_id = loc.season_content_id
			JOIN media_items mi ON mi.content_id = s.series_id
			WHERE loc.poster_source_path LIKE '%://%'
			  AND lower(loc.poster_source_path) NOT LIKE ALL (@recachableSchemes)
			  AND ((cardinality($2::text[]) = 0 AND (loc.poster_path LIKE '%://%' OR coalesce(loc.poster_path, '') = '')) OR loc.poster_path = ANY($2))
			UNION ALL
			SELECT
				'still'::text,
				'episode'::text,
				e.content_id,
				''::text,
				e.series_id,
				e.still_source_path,
				'series'::text,
				e.season_number,
				e.episode_number,
				mi.tmdb_id,
				mi.tvdb_id,
				mi.imdb_id
			FROM episodes e
			JOIN media_items mi ON mi.content_id = e.series_id
			WHERE e.still_source_path LIKE '%://%'
			  AND lower(e.still_source_path) NOT LIKE ALL (@recachableSchemes)
			  AND ((cardinality($2::text[]) = 0 AND (e.still_path LIKE '%://%' OR coalesce(e.still_path, '') = '')) OR e.still_path = ANY($2))
			UNION ALL
			SELECT
				'profile'::text,
				'person'::text,
				p.id::text,
				''::text,
				''::text,
				p.photo_source_path,
				'people'::text,
				NULL::integer,
				NULL::integer,
				p.tmdb_id,
				p.tvdb_id,
				p.imdb_id
			FROM people p
			WHERE p.photo_source_path LIKE '%://%'
			  AND lower(p.photo_source_path) NOT LIKE ALL (@recachableSchemes)
			  AND ((cardinality($2::text[]) = 0 AND (p.photo_path LIKE '%://%' OR coalesce(p.photo_path, '') = '')) OR p.photo_path = ANY($2))
			UNION ALL
			SELECT
				'backdrop'::text,
				'item_backdrop'::text,
				b.id::text,
				''::text,
				b.content_id,
				b.source_path,
				mi.type,
				NULL::integer,
				NULL::integer,
				mi.tmdb_id,
				mi.tvdb_id,
				mi.imdb_id
			FROM media_item_backdrops b
			JOIN media_items mi ON mi.content_id = b.content_id
			WHERE lower(b.source_path) NOT LIKE ALL (@recachableSchemes)
			  AND b.path = ANY($2) AND b.path <> ''@itemOnlyArtworkBranches
		),
		candidates AS (
			SELECT ac.*, COALESCE(j.series_id, '') AS job_series_id
			FROM all_candidates ac
			LEFT JOIN metadata_image_cache_jobs j
			  ON j.target_type = ac.target_type
			 AND j.target_content_id = ac.target_content_id
			 AND j.image_type = ac.image_type
			 AND j.target_language = ac.target_language
			WHERE j.id IS NULL
			   OR j.source_path IS DISTINCT FROM ac.source_path
			   OR j.status = 'succeeded'
			   OR (
				   j.status = 'failed'
				   AND j.next_attempt_at <= NOW()
			   )
			ORDER BY ac.target_type, ac.target_content_id, ac.target_language, ac.image_type
			LIMIT $1
		)
		SELECT image_type, target_type, target_content_id, target_language,
		       COALESCE(NULLIF(series_id, ''), job_series_id) AS series_id, source_path,
		       content_type, season_number, episode_number,
		       COALESCE(tmdb_id, '') AS tmdb_id,
		       COALESCE(tvdb_id, '') AS tvdb_id,
		       COALESCE(imdb_id, '') AS imdb_id
		FROM candidates
	`, "@itemOnlyArtworkBranches", itemOnlyArtworkRepairBranches())
	query = strings.ReplaceAll(query, "@recachableSchemes", ladderRecachableSchemesSQL)
	rows, err := r.pool.Query(ctx, query, limit, repairPaths)
	if err != nil {
		return 0, fmt.Errorf("enqueueing existing provider artwork: %w", err)
	}
	defer rows.Close()

	inputs := make([]EnqueueImageCacheJobInput, 0, limit)
	for rows.Next() {
		var in EnqueueImageCacheJobInput
		var tmdbID, tvdbID, imdbID string
		if err := rows.Scan(
			&in.ImageType,
			&in.TargetType,
			&in.TargetContentID,
			&in.TargetLanguage,
			&in.SeriesID,
			&in.SourcePath,
			&in.ContentType,
			&in.SeasonNumber,
			&in.EpisodeNumber,
			&tmdbID,
			&tvdbID,
			&imdbID,
		); err != nil {
			return 0, fmt.Errorf("scanning existing provider artwork: %w", err)
		}
		fallbackProvider := imageCachePrimaryProvider(tmdbID, tvdbID, imdbID)
		in.ProviderID = imageCacheProviderIDFromSource(in.SourcePath, fallbackProvider)
		in.ProviderContentID = imageCacheProviderContentID(in.ProviderID, tmdbID, tvdbID, imdbID, firstNonEmpty(in.SeriesID, in.TargetContentID))
		if isLocalImageSourcePath(in.SourcePath) {
			// Keep the copy in the folder a refresh stores it in.
			in.ProviderContentID = in.SeriesID
			if in.TargetType == ImageCacheTargetPerson {
				in.ProviderContentID = in.TargetContentID
				// The crediting title's library roots confine the read, and only
				// the photo's job names that title. Without it the copy would
				// fail; the title's next refresh queues the photo again.
				if in.SeriesID == "" && isLocalSidecarSource(in.SourcePath) {
					continue
				}
			}
		}
		in.ContentType = imageCacheContentType(in.ContentType)
		inputs = append(inputs, in)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("iterating existing provider artwork: %w", err)
	}
	return r.enqueueBatch(ctx, inputs, true)
}

// imageCacheLocalProviderID is the synthetic provider slug for local sidecar
// artwork; cached keys live under "local/..." like audiobook/ebook covers.
const imageCacheLocalProviderID = "local"

func imageCacheProviderIDFromSource(sourcePath, fallback string) string {
	if isLocalImageSourcePath(sourcePath) {
		return localSourceProviderID(sourcePath)
	}
	if provider := providerIDFromPluginURL(sourcePath); provider != "" {
		return provider
	}
	if fallback != "" {
		return fallback
	}
	return "remote"
}

func imageCachePrimaryProvider(tmdbID, tvdbID, imdbID string) string {
	switch {
	case strings.TrimSpace(tmdbID) != "":
		return "tmdb"
	case strings.TrimSpace(tvdbID) != "":
		return "tvdb"
	case strings.TrimSpace(imdbID) != "":
		return "imdb"
	default:
		return ""
	}
}

func imageCacheProviderContentID(providerID, tmdbID, tvdbID, imdbID, fallback string) string {
	switch providerID {
	case "tmdb":
		return firstNonEmpty(tmdbID, tvdbID, imdbID, fallback)
	case "tvdb":
		return firstNonEmpty(tvdbID, tmdbID, imdbID, fallback)
	case "imdb":
		return firstNonEmpty(imdbID, tmdbID, tvdbID, fallback)
	default:
		return firstNonEmpty(tmdbID, tvdbID, imdbID, fallback)
	}
}

func imageCacheContentType(contentType string) string {
	switch strings.TrimSpace(contentType) {
	case "movie":
		return "movies"
	case "audiobook":
		return "audiobooks"
	case "ebook":
		return "ebooks"
	default:
		return strings.TrimSpace(contentType)
	}
}
