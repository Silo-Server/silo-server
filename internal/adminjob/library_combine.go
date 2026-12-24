package adminjob

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/database/pglock"
	"github.com/Silo-Server/silo-server/internal/idgen"
	"github.com/Silo-Server/silo-server/internal/librarycombine"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/notifications"
)

// JobTypeCombineLibraries moves one books library into another.
const JobTypeCombineLibraries = librarycombine.JobType

const (
	combineLibrariesTimeout = 6 * time.Hour
	// librariesCombined is the reason clients get for reading a library again.
	librariesCombined = "libraries_combined"
)

// CombineLibrariesRequest names the library that stays as LibraryID, like every
// other job about a library.
type CombineLibrariesRequest struct {
	CombineID         int64  `json:"combine_id"`
	LibraryID         int    `json:"library_id"`
	LibraryName       string `json:"library_name"`
	SourceLibraryID   int    `json:"source_library_id"`
	SourceLibraryName string `json:"source_library_name"`
}

// CreateLibraryCombine queues the job for a combine that begin records in the
// same transaction. begin returns its ID.
func (r *Repository) CreateLibraryCombine(ctx context.Context, userID int, req CombineLibrariesRequest, begin func(context.Context, pgx.Tx) (int64, error)) (job *models.AdminJob, err error) {
	id, err := idgen.NextID()
	if err != nil {
		return nil, fmt.Errorf("generate job id: %w", err)
	}
	err = librarycombine.Retrying(ctx, func() error {
		return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
			if req.CombineID, err = begin(ctx, tx); err != nil {
				return err
			}
			payload, err := marshalPayload(req)
			if err != nil {
				return err
			}
			job, err = scanAdminJob(tx.QueryRow(ctx, `
				INSERT INTO admin_jobs (id, job_type, status, created_by_user_id, request_payload, message)
				VALUES ($1, $2, $3, $4, $5, 'Queued combining libraries') RETURNING `+adminJobColumns,
				id, JobTypeCombineLibraries, StatusQueued, userID, payload))
			return err
		})
	})
	return job, err
}

// LibraryCombineExecutor runs a combine and tells everyone once when it is
// done.
type LibraryCombineExecutor struct {
	Service  *librarycombine.Service
	Pool     *pgxpool.Pool
	EventBus cache.EventBus
	Hub      *notifications.Hub
	// Monitor, when set, watches the folders of the library that stays.
	Monitor interface{ Poke() }
	// Providers, when set, forgets the provider chains it has read.
	Providers interface{ InvalidateChainCache() }
}

func (e *LibraryCombineExecutor) Execute(ctx context.Context, req CombineLibrariesRequest, progress func(current, total int, message string)) (result *librarycombine.Result, err error) {
	first, second := min(req.LibraryID, req.SourceLibraryID), max(req.LibraryID, req.SourceLibraryID)
	err = e.withLibrary(ctx, first, progress, func(ctx context.Context) error {
		return e.withLibrary(ctx, second, progress, func(ctx context.Context) error {
			result, err = e.Service.Run(ctx, req.CombineID, progress)
			return err
		})
	})
	if err != nil {
		return nil, err
	}
	if e.Monitor != nil {
		e.Monitor.Poke()
	}
	if e.Providers != nil {
		e.Providers.InvalidateChainCache()
	}
	// A run that found the combine finished tells it again: the one that
	// finished it may have stopped before it could.
	for _, id := range []int{req.SourceLibraryID, req.LibraryID} {
		e.publishLibraryChanged(ctx, id)
	}
	return result, nil
}

