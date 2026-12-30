package epg

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// TestAHandMappingIntoAGuideSourceThatIsOffIsRefusedDB pins that a guide
// channel of a guide source that is turned off cannot be chosen by hand: no
// refresh of it would run, so the channel would keep placeholders while it
// said it had a guide. The channel is left as it was.
func TestAHandMappingIntoAGuideSourceThatIsOffIsRefusedDB(t *testing.T) {
	r := newRefreshed(t)
	ctx := context.Background()
	twin, _ := r.store.sourceChannel(ctx, r.pool, r.channels["twin"], "")
	if _, err := r.pool.Exec(ctx, `UPDATE tv_epg_sources SET enabled = false WHERE id = $1`, r.source.ID); err != nil {
		t.Fatal(err)
	}
	_, err := r.store.SetChannelMapping(ctx, twin.ID, twin.Revision,
		livetv.GuideMapping{GuideSourceID: r.source.ID, ChannelKey: "twin2.example", Match: livetv.GuideMatchOverride, Placeholder: -1}, nil)
	var field *livetv.FieldError
	if !errors.As(err, &field) || field.Field != "guide_source_id" {
		t.Fatalf("a hand mapping into a guide source that is off: %v, want refused on guide_source_id", err)
	}
	after, _ := r.store.sourceChannel(ctx, r.pool, twin.ID, "")
	if after.Revision != twin.Revision || after.Guide != twin.Guide {
		t.Fatalf("the refused mapping changed the channel: %+v, was %+v", after.Guide, twin.Guide)
	}
}

// TestARefreshKeepsWhatSuggestionsReadDB pins what a guide source's stored
// channel list keeps for suggestions: each channel's declarations as the
// refresh read them, a generation that grows with every list stored and
// with nothing else, and the guide channels a guide id names, but for case.
func TestARefreshKeepsWhatSuggestionsReadDB(t *testing.T) {
	f := newGuideFixture(t)
	ctx := context.Background()
	source := f.guideSource("suggest", "guide.xml")
	if source.ChannelsGeneration != 0 {
		t.Fatalf("a new guide source: generation %d, want 0", source.ChannelsGeneration)
	}
	stamped := livetv.GuideChannel{Key: "Stamped.example", DisplayNames: []string{"Toon Town", "Valley Sports"},
		Declarations: 2, Declared: []string{"Toon Town", "Valley Sports"}}
	list := []livetv.GuideChannel{stamped, {Key: "one.example", DisplayNames: []string{"One"}}}
	for want := int64(1); want <= 2; want++ {
		if err := f.store.ReplaceGuideChannels(ctx, source.ID, source.ConfigGeneration, list); err != nil {
			t.Fatal(err)
		}
		got, err := f.store.GetGuideSource(ctx, source.ID)
		if err != nil || got.ChannelsGeneration != want {
			t.Fatalf("after %d lists: generation %d, %v", want, got.ChannelsGeneration, err)
		}
	}
	if err := f.store.recordFailure(ctx, source.ID, source.ConfigGeneration, "unreachable"); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.store.GetGuideSource(ctx, source.ID); got.ChannelsGeneration != 2 {
		t.Fatalf("a failed refresh moved the generation to %d", got.ChannelsGeneration)
	}
	all, err := f.store.AllGuideChannels(ctx, source.ID)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(all, func(c livetv.GuideChannel) bool { return c.Key == stamped.Key })
	if i < 0 || all[i].Declarations != 2 || !slices.Equal(all[i].Declared, stamped.Declared) {
		t.Fatalf("stored declarations: %+v", all)
	}
	keyed, err := f.store.GuideChannelsByKey(ctx, source.ID, "STAMPED.EXAMPLE")
	if err != nil || len(keyed) != 1 || keyed[0].Key != stamped.Key || keyed[0].Declarations != 2 {
		t.Fatalf("by key but for case: %+v, %v", keyed, err)
	}
	if _, err := f.store.GuideChannelsByKey(ctx, f.prefix+"missing", "one.example"); !errors.Is(err, livetv.ErrNotFound) {
		t.Fatalf("an unknown guide source: %v", err)
	}
}
