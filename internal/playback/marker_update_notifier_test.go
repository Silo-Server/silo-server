package playback

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

type markerUpdateTestBus struct {
	handlers []func(string)
	events   []string
}

func (b *markerUpdateTestBus) publish(_ context.Context, payload string) error {
	b.events = append(b.events, payload)
	for _, handler := range b.handlers {
		handler(payload)
	}
	return nil
}

func (b *markerUpdateTestBus) subscribe(_ context.Context, handler func(string)) error {
	b.handlers = append(b.handlers, handler)
	return nil
}

func newMarkerUpdateTestReplica(t *testing.T) (*MarkerUpdateNotifier, *dispatchTestConn) {
	t.Helper()
	sessions := NewSessionManager(0, 0)
	hub := NewRealtimeHub()
	session := startPlaybackTestSession(t, sessions, 1, "profile-a", 100, PlayDirect)
	return NewMarkerUpdateNotifier(sessions, hub), connectRealtimeTestConn(t, sessions, hub, session.ID)
}

func TestMarkerUpdateNotifierDeliversAcrossReplicasOnce(t *testing.T) {
	bus := &markerUpdateTestBus{}
	local, localConn := newMarkerUpdateTestReplica(t)
	remote, remoteConn := newMarkerUpdateTestReplica(t)
	ctx := context.Background()
	for _, notifier := range []*MarkerUpdateNotifier{local, remote, local} {
		if err := notifier.UseEventBus(ctx, bus.publish, bus.subscribe); err != nil {
			t.Fatal(err)
		}
	}
	if len(bus.handlers) != 2 {
		t.Fatalf("subscriptions = %d, want 2", len(bus.handlers))
	}
	segments := []models.MarkerSegment{
		{Kind: "credits", StartSeconds: 100, EndSeconds: 120},
		{Kind: "credits", StartSeconds: 150, EndSeconds: 180},
	}
	local.MarkersUpdated(ctx, &models.MediaFile{ID: 100, MarkerSegments: segments})
	if len(bus.events) != 1 {
		t.Fatalf("published events = %d, want 1 without rebroadcast", len(bus.events))
	}
	for name, conn := range map[string]*dispatchTestConn{"local": localConn, "remote": remoteConn} {
		if len(conn.messages) != 1 {
			t.Fatalf("%s messages = %d, want 1", name, len(conn.messages))
		}
		event := conn.messages[0].(EventEnvelope)
		var payload MarkersUpdatedPayload
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(payload.MarkerSegments, segments) {
			t.Fatalf("%s marker segments = %#v, want %#v", name, payload.MarkerSegments, segments)
		}
		if payload.Credits == nil || payload.Credits.Start != 150 || payload.Credits.End != 180 {
			t.Fatalf("%s credits = %#v, want the end credits", name, payload.Credits)
		}
	}
	var snapshot map[string]json.RawMessage
	if err := json.Unmarshal([]byte(bus.events[0]), &snapshot); err != nil {
		t.Fatal(err)
	}
	if len(snapshot) != 3 || snapshot["source_id"] == nil || snapshot["file_id"] == nil || snapshot["marker_segments"] == nil {
		t.Fatalf("event fields = %#v, want only source, file, and marker snapshot", snapshot)
	}

	local.MarkersUpdated(ctx, &models.MediaFile{ID: 100})
	for name, conn := range map[string]*dispatchTestConn{"local": localConn, "remote": remoteConn} {
		if len(conn.messages) != 2 {
			t.Fatalf("%s messages = %d, want marker removal update", name, len(conn.messages))
		}
		var cleared MarkersUpdatedPayload
		if err := json.Unmarshal(conn.messages[1].(EventEnvelope).Payload, &cleared); err != nil {
			t.Fatal(err)
		}
		if cleared.MarkerSegments == nil || len(cleared.MarkerSegments) != 0 || cleared.Intro != nil || cleared.Credits != nil || cleared.Recap != nil || cleared.Preview != nil {
			t.Fatalf("%s cleared markers = %#v", name, cleared)
		}
	}
}
