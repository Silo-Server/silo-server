package apiv2

import (
	"bytes"
	"net/http"
	"testing"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// TestAdminTVChannelSaysWhereALiveChannelComesFrom pins live on an admin
// channel read: a live channel carries its source, whether the source is
// on, what the source calls, numbers and shows as its logo, and which values
// an administrator set; a scheduled channel has no live member.
func TestAdminTVChannelSaysWhereALiveChannelComesFrom(t *testing.T) {
	fake := newFakeAdminTV()
	fake.channels = append(fake.channels, tv.AdminChannel{
		Channel: tv.Channel{ID: "live-1", SourceID: "src-1", SourceChannelID: "id:7", Number: "7", Name: "World News", Callsign: "WN",
			Enabled: true, Present: false, Revision: 3, CreatedAt: fakeTVTime, UpdatedAt: fakeTVTime},
		Live: &tv.LiveOrigin{SourceName: "Made-up list", SourceEnabled: true, NumberMode: "source", Name: "News", Number: "7",
			NameOverridden: true},
		SourceLogoURL: "/api/v2/tv/channels/live-1/logo?v=1",
	})
	deps := fixtureDeps()
	deps.AdminTV = fake
	h := newTestHandler(t, deps)

	rec := do(t, h, http.MethodGet, adminTV+"/channels/live-1", "", actingRequestAdmin)
	var live AdminTVChannel
	decodeBody(t, bytes.NewBuffer(rec.Body.Bytes()), &live)
	want := AdminTVChannelLive{Source: AdminTVChannelLiveSource{ID: "src-1", Name: "Made-up list", Enabled: true, NumberMode: "source"},
		SourceName: "News", SourceNumber: "7", NameOverridden: true, SourceLogoURL: "/api/v2/tv/channels/live-1/logo?v=1"}
	if rec.Code != http.StatusOK || live.Mode != "live" || live.Live == nil || *live.Live != want {
		t.Fatalf("live channel = %d %s; want live %+v", rec.Code, rec.Body.String(), want)
	}
	rec = do(t, h, http.MethodGet, adminTV+"/channels/ch-1", "", actingRequestAdmin)
	var scheduled AdminTVChannel
	decodeBody(t, bytes.NewBuffer(rec.Body.Bytes()), &scheduled)
	if rec.Code != http.StatusOK || scheduled.Live != nil {
		t.Fatalf("scheduled channel = %d %s; want no live", rec.Code, rec.Body.String())
	}
}
