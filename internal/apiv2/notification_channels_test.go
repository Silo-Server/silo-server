package apiv2

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/notifications"
)

type fakeNotificationChannels struct {
	user          int
	profile, mode string
	writes        int
	err           error
}

func (f *fakeNotificationChannels) EmailPreferences(_ context.Context, user int, profile string) (notifications.EmailPreferencesState, error) {
	f.user, f.profile = user, profile
	return notifications.EmailPreferencesState{Mode: "off", CustomEmail: "verified@example.test", PendingEmail: "", IsChild: true}, nil
}
func (f *fakeNotificationChannels) SetEmailMode(_ context.Context, user int, profile, mode string) error {
	f.user, f.profile, f.mode = user, profile, mode
	f.writes++
	return f.err
}
func (f *fakeNotificationChannels) DiscordPrefsFor(_ context.Context, user int) (notifications.DiscordPrefs, error) {
	f.user = user
	return notifications.DiscordPrefs{UserID: user, DiscordUserID: "opaque-secret-id", DiscordUsername: "Example", Mode: "off"}, nil
}
func (f *fakeNotificationChannels) SetDiscordMode(_ context.Context, user int, mode string) error {
	f.user, f.mode = user, mode
	f.writes++
	return f.err
}

func notificationChannelFixtureCases() []fixtureCase {
	cases := []fixtureCase{
		{name: "notification_email_preferences", operationID: "getNotificationEmailPreferences", method: "GET", path: Prefix + "/notifications/email-preferences", headers: profileOwner(), status: 200, schema: "#/components/schemas/NotificationEmailPreferences", scenario: "A child profile cannot edit its notification email address."},
		{name: "notification_email_mode", operationID: "updateNotificationEmailPreferences", method: "PUT", path: Prefix + "/notifications/email-preferences", body: `{"mode":"off"}`, headers: profileOwner(), status: 200, schema: "#/components/schemas/NotificationEmailPreferences", scenario: "The existing delivery mode setter is invoked once."},
		{name: "notification_discord_preferences", operationID: "getNotificationDiscordPreferences", method: "GET", path: Prefix + "/notifications/discord-preferences", headers: bearer(memberToken), status: 200, schema: "#/components/schemas/NotificationDiscordPreferences", scenario: "Discord preferences belong to the login account without requiring a selected profile."},
		{name: "notification_discord_mode", operationID: "updateNotificationDiscordPreferences", method: "PUT", path: Prefix + "/notifications/discord-preferences", body: `{"mode":"off"}`, headers: with(bearer(memberToken), "X-Profile-Id", "p-primary"), status: 200, schema: "#/components/schemas/NotificationDiscordPreferences", scenario: "A household manager mode mutation reports account state without leaking the linked identity token."},
	}
	for i := range cases {
		cases[i].assertHeaders = []string{"Content-Type", "Cache-Control"}
	}
	return cases
}

func (f *fakeNotificationChannels) UnlinkDiscord(_ context.Context, user int) error { panic("unused") }
func (f *fakeNotificationChannels) ClearEmailAddress(_ context.Context, user int, profile string) error {
	panic("unused")
}
