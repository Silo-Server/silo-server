package handlers

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/auth"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/taskmanager"
)

// dialEventsSocketV2 opens the v2 events socket for account 7 with role and
// query, and returns the connection and a reader that fails the test unless
// the next frame has the wanted type.
func dialEventsSocketV2(t *testing.T, h *EventsSocketV2, role, query string) (*websocket.Conn, func(wantType string) map[string]json.RawMessage) {
	t.Helper()
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	ticket, err := h.Tickets.Mint(t.Context(), evt.SocketIdentity{
		UserID: 7, Role: role, SessionID: "synthetic-session", ProfileID: "a",
		AccessExpiresAt: time.Now().Add(time.Minute), AccessFingerprint: "synthetic-scope",
	})
	if err != nil {
		t.Fatal(err)
	}
	dialer := websocket.Dialer{Subprotocols: []string{EventsSocketProtocol, eventsTicketProtocolPrefix + ticket}}
	conn, resp, err := dialer.DialContext(t.Context(), "ws"+strings.TrimPrefix(server.URL, "http")+query, nil)
	if resp != nil {
		t.Cleanup(func() { _ = resp.Body.Close() })
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn, func(wantType string) map[string]json.RawMessage {
		t.Helper()
		if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		_, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("reading %s frame: %v", wantType, err)
		}
		var frame map[string]json.RawMessage
		if err := json.Unmarshal(data, &frame); err != nil {
			t.Fatalf("frame is not JSON: %v (%s)", err, data)
		}
		if string(frame["type"]) != `"`+wantType+`"` {
			t.Fatalf("frame type = %s, want %q (frame: %s)", frame["type"], wantType, data)
		}
		return frame
	}
}

// The socket must answer control frames while a declared channel's snapshot
// query is blocked, then deliver the snapshot and later events in order.
func TestEventsSocketV2DeclaredChannelsSurviveSlowSnapshot(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	releaseSnapshot := sync.OnceFunc(func() { close(release) })
	defer releaseSnapshot()

	h, _ := socketTestHandler()
	hub := h.Events.hub
	h.Events = NewEventsHandler(hub, nil, blockedTaskLister{entered: entered, release: release}, nil, nil, nil)
	conn, readFrame := dialEventsSocketV2(t, h, "admin", "?channels=tasks")
	readFrame("hello")
	readFrame("subscribed")
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("snapshot query did not start")
	}

	pong := make(chan struct{}, 1)
	conn.SetPongHandler(func(payload string) error {
		if payload == "snapshot-probe" {
			pong <- struct{}{}
		}
		return nil
	})
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	type snapshotResult struct {
		data []byte
		err  error
	}
	snapshot := make(chan snapshotResult, 1)
	go func() {
		_, data, err := conn.ReadMessage()
		snapshot <- snapshotResult{data: data, err: err}
	}()
	if err := conn.WriteControl(websocket.PingMessage, []byte("snapshot-probe"), time.Now().Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-pong:
	case result := <-snapshot:
		t.Fatalf("socket ended before answering ping while snapshot was blocked: %v", result.err)
	case <-time.After(5 * time.Second):
		t.Fatal("socket reader did not answer ping while snapshot was blocked")
	}
	releaseSnapshot()
	result := <-snapshot
	if result.err != nil {
		t.Fatalf("reading released snapshot: %v", result.err)
	}
	var frame map[string]json.RawMessage
	if err := json.Unmarshal(result.data, &frame); err != nil {
		t.Fatal(err)
	}
	if string(frame["type"]) != `"snapshot"` || string(frame["channel"]) != `"tasks"` {
		t.Fatalf("snapshot frame = %s", result.data)
	}
	if err := hub.PublishJSON(t.Context(), evt.ChannelTasks, "tasks.changed", map[string]string{"id": "t1"}, evt.PublishOptions{}); err != nil {
		t.Fatalf("publishing: %v", err)
	}
	if event := readFrame("event"); string(event["channel"]) != `"tasks"` {
		t.Errorf("event channel = %s, want tasks", event["channel"])
	}
}

// blockedTaskLister keeps snapshot work pending until the test observes the
// socket reader answering a ping.
type blockedTaskLister struct {
	entered chan struct{}
	release <-chan struct{}
}

func (s blockedTaskLister) ListTasks(bool) []taskmanager.TaskInfo {
	close(s.entered)
	<-s.release
	return []taskmanager.TaskInfo{}
}

func TestResolveChannelSelectionDeniesByDefault(t *testing.T) {
	allowed := allowedChannelsForRole("user")

	subs, accepted, rejected := resolveChannelSelection(
		[]evt.EventChannel{evt.ChannelSessions, "bogus", evt.ChannelNotifications},
		allowed,
		"", // unbound: notifications requires a profile-bound ticket
	)

	if len(subs) != 0 || len(accepted) != 0 {
		t.Fatalf("nothing should have been accepted: subs=%v accepted=%v", subs, accepted)
	}
	codes := make(map[string]evt.EventChannel, len(rejected))
	for _, r := range rejected {
		codes[r.Code] = r.Channel
	}
	if codes["forbidden"] != evt.ChannelSessions {
		t.Errorf("sessions not rejected as forbidden: %v", rejected)
	}
	if codes["unknown_channel"] != "bogus" {
		t.Errorf("bogus not rejected as unknown: %v", rejected)
	}
	if codes["profile_required"] != evt.ChannelNotifications {
		t.Errorf("notifications not rejected as profile_required: %v", rejected)
	}
}

