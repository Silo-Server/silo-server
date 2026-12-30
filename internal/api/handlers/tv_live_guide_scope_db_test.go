package handlers

import (
	"context"
	"testing"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// An edit of a guide's scope, and turning a limited guide on or off, ask at
// once for the refreshes that settle whose the channels are; and a channel set back to
// automatic is matched to the guide limited to its live source by name, before
// the one for every live source that has its guide id.
func TestAGuideScopeSettlesByItselfDB(t *testing.T) {
	f := newGuideRequestFixture(t)
	ctx := context.Background()
	live := f.prefix + "source"
	channel := f.channel("Guide two")
	f.exec(`UPDATE tv_channels SET guide_id = 'one.example' WHERE id = $1`, channel)
	wide := f.source
	name, off, on := f.prefix+"own", false, true
	config, _, err := f.guide.Store.Config(ctx, wide.ID)
	if err != nil {
		t.Fatal(err)
	}
	own, err := f.guide.CreateGuideSource(ctx, livetv.GuideSourceEdit{Name: &name, Enabled: &off, Config: &config,
		Scope: &livetv.GuideScope{Limited: true, SourceIDs: []string{live}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM tv_epg_sources WHERE id = $1`, own.ID) })
	require := func(when string, want livetv.GuideSource, match livetv.GuideMatch) {
		t.Helper()
		f.settle()
		got, err := f.guide.Store.SourceChannel(ctx, channel)
		if err != nil || got.Guide.GuideSourceID != want.ID || got.Guide.Match != match {
			t.Errorf("%s the channel is %+v, %v; want %s by %s", when, got.Guide, err, want.Name, match)
		}
	}
	edit := func(edit livetv.GuideSourceEdit) {
		t.Helper()
		current, err := f.guide.GetGuideSource(ctx, own.ID)
		if err == nil {
			_, err = f.guide.UpdateGuideSource(ctx, own.ID, current.Revision, edit)
		}
		if err != nil {
			t.Fatal(err)
		}
		// Past the floor, so the next edit's requests are made at once.
		f.settle()
		f.mu.Lock()
		f.now = f.now.Add(2 * livetv.GuideRequestFloor)
		f.mu.Unlock()
	}
	if _, err := f.guide.RefreshGuideSource(ctx, wide.ID); err != nil {
		t.Fatal(err)
	}
	require("with one guide", wide, livetv.GuideMatchID)
	edit(livetv.GuideSourceEdit{Enabled: &on})
	require("with its own guide turned on", own, livetv.GuideMatchID)
	edit(livetv.GuideSourceEdit{Enabled: &off})
	require("with its own guide turned off", wide, livetv.GuideMatchID)
	edit(livetv.GuideSourceEdit{Enabled: &on})
	require("with its own guide on again", own, livetv.GuideMatchID)

	other := f.prefix + "other"
	f.exec(`INSERT INTO tv_sources (id, kind, name) VALUES ($1, 'playlist', $1)`, other)
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM tv_sources WHERE id = $1`, other) })
	edit(livetv.GuideSourceEdit{Scope: &livetv.GuideScope{Limited: true, SourceIDs: []string{other}}})
	require("left out of its guide's scope", wide, livetv.GuideMatchID)

	edit(livetv.GuideSourceEdit{Scope: &livetv.GuideScope{Limited: true, SourceIDs: []string{live}}})
	// Its own guide knows it by name alone, as it was last read.
	f.exec(`DELETE FROM tv_epg_source_channels WHERE epg_source_id = $1 AND channel_key = 'one.example'`, own.ID)
	f.exec(`UPDATE tv_epg_sources SET channels_generation = channels_generation + 1 WHERE id = $1`, own.ID)
	f.exec(`UPDATE tv_channels SET guide_source_id = NULL, guide_channel_key = '', guide_match = 'none' WHERE id = $1`, channel)
	if matched, err := f.guide.matchNow(ctx, channel); err != nil || matched == nil {
		t.Fatalf("matched at once: %+v, %v", matched, err)
	}
	require("matched at once", own, livetv.GuideMatchName)

	// Suggestions come from the guides that serve it.
	edit(livetv.GuideSourceEdit{Scope: &livetv.GuideScope{Limited: true, SourceIDs: []string{other}}})
	suggested, err := f.guide.SuggestGuideChannels(ctx, channel, livetv.MaxGuideSuggestions)
	if err != nil || len(suggested.Items) == 0 {
		t.Fatalf("suggestions: %+v, %v", suggested, err)
	}
	for _, item := range suggested.Items {
		if item.GuideSourceID == own.ID {
			t.Errorf("a guide limited to another live source suggests %s", item.ChannelKey)
		}
	}
}
