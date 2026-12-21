package apiv2

import (
	"context"
	"strconv"

	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
)

type adminOrderRecovery interface {
	RecheckOrder(context.Context, mediarequests.Viewer, string, int64) (*mediarequests.Target, error)
	ConfirmOrderRejection(context.Context, mediarequests.Viewer, string, int64, int) (*mediarequests.Target, error)
}

type AdminOrderInput struct {
	MediaRequestGetInput
	TargetID ID `path:"target_id" pattern:"^[1-9][0-9]{0,18}$"`
}

type AdminOrderRejectionInput struct {
	AdminOrderInput
	Body struct {
		Attempt            int  `json:"attempt" minimum:"1" doc:"The exact uncertain attempt the administrator checked."`
		ConfirmNotAccepted bool `json:"confirm_not_accepted" doc:"Must be true. The administrator checked with the provider and confirmed the order was never accepted."`
	}
}

type AdminOrderResult struct {
	Body struct {
		Dispatch string `json:"dispatch" doc:"Submission state after this action. An uncertain result still needs confirmation."`
		Status   string `json:"status"`
		Attempt  int    `json:"attempt"`
	}
}

func orderResponse(t *mediarequests.Target, err error) (*AdminOrderResult, error) {
	if err != nil {
		return nil, requestProblem(err)
	}
	out := new(AdminOrderResult)
	out.Body.Dispatch = t.Dispatch
	out.Body.Status = string(t.Status)
	out.Body.Attempt = t.Attempt
	return out, nil
}

func (reg *Registry) adminOrder(ctx context.Context, in AdminOrderInput) (adminOrderRecovery, int64, *Problem) {
	if scopedAPIKey(ctx) {
		return nil, 0, NewProblem(TypePermissionDenied, "An unscoped administrator is required.")
	}
	s, ok := reg.deps.AdminRequests.(adminOrderRecovery)
	if !ok {
		return nil, 0, unavailable("request order recovery")
	}
	id, err := strconv.ParseInt(string(in.TargetID), 10, 64)
	if err != nil || id <= 0 {
		return nil, 0, NewProblem(TypeValidationFailed, "Invalid order ID.")
	}
	return s, id, nil
}

func (reg *Registry) recheckAdminOrder(ctx context.Context, in *AdminOrderInput) (*AdminOrderResult, error) {
	s, id, p := reg.adminOrder(ctx, *in)
	if p != nil {
		return nil, p
	}
	return orderResponse(s.RecheckOrder(ctx, adminRequestViewer(ctx), string(in.ID), id))
}

func (reg *Registry) confirmAdminOrderRejection(ctx context.Context, in *AdminOrderRejectionInput) (*AdminOrderResult, error) {
	s, id, p := reg.adminOrder(ctx, in.AdminOrderInput)
	if p != nil {
		return nil, p
	}
	if !in.Body.ConfirmNotAccepted {
		return nil, NewProblem(TypeValidationFailed, "First confirm that the provider did not accept this order.")
	}
	return orderResponse(s.ConfirmOrderRejection(ctx, adminRequestViewer(ctx), string(in.ID), id, in.Body.Attempt))
}
