package notifications

import (
	"testing"
	"time"
)

// The address the server started with must not outlive the setting: clearing
// it stops links once the settings cache expires, without a restart.
func TestEmailLinkBaseFollowsAClearedPublicURL(t *testing.T) {
	const address = "https://silo.example.test"
	store := mapSettingReader{"server.public_url": address}
	now := time.Now()
	settings := NewSettings(store)
	settings.now = func() time.Time { return now }
	system := &System{Settings: settings}
	if got := system.emailLinkBase(t.Context()); got != address {
		t.Fatalf("link base = %q, want %q", got, address)
	}
	store["server.public_url"] = ""
	now = now.Add(settingsCacheTTL)
	if got := system.emailLinkBase(t.Context()); got != "" {
		t.Fatalf("link base = %q after clearing the address", got)
	}
}
