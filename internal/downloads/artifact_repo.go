package downloads

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/tonemap"
)

const artifactColumns = `id, media_file_id, format, params_hash, container, codec_video, codec_audio, audio_recipe_version, track_recipe_version, prepared_audio_tracks,
	resolution, audio_track_index, target_bitrate_kbps, tone_map_policy, tone_map_mode, tone_map_source_kind, tone_map_recipe_version, tone_map_preflight_required, tone_map_source_revision,
	tone_map_dv_config_present, tone_map_dv_bl_compat_id_present, tone_map_dv_bl_present, tone_map_dv_rpu_present, output_path,
	origin_node_id, origin_node_url, origin_node_group, origin_artifact_id, file_size, status, error_message,
	attempts, max_attempts, lease_owner, lease_expires_at, next_retry_at,
	created_at, completed_at, last_used_at,
	started_at, worker_kind, worker_node_id, worker_name,
	progress_encoded_seconds, progress_duration_seconds, progress_speed, progress_updated_at, progress_unavailable`

// ArtifactRepository provides CRUD + durable-queue operations for
// download_artifacts.
type ArtifactRepository struct {
	pool *pgxpool.Pool
}

// RemoteArtifactOrphan is a node-local cleanup candidate. The durable queue
// retains abandoned locators and verifies indeterminate readiness writes before
// deleting bytes, so transient failures cannot leak or delete a winning file.
type RemoteArtifactOrphan struct {
	ID                 int64
	DownloadArtifactID string
	OriginNodeID       int
	OriginNodeURL      string
	OriginArtifactID   string
	Attempts           int
}

// NewArtifactRepository creates an ArtifactRepository.
func NewArtifactRepository(pool *pgxpool.Pool) *ArtifactRepository {
	return &ArtifactRepository{pool: pool}
}

// scanArtifact decodes one artifact row from the repository query shape.
func scanArtifact(row pgx.Row) (*Artifact, error) {
	var a Artifact
	var leaseOwner *string
	var preparedAudio []byte
	var encoded, duration, speed *float64
	var progressAt *time.Time
	if err := row.Scan(
		&a.ID, &a.MediaFileID, &a.Format, &a.ParamsHash, &a.Container, &a.CodecVideo, &a.CodecAudio, &a.AudioRecipeVersion, &a.TrackRecipeVersion, &preparedAudio,
		&a.Resolution, &a.AudioTrackIndex, &a.TargetBitrateKbps, &a.ToneMapPolicy, &a.ToneMapMode, &a.ToneMapSourceKind, &a.ToneMapRecipeVersion, &a.ToneMapPreflightRequired, &a.ToneMapSourceRevision,
		&a.ToneMapDVConfigPresent, &a.ToneMapDVBLCompatIDPresent, &a.ToneMapDVBLPresent, &a.ToneMapDVRPUPresent, &a.OutputPath,
		&a.OriginNodeID, &a.OriginNodeURL, &a.OriginNodeGroup, &a.OriginArtifactID, &a.FileSize, &a.Status, &a.ErrorMessage,
		&a.Attempts, &a.MaxAttempts, &leaseOwner, &a.LeaseExpiresAt, &a.NextRetryAt,
		&a.CreatedAt, &a.CompletedAt, &a.LastUsedAt,
		&a.StartedAt, &a.WorkerKind, &a.WorkerNodeID, &a.WorkerName,
		&encoded, &duration, &speed, &progressAt, &a.ProgressUnavailable,
	); err != nil {
		return nil, err
	}
	a.LeaseOwner = deref(leaseOwner)
	if progressAt != nil {
		a.Progress = &ArtifactProgress{UpdatedAt: *progressAt}
		if encoded != nil {
			a.Progress.EncodedSeconds = *encoded
		}
		if duration != nil {
			a.Progress.DurationSeconds = *duration
		}
		if speed != nil {
			a.Progress.Speed = *speed
		}
	}
	if len(preparedAudio) > 0 {
		if err := json.Unmarshal(preparedAudio, &a.PreparedAudioTracks); err != nil {
			return nil, fmt.Errorf("decoding prepared audio tracks: %w", err)
		}
	}
	return &a, nil
}

// EnsureQueued inserts the artifact if no row exists for its
// (media_file_id, format, params_hash), then returns the current row (existing
// or freshly queued) and whether it was newly created.
func (r *ArtifactRepository) EnsureQueued(ctx context.Context, a *Artifact) (*Artifact, bool, error) {
	if a.ToneMapPolicy == "" {
		a.ToneMapPolicy = tonemap.PolicyNone
	}
	status := queuedArtifactStatus(a.ToneMapMode, a.AudioRecipeVersion, a.TrackRecipeVersion)
	tag, err := r.pool.Exec(ctx,
		`INSERT INTO download_artifacts
			(id, media_file_id, format, params_hash, container, codec_video, codec_audio, audio_recipe_version, track_recipe_version,
			 resolution, audio_track_index, target_bitrate_kbps, tone_map_policy, tone_map_mode, tone_map_source_kind, tone_map_recipe_version, tone_map_preflight_required, tone_map_source_revision,
			 tone_map_dv_config_present, tone_map_dv_bl_compat_id_present, tone_map_dv_bl_present, tone_map_dv_rpu_present, output_path, status, max_attempts)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25)
		 ON CONFLICT (media_file_id, format, params_hash) DO NOTHING`,
		a.ID, a.MediaFileID, a.Format, a.ParamsHash, a.Container, a.CodecVideo, a.CodecAudio, a.AudioRecipeVersion, a.TrackRecipeVersion,
		a.Resolution, a.AudioTrackIndex, a.TargetBitrateKbps, a.ToneMapPolicy, a.ToneMapMode, a.ToneMapSourceKind, a.ToneMapRecipeVersion, a.ToneMapPreflightRequired, a.ToneMapSourceRevision,
		a.ToneMapDVConfigPresent, a.ToneMapDVBLCompatIDPresent, a.ToneMapDVBLPresent, a.ToneMapDVRPUPresent, a.OutputPath, status, a.MaxAttempts,
	)
	if err != nil {
		return nil, false, fmt.Errorf("ensuring artifact: %w", err)
	}
	row, err := r.GetByKey(ctx, a.MediaFileID, a.Format, a.ParamsHash)
	if errors.Is(err, ErrNotFound) && tag.RowsAffected() == 0 {
		// The conflicting row was deleted (an administrator canceled it)
		// between the insert and the read; queue a fresh one.
		return r.EnsureQueued(ctx, a)
	}
	if err != nil {
		return nil, false, err
	}
	return row, tag.RowsAffected() > 0, nil
}

