package jellycompat

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

type touchSessionManager struct {
	*testCompatSessionManager
	touches int
}

func (m *touchSessionManager) TouchActivity(id string) error {
	m.touches++
	m.sessions[id].LastActivityAt = time.Now()
	return nil
}

func TestSessionsExposeOnlyCallerActiveDeviceAndPingPreservesPosition(t *testing.T) {
	now := time.Now()
	store := NewPlaybackSessionStore(time.Hour, func() time.Time { return now })
	for _, s := range []PlaybackSession{
		{ID: "own", CompatToken: "caller", ClientDeviceID: "device-1", UpstreamSessionID: "native", ItemID: "movie-1"},
		{ID: "foreign", CompatToken: "other", ClientDeviceID: "device-1", UpstreamSessionID: "foreign"},
		{ID: "terminal", CompatToken: "caller", Terminal: true, UpstreamSessionID: "stopped"},
		{ID: "negotiated", CompatToken: "caller"},
	} {
		store.Put(s)
	}
	native := &playback.Session{ID: "native", UserID: 1, ProfileID: "profile-1", Position: 123, IsPaused: true, PlayMethod: playback.PlayDirect, LastActivityAt: now}
	manager := &touchSessionManager{testCompatSessionManager: &testCompatSessionManager{sessions: map[string]*playback.Session{"native": native}}}
	h := &PlaybackHandler{playbackStore: store, sessionMgr: manager, codec: NewResourceIDCodec(), cfg: &config.Config{}, content: &stubContentService{detail: &upstreamItemDetail{ContentID: "movie-1", Type: "movie"}}}
	session := &Session{Token: "caller", StreamAppUserID: 1, ProfileID: "profile-1", PseudoUserID: uuid.New()}
	rec := httptest.NewRecorder()
	h.HandleSessions(rec, viewerRequest("GET", "/?deviceId=device-1", "", "", "", session))
	var result []sessionInfoDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if rec.Code != 200 || len(result) != 1 || result[0].DeviceID != "device-1" || result[0].PlayState == nil || result[0].PlayState.PositionTicks != 1230000000 || result[0].PlayState.PlayMethod != "DirectPlay" || result[0].SupportsRemoteControl {
		t.Fatalf("sessions %d %+v %s", rec.Code, result, rec.Body.String())
	}
	// The play session ID alone authorizes the play's media requests, so the
	// list names the play by a value of Jellyfin's shape that is not that ID.
	if id := result[0].ID; strings.Contains(rec.Body.String(), `"own"`) || len(id) != 32 || strings.Trim(id, "0123456789abcdef") != "" {
		t.Errorf("SessionInfo.Id = %q, want 32 lowercase hex characters and no play session ID in %s", id, rec.Body.String())
	}
	// jellyfin-sdk-kotlin rejects the whole list when a required
	// SessionInfoDto or PlayerStateInfo field is missing or null.
	var raw []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"PlayableMediaTypes", "UserId", "LastActivityDate", "LastPlaybackCheckIn", "IsActive", "SupportsMediaControl", "SupportsRemoteControl", "HasCustomDeviceName", "SupportedCommands"} {
		if raw[0][key] == nil {
			t.Errorf("SessionInfoDto missing required %s: %s", key, rec.Body.String())
		}
	}
	playState, _ := raw[0]["PlayState"].(map[string]any)
	for _, key := range []string{"CanSeek", "IsPaused", "IsMuted", "RepeatMode", "PlaybackOrder"} {
		if playState[key] == nil {
			t.Errorf("PlayerStateInfo missing required %s: %s", key, rec.Body.String())
		}
	}
	now = now.Add(time.Second)
	rec = httptest.NewRecorder()
	h.HandleSessionPlayingPing(rec, viewerRequest("POST", "/?playSessionId=own", "", "", "", session))
	updated, _ := store.Get("own")
	if rec.Code != 204 || manager.touches != 1 || native.Position != 123 || !native.IsPaused || !updated.UpdatedAt.Equal(now) {
		t.Fatalf("ping changed playback state or missed touch: %d %+v", rec.Code, native)
	}
	rec = httptest.NewRecorder()
	h.HandleSessionPlayingPing(rec, viewerRequest("POST", "/?playSessionId=foreign", "", "", "", session))
	if rec.Code != 404 || manager.touches != 1 {
		t.Fatalf("foreign ping %d touches %d", rec.Code, manager.touches)
	}
	rec = httptest.NewRecorder()
	h.HandleSessions(rec, viewerRequest("GET", "/?controllableByUserId="+session.PseudoUserID.String(), "", "", "", session))
	if strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Fatal(rec.Body.String())
	}
}

func TestSocketKeepAliveAndRevocation(t *testing.T) {
	var valid atomic.Bool
	valid.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveCompatSocket(w, r, func(context.Context) bool { return valid.Load() }, 10*time.Millisecond)
	}))
	defer server.Close()
	conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if response != nil {
		defer func() { _ = response.Body.Close() }()
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	var msg wsMessage
	if err := conn.ReadJSON(&msg); err != nil {
		t.Fatal(err)
	}
	if msg.MessageType != "ForceKeepAlive" || string(msg.Data) != "60" || uuid.Validate(msg.MessageID) != nil {
		t.Fatalf("initial message %+v", msg)
	}
	forceID := msg.MessageID
	if err := conn.WriteJSON(wsMessage{MessageType: "KeepAlive"}); err != nil {
		t.Fatal(err)
	}
	if err := conn.ReadJSON(&msg); err != nil {
		t.Fatal(err)
	}
	if msg.MessageType != "KeepAlive" || uuid.Validate(msg.MessageID) != nil || msg.MessageID == forceID {
		t.Fatalf("response %+v", msg)
	}
	valid.Store(false)
	_, _, err = conn.ReadMessage()
	if !websocket.IsCloseError(err, websocket.ClosePolicyViolation) {
		t.Fatalf("revoked connection remained open: %v", err)
	}
}

