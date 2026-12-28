package session

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// A viewer who is given the channel as it came pays for no conversion, not even
// one their player had until then, and is reported as what they play beside those
// who have one.
func TestADirectViewerPaysForNoConversion(t *testing.T) {
	f := newFixture(t)
	other := f.mustPlay(t, bob, "t1", "b-1", "")
	converted := f.mustPlay(t, alice, "t1", "a-1", "")
	own := f.mustPlay(t, alice, "t2", "a-2", converted.ID)
	if !other.ChargedTranscode || !own.ChargedTranscode {
		t.Fatalf("charged %v and %v", other.ChargedTranscode, own.ChargedTranscode)
	}
	direct, err := f.svc.Start(t.Context(), livetv.StartRequest{Viewer: alice, ChannelID: "t2", AttemptID: "a-3", ReplaceSessionID: own.ID,
		InstallationID: installation, Capabilities: livetv.ClientCapabilities{Direct: &livetv.DirectCapabilities{
			VideoCodecs: []string{"mpeg2video"}, AudioCodecs: []string{"aac"}}}})
	if err != nil || !direct.Direct || direct.ChargedTranscode || f.charged(t, alice) != 0 {
		t.Fatalf("direct %v, charged %v, %d for the account, %v", direct.Direct, direct.ChargedTranscode, f.charged(t, alice), err)
	}

	// On one channel with a viewer whose player needs the conversion.
	beside := f.mustPlay(t, bob, "t2", "b-2", other.ID)
	if _, err := f.svc.Reap(t.Context()); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]livetv.PlayMethod{direct.ID: livetv.PlayMethodCopy, beside.ID: livetv.PlayMethodTranscode} {
		held, err := f.store.Get(t.Context(), id)
		if err != nil || held.Playback == nil || livetv.MethodOf(held.Playback.Decision.Plan) != want {
			t.Errorf("reported %+v, want %s, %v", held.Playback, want, err)
		}
	}
}
