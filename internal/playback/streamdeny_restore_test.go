package playback

import (
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"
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

// TestStreamDenyRestoreWithoutAnAnswerFromRedis covers a Redis that is down or
// stalled: this process refuses the stopped sessions from the database alone,
// keeps cache room for the sessions that play, and the marker follows once
// Redis is back even though this process already knows of the stop.
func TestStreamDenyRestoreWithoutAnAnswerFromRedis(t *testing.T) {
	for _, stalled := range []bool{false, true} {
		t.Run(fmt.Sprintf("stalled=%t", stalled), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				deny, client, _, _ := newTestStreamDeny(t)
				if stalled {
					client.readStall = time.Hour
				} else {
					client.setErr(errors.New("connection refused"))
				}
				ids := make([]string, 3*streamDenyCacheMax)
				for i := range ids {
					ids[i] = fmt.Sprintf("stopped-%d", i)
				}
				began := time.Now()
				if deny.Restore(t.Context(), ids) {
					t.Fatal("an unread Redis reported every marker held")
				}
				if took := time.Since(began); took > streamDenyRestoreTimeout {
					t.Fatalf("restore took %s", took)
				}
				if !deny.Denied(t.Context(), ids[0]) {
					t.Fatal("the newest stop is still served")
				}
				if len(deny.cache) > streamDenyRestoreLearn {
					t.Fatalf("restore cached %d stops, want at most %d", len(deny.cache), streamDenyRestoreLearn)
				}

				client.readStall = 0
				client.setErr(nil)
				deny.Restore(t.Context(), ids[:1])
				synctest.Wait()
				if _, held := client.keys[StreamDenyKey(ids[0])]; !held {
					t.Fatal("the marker was not written once Redis was back")
				}
			})
		})
	}
}

// TestStreamDenyRestoreRefillsAnEmptyRedisInParts covers a Redis that lost its
// keys: one pass writes a bounded number of markers and later passes the rest.
func TestStreamDenyRestoreRefillsAnEmptyRedisInParts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		deny, client, _, _ := newTestStreamDeny(t)
		ids := make([]string, 2*streamDenyRestoreWrites+1)
		for i := range ids {
			ids[i] = fmt.Sprintf("stopped-%d", i)
		}
		passes := 0
		for held := false; !held; passes++ {
			if passes > 5 {
				t.Fatal("the markers never came back")
			}
			before := len(client.keys)
			held = deny.Restore(t.Context(), ids)
			// A stop whose marker waits for a later pass is refused already.
			if known, _ := deny.cached(ids[len(ids)-1]); !known {
				t.Fatal("the oldest stop is still served after the first pass")
			}
			synctest.Wait()
			if wrote := len(client.keys) - before; wrote > streamDenyRestoreWrites {
				t.Fatalf("one pass wrote %d markers", wrote)
			}
		}
		if len(client.keys) != len(ids) {
			t.Fatalf("markers = %d, want %d", len(client.keys), len(ids))
		}
	})
}
