package apiv2

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/tv"
)

type fakePerformance struct {
	channels []livetv.ChannelPerformance
	set      map[string]time.Duration
}

func (f *fakePerformance) ChannelPerformance(context.Context, time.Time, int) ([]livetv.ChannelPerformance, error) {
	return f.channels, nil
}

func (f *fakePerformance) SetFixedDelay(_ context.Context, channelID string, delay time.Duration) error {
	if channelID != "ch-1" {
		return livetv.ErrNotFound
	}
	f.set[channelID] = delay
	return nil
}

// An administrator reads what the server would do for a channel beside what was
// set in its place, and sets it within bounds or gives it back.
func TestAdminTVChannelPerformance(t *testing.T) {
	until := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	fake := &fakePerformance{set: map[string]time.Duration{}, channels: []livetv.ChannelPerformance{
		{ChannelID: "ch-1", Name: "News", SourceName: "Cable", Sessions: 4, CountedSessions: 3, CountedSeconds: 7200,
			Stalls: livetv.Stalls{Count: 6, Time: 31 * time.Second}, Gap: livetv.ChannelGap{Gap: 11400 * time.Millisecond, Times: 2, Until: until},
			Fixed: 20 * time.Second},
		{ChannelID: "ch-2", Name: "Sports", SourceName: "Cable", Sessions: 1},
	}}
	deps := fixtureDeps()
	settings := tv.DefaultSettings()
	settings.Enabled, settings.LiveEnabled = true, true
	deps.TV, deps.AdminTV, deps.AdminTVPerformance = fakeTV{settings: settings, liveReady: true}, newFakeAdminTV(), fake
	h := newTestHandler(t, deps)

	var got AdminTVPerformance
	rec := do(t, h, http.MethodGet, adminTV+"/live/performance", "", actingRequestAdmin)
	decodeBody(t, rec.Body, &got)
	if rec.Code != http.StatusOK || len(got.Channels) != 2 {
		t.Fatalf("%d %+v", rec.Code, got)
	}
	uneven, even := got.Channels[0], got.Channels[1]
	if uneven.GapSeconds != 11.4 || uneven.AutomaticDelaySeconds != 16 || uneven.FixedDelaySeconds == nil || *uneven.FixedDelaySeconds != 20 ||
		uneven.StallCount != 6 || uneven.StalledMS != 31000 || uneven.GapRememberedUntil == nil {
		t.Errorf("the uneven channel reads %+v", uneven)
	}
	if even.GapSeconds != 0 || even.AutomaticDelaySeconds != 6 || even.FixedDelaySeconds != nil || even.CountedSessions != 0 {
		t.Errorf("the even channel reads %+v", even)
	}

	for _, c := range []struct {
		name, channel, body string
		status              int
		set                 time.Duration
	}{
		{"set", "ch-1", `{"fixed_delay_seconds":15}`, http.StatusOK, 15 * time.Second},
		{"too close", "ch-1", `{"fixed_delay_seconds":5}`, http.StatusUnprocessableEntity, 15 * time.Second},
		{"too far", "ch-1", `{"fixed_delay_seconds":31}`, http.StatusUnprocessableEntity, 15 * time.Second},
		{"says nothing", "ch-1", `{}`, http.StatusUnprocessableEntity, 15 * time.Second},
		{"automatic", "ch-1", `{"fixed_delay_seconds":null}`, http.StatusOK, 0},
		{"no such channel", "ch-9", `{"fixed_delay_seconds":15}`, http.StatusNotFound, 0},
	} {
		rec := do(t, h, http.MethodPut, adminTV+"/channels/"+c.channel+"/delay", c.body, actingRequestAdmin)
		if rec.Code != c.status || fake.set["ch-1"] != c.set {
			t.Errorf("%s: %d %s, set to %v; want %d and %v", c.name, rec.Code, rec.Body.String(), fake.set["ch-1"], c.status, c.set)
		}
	}
}
