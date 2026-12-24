package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/access"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/watchsync"
)

// controlRestartFixture starts a direct play and then stands in for API servers
// that hold no copy of it: they share only the attempt rows and the Redis
// recipes, and never see a media request for it.
type controlRestartFixture struct {
	sessionID string
	attempts  *playback.MemoryPlanStoreV3
	recipes   *recordingRecipeCardStoreV3
	configure func(*PlaybackHandler)
}

func newControlRestartFixture(t *testing.T, proxied bool, features ...string) *controlRestartFixture {
	t.Helper()
	file := v3HandlerFixtureFile(t)
	f := &controlRestartFixture{attempts: playback.NewMemoryPlanStoreV3(), recipes: &recordingRecipeCardStoreV3{}}
	f.configure = func(h *PlaybackHandler) {
		h.fileResolver = testPlaybackFileResolver{file: file}
		h.JWTSecret = "test-secret"
		h.SettingsRepo = &mutablePlaybackSettingsV3{values: map[string]string{}}
		h.ItemAccess = allowAllPlaybackItemAccess{}
		h.PlanStoreV3 = f.attempts
		h.SessionRecipeStore = f.recipes
		h.ProxyGrantStore = &recordingRecipeCardStoreV3{}
		h.RealtimeHub = playback.NewRealtimeHub()
		h.InstallationID = controlInstallation
		if proxied {
			h.NodePlanner = &recordingNodePlannerV3{plan: nodepool.Plan{ProxyNode: &nodepool.Node{ID: 51, URL: "http://proxy-1"}}}
		}
	}
	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
	f.configure(handler)
	start := v3HandlerStartRequest()
	start.ClientFeatures = append(start.ClientFeatures, features...)
	rr := httptest.NewRecorder()
	serveStartPlaybackV2(t, handler, rr, httptest.NewRequest(http.MethodPost, "/api/v2/playback/start", strings.NewReader(marshalV3StartRequest(t, start))).WithContext(newAuthorizedPlaybackContext()))
	var started playback.DecisionResponseV3
	if rr.Code != http.StatusCreated || json.Unmarshal(rr.Body.Bytes(), &started) != nil || started.PlaybackPlan == nil {
		t.Fatalf("start status=%d body=%s", rr.Code, rr.Body.String())
	}
	if got := strings.HasPrefix(started.PlaybackPlan.Stream.URL, "http://proxy-1/"); got != proxied {
		t.Fatalf("stream url %q, want proxied %v", started.PlaybackPlan.Stream.URL, proxied)
	}
	f.sessionID = started.SessionID
	return f
}

// server is an API server with nothing in memory.
func (f *controlRestartFixture) server(tickets *PlaybackControlTicketStore) (*PlaybackControlSocketV2, *playback.SessionManager) {
	manager := playback.NewSessionManager(0, 0)
	pb := newKeyedPlaybackHandler(manager)
	f.configure(pb)
	return &PlaybackControlSocketV2{Playback: pb, Tickets: tickets, lanes: map[string]*playbackControlLane{},
		Validate: func(ctx context.Context, proof evt.SocketIdentity) (context.Context, *auth.Claims, error) {
			ctx = apimw.SetProfileID(access.SetScope(ctx, access.Scope{}), proof.ProfileID)
			return ctx, &auth.Claims{UserID: proof.UserID, Role: proof.Role, SessionID: proof.SessionID}, nil
		}}, manager
}

func controlRestartIdentity(userID int, profileID string) evt.SocketIdentity {
	return evt.SocketIdentity{UserID: userID, Role: "user", SessionID: "login-1", ProfileID: profileID, AccessExpiresAt: time.Now().Add(time.Minute)}
}

func (f *controlRestartFixture) saveSample(t *testing.T, sample playback.ProgressSampleV3) {
	t.Helper()
	if _, err := f.attempts.ApplyProgress(t.Context(), f.sessionID, sample); err != nil {
		t.Fatal(err)
	}
}

// After an API restart a control ticket can be the only request that reaches
// the API: a proxy serves the media, or the player already holds the file. The
// ticket used to answer 503 for the rest of the play.
func TestControlTicketRestoresTheSessionAfterAnAPIRestart(t *testing.T) {
	for _, test := range []struct {
		name     string
		proxied  bool
		features []string
	}{
		{name: "token stream from the API"},
		{name: "token stream from a proxy", proxied: true},
		{name: "header-authenticated stream from the API", features: []string{playback.FeatureHeaderAuthenticatedMediaV3}},
		{name: "header-authenticated stream from a proxy", proxied: true, features: []string{playback.FeatureHeaderAuthenticatedMediaV3, playback.FeatureAuthorizedMediaOriginsV3}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newControlRestartFixture(t, test.proxied, test.features...)
			f.saveSample(t, playback.ProgressSampleV3{Sequence: 3, Position: 321, IsPaused: true})
			restarted, manager := f.server(NewPlaybackControlTicketStore(nil))

			if _, _, err := restarted.Mint(t.Context(), controlRestartIdentity(1, "profile-1"), f.sessionID, controlInstallation, nil); err != nil {
				t.Fatalf("mint after a restart: %v", err)
			}
			session, err := manager.ControllableSession(f.sessionID)
			if err != nil {
				t.Fatal(err)
			}
			// A paused play taken for a playing one would expire within a minute.
			if !session.IsPaused || session.Position != 321 {
				t.Fatalf("restored session paused=%v position=%v, want the last accepted sample", session.IsPaused, session.Position)
			}
			if header := len(test.features) > 0; session.RequireMediaAuthorization != header {
				t.Fatalf("restored session requires media authorization = %v, want %v", session.RequireMediaAuthorization, header)
			}
			// Synced as a live session, it would hold a stream slot on every server.
			if synced := manager.AllSessions(); len(synced) != 0 {
				t.Fatalf("live sessions = %d, want the control copy left out", len(synced))
			}
		})
	}
}

