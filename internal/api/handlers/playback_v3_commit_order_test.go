package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/playback"
)

type observingSaveAttemptV3 struct {
	playback.PlanStoreV3
	save func(context.Context, playback.AttemptRecordV3) error
}

func (s observingSaveAttemptV3) SaveAttempt(ctx context.Context, record playback.AttemptRecordV3) error {
	return s.save(ctx, record)
}

func TestStartPlaybackV2SharedCapacityDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := playback.NewSessionManager(1, 1)
		var released string
		manager.SetSharedAdmission(func(context.Context, playback.Session, playback.SessionLimits, bool) (playback.SharedClaim, error) {
			// The database lock consumed part of the lease.
			<-time.After(10 * time.Second)
			return playback.SharedClaim{Release: func() {}}, nil
		}, func(ctx context.Context, s *playback.Session) {
			if ctx.Err() != nil {
				t.Error("cleanup used the expired preparation context")
			}
			released = s.ID
		})
		handler := newKeyedPlaybackHandler(manager, testPlaybackFileResolver{file: v3HandlerFixtureFile(t)})
		handler.ItemAccess = allowAllPlaybackItemAccess{}
		store := handler.PlanStoreV3
		var sessionID string
		handler.PlanStoreV3 = observingSaveAttemptV3{PlanStoreV3: store, save: func(ctx context.Context, record playback.AttemptRecordV3) error {
			if record.SessionID == "" {
				return store.SaveAttempt(ctx, record)
			}
			sessionID = record.SessionID
			<-time.After(playback.StartupSessionGrace - 10*time.Second)
			synctest.Wait()
			if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
				t.Error("a slow plan could still publish after its reservation expired")
				return store.SaveAttempt(ctx, record)
			}
			return ctx.Err()
		}}
		rr := httptest.NewRecorder()
		serveStartPlaybackV2(t, handler, rr, httptest.NewRequest(http.MethodPost, "/api/v2/playback/start",
			strings.NewReader(marshalV3StartRequest(t, v3HandlerStartRequest()))).WithContext(newAuthorizedPlaybackContext()))
		if sessionID == "" || released != sessionID || strings.Contains(rr.Body.String(), `"outcome":"playable"`) {
			t.Fatalf("expired start %q released %q, response %s", sessionID, released, rr.Body.String())
		}
	})
}

func TestStartPlaybackV2PersistsBeforeTransportPublication(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		t.Run(map[bool]string{false: "save failure", true: "shutdown after save"}[shutdown], func(t *testing.T) {
			file := v3HandlerFixtureFile(t)
			handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0), testPlaybackFileResolver{file: file})
			handler.ItemAccess = allowAllPlaybackItemAccess{}
			handler.PlaybackConfig = playbackTestConfig(writePlaybackTestFFmpeg(t), t.TempDir())
			presetLocalRegistryV3(handler, playback.NewTransformationRegistryV3([]playback.TransformationSpecV3{{Name: "audio_to_aac", RecipeVersion: "2", Available: true}, {Name: "video_to_h264", RecipeVersion: "2", Available: true}}))
			start := v3HandlerStartRequest()
			start.ClientPlaybackContext.Deliveries = map[string]playback.DeliveryCapabilityV3{playback.DeliveryClassHLSV3: {Enabled: true, SupportedOnDevice: true}}
			underlying := handler.PlanStoreV3
			var sessionID string
			handler.PlanStoreV3 = observingSaveAttemptV3{PlanStoreV3: underlying, save: func(ctx context.Context, record playback.AttemptRecordV3) error {
				if record.SessionID == "" {
					return underlying.SaveAttempt(ctx, record)
				}
				sessionID = record.SessionID
				if handler.tm.GetTranscodeSession(sessionID) != nil {
					t.Error("transport published before durable attempt was saved")
				}
				if !shutdown {
					return errors.New("forced attempt persistence failure")
				}
				shutdownCtx, cancel := context.WithCancel(t.Context())
				done := handler.tm.StartShutdownCleanup(shutdownCtx)
				cancel()
				<-done
				return underlying.SaveAttempt(ctx, record)
			}}
			request := func() *httptest.ResponseRecorder {
				rr := httptest.NewRecorder()
				serveStartPlaybackV2(t, handler, rr, httptest.NewRequest(http.MethodPost, "/api/v2/playback/start", strings.NewReader(marshalV3StartRequest(t, start))).WithContext(newAuthorizedPlaybackContext()))
				return rr
			}
			rr := request()
			if sessionID == "" {
				t.Fatalf("did not reach SaveAttempt: %d %s", rr.Code, rr.Body.String())
			}
			if strings.Contains(rr.Body.String(), `"outcome":"playable"`) {
				t.Fatalf("failed start returned playable: %s", rr.Body.String())
			}
			if handler.tm.GetTranscodeSession(sessionID) != nil {
				t.Fatal("failed start leaked published transport")
			}
			if _, err := handler.sessionMgr.GetSession(sessionID); err == nil {
				t.Fatal("failed start retained live playback session")
			}
			if shutdown {
				rr = request()
				if strings.Contains(rr.Body.String(), `"outcome":"playable"`) || !strings.Contains(rr.Body.String(), "session_expired") {
					t.Fatalf("shutdown attempt replay: %d %s", rr.Code, rr.Body.String())
				}
			}
		})
	}
}

