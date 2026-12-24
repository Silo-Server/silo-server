package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/access"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/playback"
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
			session, err := manager.GetSession(f.sessionID)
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
			// Only a proxy-served play outlives a gap in its player's reports.
			if expired := manager.CleanInactive(time.Nanosecond, time.Nanosecond); (len(expired) == 0) != test.proxied {
				t.Fatalf("idle sweep expired %d sessions, proxied %v", len(expired), test.proxied)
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
		{name: "ended while it was rebuilt", identity: controlRestartIdentity(1, "profile-1"), want: ErrPlaybackControlSocketSessionResuming,
			mutate: func(_ *testing.T, f *controlRestartFixture, h *PlaybackHandler) {
				// The stop lands after the card was checked and before the copy
				// exists, so it finds nothing here to drop.
				h.PlanStoreV3 = &rereadStore{MemoryPlanStoreV3: f.attempts, reread: func(record *playback.AttemptRecordV3) error {
					record.StoppedAt = new(time.Now())
					return nil
				}}
			}},
		{name: "replanned while it was rebuilt", identity: controlRestartIdentity(1, "profile-1"), want: ErrPlaybackControlSocketSessionResuming,
			mutate: func(_ *testing.T, f *controlRestartFixture, h *PlaybackHandler) {
				h.PlanStoreV3 = &rereadStore{MemoryPlanStoreV3: f.attempts, reread: func(record *playback.AttemptRecordV3) error {
					record.CurrentPlanID = "plan:successor"
					return nil
				}}
			}},
		{name: "denied", identity: controlRestartIdentity(1, "profile-1"), want: ErrPlaybackControlSocketSessionResuming,
			mutate: func(t *testing.T, f *controlRestartFixture, h *PlaybackHandler) {
				h.StreamDeny = relayStreamDeny(t)
				h.StreamDeny.Deny(t.Context(), f.sessionID)
			}},
		{name: "recipe of a superseded plan", identity: controlRestartIdentity(1, "profile-1"), want: ErrPlaybackControlSocketSessionResuming,
			mutate: func(_ *testing.T, f *controlRestartFixture, _ *PlaybackHandler) {
				card := f.recipes.cards[f.sessionID]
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
			if _, err := manager.GetSession(f.sessionID); err == nil {
				t.Fatal("a refused ticket left a session behind")
			}
		})
	}
}

// rereadStore changes what the attempt says from its second full read on.
type rereadStore struct {
	*playback.MemoryPlanStoreV3
	reads  int
	reread func(*playback.AttemptRecordV3) error
}

func (s *rereadStore) GetAttempt(ctx context.Context, sessionID string) (*playback.AttemptRecordV3, error) {
	record, err := s.MemoryPlanStoreV3.GetAttempt(ctx, sessionID)
	if s.reads++; err != nil || s.reads == 1 {
		return record, err
	}
	changed := *record
	if err := s.reread(&changed); err != nil {
		return nil, err
	}
	return &changed, nil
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

// Another server, or a proxy, can be sending the play's media while the copy a
// control request restored here hears nothing. Its idle expiry must not end the
// play for the viewer.
func TestIdleCopyRestoredForControlDoesNotEndThePlay(t *testing.T) {
	f := newControlRestartFixture(t, false)
	restarted, manager := f.server(NewPlaybackControlTicketStore(nil))
	if _, _, err := restarted.Mint(t.Context(), controlRestartIdentity(1, "profile-1"), f.sessionID, controlInstallation, nil); err != nil {
		t.Fatal(err)
	}
	// A HEAD opens and closes a transport without delivering any media.
	if err := manager.BeginTransport(f.sessionID); err != nil {
		t.Fatal(err)
	}
	if err := manager.EndTransport(f.sessionID); err != nil {
		t.Fatal(err)
	}
	expired := manager.CleanInactive(time.Nanosecond, time.Nanosecond)
	if len(expired) != 1 {
		t.Fatalf("idle sweep expired %d sessions, want the restored copy", len(expired))
	}
	restarted.Playback.expireSessionCopy(t.Context(), expired[0])
	attempt, err := f.attempts.GetAttempt(t.Context(), f.sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if attempt.StoppedAt != nil {
		t.Fatal("an idle copy restored for control ended the play")
	}
	if len(f.recipes.deleted) != 0 {
		t.Fatal("an idle copy restored for control dropped the play's recipe")
	}
}

// A server's restored copy outlives a stop another server handled until its
// idle sweep. It must not admit control of the ended session meanwhile.
func TestControlTicketAfterAStopOnAnotherServer(t *testing.T) {
	f := newControlRestartFixture(t, true)
	restarted, manager := f.server(NewPlaybackControlTicketStore(nil))
	restarted.Playback.StreamDeny = relayStreamDeny(t)
	mint := func() error {
		_, _, err := restarted.Mint(t.Context(), controlRestartIdentity(1, "profile-1"), f.sessionID, controlInstallation, nil)
		return err
	}
	if err := mint(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.attempts.StopAttempt(t.Context(), f.sessionID, uuid.NewString(), nil); err != nil {
		t.Fatal(err)
	}
	// The copy still here must not refuse the viewer's next play either.
	manager.SetLimitProvider(func(context.Context, int) (playback.SessionLimits, error) {
		return playback.SessionLimits{MaxStreams: 1}, nil
	})
	manager.SetSharedAdmission(func(context.Context, playback.Session, playback.SessionLimits, bool) (playback.SharedClaim, error) {
		return playback.SharedClaim{}, nil // the shared count leaves out the stopped play
	}, nil)
	if _, err := manager.StartSession(1, "profile-1", 42, playback.PlayDirect, false); err != nil {
		t.Fatalf("next play after the stop: %v", err)
	}
	restarted.Playback.StreamDeny.Deny(t.Context(), f.sessionID)
	if err := mint(); !errors.Is(err, ErrPlaybackControlSocketSessionEnded) {
		t.Fatalf("mint after the stop = %v, want the session ended", err)
	}
}

// A media request without a stream token cannot rebuild a session whose attempt
// negotiated tokens, and a proxy's media is not the API's to serve, although a
// recipe is now stored for both.
func TestStoredRecipeDoesNotRebuildTokenMedia(t *testing.T) {
	for name, f := range map[string]*controlRestartFixture{
		"token stream":           newControlRestartFixture(t, false),
		"header stream on proxy": newControlRestartFixture(t, true, playback.FeatureHeaderAuthenticatedMediaV3, playback.FeatureAuthorizedMediaOriginsV3),
	} {
		if _, stored := f.recipes.cards[f.sessionID]; !stored {
			t.Fatalf("%s: no recipe was stored", name)
		}
		card, err := storedSessionRecipeV3(newAuthorizedPlaybackContext(), f.recipes, f.attempts, f.sessionID, 1)
		if err != nil || card != nil {
			t.Errorf("%s: a media request without a token was offered card %v (err %v)", name, card, err)
		}
	}
}
