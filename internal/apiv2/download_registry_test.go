package apiv2

import (
	"context"
	"time"

	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/downloads"
)

type fakeDownloadRegistry struct {
	page                downloads.RegistryPage
	user                int
	profile, device, id string
	event               downloads.StatusEvent
	after               *downloads.RegistryPosition
	limit               int
	err                 error
}

func (f *fakeDownloadRegistry) Capability(context.Context, int) (downloads.Capability, error) {
	return downloads.Capability{
		Enabled: true, DownloadAllowed: true, TranscodeEnabled: true, TranscodeUserAllowed: true,
		QualityPresets: []string{"original", "10mbps", "2mbps"},
		QualityOptions: []downloads.QualityOption{
			{Preset: "original"},
			{Preset: "10mbps", BitrateKbps: 10_000, MaxHeight: 1080},
			{Preset: "2mbps", BitrateKbps: 2_000, MaxHeight: 720},
		},
	}, f.err
}
func (f *fakeDownloadRegistry) ListPage(_ context.Context, user int, profile, device string, after *downloads.RegistryPosition, limit int, _ catalogpkg.AccessFilter) (downloads.RegistryPage, error) {
	f.user = user
	f.profile = profile
	f.device = device
	f.after = after
	f.limit = limit
	return f.page, f.err
}
func (f *fakeDownloadRegistry) ReportStatus(_ context.Context, user int, profile, device, id string, event downloads.StatusEvent) (*downloads.Download, error) {
	f.user = user
	f.profile = profile
	f.device = device
	f.id = id
	f.event = event
	if f.err != nil {
		return nil, f.err
	}
	return &downloads.Download{ID: id, UserID: user, ProfileID: profile, DeviceID: device, ContentID: "movie", MediaFileID: 42, Status: event.Status, Revision: event.Revision, StatusEventAt: &event.UpdatedAt, CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}, nil
}
func (f *fakeDownloadRegistry) Delete(_ context.Context, user int, profile, device, id string, _ catalogpkg.AccessFilter) error {
	f.user = user
	f.profile = profile
	f.device = device
	f.id = id
	return f.err
}
