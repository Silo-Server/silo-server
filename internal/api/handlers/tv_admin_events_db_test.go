package handlers

import (
	"context"
	"reflect"
	"sync"
	"testing"

	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// publishedTVCue is one cue an admin write published.
type publishedTVCue struct {
	Event       string
	Schedule    []string
	Channels    []string
	Collections []string
	Addressed   bool
	// Sources and ScheduleSources are those of a cue for many channels.
	Sources, ScheduleSources []string
}

// recordingTVHub records the cues published to it.
type recordingTVHub struct {
	mu   sync.Mutex
	cues []publishedTVCue
}

func (h *recordingTVHub) PublishJSON(_ context.Context, channel evt.EventChannel, event string, data any, opts evt.PublishOptions) error {
	cue, _ := data.(tv.Cue)
	h.mu.Lock()
	defer h.mu.Unlock()
	if channel != evt.ChannelTV || !opts.V2Only || cue.Everyone {
		event = "unexpected " + event
	}
	h.cues = append(h.cues, publishedTVCue{event, cue.ChannelIDs, cue.Channels, cue.Collections, opts.UserID != 0 || opts.ProfileID != "",
		cue.Sources, cue.ScheduleSources})
	return nil
}

func (h *recordingTVHub) take() []publishedTVCue {
	h.mu.Lock()
	defer h.mu.Unlock()
	cues := h.cues
	h.cues = nil
	return cues
}

// TestAdminTVWritesCueWhatTheyChangedDB pins the cue each admin write
// publishes once its change is stored: which event, and the ids of exactly
// what changed, since a connection tells its profile only of ids in that
// profile's lineup. A collection's creation, edit, refill and deletion name
// the collection. A channel's creation, edit and deletion name the channel;
// a channel that an edit turns on is also named as rescheduled when its
// rebuild changed its guide, and so is one whose rule was put. A grant is
// addressed to its profile and names nothing. A write that is refused
// publishes nothing.
func TestAdminTVWritesCueWhatTheyChangedDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx := t.Context()
	hub := &recordingTVHub{}
	f.h.SetEvents(tv.NewEvents(hub, tv.NewSettingsReader(&fakeServerSettingsStore{values: map[string]string{tv.SettingEnabled: "true"}})))
	guide, lists := tv.EventGuideChanged, tv.EventCollectionsChanged
	expect := func(step string, want ...publishedTVCue) {
		t.Helper()
		if got := hub.take(); !reflect.DeepEqual(got, want) {
			t.Errorf("%s published\n%+v\nwant\n%+v", step, got, want)
		}
	}

	folder, _ := f.library("main", "Drama", 60, 45)
	collection, err := f.h.CreateAdminTVCollection(ctx, tv.Collection{Name: f.prefix + "group", DefaultVisible: true})
	if err != nil {
		t.Fatal(err)
	}
	expect("creating a collection", publishedTVCue{Event: lists, Collections: []string{collection.ID}})

	channel, err := f.h.CreateAdminTVChannel(ctx, tv.Channel{Name: f.prefix + "channel", Enabled: false})
	if err != nil {
		t.Fatal(err)
	}
	expect("creating a channel", publishedTVCue{Event: guide, Channels: []string{channel.ID}})

	f.rule(channel.ID, tv.Selector{LibraryIDs: []int{folder}})
	expect("putting its rule", publishedTVCue{Event: guide, Schedule: []string{channel.ID}})

	if collection, err = f.h.ReplaceAdminTVCollectionChannels(ctx, collection.ID, collection.Revision, []string{channel.ID}); err != nil {
		t.Fatal(err)
	}
	expect("refilling the collection", publishedTVCue{Event: lists, Collections: []string{collection.ID}})

	// The channel is off and has no slot left, as after a long time off.
	// Turning it on rebuilds its timeline, which changes its guide.
	f.exec(`DELETE FROM tv_epg_programs WHERE channel_id = $1`, channel.ID)
	current, err := f.h.GetAdminTVChannel(ctx, channel.ID)
	if err != nil {
		t.Fatal(err)
	}
	edit := current.Channel
	edit.Enabled = true
	if _, err := f.h.UpdateAdminTVChannels(ctx, []tv.Channel{edit}); err != nil {
		t.Fatal(err)
	}
	if len(f.slots(channel.ID)) == 0 {
		t.Fatal("turning the channel on built no slot")
	}
	expect("turning the channel on",
		publishedTVCue{Event: guide, Channels: []string{channel.ID}},
		publishedTVCue{Event: guide, Schedule: []string{channel.ID}})

	account := f.account()
	profile := f.profile(account, "kid", true)
	if _, err := f.h.ReplaceAdminTVCollectionProfiles(ctx, collection.ID, []tv.ProfileRef{{UserID: profile.UserID, ProfileID: profile.ProfileID}}, account); err != nil {
		t.Fatal(err)
	}
	expect("granting the collection", publishedTVCue{Event: lists, Addressed: true})

	if err := f.h.DeleteAdminTVChannel(ctx, channel.ID, 0); err == nil {
		t.Fatal("a delete at a stale revision was accepted")
	}
	if err := f.h.DeleteAdminTVCollection(ctx, collection.ID, 0); err == nil {
		t.Fatal("a delete at a stale revision was accepted")
	}
	expect("two refused deletes")

	if current, err = f.h.GetAdminTVChannel(ctx, channel.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.h.DeleteAdminTVChannel(ctx, channel.ID, current.Revision); err != nil {
		t.Fatal(err)
	}
	expect("deleting the channel", publishedTVCue{Event: guide, Channels: []string{channel.ID}})

	listed, err := f.h.GetAdminTVCollection(ctx, collection.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.h.DeleteAdminTVCollection(ctx, collection.ID, listed.Revision); err != nil {
		t.Fatal(err)
	}
	expect("deleting the collection", publishedTVCue{Event: lists, Collections: []string{collection.ID}})
}
