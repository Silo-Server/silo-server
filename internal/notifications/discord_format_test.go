package notifications

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/secret"
)

func TestResolveWebhookType(t *testing.T) {
	const discordURL, otherURL = "https://discord.com/api/webhooks/1/abc", "https://chat.example/api/webhooks/1/abc"
	for _, tc := range []struct{ name, url, explicit, want string }{
		{"detects Discord", discordURL, "", WebhookTypeDiscord},
		{"defaults to generic", otherURL, "", WebhookTypeGeneric},
		{"Discord format on another host", otherURL, WebhookTypeDiscord, WebhookTypeDiscord},
		{"generic to Discord", discordURL, WebhookTypeGeneric, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveWebhookType(tc.url, tc.explicit, ErrWebhookInvalid)
			if got != tc.want || (tc.want == "") != errors.Is(err, ErrWebhookInvalid) {
				t.Fatalf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

// A requester's linked Discord ID goes to Discord only, whichever channel is
// posted to first.
func TestRequestMentionStaysOnDiscordHosts(t *testing.T) {
	cipher, err := secret.New([]byte("01234567890123456789012345678901"))
	if err != nil {
		t.Fatal(err)
	}
	// Bookkeeping after each send fails fast against a closed port and is only
	// logged, so the test needs no database.
	pool, err := pgxpool.New(t.Context(), "postgres://127.0.0.1:1/none")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	settings := NewSettings(mapSettingReader{SettingServerChannelsEnabled: "true"})
	content := map[string][]string{}
	sender := &serverChannelSender{cipher: cipher, settings: settings, client: &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			var body discordWebhookBody
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			content[r.URL.Host] = append(content[r.URL.Host], body.Content)
			return webhookResponse(http.StatusNoContent, nil), nil
		}),
	}}
	worker := newServerChannelWorker(nil, NewServerChannelRepository(pool), nil, sender, settings)
	worker.requesterDiscordID = func(context.Context, int) string { return "4242" }
	for i, host := range []string{"chat.example", "discord.com", "chat.example"} {
		ch := ServerChannel{ID: string(rune('a' + i)), Type: WebhookTypeDiscord, URLHost: host, NotifyRequestApproved: true}
		if ch.URLCiphertext, err = cipher.Encrypt("https://"+host+"/api/webhooks/1/abc", serverChannelURLAAD(ch.ID)); err != nil {
			t.Fatal(err)
		}
		worker.requestChannels = append(worker.requestChannels, ch)
	}
	worker.requestChannelsFetchedAt = time.Now()

	worker.PostRequestEvent(t.Context(), ServerChannelEventRequestApproved, RequestEventInfo{Title: "Movie", RequesterUserID: 1})

	if got := content["discord.com"]; len(got) != 1 || got[0] != "<@4242>" {
		t.Errorf("Discord content = %q, want one mention", got)
	}
	if got := content["chat.example"]; len(got) != 2 || got[0] != "" || got[1] != "" {
		t.Errorf("other host content = %q, want two posts with no mention", got)
	}
}