// Restoring a session for a ticket grants nothing a media request's rebuild
// would refuse, and a refusal leaves no session behind.
func TestControlTicketRestoreRefusals(t *testing.T) {
	stop := func(t *testing.T, f *controlRestartFixture) {
		if _, _, err := f.attempts.StopAttempt(t.Context(), f.sessionID, uuid.NewString(), nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, test := range []struct {
		name     string
		identity evt.SocketIdentity
		install  string
		mutate   func(*testing.T, *controlRestartFixture, *PlaybackHandler)
		want     error
	}{
		{name: "another account", identity: controlRestartIdentity(2, "profile-1"), want: playback.ErrSessionNotFound},
		{name: "another profile", identity: controlRestartIdentity(1, "profile-2"), want: playback.ErrSessionNotFound},
		{name: "another installation", identity: controlRestartIdentity(1, "profile-1"), install: controlOtherInstallation, want: ErrPlaybackControlSocketInstallation},
		{name: "ended while the server was down", identity: controlRestartIdentity(1, "profile-1"), want: ErrPlaybackControlSocketSessionEnded,
			mutate: func(t *testing.T, f *controlRestartFixture, _ *PlaybackHandler) { stop(t, f) }},
		{name: "denied", identity: controlRestartIdentity(1, "profile-1"), want: ErrPlaybackControlSocketSessionResuming,
			mutate: func(t *testing.T, f *controlRestartFixture, h *PlaybackHandler) {
				h.StreamDeny = relayStreamDeny(t)
				h.StreamDeny.Deny(t.Context(), f.sessionID)
			}},
		{name: "recipe of a superseded plan", identity: controlRestartIdentity(1, "profile-1"), want: ErrPlaybackControlSocketSessionResuming,
			mutate: func(t *testing.T, f *controlRestartFixture, _ *PlaybackHandler) {
				card, stored := f.recipes.cards[f.sessionID]
				if !stored {
					t.Fatal("no recipe was stored")
				}
				card.PlanID = "plan:superseded"
				f.recipes.cards[f.sessionID] = card
			}},
		{name: "recipes unreadable", identity: controlRestartIdentity(1, "profile-1"), want: ErrPlaybackControlSocketUnavailable,
			mutate: func(_ *testing.T, f *controlRestartFixture, _ *PlaybackHandler) {
				f.recipes.lookupErr = errors.New("connection refused")
			}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newControlRestartFixture(t, true)
			restarted, manager := f.server(NewPlaybackControlTicketStore(nil))
			if test.mutate != nil {
				test.mutate(t, f, restarted.Playback)
			}
			install := controlInstallation
			if test.install != "" {
				install = test.install
			}
			if _, _, err := restarted.Mint(t.Context(), test.identity, f.sessionID, install, nil); !errors.Is(err, test.want) {
				t.Fatalf("mint = %v, want %v", err, test.want)
			}
			if _, err := manager.ControllableSession(f.sessionID); err == nil {
				t.Fatal("a refused ticket left a session behind")
			}
		})
	}
}

// A load balancer can send the handshake to a server other than the one that
// minted the ticket, which holds no copy of the session either.
func TestControlHandshakeRestoresTheSessionOnAnotherServer(t *testing.T) {
	base := newControlSocketFixture(t)
	f := newControlRestartFixture(t, true)
	tickets := NewPlaybackControlTicketStore(nil)
	minting, _ := f.server(tickets)
	upgrading, manager := f.server(tickets)
	ticket, _, err := minting.Mint(t.Context(), controlRestartIdentity(1, "profile-1"), f.sessionID, controlInstallation, nil)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(upgrading)
	t.Cleanup(server.Close)
	base.server, base.manager, base.session = server, manager, &playback.Session{ID: f.sessionID}

	conn, _, err := base.dial(t, ticket, nil) //nolint:bodyclose // dial registers t.Cleanup to close the response body
	if err != nil {
		t.Fatalf("handshake on another server: %v", err)
	}
	base.hello(t, conn)
}

// blockedAttemptStore holds the first attempt read made while ready reports
// true until release is closed.
type blockedAttemptStore struct {
	*playback.MemoryPlanStoreV3
	ready            func() bool
	held             atomic.Bool
	reached, release chan struct{}
}

func newBlockedAttemptStore(store *playback.MemoryPlanStoreV3, ready func() bool) *blockedAttemptStore {
	return &blockedAttemptStore{MemoryPlanStoreV3: store, ready: ready, reached: make(chan struct{}), release: make(chan struct{})}
}

func (s *blockedAttemptStore) hold() {
	if s.ready() && s.held.CompareAndSwap(false, true) {
		close(s.reached)
		<-s.release
	}
}

func (s *blockedAttemptStore) GetAttempt(ctx context.Context, sessionID string) (*playback.AttemptRecordV3, error) {
	s.hold()
	return s.MemoryPlanStoreV3.GetAttempt(ctx, sessionID)
}

func (s *blockedAttemptStore) GetAttemptIdentity(ctx context.Context, sessionID string) (*playback.AttemptIdentityV3, error) {
	s.hold()
	return s.MemoryPlanStoreV3.GetAttemptIdentity(ctx, sessionID)
}

func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// Another server can stop a play whose copy here was restored for control. Until
// the deny marker arrives only the attempt says so, and no ticket or handshake
// may be admitted: not the request that restored the copy, not a later one, and
// not a ticket minted before the stop.
func TestStoppedPlayIsNotAdmittedThroughItsControlCopy(t *testing.T) {
	for name, rebuilt := range map[string]bool{"control copy": false, "a media request rebuilt the session meanwhile": true} {
		t.Run(name, func(t *testing.T) { testStoppedPlayIsNotAdmitted(t, rebuilt) })
	}
}

func testStoppedPlayIsNotAdmitted(t *testing.T, rebuilt bool) {
	base := newControlSocketFixture(t)
	f := newControlRestartFixture(t, true)
	restarted, manager := f.server(NewPlaybackControlTicketStore(nil))
	mint := func() (string, error) {
		ticket, _, err := restarted.Mint(t.Context(), controlRestartIdentity(1, "profile-1"), f.sessionID, controlInstallation, nil)
		return ticket, err
	}
	early, err := mint()
	if err != nil {
		t.Fatal(err)
	}
	manager.DropControlOnly(f.sessionID) // as an idle sweep does
	held := func() bool { _, err := manager.ControllableSession(f.sessionID); return err == nil }
	blocked := newBlockedAttemptStore(f.attempts, held)
	restarted.Playback.PlanStoreV3 = blocked
	first := make(chan error, 1)
	go func() { _, err := mint(); first <- err }()
	waitClosed(t, blocked.reached, "the restored copy")
	if rebuilt {
		token := f.recipes.cards[f.sessionID] // what the plan URL's token carries
		if _, status := restarted.Playback.tm.LoadOrReconstructSession(t.Context(), manager.GetSession, f.sessionID, 1, &token); status != playback.SessionLoaded {
			t.Fatalf("media rebuild = status %v", status)
		}
		if _, _, err := f.attempts.StopAttempt(t.Context(), f.sessionID, uuid.NewString(), nil); err != nil {
			t.Fatal(err)
		}
		close(blocked.release)
		if err := <-first; !errors.Is(err, ErrPlaybackControlSocketSessionEnded) {
			t.Errorf("the restoring ticket = %v, want the session ended", err)
		}
		return
	}
	if _, _, err := f.attempts.StopAttempt(t.Context(), f.sessionID, uuid.NewString(), nil); err != nil {
		t.Fatal(err)
	}

	if _, err := mint(); !errors.Is(err, ErrPlaybackControlSocketSessionEnded) {
		t.Errorf("a later ticket = %v, want the session ended", err)
	}
	close(blocked.release)
	if err := <-first; !errors.Is(err, ErrPlaybackControlSocketSessionEnded) {
		t.Errorf("the restoring ticket = %v, want the session ended", err)
	}
	server := httptest.NewServer(restarted)
	t.Cleanup(server.Close)
	base.server, base.session = server, &playback.Session{ID: f.sessionID}
	if _, resp, err := base.dial(t, early, nil); err == nil || resp == nil || resp.StatusCode != http.StatusNotFound { //nolint:bodyclose // dial registers t.Cleanup to close the response body
		t.Errorf("handshake with a ticket minted before the stop: err %v, response %v; want 404", err, resp)
	}

	// Nor may the copy refuse the viewer's next play until it is dropped.
	manager.SetLimitProvider(func(context.Context, int) (playback.SessionLimits, error) {
		return playback.SessionLimits{MaxStreams: 1}, nil
	})
	if _, err := manager.StartSession(1, "profile-1", 42, playback.PlayDirect, false); err != nil {
		t.Errorf("next play after the stop: %v", err)
	}
}

// hlsRestartFixture is a started header-authenticated play, and a restarted
// server that can rebuild and replan it. The API encodes it as HLS, unless
// directFirst starts it as direct play that a replan can move to HLS.
func hlsRestartFixture(t *testing.T, directFirst ...bool) (*controlRestartFixture, *PlaybackControlSocketV2, *playback.SessionManager, playback.StartRequestV3, playback.DecisionResponseV3) {
	t.Helper()
	file := v3HandlerFixtureFile(t)
	ffmpeg := writePlaybackTestFFmpegSleep(t, "30")
	f := &controlRestartFixture{attempts: playback.NewMemoryPlanStoreV3(), recipes: &recordingRecipeCardStoreV3{}}
	f.configure = func(h *PlaybackHandler) {
		h.fileResolver = testPlaybackFileResolver{file: file}
		h.PlaybackConfig = playbackTestConfig(ffmpeg, t.TempDir())
		presetLocalRegistryV3(h, playback.NewTransformationRegistryV3([]playback.TransformationSpecV3{
			{Name: playback.TransformationAudioToAACV3, RecipeVersion: playback.TransformationAudioToAACRecipeVersionV3, Available: true},
			{Name: playback.TransformationVideoToH264V3, RecipeVersion: playback.TransformationVideoToH264RecipeVersionV3, Available: true},
		}))
		h.ItemAccess = allowAllPlaybackItemAccess{}
		h.PlanStoreV3 = f.attempts
		h.SessionRecipeStore = f.recipes
		h.RealtimeHub = playback.NewRealtimeHub()
		h.InstallationID = serviceInstallation
		stubCopySeekAnchorV3(h)
	}
	first := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
	f.configure(first)
	start := v3HandlerStartRequest()
	start.ClientFeatures = append(start.ClientFeatures, playback.FeatureHeaderAuthenticatedMediaV3)
	if len(directFirst) == 0 {
		start.ClientPlaybackContext.Deliveries = map[string]playback.DeliveryCapabilityV3{}
	}
	start.ClientPlaybackContext.Deliveries[playback.DeliveryClassHLSV3] = playback.DeliveryCapabilityV3{
		Enabled: true, SupportedOnDevice: true, Containers: []string{"hls"},
		VideoCodecs: []string{"h264"}, AudioDecodeCodecs: []string{"aac"}, Features: []string{playback.FeatureHLSTransportMarkerV3},
	}
	started := startPlayableDecisionV2(t, first, marshalV3StartRequest(t, start))
	first.tm.CloseTranscodeSession(started.SessionID, "")
	f.sessionID = started.SessionID
	restarted, manager := f.server(NewPlaybackControlTicketStore(nil))
	t.Cleanup(func() { restarted.Playback.tm.CloseTranscodeSession(f.sessionID, "") })
	return f, restarted, manager, start, started
}

func (f *controlRestartFixture) requestManifest(t *testing.T, h *PlaybackHandler) {
	t.Helper()
	rr := httptest.NewRecorder()
	h.HandleGetTranscodeManifest(rr, transcodeServeRequestV3(newAuthorizedPlaybackContext(), f.sessionID, ""))
	if rr.Code != http.StatusOK || h.tm.GetTranscodeSession(f.sessionID) == nil {
		t.Fatalf("manifest = %d (%s), want the rebuilt transcode", rr.Code, rr.Body.String())
	}
}

// lowerQuality replans the play on h's server and returns the new plan.
func (f *controlRestartFixture) lowerQuality(t *testing.T, h *PlaybackHandler, start playback.StartRequestV3, started playback.DecisionResponseV3) *playback.PlanV3 {
	t.Helper()
	replanned := replanPlaybackDecisionV2(t, h, f.sessionID, playback.ReplanRequestV3{
		ProtocolVersion: playback.ProtocolV3, Operation: playback.ReplanOperationQualityChangeV3, QualityPreference: "720p-medium",
		PlaybackAttemptID: start.PlaybackAttemptID, ReplanRequestID: "control-restore-replan-0001", FailedPlanID: started.PlaybackPlan.PlanID,
		PlanAttemptID: "control-restore-attempt-0001", PlanAttemptKey: started.PlaybackPlan.PlanAttemptKey, AttemptCount: 1, PositionSeconds: 12,
		SelectedTracks: started.PlaybackPlan.SelectedTracks, Capabilities: start.Capabilities, ClientPlaybackContext: start.ClientPlaybackContext,
	})
	if replanned.PlaybackPlan == nil {
		t.Fatalf("replan terminal = %#v", replanned.Terminal)
	}
	return replanned.PlaybackPlan
}

// A control request that restored a session must leave alone what a media
// request and a replan made of it while the control request was still running.
func TestControlRestoreKeepsAConcurrentReplan(t *testing.T) {
	f, restarted, manager, start, started := hlsRestartFixture(t)
	h := restarted.Playback
	blocked := newBlockedAttemptStore(f.attempts, func() bool { _, err := manager.ControllableSession(f.sessionID); return err == nil })
	h.PlanStoreV3 = blocked
	minted := make(chan error, 1)
	go func() {
		_, _, err := restarted.Mint(t.Context(), controlRestartIdentity(1, "profile-1"), f.sessionID, serviceInstallation, nil)
		minted <- err
	}()
	waitClosed(t, blocked.reached, "the restored copy")

	f.requestManifest(t, h)
	replanned := f.lowerQuality(t, h, start, started)
	encoder := h.tm.GetTranscodeSession(f.sessionID)
	close(blocked.release)
	if err := <-minted; err != nil {
		t.Errorf("control ticket beside the replan: %v", err)
	}

	session, err := manager.GetSession(f.sessionID)
	if err != nil || session.PlanID != replanned.PlanID {
		t.Fatalf("session after the control request = %+v (err %v), want the replanned one", session, err)
	}
	if encoder == nil || h.tm.GetTranscodeSession(f.sessionID) != encoder {
		t.Fatal("the control request removed the replan's encoder")
	}
}

// The cleanup of an idle copy runs after the copy is gone. A media request can
// have rebuilt the session by then, and its encoder is not the cleanup's.
func TestIdleCopyCleanupKeepsARebuiltEncoder(t *testing.T) {
	for _, controlOnly := range []bool{true, false} {
		t.Run(map[bool]string{true: "control-only copy", false: "copy of a play active on another server"}[controlOnly], func(t *testing.T) {
			f, restarted, manager, _, _ := hlsRestartFixture(t)
			h := restarted.Playback
			if controlOnly {
				if _, _, err := restarted.Mint(t.Context(), controlRestartIdentity(1, "profile-1"), f.sessionID, serviceInstallation, nil); err != nil {
					t.Fatal(err)
				}
				// A proxied copy's grace is minutes long, so look at the outcome the
				// sweep would have: the copy goes, and no play ends.
				manager.DropControlOnly(f.sessionID)
				if ended := manager.CleanInactive(time.Nanosecond, time.Nanosecond); len(ended) != 0 {
					t.Fatalf("idle sweep ended %d plays through their control copies", len(ended))
				}
				f.requestManifest(t, h)
				return
			}
			f.requestManifest(t, h)
			copied, err := manager.GetSession(f.sessionID)
			if err != nil {
				t.Fatal(err)
			}
			if err := manager.StopSession(f.sessionID); err != nil {
				t.Fatal(err)
			}
			h.tm.CloseTranscodeSession(f.sessionID, "")
			f.saveSample(t, playback.ProgressSampleV3{Sequence: 9, Position: 40}) // newer than the copy's last activity

			blocked := newBlockedAttemptStore(f.attempts, func() bool { return true })
			h.PlanStoreV3 = blocked
			cleaned := make(chan struct{})
			go func() { h.expireSessionCopy(context.Background(), copied); close(cleaned) }()
			select {
			case <-blocked.reached:
			case <-cleaned:
				t.Fatal("the cleanup did not read the attempt")
			case <-time.After(10 * time.Second):
				t.Fatal("cleanup neither read the attempt nor finished")
			}
			h.PlanStoreV3 = f.attempts
			f.requestManifest(t, h)
			encoder := h.tm.GetTranscodeSession(f.sessionID)
			close(blocked.release)
			waitClosed(t, cleaned, "the cleanup")
			if h.tm.GetTranscodeSession(f.sessionID) != encoder {
				t.Fatal("cleaning up the idle copy closed the rebuilt encoder")
			}
			attempt, err := f.attempts.GetAttempt(t.Context(), f.sessionID)
			if err != nil || attempt.StoppedAt != nil {
				t.Fatalf("cleaning up the idle copy ended the play: %+v, %v", attempt, err)
			}
		})
	}
}

// A server that kept a control copy past a stop it did not see, or while the
// attempt can't be read, must not write history from it.
func TestAdminEndWithoutTheAttemptRecordsNothingFromTheControlCopy(t *testing.T) {
	f := newControlRestartFixture(t, false)
	f.saveSample(t, playback.ProgressSampleV3{Sequence: 3, Position: 60})
	restarted, _ := f.server(NewPlaybackControlTicketStore(nil))
	if _, _, err := restarted.Mint(t.Context(), controlRestartIdentity(1, "profile-1"), f.sessionID, controlInstallation, nil); err != nil {
		t.Fatal(err)
	}
	admin := &recordingPlaybackAdminStore{}
	restarted.Playback.AdminStore = admin
	restarted.Playback.PlanStoreV3 = unavailableAttemptStoreV3{f.attempts}
	if err := restarted.Playback.endSessionAsAdmin(t.Context(), f.sessionID); !errors.Is(err, playback.ErrSessionNotFound) {
		t.Fatalf("end = %v, want the session not found, as without a copy", err)
	}
	if len(admin.history) != 0 {
		t.Fatalf("history = %+v, want none", admin.history)
	}
}

// An administrator's stop the player confirms on a control copy's connection
// ends the play, and later progress is told so. The confirmation cancels the
// command's fallback, so it counts even if the idle copy was dropped meanwhile.
func TestConfirmedAdminStopEndsThePlayThroughItsControlCopy(t *testing.T) {
	for _, dropped := range []bool{false, true} {
		t.Run(fmt.Sprintf("copy dropped %v", dropped), func(t *testing.T) {
			f := newControlRestartFixture(t, true)
			f.saveSample(t, playback.ProgressSampleV3{Sequence: 3, Position: 60})
			restarted, manager := f.server(NewPlaybackControlTicketStore(nil))
			h := restarted.Playback
			admin := &recordingPlaybackAdminStore{}
			h.AdminStore = admin
			if _, _, err := restarted.Mint(t.Context(), controlRestartIdentity(1, "profile-1"), f.sessionID, controlInstallation, nil); err != nil {
				t.Fatal(err)
			}
			if dropped {
				manager.CleanInactive(0, 0)
				if _, err := manager.ControllableSession(f.sessionID); err == nil {
					t.Fatal("the idle copy is still held")
				}
			}
			confirmAdminStop(t, h, f.sessionID)
			attempt, err := f.attempts.GetAttempt(t.Context(), f.sessionID)
			if err != nil || attempt.StoppedAt == nil || attempt.StopID != adminStopID(f.sessionID) {
				t.Fatalf("attempt after the confirmed stop = %+v (err %v), want it ended by the administrator", attempt, err)
			}
			if _, err := manager.ControllableSession(f.sessionID); err == nil || len(admin.history) != 1 {
				t.Fatalf("control copy kept %v, history rows %d; want it gone and one row", err == nil, len(admin.history))
			}
		})
	}
}

// A confirmed stop takes effect at once: a slow provider call for an earlier
// pause delays only its history.
func TestConfirmedAdminStopThroughACopyDoesNotWaitForAPause(t *testing.T) {
	f := newControlRestartFixture(t, true)
	restarted, _ := f.server(NewPlaybackControlTicketStore(nil))
	h := restarted.Playback
	h.StreamDeny = relayStreamDeny(t)
	admin := &recordingPlaybackAdminStore{}
	h.AdminStore = admin
	if _, _, err := restarted.Mint(t.Context(), controlRestartIdentity(1, "profile-1"), f.sessionID, controlInstallation, nil); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	h.runRealtimeResult(f.sessionID, true, func() { close(entered); <-release })
	<-entered
	confirmAdminStop(t, h, f.sessionID)
	attempt, err := f.attempts.GetAttempt(t.Context(), f.sessionID)
	denied, written := h.StreamDeny.Denied(t.Context(), f.sessionID), len(admin.history)
	close(release)
	waitConfirmedPauseStates(t, h, f.sessionID)
	if err != nil || attempt.StoppedAt == nil || !denied || written != 0 {
		t.Fatalf("while the pause ran: attempt %+v (err %v), denied %v, %d history rows; want it stopped, denied and not yet recorded", attempt, err, denied, written)
	}
	if len(admin.history) != 1 {
		t.Fatalf("history rows after the pause = %d, want one", len(admin.history))
	}
}

// A copy can outlast a stop on another server until the next sweep. It takes no
// further commands.
func TestAdminCommandIsRefusedOnACopyOfAnEndedPlay(t *testing.T) {
	f := newControlRestartFixture(t, true)
	restarted, manager := f.server(NewPlaybackControlTicketStore(nil))
	h := restarted.Playback
	if _, _, err := restarted.Mint(t.Context(), controlRestartIdentity(1, "profile-1"), f.sessionID, controlInstallation, nil); err != nil {
		t.Fatal(err)
	}
	h.CommandDispatcher = playback.NewCommandDispatcher(manager, h.RealtimeHub, nil)
	conn := &relayTestConn{}
	h.RealtimeHub.Register(f.sessionID, conn)
	h.setRealtimeConnectionState(f.sessionID, true)
	if _, _, err := f.attempts.StopAttempt(t.Context(), f.sessionID, uuid.NewString(), nil); err != nil {
		t.Fatal(err)
	}
	_, err := NewAdminPlaybackControlHandler(h).Command(t.Context(), AdminPlaybackCommandInput{SessionID: f.sessionID, CommandID: uuid.NewString(), Sequence: 1, ActorID: 1, Name: playback.CommandPause})
	if !errors.Is(err, playback.ErrSessionNotFound) || len(conn.sent()) != 0 {
		t.Fatalf("command = %v, %d sent; want the session not found and nothing sent", err, len(conn.sent()))
	}
}

// No live row shows the control connection of a control-only play, or one held by
// a server other than the one playing the session. The administrator views hide
// pause, resume and message without it, and an open page reads the list again
// only when told, so it must be told after every server can see the change.
func TestAdminViewsShowARestoredControlConnection(t *testing.T) {
	f := newControlRestartFixture(t, true)
	restarted, _ := f.server(NewPlaybackControlTicketStore(nil))
	h := restarted.Playback
	h.EventsHub = evt.NewHub("test", nil)
	events, cancel := h.EventsHub.Subscribe()
	defer cancel()
	if _, _, err := restarted.Mint(t.Context(), controlRestartIdentity(1, "profile-1"), f.sessionID, controlInstallation, nil); err != nil {
		t.Fatal(err)
	}
	client := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = client.Close() })
	bus := &relayTestBus{}
	here, elsewhere := playback.NewControlRelay(h.RealtimeHub, client), playback.NewControlRelay(playback.NewRealtimeHub(), client)
	NewAdminPlaybackControlHandler(h).UseControlRelay(here)
	if err := here.Start(t.Context(), bus.publish, bus.subscribe); err != nil {
		t.Fatal(err)
	}
	shown := func() [2]bool {
		var got [2]bool
		for i, relay := range []*playback.ControlRelay{here, elsewhere} {
			rows := []playbackSessionRow{{SessionID: "other"}, {SessionID: f.sessionID}}
			(&PlaybackSessionsLoader{ConnectedPlayers: relay.ConnectedPlayers}).fillPlaybackControl(t.Context(), rows)
			if rows[0].HasPlaybackControl {
				t.Fatal("a session without a control connection is shown with one")
			}
			got[i] = rows[1].HasPlaybackControl
		}
		return got
	}
	told := func(want bool) {
		t.Helper()
		select {
		case event := <-events:
			if event.Event != "sessions.replaced" || shown() != [2]bool{want, want} {
				t.Fatalf("told %q while the servers show %v, want sessions.replaced and %v", event.Event, shown(), want)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("open administrator views were not told")
		}
	}
	registration := h.RealtimeHub.Register(f.sessionID, &relayTestConn{})
	for deadline := time.Now().Add(5 * time.Second); client.Exists(t.Context(), "silo:playback:lane:"+f.sessionID).Val() == 0; {
		if time.Now().After(deadline) {
			t.Fatal("the lane was not claimed")
		}
		//nolint:forbidigo // Polls observable state: the relay claims lanes on its own goroutine.
		time.Sleep(5 * time.Millisecond)
	}
	if shown() != [2]bool{} {
		t.Fatal("shown before the player said hello, when commands are refused")
	}
	hello, err := json.Marshal(playback.HelloEnvelope{Type: playback.RealtimeMessageTypeHello, SessionID: f.sessionID, Client: playback.HelloClientInfo{Name: "silo-test", Version: "1"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.handleRealtimeClientMessage(registration, f.sessionID, hello); err != nil {
		t.Fatal(err)
	}
	told(true)
	h.RealtimeHub.Unregister(registration)
	told(false)
}

// The live row can say a player takes commands after a newer connection on another
// server replaced the one it knew. The newest connection decides; a session with
// none recorded, as on a server too old to record it, keeps its row's state. The
// page is told once the record changes, also for a session this server plays: its
// row's own sync can come first.
func TestAdminViewsFollowTheNewestControlConnection(t *testing.T) {
	socket := newControlSocketFixture(t)
	h, sessionID := socket.pb, socket.session.ID
	h.EventsHub = evt.NewHub("test", nil)
	events, cancel := h.EventsHub.Subscribe()
	defer cancel()
	client := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = client.Close() })
	bus := &relayTestBus{}
	hubElsewhere := playback.NewRealtimeHub()
	here, elsewhere := playback.NewControlRelay(h.RealtimeHub, client), playback.NewControlRelay(hubElsewhere, client)
	NewAdminPlaybackControlHandler(h).UseControlRelay(here)
	for _, relay := range []*playback.ControlRelay{here, elsewhere} {
		if err := relay.Start(t.Context(), bus.publish, bus.subscribe); err != nil {
			t.Fatal(err)
		}
	}
	shown := func() bool {
		rows := []playbackSessionRow{{SessionID: sessionID, HasPlaybackControl: true}, {SessionID: "unrecorded", HasPlaybackControl: true}}
		(&PlaybackSessionsLoader{ConnectedPlayers: here.ConnectedPlayers}).fillPlaybackControl(t.Context(), rows)
		if !rows[1].HasPlaybackControl {
			t.Fatal("a session without a recorded connection lost its row's state")
		}
		return rows[0].HasPlaybackControl
	}
	h.RealtimeHub.MarkReady(h.RealtimeHub.Register(sessionID, &relayTestConn{}))
	select {
	case event := <-events:
		if event.Event != "sessions.replaced" || !shown() {
			t.Fatalf("told %q, shown %v", event.Event, shown())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("open administrator views were not told of a player this server plays")
	}
	replacement := hubElsewhere.Register(sessionID, &relayTestConn{})
	waitForCondition(t, func() bool { return !shown() }, "a replaced connection still offers commands")
	hubElsewhere.MarkReady(replacement)
	waitForCondition(t, shown, "the newest connection is ready but offers no commands")
}

// A connection takes commands once its own player said hello. One that replaces
// it starts over, and the old one closing late does not disconnect the new one.
func TestControlConnectionStateFollowsTheNewestConnection(t *testing.T) {
	f := newControlRestartFixture(t, true)
	restarted, manager := f.server(NewPlaybackControlTicketStore(nil))
	h := restarted.Playback
	socket := newControlSocketFixture(t)
	server := httptest.NewServer(restarted)
	t.Cleanup(server.Close)
	socket.server, socket.manager, socket.session = server, manager, &playback.Session{ID: f.sessionID}
	connect := func() *websocket.Conn {
		t.Helper()
		ticket, _, err := restarted.Mint(t.Context(), controlRestartIdentity(1, "profile-1"), f.sessionID, controlInstallation, nil)
		if err != nil {
			t.Fatal(err)
		}
		conn, _, err := socket.dial(t, ticket, nil) //nolint:bodyclose // dial registers t.Cleanup to close the response body
		if err != nil {
			t.Fatal(err)
		}
		return conn
	}
	connected := func() bool {
		session, err := manager.ControllableSession(f.sessionID)
		return err == nil && session.HasRealtimeConnection
	}
	socket.hello(t, connect())
	replacement := connect()
	waitForCondition(t, func() bool { return !connected() }, "a replacement was ready before its hello")
	socket.hello(t, replacement)

	// The old handler noted its close, and the new player said hello before the
	// old handler could store it.
	h.setRealtimeConnectionState(f.sessionID, false)
	h.followControlConnection(f.sessionID)
	if !connected() {
		t.Fatal("the late close of an old connection disconnected the new one")
	}
}

// The idle sweep can drop the copy while the player's connection is open, because
// its reports reach another server. The connection keeps the play controllable:
// its next check restores the copy.
func TestOpenControlConnectionRestoresADroppedCopy(t *testing.T) {
	f := newControlRestartFixture(t, true)
	restarted, manager := f.server(NewPlaybackControlTicketStore(nil))
	restarted.checkInterval = 20 * time.Millisecond
	ticket, _, err := restarted.Mint(t.Context(), controlRestartIdentity(1, "profile-1"), f.sessionID, controlInstallation, nil)
	if err != nil {
		t.Fatal(err)
	}
	socket := newControlSocketFixture(t)
	server := httptest.NewServer(restarted)
	t.Cleanup(server.Close)
	socket.server, socket.manager, socket.session = server, manager, &playback.Session{ID: f.sessionID}
	conn, _, err := socket.dial(t, ticket, nil) //nolint:bodyclose // dial registers t.Cleanup to close the response body
	if err != nil {
		t.Fatal(err)
	}
	socket.hello(t, conn)
	manager.DropControlOnly(f.sessionID)
	waitForCondition(t, func() bool {
		session, err := manager.ControllableSession(f.sessionID)
		return err == nil && session.HasRealtimeConnection
	}, "the open connection did not restore its session")
	if _, _, err := f.attempts.StopAttempt(t.Context(), f.sessionID, uuid.NewString(), nil); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, func() bool { return !restarted.Playback.RealtimeHub.HasLane(f.sessionID) }, "the connection outlived the play")
}

// adoptOnMiss runs a media rebuild right after the first lookup that finds no
// session this server plays.
type adoptOnMiss struct {
	*playback.SessionManager
	rebuild func()
}

func (m *adoptOnMiss) GetSession(id string) (*playback.Session, error) {
	session, err := m.SessionManager.GetSession(id)
	if rebuild := m.rebuild; err != nil && rebuild != nil {
		m.rebuild = nil
		rebuild()
	}
	return session, err
}

// The confirmation of an administrator's stop cancels the fallback that would
// have ended the play, so it must not be lost when a media request replaces the
// control copy while it is handled.
func TestConfirmedAdminStopSurvivesAMediaRebuild(t *testing.T) {
	f := newControlRestartFixture(t, false, playback.FeatureHeaderAuthenticatedMediaV3)
	restarted, manager := f.server(NewPlaybackControlTicketStore(nil))
	h := restarted.Playback
	if _, _, err := restarted.Mint(t.Context(), controlRestartIdentity(1, "profile-1"), f.sessionID, controlInstallation, nil); err != nil {
		t.Fatal(err)
	}
	h.sessionMgr = &adoptOnMiss{SessionManager: manager, rebuild: func() {
		card := f.recipes.cards[f.sessionID]
		if _, status := h.tm.LoadOrReconstructSession(t.Context(), manager.GetSession, f.sessionID, 1, &card); status != playback.SessionLoaded {
			t.Errorf("media rebuild = status %v", status)
		}
	}}
	confirmAdminStop(t, h, f.sessionID)
	attempt, err := f.attempts.GetAttempt(t.Context(), f.sessionID)
	if err != nil || attempt.StoppedAt == nil {
		t.Fatalf("attempt after the confirmed stop = %+v (err %v), want it ended", attempt, err)
	}
	if _, err := manager.GetSession(f.sessionID); err == nil {
		t.Fatal("the rebuilt session outlived the confirmed stop")
	}
}

func confirmAdminStop(t *testing.T, h *PlaybackHandler, sessionID string) {
	t.Helper()
	commandID := uuid.NewString()
	h.rememberRealtimeCommand(commandID, sessionID, playback.CommandStop)
	result, err := json.Marshal(playback.ResultEnvelope{Type: playback.RealtimeMessageTypeResult, CommandID: commandID, SessionID: sessionID, Status: playback.RealtimeResultStatusCompleted})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.handleRealtimeClientMessage(nil, sessionID, result); err != nil {
		t.Fatal(err)
	}
}

// A control-only copy must not answer for media: an attempt that negotiated
// stream tokens still has to present one, as when this server held no copy. The
// player's control connection and pause state survive the rebuild that replaces it.
func TestControlCopyDoesNotServeMedia(t *testing.T) {
	f := newControlRestartFixture(t, false)
	f.saveSample(t, playback.ProgressSampleV3{Sequence: 3, Position: 321, IsPaused: true})
	restarted, manager := f.server(NewPlaybackControlTicketStore(nil))
	h := restarted.Playback
	if _, _, err := restarted.Mint(t.Context(), controlRestartIdentity(1, "profile-1"), f.sessionID, controlInstallation, nil); err != nil {
		t.Fatal(err)
	}
	if err := manager.SetRealtimeConnection(f.sessionID, true); err != nil {
		t.Fatal(err)
	}
	card, err := storedSessionRecipeV3(newAuthorizedPlaybackContext(), f.recipes, f.attempts, f.sessionID, 1)
	if err != nil || card != nil {
		t.Fatalf("a media request without a token was offered card %v (err %v)", card, err)
	}
	if _, status := h.tm.LoadOrReconstructSession(t.Context(), manager.GetSession, f.sessionID, 1, nil); status != playback.SessionMissing {
		t.Fatalf("media without a token through the control copy = status %v, want a missing session", status)
	}
	token := f.recipes.cards[f.sessionID] // what the plan URL's token carries
	rebuilt, status := h.tm.LoadOrReconstructSession(t.Context(), manager.GetSession, f.sessionID, 1, &token)
	if status != playback.SessionLoaded || rebuilt.ControlOnly {
		t.Fatalf("media with its token = status %v, session %+v", status, rebuilt)
	}
	if !rebuilt.HasRealtimeConnection || !rebuilt.IsPaused || rebuilt.Position != 321 {
		t.Fatalf("rebuilt session lost its control copy's state: %+v", rebuilt)
	}
}

// Another server can have measured further since a control copy was restored
// here. The media rebuild that replaces the copy must keep the longer one.
func TestMediaRebuildKeepsNewerSavedWatchTime(t *testing.T) {
	f := newControlRestartFixture(t, false)
	restarted, manager := f.server(NewPlaybackControlTicketStore(nil))
	h := restarted.Playback
	now := time.Now()
	admin := &savedWatchAdminStore{}
	h.AdminStore = admin
	admin.watch.Observe(0, false, now.Add(-100*time.Second))
	admin.watch.Observe(60, false, now.Add(-40*time.Second))
	if _, _, err := restarted.Mint(t.Context(), controlRestartIdentity(1, "profile-1"), f.sessionID, controlInstallation, nil); err != nil {
		t.Fatal(err)
	}
	// Another server handles the reports up to 90 s; the copy sees only the seek
	// after them, which makes its poorer measurement the later one.
	admin.watch.Observe(90, false, now.Add(-10*time.Second))
	h.updateControlOnly(f.sessionID, playback.ProgressSampleV3{Sequence: 9, Position: 600})
	card := f.recipes.cards[f.sessionID]
	rebuilt, status := h.tm.LoadOrReconstructSession(t.Context(), manager.GetSession, f.sessionID, 1, &card)
	if status != playback.SessionLoaded || rebuilt.Watch.PlayedSeconds != 90 || rebuilt.Position != 600 {
		t.Fatalf("rebuilt session = status %v, %v s watched at %v; want the saved 90 s at 600", status, rebuilt.Watch.PlayedSeconds, rebuilt.Position)
	}
}

// The server that ends a play may hold only a control copy of it, which missed
// the replan and the reports another server handled. It must record the play as a
// server that holds no copy does.
func TestStopThroughAControlCopyRecordsThePlay(t *testing.T) {
	ends := map[string]func(*testing.T, *PlaybackHandler, *playback.SessionManager, string){
		"player": func(t *testing.T, h *PlaybackHandler, _ *playback.SessionManager, id string) {
			position := 655.0
			if _, err := h.StopPlaybackV2(newAuthorizedPlaybackContext(), PlaybackCaller{UserID: 1, ProfileID: "profile-1", InstallationID: serviceInstallation}, id,
				PlaybackStopCommand{StopID: uuid.NewString(), Sequence: 9, Position: &position}); err != nil {
				t.Fatal(err)
			}
		},
		"administrator": func(t *testing.T, h *PlaybackHandler, _ *playback.SessionManager, id string) {
			if err := h.endSessionAsAdmin(t.Context(), id); err != nil {
				t.Fatal(err)
			}
		},
	}
	record := func(t *testing.T, direct, holdsCopy bool, end func(*testing.T, *PlaybackHandler, *playback.SessionManager, string)) AdminPlaybackHistoryEntry {
		t.Helper()
		var directFirst []bool
		if direct {
			directFirst = []bool{true}
		}
		f, stopping, held, start, started := hlsRestartFixture(t, directFirst...)
		if holdsCopy {
			if _, _, err := stopping.Mint(t.Context(), controlRestartIdentity(1, "profile-1"), f.sessionID, serviceInstallation, nil); err != nil {
				t.Fatal(err)
			}
		}
		playing, manager := f.server(NewPlaybackControlTicketStore(nil))
		t.Cleanup(func() { playing.Playback.tm.CloseTranscodeSession(f.sessionID, "") })
		card := f.recipes.cards[f.sessionID]
		if _, status := playing.Playback.tm.LoadOrReconstructSession(t.Context(), manager.GetSession, f.sessionID, 1, &card); status != playback.SessionLoaded {
			t.Fatalf("media rebuild = status %v", status)
		}
		f.lowerQuality(t, playing.Playback, start, started)
		now := time.Now()
		f.saveSample(t, playback.ProgressSampleV3{Sequence: 5, Position: 640})
		admin := &savedWatchAdminStore{watch: playback.WatchTime{}}
		admin.watch.Observe(0, false, now.Add(-11*time.Minute))
		admin.watch.Observe(610, false, now.Add(-50*time.Second))
		stopping.Playback.AdminStore = admin
		end(t, stopping.Playback, held, f.sessionID)
		if len(admin.history) != 1 {
			t.Fatalf("history rows = %d, want one", len(admin.history))
		}
		return admin.history[0]
	}
	for name, end := range ends {
		for _, direct := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, direct play first %v", name, direct), func(t *testing.T) {
				want, got := record(t, direct, false, end), record(t, direct, true, end)
				if want.TargetResolution != "720p" || want.PlayMethod != string(playback.PlayTranscode) || want.Watch.PlayedSeconds < 610 {
					t.Fatalf("history without a copy = %+v, want the replanned play", want)
				}
				type facts struct {
					method, video, audio, resolution, codec, container, protocol string
					kbps, position, played                                       int
					reasons                                                      []string
				}
				of := func(e AdminPlaybackHistoryEntry) facts {
					return facts{e.PlayMethod, e.VideoDecision, e.AudioDecision, e.TargetResolution, e.TargetVideoCodec, e.OutputContainer, e.OutputProtocol,
						e.TargetBitrateKbps, int(e.EndPositionSeconds), int(e.Watch.PlayedSeconds), e.AdaptationReasons}
				}
				if !reflect.DeepEqual(of(got), of(want)) {
					t.Errorf("history through the control copy = %+v, want %+v", of(got), of(want))
				}
			})
		}
	}
}

