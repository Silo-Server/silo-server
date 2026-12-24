package apiv2

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/collections/templates"
	"github.com/Silo-Server/silo-server/internal/models"
)

type fakeAdminCollections struct {
	listReads, sectionReads, countReads int
	countedIDs                          []string
	AdminCollectionService
	AdminCollectionExtrasService
	view         handlers.AdminCollection
	revision     int64
	reads        int
	job          *models.AdminJob
	bundles      []templates.BundleWithTemplates
	featureReads int
	listed       []handlers.AdminCollection
	sections     []handlers.AdminCollectionSection
	rowCounts    map[string]handlers.AdminCollectionRowCount
}

func newFakeAdminCollections() *fakeAdminCollections {
	return &fakeAdminCollections{revision: 1, view: handlers.AdminCollection{ID: "c1", LibraryID: 1, LibraryIDs: []int{1}, Title: "Original", CollectionType: "manual", CreatedAt: fixedTime().Format("2006-01-02T15:04:05Z07:00"), UpdatedAt: fixedTime().Format("2006-01-02T15:04:05Z07:00")}}
}
func (f *fakeAdminCollections) GetAdminCollection(_ context.Context, id string) (handlers.AdminCollection, int64, error) {
	f.reads++
	return f.view, f.revision, nil
}
func (f *fakeAdminCollections) UpdateAdminCollection(_ context.Context, _ string, cmd handlers.AdminCollectionUpdate) (handlers.AdminCollection, error) {
	panic("unused")
}
func (f *fakeAdminCollections) DeleteAdminCollection(context.Context, string) error { panic("unused") }
func (f *fakeAdminCollections) CreateAdminCollection(context.Context, handlers.AdminCollectionCreate) (handlers.AdminCollection, error) {
	panic("unused")
}
func (f *fakeAdminCollections) ImportAdminMDBList(context.Context, handlers.AdminCollectionImportMDBList) (handlers.AdminCollectionImportResult, error) {
	panic("unused")
}
func (f *fakeAdminCollections) ApplyAdminCollectionTemplate(context.Context, string, handlers.AdminCollectionTemplateApply) (handlers.AdminCollectionTemplateResult, error) {
	panic("unused")
}
func (f *fakeAdminCollections) SyncAdminCollection(context.Context, string) (*models.LibraryCollectionSyncRun, error) {
	panic("unused")
}
func (f *fakeAdminCollections) QueueAdminCollectionTemplate(context.Context, string, handlers.AdminCollectionTemplateApply, int) (*models.AdminJob, error) {
	return f.job, nil
}
