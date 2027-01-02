package events

import (
	"context"
	"testing"
)

type countingNotifier int

func (c *countingNotifier) NotifySignalsChanged(context.Context, int, string) { *c++ }

// A webhook applied between Home's layout read and its subscription must not
// leave the marker matching, or Home keeps the old rows.
func TestImportedStateChangesMarker(t *testing.T) {
	hub := NewHub("node", nil)
	envelopes, stop := hub.Subscribe()
	defer stop()
	before, other := hub.UserStateMarker(1, "viewer"), hub.UserStateMarker(1, "sibling")
	var calls countingNotifier
	NewImportedStateNotifier(hub, &calls).NotifySignalsChanged(t.Context(), 1, "viewer")
	if hub.UserStateMarker(1, "viewer") == before {
		t.Fatal("imported change left the marker matching")
	}
	if hub.UserStateMarker(1, "sibling") != other {
		t.Fatal("imported change reached another profile")
	}
	if env := <-envelopes; env.ProfileID != "viewer" || !env.V2Only || calls != 1 {
		t.Fatalf("envelope %+v, next called %d times", env, calls)
	}
}