// A connected player stays controllable on a server that never sees its
// progress, and a retried command stays applied once.
func TestConnectedCopySurvivesIdleCleanupWithItsCommands(t *testing.T) {
	f := newControlRestartFixture(t, true)
	restarted, manager := f.server(NewPlaybackControlTicketStore(nil))
	h := restarted.Playback
	h.CommandDispatcher = playback.NewCommandDispatcher(manager, h.RealtimeHub, nil)
	restore := func() {
		t.Helper()
		if _, err := restarted.admitOrRestore(t.Context(), controlRestartIdentity(1, "profile-1"), f.sessionID, controlInstallation, nil); err != nil {
			t.Fatal(err)
		}
	}
	restore()
	conn := &relayTestConn{}
	registration := h.RealtimeHub.Register(f.sessionID, conn)
	h.RealtimeHub.MarkReady(registration)
	h.followControlConnection(f.sessionID)
	admin := NewAdminPlaybackControlHandler(h)
	pause := AdminPlaybackCommandInput{SessionID: f.sessionID, CommandID: uuid.NewString(), Sequence: 1, ActorID: 1, Name: playback.CommandPause}
	if _, err := admin.Command(t.Context(), pause); err != nil {
		t.Fatal(err)
	}

	manager.CleanInactive(0, 0)
	if view, err := admin.Command(t.Context(), pause); err != nil || view.Outcome != AdminPlaybackCommandReplayed {
		t.Fatalf("a retry after the idle cleanup = %+v, %v, want replayed", view, err)
	}

	// The copy can still go while the connection stays, until the socket's
	// next check restores it.
	manager.DropControlOnly(f.sessionID)
	if _, err := admin.Command(t.Context(), pause); !errors.Is(err, playback.ErrSessionNotFound) {
		t.Fatalf("a command without a copy = %v, want not found", err)
	}
	restore()
	if view, err := admin.Command(t.Context(), pause); err != nil || view.Outcome != AdminPlaybackCommandReplayed || len(conn.sent()) != 1 {
		t.Fatalf("a retry after the restore = %+v, %v with %d writes, want replayed", view, err, len(conn.sent()))
	}

	h.RealtimeHub.Unregister(registration)
	h.followControlConnection(f.sessionID)
	manager.CleanInactive(0, 0)
	if _, err := manager.ControllableSession(f.sessionID); !errors.Is(err, playback.ErrSessionNotFound) {
		t.Fatalf("the idle copy of a disconnected player = %v, want dropped", err)
	}
}

