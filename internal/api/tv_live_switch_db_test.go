package api

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"
)

// setLive writes the TV settings body under the validator it reads first.
func (g *guideRoutes) setLive(body string) {
	g.t.Helper()
	read := g.send(g.full, http.MethodGet, "/admin/tv/settings", "")
	written := g.send(g.full, http.MethodPatch, "/admin/tv/settings", body, "If-Match", read.header.Get("ETag"))
	if written.status != http.StatusOK {
		g.t.Fatalf("PATCH /admin/tv/settings %s: %d %s", body, written.status, written.body)
	}
}

// TestSwitchingChannelsOnGivesThemTheirGuideDB drives the switch of many
// channels through the complete listener: a channel that is off gets no
// guide rows from a refresh, and once the switch turns it on it gets its
// programs from the guide refresh the server asks for by itself, without an
// administrator refreshing anything.
func TestSwitchingChannelsOnGivesThemTheirGuideDB(t *testing.T) {
	g := newGuideRoutes(t)
	ctx := context.Background()
	source := g.create()
	if _, err := g.pool.Exec(ctx, `UPDATE tv_epg_sources SET enabled = true WHERE id = $1`, source.ID); err != nil {
		t.Fatal(err)
	}
	playlist := g.prefix + "playlist"
	switchTo := func(body string, wantChanged int) {
		t.Helper()
		answered := g.send(g.full, http.MethodPost, "/admin/tv/sources/"+playlist+"/channels/switch", body)
		var result struct{ Matched, Changed int }
		g.decode(answered, &result)
		if answered.status != http.StatusOK || result.Matched != 1 || result.Changed != wantChanged {
			t.Fatalf("switch %s = %d %s", body, answered.status, answered.body)
		}
	}
	switchTo(`{"enabled":false,"all":true}`, 1)
	// A channel's guide work runs while live channels are on alone.
	var was struct {
		Enabled     bool `json:"enabled"`
		LiveEnabled bool `json:"live_enabled"`
	}
	g.decode(g.send(g.full, http.MethodGet, "/admin/tv/settings", ""), &was)
	g.setLive(`{"enabled":true,"live_enabled":true}`)
	t.Cleanup(func() { g.setLive(fmt.Sprintf(`{"enabled":%t,"live_enabled":%t}`, was.Enabled, was.LiveEnabled)) })
	g.refresh(g.full, source.ID)
	if n := g.count(`SELECT count(*) FROM tv_epg_programs WHERE channel_id = $1`, g.channelID); n != 0 {
		t.Fatalf("a channel that is off has %d guide rows after a refresh; want none", n)
	}
	switchTo(`{"enabled":true,"channel_ids":["`+g.channelID+`"]}`, 1)
	deadline := time.After(20 * time.Second)
	for {
		shows := g.count(`SELECT count(*) FROM tv_epg_programs WHERE channel_id = $1 AND origin = 'xmltv' AND title = 'Show 1'`, g.channelID)
		if shows == 1 {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("the channel turned on has %d programs; want its one", shows)
		case <-time.After(20 * time.Millisecond):
		}
	}
}
