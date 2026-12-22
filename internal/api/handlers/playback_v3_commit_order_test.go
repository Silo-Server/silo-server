package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Silo-Server/silo-server/internal/playback"
)

type observingSaveAttemptV3 struct {
	playback.PlanStoreV3
	save func(context.Context, playback.AttemptRecordV3) error
}

func (s observingSaveAttemptV3) SaveAttempt(ctx context.Context, record playback.AttemptRecordV3) error {
	return s.save(ctx, record)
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

// faultyAttemptStoreV3 fails the calls it is given an error for once and then
// works again, as a database that restarts under a playback start does.
// afterSaveErr fails the first lookup after the failed save.
type faultyAttemptStoreV3 struct {
	playback.PlanStoreV3
	lookupErr, saveErr, afterSaveErr error
}

func (s *faultyAttemptStoreV3) GetAttemptByPlaybackAttemptID(ctx context.Context, id string) (*playback.AttemptRecordV3, error) {
	if err := s.lookupErr; err != nil {
		s.lookupErr = nil
		return nil, err
	}
	return s.PlanStoreV3.GetAttemptByPlaybackAttemptID(ctx, id)
}

func (s *faultyAttemptStoreV3) SaveAttempt(ctx context.Context, record playback.AttemptRecordV3) error {
	if err := s.saveErr; err != nil {
		s.saveErr, s.lookupErr = nil, s.afterSaveErr
		return err
	}
	return s.PlanStoreV3.SaveAttempt(ctx, record)
}

// A start that loses the database while it reads or saves its attempt answers
// a retryable 503 and stores no decision, so the same body plays once the
// database is back. A failure a retry would only repeat stays a 500.
func TestStartPlaybackV2AttemptStoreOutage(t *testing.T) {
	shutdown := &pgconn.PgError{Code: "57P01"}
	for _, tc := range []struct {
		name  string
		store faultyAttemptStoreV3
		// unplayable makes the start save a refusal instead of a plan.
		unplayable bool
		status     int
		code       string
	}{
		{name: "lookup", store: faultyAttemptStoreV3{lookupErr: shutdown}, status: http.StatusServiceUnavailable, code: "dependency_unavailable"},
		{name: "plan save", store: faultyAttemptStoreV3{saveErr: shutdown}, status: http.StatusServiceUnavailable, code: "dependency_unavailable"},
		{name: "duplicate lookup", store: faultyAttemptStoreV3{saveErr: playback.ErrPlaybackAttemptExistsV3, afterSaveErr: shutdown}, status: http.StatusServiceUnavailable, code: "dependency_unavailable"},
		{name: "refusal save", store: faultyAttemptStoreV3{saveErr: shutdown}, unplayable: true, status: http.StatusServiceUnavailable, code: "dependency_unavailable"},
		{name: "lookup bug", store: faultyAttemptStoreV3{lookupErr: &pgconn.PgError{Code: "42703"}}, status: http.StatusInternalServerError, code: "internal_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDirectStartV3(t, &directStateV3{}, 1)
			tc.store.PlanStoreV3 = f.handler.PlanStoreV3
			f.handler.PlanStoreV3 = &tc.store
			if tc.unplayable {
				f.request.Capabilities.VideoDecode = nil
				f.request.ClientPlaybackContext.Deliveries = nil
			}
			response, err := f.handler.StartPlaybackV2(newAuthorizedPlaybackContext(), f.caller, f.request)
			failure, ok := errors.AsType[*PlaybackOperationError](err)
			if !ok || failure.Status != tc.status || failure.Code != tc.code || (failure.RetryAfter > 0) != (tc.status == http.StatusServiceUnavailable) {
				t.Fatalf("start = %+v, error %+v; want %d %s", response, err, tc.status, tc.code)
			}
			response, err = f.handler.StartPlaybackV2(newAuthorizedPlaybackContext(), f.caller, f.request)
			if err != nil || (response.PlaybackPlan == nil) != tc.unplayable || response.Terminal != nil && response.Terminal.Reason == "internal_error" {
				t.Fatalf("retry = %+v, error %v; want the decision a healthy start gets", response, err)
			}
		})
	}
}
