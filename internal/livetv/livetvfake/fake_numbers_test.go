package livetvfake

import (
	"context"
	"errors"
	"maps"
	"testing"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// TestTheFakeNumbersInListOrder pins the fake source store's list order
// numbers to the database store's rules: list order from the start, kept
// through a reordered list, new channels after the highest, numbers set by
// hand kept and passed over, and the start moved numbering again.
func TestTheFakeNumbersInListOrder(t *testing.T) {
	ctx := context.Background()
	store := NewSourceStore()
	name := "Antenna"
	mode := livetv.NumberModeListOrder
	source, err := store.CreateSource(ctx, tv.SourceKindPlaylist, livetv.SourceEdit{Name: &name, NumberMode: &mode,
		Config: &livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{File: "channels.txt"}}}})
	if err != nil {
		t.Fatal(err)
	}
	lineup := func(keys ...string) livetv.Lineup {
		var l livetv.Lineup
		for _, k := range keys {
			l.Channels = append(l.Channels, livetv.LineupChannel{Key: k, KeyMethod: livetv.KeyChannelID, Name: k, Locator: livetv.NewSecret("http://h.example/" + k)})
		}
		return l
	}
	numbers := func() map[string]string {
		got := map[string]string{}
		channels, _ := store.ListSourceChannels(ctx, source.ID)
		for _, c := range channels {
			got[c.SourceChannelID] = c.Number
		}
		return got
	}
	apply := func(keys ...string) {
		if _, err := store.ApplyLineup(ctx, source.ID, source.ConfigGeneration, lineup(keys...)); err != nil {
			t.Fatal(err)
		}
	}
	apply("a", "b")
	apply("b", "a", "c")
	if got := numbers(); !maps.Equal(got, map[string]string{"a": "1", "b": "2", "c": "3"}) {
		t.Errorf("numbers %v", got)
	}
	store.mu.Lock()
	for i := range store.channels[source.ID] {
		if c := &store.channels[source.ID][i]; c.SourceChannelID == "a" {
			c.Number, c.NumberOverridden = "4", true
		}
	}
	store.mu.Unlock()
	apply("c", "d")
	if got := numbers(); !maps.Equal(got, map[string]string{"a": "4", "b": "2", "c": "3", "d": "5"}) {
		t.Errorf("numbers past one set by hand %v", got)
	}
	start := 10
	current, _ := store.GetSource(ctx, source.ID)
	if _, err := store.UpdateSource(ctx, source.ID, current.Revision, livetv.SourceEdit{NumberStart: &start}); err != nil {
		t.Fatal(err)
	}
	if got := numbers(); !maps.Equal(got, map[string]string{"a": "4", "b": "10", "c": "11", "d": "12"}) {
		t.Errorf("numbers from 10 %v", got)
	}
}

// TestTheFakeNumbersAsTheStoreDoes pins three more of the database store's
// rules on the fake: a key listed twice is one channel and takes one
// number, a first number out of range is refused on create too, and only
// digits make a whole number set by hand.
func TestTheFakeNumbersAsTheStoreDoes(t *testing.T) {
	ctx := context.Background()
	store := NewSourceStore()
	name, mode := "Antenna", livetv.NumberModeListOrder
	config := &livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{File: "channels.txt"}}}
	var field *livetv.FieldError
	if _, err := store.CreateSource(ctx, tv.SourceKindPlaylist, livetv.SourceEdit{Name: &name, NumberMode: &mode, NumberStart: new(0), Config: config}); !errors.As(err, &field) {
		t.Errorf("a first number of 0 on create: %v, want a field error", err)
	}
	source, err := store.CreateSource(ctx, tv.SourceKindPlaylist, livetv.SourceEdit{Name: &name, NumberMode: &mode, Config: config})
	if err != nil {
		t.Fatal(err)
	}
	entry := func(k string) livetv.LineupChannel {
		return livetv.LineupChannel{Key: k, KeyMethod: livetv.KeyChannelID, Name: k, Locator: livetv.NewSecret("http://h.example/" + k)}
	}
	if _, err := store.ApplyLineup(ctx, source.ID, source.ConfigGeneration, livetv.Lineup{Channels: []livetv.LineupChannel{entry("a"), entry("a"), entry("b")}}); err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	store.channels[source.ID][0].Number, store.channels[source.ID][0].NumberOverridden = "+3", true
	store.mu.Unlock()
	if _, err := store.ApplyLineup(ctx, source.ID, source.ConfigGeneration, livetv.Lineup{Channels: []livetv.LineupChannel{entry("a"), entry("b"), entry("c")}}); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	channels, _ := store.ListSourceChannels(ctx, source.ID)
	for _, c := range channels {
		got[c.SourceChannelID] = c.Number
	}
	if !maps.Equal(got, map[string]string{"a": "+3", "b": "2", "c": "3"}) {
		t.Errorf("numbers %v; want a twice listed as one, and +3 not a whole number to pass over", got)
	}
}
