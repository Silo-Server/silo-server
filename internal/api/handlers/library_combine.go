package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/adminjob"
	"github.com/Silo-Server/silo-server/internal/catalog"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/librarycombine"
	"github.com/Silo-Server/silo-server/internal/models"
)

// LibraryCombineHandler previews combining two books libraries and queues the
// job that does it.
type LibraryCombineHandler struct {
	Combines  *librarycombine.Service
	Jobs      *adminjob.Repository
	EventsHub *evt.Hub
}

// PreviewLibraryCombine returns catalog.ErrFolderNotFound, or a
// *librarycombine.Refusal for two libraries that cannot be combined, or not now.
func (h *LibraryCombineHandler) PreviewLibraryCombine(ctx context.Context, targetID, sourceID int) (*librarycombine.Plan, error) {
	return h.Combines.Preview(ctx, targetID, sourceID)
}

// CombineLibraries queues the job when revision names the plan that the preview
// returns now. It returns the errors of PreviewLibraryCombine.
func (h *LibraryCombineHandler) CombineLibraries(ctx context.Context, targetID, sourceID int, revision string, userID int) (*models.AdminJob, error) {
	plan, err := h.Combines.Preview(ctx, targetID, sourceID)
	if err != nil {
		return nil, err
	}
	if plan.Revision != revision {
		return nil, &librarycombine.Refusal{Reason: librarycombine.RefusedOutdated}
	}
	job, err := h.Jobs.CreateLibraryCombine(ctx, userID, adminjob.CombineLibrariesRequest{
		LibraryID: targetID, LibraryName: plan.Target.Name, SourceLibraryID: sourceID, SourceLibraryName: plan.Source.Name,
	}, func(ctx context.Context, tx pgx.Tx) (int64, error) { return h.Combines.Begin(ctx, tx, plan, userID) })
	if err != nil {
		return nil, err
	}
	publishEventJob(ctx, h.EventsHub, "job.created", job)
	return job, nil
}

func (h *LibraryCombineHandler) UnfinishedLibraryCombines(ctx context.Context) ([]librarycombine.Unfinished, error) {
	return h.Combines.Unfinished(ctx)
}

// refuseWhileCombining keeps an administrator from changing a library whose
// books are partly in another one.
func (h *LibraryHandler) refuseWhileCombining(ctx context.Context, id int) error {
	err := catalog.CheckNotCombining(ctx, h.folderRepo.Pool(), id)
	if errors.Is(err, catalog.ErrLibraryCombining) {
		return errLibraryCombining
	}
	if err != nil {
		slog.ErrorContext(ctx, "checking whether a library is being combined", "component", "api", "library_id", id, "error", err)
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to read the library")
	}
	return nil
}

var errLibraryCombining = &APIError{Status: http.StatusConflict, Code: policyErrorConflict, Message: "This library is being combined with another. Wait until that is finished."}