type beforeDispatchLookup struct {
	*playback.SessionManager
	run func()
}

func (l beforeDispatchLookup) ControllableSession(id string) (*playback.Session, error) {
	l.run()
	return l.SessionManager.ControllableSession(id)
}

// A pause admitted for one connection must not reach a player that replaced it
// and has not said hello: ignoring it would end the play.
func TestPauseIsRefusedWhenAnUnreadyConnectionTakesOver(t *testing.T) {
	f := newControlSocketFixture(t)
	id := f.session.ID
	f.hub.MarkReady(f.hub.Register(id, &relayTestConn{}))
	f.pb.followControlConnection(id)
	replacement := &relayTestConn{}
	f.pb.CommandDispatcher = playback.NewCommandDispatcher(beforeDispatchLookup{f.manager, func() {
		f.hub.Register(id, replacement)
	}}, f.hub, nil)
	_, err := NewAdminPlaybackControlHandler(f.pb).Command(t.Context(), AdminPlaybackCommandInput{SessionID: id, CommandID: uuid.NewString(), Sequence: 1, ActorID: 1, Name: playback.CommandPause})
	if !errors.Is(err, ErrAdminPlaybackRealtimeRequired) || len(replacement.sent()) != 0 {
		t.Fatalf("pause = %v with %d writes to the replacement, want refused", err, len(replacement.sent()))
	}
}