// withLibrary calls do while it holds the refresh lock of a library, and ends
// do's context when the lock is lost. It waits for a metadata refresh to end,
// and for another server's run of the same combine.
func (e *LibraryCombineExecutor) withLibrary(ctx context.Context, libraryID int, progress func(current, total int, message string), do func(context.Context) error) error {
	var lock *pglock.SessionLock
	for {
		var acquired bool
		var err error
		if lock, acquired, err = pglock.TryAcquireSession(ctx, e.Pool, libraryRefreshLockKey(libraryID)); err != nil {
			return fmt.Errorf("lock library %d to combine it: %w", libraryID, err)
		}
		if acquired {
			break
		}
		progress(0, 0, "Waiting for a refresh of these libraries to stop")
		if err := waitWithContext(ctx, defaultLibraryLockRetryInterval); err != nil {
			return err
		}
	}
	watched, stop := lock.Watch(ctx)
	defer func() {
		stop()
		if err := lock.Release(ctx); err != nil {
			slog.WarnContext(ctx, "combining libraries: releasing a library lock failed", "component", "adminjob", "library_id", libraryID, "error", err)
		}
	}()
	return do(watched)
}

func (e *LibraryCombineExecutor) publishLibraryChanged(ctx context.Context, libraryID int) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), libraryRemovedPublishTimeout)
	defer cancel()
	if e.EventBus != nil {
		if err := e.EventBus.Publish(ctx, cache.ChannelCatalog, cache.Event{Type: cache.EventScanComplete, Payload: strconv.Itoa(libraryID)}); err != nil {
			slog.WarnContext(ctx, "combining libraries: failed to publish scan_complete", "component", "adminjob", "library_id", libraryID, "error", err)
		}
	}
	if e.Hub != nil {
		if err := e.Hub.PublishCatalogLibraryChanged(ctx, notifications.LibraryChangeEvent{LibraryID: libraryID, Reason: librariesCombined}); err != nil {
			slog.WarnContext(ctx, "combining libraries: failed to tell clients", "component", "adminjob", "library_id", libraryID, "error", err)
		}
	}
}

// SetLibraryCombineExecutor lets the runner combine libraries.
func (r *Runner) SetLibraryCombineExecutor(executor *LibraryCombineExecutor) {
	r.libraryCombine = executor
}

func (r *Runner) executeCombineLibraries(job *models.AdminJob) {
	const failed = "Combining libraries failed"
	if r.libraryCombine == nil {
		r.failJob(job.ID, 0, 0, failed, "library combine executor is not configured")
		return
	}
	var req CombineLibrariesRequest
	if err := json.Unmarshal(job.RequestPayload, &req); err != nil {
		r.failJob(job.ID, 0, 0, failed, "invalid request: "+err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.executionContext(), combineLibrariesTimeout)
	defer cancel()
	heartbeatStop := make(chan struct{})
	go r.heartbeatLoop(ctx, job.ID, heartbeatStop)
	defer close(heartbeatStop)

	current, total := 0, 0
	var reported time.Time
	result, err := r.libraryCombine.Execute(ctx, req, func(done, all int, message string) {
		// A batch of books takes a fraction of a second.
		if done < all && time.Since(reported) < time.Second {
			return
		}
		current, total, reported = done, all, time.Now()
		if err := r.repo.UpdateProgress(ctx, job.ID, done, all, message); err != nil {
			slog.WarnContext(ctx, "admin jobs: failed to update combine progress", "job_id", job.ID, "error", err)
			return
		}
		r.publishJobByID(ctx, notifications.TypeJobProgress, job.ID)
	})
	if err != nil {
		r.failJob(job.ID, current, total, failed, err.Error())
		return
	}
	finishCtx, finishCancel := r.finalizeContext()
	defer finishCancel()
	if err := r.repo.Complete(finishCtx, job.ID, CompleteJobInput{
		ResultPayload: result, Message: "Libraries combined", ProgressCurrent: max(total, 1), ProgressTotal: max(total, 1),
		ExpiresAt: time.Now().UTC().Add(r.retention),
	}); err != nil {
		slog.WarnContext(finishCtx, "admin jobs: failed to mark combining libraries complete", "job_id", job.ID, "error", err)
		return
	}
	r.publishJobByID(finishCtx, notifications.TypeJobCompleted, job.ID)
}
