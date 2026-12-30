package apiv2

import (
	"context"
	"net/http"
)

type fakeNotificationDiscordLinks struct{ calls, userID int }

func (f *fakeNotificationDiscordLinks) BeginNotificationDiscordLink(_ context.Context, userID int) (string, error) {
	f.calls++
	f.userID = userID
	return "https://discord.example.test/oauth2/authorize?state=synthetic", nil
}
func (*fakeNotificationDiscordLinks) NotificationDiscordLinkAvailable(context.Context) bool {
	return false
}
func (*fakeNotificationDiscordLinks) HandleNotificationDiscordCallback(w http.ResponseWriter, r *http.Request) {
	panic("unused")
}

func notificationDiscordLinkFixtureCases() []fixtureCase {
	return []fixtureCase{{name: "notification_discord_link_init", operationID: beginNotificationDiscordLinkOperation, method: "POST", path: Prefix + "/notifications/discord/link/init", headers: with(bearer(memberToken), "X-Profile-Id", "p-primary"), status: 200, schema: "#/components/schemas/NotificationDiscordLink", assertHeaders: []string{"Content-Type", "Cache-Control"}, scenario: "A synthetic account-bound Discord consent URL is returned without contacting the provider."}}
}
