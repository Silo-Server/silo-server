package jellycompat

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/playback"
)

// The tests in this file cover issue #244: an Infuse Static=true direct play
// vanished from the admin Activity View mid-playback with a frozen position.
// Three defects compounded:
//
//  1. handlePlaybackReport resolved the play session strictly by PlaySessionId,
//     but a Static direct play that skipped PlaybackInfo reports under the
//     client's own generated id, so every progress report silently no-op'd and
//     the position never advanced.
//  2. With progress reports dropped, nothing refreshed the upstream session's
//     activity, so stale cleanup reaped it ~45s in while the client kept
//     streaming. HandleVideoStream never marked an in-flight transport the way
//     the native stream handler does.
//  3. ensureUpstreamPlayback early-returned whenever UpstreamSessionID was set
//     without checking the session still existed, so a reaped session was
//     never recreated and the stream card never came back.

// newReportLivenessHandler builds a PlaybackHandler with one stored play
// session whose upstream session id is registered in the fake session manager.
func newReportLivenessHandler(upstreamID string, registerUpstream bool) (*PlaybackHandler, *testCompatSessionManager, string, string) {
	codec := NewResourceIDCodec()
	version := testCompatVersion()
	source := testCompatSource(codec, version)
	encodedItemID := codec.EncodeStringID(EncodedIDItem, "movie-1")

	playbackStore := NewPlaybackSessionStore(time.Hour, nil)
	playbackStore.Put(PlaybackSession{
		ID:                       "play-1",
		CompatToken:              "token-1",
		ItemID:                   "movie-1",
		RouteItemID:              encodedItemID,
		UserID:                   "user-1",
		UpstreamSessionID:        upstreamID,
		UpstreamPlayMethod:       "direct",
		ProgressPersistenceKnown: true,
		MediaSources:             []PlaybackMediaSource{source},
	})

	sessions := map[string]*playback.Session{}
	if registerUpstream {
		sessions[upstreamID] = &playback.Session{
			ID:             upstreamID,
			PlayMethod:     playback.PlayDirect,
			BasePlayMethod: playback.PlayDirect,
		}
	}
	sessionMgr := &testCompatSessionManager{sessions: sessions}
	handler := &PlaybackHandler{
		codec:         codec,
		playbackStore: playbackStore,
		sessionMgr:    sessionMgr,
		tm:            keyedTranscodeManager(),
	}
	return handler, sessionMgr, encodedItemID, source.ID
}

func postProgressReport(handler *PlaybackHandler, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/Sessions/Playing/Progress", strings.NewReader(body))
	req = req.WithContext(context.WithValue(req.Context(), compatSessionKey,
		&Session{Token: "token-1", StreamAppUserID: 1, ProfileID: "profile-1"}))
	rec := httptest.NewRecorder()
	handler.HandleSessionPlayingProgress(rec, req)
	return rec
}

// TestHandlePlaybackReport_MediaSourceIDFallbackWhenItemUnknown covers clients
// that omit or send an unmatchable ItemId: the MediaSourceId in the report
// still identifies the play session.
func TestHandlePlaybackReport_MediaSourceIDFallbackWhenItemUnknown(t *testing.T) {
	handler, mgr, _, sourceID := newReportLivenessHandler("upstream-1", true)

	rec := postProgressReport(handler,
		`{"PlaySessionId":"infuse-client-psid","MediaSourceId":"`+sourceID+`","PositionTicks":600000000}`)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if len(mgr.progressUpdates) != 1 {
		t.Fatalf("UpdateProgress calls = %d, want 1 (MediaSourceId must resolve the play session)", len(mgr.progressUpdates))
	}
	if got := mgr.progressUpdates[0].sessionID; got != "upstream-1" {
		t.Fatalf("UpdateProgress session = %q, want upstream-1", got)
	}
}

