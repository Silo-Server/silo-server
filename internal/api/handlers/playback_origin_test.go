package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// startWithOriginV2 posts request as the authorized test profile and returns
// the raw answer.
func startWithOriginV2(t *testing.T, h *PlaybackHandler, request playback.StartRequestV3) *httptest.ResponseRecorder {
	t.Helper()
	rr := httptest.NewRecorder()
	body := marshalV3StartRequest(t, request)
	serveStartPlaybackV2(t, h, rr, httptest.NewRequest(http.MethodPost, "/api/v2/playback/start", strings.NewReader(body)).WithContext(newAuthorizedPlaybackContext()))
	return rr
}

// TestTVPlayRecordsItsOriginAndNoResumePoint pins what a play started from a
// TV channel leaves behind. A channel is wherever its schedule is, so the
// position it stops at is not a place the viewer chose: the title's resume
// point stays where the viewer left it, and the admin history row says the
// play came from TV. The same start without the label is the control: it
// moves the resume point and is recorded as a library play.
func TestTVPlayRecordsItsOriginAndNoResumePoint(t *testing.T) {
	for _, tc := range []struct {
		name       string
		origin     playback.PlayOriginV3
		client     bool
		wantOrigin string
		wantResume float64
	}{
		{name: "a TV play", origin: playback.PlayOriginTVV3, client: true, wantOrigin: "tv", wantResume: 900},
		{name: "a start that names no origin", wantOrigin: "", wantResume: 1500},
		{name: "a start that names the library", origin: playback.PlayOriginLibraryV3, wantOrigin: "", wantResume: 1500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newPlaybackTestStore(t)
			if err := store.SetProgress(context.Background(), "profile-1", "movie-1", 900, 3600, userstore.ProgressThresholds{}); err != nil {
				t.Fatalf("seed progress: %v", err)
			}
			manager := playback.NewSessionManager(0, 0)
			handler := newKeyedPlaybackHandler(manager, testPlaybackFileResolver{file: v3HandlerFixtureFile(t)})
			handler.SettingsRepo = &mutablePlaybackSettingsV3{values: map[string]string{}}
			handler.StoreProvider = testUserStoreProvider{store: store}
			handler.ItemAccess = allowAllPlaybackItemAccess{}
			handler.AdminStore = &recordingPlaybackAdminStore{}

			request := v3HandlerStartRequest()
			request.Origin = tc.origin
			start := 1200.0
			request.StartPosition = &start
			if tc.client {
				request.ProgressPersistence = playback.ProgressPersistenceClientV3
			}
			response := startPlayableDecisionV2(t, handler, marshalV3StartRequest(t, request))
			session, err := manager.GetSession(response.PlaybackPlan.SessionID)
			if err != nil {
				t.Fatalf("GetSession: %v", err)
			}
			session.Position = 1500
			handler.persistStopAndHistory(context.Background(), session)

			progress, err := store.GetProgress(context.Background(), "profile-1", "movie-1")
			if err != nil || progress == nil || progress.PositionSeconds != tc.wantResume {
				t.Errorf("resume point after the play = %+v, %v; want %v", progress, err, tc.wantResume)
			}
			entry, err := handler.buildAdminHistoryEntry(context.Background(), session)
			if err != nil || entry == nil || entry.Origin != tc.wantOrigin {
				t.Errorf("history entry = %+v, %v; want origin %q", entry, err, tc.wantOrigin)
			}
		})
	}
}

// TestStartPlaybackV2RefusesABadOrigin pins the two starts the label makes
// invalid: an origin the server does not know, and a TV play that would write
// the channel's position as the title's resume point. Both are the caller's
// mistake, a 400, and neither leaves a session behind.
func TestStartPlaybackV2RefusesABadOrigin(t *testing.T) {
	start := 600.0
	for name, mutate := range map[string]func(*playback.StartRequestV3){
		"an unknown origin":          func(r *playback.StartRequestV3) { r.Origin = "cinema" },
		"tv without client progress": func(r *playback.StartRequestV3) { r.Origin = playback.PlayOriginTVV3 },
		"tv with server progress and a position": func(r *playback.StartRequestV3) {
			r.Origin, r.ProgressPersistence, r.StartPosition = playback.PlayOriginTVV3, playback.ProgressPersistenceServerV3, &start
		},
	} {
		t.Run(name, func(t *testing.T) {
			manager := playback.NewSessionManager(0, 0)
			handler := newKeyedPlaybackHandler(manager, testPlaybackFileResolver{file: v3HandlerFixtureFile(t)})
			handler.SettingsRepo = &mutablePlaybackSettingsV3{values: map[string]string{}}
			handler.ItemAccess = allowAllPlaybackItemAccess{}
			request := v3HandlerStartRequest()
			mutate(&request)
			if rr := startWithOriginV2(t, handler, request); rr.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400: %s", rr.Code, rr.Body.String())
			}
			if sessions := manager.AllSessions(); len(sessions) != 0 {
				t.Errorf("%d sessions were left behind", len(sessions))
			}
		})
	}
}

