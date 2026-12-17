package downloads

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// An administrator's retry of a failed preparation job queues the job again
// and returns the downloads it failed to preparing, as if their owners had
// asked again. Each download is checked the way its owner's own request
// would be: a download that request would refuse stays failed, with the
// reason, so a retry never brings back a download its owner could not start.

// Why a retry would leave a failed download failed.
const (
	// RetrySourceMissing: the library file is gone, or the download now
	// names another file than the job prepares.
	RetrySourceMissing = "source_missing"
	// RetryNotAllowed: the account may no longer download, or no longer
	// transcode for a transcode, or downloads are turned off.
	RetryNotAllowed = "not_allowed"
	// RetryNoAccess: the profile can no longer see the title, or is gone.
	RetryNoAccess = "no_access"
	// RetryLimitReached: the account is at its concurrent download limit.
	RetryLimitReached = "limit_reached"
)

// ErrRetryProfileUnavailable is what a RetryAccess returns for a profile
// whose access can't be resolved for an administrator, such as a deleted
// one. The download is then left failed as RetryNoAccess.
var ErrRetryProfileUnavailable = errors.New("profile access is unavailable")

// RetryAccess resolves the catalog access filter a download's owner browses
// under: the account userID, its profile profileID (the account's own when
// empty) and its device.
type RetryAccess func(ctx context.Context, userID int, profileID, deviceID string) (catalog.AccessFilter, error)

// RetryPreparations queues the listed failed jobs again and returns each
// one's downloads that can still be prepared to preparing. A job is applied
// when at least one download returned; not_applicable when the job is not
// failed or every download stays failed; not_found when no such job is
// being prepared.
func (s *Service) RetryPreparations(ctx context.Context, ids []string, accessFor RetryAccess) ([]PreparationResult, error) {
	if s.artifacts == nil {
		return nil, ErrFormatUnavailable
	}
	m := s.artifacts
	ids = uniqueIDs(ids)
	outcomes := make(map[string]PreparationOutcome, len(ids))
	candidates, err := m.repo.failedJobDownloads(ctx, ids)
	if err != nil {
		return nil, err
	}
	states, err := m.repo.failedPreparations(ctx, ids)
	if err != nil {
		return nil, err
	}
	checker := s.newRetryChecker(accessFor)
	retried := 0
	for _, id := range ids {
		failed, unfinished := states[id]
		switch {
		case !unfinished:
			outcomes[id] = PreparationNotFound
			continue
		case !failed:
			outcomes[id] = PreparationNotApplicable
			continue
		}
		var eligible []*Download
		for _, c := range candidates[id] {
			reason, err := checker.block(ctx, c)
			if err != nil {
				return nil, err
			}
			if reason == "" {
				eligible = append(eligible, c.download)
			}
		}
		if len(eligible) == 0 {
			outcomes[id] = PreparationNotApplicable
			continue
		}
		outcome, n, err := s.retryJob(ctx, id, eligible)
		if err != nil {
			return nil, err
		}
		outcomes[id] = outcome
		retried += n
	}
	if retried > 0 {
		m.triggerDrain()
	}
	applied := 0
	for _, o := range outcomes {
		if o == PreparationApplied {
			applied++
		}
	}
	if applied > 0 {
		slog.InfoContext(ctx, "download preparations retried", "component", "downloads", "count", applied, "downloads_retried", retried)
	}
	return preparationResults(ids, func(id string) PreparationOutcome { return outcomes[id] }), nil
}

