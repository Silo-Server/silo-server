package handlers

import (
	"context"
	"errors"
	"net/http"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// ownedAttemptV2 loads the live attempt row for sessionID and checks it
// belongs to the caller.
func (h *PlaybackHandler) ownedAttemptV2(ctx context.Context, caller PlaybackCaller, sessionID string) (*playback.AttemptRecordV3, error) {
	return checkAttemptOwner(ctx, caller, sessionID, h.PlanStoreV3.GetAttempt)
}

// progressAttemptReader is a plan store that can read an attempt for a
// progress report without its plan documents. The record it returns holds the
// attempt's identity, media files, stop and party preparation, and of its
// documents only CurrentPlan's Delivery and source duration, and
// NormalizedRequest's ProgressPersistence, WatchPartyPreparation,
// ClientFeatures and MultipartStart. Everything else is zero, so use it for nothing else.
type progressAttemptReader interface {
	GetProgressAttempt(ctx context.Context, sessionID string) (*playback.AttemptRecordV3, error)
}

// ownedProgressAttemptV2 is ownedAttemptV2 for a progress report, which needs
// only what progressAttemptReader reads. Activating a prepared Watch Party
// attempt needs the whole record.
func (h *PlaybackHandler) ownedProgressAttemptV2(ctx context.Context, caller PlaybackCaller, sessionID string) (*playback.AttemptRecordV3, error) {
	reader, ok := h.PlanStoreV3.(progressAttemptReader)
	if !ok {
		return h.ownedAttemptV2(ctx, caller, sessionID)
	}
	record, err := checkAttemptOwner(ctx, caller, sessionID, reader.GetProgressAttempt)
	if err == nil && record.PartyPreparationRevision != 0 {
		return h.ownedAttemptV2(ctx, caller, sessionID)
	}
	return record, err
}

func checkAttemptOwner(ctx context.Context, caller PlaybackCaller, sessionID string, get func(context.Context, string) (*playback.AttemptRecordV3, error)) (*playback.AttemptRecordV3, error) {
	record, err := get(ctx, sessionID)
	if err != nil {
		if errors.Is(err, playback.ErrSessionNotFound) {
			return nil, playbackSessionNotFoundOperationError()
		}
		return nil, playbackStoreOperationError()
	}
	if !attemptOwnedBy(record, caller) {
		return nil, playbackOperationError(http.StatusForbidden, "forbidden", "Session belongs to another profile")
	}
	if err := mayActOnAttempt(ctx, record.LoginSessionID, caller); err != nil {
		return nil, err
	}
	return record, nil
}

// mayActOnAttempt refuses a caller that may act only on playback its own
// login session started when another login session (or none, a stream
// started before the record) started the attempt: a session another app
// opened must not stop, seek or report progress for the person's other
// devices. It asks only for an attempt the caller's session did not start,
// so a client acting on its own stream adds no query here.
func mayActOnAttempt(ctx context.Context, attemptLoginSessionID string, caller PlaybackCaller) error {
	if caller.MayReachOtherDevices == nil || (caller.LoginSessionID != "" && attemptLoginSessionID == caller.LoginSessionID) {
		return nil
	}
	err := caller.MayReachOtherDevices(ctx)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, auth.ErrSessionNotAllowed):
		return playbackOperationError(http.StatusForbidden, "forbidden", SessionNotAllowedDetail)
	case errors.Is(err, auth.ErrSessionRevoked):
		return playbackOperationError(http.StatusUnauthorized, "unauthorized", "Login session is no longer valid")
	}
	return playbackStoreOperationError()
}

// refuseOtherStream is mayActOnAttempt for a route that read the attempt
// itself: record and err are what GetAttempt answered. An attempt of
// another profile, or none, is left to the route's own answer. Only a
// session another app's key opened carries the rule, so a store error
// refuses only such a session; for every other caller a failed read falls
// through to the route's own answer, as before the rule existed.
func refuseOtherStream(ctx context.Context, caller PlaybackCaller, record *playback.AttemptRecordV3, err error) error {
	if caller.MayReachOtherDevices != nil && err != nil && !errors.Is(err, playback.ErrSessionNotFound) {
		return playbackStoreOperationError()
	}
	if err == nil && record != nil && attemptOwnedBy(record, caller) {
		return mayActOnAttempt(ctx, record.LoginSessionID, caller)
	}
	return nil
}

// grantedAppStreamError refuses a session another app's key opened the media
// of a playback session its own login session did not start: the media
// routes otherwise check only the account and profile, so such a session that
// learned another device's playback session id could fetch its stream,
// manifest, segments and subtitles. The attempt row records the login session
// that started it; a missing row (a stream with no recorded login session)
// refuses such a session too, and a failed read is unavailable. Every other
// caller, a stream reference included, passes without a read.
func grantedAppStreamError(ctx context.Context, store playback.PlanStoreV3, sessionID string) error {
	claims := apimw.GetClaims(ctx)
	if !claims.IsGrantedApp() {
		return nil
	}
	if store == nil {
		return apiError(http.StatusForbidden, "forbidden", SessionNotAllowedDetail)
	}
	record, err := store.GetAttempt(ctx, sessionID)
	switch {
	case errors.Is(err, playback.ErrSessionNotFound):
		return apiError(http.StatusForbidden, "forbidden", SessionNotAllowedDetail)
	case err != nil:
		return apiError(http.StatusServiceUnavailable, "service_unavailable", "Failed to load playback session")
	case record.LoginSessionID != claims.SessionID:
		return apiError(http.StatusForbidden, "forbidden", SessionNotAllowedDetail)
	}
	return nil
}

// requireGrantedAppOwnStream writes grantedAppStreamError's refusal and
// reports whether the request may go on.
func requireGrantedAppOwnStream(w http.ResponseWriter, r *http.Request, store playback.PlanStoreV3, sessionID string) bool {
	err := grantedAppStreamError(r.Context(), store, sessionID)
	if err == nil {
		return true
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		writeError(w, apiErr.Status, apiErr.Code, apiErr.Message)
	}
	return false
}