// Two connections can register in the hub in one order and reach the socket
// handler's own list in the other. The newest one stays usable.
func TestOvertakenRegistrationLeavesTheNewestConnectionOpen(t *testing.T) {
	f := newControlSocketFixture(t)
	entered, release := make(chan struct{}), make(chan struct{})
	var held atomic.Bool
	f.hub.SetLaneObserver(func(_ string, open bool) {
		if open && held.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
	})
	older, _, err := f.dial(t, f.mint(t, controlInstallation), nil) //nolint:bodyclose // dial registers t.Cleanup to close the response body
	if err != nil {
		t.Fatal(err)
	}
	waitClosed(t, entered, "the first registration")
	newest, _, err := f.dial(t, f.mint(t, controlInstallation), nil) //nolint:bodyclose // dial registers t.Cleanup to close the response body
	if err != nil {
		t.Fatal(err)
	}
	f.hello(t, newest)
	close(release)
	// The server closes the older connection, whichever was listed last.
	_ = older.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, _, err := older.ReadMessage(); err == nil || strings.Contains(err.Error(), "timeout") {
		t.Fatalf("the overtaken connection = %v, want closed", err)
	}
	if err := f.hub.SendReady(f.session.ID, map[string]string{"type": "probe"}, func() {}); err != nil {
		t.Fatalf("send to the newest connection: %v", err)
	}
	_ = newest.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, _, err := newest.ReadMessage(); err != nil {
		t.Fatalf("the newest connection = %v, want open", err)
	}
}