type observingCompleteReplanV3 struct {
	playback.PlanStoreV3
	complete func(context.Context)
}

func (s observingCompleteReplanV3) CompleteReplan(ctx context.Context, sessionID, requestID, leaseToken, previousRequestID string, response json.RawMessage, record playback.AttemptRecordV3) error {
	s.complete(ctx)
	return s.PlanStoreV3.CompleteReplan(ctx, sessionID, requestID, leaseToken, previousRequestID, response, record)
}

// The other replicas stop counting a replan's additional encoder when its
// claim expires, so its plan must not become durable after that.
func TestReplanPlaybackV2SharedEncoderDeadline(t *testing.T) {
	manager := playback.NewSessionManager(1, 1)
	manager.SetSharedAdmission(func(context.Context, playback.Session, playback.SessionLimits, bool) (playback.SharedClaim, error) {
		return playback.SharedClaim{Release: func() {}, Restore: func(playback.PlayMethod) {}}, nil
	}, func(context.Context, *playback.Session) {})
	handler := newKeyedPlaybackHandler(manager, testPlaybackFileResolver{file: v3HandlerFixtureFile(t)})
	handler.ItemAccess = allowAllPlaybackItemAccess{}
	handler.PlaybackConfig = playbackTestConfig(writePlaybackTestFFmpeg(t), t.TempDir())
	presetLocalRegistryV3(handler, playback.NewTransformationRegistryV3([]playback.TransformationSpecV3{
		{Name: playback.TransformationAudioToAACV3, RecipeVersion: playback.TransformationAudioToAACRecipeVersionV3, Available: true},
		{Name: playback.TransformationVideoToH264V3, RecipeVersion: playback.TransformationVideoToH264RecipeVersionV3, Available: true},
	}))
	start := v3HandlerStartRequest()
	start.ClientPlaybackContext.Deliveries[playback.DeliveryClassHLSV3] = playback.DeliveryCapabilityV3{
		Enabled: true, SupportedOnDevice: true, Containers: []string{"hls"},
		VideoCodecs: []string{"h264"}, AudioDecodeCodecs: []string{"aac"},
	}
	started := startPlayableDecisionV2(t, handler, marshalV3StartRequest(t, start))
	t.Cleanup(func() {
		if ts := handler.tm.GetTranscodeSession(started.SessionID); ts != nil {
			_ = ts.Close()
		}
	})
	method := func() playback.PlayMethod {
		session, err := manager.GetSession(started.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		return session.PlayMethod
	}
	if got := method(); got != playback.PlayDirect {
		t.Fatalf("start plays %q, want direct", got)
	}
	var bound time.Duration
	handler.PlanStoreV3 = observingCompleteReplanV3{PlanStoreV3: handler.PlanStoreV3, complete: func(ctx context.Context) {
		if deadline, ok := ctx.Deadline(); ok {
			bound = time.Until(deadline)
		}
	}}
	plan := started.PlaybackPlan
	change := func(id, quality string) {
		bound = 0
		response := replanPlaybackDecisionV2(t, handler, started.SessionID, playback.ReplanRequestV3{
			ProtocolVersion: playback.ProtocolV3, Operation: playback.ReplanOperationQualityChangeV3, QualityPreference: quality,
			PlaybackAttemptID: start.PlaybackAttemptID, ReplanRequestID: "shared-deadline-replan-" + id,
			FailedPlanID: plan.PlanID, PlanAttemptID: "shared-deadline-attempt-" + id, PlanAttemptKey: plan.PlanAttemptKey, AttemptCount: 1,
			SelectedTracks: plan.SelectedTracks, Capabilities: start.Capabilities, ClientPlaybackContext: start.ClientPlaybackContext,
		})
		if response.PlaybackPlan == nil {
			t.Fatalf("replan to %s = %#v", quality, response.Terminal)
		}
		plan = response.PlaybackPlan
	}
	change("0001", "720p-medium")
	if got := method(); got != playback.PlayTranscode || bound <= 0 || bound > playback.StartupSessionGrace {
		t.Fatalf("replan to %q may commit for %v, want at most the claim's %v", got, bound, playback.StartupSessionGrace)
	}
	// It already holds its encoder, so no new claim can expire under it.
	change("0002", "480p")
	if got := method(); got != playback.PlayTranscode || bound != 0 {
		t.Fatalf("replan of a running %q is bounded to %v", got, bound)
	}
}
