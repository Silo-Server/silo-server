package apiv2

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
)

type fakeAdminSettingsInspection struct {
}

func (f *fakeAdminSettingsInspection) InspectAdminSettings(_ context.Context, effective bool) (map[string]string, error) {
	panic("unused")
}
func (f *fakeAdminSettingsInspection) InspectAdminSensitiveSettings(context.Context) (handlers.AdminSensitiveSettingsStatus, error) {
	panic("unused")
}
func (f *fakeAdminSettingsInspection) InspectAdminPublicURL(context.Context, *string) (handlers.AdminPublicURLStatus, error) {
	panic("unused")
}