type denyingPlaybackItemAccess struct{}

func (denyingPlaybackItemAccess) EnsureAccessible(context.Context, string, catalog.AccessFilter) error {
	return catalog.ErrItemNotFound
}

// TestOriginTVGrantsNothing pins that the label is only a label. A profile
// that may not play a file is refused the same way whether or not its start
// claims the play came from a TV channel: tune is where a channel's file is
// offered, and a client that skips it and names any file gets no more than
// it would have without the claim.
func TestOriginTVGrantsNothing(t *testing.T) {
	answer := func(origin playback.PlayOriginV3) (int, string, int) {
		t.Helper()
		manager := playback.NewSessionManager(0, 0)
		handler := newKeyedPlaybackHandler(manager, testPlaybackFileResolver{file: v3HandlerFixtureFile(t)})
		handler.SettingsRepo = &mutablePlaybackSettingsV3{values: map[string]string{}}
		handler.ItemAccess = denyingPlaybackItemAccess{}
		request := v3HandlerStartRequest()
		start := 600.0
		request.StartPosition, request.ProgressPersistence, request.Origin = &start, playback.ProgressPersistenceClientV3, origin
		rr := startWithOriginV2(t, handler, request)
		return rr.Code, rr.Body.String(), len(manager.AllSessions())
	}
	plainCode, plainBody, _ := answer("")
	tvCode, tvBody, sessions := answer(playback.PlayOriginTVV3)
	if plainCode < 400 {
		t.Fatalf("the control start was not refused (%d), so the case proves nothing: %s", plainCode, plainBody)
	}
	if tvCode != plainCode || tvBody != plainBody || sessions != 0 {
		t.Errorf("a start claiming tv = %d %s with %d sessions; want the refusal a plain start gets, %d %s", tvCode, tvBody, sessions, plainCode, plainBody)
	}
}

// tvStartV3 makes a start the one a client sends after a tune.
func tvStartV3(start *playback.StartRequestV3) {
	position := 600.0
	start.Origin, start.ProgressPersistence, start.StartPosition = playback.PlayOriginTVV3, playback.ProgressPersistenceClientV3, &position
}