// retryJob queues a failed job again and returns eligible to preparing, each
// under its account's quota lock with the concurrent limit checked again. It
// reports how many downloads returned.
func (s *Service) retryJob(ctx context.Context, id string, eligible []*Download) (PreparationOutcome, int, error) {
	m := s.artifacts
	switch err := m.repo.Requeue(ctx, id); {
	case errors.Is(err, ErrNotFound):
		// Another retry, or a create, queued it first, or it was removed.
		states, err := m.repo.failedPreparations(ctx, []string{id})
		if err != nil {
			return "", 0, err
		}
		if _, unfinished := states[id]; !unfinished {
			return PreparationNotFound, 0, nil
		}
		return PreparationUnchanged, 0, nil
	case err != nil:
		return "", 0, err
	}
	m.notifyPreparationChanged(ctx, id)
	returned := 0
	for _, d := range eligible {
		var updated *Download
		err := s.repo.WithUserQuotaLock(ctx, d.UserID, func(ctx context.Context) error {
			if err := s.limiter.CheckCounts(ctx, d.UserID, 1, 0); err != nil {
				if errors.Is(err, ErrConcurrentLimitReached) {
					return nil
				}
				return err
			}
			var err error
			updated, err = m.repo.retryFailedDownload(ctx, id, d.ID)
			return err
		})
		if err != nil {
			return "", returned, err
		}
		if updated != nil {
			returned++
			m.publish(ctx, updated)
		}
	}
	if returned == 0 {
		// Every download filled its account's limit, or changed, meanwhile.
		// Nothing waits on the job, so it is retired as any abandoned one.
		m.stopAbandonedPreparations(ctx, eligible...)
		return PreparationNotApplicable, 0, nil
	}
	return PreparationApplied, returned, nil
}

