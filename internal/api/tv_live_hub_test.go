package api

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/livetvfake"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// The video encoder follows the current playback switch, even if a
// previous client stored a different limit in the TV settings.
func TestLiveVideoUsesPlaybackSwitch(t *testing.T) {
	var enabled atomic.Bool
	deps := Dependencies{LiveConfig: func() *config.Config {
		return &config.Config{Playback: config.PlaybackConfig{TranscodeEnabled: enabled.Load()}}
	}}
	core := &liveTV{Settings: func(context.Context) (tv.Settings, error) {
		return tv.DefaultSettings(), nil
	}}
	core.Sources = liveSources{SourceStore: livetvfake.NewSourceStore(), id: "source", limit: 2}
	core.Feeder = &livetvfake.Feeder{Info: livetv.StreamInfo{VideoCodec: "mpeg2video", AudioCodec: "ac3"}}
	core.Planner, core.Packager = livetvfake.Planner{}, &livetvfake.Packager{}
	if err := buildLiveTVHub(deps, core); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := errors.Join(core.hubPart.hub.Close(ctx), core.hubPart.sessions.Close(ctx)); err != nil {
			t.Error(err)
		}
	})
	req := livetv.JoinRequest{SessionID: "one", ChannelID: "first", SourceID: "source", UserID: 1}
	_, err := core.Hub.Join(t.Context(), req)
	if limit, ok := errors.AsType[*livetv.LimitError](err); !ok || limit.Scope != livetv.LimitConversionOff {
		t.Fatalf("transcoding disabled: %v", err)
	}
	enabled.Store(true)
	req.SessionID, req.ChannelID = "two", "second"
	if joined, err := core.Hub.Join(t.Context(), req); err != nil || !joined.StartedTranscode {
		t.Fatalf("transcoding enabled: %+v, %v", joined, err)
	}
}

// With live channels off the live core reads the settings table twice a
// minute, however often it is asked, and at once after a write; with them on
// it reads the table every time. A read that began before a write is not
// what later reads are answered from.
func TestLiveSettingsAreReadRarelyWhileLiveChannelsAreOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stored, reads := tv.DefaultSettings(), 0
		var during func()
		settings := &liveSettings{read: func(context.Context) (tv.Settings, error) {
			reads++
			value := stored
			if during != nil {
				during()
			}
			return value, nil
		}}
		ask := func(wantOn bool, wantReads int) {
			t.Helper()
			reads = 0
			for range 60 {
				if s, err := settings.Settings(t.Context()); err != nil || liveSwitchedOn(s) != wantOn {
					t.Fatalf("live channels on: %t, %v; want %t", liveSwitchedOn(s), err, wantOn)
				}
				time.Sleep(time.Second) //nolint:forbidigo // the synctest clock, which moves at once.
			}
			if reads != wantReads {
				t.Fatalf("%d reads of the table in a minute, want %d", reads, wantReads)
			}
		}
		ask(false, 2)
		during = func() {
			during = nil
			stored.Enabled, stored.LiveEnabled = true, true
			settings.expire()
		}
		if s, _ := settings.Settings(t.Context()); liveSwitchedOn(s) {
			t.Fatal("a read answered a write made after it")
		}
		ask(true, 60)
	})
}
