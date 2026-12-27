package handlers

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// TestChannelsTurnedOnByTheSourceAreHandedOnDB pins that channels following
// a group turns on are handed to the core as a switch's are, with their
// source, and that those a refresh adds turned on are not: the refresh's own
// path asks for their guide, once.
func TestChannelsTurnedOnByTheSourceAreHandedOnDB(t *testing.T) {
	f := newLiveSourcesFixture(t)
	ctx := context.Background()
	var mu sync.Mutex
	var handed []livetv.TurnedOn
	f.parts.ChannelsTurnedOn = func(_ context.Context, turned livetv.TurnedOn) {
		mu.Lock()
		defer mu.Unlock()
		handed = append(handed, turned)
	}
	take := func() []livetv.TurnedOn {
		mu.Lock()
		defer mu.Unlock()
		out := handed
		handed = nil
		return out
	}
	expect := func(step string, src livetv.Source, want int) {
		t.Helper()
		got := take()
		if want == 0 {
			if len(got) != 0 {
				t.Errorf("%s: handed %+v, want nothing", step, got)
			}
			return
		}
		if len(got) != 1 || got[0].Source != src.ID || len(got[0].ChannelIDs) != want {
			t.Errorf("%s: handed %+v, want %d channels of %s", step, got, want, src.ID)
		}
	}

	on := f.source("every-new-one", livetv.SourceEdit{Enabled: new(true), NewChannels: new(livetv.NewChannelsOn)})
	f.refresh(on.ID)
	expect("on: the refresh's own", on, 0)

	for i := range f.adapter.Channels {
		f.adapter.Channels[i].Group = "News"
	}
	groups := f.source("groups", livetv.SourceEdit{Enabled: new(true), NewChannels: new(livetv.NewChannelsGroups)})
	f.refresh(groups.ID)
	expect("no group followed", groups, 0)
	current, err := f.admin.GetSource(ctx, groups.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.admin.UpdateSource(ctx, groups.ID, current.Revision, livetv.SourceEdit{FollowedGroups: &[]string{"News"}}); err != nil {
		t.Fatal(err)
	}
	expect("News followed", groups, 2)
	if got, err := f.admin.GetSource(ctx, groups.ID); err != nil || got.EnabledCount != 2 || !slices.Equal(got.FollowedGroups, []string{"News"}) {
		t.Errorf("after following: %+v, %v; want both channels on", got, err)
	}
}

// TestTurningASourceOnHandsItsChannelsOnDB pins that channels a source
// turned on while it was off (added on, or by a followed group) get their
// guide request when the source is turned on: the switch
// hands the source on as turned on, once, and turning it off hands nothing.
func TestTurningASourceOnHandsItsChannelsOnDB(t *testing.T) {
	f := newLiveSourcesFixture(t)
	ctx := context.Background()
	var mu sync.Mutex
	var handed []livetv.TurnedOn
	f.parts.ChannelsTurnedOn = func(_ context.Context, turned livetv.TurnedOn) {
		mu.Lock()
		defer mu.Unlock()
		handed = append(handed, turned)
	}
	src := f.source("off-then-on", livetv.SourceEdit{Enabled: new(false), NewChannels: new(livetv.NewChannelsOn)})
	f.refresh(src.ID)
	current, err := f.admin.GetSource(ctx, src.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.EnabledCount == 0 {
		t.Fatal("the refresh of a source that is off added no channel turned on")
	}
	mu.Lock()
	if len(handed) != 0 {
		t.Fatalf("a source that is off handed %+v", handed)
	}
	mu.Unlock()
	on, err := f.admin.UpdateSource(ctx, src.ID, current.Revision, livetv.SourceEdit{Enabled: new(true)})
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	got := handed
	handed = nil
	mu.Unlock()
	if len(got) != 1 || !slices.Equal(got[0].Sources, []string{src.ID}) {
		t.Fatalf("turning the source on handed %+v, want the source as turned on", got)
	}
	if _, err := f.admin.UpdateSource(ctx, src.ID, on.Revision, livetv.SourceEdit{Enabled: new(false)}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(handed) != 0 {
		t.Fatalf("turning the source off handed %+v", handed)
	}
}