// TestHandlePlaybackReport_ForeignTokenDoesNotMatch ensures the fallback stays
// scoped to the caller's own compat token: a report authenticated with a
// different token must not read or touch another user's play session.
func TestHandlePlaybackReport_ForeignTokenDoesNotMatch(t *testing.T) {
	handler, mgr, encodedItemID, sourceID := newReportLivenessHandler("upstream-1", true)

	req := httptest.NewRequest(http.MethodPost, "/Sessions/Playing/Progress", strings.NewReader(
		`{"PlaySessionId":"infuse-client-psid","ItemId":"`+encodedItemID+`","MediaSourceId":"`+sourceID+`","PositionTicks":600000000}`))
	req = req.WithContext(context.WithValue(req.Context(), compatSessionKey,
		&Session{Token: "other-token", StreamAppUserID: 2, ProfileID: "profile-2"}))
	rec := httptest.NewRecorder()
	handler.HandleSessionPlayingProgress(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if len(mgr.progressUpdates) != 0 {
		t.Fatalf("UpdateProgress calls = %d, want 0 (foreign token must not bind another caller's session)", len(mgr.progressUpdates))
	}
}

// TestHandlePlaybackReport_StoppedDoesNotReviveUpstream ensures the revival
// path does not resurrect a session for a Stopped report: stopping playback of
// an already-reaped session must stay a no-op teardown, not create a ghost.
func TestHandlePlaybackReport_StoppedDoesNotReviveUpstream(t *testing.T) {
	handler, mgr, _, sourceID := newReportLivenessHandler("upstream-reaped", false)

	req := httptest.NewRequest(http.MethodPost, "/Sessions/Playing/Stopped", strings.NewReader(
		`{"PlaySessionId":"play-1","MediaSourceId":"`+sourceID+`","PositionTicks":9000000000}`))
	req = req.WithContext(context.WithValue(req.Context(), compatSessionKey,
		&Session{Token: "token-1", StreamAppUserID: 1, ProfileID: "profile-1"}))
	rec := httptest.NewRecorder()
	handler.HandleSessionPlayingStopped(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if mgr.startCalls != 0 {
		t.Fatalf("StartSession calls = %d, want 0 (Stopped must not revive a reaped session)", mgr.startCalls)
	}
	if _, ok := handler.playbackStore.Get("play-1"); ok {
		t.Fatal("expected Stopped report to tear down the play session")
	}
}

// TestHandlePlaybackReport_StopViaUniqueRouteDoesNotTearDown proves a delayed
// Stopped report cannot use a same-item route to tear down a newer play.
func TestHandlePlaybackReport_StopViaUniqueRouteDoesNotTearDown(t *testing.T) {
	handler, mgr, encodedItemID, sourceID := newReportLivenessHandler("upstream-1", true)

	req := httptest.NewRequest(http.MethodPost, "/Sessions/Playing/Stopped", strings.NewReader(
		`{"PlaySessionId":"never-seen-psid","ItemId":"`+encodedItemID+`","MediaSourceId":"`+sourceID+`","PositionTicks":9000000000}`))
	req = req.WithContext(context.WithValue(req.Context(), compatSessionKey,
		&Session{Token: "token-1", StreamAppUserID: 1, ProfileID: "profile-1"}))
	rec := httptest.NewRecorder()
	handler.HandleSessionPlayingStopped(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if len(mgr.stopCalls) != 0 {
		t.Fatalf("StopSession calls = %v, want none", mgr.stopCalls)
	}
	if _, ok := handler.playbackStore.Get("play-1"); !ok {
		t.Fatal("route-only Stopped report tore down the active play session")
	}
	if len(mgr.progressUpdates) != 0 {
		t.Fatalf("progress updates = %+v, want none", mgr.progressUpdates)
	}
}

// Infuse reports under the PlaySessionId of its latest PlaybackInfo while its
// ID-less stream stays on a play that started before it (#7540).
func TestReportsUnderAnUnstreamedNegotiationReachTheStreamingPlay(t *testing.T) {
	const device = "device-1"
	newHandler := func(t *testing.T, streamingDevice, reportingDevice string, age time.Duration) (*PlaybackHandler, *testCompatSessionManager, func(id, event string)) {
		t.Helper()
		handler, mgr, itemID, sourceID := newReportLivenessHandler("upstream-1", true)
		if err := handler.playbackStore.Update("play-1", func(play *PlaybackSession) error {
			play.ClientDeviceID = streamingDevice
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		streaming, _ := handler.playbackStore.Get("play-1")
		if err := handler.playbackStore.PutNegotiated(PlaybackSession{
			ID: "play-2", CompatToken: "token-1", ClientDeviceID: reportingDevice, ItemID: "movie-1",
			RouteItemID: itemID, UserID: "user-1", MediaSources: streaming.MediaSources,
			CreatedAt: streaming.CreatedAt.Add(-age),
		}); err != nil {
			t.Fatal(err)
		}
		return handler, mgr, func(id, event string) {
			t.Helper()
			req := httptest.NewRequest(http.MethodPost, "/Sessions/Playing"+event, strings.NewReader(
				`{"PlaySessionId":"`+id+`","ItemId":"`+itemID+`","MediaSourceId":"`+sourceID+`","PositionTicks":600000000}`))
			req = req.WithContext(context.WithValue(req.Context(), compatSessionKey,
				&Session{Token: "token-1", StreamAppUserID: 1, ProfileID: "profile-1"}))
			rec := httptest.NewRecorder()
			handler.handlePlaybackReport(rec, req, event == "/Stopped")
			if rec.Code != http.StatusNoContent {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
			}
		}
	}

	for name, streamingDevice := range map[string]string{
		"negotiated twice": device,
		// A stream opened without PlaybackInfo records no device.
		"stream opened without PlaybackInfo": "",
	} {
		t.Run(name, func(t *testing.T) {
			handler, mgr, report := newHandler(t, streamingDevice, device, 0)
			report("play-2", "/Progress")
			if len(mgr.progressUpdates) != 1 || mgr.progressUpdates[0].sessionID != "upstream-1" || mgr.progressUpdates[0].position != 60 {
				t.Fatalf("progress updates = %+v, want 60s on upstream-1", mgr.progressUpdates)
			}
			report("play-2", "/Stopped")
			if _, ok := handler.playbackStore.Get("play-1"); ok || !slices.Contains(mgr.stopCalls, "upstream-1") {
				t.Fatalf("StopSession calls = %v, play still stored = %t, want upstream-1 stopped", mgr.stopCalls, ok)
			}
		})
	}

	// The stop may be a late one from an earlier play of the same item.
	t.Run("stop without an earlier report", func(t *testing.T) {
		handler, _, report := newHandler(t, device, device, 0)
		report("play-2", "/Stopped")
		if _, ok := handler.playbackStore.Get("play-1"); !ok {
			t.Fatal("a stop that never reported on the streaming play ended it")
		}
	})

	for name, negotiation := range map[string]struct {
		device string
		age    time.Duration
	}{
		// Clients that share an API key share the token.
		"another device": {device: "device-2"},
		// A late report from the previous play of the same item.
		"an earlier play": {device: device, age: time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			_, mgr, report := newHandler(t, device, negotiation.device, negotiation.age)
			report("play-2", "/Progress")
			if len(mgr.progressUpdates) != 0 {
				t.Fatalf("progress updates = %+v, want none", mgr.progressUpdates)
			}
		})
	}

	t.Run("a version that is not streaming", func(t *testing.T) {
		handler, mgr, report := newHandler(t, device, device, 0)
		if err := handler.playbackStore.Update("play-1", func(play *PlaybackSession) error {
			other := play.MediaSources[0]
			other.ID, other.FileID = "other-version", other.FileID+1
			play.MediaSources = append(play.MediaSources, other)
			play.UpstreamMediaFileID = other.FileID
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		report("play-2", "/Progress")
		if len(mgr.progressUpdates) != 0 {
			t.Fatalf("progress updates = %+v, want none", mgr.progressUpdates)
		}
	})

	// Negotiations with different tracks don't replace each other.
	t.Run("a late report from an older negotiation", func(t *testing.T) {
		handler, _, report := newHandler(t, device, device, 0)
		newer, _ := handler.playbackStore.Get("play-2")
		newer.ID, newer.NegotiationVariant, newer.CreatedAt = "play-3", "other track", newer.CreatedAt.Add(time.Second)
		if err := handler.playbackStore.PutNegotiated(*newer); err != nil {
			t.Fatal(err)
		}
		report("play-3", "/Progress")
		report("play-2", "/Progress")
		report("play-3", "/Stopped")
		if _, ok := handler.playbackStore.Get("play-1"); ok {
			t.Fatal("the late report kept the newer negotiation's stop from ending the play")
		}
	})

	// A repeated PlaybackInfo replaces the linked negotiation before it reports.
	t.Run("a late report after the linked negotiation was replaced", func(t *testing.T) {
		handler, _, report := newHandler(t, device, device, 0)
		linked, _ := handler.playbackStore.Get("play-2")
		for _, id := range []string{"play-3", "play-4"} {
			linked.ID, linked.NegotiationVariant, linked.CreatedAt = id, "other track", linked.CreatedAt.Add(time.Second)
			if err := handler.playbackStore.PutNegotiated(*linked); err != nil {
				t.Fatal(err)
			}
			if id == "play-3" {
				report(id, "/Progress")
			}
		}
		report("play-2", "/Progress")
		report("play-2", "/Stopped")
		if _, ok := handler.playbackStore.Get("play-1"); !ok {
			t.Fatal("the late stop ended the play")
		}
		report("play-4", "/Progress")
		report("play-4", "/Stopped")
		if _, ok := handler.playbackStore.Get("play-1"); ok {
			t.Fatal("the replacement's stop did not end the play")
		}
	})

	t.Run("a play reported under the client's own id", func(t *testing.T) {
		handler, _, report := newHandler(t, device, device, 0)
		if err := handler.playbackStore.Update("play-1", func(play *PlaybackSession) error {
			play.ClientPlaySessionID = "client-id"
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		report("play-2", "/Progress")
		report("client-id", "/Stopped")
		if _, ok := handler.playbackStore.Get("play-1"); ok {
			t.Fatal("the stop under the client's own id did not end the play")
		}
	})

	// An HLS client reports under the id in its stream URL.
	t.Run("a play that is not direct", func(t *testing.T) {
		handler, mgr, report := newHandler(t, device, device, 0)
		if err := handler.playbackStore.Update("play-1", func(play *PlaybackSession) error {
			play.UpstreamPlayMethod = string(playback.PlayTranscode)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		report("play-2", "/Progress")
		if play, _ := handler.playbackStore.Get("play-1"); play.ClientPlaySessionID != "" || len(mgr.progressUpdates) != 0 {
			t.Fatalf("alias = %q, progress updates = %+v, want none", play.ClientPlaySessionID, mgr.progressUpdates)
		}
	})

	t.Run("a session that no longer exists", func(t *testing.T) {
		handler, _, report := newHandler(t, device, device, 0)
		handler.playbackStore = unstreamedRouteStore{handler.playbackStore}
		report("replaced", "/Progress")
		if play, _ := handler.playbackStore.Get("play-1"); play.ClientPlaySessionID != "" {
			t.Fatalf("alias = %q, want none", play.ClientPlaySessionID)
		}
	})

	t.Run("a newer negotiation linked at the same time", func(t *testing.T) {
		handler, mgr, report := newHandler(t, device, device, 0)
		handler.playbackStore = racingStore{handler.playbackStore, func(store CompatPlaybackStore) {
			_ = store.Update("play-1", func(current *PlaybackSession) error {
				current.ClientPlaySessionID = "play-3"
				current.ClientNegotiatedAt = current.CreatedAt.Add(time.Second)
				return nil
			})
		}}
		report("play-2", "/Progress")
		if play, _ := handler.playbackStore.Get("play-1"); play.ClientPlaySessionID != "play-3" || len(mgr.progressUpdates) != 0 {
			t.Fatalf("alias = %q, progress updates = %+v, want play-3 and none", play.ClientPlaySessionID, mgr.progressUpdates)
		}
	})

	t.Run("a play that ended at the same time", func(t *testing.T) {
		handler, mgr, report := newHandler(t, device, device, 0)
		handler.playbackStore = racingStore{handler.playbackStore, func(store CompatPlaybackStore) { store.Delete("play-1") }}
		report("play-2", "/Progress")
		if len(mgr.progressUpdates) != 0 {
			t.Fatalf("progress updates = %+v, want none", mgr.progressUpdates)
		}
	})
}

// staticPlay opens a stream without PlaybackInfo as device-1. negotiate adds a
// PlaybackInfo session for the same file and reports progress under it.
func staticPlay(t *testing.T) (handler *PlaybackHandler, play *PlaybackSession, stream func(query string), negotiate func(id, device string, age time.Duration)) {
	t.Helper()
	handler, itemID, _ := newStaticDirectPlayHandler(t)
	sourceID := handler.codec.EncodeIntID(EncodedIDMediaSource, 42)
	stream = func(query string) {
		t.Helper()
		if rec := serveStaticStream(handler, itemID, "Static=true&DeviceId=device-1&MediaSourceId="+sourceID+query); rec.Code != http.StatusOK {
			t.Fatalf("stream status = %d, body = %s", rec.Code, rec.Body.String())
		}
	}
	stream("")
	play, err := handler.playbackStore.FindUnidentifiedPlayback("token-1", itemID, sourceID)
	if err != nil || play == nil {
		t.Fatalf("streaming play = %v, %v", play, err)
	}
	return handler, play, stream, func(id, device string, age time.Duration) {
		t.Helper()
		if err := handler.playbackStore.PutNegotiated(PlaybackSession{
			ID: id, CompatToken: "token-1", ClientDeviceID: device, ItemID: "movie-1", RouteItemID: itemID,
			UserID: "user-1", MediaSources: play.MediaSources, CreatedAt: play.CreatedAt.Add(age),
		}); err != nil {
			t.Fatal(err)
		}
		postProgressReport(handler, `{"PlaySessionId":"`+id+`","ItemId":"`+itemID+`","MediaSourceId":"`+sourceID+`","PositionTicks":600000000}`)
	}
}

// A stream opened without PlaybackInfo still names its device, so another
// device sharing the token can't move or end the play.
func TestStaticStreamKeepsAnotherDevicesReportsOut(t *testing.T) {
	for device, want := range map[string]int{"device-1": 1, "device-2": 0, "": 0} {
		t.Run("device "+device, func(t *testing.T) {
			handler, _, _, negotiate := staticPlay(t)
			negotiate("negotiated", device, 0)
			if updates := handler.sessionMgr.(*testCompatSessionManager).progressUpdates; len(updates) != want {
				t.Fatalf("progress updates = %+v, want %d", updates, want)
			}
		})
	}
}

// A client that starts sending its own id reports under it from then on.
func TestClientsOwnIDReplacesALinkedNegotiationForGood(t *testing.T) {
	handler, play, stream, negotiate := staticPlay(t)
	negotiate("linked", "device-1", time.Second)
	// With the negotiation gone, the route finds only the streaming play.
	handler.playbackStore.Delete("linked")
	stream("&PlaySessionId=client-id")
	negotiate("newer", "device-1", 2*time.Second)
	if play, _ := handler.playbackStore.Get(play.ID); play.ClientPlaySessionID != "client-id" {
		t.Fatalf("alias = %q, want client-id", play.ClientPlaySessionID)
	}
}

// unstreamedRouteStore finds play-2 by route. The real lookup picks any session
// for the item.
type unstreamedRouteStore struct{ CompatPlaybackStore }

func (s unstreamedRouteStore) FindByRoute(_, _ string) (*PlaybackSession, *PlaybackMediaSource, bool) {
	play, ok := s.Get("play-2")
	return play, nil, ok
}

// racingStore runs race right after a report has read the streaming play.
type racingStore struct {
	CompatPlaybackStore
	race func(CompatPlaybackStore)
}

func (s racingStore) FindUnidentifiedPlayback(compatToken, routeItemID, mediaSourceID string) (*PlaybackSession, error) {
	play, err := s.CompatPlaybackStore.FindUnidentifiedPlayback(compatToken, routeItemID, mediaSourceID)
	s.race(s.CompatPlaybackStore)
	return play, err
}

// racingStartSessionManager simulates a concurrent request winning the
// upstream-attach race: while this caller is inside StartSession, the store's
// play session is re-pointed at a different upstream id/method/file. winnerLocal
// says whether the winner attached in this process (so its native session is
// here) or on another replica.
type racingStartSessionManager struct {
	testCompatSessionManager
	store        CompatPlaybackStore
	winnerMethod string
	winnerFileID int
	winnerLocal  bool
}

func (m *racingStartSessionManager) StartSession(userID int, profileID string, fileID int, method playback.PlayMethod, transcodeAudio bool) (*playback.Session, error) {
	_ = m.store.Update("play-1", func(current *PlaybackSession) error {
		current.UpstreamSessionID = "upstream-winner"
		current.UpstreamPlayMethod = m.winnerMethod
		current.UpstreamMediaFileID = m.winnerFileID
		return nil
	})
	if m.winnerLocal {
		if m.sessions == nil {
			m.sessions = make(map[string]*playback.Session)
		}
		m.sessions["upstream-winner"] = &playback.Session{ID: "upstream-winner", MediaFileID: m.winnerFileID, PlayMethod: method}
	}
	return m.testCompatSessionManager.StartSession(userID, profileID, fileID, method, transcodeAudio)
}

// A Jellyfin player that has the whole file only sends reports, so those of a
// play sent as one response count as playback progress, measured against the
// version it streams. An HLS play's do not.
func TestReportsOfSingleResponsePlaysArePlaybackProgress(t *testing.T) {
	for method, want := range map[string]bool{
		string(playback.PlayDirect):    true,
		string(playback.PlayRemux):     true,
		string(playback.PlayTranscode): false,
	} {
		t.Run(method, func(t *testing.T) {
			h, mgr, item, source := newReportLivenessHandler("upstream-1", true)
			stored, _ := h.playbackStore.Get("play-1")
			play := *stored
			play.UpstreamPlayMethod = method
			play.MediaSources[0].Version.Duration = 3600
			play.UpstreamMediaFileID = play.MediaSources[0].FileID
			h.playbackStore.Put(play)
			rec := postProgressReport(h, `{"PlaySessionId":"play-1","ItemId":"`+item+`","MediaSourceId":"`+source+`","PositionTicks":1200000000}`)
			if rec.Code != http.StatusNoContent {
				t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
			}
			var wantReports []playback.PositionReport
			if want {
				wantReports = []playback.PositionReport{{Position: 120, Runtime: 3600}}
			}
			if !slices.Equal(mgr.positionReports, wantReports) {
				t.Fatalf("counted %+v, want %+v", mgr.positionReports, wantReports)
			}
		})
	}
}