// TestResolveChannelSelectionBoundsTheAnswer is the amplification guard.
// Refusals quote the name they refuse, so once an unknown channel stopped
// closing the connection, the response grew with the request: a large selection
// of distinct garbage names produced a far larger subscribed frame, buffered
// server-side. The answer has to be bounded independently of the request.
func TestResolveChannelSelectionBoundsTheAnswer(t *testing.T) {
	requested := make([]evt.EventChannel, 0, 5000)
	for i := range 5000 {
		requested = append(requested, evt.EventChannel("bogus-"+strconv.Itoa(i)))
	}

	subs, accepted, rejected := resolveChannelSelection(requested, allowedChannelsForRole("user"), "")

	if len(subs) != 0 || len(accepted) != 0 {
		t.Fatalf("garbage names were accepted: subs=%v accepted=%v", subs, accepted)
	}
	// Every considered name is refused, plus exactly one entry for the overrun.
	if len(rejected) != maxRequestedChannels+1 {
		t.Fatalf("rejected %d entries, want %d", len(rejected), maxRequestedChannels+1)
	}
	overrun := rejected[len(rejected)-1]
	if overrun.Code != "too_many_channels" {
		t.Errorf("last rejection code = %q, want too_many_channels", overrun.Code)
	}

	// The response must not scale with the request, whatever the constants are.
	encoded, err := json.Marshal(evt.EventsSubscribedMessage{
		Type:     "subscribed",
		Channels: accepted,
		Rejected: rejected,
	})
	if err != nil {
		t.Fatalf("encoding subscribed frame: %v", err)
	}
	if len(encoded) > 8*1024 {
		t.Errorf("subscribed frame is %d bytes for a garbage selection", len(encoded))
	}
}

// TestResolveChannelSelectionRefusesPluginsChannel pins that the host-to-plugin
// dispatch channel is not reachable from a client connection, for any role.
func TestResolveChannelSelectionRefusesPluginsChannel(t *testing.T) {
	for _, role := range []string{"user", "admin"} {
		t.Run(role, func(t *testing.T) {
			subs, accepted, rejected := resolveChannelSelection(
				[]evt.EventChannel{evt.ChannelPlugins}, allowedChannelsForRole(role), "profile-1")

			if len(subs) != 0 || len(accepted) != 0 {
				t.Fatalf("%s was granted the plugins channel: %v", role, accepted)
			}
			if len(rejected) != 1 || rejected[0].Code != "unknown_channel" {
				t.Errorf("rejected = %v, want a single unknown_channel entry", rejected)
			}
		})
	}
}

// The two selection paths must report the same point in the profile's
// user_state stream, even when no socket was open during a change.
func TestUserStateMarkerOnSubscription(t *testing.T) {
	h, _ := socketTestHandler()
	scope := access.Scope{UserID: 7, ProfileID: "a", LibrariesRestricted: true, AllowedLibraryIDs: []int{1, 2}}
	validate := h.Validate
	h.Validate = func(ctx context.Context, proof evt.SocketIdentity) (context.Context, *auth.Claims, error) {
		return validate(access.SetScope(ctx, scope), proof)
	}
	conn, read := dialEventsSocketV2(t, h, "user", "?channels=catalog")
	read("hello")
	if _, ok := read("subscribed")["user_state_marker"]; ok {
		t.Fatal("a catalog-only subscriber learned about profile changes")
	}
	read("snapshot")
	if err := conn.WriteJSON(evt.EventsSubscribeMessage{Type: "subscribe", Channels: []evt.EventChannel{evt.ChannelUserState}}); err != nil {
		t.Fatal(err)
	}
	readMarker := func(next func(string) map[string]json.RawMessage) string {
		t.Helper()
		var marker string
		if err := json.Unmarshal(next("subscribed")["user_state_marker"], &marker); err != nil || marker == "" {
			t.Fatalf("expected a nonempty user state marker, decode error: %v", err)
		}
		return marker
	}
	initial := readMarker(read)
	declared := func() string {
		_, next := dialEventsSocketV2(t, h, "user", "?channels=user_state")
		next("hello")
		return readMarker(next)
	}
	for _, event := range []evt.Envelope{
		{Channel: evt.ChannelUserState, UserID: 7, ProfileID: "b"},
		{Channel: evt.ChannelUserState, UserID: 8, ProfileID: "a"},
		{Channel: evt.ChannelJobs, UserID: 7, ProfileID: "a"},
	} {
		if err := h.Events.hub.Publish(t.Context(), event); err != nil {
			t.Fatal(err)
		}
	}
	if declared() != initial {
		t.Fatal("a different viewer or channel invalidated Home")
	}
	publishUserStateEvent(t.Context(), h.Events.hub, 7, "a", "movie-1", "", "progress", userStateEventState{})
	if h.Events.HomeMarker(access.SetScope(t.Context(), scope), 7, "a") != declared() {
		t.Fatal("Home and the socket disagree while nothing changed")
	}
	progressed := declared()
	if progressed == initial {
		t.Fatal("a progress change left the opening layout current")
	}
	// Home lists the catalog, and a socket gets no snapshot of what it missed.
	if err := h.Events.hub.Publish(t.Context(), evt.Envelope{Channel: evt.ChannelCatalog, Event: "library.item_added"}); err != nil {
		t.Fatal(err)
	}
	if declared() == progressed {
		t.Fatal("a title added to a library left the opening layout current")
	}
	// The ticket already carries the new access, so no access_changed follows.
	before := scope
	scope.AllowedLibraryIDs = []int{1}
	if h.Events.HomeMarker(access.SetScope(t.Context(), before), 7, "a") == declared() {
		t.Fatal("a Home read before losing a library stayed current")
	}
}
