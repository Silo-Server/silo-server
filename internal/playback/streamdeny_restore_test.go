package playback

import (
	"testing"
	"testing/synctest"
)

// TestStreamDenyRestoresAMarkerLostWithItsServer covers a server that died
// before its marker write landed: another server refuses the session and
// writes the marker, and asks for another pass until Redis holds it.
func TestStreamDenyRestoresAMarkerLostWithItsServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		deny, client, _, _ := newTestStreamDeny(t)
		client.keys[StreamDenyKey("kept")] = fakeStreamDenyKey{value: streamDenyValue}
		if deny.Restore(t.Context(), []string{"lost", "kept"}) {
			t.Fatal("a pass that found a marker missing reported it held")
		}
		if !deny.Denied(t.Context(), "lost") {
			t.Fatal("the session with the lost marker is still served")
		}
		synctest.Wait()
		if got := client.keys[StreamDenyKey("lost")]; got.value != streamDenyValue || got.ttl != MaxTokenTTL {
			t.Fatalf("restored marker = %+v", got)
		}
		if !deny.Restore(t.Context(), []string{"lost", "kept"}) {
			t.Fatal("a pass that found every marker reported one missing")
		}
		if _, sets := client.counts(); sets != 1 {
			t.Fatalf("marker writes = %d, want only the lost one", sets)
		}
	})
}