// GetByID returns an artifact by id, or ErrNotFound.
func (r *ArtifactRepository) GetByID(ctx context.Context, id string) (*Artifact, error) {
	a, err := scanArtifact(r.pool.QueryRow(ctx, `SELECT `+artifactColumns+` FROM download_artifacts WHERE id = $1`, id))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("getting artifact: %w", err)
	}
	return a, nil
}

// GetByKey returns the artifact for a (media_file_id, format, params_hash), or ErrNotFound.
func (r *ArtifactRepository) GetByKey(ctx context.Context, mediaFileID int, format, paramsHash string) (*Artifact, error) {
	a, err := scanArtifact(r.pool.QueryRow(ctx,
		`SELECT `+artifactColumns+` FROM download_artifacts
		 WHERE media_file_id = $1 AND format = $2 AND params_hash = $3`,
		mediaFileID, format, paramsHash,
	))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("getting artifact by key: %w", err)
	}
	return a, nil
}

// ClaimNext atomically claims one runnable job: a queued, unpaused row whose
// backoff has elapsed, or a running row with an expired lease and attempts
// remaining; FailExhaustedLeases settles one with none left. A job no in-flight
// download needs is skipped once it is older than abandonedPreparationGrace;
// the preparation run retires it. A queued row can carry an unowned
// lease_expires_at after a pause or a retirement took it from a worker that may
// still be running; it waits that out. FOR UPDATE SKIP LOCKED makes concurrent
// workers (and nodes) safe without double-encoding. running lists the jobs the
// caller still encodes; none of them is claimed, even once its lease has
// expired. Returns ErrNoArtifactJob when nothing is claimable.
func (r *ArtifactRepository) ClaimNext(ctx context.Context, owner string, lease time.Duration, running []string) (*Artifact, error) {
	leaseSecs := int(lease.Seconds())
	if leaseSecs <= 0 {
		leaseSecs = 60
	}
	if running == nil {
		running = []string{} // a NULL array would exclude every row
	}
	a, err := scanArtifact(r.pool.QueryRow(ctx,
		`UPDATE download_artifacts
		 SET status = CASE
		                  WHEN status IN ('tracks_v1_queued', 'tracks_v1_running') THEN 'tracks_v1_running'
		                  WHEN status IN ('audio_v2_queued', 'audio_v2_running') THEN 'audio_v2_running'
		                  WHEN status IN ('tone_map_queued', 'tone_map_running') THEN 'tone_map_running'
		                  ELSE 'running'
		              END,
		     lease_owner = $1, lease_expires_at = now() + make_interval(secs => $2),
		     attempts = attempts + 1,
		     started_at = now(), worker_kind = '', worker_node_id = NULL, worker_name = '',
		     progress_encoded_seconds = NULL, progress_duration_seconds = NULL, progress_speed = NULL,
		     progress_updated_at = NULL, progress_unavailable = false
		 WHERE id = (
		     SELECT id FROM download_artifacts a
		     WHERE ((status IN ('queued', 'tone_map_queued', 'audio_v2_queued', 'tracks_v1_queued') AND paused_at IS NULL
		             AND (next_retry_at IS NULL OR next_retry_at <= now()) AND (lease_expires_at IS NULL OR lease_expires_at <= now()))
		            OR (status IN ('running', 'tone_map_running', 'audio_v2_running', 'tracks_v1_running')
		                AND lease_expires_at < now() AND attempts < max_attempts))
		       AND NOT (a.last_used_at < now() - make_interval(secs => $3) AND `+abandonedPreparationPredicate+`)
		       AND NOT (a.id = ANY($4::text[]))
		     ORDER BY created_at, id
		     LIMIT 1
		     FOR UPDATE SKIP LOCKED
		 )
		 RETURNING `+artifactColumns,
		owner, leaseSecs, abandonedPreparationGrace.Seconds(), running,
	))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNoArtifactJob
		}
		return nil, fmt.Errorf("claiming artifact job: %w", err)
	}
	return a, nil
}

