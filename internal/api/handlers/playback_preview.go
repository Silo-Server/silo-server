package handlers

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/policy"
)

// FeaturePlaybackPreviewV1 advertises POST /api/v2/playback/preview in the
// native playback capabilities.
const FeaturePlaybackPreviewV1 = "playback_preview_v1"

// A playback preview runs a start's planning, including every alternate-version
// choice and the account's admission check, and stops before the commit: it
// stores no attempt, opens no session, records no learned limit, registers no
// device and sends no route event. It reads stored metadata only, so it never
// probes, stats or reads the media files. Start and preview share one code
// path; the preview context turns off each side effect where it would happen.
type playbackPreviewKeyV3 struct{}

func withPlaybackPreviewV3(ctx context.Context) context.Context {
	return context.WithValue(ctx, playbackPreviewKeyV3{}, true)
}

func playbackPreviewV3(ctx context.Context) bool {
	preview, _ := ctx.Value(playbackPreviewKeyV3{}).(bool)
	return preview
}

// playbackKnownCopySafety is the probe ensurer's no-I/O read: the copy-safety
// verdict when it is already known, and nothing else.
// *scanner.PlaybackProbeEnsurer implements it.
type playbackKnownCopySafety interface {
	KnownCopySafety(file *models.MediaFile) *models.MediaFile
}

// playbackAdmissionCheckerV3 is the session manager's admission decision
// without the session. *playback.SessionManager implements it.
type playbackAdmissionCheckerV3 interface {
	CheckAdmission(ctx context.Context, userID int, method playback.PlayMethod, transcodeAudio bool) error
}

// previewAttemptPrefix marks the attempt id a preview plans under in the start
// timing log. The id is never stored.
const previewAttemptPrefix = "preview-"

// PreviewPlaybackV2 is POST /api/v2/playback/preview: the decision a start
// with this request would make now, without starting anything. The request's
// playback_attempt_id is replaced; a preview has no attempt.
func (h *PlaybackHandler) PreviewPlaybackV2(ctx context.Context, caller PlaybackCaller, request playback.StartRequestV3) (playback.DecisionResponseV3, error) {
	if err := h.validatePlaybackCaller(ctx, caller); err != nil {
		return playback.DecisionResponseV3{}, err
	}
	request.PlaybackAttemptID = previewAttemptPrefix + uuid.NewString()
	body, err := json.Marshal(request)
	if err != nil {
		return playback.DecisionResponseV3{}, playbackOperationError(http.StatusBadRequest, "bad_request", "Invalid playback request")
	}
	response, err := h.startPlaybackWithRetryV3(playbackCallerRequest(withPlaybackPreviewV3(ctx), caller), body)
	return withNativeServerFeaturesV3(response), err
}

// previewAdmittedDecisionV3 is the decision for a plan that would play, once
// the account's admission has had its say: a start's session would be refused
// for the account's transcoding permissions, its stream or transcode count, or
// server policy. A refused surround conversion falls back to the next route,
// as it does on start.
func (h *PlaybackHandler) previewAdmittedDecisionV3(r *http.Request, userID int, warnings []playback.DegradationWarningV3, result playback.PlannerResultV3, plannerInput func() (playback.PlannerInputV3, bool), mode mediaAuthModeV3) playback.DecisionResponseV3 {
	refusal := h.previewAdmissionV3(r.Context(), userID, result)
	if fallback, ok := h.replanWithoutSurroundConversionV3(r.Context(), mode, plannerInput, result, refusal); ok {
		appendStartWarningsV3(&fallback, warnings)
		result = fallback
		refusal = h.previewAdmissionV3(r.Context(), userID, result)
	}
	if refusal != nil {
		return playback.NewTerminalResponseV3(refusal.reason, refusal.message, refusal.retryable)
	}
	return normalizeDecisionResponseV3(playback.DecisionResponseV3{
		ProtocolVersion: playback.ProtocolV3,
		ServerFeatures:  playback.ServerFeaturesV3(),
		Outcome:         playback.OutcomePlayableV3,
		PlaybackPlan:    result.Plan,
	})
}

// previewAdmissionV3 is the refusal a start's session admission would give
// this plan now, or nil.
func (h *PlaybackHandler) previewAdmissionV3(ctx context.Context, userID int, result playback.PlannerResultV3) *transportErrorV3 {
	checker, ok := h.sessionMgr.(playbackAdmissionCheckerV3)
	if !ok || result.Plan == nil {
		return nil
	}
	// Admission's policy decision is logged only for a session it admits or
	// refuses; a preview starts none.
	if err := checker.CheckAdmission(policy.WithoutDecisionLog(ctx), userID, result.PlayMethod, result.TranscodeAudio); err != nil {
		return sessionStartErrorV3(err)
	}
	return nil
}
