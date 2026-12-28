package plugins

import (
	"errors"
	"testing"
)

// Applying a recorded update refuses a version that isn't newer than the
// installed one with ErrNoUpdateAvailable, before any download or stop, so a
// stale offer never downgrades the plugin (#4518).
func TestUpdateToAvailableVersionRefusesAnOfferNotNewerThanInstalled(t *testing.T) {
	repositoryID := 1
	for _, tc := range []struct {
		name      string
		available *string
	}{
		{name: "older", available: new("1.1.0")},
		{name: "same", available: new("2.0.0")},
		{name: "cleared meanwhile", available: new("")},
		{name: "none", available: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events := []string{}
			store := newFakeServiceInstallationStore(&Installation{
				ID: 7, PluginID: "test.plugin", Version: "2.0.0", InstallPath: t.TempDir() + "/plugin", Enabled: true,
				AvailableVersion: tc.available, RepositoryID: &repositoryID,
			})
			store.events = &events
			service := &Service{installations: store, host: &fakeServiceHost{events: &events}}

			_, err := service.UpdateToAvailableVersion(t.Context(), 7)
			if !errors.Is(err, ErrNoUpdateAvailable) {
				t.Fatalf("UpdateToAvailableVersion() = %v, want ErrNoUpdateAvailable", err)
			}
			if len(events) != 0 {
				t.Fatalf("events = %v, want none", events)
			}
		})
	}
}
