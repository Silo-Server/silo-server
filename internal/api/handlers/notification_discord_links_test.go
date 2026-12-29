package handlers

import (
	"context"
	"testing"

	"github.com/Silo-Server/silo-server/internal/notifications"
)

type discordSettingsMap map[string]string

func (m discordSettingsMap) Get(_ context.Context, key string) (string, error) { return m[key], nil }

// discordLinkTestSystem is the real System without the database write that
// records a started link.
type discordLinkTestSystem struct{ *notifications.System }

func (discordLinkTestSystem) BeginDiscordLink(context.Context, string, int) error { return nil }

// The capability a client reads must agree with what beginLink accepts, and an
// account that is already linked must keep its controls while messages can
// still reach it.
func TestDiscordCapabilityMatchesLinkingAndManagement(t *testing.T) {
	const publicURL = "https://silo.example.test"
	for _, tc := range []struct {
		name      string
		unset     string
		publicURL string
		available bool
		link      bool
		manage    bool
	}{
		{name: "complete", publicURL: publicURL, available: true, link: true, manage: true},
		{name: "no public URL", available: true, manage: true},
		{name: "no client secret", unset: notifications.SettingDiscordClientSecret, publicURL: publicURL, manage: true},
		{name: "no bot token", unset: notifications.SettingDiscordBotToken, publicURL: publicURL, manage: true},
		{name: "switched off", unset: notifications.SettingDiscordEnabled, publicURL: publicURL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings := discordSettingsMap{
				notifications.SettingDiscordEnabled:      "true",
				notifications.SettingDiscordClientID:     "client",
				notifications.SettingDiscordClientSecret: "secret",
				notifications.SettingDiscordBotToken:     "token",
			}
			delete(settings, tc.unset)
			system := &notifications.System{
				Settings:     notifications.NewSettings(settings),
				DiscordPrefs: notifications.NewDiscordPrefsRepository(nil),
			}
			got := NewNotificationsHandler(system, nil).NotificationCapabilities(t.Context()).Discord
			if got.Available != tc.available || got.ManageAvailable != tc.manage || (len(got.Modes) > 0) != tc.manage {
				t.Fatalf("capability = %+v, want available %v, manage %v", got, tc.available, tc.manage)
			}

			// The public URL applies live, so start from the opposite state.
			links := NewDiscordLinkHandler(discordLinkTestSystem{system}, system.Settings, "")
			if tc.publicURL == "" {
				links.SetPublicURL(publicURL)
			}
			links.SetPublicURL(tc.publicURL)
			_, err := links.BeginNotificationDiscordLink(t.Context(), 1)
			if ready := links.NotificationDiscordLinkAvailable(t.Context()); ready != tc.link || (err == nil) != tc.link {
				t.Fatalf("link available = %v, begin error = %v, want %v", ready, err, tc.link)
			}
		})
	}
}
