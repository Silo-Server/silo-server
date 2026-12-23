package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/google/uuid"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// A session another app's key opened is refused the media of every stream
// its own login session did not start before the deny marker is answered:
// the deny answer tells the attempt's account and profile that an
// administrator ended it (410) and anyone else 404, so answering it first
// would tell such a session which denied ids are its account's and
// profile's. Its own denied stream still answers 410, and every other
// session keeps the deny answer (owner 410, anyone else 404). Catches the
// own-stream check moving back behind the deny marker on any media route.
func TestGrantedAppOwnStreamCheckAnswersBeforeTheDenyMarker(t *testing.T) {
	const appLogin, otherLogin = "login-app", "login-phone"
	forbidden := "forbidden: " + SessionNotAllowedDetail
	ended := playbackSessionEndedErrorCode + ": Playback session has ended"
	missing := playbackSessionNotFoundErrorCode + ": Playback session not found"
	for _, tc := range []struct {
		name string
		// attempt is the stream's recorded attempt; nil records none.
		attempt *playback.AttemptRecordV3
		denied  bool
		kind    auth.SessionKind
		login   string
		status  int
		answer  string
	}{
		{name: "granted app, its own denied stream", denied: true, kind: auth.SessionKindGrantedApp, login: appLogin,
			attempt: &playback.AttemptRecordV3{UserID: 1, ProfileID: "profile-1", LoginSessionID: appLogin},
			status:  http.StatusGone, answer: ended},
		{name: "granted app, another profile's denied stream", denied: true, kind: auth.SessionKindGrantedApp, login: appLogin,
			attempt: &playback.AttemptRecordV3{UserID: 1, ProfileID: "profile-2", LoginSessionID: otherLogin},
			status:  http.StatusForbidden, answer: forbidden},
		{name: "granted app, its profile's denied stream from another device", denied: true, kind: auth.SessionKindGrantedApp, login: appLogin,
			attempt: &playback.AttemptRecordV3{UserID: 1, ProfileID: "profile-1", LoginSessionID: otherLogin},
			status:  http.StatusForbidden, answer: forbidden},
		{name: "granted app, another account's denied stream", denied: true, kind: auth.SessionKindGrantedApp, login: appLogin,
			attempt: &playback.AttemptRecordV3{UserID: 2, ProfileID: "profile-1", LoginSessionID: otherLogin},
			status:  http.StatusForbidden, answer: forbidden},
		{name: "granted app, unknown id", kind: auth.SessionKindGrantedApp, login: appLogin,
			status: http.StatusForbidden, answer: forbidden},
		{name: "granted app, another device's live stream", kind: auth.SessionKindGrantedApp, login: appLogin,
			attempt: &playback.AttemptRecordV3{UserID: 1, ProfileID: "profile-1", LoginSessionID: otherLogin},
			status:  http.StatusForbidden, answer: forbidden},
		{name: "own session, its account's denied stream", denied: true, login: otherLogin,
			attempt: &playback.AttemptRecordV3{UserID: 1, ProfileID: "profile-1", LoginSessionID: otherLogin},
			status:  http.StatusGone, answer: ended},
		{name: "own session, another profile's denied stream", denied: true, login: otherLogin,
			attempt: &playback.AttemptRecordV3{UserID: 1, ProfileID: "profile-2", LoginSessionID: "login-tv"},
			status:  http.StatusNotFound, answer: missing},
		{name: "own session, another account's denied stream", denied: true, login: otherLogin,
			attempt: &playback.AttemptRecordV3{UserID: 2, ProfileID: "profile-1", LoginSessionID: "login-tv"},
			status:  http.StatusNotFound, answer: missing},
	} {
		for _, route := range []string{"stream", "subtitle", "fonts", "manifest", "segment"} {
			t.Run(tc.name+"/"+route, func(t *testing.T) {
				ctx := context.Background()
				sessionID := uuid.NewString()
				store := playback.NewMemoryPlanStoreV3()
				deny := relayStreamDeny(t)
				if tc.attempt != nil {
					record := *tc.attempt
					record.PlaybackAttemptID, record.SessionID = uuid.NewString(), sessionID
					record.RequestedMediaFileID, record.EffectiveMediaFileID = 100, 100
					record.ExpiresAt = time.Now().Add(time.Hour)
					if err := store.SaveAttempt(ctx, record); err != nil {
						t.Fatal(err)
					}
				}
				if tc.denied {
					claimNativeEnd(ctx, store, deny, sessionID, adminStopID(sessionID)).finish(ctx, sessionID, "")
				}
				stream := NewStreamHandler(playback.NewSessionManager(0, 0), nil)
				stream.StreamDeny, stream.PlanStoreV3 = deny, store
				hls := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
				hls.StreamDeny, hls.PlanStoreV3 = deny, store

				req := playbackTestRequest(http.MethodGet, "/", nil, map[string]string{"session_id": sessionID, "track": "0", "name": "segment0.m4s"})
				callerCtx := apimw.SetClaims(req.Context(), &auth.Claims{UserID: 1, Role: "user", TokenType: auth.TokenTypeAccess, SessionID: tc.login, SessionKind: tc.kind})
				callerCtx = apimw.SetProfileID(callerCtx, "profile-1")

				var status int
				var answer string
				if route == "fonts" {
					_, err := stream.SubtitleFonts(callerCtx, SubtitleFontRequest{SessionID: sessionID, Track: "0", Query: url.Values{}})
					var apiErr *APIError
					if !errors.As(err, &apiErr) {
						t.Fatalf("fonts: %v, want an API error", err)
					}
					status, answer = apiErr.Status, apiErr.Code+": "+apiErr.Message
				} else {
					rr := httptest.NewRecorder()
					map[string]http.HandlerFunc{
						"stream":   stream.HandleStream,
						"subtitle": stream.HandleSubtitle,
						"manifest": hls.HandleGetTranscodeManifest,
						"segment":  hls.HandleGetTranscodeSegment,
					}[route](rr, req.WithContext(callerCtx))
					var body struct{ Error, Message string }
					_ = json.Unmarshal(rr.Body.Bytes(), &body)
					status, answer = rr.Code, body.Error+": "+body.Message
				}
				if status != tc.status || answer != tc.answer {
					t.Fatalf("%d %q, want %d %q", status, answer, tc.status, tc.answer)
				}
			})
		}
	}
}