func TestSocketRejectsMissingToken(t *testing.T) {
	rec := httptest.NewRecorder()
	NewSocketHandler(NewSessionStore(time.Hour, nil), nil)(rec, httptest.NewRequest("GET", "/socket", nil))
	if rec.Code != 401 {
		t.Fatal(rec.Code)
	}
}

// TestSessionsNowPlayingItemMatchesJellyfin: a session's NowPlayingItem
// carries the fields Jellyfin's SessionManager.GetItemInfo keeps, without
// People or media sources, and the streams of the playing version alone.
func TestSessionsNowPlayingItemMatchesJellyfin(t *testing.T) {
	now := time.Now()
	store := NewPlaybackSessionStore(time.Hour, func() time.Time { return now })
	store.Put(PlaybackSession{ID: "play-1", CompatToken: "caller", UpstreamSessionID: "native-1", ItemID: "movie-1"})
	native := &playback.Session{ID: "native-1", UserID: 1, ProfileID: "profile-1", MediaFileID: 78, PlayMethod: playback.PlayDirect, LastActivityAt: now}
	detail := richTestDetail("movie-1", "movie", "Sample Film")
	other := detail.Versions[0]
	other.FileID = 78
	other.SubtitleTracks = nil
	other.Container = "mp4"
	other.Duration = detail.Versions[0].Duration + 600
	detail.Versions = append(detail.Versions, other)
	h := &PlaybackHandler{
		playbackStore: store,
		sessionMgr:    &testCompatSessionManager{sessions: map[string]*playback.Session{"native-1": native}},
		codec:         NewResourceIDCodec(),
		cfg:           &config.Config{},
		content:       &stubContentService{detail: &detail},
	}
	session := &Session{Token: "caller", StreamAppUserID: 1, ProfileID: "profile-1", PseudoUserID: uuid.New()}
	rec := httptest.NewRecorder()
	h.HandleSessions(rec, viewerRequest(http.MethodGet, "/Sessions", "", "", "", session))
	var result []struct{ NowPlayingItem map[string]any }
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || len(result) != 1 || result[0].NowPlayingItem == nil {
		t.Fatalf("status=%d err=%v body=%s", rec.Code, err, rec.Body.String())
	}
	item := result[0].NowPlayingItem
	for _, key := range []string{"Overview", "Genres", "ProviderIds", "Path", "Chapters", "Studios"} {
		if _, ok := item[key]; !ok {
			t.Errorf("NowPlayingItem missing %s", key)
		}
	}
	for _, key := range []string{"People", "MediaSources", "SortName", "CanDownload", "MediaSourceCount"} {
		if _, ok := item[key]; ok {
			t.Errorf("NowPlayingItem has %s", key)
		}
	}
	// Every first-version field describes the version playing, not the
	// item's first version.
	if item["Container"] != "mp4" {
		t.Errorf("Container = %v, want the playing version's mp4", item["Container"])
	}
	if want := float64(secondsToTicks(float64(other.Duration))); item["RunTimeTicks"] != want {
		t.Errorf("RunTimeTicks = %v, want the playing version's %v", item["RunTimeTicks"], want)
	}
	if streams, _ := item["MediaStreams"].([]any); len(streams) != 2 {
		t.Errorf("MediaStreams = %v, want the playing version's video and audio streams", item["MediaStreams"])
	}
}

// A play through a TranscodingUrl is a Jellyfin Transcode even when the server
// only copies the video, as Jellyfin reports it; a progressive remux is a
// DirectStream.
func TestSessionsReportHLSCopyAsTranscode(t *testing.T) {
	for _, tc := range []struct{ upstreamMethod, want string }{{"transcode", "Transcode"}, {"remux", "DirectStream"}} {
		store := NewPlaybackSessionStore(time.Hour, nil)
		store.Put(PlaybackSession{ID: "own", CompatToken: "caller", UpstreamSessionID: "native", UpstreamPlayMethod: tc.upstreamMethod, ItemID: "movie-1"})
		native := &playback.Session{ID: "native", UserID: 1, ProfileID: "profile-1", PlayMethod: playback.PlayRemux, LastActivityAt: time.Now()}
		h := &PlaybackHandler{playbackStore: store, sessionMgr: &testCompatSessionManager{sessions: map[string]*playback.Session{"native": native}}, codec: NewResourceIDCodec(), cfg: &config.Config{}, content: &stubContentService{detail: &upstreamItemDetail{ContentID: "movie-1", Type: "movie"}}}
		rec := httptest.NewRecorder()
		h.HandleSessions(rec, viewerRequest("GET", "/", "", "", "", &Session{Token: "caller", StreamAppUserID: 1, ProfileID: "profile-1", PseudoUserID: uuid.New()}))
		var result []sessionInfoDTO
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || len(result) != 1 || result[0].PlayState == nil {
			t.Fatalf("%s: sessions %d %s (%v)", tc.upstreamMethod, rec.Code, rec.Body.String(), err)
		}
		if got := result[0].PlayState.PlayMethod; got != tc.want {
			t.Errorf("%s play reported as %q, want %q", tc.upstreamMethod, got, tc.want)
		}
	}
}
