package apiv2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	catalogsvc "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/httpetag"
)

const adminCollectionReplaceMaxBodyBytes = 4 << 20

// AdminCollectionBatchService is the optional manual-membership bulk seam on
// AdminCollections.
type AdminCollectionBatchService interface {
	ReplaceAdminCollectionItems(context.Context, string, []handlers.AdminCollectionItemRef) (handlers.AdminCollectionItemsSyncResult, error)
	PatchAdminCollectionItems(context.Context, string, []handlers.AdminCollectionItemRef, []handlers.AdminCollectionItemRef) (handlers.AdminCollectionItemsSyncResult, error)
}

// AdminCollectionItemsReplaceBody replaces every manual membership on a
// collection in requested order.
type AdminCollectionItemsReplaceBody struct {
	Items []AdminOverlayItemRef `json:"items" required:"true" maxItems:"5000" doc:"Complete ordered set of manual items; pass an empty array to clear the collection"`
}

// AdminCollectionItemsReplaceInput is the replaceAdminCollectionItems request.
type AdminCollectionItemsReplaceInput struct {
	ID          ID     `path:"id"`
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        AdminCollectionItemsReplaceBody
	RawBody     []byte
}

// AdminCollectionItemsPatchBody incrementally adds and removes manual items.
type AdminCollectionItemsPatchBody struct {
	Add    []AdminOverlayItemRef `json:"add,omitempty" maxItems:"1000" doc:"Items to add; add and remove together hold at most 1,000 entries"`
	Remove []AdminOverlayItemRef `json:"remove,omitempty" maxItems:"1000" doc:"Items to remove; add and remove together hold at most 1,000 entries"`
}

// AdminCollectionItemsPatchInput is the patchAdminCollectionItems request.
type AdminCollectionItemsPatchInput struct {
	ID   ID `path:"id"`
	Body AdminCollectionItemsPatchBody
}

// AdminCollectionItemsReplaceOutput returns the updated items-order validator
// alongside sync counts.
type AdminCollectionItemsReplaceOutput struct {
	ETag string `header:"ETag"`
	Body AdminOverlayItemsSyncResult
}

// AdminCollectionItemsPatchOutput returns sync counts for an incremental patch.
type AdminCollectionItemsPatchOutput struct {
	Body AdminOverlayItemsSyncResult
}

func (reg *Registry) adminCollectionBatch() (AdminCollectionBatchService, *Problem) {
	s, ok := reg.deps.AdminCollections.(AdminCollectionBatchService)
	if !ok {
		return nil, unavailable("admin collections")
	}
	return s, nil
}

func registerAdminCollectionBatch(reg *Registry) {
	replaceOp := manualMembershipOperation(
		http.MethodPut,
		"/admin/collections/{id}/items",
		"replaceAdminCollectionItems",
		"Replace a manual collection's complete membership in order using the items-order validator from getAdminCollectionItemsOrder (or If-Match: *).",
		true,
	)
	replaceOp.RetrySafety = RetrySafetyNaturalIdempotent
	replaceOp.MaxBodyBytes = adminCollectionReplaceMaxBodyBytes
	Register(reg, replaceOp, reg.replaceAdminCollectionItems)

	patchOp := manualMembershipOperation(
		http.MethodPatch,
		"/admin/collections/{id}/items",
		"patchAdminCollectionItems",
		"Incrementally add and remove manual collection items in one transaction.",
		false,
	)
	patchOp.RetrySafety = RetrySafetyNaturalIdempotent
	Register(reg, patchOp, reg.patchAdminCollectionItems)
}

func adminCollectionRefsFromWire(in []AdminOverlayItemRef) []handlers.AdminCollectionItemRef {
	out := make([]handlers.AdminCollectionItemRef, len(in))
	for i, r := range in {
		out[i] = handlers.AdminCollectionItemRef{
			ContentID: r.ContentID,
			ImdbID:    r.ImdbID,
			TvdbID:    r.TvdbID,
			TmdbID:    r.TmdbID,
			MediaType: r.MediaType,
		}
	}
	return out
}

