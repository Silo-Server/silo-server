package notifications

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/secret"
)

// mapSettingReader is a SettingReader fake; missing keys read as unset.
type mapSettingReader map[string]string

func (m mapSettingReader) Get(_ context.Context, key string) (string, error) {
	return m[key], nil
}

func TestWebhookCreateAndTestBlockedWhenDisabled(t *testing.T) {
	ctx := context.Background()
	service := newWebhookService(nil, nil, NewSettings(nil), nil)

	name, url := "hook", "https://discord.com/api/webhooks/1/abc"
	if _, _, err := service.Create(ctx, 1, "profile", WebhookInput{Name: &name, URL: &url}); !errors.Is(err, ErrWebhooksDisabled) {
		t.Fatalf("Create error = %v, want ErrWebhooksDisabled", err)
	}
	if _, err := service.Test(ctx, 1, "profile", "hook-id"); !errors.Is(err, ErrWebhooksDisabled) {
		t.Fatalf("Test error = %v, want ErrWebhooksDisabled", err)
	}
}

func webhookTestRow() DeliveryRow {
	libraryID := 7
	seriesID := "series-123"
	episodeID := "episode-456"
	season := 2
	episode := 1
	return DeliveryRow{
		Delivery: Delivery{
			ID:          "01DELIVERY",
			ProfileID:   "profile-1",
			LibraryID:   &libraryID,
			SeriesID:    &seriesID,
			EpisodeID:   &episodeID,
			Type:        DeliveryTypeEpisodeAvailable,
			ReasonFlags: []byte(`{"favorite":true,"continue_watching":true,"next_up":true}`),
			CreatedAt:   time.Date(2026, 4, 28, 12, 34, 56, 0, time.UTC),
		},
		SeriesTitle:     "Severance",
		EpisodeTitle:    "Hello, Ms. Cobel",
		SeasonNumber:    &season,
		EpisodeNumber:   &episode,
		PosterPath:      testSeriesPosterPath,
		PosterURL:       testSeriesPosterCDN,
		MediaType:       "series",
		SeriesOverview:  "Mark leads a team whose memories have been surgically divided.",
		EpisodeOverview: "Mark is promoted after the disappearance of his colleague.",
		Genres:          []string{"Drama", "Sci-Fi & Fantasy"},
		ContentRating:   "TV-MA",
		RatingIMDB:      8.7,
		IMDBID:          "tt11280740",
		TMDBID:          "95396",
		TVDBID:          "371980",
	}
}

func TestGenericWebhookPayloadAndSignature(t *testing.T) {
	row := webhookTestRow()
	payload, err := BuildGenericWebhookPayload(row, "01HOOK", false)
	if err != nil {
		t.Fatalf("build failed: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(payload, &body); err != nil {
		t.Fatalf("payload is not valid JSON: %v", err)
	}
	if body["event"] != "notification.created" || body["version"] != float64(1) || body["test"] != false {
		t.Fatalf("unexpected envelope: %v", body)
	}
	if body["delivery_id"] != "01DELIVERY" || body["webhook_id"] != "01HOOK" {
		t.Fatalf("unexpected ids: %v", body)
	}
	series, seriesOK := body["series"].(map[string]any)
	episode, episodeOK := body["episode"].(map[string]any)
	if !seriesOK || !episodeOK || series["title"] != "Severance" || episode["season_number"] != float64(2) {
		t.Fatalf("unexpected content: %v", body)
	}
	if strings.Contains(string(payload), "http") {
		t.Fatal("generic payload must not contain any URLs")
	}

	// Signature: deterministic, Stripe-style, verifiable from literal bytes.
	const secretValue = "test-secret"
	timestamp := int64(1714299296)
	header := SignGenericWebhook(secretValue, timestamp, payload)
	wantPrefix := fmt.Sprintf("t=%d,v1=", timestamp)
	if !strings.HasPrefix(header, wantPrefix) {
		t.Fatalf("unexpected signature header %q", header)
	}
	mac := hmac.New(sha256.New, []byte(secretValue))
	mac.Write([]byte("1714299296."))
	mac.Write(payload)
	if header != wantPrefix+hex.EncodeToString(mac.Sum(nil)) {
		t.Fatal("signature does not verify against literal body bytes")
	}
	if SignGenericWebhook(secretValue, timestamp, payload) != header {
		t.Fatal("signature must be deterministic")
	}
}

const (
	testSeriesPosterCDN  = "https://image.tmdb.org/t/p/w500/severance.jpg"
	testSeriesPosterPath = "tmdb://poster/severance.jpg"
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
