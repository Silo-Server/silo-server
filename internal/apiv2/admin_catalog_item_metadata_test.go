package apiv2

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/Silo-Server/silo-server/internal/adminjob"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	catalogsvc "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/models"
)

type fakeAdminItemMetadata struct {
	calls, userID, libraryID int
	id                       string
	mode                     adminjob.ItemRefreshMode
	update                   handlers.UpdateItemMetadataRequest
	clear                    []string
	// resolveErr fails the refresh's resolve; queued counts queued jobs.
	resolveErr error
	queued     int
}

func (f *fakeAdminItemMetadata) ResolveItemMetadataRefresh(_ context.Context, id string, libraryID int, mode adminjob.ItemRefreshMode) (*adminjob.ItemRefreshRequest, error) {
	f.calls++
	f.id, f.libraryID, f.mode = id, libraryID, mode
	if f.resolveErr != nil {
		return nil, f.resolveErr
	}
	return &adminjob.ItemRefreshRequest{RequestedContentID: id, Mode: mode}, nil
}

func (f *fakeAdminItemMetadata) QueueItemMetadataRefresh(_ context.Context, _ *adminjob.ItemRefreshRequest, userID int) (*models.AdminJob, error) {
	f.queued++
	f.userID = userID
	return &models.AdminJob{ID: "item-refresh-1", JobType: adminjob.JobTypeItemRefresh, Status: adminjob.StatusQueued, CreatedByUserID: userID, RequestedAt: fixedTime()}, nil
}
func (f *fakeAdminItemMetadata) UpdateCatalogItemMetadata(_ context.Context, id string, req handlers.UpdateItemMetadataRequest, cleared []string) (*catalogsvc.ItemDetail, error) {
	f.calls++
	f.id, f.update, f.clear = id, req, cleared
	return &catalogsvc.ItemDetail{ContentID: id, Title: "Updated", Type: "movie"}, nil
}

func (f *fakeAdminItemMetadata) PatchAdminItemsCustomTags(_ context.Context, itemIDs, add, remove []string) (handlers.AdminCustomTagsBatchResult, error) {
	f.calls++
	for _, id := range itemIDs {
		if id == "movie:missing" {
			return handlers.AdminCustomTagsBatchResult{}, &handlers.APIError{Status: http.StatusNotFound, Code: "not_found", Message: "Item not found"}
		}
		if id == "ebook:dune" {
			return handlers.AdminCustomTagsBatchResult{}, &handlers.APIError{Status: http.StatusUnprocessableEntity, Code: "validation_failed", Field: "custom_tags", Message: "Only movies and series have custom tags"}
		}
	}
	return handlers.AdminCustomTagsBatchResult{Updated: len(itemIDs), Unchanged: 0}, nil
}
func adminCatalogItemMetadataFixtureCases() []fixtureCase {
	return []fixtureCase{
		{name: "admin_item_refresh_queued", operationID: "refreshAdminItemMetadata", method: "POST", path: Prefix + "/admin/items/item-1/refresh-metadata", body: `{"mode":"complete"}`, headers: bearer(memberToken), status: 202, schema: "#/components/schemas/AdminTaskJob", assertHeaders: []string{"Content-Type", "Location", "Retry-After"}, scenario: "A delegated curator receives a persisted refresh job without administrator-only payloads."},
		{name: "admin_item_metadata_updated", operationID: "updateAdminItemMetadata", method: "PATCH", path: Prefix + "/admin/items/item-1/metadata", body: `{"title":"Updated"}`, headers: bearer(memberToken), status: 200, schema: "#/components/schemas/CatalogItemDetail", assertHeaders: []string{"Content-Type"}, scenario: "Successful curation returns canonical catalog detail after persistence."},
	}
}

// A reset of one season or episode of a series with its own episode order
// answers 422 reordered_series and queues nothing, instead of a job that fails.
func TestRefreshAdminItemMetadataRefusesReorderedChildReset(t *testing.T) {
	deps := fixtureDeps()
	items := &fakeAdminItemMetadata{resolveErr: fmt.Errorf("resolve: %w", metadata.ErrResetReorderedChild)}
	deps.AdminItemMetadata = items
	h := newTestHandler(t, deps)
	rec := do(t, h, http.MethodPost, Prefix+"/admin/items/item-1/refresh-metadata", `{"mode":"reset"}`, bearer(memberToken))
	p := requireProblem(t, rec, TypeValidationFailed)
	if len(p.Errors) != 1 || p.Errors[0].Location != "body.mode" || p.Errors[0].Code != "reordered_series" {
		t.Fatalf("errors = %+v, want one reordered_series error at body.mode", p.Errors)
	}
	if items.queued != 0 {
		t.Fatalf("a refused reset queued %d jobs", items.queued)
	}
}

func TestCompleteRefreshLibraryScope(t *testing.T) {
	deps := fixtureDeps()
	items := &fakeAdminItemMetadata{}
	deps.AdminItemMetadata = items
	h := newTestHandler(t, deps)
	path := Prefix + "/admin/items/item-1/refresh-metadata"
	rec := do(t, h, http.MethodPost, path, `{"mode":"complete","library_id":"17"}`, bearer(memberToken))
	if rec.Code != http.StatusAccepted || items.libraryID != 17 || items.mode != adminjob.ItemRefreshModeComplete {
		t.Fatalf("complete refresh: status %d, library %d, mode %q", rec.Code, items.libraryID, items.mode)
	}
	rec = do(t, h, http.MethodPost, path, `{"mode":"complete","library_id":"0"}`, bearer(memberToken))
	requireProblem(t, rec, TypeValidationFailed)
	if items.queued != 1 {
		t.Fatalf("invalid library queued a refresh")
	}
}
