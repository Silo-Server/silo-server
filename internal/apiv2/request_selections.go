package apiv2

import (
	"context"
	"net/http"

	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
)

// A selection has the same stable ID as its independently governed request.
// Never resolve a selection mutation by title or by the first active request.
type selectionService interface {
	FollowSelection(context.Context, mediarequests.Viewer, string) error
	UnfollowSelection(context.Context, mediarequests.Viewer, string) error
	CancelSelection(context.Context, mediarequests.Viewer, string, string) (*mediarequests.Request, error)
}

func registerRequestSelections(reg *Registry, svc selectionService) {
	viewerFor := func(ctx context.Context) (mediarequests.Viewer, *Problem) {
		if scopedAPIKey(ctx) {
			return mediarequests.Viewer{}, NewProblem(TypePermissionDenied, "Request selections require an unscoped account.")
		}
		if svc == nil {
			return mediarequests.Viewer{}, unavailable("request selections")
		}
		return lifecycleViewer(ctx)
	}
	operation := func(method, path, id, summary string) Operation {
		op := humaOp(method, Prefix+"/requests/selections/{id}/"+path, id, requestsTag, summary)
		op.Errors = []int{http.StatusNotFound, http.StatusConflict}
		return Operation{Operation: op, Origins: grantedRefusedRequestChoice, Class: ClassProfileScoped, DemoRestricted: true, ServiceBacked: true, RetrySafety: RetrySafetyNonRetryable}
	}
	for _, follow := range []bool{true, false} {
		op := operation(http.MethodPut, "follow", "followRequestSelection", "Follow this selection for the current profile.")
		if !follow {
			op = operation(http.MethodDelete, "follow", "unfollowRequestSelection", "Stop following this selection for the current profile.")
		}
		op.DefaultStatus = http.StatusNoContent
		op.RetrySafety = RetrySafetyNaturalIdempotent
		Register(reg, op, func(ctx context.Context, in *MediaRequestGetInput) (*struct{}, error) {
			v, p := viewerFor(ctx)
			if p != nil {
				return nil, p
			}
			update := svc.FollowSelection
			if !follow {
				update = svc.UnfollowSelection
			}
			if err := update(ctx, v, string(in.ID)); err != nil {
				return nil, requestProblem(err)
			}
			return nil, nil
		})
	}
	Register(reg, operation(http.MethodPost, "cancel", "cancelRequestSelection", "Cancel the current profile’s unsent selection without withdrawing other versions."), func(ctx context.Context, in *RequestCancelInput) (*MediaRequestOutput, error) {
		v, p := viewerFor(ctx)
		if p != nil {
			return nil, p
		}
		result, err := svc.CancelSelection(ctx, v, string(in.ID), in.Body.Reason)
		if err != nil {
			return nil, requestProblem(err)
		}
		return &MediaRequestOutput{Body: mediaRequestOf(ctx, result, v)}, nil
	})
}