// AnnotateRetry fills, for every failed job in items, why a retry would
// leave each failed requester failed (PreparationRequester.RetryBlocked) and
// whether a retry would return any of them (Preparation.Retryable).
func (s *Service) AnnotateRetry(ctx context.Context, items []Preparation, accessFor RetryAccess) error {
	if s.artifacts == nil {
		return nil
	}
	var ids []string
	for _, item := range items {
		if item.State == PreparationFailed {
			ids = append(ids, item.ArtifactID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	candidates, err := s.artifacts.repo.failedJobDownloads(ctx, ids)
	if err != nil {
		return err
	}
	checker := s.newRetryChecker(accessFor)
	for i := range items {
		item := &items[i]
		if item.State != PreparationFailed {
			continue
		}
		reasons := make(map[string]string, len(candidates[item.ArtifactID]))
		for _, c := range candidates[item.ArtifactID] {
			reason, err := checker.block(ctx, c)
			if err != nil {
				return err
			}
			reasons[c.download.ID] = reason
			if reason == "" {
				item.Retryable = true
			}
		}
		for j := range item.Requesters {
			req := &item.Requesters[j]
			if reason, ok := reasons[req.DownloadID]; ok {
				req.RetryBlocked = reason
			}
		}
	}
	return nil
}

// retryCandidate is a failed download of a failed job.
type retryCandidate struct {
	download   *Download
	sourceGone bool
}

// retryChecker decides whether a failed download can be prepared again. It
// remembers each profile's access filter, so a job many downloads of one
// profile wait on resolves it once.
type retryChecker struct {
	s         *Service
	accessFor RetryAccess
	filters   map[string]retryFilter
}

type retryFilter struct {
	filter catalog.AccessFilter
	err    error
}

func (s *Service) newRetryChecker(accessFor RetryAccess) *retryChecker {
	return &retryChecker{s: s, accessFor: accessFor, filters: map[string]retryFilter{}}
}

// block returns why the owner's own request would refuse to prepare
// candidate again, or "" when it would not. The concurrent limit is read
// without the account's quota lock; a retry checks it again under the lock.
func (c *retryChecker) block(ctx context.Context, candidate retryCandidate) (string, error) {
	d := candidate.download
	if candidate.sourceGone {
		return RetrySourceMissing, nil
	}
	cfg, user, err := c.s.downloadConfigForUser(ctx, d.UserID, d.DeviceID)
	if err != nil {
		if refusal(err) {
			return RetryNotAllowed, nil
		}
		return "", err
	}
	if d.Format == FormatTranscode {
		if _, err := c.s.policy.ensureTranscodeAvailable(ctx, user, cfg, true, d.Quality, d.DeviceID); err != nil {
			if refusal(err) {
				return RetryNotAllowed, nil
			}
			return "", err
		}
	}
	key := fmt.Sprintf("%d/%s/%s", d.UserID, d.ProfileID, d.DeviceID)
	f, ok := c.filters[key]
	if !ok {
		f.filter, f.err = c.accessFor(ctx, d.UserID, d.ProfileID, d.DeviceID)
		c.filters[key] = f
	}
	if errors.Is(f.err, ErrRetryProfileUnavailable) {
		return RetryNoAccess, nil
	}
	if f.err != nil {
		return "", f.err
	}
	if err := c.s.itemAccess.EnsureAccessible(ctx, d.ContentID, f.filter); err != nil {
		if errors.Is(err, catalog.ErrItemNotFound) {
			return RetryNoAccess, nil
		}
		return "", err
	}
	if err := c.s.limiter.CheckCounts(ctx, d.UserID, 1, 0); err != nil {
		if errors.Is(err, ErrConcurrentLimitReached) {
			return RetryLimitReached, nil
		}
		return "", err
	}
	return "", nil
}

// refusal reports whether err is a policy refusal rather than a failure to
// decide.
func refusal(err error) bool {
	return errors.Is(err, ErrDownloadNotAllowed) || errors.Is(err, ErrFeatureDisabled) ||
		errors.Is(err, ErrTranscodeDisabled) || errors.Is(err, ErrQualityUnavailable)
}

// failedJobDownloads lists, per listed failed job, the downloads it failed,
// oldest first, and whether each one's source file is gone: deleted, missing
// on disk, or no longer the file the job prepares.
func (r *ArtifactRepository) failedJobDownloads(ctx context.Context, ids []string) (map[string][]retryCandidate, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT `+qualifiedColumns(downloadColumns, "d")+`,
		        mf.id IS NULL OR mf.missing_since IS NOT NULL OR d.media_file_id <> a.media_file_id
		 FROM downloads d
		 JOIN download_artifacts a ON a.id = d.artifact_id
		 LEFT JOIN media_files mf ON mf.id = d.media_file_id
		 WHERE d.artifact_id = ANY($1) AND d.status = 'failed' AND a.status = 'failed'
		 ORDER BY d.created_at, d.id`, ids)
	if err != nil {
		return nil, fmt.Errorf("listing failed preparation downloads: %w", err)
	}
	defer rows.Close()
	out := make(map[string][]retryCandidate, len(ids))
	for rows.Next() {
		var d Download
		var gone bool
		if err := scanInto(extraColumns{rows, []any{&gone}}, &d); err != nil {
			return nil, fmt.Errorf("scanning failed preparation download: %w", err)
		}
		out[d.ArtifactID] = append(out[d.ArtifactID], retryCandidate{download: &d, sourceGone: gone})
	}
	return out, rows.Err()
}

// extraColumns scans a download row followed by more columns.
type extraColumns struct {
	row   pgx.Row
	extra []any
}

func (e extraColumns) Scan(dest ...any) error { return e.row.Scan(append(dest, e.extra...)...) }

// retryFailedDownload returns one failed download of a retried job to
// preparing. It is fenced on the job and the failed status, so a download its
// owner replaced or removed meanwhile is left alone (nil). The revision stays
// the same, as for PrepareAgain: the recipe did not change.
func (r *ArtifactRepository) retryFailedDownload(ctx context.Context, artifactID, downloadID string) (*Download, error) {
	d, err := scanDownload(r.pool.QueryRow(ctx,
		`UPDATE downloads SET status = 'preparing', bytes_sent = 0, completed_at = NULL, error_message = '', updated_at = now()
		 WHERE id = $1 AND artifact_id = $2 AND status = 'failed'
		 RETURNING `+downloadColumns, downloadID, artifactID))
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	return d, err
}