// TestTVPlayKeepsItsOriginThroughARestart pins that a play started from a TV
// channel is still a TV play after the API restarts under it. Its recovery
// card is written with the label, and the session the owner's next request
// rebuilds from that card carries it, so Activity does not turn the play
// into a library play at every deploy.
func TestTVPlayKeepsItsOriginThroughARestart(t *testing.T) {
	f := newHeaderAuthRestartFixtureV3(t, tvStartV3)
	if card := f.recipes.cards[f.started.SessionID]; card.Origin != "tv" {
		t.Errorf("the recovery card's origin is %q, want tv", card.Origin)
	}
	restarted := f.restart()
	rr := httptest.NewRecorder()
	restarted.HandleGetTranscodeManifest(rr, transcodeServeRequestV3(newAuthorizedPlaybackContext(), f.started.SessionID, ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("manifest after restart = %d (%s)", rr.Code, rr.Body.String())
	}
	rebuilt, err := restarted.sessionMgr.GetSession(f.started.SessionID)
	if err != nil || rebuilt.Origin != "tv" {
		t.Errorf("the rebuilt session = %+v, %v; want origin tv", rebuilt, err)
	}
}

// TestTVPlayKeepsItsOriginWhenItsTranscodeMoves pins the label on the
// recovery card that follows a transcode to another node: the card written
// for the move is the one the next restart rebuilds the session from.
func TestTVPlayKeepsItsOriginWhenItsTranscodeMoves(t *testing.T) {
	f := newHeaderAuthRestartFixtureV3(t, tvStartV3)
	f.nodes[f.startedOn].Close()
	restarted := f.restart()
	rr := httptest.NewRecorder()
	restarted.HandleGetTranscodeManifest(rr, transcodeServeRequestV3(newAuthorizedPlaybackContext(), f.started.SessionID, ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("manifest after restart with a dead node = %d (%s)", rr.Code, rr.Body.String())
	}
	card := f.recipes.cards[f.started.SessionID]
	if card.TranscodeNodeURL != f.other {
		t.Fatalf("the recovery card names node %q, want the one the transcode moved to, %q", card.TranscodeNodeURL, f.other)
	}
	if card.Origin != "tv" {
		t.Errorf("the moved recovery card's origin is %q, want tv", card.Origin)
	}
}

// startTVPlayV2 starts a TV play on a replica of its own and returns the
// replica and the play's session.
func startTVPlayV2(t *testing.T) (*PlaybackHandler, *playback.Session) {
	t.Helper()
	manager := playback.NewSessionManager(0, 0)
	handler := newKeyedPlaybackHandler(manager, testPlaybackFileResolver{file: v3HandlerFixtureFile(t)})
	handler.SettingsRepo = &mutablePlaybackSettingsV3{values: map[string]string{}}
	handler.ItemAccess = allowAllPlaybackItemAccess{}
	request := v3HandlerStartRequest()
	tvStartV3(&request)
	response := startPlayableDecisionV2(t, handler, marshalV3StartRequest(t, request))
	session, err := manager.GetSession(response.PlaybackPlan.SessionID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	return handler, session
}

// TestTVPlayStoppedOnAnotherReplicaIsRecordedAsTV pins the label on a play
// whose stop reaches a replica that holds no copy of its session and finds
// no live row: the history row is written from the attempt the start
// recorded, and it says the play came from TV.
func TestTVPlayStoppedOnAnotherReplicaIsRecordedAsTV(t *testing.T) {
	started, session := startTVPlayV2(t)
	admin := &recordingPlaybackAdminStore{}
	other := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0), testPlaybackFileResolver{file: v3HandlerFixtureFile(t)})
	other.PlanStoreV3, other.InstallationID, other.AdminStore = started.PlanStoreV3, serviceInstallation, admin
	other.StoreProvider = testUserStoreProvider{store: newPlaybackTestStore(t)}

	caller := PlaybackCaller{UserID: session.UserID, ProfileID: session.ProfileID, InstallationID: serviceInstallation}
	if _, err := other.StopPlaybackV2(newAuthorizedPlaybackContext(), caller, session.ID, PlaybackStopCommand{StopID: uuid.NewString()}); err != nil {
		t.Fatalf("stop on the other replica: %v", err)
	}
	if len(admin.history) != 1 || admin.history[0].SessionID != session.ID || admin.history[0].Origin != "tv" {
		t.Errorf("admin history = %+v; want the one play, with origin tv", admin.history)
	}
}

// TestACopyThatLostTheLabelTakesItFromTheLiveRow pins the two places a copy
// of a TV play that does not know its origin learns it from the row the
// play's replica synced: a session rebuilt from a stream token, whose card
// carries no client facts, and a play ended from a snapshot. Both stay TV
// plays in Activity and in history. A row of another account's gives
// nothing.
func TestACopyThatLostTheLabelTakesItFromTheLiveRow(t *testing.T) {
	_, session := startTVPlayV2(t)
	for name, tc := range map[string]struct {
		rowOwner int
		want     string
	}{
		"its own row":           {rowOwner: session.UserID, want: "tv"},
		"another account's row": {rowOwner: session.UserID + 1},
	} {
		t.Run(name, func(t *testing.T) {
			row := *session
			row.UserID = tc.rowOwner
			admin := &liveRowAdminStore{live: &row}

			rebuilding := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
			rebuilding.AdminStore = admin
			card := playback.NewDirectRecipeCard(session.ID, session.UserID, session.ProfileID, session.MediaFileID)
			rebuilt := rebuilding.tm.ReconstructSession(t.Context(), session.ID, session.UserID, card)
			if rebuilt == nil || rebuilt.Origin != tc.want {
				t.Errorf("the session rebuilt from a token = %+v; want origin %q", rebuilt, tc.want)
			}

			ending := newFinishHistoryReplica(newPlaybackTestStore(t), admin, v3HandlerFixtureFile(t))
			ending.mgr.FinishDetached(context.Background(), playback.Session{
				ID: session.ID, UserID: session.UserID, ProfileID: session.ProfileID, MediaFileID: session.MediaFileID, Position: 900,
			})
			if len(admin.history) != 1 || admin.history[0].Origin != tc.want {
				t.Errorf("history of the play ended from a snapshot = %+v; want one row with origin %q", admin.history, tc.want)
			}
		})
	}
}
