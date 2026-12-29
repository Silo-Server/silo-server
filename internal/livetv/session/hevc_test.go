package session

import (
	"context"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/livehistory"
)

func (f *fixture) tryHEVC(t *testing.T, viewer livetv.Viewer, channel, attempt, replace string) (livetv.Session, error) {
	t.Helper()
	return f.svc.Start(t.Context(), livetv.StartRequest{Viewer: viewer, ChannelID: channel, AttemptID: attempt, ReplaceSessionID: replace,
		InstallationID: installation, Capabilities: livetv.ClientCapabilities{VideoCodecs: []string{livetv.VideoHEVC}}})
}

func (f *fixture) startHEVC(t *testing.T, viewer livetv.Viewer, attempt, replace string) livetv.Session {
	t.Helper()
	session, err := f.tryHEVC(t, viewer, "h1", attempt, replace)
	if err != nil {
		t.Fatalf("start %s: %v", attempt, err)
	}
	return session
}

func (f *fixture) charged(t *testing.T, viewer livetv.Viewer) int {
	t.Helper()
	_, charged, err := f.store.CountAccount(t.Context(), viewer.Scope.UserID)
	if err != nil {
		t.Fatal(err)
	}
	return charged
}

// An account that may not convert once more is refused for the player that
// needs it, and only for that one: a player on the copy of the same channel
// pays nothing, and plays on.
func TestOnlyThePlayerThatNeedsAConversionIsRefused(t *testing.T) {
	f := newFixture(t)
	f.limits.MaxTranscodes = 1
	tv := f.startHEVC(t, alice, "a-1", "")
	if tv.ChargedTranscode || f.charged(t, alice) != 0 || livetv.MethodOf(tv.Playback.Decision.Plan) != livetv.PlayMethodDirectStream {
		t.Fatalf("a player on the copy: charged %v, %+v", tv.ChargedTranscode, tv.Playback.Decision.Plan)
	}
	tablet := alice
	tablet.PlayerInstanceID = "tablet"
	f.mustPlay(t, tablet, "t1", "t-1", "") // the account's one conversion
	if _, err := f.start(t, alice2, "h1", "p-1", ""); scopeOf(err) != livetv.LimitConversions {
		t.Fatalf("the player that needs a second: %v", err)
	}
	if now := f.read(t, alice, tv.ID); now.State != livetv.SessionReady || now.Playback.RenditionID != tv.Playback.RenditionID {
		t.Fatalf("the copy after the refusal: %+v", now)
	}
	f.eventually(t, "the refused conversion to stop", func() bool { return f.conversions() == 1 })
	if feeds := f.feeder.feeds.Load(); feeds != 2 {
		t.Errorf("%d feeds for two channels", feeds)
	}
}

// A player starts its channel again and is given the copy this time, as after
// it was moved to another screen. What it paid for ends with its old session.
func TestAPlayerThatIsGivenTheCopyPaysNoLonger(t *testing.T) {
	f := newFixture(t)
	first := f.mustPlay(t, alice, "h1", "a-1", "")
	if !first.ChargedTranscode || f.charged(t, alice) != 1 {
		t.Fatalf("the conversion is not charged: %+v", first)
	}
	again := f.startHEVC(t, alice, "a-2", first.ID)
	f.wantLive(t, "after the second start", again.ID)
	if again.ChargedTranscode || f.charged(t, alice) != 0 {
		t.Fatalf("still charged: %v, %d", again.ChargedTranscode, f.charged(t, alice))
	}
}

// A channel shows a program in HDR and goes back to SDR. A player that takes
// H.265 but not HDR has the conversion for that program, and pays for no more
// than that: its account may convert again, whether its player says that it
// watches or only the reaper passes.
func TestAPlayerThatGoesBackToTheCopyPaysNoLonger(t *testing.T) {
	sdr := livetv.StreamInfo{VideoCodec: livetv.VideoHEVC, AudioCodec: "aac", AudioProfile: livetv.AudioProfileLC, AudioChannels: 2}
	hdr := sdr
	hdr.Width, hdr.Height, hdr.DynamicRange = 3840, 2160, livetv.DynamicRangeHDR10
	for name, pass := range map[string]func(f *fixture, id string) error{
		"heartbeat": func(f *fixture, id string) error {
			_, err := f.svc.Heartbeat(context.Background(), alice, id, livetv.Beat{})
			return err
		},
		"reaper": func(f *fixture, _ string) error {
			_, err := f.svc.Reap(context.Background())
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.limits.MaxTranscodes = 1
			f.feeder.change = make(chan livetv.StreamInfo)
			f.hub.SetTranscodeAdmitter(f.svc.AdmitReplan)
			tv := f.startHEVC(t, alice, "a-1", "")
			plays := func(info livetv.StreamInfo, want livetv.Output, slots int) {
				t.Helper()
				f.feeder.change <- info
				f.eventually(t, "the change of output", func() bool {
					output, _ := f.hub.SessionOutput(tv.ID)
					return output == want && f.conversions() == slots
				})
				if err := pass(f, tv.ID); err != nil {
					t.Fatal(err)
				}
			}
			plays(hdr, livetv.OutputCommon, 1)
			if charged := f.charged(t, alice); charged != 1 {
				t.Fatalf("%d conversions charged during the HDR program", charged)
			}
			plays(sdr, livetv.OutputHEVC, 0)
			if charged := f.charged(t, alice); charged != 0 {
				t.Fatalf("%d conversions charged after it", charged)
			}
			if _, err := f.start(t, alice2, "t1", "p-1", ""); err != nil {
				t.Fatalf("the account's next conversion: %v", err)
			}
		})
	}
}