// Heartbeat extends a running job's lease while it is still owned by owner.
// Returns false when the lease was lost (another worker stole it).
func (r *ArtifactRepository) Heartbeat(ctx context.Context, id, owner string, lease time.Duration) (bool, error) {
	leaseSecs := int(lease.Seconds())
	if leaseSecs <= 0 {
		leaseSecs = 60
	}
	// A job no in-flight download has needed for abandonedPreparationGrace
	// loses its lease here, so its worker stops without waiting for the
	// preparation run, which on a busy replica waits for this very encode.
	tag, err := r.pool.Exec(ctx,
		`UPDATE download_artifacts a SET lease_expires_at = now() + make_interval(secs => $3)
		 WHERE a.id = $1 AND a.lease_owner = $2 AND a.status IN ('running', 'tone_map_running', 'audio_v2_running', 'tracks_v1_running')
		   AND NOT (a.last_used_at < now() - make_interval(secs => $4) AND `+abandonedPreparationPredicate+`)`,
		id, owner, leaseSecs, abandonedPreparationGrace.Seconds(),
	)
	if err != nil {
		return false, fmt.Errorf("heartbeating artifact: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// runningArtifactFence limits live-state writes to the current lease owner of
// a running attempt, so a worker that lost its lease cannot overwrite the
// state of the attempt that replaced it.
const runningArtifactFence = `lease_owner = $2 AND status IN ('running', 'tone_map_running', 'audio_v2_running', 'tracks_v1_running')`

// RecordWorker records where the current attempt executes. nodeID is nil for
// the API server itself. Returns false when the lease was lost.
func (r *ArtifactRepository) RecordWorker(ctx context.Context, id, owner, kind string, nodeID *int, name string) (bool, error) {
	tag, err := r.pool.Exec(ctx,
		`UPDATE download_artifacts
		 SET worker_kind = $3, worker_node_id = $4, worker_name = $5,
		     progress_encoded_seconds = NULL, progress_duration_seconds = NULL, progress_speed = NULL,
		     progress_updated_at = NULL, progress_unavailable = false
		 WHERE id = $1 AND `+runningArtifactFence,
		id, owner, kind, nodeID, name,
	)
	if err != nil {
		return false, fmt.Errorf("recording artifact worker: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// RecordProgress persists the attempt's latest progress reading. Returns
// false when the lease was lost.
func (r *ArtifactRepository) RecordProgress(ctx context.Context, id, owner string, p ArtifactProgress) (bool, error) {
	tag, err := r.pool.Exec(ctx,
		`UPDATE download_artifacts
		 SET progress_encoded_seconds = $3, progress_duration_seconds = $4, progress_speed = $5,
		     progress_updated_at = now(), progress_unavailable = false
		 WHERE id = $1 AND `+runningArtifactFence,
		id, owner, p.EncodedSeconds, p.DurationSeconds, p.Speed,
	)
	if err != nil {
		return false, fmt.Errorf("recording artifact progress: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// RecordProgressUnavailable marks the attempt's worker as unable to report
// progress, so the admin view can say so instead of waiting for a reading.
func (r *ArtifactRepository) RecordProgressUnavailable(ctx context.Context, id, owner string) (bool, error) {
	tag, err := r.pool.Exec(ctx,
		`UPDATE download_artifacts SET progress_unavailable = true WHERE id = $1 AND `+runningArtifactFence,
		id, owner,
	)
	if err != nil {
		return false, fmt.Errorf("recording artifact progress unavailable: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// MarkReady transitions a job to ready, records its size/path and the audio
// inventory of a multi-track file (nil otherwise), and clears the lease. The write is fenced on (lease_owner, status='running') so a worker that
// lost its lease — e.g. a slow encode whose lease expired and was reclaimed by
// another node — cannot flip a row it no longer owns. Returns false when the
// fence rejected the write (the lease was lost); the caller must then NOT flip
// linked downloads, leaving that to the current owner.
func (r *ArtifactRepository) MarkReady(ctx context.Context, id, owner, outputPath string, originNodeID int, originNodeURL, originNodeGroup, originArtifactID string, fileSize int64, preparedAudioTracks []OfflineAudioTrack) (bool, error) {
	var preparedAudio []byte
	if preparedAudioTracks != nil {
		encoded, err := json.Marshal(preparedAudioTracks)
		if err != nil {
			return false, fmt.Errorf("encoding prepared audio tracks: %w", err)
		}
		preparedAudio = encoded
	}
	tag, err := r.pool.Exec(ctx,
		`UPDATE download_artifacts
		 SET status = CASE
		                  WHEN track_recipe_version <> '' THEN 'tracks_v1_ready'
		                  WHEN audio_recipe_version <> '' THEN 'audio_v2_ready'
		                  WHEN tone_map_mode <> '' THEN 'tone_map_ready'
		                  ELSE 'ready'
		              END,
		     output_path = $2, origin_node_id = $3, origin_node_url = $4,
		     origin_node_group = $5, origin_artifact_id = $6, file_size = $7, error_message = '',
		     prepared_audio_tracks = $9,
		     completed_at = now(), last_used_at = now(),
		     lease_owner = NULL, lease_expires_at = NULL, next_retry_at = NULL
		 WHERE id = $1 AND lease_owner = $8 AND status IN ('running', 'tone_map_running', 'audio_v2_running', 'tracks_v1_running')`,
		id, outputPath, originNodeID, originNodeURL, originNodeGroup, originArtifactID, fileSize, owner, preparedAudio,
	)
	if err != nil {
		return false, fmt.Errorf("marking artifact ready: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// MarkFailedOrRetry records a failed attempt. attempts was already incremented
// at claim time, so attempts >= max_attempts means terminal (status=failed);
// otherwise the row returns to queued behind a backoff gate. The write is fenced
// on (lease_owner, status='running'): terminal reports whether the job went
// terminal, and applied is false when the fence rejected the write (lease lost),
// in which case the caller must not fail linked downloads.
func (r *ArtifactRepository) MarkFailedOrRetry(ctx context.Context, id, owner, errMsg string, backoff time.Duration) (terminal bool, applied bool, err error) {
	backoffSecs := int(backoff.Seconds())
	if backoffSecs <= 0 {
		backoffSecs = 30
	}
	err = r.pool.QueryRow(ctx,
		`UPDATE download_artifacts
		 SET status = CASE WHEN attempts >= max_attempts THEN 'failed'
		                   WHEN status = 'tracks_v1_running' THEN 'tracks_v1_queued'
		                   WHEN status = 'audio_v2_running' THEN 'audio_v2_queued'
		                   WHEN status = 'tone_map_running' THEN 'tone_map_queued'
		                   ELSE 'queued' END,
		     error_message = $2,
		     next_retry_at = CASE WHEN attempts >= max_attempts THEN NULL ELSE now() + make_interval(secs => $3) END,
		     completed_at = CASE WHEN attempts >= max_attempts THEN now() ELSE NULL END,
		     lease_owner = NULL, lease_expires_at = NULL
		 WHERE id = $1 AND lease_owner = $4 AND status IN ('running', 'tone_map_running', 'audio_v2_running', 'tracks_v1_running')
		 RETURNING status = 'failed'`,
		id, errMsg, backoffSecs, owner,
	).Scan(&terminal)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, false, nil // lease lost; the current owner resolves the job
	}
	if err != nil {
		return false, false, fmt.Errorf("marking artifact failed/retry: %w", err)
	}
	return terminal, true, nil
}

// DeferJob returns a running job to the queue until after delay without
// counting the attempt, for a job that could not start for want of space
// rather than because it failed. msg says why it waits.
func (r *ArtifactRepository) DeferJob(ctx context.Context, id, owner, msg string, delay time.Duration) (bool, error) {
	tag, err := r.pool.Exec(ctx,
		`UPDATE download_artifacts
		 SET status = CASE WHEN status = 'tracks_v1_running' THEN 'tracks_v1_queued'
		                   WHEN status = 'audio_v2_running' THEN 'audio_v2_queued'
		                   WHEN status = 'tone_map_running' THEN 'tone_map_queued'
		                   ELSE 'queued' END,
		     attempts = GREATEST(attempts - 1, 0), error_message = $2,
		     next_retry_at = now() + make_interval(secs => $3),
		     lease_owner = NULL, lease_expires_at = NULL
		 WHERE id = $1 AND lease_owner = $4 AND status IN ('running', 'tone_map_running', 'audio_v2_running', 'tracks_v1_running')`,
		id, msg, delay.Seconds(), owner)
	if err != nil {
		return false, fmt.Errorf("deferring artifact job: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// reclaimedArtifact reports a row recovered by the startup sweep.
type reclaimedArtifact struct {
	ID       string
	Terminal bool // true when the row exhausted attempts and is now failed
}

// ReclaimExpiredLeases resets running rows whose lease has expired: back to
// queued, or to failed when attempts are exhausted. This is the startup sweep
// that guarantees no crash can strand a job in `running` forever. running lists
// the jobs the caller still encodes; none of them is reset, so a lease that
// lapsed through a database outage does not discard their work.
func (r *ArtifactRepository) ReclaimExpiredLeases(ctx context.Context, running []string) ([]reclaimedArtifact, error) {
	if running == nil {
		running = []string{} // a NULL array would exclude every row
	}
	rows, err := r.pool.Query(ctx,
		`UPDATE download_artifacts
		 SET status = CASE WHEN attempts >= max_attempts THEN 'failed'
		                   WHEN status = 'tracks_v1_running' THEN 'tracks_v1_queued'
		                   WHEN status = 'audio_v2_running' THEN 'audio_v2_queued'
		                   WHEN status = 'tone_map_running' THEN 'tone_map_queued'
		                   ELSE 'queued' END,
		     lease_owner = NULL, lease_expires_at = NULL,
		     error_message = CASE WHEN attempts >= max_attempts THEN '`+exhaustedLeaseError+`' ELSE error_message END,
		     completed_at = CASE WHEN attempts >= max_attempts THEN now() ELSE completed_at END
		 WHERE status IN ('running', 'tone_map_running', 'audio_v2_running', 'tracks_v1_running') AND lease_expires_at < now()
		   AND NOT (id = ANY($1::text[]))
		 RETURNING id, status = 'failed'`,
		running,
	)
	if err != nil {
		return nil, fmt.Errorf("reclaiming expired leases: %w", err)
	}
	defer rows.Close()
	var out []reclaimedArtifact
	for rows.Next() {
		var rc reclaimedArtifact
		if err := rows.Scan(&rc.ID, &rc.Terminal); err != nil {
			return nil, fmt.Errorf("scanning reclaimed artifact: %w", err)
		}
		out = append(out, rc)
	}
	return out, rows.Err()
}

// exhaustedLeaseError is the failure recorded for a job whose worker stopped
// during its last allowed attempt.
const exhaustedLeaseError = "exceeded max attempts after lease expiry"

// FailExhaustedLeases fails jobs whose lease expired during their last allowed
// attempt, with the downloads waiting on them, and returns the job ids and the
// changed downloads. ClaimNext never takes such a job, so a busy drain calls
// this rather than leave it running until its queue empties. One transaction
// covers both, so an error leaves the job for the next call and a restarted job
// keeps its new download. running lists the jobs the caller still encodes; none
// of them is failed.
func (r *ArtifactRepository) FailExhaustedLeases(ctx context.Context, running []string) (ids []string, linked []*Download, err error) {
	if running == nil {
		running = []string{} // a NULL array would exclude every row
	}
	err = pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx,
			`UPDATE download_artifacts
			 SET status = 'failed', lease_owner = NULL, lease_expires_at = NULL,
			     error_message = '`+exhaustedLeaseError+`', completed_at = now()
			 WHERE id IN (
			     SELECT id FROM download_artifacts
			     WHERE status IN `+runningArtifactStatuses+`
			       AND lease_expires_at < now() AND attempts >= max_attempts
			       AND NOT (id = ANY($1::text[]))
			     FOR UPDATE SKIP LOCKED
			 )
			 RETURNING id`, running)
		if err != nil {
			return err
		}
		if ids, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil || len(ids) == 0 {
			return err
		}
		rows, err = tx.Query(ctx,
			`UPDATE downloads SET status = 'failed', error_message = '`+exhaustedLeaseError+`', updated_at = now()
			 WHERE artifact_id = ANY($1) AND status = 'preparing'
			 RETURNING `+downloadColumns, ids)
		if err != nil {
			return err
		}
		defer rows.Close()
		linked, err = scanDownloads(rows)
		return err
	})
	if err != nil {
		return nil, nil, fmt.Errorf("failing exhausted artifact leases: %w", err)
	}
	return ids, linked, nil
}

// Requeue sends a failed or expired artifact back to queued for a fresh
// attempt. The deterministic output_path is preserved, and so is an unowned
// lease window a stopped worker left: ClaimNext waits it out, so the new
// attempt never shares the output path with an encode still shutting down.
// last_used_at moves to now, so the caller's download has
// abandonedPreparationGrace to link before the job counts as abandoned.
// Returns ErrNotFound when the row no longer exists (a concurrent sweep
// deleted it) or is no longer failed or expired (another request requeued it
// first), so a caller never resets a job that is running or ready.
func (r *ArtifactRepository) Requeue(ctx context.Context, id string) error {
	tag, err := r.pool.Exec(ctx,
		`UPDATE download_artifacts
		 SET `+requeueArtifactAssignment+`, last_used_at = now(), lease_owner = NULL,
		     lease_expires_at = CASE WHEN lease_owner IS NULL AND lease_expires_at > now() THEN lease_expires_at END,
		     origin_node_id = 0, origin_node_url = '', origin_node_group = '', origin_artifact_id = ''
		 WHERE id = $1 AND status IN ('failed', 'expired')`,
		id,
	)
	if err != nil {
		return fmt.Errorf("requeuing artifact: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// artifactRecovery reports how a ready artifact with missing or invalid output
// was resolved.
type artifactRecovery int

const (
	// artifactUnchanged means the row changed concurrently or no longer exists.
	artifactUnchanged artifactRecovery = iota
	artifactRequeued
	// artifactRetired means no download could use the artifact, so its row was
	// deleted instead of being rebuilt.
	artifactRetired
)

// missingArtifactRetireGrace protects a ready artifact that a download create
// is linking. Ensure refreshes last_used_at through TouchReady before it
// inserts the download row, so recovery never retires a row in that window.
const missingArtifactRetireGrace = 10 * time.Minute

// inFlightLinkPredicate matches a download row (alias d) that still needs its
// artifact's bytes: it has not been fetched yet or is being fetched. A
// completed row does not: the device already holds its copy, and a later
// re-download asks for the file to be prepared again.
const inFlightLinkPredicate = `d.status NOT IN ('completed', 'cancelled', 'failed', 'revoked')`

// liveLinkPredicate matches a download that still refers to its artifact's
// recipe: in flight, or finished (its manifest and a prepare-again read the
// recipe). Only such a link keeps a row that holds no bytes.
const liveLinkPredicate = `d.status NOT IN ('cancelled', 'failed', 'revoked')`

// unusedReadyArtifactPredicate selects ready rows that no in-flight download
// references and that nothing has used within the grace interval ($2, seconds).
const unusedReadyArtifactPredicate = `a.status IN ('ready', 'tone_map_ready', 'audio_v2_ready', 'tracks_v1_ready')
	AND a.last_used_at < now() - make_interval(secs => $2)
	AND NOT EXISTS (SELECT 1 FROM downloads d
	                WHERE d.artifact_id = a.id AND ` + inFlightLinkPredicate + `)`

// expireArtifactAssignment moves a ready row to 'expired': its bytes are gone,
// but the row keeps the frozen recipe so finished devices keep their offline
// manifest and a re-download can prepare the same file again. The locator is
// cleared so remote cleanup never mistakes the old node file for a live one;
// expired_from_node_id keeps where the file was, for the inventory.
const expireArtifactAssignment = expireLocatorAssignment + `, lease_expires_at = NULL`

// expireLocatorAssignment is expireArtifactAssignment without the lease
// expiry, for a caller that must keep a stopped worker's lease window.
const expireLocatorAssignment = `status = 'expired', expired_from_node_id = NULLIF(origin_node_id, 0),
	origin_node_id = 0, origin_node_url = '', origin_node_group = '',
	origin_artifact_id = '', lease_owner = NULL, next_retry_at = NULL`

// requeueArtifactAssignment returns a row to the queued status its recipe
// uses, for a fresh run of attempts.
const requeueArtifactAssignment = `status = CASE
	                  WHEN track_recipe_version <> '' THEN 'tracks_v1_queued'
	                  WHEN audio_recipe_version <> '' THEN 'audio_v2_queued'
	                  WHEN tone_map_mode <> '' THEN 'tone_map_queued'
	                  ELSE 'queued'
	              END,
	     attempts = 0, error_message = '', next_retry_at = NULL, completed_at = NULL`

// RecoverMissing resolves a ready local artifact whose output file vanished.
// It expires the row when no in-flight download needs it, so lost output is
// never rebuilt for nobody. Otherwise it requeues the artifact and returns its
// in-flight downloads to preparing in the same transaction, so the caller can
// publish them. The result is artifactUnchanged when the row is no longer ready.
func (r *ArtifactRepository) RecoverMissing(ctx context.Context, id string, grace time.Duration) (linked []*Download, result artifactRecovery, err error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, artifactUnchanged, fmt.Errorf("beginning missing artifact recovery: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx,
		`UPDATE download_artifacts a SET `+expireArtifactAssignment+` WHERE a.id = $1 AND `+unusedReadyArtifactPredicate,
		id, grace.Seconds(),
	)
	if err != nil {
		return nil, artifactUnchanged, fmt.Errorf("retiring unused artifact: %w", err)
	}
	result = artifactRetired
	if tag.RowsAffected() == 0 {
		tag, err = tx.Exec(ctx,
			`UPDATE download_artifacts
			 SET status = CASE
			                  WHEN track_recipe_version <> '' THEN 'tracks_v1_queued'
			                  WHEN audio_recipe_version <> '' THEN 'audio_v2_queued'
			                  WHEN tone_map_mode <> '' THEN 'tone_map_queued'
			                  ELSE 'queued'
			              END,
			     attempts = 0, error_message = '', next_retry_at = NULL,
			     lease_owner = NULL, lease_expires_at = NULL, completed_at = NULL
			 WHERE id = $1 AND status IN ('ready', 'tone_map_ready', 'audio_v2_ready', 'tracks_v1_ready')`,
			id,
		)
		if err != nil {
			return nil, artifactUnchanged, fmt.Errorf("requeuing missing artifact: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return nil, artifactUnchanged, nil
		}
		if linked, err = resetLinkedDownloadsForRequeue(ctx, tx, id); err != nil {
			return nil, artifactUnchanged, err
		}
		result = artifactRequeued
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, artifactUnchanged, fmt.Errorf("committing missing artifact recovery: %w", err)
	}
	return linked, result, nil
}

// resetLinkedDownloadsForRequeue returns every in-flight download of a
// requeued artifact to preparing. It runs in the requeue transaction so a
// download is never left ready while its artifact is back in the prepare
// queue. Completed rows are left alone: the device already holds its copy.
func resetLinkedDownloadsForRequeue(ctx context.Context, tx pgx.Tx, artifactID string) ([]*Download, error) {
	rows, err := tx.Query(ctx,
		`UPDATE downloads d
		 SET status = 'preparing', bytes_sent = 0, completed_at = NULL,
		     error_message = '', updated_at = now()
		 WHERE d.artifact_id = $1 AND `+inFlightLinkPredicate+`
		 RETURNING `+qualifiedColumns(downloadColumns, "d"),
		artifactID,
	)
	if err != nil {
		return nil, fmt.Errorf("resetting linked downloads for artifact requeue: %w", err)
	}
	linked, err := scanDownloads(rows)
	rows.Close()
	if err != nil {
		return nil, fmt.Errorf("scanning reset downloads for artifact requeue: %w", err)
	}
	return linked, nil
}

// RequeueRemote atomically transfers a ready remote locator into the cleanup
// queue and clears it from the artifact row. The locator can therefore never
// be deleted while the row still advertises it if either database write fails.
// An artifact no active download can use is retired (deleted) rather than
// requeued. The result is artifactUnchanged when the row changed concurrently
// or no longer exists.
func (r *ArtifactRepository) RequeueRemote(ctx context.Context, artifact *Artifact) (linked []*Download, result artifactRecovery, err error) {
	return r.requeueRemote(ctx, artifact, false)
}

// RequeueRemoteExactLocator additionally fences on the origin URL. Proxy miss
// reports use it so an older signed URL cannot requeue a row after an
// administrator has moved the same node/artifact locator to a new endpoint.
func (r *ArtifactRepository) RequeueRemoteExactLocator(ctx context.Context, artifact *Artifact) (linked []*Download, result artifactRecovery, err error) {
	return r.requeueRemote(ctx, artifact, true)
}

func (r *ArtifactRepository) requeueRemote(ctx context.Context, artifact *Artifact, fenceURL bool) (linked []*Download, result artifactRecovery, err error) {
	if artifact == nil {
		return nil, artifactUnchanged, nil
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, artifactUnchanged, fmt.Errorf("beginning remote artifact requeue: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	locatorFence := ` AND a.origin_node_id = $3 AND a.origin_artifact_id = $4`
	retireArgs := []any{artifact.ID, missingArtifactRetireGrace.Seconds(), artifact.OriginNodeID, artifact.OriginArtifactID}
	if fenceURL {
		locatorFence += ` AND a.origin_node_url = $5`
		retireArgs = append(retireArgs, artifact.OriginNodeURL)
	}
	tag, err := tx.Exec(ctx,
		`UPDATE download_artifacts a SET `+expireArtifactAssignment+` WHERE a.id = $1 AND `+unusedReadyArtifactPredicate+locatorFence,
		retireArgs...,
	)
	if err != nil {
		return nil, artifactUnchanged, fmt.Errorf("retiring unused remote artifact: %w", err)
	}
	if tag.RowsAffected() > 0 {
		if err := enqueueRemoteArtifactCleanup(ctx, tx, artifact); err != nil {
			return nil, artifactUnchanged, err
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, artifactUnchanged, fmt.Errorf("committing remote artifact retirement: %w", err)
		}
		return nil, artifactRetired, nil
	}
	query := `UPDATE download_artifacts
		 SET status = CASE
		                  WHEN track_recipe_version <> '' THEN 'tracks_v1_queued'
		                  WHEN audio_recipe_version <> '' THEN 'audio_v2_queued'
		                  WHEN tone_map_mode <> '' THEN 'tone_map_queued'
		                  ELSE 'queued'
		              END,
		     attempts = 0, error_message = '', next_retry_at = NULL,
		     lease_owner = NULL, lease_expires_at = NULL, completed_at = NULL,
		     origin_node_id = 0, origin_node_url = '', origin_node_group = '', origin_artifact_id = ''
		 WHERE id = $1 AND status IN ('ready', 'tone_map_ready', 'audio_v2_ready', 'tracks_v1_ready') AND origin_node_id = $2 AND origin_artifact_id = $3`
	args := []any{artifact.ID, artifact.OriginNodeID, artifact.OriginArtifactID}
	if fenceURL {
		query += ` AND origin_node_url = $4`
		args = append(args, artifact.OriginNodeURL)
	}
	tag, err = tx.Exec(ctx, query, args...)
	if err != nil {
		return nil, artifactUnchanged, fmt.Errorf("requeuing remote artifact: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return nil, artifactUnchanged, nil
	}
	if linked, err = resetLinkedDownloadsForRequeue(ctx, tx, artifact.ID); err != nil {
		return nil, artifactUnchanged, err
	}
	if err := enqueueRemoteArtifactCleanup(ctx, tx, artifact); err != nil {
		return nil, artifactUnchanged, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, artifactUnchanged, fmt.Errorf("committing remote artifact requeue: %w", err)
	}
	return linked, artifactRequeued, nil
}

// enqueueRemoteArtifactCleanup records a locator the artifact row no longer
// advertises so the cleanup pass deletes its node-local bytes.
func enqueueRemoteArtifactCleanup(ctx context.Context, tx pgx.Tx, artifact *Artifact) error {
	if _, err := tx.Exec(ctx,
		`INSERT INTO download_artifact_orphans (download_artifact_id, origin_node_id, origin_node_url, origin_artifact_id)
		 VALUES ($1, $2, $3, $4)
		 ON CONFLICT (origin_node_id, origin_artifact_id) DO UPDATE
		 SET download_artifact_id = EXCLUDED.download_artifact_id,
		     origin_node_url = EXCLUDED.origin_node_url, next_retry_at = NULL`,
		artifact.ID, artifact.OriginNodeID, artifact.OriginNodeURL, artifact.OriginArtifactID,
	); err != nil {
		return fmt.Errorf("enqueueing remote artifact cleanup: %w", err)
	}
	return nil
}

// TouchReady bumps last_used_at only while the artifact is still ready. It
// returns false when missing-output recovery or expiry changed the row first,
// so a caller never links or serves an artifact whose bytes are gone.
func (r *ArtifactRepository) TouchReady(ctx context.Context, id string) (bool, error) {
	tag, err := r.pool.Exec(ctx,
		`UPDATE download_artifacts SET last_used_at = now()
		 WHERE id = $1 AND status IN ('ready', 'tone_map_ready', 'audio_v2_ready', 'tracks_v1_ready')`, id)
	if err != nil {
		return false, fmt.Errorf("touching ready artifact: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// RefreshRemoteLocator persists an enabled node's current URL/group while
// fencing against a concurrent requeue or replacement locator.
func (r *ArtifactRepository) RefreshRemoteLocator(ctx context.Context, artifact *Artifact) (bool, error) {
	if artifact == nil {
		return false, nil
	}
	tag, err := r.pool.Exec(ctx,
		`UPDATE download_artifacts
		 SET origin_node_url = $2, origin_node_group = $3
		 WHERE id = $1 AND status IN ('ready', 'tone_map_ready', 'audio_v2_ready', 'tracks_v1_ready')
		   AND origin_node_id = $4 AND origin_artifact_id = $5`,
		artifact.ID, artifact.OriginNodeURL, artifact.OriginNodeGroup,
		artifact.OriginNodeID, artifact.OriginArtifactID,
	)
	if err != nil {
		return false, fmt.Errorf("refreshing remote artifact locator: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// ListReady returns ready artifacts ordered by least-recently-used first.
func (r *ArtifactRepository) ListReady(ctx context.Context) ([]*Artifact, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT `+artifactColumns+` FROM download_artifacts WHERE status IN ('ready', 'tone_map_ready', 'audio_v2_ready', 'tracks_v1_ready') ORDER BY last_used_at ASC`)
	if err != nil {
		return nil, fmt.Errorf("listing ready artifacts: %w", err)
	}
	defer rows.Close()
	return scanArtifacts(rows)
}

func scanArtifacts(rows pgx.Rows) ([]*Artifact, error) {
	var out []*Artifact
	for rows.Next() {
		a, err := scanArtifact(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning artifact row: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ListFailedBefore returns terminally-failed artifacts cold since cutoff
// (last_used_at). Their waiting downloads were already flipped to 'failed' by
// reconciliation. A row a finished download still refers to is not listed: an
// expired file whose re-preparation failed keeps its recipe for that
// download's manifest and a later prepare-again.
func (r *ArtifactRepository) ListFailedBefore(ctx context.Context, cutoff time.Time) ([]*Artifact, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT `+artifactColumns+` FROM download_artifacts a
		 WHERE a.status = 'failed' AND a.last_used_at < $1
		   AND NOT EXISTS (SELECT 1 FROM downloads d WHERE d.artifact_id = a.id AND `+liveLinkPredicate+`)`, cutoff)
	if err != nil {
		return nil, fmt.Errorf("listing failed artifacts: %w", err)
	}
	defer rows.Close()
	return scanArtifacts(rows)
}

// DeleteArtifact removes an artifact row.
func (r *ArtifactRepository) DeleteArtifact(ctx context.Context, id string) error {
	_, err := r.pool.Exec(ctx, `DELETE FROM download_artifacts WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("deleting artifact: %w", err)
	}
	return nil
}

// EnqueueRemoteOrphan durably records an abandoned attempt before its owning
// artifact lease or locator is discarded.
func (r *ArtifactRepository) EnqueueRemoteOrphan(ctx context.Context, downloadArtifactID string, nodeID int, nodeURL, artifactID string) error {
	_, err := r.pool.Exec(ctx,
		`INSERT INTO download_artifact_orphans (download_artifact_id, origin_node_id, origin_node_url, origin_artifact_id, next_retry_at)
		 VALUES ($1, $2, $3, $4, now() + interval '30 seconds')
		 ON CONFLICT (origin_node_id, origin_artifact_id) DO UPDATE
		 SET download_artifact_id = EXCLUDED.download_artifact_id,
		     origin_node_url = EXCLUDED.origin_node_url,
		     next_retry_at = EXCLUDED.next_retry_at`,
		downloadArtifactID, nodeID, nodeURL, artifactID,
	)
	if err != nil {
		return fmt.Errorf("enqueueing remote artifact cleanup: %w", err)
	}
	return nil
}

// HasQueuedWork reports whether any artifact is waiting for or running a
// preparation, any download waits on one, or any remote copy is due for
// deletion.
func (r *ArtifactRepository) HasQueuedWork(ctx context.Context) (bool, error) {
	var found bool
	err := r.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM download_artifacts
				WHERE status NOT IN ('ready', 'tone_map_ready', 'audio_v2_ready', 'tracks_v1_ready', 'expired') AND status <> 'failed')
			OR EXISTS (SELECT 1 FROM downloads WHERE status = 'preparing' AND artifact_id IS NOT NULL)
			OR EXISTS (SELECT 1 FROM download_artifact_orphans WHERE next_retry_at IS NULL OR next_retry_at <= now())`).Scan(&found)
	if err != nil {
		return false, fmt.Errorf("checking for queued download preparations: %w", err)
	}
	return found, nil
}

// ListRemoteOrphansDue interleaves due candidates across origins so a large
// unreachable-node backlog cannot starve cleanup for healthy origins while a
// single healthy origin can still use the full batch.
func (r *ArtifactRepository) ListRemoteOrphansDue(ctx context.Context, limit int) ([]RemoteArtifactOrphan, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := r.pool.Query(ctx,
		`WITH due AS (
		    SELECT id, download_artifact_id, origin_node_id, origin_node_url, origin_artifact_id, attempts,
		           row_number() OVER (
		               PARTITION BY origin_node_id, origin_node_url
		               ORDER BY attempts, created_at, id
		           ) AS origin_rank,
		           created_at
		    FROM download_artifact_orphans
		    WHERE next_retry_at IS NULL OR next_retry_at <= now()
		 )
		 SELECT id, download_artifact_id, origin_node_id, origin_node_url, origin_artifact_id, attempts
		 FROM due
		 ORDER BY origin_rank, attempts, created_at, id
		 LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("listing remote artifact cleanup queue: %w", err)
	}
	defer rows.Close()
	out := make([]RemoteArtifactOrphan, 0, limit)
	for rows.Next() {
		var orphan RemoteArtifactOrphan
		if err := rows.Scan(&orphan.ID, &orphan.DownloadArtifactID, &orphan.OriginNodeID, &orphan.OriginNodeURL, &orphan.OriginArtifactID, &orphan.Attempts); err != nil {
			return nil, fmt.Errorf("scanning remote artifact cleanup row: %w", err)
		}
		out = append(out, orphan)
	}
	return out, rows.Err()
}

// PrepareRemoteOrphanCleanup serializes cleanup against requeue and verifies
// that a locator from an indeterminate MarkReady result did not actually win
// the artifact row. owned locators have their stale cleanup row removed;
// abandoned locators are retry-leased before the caller performs remote I/O.
func (r *ArtifactRepository) PrepareRemoteOrphanCleanup(ctx context.Context, orphan RemoteArtifactOrphan) (owned, claimed bool, err error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, false, fmt.Errorf("beginning remote artifact cleanup claim: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var originNodeID int
	var originArtifactID string
	err = tx.QueryRow(ctx,
		`SELECT origin_node_id, origin_artifact_id
		 FROM download_artifacts WHERE id = $1 FOR UPDATE`,
		orphan.DownloadArtifactID,
	).Scan(&originNodeID, &originArtifactID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, false, fmt.Errorf("checking remote artifact ownership: %w", err)
	}
	var present int64
	if err := tx.QueryRow(ctx, `SELECT id FROM download_artifact_orphans WHERE id = $1 FOR UPDATE`, orphan.ID).Scan(&present); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, false, nil
		}
		return false, false, fmt.Errorf("locking remote artifact cleanup row: %w", err)
	}
	owned = originNodeID == orphan.OriginNodeID && originArtifactID == orphan.OriginArtifactID
	if owned {
		if _, err := tx.Exec(ctx, `DELETE FROM download_artifact_orphans WHERE id = $1`, orphan.ID); err != nil {
			return false, false, fmt.Errorf("clearing owned remote artifact cleanup row: %w", err)
		}
	} else {
		if _, err := tx.Exec(ctx,
			`UPDATE download_artifact_orphans
			 SET attempts = attempts + 1, next_retry_at = now() + interval '2 minutes'
			 WHERE id = $1`, orphan.ID); err != nil {
			return false, false, fmt.Errorf("claiming remote artifact cleanup row: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, false, fmt.Errorf("committing remote artifact cleanup claim: %w", err)
	}
	return owned, true, nil
}

func (r *ArtifactRepository) DeleteRemoteOrphan(ctx context.Context, id int64) error {
	if _, err := r.pool.Exec(ctx, `DELETE FROM download_artifact_orphans WHERE id = $1`, id); err != nil {
		return fmt.Errorf("deleting remote artifact cleanup row: %w", err)
	}
	return nil
}
