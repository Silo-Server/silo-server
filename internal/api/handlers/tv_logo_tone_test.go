package handlers

import (
	"context"
	"testing"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// tonedLogos answers a source logo and its plate for the channels it knows.
type tonedLogos struct{ urls, tones map[string]string }

func (l tonedLogos) Logos(_ context.Context, ids []string) (map[string]string, map[string]string) {
	urls, tones := map[string]string{}, map[string]string{}
	for _, id := range ids {
		if u, ok := l.urls[id]; ok {
			urls[id] = u
			if tone := l.tones[id]; tone != "" {
				tones[id] = tone
			}
		}
	}
	return urls, tones
}

// A live channel's source logo reaches the viewer with the plate the server
// judged for it; a channel whose logo was not judged has none.
func TestALiveLogosPlateReachesTheChannel(t *testing.T) {
	live := tonedLogos{
		urls:  map[string]string{"light": "https://assets.example/l.webp", "unknown": "/api/v2/tv/channel-logos/unknown/d"},
		tones: map[string]string{"light": "light"},
	}
	h := &TVViewerHandler{}
	h.SetLiveLogos(func() TVLiveLogos { return live })
	channels := []tv.VisibleChannel{{Channel: tv.Channel{ID: "light", SourceID: "src"}}, {Channel: tv.Channel{ID: "unknown", SourceID: "src"}}}
	h.signLogos(context.Background(), &channels[0], &channels[1])
	if channels[0].LogoURL == "" || channels[0].LogoTone != "light" {
		t.Errorf("a judged logo: %q, plate %q", channels[0].LogoURL, channels[0].LogoTone)
	}
	if channels[1].LogoURL == "" || channels[1].LogoTone != "" {
		t.Errorf("a logo not judged: %q, plate %q", channels[1].LogoURL, channels[1].LogoTone)
	}
}
