package apiv2

import (
	"context"
	"strconv"

	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
)

type queuedRequestCloser interface {
	CloseQueued(context.Context, mediarequests.Viewer, string, int64, int) (*mediarequests.Request, error)
}

type AdminCloseQueuedInput struct {
	MediaRequestGetInput
	Body struct {
		Scope    string `json:"scope" enum:"request,copy" doc:"Stop tracking all outstanding copies of the request or one specific copy."`
		Confirm  bool   `json:"confirm" doc:"Must be true. Closing leaves the provider and library untouched."`
		TargetID *ID    `json:"target_id,omitempty" pattern:"^[1-9][0-9]{0,18}$" doc:"Required only for a copy. Use the target ID from the admin queue."`
		Attempt  *int   `json:"attempt,omitempty" minimum:"0" doc:"Required only for a copy. Use its current attempt, or zero for a legacy target."`
	}
}

func (reg *Registry) closeAdminQueuedRequest(ctx context.Context, in *AdminCloseQueuedInput) (*MediaRequestOutput, error) {
	if scopedAPIKey(ctx) {
		return nil, NewProblem(TypePermissionDenied, "An unscoped administrator is required.")
	}
	s, ok := reg.deps.AdminRequests.(queuedRequestCloser)
	if !ok {
		return nil, unavailable("closing queued requests")
	}
	b := in.Body
	if !b.Confirm {
		return nil, NewProblem(TypeValidationFailed, "Confirm that Silo should stop tracking this request or copy.")
	}
	var target int64
	var attempt int
	switch b.Scope {
	case "request":
		if b.TargetID != nil || b.Attempt != nil {
			return nil, NewProblem(TypeValidationFailed, "A whole request cannot specify a target or attempt.")
		}
	case "copy":
		if b.TargetID == nil || b.Attempt == nil {
			return nil, NewProblem(TypeValidationFailed, "A copy requires its target ID and attempt.")
		}
		id, err := strconv.ParseInt(string(*b.TargetID), 10, 64)
		if err != nil || id <= 0 {
			return nil, NewProblem(TypeValidationFailed, "Invalid target ID.")
		}
		target, attempt = id, *b.Attempt
	default:
		return nil, NewProblem(TypeValidationFailed, "Choose a request or a copy.")
	}
	v := adminRequestViewer(ctx)
	r, err := s.CloseQueued(ctx, v, string(in.ID), target, attempt)
	if err != nil {
		return nil, requestProblem(err)
	}
	out := mediaRequestOf(ctx, r, v)
	reg.setRequestPosterURL(&out, r)
	return &MediaRequestOutput{Body: out}, nil
}