// Why a player gets a conversion of a channel that others get as it is belongs
// to its own session, also in the history.
func TestASessionSaysWhyItWasNotGivenTheCopy(t *testing.T) {
	f := newFixture(t)
	history := &recorded{}
	f.store.SetHistory(history)
	f.parts.History = history
	want := livetv.PlanReason{Code: livetv.ReasonNotGivenHEVC, Value: livetv.NotDeclared}
	browser, tv := f.mustPlay(t, alice, "h1", "a-1", ""), f.startHEVC(t, bob, "b-1", "")
	if !slices.Contains(browser.Reasons(), want) || slices.Contains(tv.Reasons(), want) {
		t.Fatalf("the browser: %v; the TV: %v", browser.Reasons(), tv.Reasons())
	}
	// The reaper's pass reads them together, and keeps them apart.
	if _, err := f.svc.Reap(t.Context()); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]livetv.PlayMethod{browser.ID: livetv.PlayMethodTranscode, tv.ID: livetv.PlayMethodDirectStream} {
		if held, err := f.store.Get(t.Context(), id); err != nil || livetv.MethodOf(held.Playback.Decision.Plan) != want {
			t.Fatalf("recorded as playing %+v, want %s", held.Playback, want)
		}
	}
	if err := f.svc.Stop(t.Context(), alice, browser.ID); err != nil {
		t.Fatal(err)
	}
	if rows := history.byID()[browser.ID]; len(rows) != 1 || !slices.Contains(rows[0].Reasons(), want) {
		t.Fatalf("recorded %+v", rows)
	}
}

// A refused conversion says what it was for: a player of H.265 on an SDR
// screen was refused for the channel's HDR, not for its H.265. It says so
// whether the refusal came once the channel ran or, the channel being known,
// before.
func TestARefusedConversionSaysWhatItWasFor(t *testing.T) {
	f := newFixture(t)
	history := &recorded{}
	f.store.SetHistory(history)
	f.limits.MaxTranscodes = 1
	tablet := alice
	tablet.PlayerInstanceID = "tablet"
	f.mustPlay(t, tablet, "t1", "t-1", "") // the account's one conversion
	reasonOf := func(attempt string) []livetv.PlanReason {
		t.Helper()
		for id, rows := range history.byID() {
			if rows[0].AttemptID == attempt {
				if len(rows) != 1 || rows[0].Refusal != livetv.RefusedConversions {
					t.Fatalf("%s is recorded as %+v", id, rows)
				}
				return livehistory.RowOf(rows[0]).Reasons
			}
		}
		t.Fatalf("%s is not recorded", attempt)
		return nil
	}
	for _, attempt := range []string{"first", "known"} {
		if _, err := f.tryHEVC(t, alice, "h2", attempt, ""); scopeOf(err) != livetv.LimitConversions {
			t.Fatalf("%s: %v", attempt, err)
		}
		if got := reasonOf(attempt); !slices.Equal(got, []livetv.PlanReason{{Code: livetv.ReasonNotGivenHEVC, Value: livetv.NotHDR}}) {
			t.Errorf("%s: refused for %v", attempt, got)
		}
	}
	if _, err := f.start(t, alice, "h2", "plain", ""); scopeOf(err) != livetv.LimitConversions {
		t.Fatal(err)
	}
	if got := reasonOf("plain"); !slices.Equal(got, []livetv.PlanReason{{Code: livetv.ReasonNotGivenHEVC, Value: livetv.NotDeclared}}) {
		t.Errorf("a player without H.265: refused for %v", got)
	}
}