// The watch provider hears of each pause and resume once, from the server that
// accepts the report of it, whatever that server knows of the session: it can play
// it, hold a control-only copy, rebuild it in between or hold nothing. An
// administrator's command adds nothing, before or after the report.
func TestWatchProviderHearsEachReportedPauseChangeOnce(t *testing.T) {
	const heldNothing, controlOnly, rebuilt = "held nothing", "control-only", "rebuilt after the report"
	for _, held := range []string{heldNothing, controlOnly, rebuilt} {
		for _, answerFirst := range []bool{false, true} {
			if held == heldNothing && answerFirst {
				continue // a server without the session gets no answer
			}
			t.Run(fmt.Sprintf("%s, answered first %v", held, answerFirst), func(t *testing.T) {
				f := newControlRestartFixture(t, false, playback.FeatureHeaderAuthenticatedMediaV3)
				server, manager := f.server(NewPlaybackControlTicketStore(nil))
				h := server.Playback
				provider := &actionScrobbler{}
				h.WatchScrobbler = provider
				f.report(t, h, 1, true)
				if held != heldNothing {
					if _, _, err := server.Mint(t.Context(), controlRestartIdentity(1, "profile-1"), f.sessionID, controlInstallation, nil); err != nil {
						t.Fatal(err)
					}
				}
				answer := func() {
					if held == heldNothing {
						return
					}
					command := uuid.NewString()
					h.rememberRealtimeCommand(command, f.sessionID, playback.CommandUnpause)
					if err := h.handleRealtimeClientMessage(nil, f.sessionID, realtimeResultMessage(t, f.sessionID, command, playback.RealtimeResultStatusCompleted)); err != nil {
						t.Fatal(err)
					}
					waitConfirmedPauseStates(t, h, f.sessionID)
				}
				if answerFirst {
					answer()
				}
				f.report(t, h, 2, false)
				if held == rebuilt {
					card := f.recipes.cards[f.sessionID]
					if _, status := h.tm.LoadOrReconstructSession(t.Context(), manager.GetSession, f.sessionID, 1, &card); status != playback.SessionLoaded {
						t.Fatalf("rebuild = %v", status)
					}
				}
				if !answerFirst {
					answer()
				}
				f.report(t, h, 3, false)
				f.report(t, h, 3, false) // the player retries a report whose reply was lost
				if told := provider.told(); !reflect.DeepEqual(told, []string{"pause", "start"}) {
					t.Fatalf("the provider was told %v, want the pause and the resume once each", told)
				}
			})
		}
	}
}

