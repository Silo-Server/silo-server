package handlers

import (
	"context"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// sourceLogos signs the logos it holds, and records what it was asked for.
type sourceLogos struct {
	urls  map[string]string
	asked []string
}

func (s *sourceLogos) Logos(_ context.Context, ids []string) (urls, tones map[string]string) {
	s.asked = append(s.asked, ids...)
	return s.urls, nil
}

// An administrator's read of a live channel carries its source's logo,
// beside an uploaded one, and the logo part is asked of live channels only.
func TestAdminChannelReadsCarryTheSourceLogo(t *testing.T) {
	logos := &sourceLogos{urls: map[string]string{"live-1": "/logo/live-1"}}
	h := &TVAdminHandler{}
	h.SetLiveLogos(func() TVLiveLogos { return logos })
	channels := []tv.AdminChannel{
		{Channel: tv.Channel{ID: "live-1", SourceID: "src"}, Live: &tv.LiveOrigin{SourceName: "Made-up list"}},
		{Channel: tv.Channel{ID: "live-2", SourceID: "src"}, Live: &tv.LiveOrigin{SourceName: "Made-up list"}},
		{Channel: tv.Channel{ID: "sched", SourceID: tv.ScheduledSourceID}},
	}
	h.signAdminLogos(context.Background(), channels)
	if channels[0].SourceLogoURL != "/logo/live-1" || channels[1].SourceLogoURL != "" || channels[2].SourceLogoURL != "" {
		t.Errorf("source logos %q %q %q; want only live-1's", channels[0].SourceLogoURL, channels[1].SourceLogoURL, channels[2].SourceLogoURL)
	}
	if !slices.Equal(logos.asked, []string{"live-1", "live-2"}) {
		t.Errorf("asked for %v; want the live channels", logos.asked)
	}
	if one := h.withAdminLogo(context.Background(), channels[0]); one.SourceLogoURL != "/logo/live-1" {
		t.Errorf("one channel's read: %q", one.SourceLogoURL)
	}
	h.SetLiveLogos(func() TVLiveLogos { return nil })
	h.signAdminLogos(context.Background(), channels)
	if channels[0].SourceLogoURL != "" {
		t.Errorf("without the logo part: %q", channels[0].SourceLogoURL)
	}
}

// adminLogos is sourceLogos that also signs administrators' URLs.
type adminLogos struct {
	sourceLogos
	admin map[string]string
}

func (a *adminLogos) AdminLogoURLs(_ context.Context, ids []string) map[string]string {
	a.asked = append(a.asked, ids...)
	return a.admin
}

// An administrator's read takes the source logo from the administrators'
// read when the logo part has one: it names the logo also beside an
// uploaded one, for a channel off or not listed, or of a source that is off,
// which the viewers' read leaves out.
func TestAdminChannelReadsUseTheAdministratorsLogoRead(t *testing.T) {
	logos := &adminLogos{sourceLogos: sourceLogos{urls: map[string]string{}}, admin: map[string]string{"live-1": "/logo/live-1?scope=admin"}}
	h := &TVAdminHandler{}
	h.SetLiveLogos(func() TVLiveLogos { return logos })
	channels := []tv.AdminChannel{
		{Channel: tv.Channel{ID: "live-1", SourceID: "src", ArtworkRef: "channels/live-1.webp"}, Live: &tv.LiveOrigin{SourceName: "Made-up list"}},
	}
	h.signAdminLogos(context.Background(), channels)
	if channels[0].SourceLogoURL != "/logo/live-1?scope=admin" {
		t.Fatalf("source logo %q; want the administrators' URL", channels[0].SourceLogoURL)
	}
}