func adminCollectionSyncResultOf(res handlers.AdminCollectionItemsSyncResult) AdminOverlayItemsSyncResult {
	sample := make([]AdminOverlayUnmatchedItem, 0, len(res.UnmatchedSample))
	for _, u := range res.UnmatchedSample {
		sample = append(sample, AdminOverlayUnmatchedItem{Index: u.Index, Reason: u.Reason, Ref: u.Ref})
	}
	return AdminOverlayItemsSyncResult{
		ItemCount:       res.ItemCount,
		Matched:         res.Matched,
		Unmatched:       res.Unmatched,
		Removed:         res.Removed,
		UnmatchedSample: sample,
	}
}

func adminCollectionBatchError(err error) *Problem {
	if valErr, ok := errors.AsType[*handlers.AdminCollectionBatchError](err); ok {
		return NewProblem(TypeValidationFailed, valErr.Detail).WithErrors(ProblemError{
			Location: valErr.Location,
			Code:     valErr.Code,
			Detail:   valErr.Detail,
		})
	}
	return adminCollectionError(err)
}

func hasNonNullJSONArrayField(raw []byte, field string) bool {
	if len(raw) == 0 {
		return false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return false
	}
	val, ok := obj[field]
	if !ok {
		return false
	}
	trimmed := bytes.TrimSpace(val)
	return len(trimmed) > 0 && trimmed[0] == '['
}

func (reg *Registry) replaceAdminCollectionItems(ctx context.Context, in *AdminCollectionItemsReplaceInput) (*AdminCollectionItemsReplaceOutput, error) {
	svc, p := reg.adminCollectionBatch()
	if p != nil {
		return nil, p
	}
	if !hasNonNullJSONArrayField(in.RawBody, "items") {
		return nil, NewProblem(TypeValidationFailed, "items must be a non-null array; pass an empty array to clear the collection.").WithErrors(ProblemError{
			Location: locationBody + ".items",
			Code:     codeInvalid,
			Detail:   "items must be a non-null array",
		})
	}
	if reg.deps.AdminCollections == nil {
		return nil, unavailable("admin collections")
	}
	v, err := reg.deps.AdminCollections.AdminCollectionItemsOrder(ctx, string(in.ID))
	if err != nil {
		return nil, adminCollectionError(err)
	}
	guarded, p := applyAdminCollectionGuard(ctx, "items-order", string(in.ID), v.Revision, in.IfMatch, in.IfNoneMatch)
	if p != nil {
		return nil, p
	}
	res, err := svc.ReplaceAdminCollectionItems(guarded, string(in.ID), adminCollectionRefsFromWire(in.Body.Items))
	if errors.Is(err, catalogsvc.ErrLibraryCollectionRevisionMismatch) {
		now, readErr := reg.getAdminCollectionItemsOrder(ctx, &AdminCollectionIDInput{ID: in.ID})
		if readErr != nil {
			return nil, readErr
		}
		tag, _ := httpetag.Parse(now.ETag)
		return nil, StaleVersionProblem(tag)
	}
	if err != nil {
		return nil, adminCollectionBatchError(err)
	}
	after, err := reg.deps.AdminCollections.AdminCollectionItemsOrder(ctx, string(in.ID))
	if err != nil {
		return nil, adminCollectionError(err)
	}
	return &AdminCollectionItemsReplaceOutput{
		ETag: adminCollectionTag(ctx, "items-order", string(in.ID), after.Revision).String(),
		Body: adminCollectionSyncResultOf(res),
	}, nil
}

func (reg *Registry) patchAdminCollectionItems(ctx context.Context, in *AdminCollectionItemsPatchInput) (*AdminCollectionItemsPatchOutput, error) {
	svc, p := reg.adminCollectionBatch()
	if p != nil {
		return nil, p
	}
	res, err := svc.PatchAdminCollectionItems(ctx, string(in.ID), adminCollectionRefsFromWire(in.Body.Add), adminCollectionRefsFromWire(in.Body.Remove))
	if err != nil {
		return nil, adminCollectionBatchError(err)
	}
	return &AdminCollectionItemsPatchOutput{Body: adminCollectionSyncResultOf(res)}, nil
}