// Any server can end the play, or accept a newer report, while another prepares
// the event of a resume. The resume must not reach the watch provider after either,
// also when a server cannot read the attempt.
func TestOvertakenResumeIsNotToldToTheWatchProvider(t *testing.T) {
	type play struct {
		*controlRestartFixture
		there *PlaybackHandler
		store *interruptedAttemptStore
	}
	end := func(t *testing.T, p play) {
		if err := p.there.endSessionAsAdmin(t.Context(), p.sessionID); err != nil {
			t.Error(err)
		}
	}
	for name, tc := range map[string]struct {
		overtake func(*testing.T, play)
		noRedis  bool
		want     []string
	}{
		"nothing happens": {overtake: func(*testing.T, play) {}, want: []string{"start"}},
		"ended":           {overtake: end, want: []string{"stop"}},
		"ended, then unreadable": {overtake: func(t *testing.T, p play) {
			end(t, p)
			p.store.down.Store(true)
		}, want: []string{"stop"}},
		"ended, then unreadable, without Redis": {overtake: func(t *testing.T, p play) {
			end(t, p)
			p.store.down.Store(true)
		}, noRedis: true, want: []string{"stop"}},
		"revoked without stopping the attempt": {overtake: func(t *testing.T, p play) {
			p.there.StreamDeny.Deny(t.Context(), p.sessionID)
		}},
		"paused again": {overtake: func(t *testing.T, p play) { p.report(t, p.there, 3, true) }, want: []string{"pause"}},
		"paused and resumed again": {overtake: func(t *testing.T, p play) {
			p.report(t, p.there, 3, true)
			p.report(t, p.there, 4, false)
		}, want: []string{"pause", "start"}},
		"paused again, then unreadable": {overtake: func(t *testing.T, p play) {
			p.report(t, p.there, 3, true)
			p.store.down.Store(true)
		}, want: []string{"pause"}},
		"still playing": {overtake: func(t *testing.T, p play) { p.report(t, p.there, 3, false) }, want: []string{"start"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newControlRestartFixture(t, true)
			f.saveSample(t, playback.ProgressSampleV3{Position: 100, Sequence: 1, IsPaused: true})
			hereSocket, _ := f.server(NewPlaybackControlTicketStore(nil))
			thereSocket, _ := f.server(NewPlaybackControlTicketStore(nil))
			here, there := hereSocket.Playback, thereSocket.Playback
			if !tc.noRedis {
				client := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
				t.Cleanup(func() { _ = client.Close() })
				here.StreamDeny, there.StreamDeny = playback.NewStreamDeny(client), playback.NewStreamDeny(client)
			}
			store := &interruptedAttemptStore{MemoryPlanStoreV3: f.attempts}
			here.PlanStoreV3 = store
			provider := &actionScrobbler{}
			here.WatchScrobbler, there.WatchScrobbler = provider, provider
			here.fileResolver = endingFileResolver{FilePathResolver: here.fileResolver, end: sync.OnceFunc(func() {
				tc.overtake(t, play{f, there, store})
			})}
			f.report(t, here, 2, false)
			if told := provider.told(); !reflect.DeepEqual(told, tc.want) {
				t.Fatalf("the provider was told %v, want %v", told, tc.want)
			}
		})
	}
}

