package apiv2

import (
	"context"
	"encoding/json"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
)

type fakeAdminSections struct {
	view                    handlers.AdminSection
	revision, scopeRevision int64
	caps                    handlers.AdminSectionCapabilitiesView
	reads                   int
	deleted                 bool
}

func newFakeAdminSections() *fakeAdminSections {
	stamp := fixedTime().Format("2006-01-02T15:04:05Z07:00")
	return &fakeAdminSections{revision: 1, scopeRevision: 1, caps: handlers.AdminSectionCapabilitiesView{ResetProfiles: true, Preview: true}, view: handlers.AdminSection{ID: "s1", Scope: scopeHome, Position: 0, SectionType: "recently_added", Title: "Original", ItemLimit: 20, Config: json.RawMessage(`{}`), Enabled: false, CreatedAt: stamp, UpdatedAt: stamp}}
}
func (f *fakeAdminSections) ListAdminSections(context.Context, string, *int) ([]handlers.AdminSection, error) {
	panic("unused")
}
func (f *fakeAdminSections) GetAdminSection(_ context.Context, id string) (handlers.AdminSection, int64, error) {
	f.reads++
	return f.view, f.revision, nil
}
func (f *fakeAdminSections) AdminSectionOrder(_ context.Context, scope string, library *int) (handlers.AdminSectionOrderView, error) {
	ids := []string{}
	if !f.deleted {
		ids = append(ids, f.view.ID)
	}
	return handlers.AdminSectionOrderView{Scope: scope, LibraryID: library, OrderedIDs: ids, Revision: f.scopeRevision}, nil
}
func (f *fakeAdminSections) CreateAdminSection(_ context.Context, in handlers.AdminSectionCreate) (handlers.AdminSection, error) {
	panic("unused")
}
func (f *fakeAdminSections) UpdateAdminSection(_ context.Context, _ string, in handlers.AdminSectionUpdate) (handlers.AdminSection, error) {
	panic("unused")
}
func (f *fakeAdminSections) DeleteAdminSection(context.Context, string) error { panic("unused") }
func (f *fakeAdminSections) ReorderAdminSections(context.Context, string, *int, []string) error {
	panic("unused")
}
func (f *fakeAdminSections) RestoreAdminSections(context.Context, handlers.AdminSectionRestore) ([]handlers.AdminSection, error) {
	panic("unused")
}
func (f *fakeAdminSections) BulkCreateAdminSections(_ context.Context, req handlers.AdminSectionBulkCreate) (handlers.AdminSectionBulkResult, error) {
	panic("unused")
}
func (f *fakeAdminSections) PreviewAdminSection(_ context.Context, req handlers.AdminSectionPreviewRequest) (handlers.AdminSectionPreviewResult, error) {
	panic("unused")
}
func (f *fakeAdminSections) AdminSectionCapabilities(context.Context) handlers.AdminSectionCapabilitiesView {
	return f.caps
}
