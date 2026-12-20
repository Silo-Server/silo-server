package apiv2

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
)

type personalCollectionItemsPatcher interface {
	PatchPersonalCollectionItemsWithAccess(context.Context, int, string, string, []string, []string, catalogpkg.AccessFilter) error
}

// PersonalCollectionItemsPatchBody is the patchCollectionItems body.
type PersonalCollectionItemsPatchBody struct {
	Add    []ID `json:"add,omitempty" maxItems:"500" doc:"Catalog item ids to add after existing members; add and remove combined hold at most 500 unique ids"`
	Remove []ID `json:"remove,omitempty" maxItems:"500" doc:"Catalog item ids to remove; absent or inaccessible ids succeed without changing anything"`
}

// PersonalCollectionItemsPatchInput is the patchCollectionItems request.
type PersonalCollectionItemsPatchInput struct {
	ID   ID `path:"id" example:"01J9Z8C3W4R5T6Y7U8I9O0P1Q4"`
	Body PersonalCollectionItemsPatchBody
}

func registerPersonalCollectionBatch(reg *Registry) {
	op := func(method, path, id, summary string) Operation {
		o := Operation{
			Operation:     humaOp(method, Prefix+path, id, "collections", summary),
			Class:         ClassProfileScoped,
			ServiceBacked: true,
			RetrySafety:   RetrySafetyNaturalIdempotent,
		}
		o.DefaultStatus = http.StatusNoContent
		return o
	}
	Register(reg, withOrigins(
		declareConflict(op(http.MethodPatch, "/collections/{id}/items", "patchCollectionItems",
			"Atomically add and remove items on the creator's manual personal collection."), collectionNotManualDescription),
		grantedCollectionWrite,
	), reg.patchPersonalCollectionItems)
}

func validateStringIDDelta(addIDs, removeIDs []ID, maxCombined int, addField, removeField string) (add, remove []string, prob *Problem) {
	total := len(addIDs) + len(removeIDs)
	if total == 0 || total > maxCombined {
		return nil, nil, NewProblem(TypeValidationFailed,
			"Expected between 1 and "+strconv.Itoa(maxCombined)+" combined item ids.").
			WithErrors(ProblemError{Location: locationBody, Code: codeInvalid, Detail: "Combined count out of bounds."})
	}
	addSeen := make(map[string]bool, len(addIDs))
	add = make([]string, 0, len(addIDs))
	for i, raw := range addIDs {
		id := strings.TrimSpace(string(raw))
		if id == "" || addSeen[id] {
			return nil, nil, validationProblem(locationBody+"."+addField+"["+strconv.Itoa(i)+"]", codeInvalid, "expected a unique nonblank item id")
		}
		addSeen[id] = true
		add = append(add, id)
	}
	removeSeen := make(map[string]bool, len(removeIDs))
	remove = make([]string, 0, len(removeIDs))
	for i, raw := range removeIDs {
		id := strings.TrimSpace(string(raw))
		if id == "" || removeSeen[id] {
			return nil, nil, validationProblem(locationBody+"."+removeField+"["+strconv.Itoa(i)+"]", codeInvalid, "expected a unique nonblank item id")
		}
		if addSeen[id] {
			return nil, nil, validationProblem(locationBody+"."+removeField+"["+strconv.Itoa(i)+"]", codeInvalid, "cannot both add and remove the same item id")
		}
		removeSeen[id] = true
		remove = append(remove, id)
	}
	return add, remove, nil
}

func (reg *Registry) patchPersonalCollectionItems(ctx context.Context, in *PersonalCollectionItemsPatchInput) (*struct{}, error) {
	patcher, ok := reg.deps.PersonalCollections.(personalCollectionItemsPatcher)
	if !ok {
		return nil, unavailable("collections")
	}
	addIDs, removeIDs, p := validateStringIDDelta(in.Body.Add, in.Body.Remove, handlers.PersonalCollectionMaxPatchItems, "add", "remove")
	if p != nil {
		return nil, p
	}
	o := requestCollectionOwner(ctx)
	access := handlers.AccessFilterFromContext(ctx, "")
	if err := patcher.PatchPersonalCollectionItemsWithAccess(ctx, o.userID, o.profileID, string(in.ID), addIDs, removeIDs, access); err != nil {
		return nil, collectionProblem(err)
	}
	return nil, nil
}