// A pause can be accepted before the provider hears of the start, which waits for
// a worker. The provider must end up paused, whichever server accepted the pause,
// and the report must not wait for the start.
func TestPauseBeforeTheStartIsToldEndsPaused(t *testing.T) {
	for name, tc := range map[string]struct {
		here bool
		want []string
	}{
		"on the same server": {true, []string{"start", "pause"}},
		"on another server":  {false, []string{"pause", "start", "pause"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newControlRestartFixture(t, true)
			hereSocket, _ := f.server(NewPlaybackControlTicketStore(nil))
			thereSocket, _ := f.server(NewPlaybackControlTicketStore(nil))
			here, there := hereSocket.Playback, thereSocket.Playback
			provider := &actionScrobbler{}
			there.WatchScrobbler = provider
			reporter := there
			if tc.here {
				reporter = here
			}
			here.WatchScrobbler = lateStartScrobbler{provider, sync.OnceFunc(func() { f.report(t, reporter, 1, true) })}
			file, err := here.fileResolver.GetByID(t.Context(), 42)
			if err != nil {
				t.Fatal(err)
			}
			session := &playback.Session{ID: f.sessionID, UserID: 1, ProfileID: "profile-1", MediaFileID: file.ID}
			here.enqueuePlaybackStartSideEffectsV3(t.Context(), session, file, nil, 1, "profile-1", nil, false)
			here.waitForPlaybackStartSideEffectsV3(t.Context(), f.sessionID)
			if told := provider.told(); !reflect.DeepEqual(told, tc.want) {
				t.Fatalf("the provider was told %v, want %v", told, tc.want)
			}
		})
	}
}

// A start can wait for a worker past its deadline, or past the end of the play on
// another server. A pause left to it must still be told, and a play that ended must
// not start again.
func TestLateStartLeavesTheProviderRight(t *testing.T) {
	for name, tc := range map[string]struct {
		ended bool
		want  []string
	}{
		"paused, start expired":   {false, []string{"pause"}},
		"ended on another server": {true, []string{"stop"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newControlRestartFixture(t, true)
			hereSocket, _ := f.server(NewPlaybackControlTicketStore(nil))
			thereSocket, _ := f.server(NewPlaybackControlTicketStore(nil))
			here, there := hereSocket.Playback, thereSocket.Playback
			provider := &actionScrobbler{}
			here.WatchScrobbler, there.WatchScrobbler = provider, provider
			file, err := here.fileResolver.GetByID(t.Context(), 42)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			state := &playbackStartSideEffectsStateV3{ctx: ctx, cancel: cancel, done: make(chan struct{})}
			here.v3StartEffectsPending = map[string]*playbackStartSideEffectsStateV3{f.sessionID: state}
			f.report(t, here, 1, !tc.ended)
			if tc.ended {
				if err := there.endSessionAsAdmin(t.Context(), f.sessionID); err != nil {
					t.Fatal(err)
				}
			} else {
				cancel()
			}
			here.runPlaybackStartSideEffectsV3(playbackStartSideEffectsV3{
				session: playback.Session{ID: f.sessionID, UserID: 1, ProfileID: "profile-1", MediaFileID: file.ID}, file: *file, userID: 1, profileID: "profile-1", state: state,
			})
			if told := provider.told(); !reflect.DeepEqual(told, tc.want) {
				t.Fatalf("the provider was told %v, want %v", told, tc.want)
			}
		})
	}
}

// The provider takes time to accept an event. A newer change on the same server
// must reach it after the older one, not in between.
func TestQuickPauseAndResumeReachTheProviderInOrder(t *testing.T) {
	f := newControlRestartFixture(t, true)
	server, _ := f.server(NewPlaybackControlTicketStore(nil))
	h := server.Playback
	provider := &slowPauseScrobbler{actionScrobbler: &actionScrobbler{}, entered: make(chan struct{}), release: make(chan struct{})}
	h.WatchScrobbler = provider
	var reports sync.WaitGroup
	reports.Go(func() { f.report(t, h, 1, true) })
	waitClosed(t, provider.entered, "the pause")
	reports.Go(func() { f.report(t, h, 2, false) })
	waitForCondition(t, func() bool {
		attempt, err := f.attempts.GetAttempt(t.Context(), f.sessionID)
		return err == nil && attempt.LastSequence == 2
	}, "the resume was not accepted")
	close(provider.release)
	reports.Wait()
	if told := provider.told(); !reflect.DeepEqual(told, []string{"pause", "start"}) {
		t.Fatalf("the provider was told %v, want the pause and then the resume", told)
	}
}

// slowPauseScrobbler holds a pause until released.
type slowPauseScrobbler struct {
	*actionScrobbler
	entered, release chan struct{}
}

func (s *slowPauseScrobbler) ScrobblePause(ctx context.Context, event watchsync.ScrobbleEvent) error {
	close(s.entered)
	<-s.release
	return s.actionScrobbler.ScrobblePause(ctx, event)
}

// lateStartScrobbler runs before ahead of each start it records.
type lateStartScrobbler struct {
	*actionScrobbler
	before func()
}

func (s lateStartScrobbler) ScrobbleStart(ctx context.Context, event watchsync.ScrobbleEvent) error {
	s.before()
	return s.actionScrobbler.ScrobbleStart(ctx, event)
}

// report sends a player's progress report to h.
func (f *controlRestartFixture) report(t *testing.T, h *PlaybackHandler, sequence int64, paused bool) {
	t.Helper()
	caller := PlaybackCaller{UserID: 1, ProfileID: "profile-1", InstallationID: controlInstallation}
	if _, err := h.ApplyProgressV2(newAuthorizedPlaybackContext(), caller, f.sessionID, PlaybackProgressCommand{Sequence: sequence, Position: 100 + float64(sequence), IsPaused: paused}); err != nil {
		t.Errorf("report %d: %v", sequence, err)
	}
}

// endingFileResolver runs end when a file is looked up.
type endingFileResolver struct {
	FilePathResolver
	end func()
}

func (r endingFileResolver) GetByID(ctx context.Context, id int) (*models.MediaFile, error) {
	r.end()
	return r.FilePathResolver.GetByID(ctx, id)
}

// An open socket survives a check that cannot read the attempt, unless the play
// is known to have been revoked.
func TestSocketCheckClosesARevokedPlayWithoutTheAttempt(t *testing.T) {
	f := newControlRestartFixture(t, true)
	restarted, manager := f.server(NewPlaybackControlTicketStore(nil))
	restarted.checkInterval = 10 * time.Millisecond
	h := restarted.Playback
	h.StreamDeny = relayStreamDeny(t)
	store := &interruptedAttemptStore{MemoryPlanStoreV3: f.attempts}
	h.PlanStoreV3 = store
	socket := newControlSocketFixture(t)
	server := httptest.NewServer(restarted)
	t.Cleanup(server.Close)
	socket.server, socket.manager, socket.session = server, manager, &playback.Session{ID: f.sessionID}
	ticket, _, err := restarted.Mint(t.Context(), controlRestartIdentity(1, "profile-1"), f.sessionID, controlInstallation, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := socket.dial(t, ticket, nil); err != nil { //nolint:bodyclose // dial registers t.Cleanup to close the response body
		t.Fatal(err)
	}
	store.down.Store(true)
	waitForCondition(t, func() bool { return store.failed.Load() >= 3 }, "the socket was not checked")
	if !h.RealtimeHub.HasLane(f.sessionID) {
		t.Fatal("an unreadable attempt closed the connection")
	}
	h.StreamDeny.Deny(t.Context(), f.sessionID)
	waitForCondition(t, func() bool { return !h.RealtimeHub.HasLane(f.sessionID) }, "a revoked play kept its connection")
}

// interruptedAttemptStore stops answering attempt reads while down is set.
type interruptedAttemptStore struct {
	*playback.MemoryPlanStoreV3
	down   atomic.Bool
	failed atomic.Int64
}

func (s *interruptedAttemptStore) GetAttemptIdentity(ctx context.Context, sessionID string) (*playback.AttemptIdentityV3, error) {
	if s.down.Load() {
		s.failed.Add(1)
		return nil, errors.New("attempts unavailable")
	}
	return s.MemoryPlanStoreV3.GetAttemptIdentity(ctx, sessionID)
}

func (s *interruptedAttemptStore) GetAttempt(ctx context.Context, sessionID string) (*playback.AttemptRecordV3, error) {
	if s.down.Load() {
		return nil, errors.New("attempts unavailable")
	}
	return s.MemoryPlanStoreV3.GetAttempt(ctx, sessionID)
}
