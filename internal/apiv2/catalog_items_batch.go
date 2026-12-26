package apiv2

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
)

type catalogItemBatchService interface {
	ItemCardsBatch(context.Context, handlers.ItemViewer, []string) (handlers.CatalogItemsBatchResult, error)
}

// CatalogItemsBatchBody is the getCatalogItemsBatch request body.
type CatalogItemsBatchBody struct {
	IDs       []ID `json:"ids" required:"true" minItems:"1" maxItems:"100" doc:"Unique catalog item identifiers (movies, series, seasons, episodes, books, audiobooks, ebooks, manga) to fetch in request order"`
	LibraryID ID   `json:"library_id,omitempty" doc:"Presentation library when items exist in several libraries" example:"1"`
}

// CatalogItemsBatchInput is the getCatalogItemsBatch request.
type CatalogItemsBatchInput struct {
	ArtworkQuery
	Body CatalogItemsBatchBody
}

// CatalogItemsBatchResult is the getCatalogItemsBatch response envelope.
type CatalogItemsBatchResult struct {
	Items      []CatalogItem `json:"items" doc:"Accessible cards in request order; empty, never null"`
	MissingIDs []ID          `json:"missing_ids" doc:"Requested ids that do not exist or that the viewer cannot access, in request order; empty, never null"`
}

// CatalogItemsBatchOutput is the getCatalogItemsBatch response.
type CatalogItemsBatchOutput struct {
	Body CatalogItemsBatchResult
}

func registerCatalogItemsBatch(reg *Registry) {
	op := viewerOperation(humaOp(
		http.MethodPost,
		Prefix+"/catalog/items/batch",
		"getCatalogItemsBatch",
		"catalog",
		"Fetch up to 100 catalog cards by content identifier in request order, with viewer state and custom overlays.",
	))
	op.DefaultStatus = http.StatusOK
	op.RetrySafety = RetrySafetyNaturalIdempotent
	Register(reg, withOrigins(op, grantedCatalogRead), reg.getCatalogItemsBatch)
}

func validateUniqueIDList(raw []ID, maxItems int, field string) ([]string, *Problem) {
	if len(raw) == 0 || len(raw) > maxItems {
		return nil, NewProblem(TypeValidationFailed, "Expected between 1 and "+strconv.Itoa(maxItems)+" item ids.").
			WithErrors(ProblemError{Location: locationBody + "." + field, Code: codeInvalid, Detail: "Expected between 1 and " + strconv.Itoa(maxItems) + " item ids."})
	}
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for i, r := range raw {
		id := strings.TrimSpace(string(r))
		if id == "" || seen[id] {
			return nil, validationProblem(locationBody+"."+field+"["+strconv.Itoa(i)+"]", codeInvalid, "expected a unique nonblank item id")
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, nil
}

func (reg *Registry) getCatalogItemsBatch(ctx context.Context, in *CatalogItemsBatchInput) (*CatalogItemsBatchOutput, error) {
	svc, ok := reg.deps.CatalogItems.(catalogItemBatchService)
	if !ok {
		return nil, unavailable("catalog items")
	}
	ids, p := validateUniqueIDList(in.Body.IDs, handlers.CatalogItemsBatchMaxIDs, "ids")
	if p != nil {
		return nil, p
	}
	viewer, p := reg.itemViewer(ctx, in.Artwork(), in.Body.LibraryID, "")
	if p != nil {
		return nil, p
	}
	res, err := svc.ItemCardsBatch(ctx, viewer, ids)
	if err != nil {
		return nil, serviceProblem(err)
	}
	sel := reg.ratingSelection(ctx)
	cards := make([]CatalogItem, 0, len(res.Items))
	for _, entry := range res.Items {
		if entry.Detail == nil {
			continue
		}
		card := withShownRatings(catalogItemCardOf(entry.Detail), sel)
		if entry.Book != nil {
			card.Book, card.PositionSeconds, card.DurationSeconds = catalogItemBookOf(entry.Book), entry.Book.PositionSeconds, entry.Book.PositionOfSeconds
		}
		if card.UserState != nil {
			card.UserState.WatchedCount = entry.WatchedCount
			card.UserState.UnplayedCount = entry.UnplayedCount
		}
		cards = append(cards, card)
	}
	ptrs := make([]*CatalogItem, len(cards))
	for i := range cards {
		ptrs[i] = &cards[i]
	}
	reg.attachCustomOverlays(ctx, viewer.Access, ptrs...)
	missing := make([]ID, len(res.MissingIDs))
	for i, id := range res.MissingIDs {
		missing[i] = ID(id)
	}
	return &CatalogItemsBatchOutput{Body: CatalogItemsBatchResult{Items: cards, MissingIDs: missing}}, nil
}
