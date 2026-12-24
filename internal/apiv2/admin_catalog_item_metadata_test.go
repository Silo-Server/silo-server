package apiv2

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/adminjob"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	catalogsvc "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

type fakeAdminItemMetadata struct {
	calls, userID, libraryID int
	id                       string
	mode                     adminjob.ItemRefreshMode
	update                   handlers.UpdateItemMetadataRequest
	clear                    []string
	queued                   int
}

func (f *fakeAdminItemMetadata) ResolveItemMetadataRefresh(_ context.Context, id string, libraryID int, mode adminjob.ItemRefreshMode) (*adminjob.ItemRefreshRequest, error) {
	f.calls++
	f.id, f.libraryID, f.mode = id, libraryID, mode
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
	panic("unused")
}
func adminCatalogItemMetadataFixtureCases() []fixtureCase {
	return []fixtureCase{
		{name: "admin_item_refresh_queued", operationID: "refreshAdminItemMetadata", method: "POST", path: Prefix + "/admin/items/item-1/refresh-metadata", body: `{"mode":"complete"}`, headers: bearer(memberToken), status: 202, schema: "#/components/schemas/AdminTaskJob", assertHeaders: []string{"Content-Type", "Location", "Retry-After"}, scenario: "A delegated curator receives a persisted refresh job without administrator-only payloads."},
		{name: "admin_item_metadata_updated", operationID: "updateAdminItemMetadata", method: "PATCH", path: Prefix + "/admin/items/item-1/metadata", body: `{"title":"Updated"}`, headers: bearer(memberToken), status: 200, schema: "#/components/schemas/CatalogItemDetail", assertHeaders: []string{"Content-Type"}, scenario: "Successful curation returns canonical catalog detail after persistence."},
	}
}
