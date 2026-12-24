package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// Playback service seams for the v2 adapter (internal/apiv2/playback.go).
//
// Every operation here runs the same application logic as the frozen v1
// handlers; the seams exist so the typed v2 adapter can call it without an
// http.ResponseWriter. The v2 additions over v1 are the installation check,
// durable per-attempt sequencing of progress and stop on the attempt row
// (playback.ProgressStoreV3), and the stream deny marker written on stop.

// PlaybackCaller carries the authenticated identity and bounded client facts
// of one v2 playback request. InstallationID is the value the client read
// from capabilities; a mutation from a different installation is refused.
type PlaybackCaller struct {
	ConnectionDeviceID                                    string
	UserID                                                int
	ProfileID, InstallationID                             string
	DeviceID, DeviceName, Platform                        string
	UserAgent, RemoteAddr                                 string
	ClientName, ClientVersion, ClientBuild, ClientChannel string
	// DeclaredDevice is the device the client declared in its
	// X-Silo-Device-* headers. A successful start registers it in the
	// profile's device registry. It is separate from DeviceID, the playback
	// device named by the v2 X-Device-ID header.
	DeclaredDevice DeviceMetadata
	// LoginSessionID is the caller's login session ("" for an API key);
	// MayReachOtherDevices is asked before it acts on a stream another
	// login session started (mayActOnAttempt). Nil allows that.
	LoginSessionID       string
	MayReachOtherDevices func(context.Context) error
}

// PlaybackCapabilitiesView is the v2 capabilities body. State is always
// "available": there is no admission step in front of playback.
type PlaybackCapabilitiesView struct {
	InstallationID, Revision, State string
	Allowed                         bool
	ProtocolVersions                []int
	Features                        []string
	Deliveries                      []playback.DeliveryV3
	// The connection speed test's schedule, with connection_speed_v1. A zero
	// target means the server has no bitrates to set one from.
	BandwidthProbeTargetKbps    int
	BandwidthProbeAutomatic     bool
	BandwidthProbeMaxAgeSeconds int
}

const playbackCapabilityStateAvailable = "available"

// PlaybackOperationError is a typed application failure the v2 adapter maps
// to a problem; the v1 handlers write it with writePlaybackOperationError.
type PlaybackOperationError struct {
	Status        int
	Code, Message string
	// RetryAfter is the retry hint in seconds the v2 adapter sends as
	// Retry-After; zero sends none.
	RetryAfter int
	// Reason says who ended a 410 playback_session_ended, for a player that
	// tells the two apart (PlaybackEndedReasonAdmin,
	// PlaybackEndedReasonNoProgress); empty when it is not one of them. The v2
	// adapter sends it as the problem's reason.
	Reason string
}

func (e *PlaybackOperationError) Error() string { return e.Message }
func playbackOperationError(status int, code, message string) *PlaybackOperationError {
	return &PlaybackOperationError{Status: status, Code: code, Message: message}
}
func playbackFileOperationError(err error) error {
	if errors.Is(err, catalog.ErrItemNotFound) || errors.Is(err, catalog.ErrEpisodeNotFound) {
		return playbackOperationError(http.StatusNotFound, "not_found", "Media file not found")
	}
	return playbackOperationError(http.StatusInternalServerError, "internal_error", "Failed to authorize media file")
}
func playbackPreflightOperationError(err error) error {
	if isPlaybackFileMissing(err) {
		return playbackOperationError(http.StatusNotFound, "not_found", playbackFileMissingMessage(err))
	}
	return playbackOperationError(http.StatusInternalServerError, "internal_error", "Failed to access source media file")
}
func playbackPersistenceOperationError(err error) error {
	if errors.Is(err, playback.ErrIdempotencyKeyReusedV3) {
		return playbackOperationError(http.StatusConflict, "playback_attempt_reused", "The playback attempt ID belongs to a different request")
	}
	// An error that already is the answer, such as the replay gate's 503
	// dependency_unavailable, reaches the client as it is.
	var operationErr *PlaybackOperationError
	if errors.As(err, &operationErr) {
		return operationErr
	}
	return playbackOperationError(http.StatusInternalServerError, "internal_error", "Failed to persist the playback decision")
}
func playbackSessionNotFoundOperationError() *PlaybackOperationError {
	return playbackOperationError(http.StatusNotFound, "session_not_found", "Playback session not found")
}
func playbackStoreOperationError() *PlaybackOperationError {
	return playbackOperationError(http.StatusServiceUnavailable, "unavailable", "Playback state is temporarily unavailable")
}

// PlaybackProgressCommand is one v2 progress sample. Sequence orders the
// samples of an attempt; a higher sequence wins even when position moves
// backward.
type PlaybackProgressCommand struct {
	Sequence int64   `json:"sequence"`
	Position float64 `json:"position"`
	IsPaused bool    `json:"is_paused"`
}

// PlaybackStopCommand is one v2 stop. StopID is the client-minted identity of
// the stop; the optional final sample (Sequence, Position, IsPaused) is applied
// before the stop writer runs when it is newer than the last progress.
type PlaybackStopCommand struct {
	StopID   string   `json:"stop_id"`
	Sequence int64    `json:"sequence"`
	Position *float64 `json:"position,omitempty"`
	IsPaused bool     `json:"is_paused"`
}

// PlaybackAcceptedProgress is the latest sample the attempt holds after a
// progress or stop call.
type PlaybackAcceptedProgress struct {
	Sequence int64   `json:"sequence"`
	Position float64 `json:"position"`
	IsPaused bool    `json:"is_paused"`
}

// PlaybackMutationView is the v2 progress/stop response body.
type PlaybackMutationView struct {
	Outcome   string                    `json:"outcome"`
	Accepted  *PlaybackAcceptedProgress `json:"accepted,omitempty"`
	StopID    string                    `json:"stop_id,omitempty"`
	HistoryID string                    `json:"history_id,omitempty"`
}

// PlaybackCodeProgressConflict is the error code for an equal sequence with a
// different sample; the v2 adapter maps it to its 409 problem type.
const PlaybackCodeProgressConflict = "progress_conflict"

// Mutation outcomes.
const (
	PlaybackOutcomeApplied     = playback.ProgressAppliedV3
	PlaybackOutcomeReplayed    = playback.ProgressReplayedV3
	PlaybackOutcomeStaleSample = playback.ProgressStaleSampleV3
	PlaybackOutcomeStopped     = "stopped"
)

// PlaybackReplanCommand is the typed v2 replan intent: the v3 wire body plus
// the digest of its canonical encoding, which fingerprints a reused request id.
type PlaybackReplanCommand struct {
	Request playback.ReplanRequestV3
	Digest  string
}

// PlaybackRouteEventCommand is the typed v2 route report: the v3 event plus
// the client-minted identity that makes a retry after a lost 202 a no-op.
type PlaybackRouteEventCommand struct {
	EventID string
	Event   playback.RouteEventV3
}

func (h *PlaybackHandler) validatePlaybackCaller(ctx context.Context, caller PlaybackCaller) error {
	if caller.UserID <= 0 || caller.UserID != apimw.GetUserID(ctx) || caller.ProfileID == "" || caller.ProfileID != apimw.GetProfileID(ctx) {
		return playbackOperationError(http.StatusForbidden, "forbidden", "Playback identity does not match the authenticated profile")
	}
	if h.InstallationID == "" {
		return playbackOperationError(http.StatusConflict, "capability_not_configured", "Playback installation identity is not configured")
	}
	if caller.InstallationID != h.InstallationID {
		return playbackOperationError(http.StatusConflict, "installation_changed", "Playback installation changed; refresh capabilities")
	}
	return nil
}

// PlaybackCapabilities is GET /api/v2/playback/capabilities. The installation
// id is diagnostics.ServerInstanceID, set on the handler at construction.
func (h *PlaybackHandler) PlaybackCapabilities(ctx context.Context, userID int, profileID string) (PlaybackCapabilitiesView, error) {
	view := PlaybackCapabilitiesView{State: playbackCapabilityStateAvailable, Allowed: true, ProtocolVersions: []int{playback.ProtocolV3}, Features: []string{}, Deliveries: []playback.DeliveryV3{}}
	if userID <= 0 || userID != apimw.GetUserID(ctx) || profileID == "" || profileID != apimw.GetProfileID(ctx) {
		return view, playbackOperationError(http.StatusForbidden, "forbidden", "Playback identity does not match the authenticated profile")
	}
	if h.InstallationID == "" {
		return view, playbackOperationError(http.StatusConflict, "capability_not_configured", "Playback installation identity is not configured")
	}
	view.InstallationID = h.InstallationID
	view.Features = append(playback.NativeServerFeaturesV3(), "sequenced_progress_v1", "fixed_media_file_v1", "marker_segments_v1", "trickplay_v1", "bandwidth_probe_v1", playback.FeatureConnectionSpeedV1, playback.FeatureParallelBandwidthProbeV1)
	if h.WatchTogetherAvailable {
		view.Features = append(view.Features, "watch_party_source_fallback_v1", "watch_party_coordinator_v1")
	}
	view.Deliveries = []playback.DeliveryV3{playback.DeliveryOriginalHTTPV3, playback.DeliveryRemuxProgressiveV3, playback.DeliveryRemuxHLSV3}
	settings := h.playbackConfig()
	if settings.TranscodeEnabled {
		view.Deliveries = append(view.Deliveries, playback.DeliveryTranscodeHLSV3)
	}
	view.BandwidthProbeAutomatic = !settings.AutomaticBandwidthProbeOff
	view.BandwidthProbeMaxAgeSeconds = int(settings.BandwidthProbeMaxAge() / time.Second)
	view.BandwidthProbeTargetKbps = h.bandwidthProbeTargetKbps(ctx)
	capability, _ := json.Marshal(view) // This view contains only JSON-safe scalar values.
	digest := sha256.Sum256(capability)
	view.Revision = hex.EncodeToString(digest[:])
	return view, nil
}

// The application pipeline still uses private request-based routing helpers.
// This request contains only caller facts; it is never dispatched to an HTTP
// handler and never carries credentials, a body stream, or a response writer.
// nativeAPIV2ContextKey marks a personal-collection read that renders poster
// collages.
type nativeAPIV2ContextKey struct{}
type playbackConnectionDeviceContextKey struct{}

// playbackDeclaredDeviceContextKey carries PlaybackCaller.DeclaredDevice
// beside the request playbackCallerRequest builds.
type playbackDeclaredDeviceContextKey struct{}

// WithNativeAPIV2 marks a personal-collection read as one of the list
// operations that render poster collages (see collagesForRead).
func WithNativeAPIV2(ctx context.Context) context.Context {
	return context.WithValue(ctx, nativeAPIV2ContextKey{}, true)
}

func isNativeAPIV2(ctx context.Context) bool {
	native, _ := ctx.Value(nativeAPIV2ContextKey{}).(bool)
	return native
}

// attemptNegotiatedSubRipV3 reports whether an attempt negotiated original SRT.
// The SRT representation its current plan published decides when there is
// one. With no SRT published yet, the attempt negotiated it only if the client
// sent subrip_sidecar_v1 and a /api/v2 decision of this server offered it. The
// stored token alone is not enough: a server that predates the feature stored
// it verbatim for any client, on either surface, and never offered it.
func attemptNegotiatedSubRipV3(record *playback.AttemptRecordV3) bool {
	if published, original := playback.PublishedSubRipRepresentationV3(record.CurrentPlan.Subtitle.Inventory); published {
		return original
	}
	return playback.HasFeatureV3(record.NormalizedRequest.ClientFeatures, playback.FeatureSubripSidecarV3) &&
		playback.HasFeatureV3(record.StartResponse.ServerFeatures, playback.FeatureSubripSidecarV3)
}

// requireAttemptAPISurfaceV3 keeps an attempt on the SRT representation it
// negotiated: a start retried with subrip_sidecar_v1 must not replay an
// attempt negotiated without it, which would break the feature's promise.
// requested is the retried start's feature list; replans pass nil because a
// replan keeps the negotiated representation anyway.
func requireAttemptAPISurfaceV3(record *playback.AttemptRecordV3, requested []string) error {
	if record == nil {
		return nil
	}
	if !attemptNegotiatedSubRipV3(record) && playback.HasFeatureV3(requested, playback.FeatureSubripSidecarV3) {
		return playbackOperationError(http.StatusConflict, "playback_attempt_reused", "The playback attempt was negotiated without subrip_sidecar_v1")
	}
	return nil
}

// replanSubtitleFeaturesV3 returns the client features a replan attaches its
// subtitle artifact with: subrip_sidecar_v1 present exactly when the attempt
// negotiated original SRT. Every replan, not only a seek reanchor, keeps that
// representation for the attempt's lifetime.
func replanSubtitleFeaturesV3(record *playback.AttemptRecordV3, clientFeatures []string) []string {
	if record == nil {
		return clientFeatures
	}
	features := playback.WithoutFeatureV3(clientFeatures, playback.FeatureSubripSidecarV3)
	if attemptNegotiatedSubRipV3(record) {
		features = append(features, playback.FeatureSubripSidecarV3)
	}
	return features
}

// withNativeServerFeaturesV3 advertises the /api/v2-only features on a
// decision the shared start/replan application produced.
func withNativeServerFeaturesV3(response playback.DecisionResponseV3) playback.DecisionResponseV3 {
	if len(response.ServerFeatures) > 0 {
		response.ServerFeatures = playback.NativeServerFeaturesV3()
	}
	return response
}

func playbackCallerRequest(ctx context.Context, caller PlaybackCaller) *http.Request {
	headers := make(http.Header)
	ctx = context.WithValue(ctx, playbackConnectionDeviceContextKey{}, caller.ConnectionDeviceID)
	ctx = context.WithValue(ctx, playbackDeclaredDeviceContextKey{}, caller.DeclaredDevice)
	headers.Set(deviceIDHeader, caller.DeviceID)
	headers.Set(deviceNameHeader, caller.DeviceName)
	headers.Set(devicePlatformHeader, caller.Platform)
	headers.Set("User-Agent", caller.UserAgent)
	headers.Set("X-Silo-Client", caller.ClientName)
	headers.Set("X-Silo-Client-Version", caller.ClientVersion)
	headers.Set("X-Silo-Client-Build", caller.ClientBuild)
	headers.Set("X-Silo-Client-Channel", caller.ClientChannel)
	return (&http.Request{Header: headers, RemoteAddr: caller.RemoteAddr, URL: &url.URL{}}).WithContext(ctx)
}

// playbackCallerSessionRequest is playbackCallerRequest with the routed
// session id, for application seams that read chi.URLParam.
func playbackCallerSessionRequest(ctx context.Context, caller PlaybackCaller, sessionID string) *http.Request {
	routeCtx := chi.NewRouteContext()
	routeCtx.URLParams.Add("session_id", sessionID)
	return playbackCallerRequest(context.WithValue(ctx, chi.RouteCtxKey, routeCtx), caller)
}

// StartPlaybackV2 is POST /api/v2/playback/start: the v1 start application
// (idempotent on playback_attempt_id + request digest) behind the installation
// check.
func (h *PlaybackHandler) StartPlaybackV2(ctx context.Context, caller PlaybackCaller, request playback.StartRequestV3) (playback.DecisionResponseV3, error) {
	if err := h.validatePlaybackCaller(ctx, caller); err != nil {
		return playback.DecisionResponseV3{}, err
	}
	body, err := json.Marshal(request)
	if err != nil {
		return playback.DecisionResponseV3{}, playbackOperationError(http.StatusBadRequest, "bad_request", "Invalid playback request")
	}
	start := playbackCallerRequest(ctx, caller)
	response, err := h.startPlaybackWithRetryV3(start, body)
	if err == nil && response.Outcome == playback.OutcomePlayableV3 {
		// The app identity the session recorded: the declared headers, with
		// the start body filling in what they left out.
		client := playbackClientInfoForStartV3(start, request.ClientPlaybackContext)
		start.Header.Set("X-Silo-Client-Version", client.Version)
		start.Header.Set("X-Silo-Client-Build", client.Build)
		h.recordStartingDevice(WithClientHeaders(ctx, start.Header), caller.UserID, caller.ProfileID, caller.DeclaredDevice)
	}
	return withNativeServerFeaturesV3(response), err
}

// ApplyProgressV2 is POST /api/v2/playback/{session_id}/progress. The sample
// is sequenced durably on the attempt row (compare-and-set on last_sequence);
// an applied sample is then persisted through the v1 progress writer, using
// the in-memory session when this replica holds it and a session synthesized
// from the attempt row otherwise. Progress never requires the in-memory
// session to exist.
func (h *PlaybackHandler) ApplyProgressV2(ctx context.Context, caller PlaybackCaller, sessionID string, command PlaybackProgressCommand) (PlaybackMutationView, error) {
	if err := h.validatePlaybackCaller(ctx, caller); err != nil {
		return PlaybackMutationView{}, err
	}
	if err := validatePlaybackSessionID(sessionID); err != nil {
		return PlaybackMutationView{}, err
	}
	if command.Sequence <= 0 || command.Position < 0 || math.IsNaN(command.Position) || math.IsInf(command.Position, 0) {
		return PlaybackMutationView{}, playbackOperationError(http.StatusBadRequest, "bad_request", "A positive progress sequence and a finite position are required")
	}
	store, ok := h.PlanStoreV3.(playback.ProgressStoreV3)
	if !ok {
		return PlaybackMutationView{}, playbackOperationError(http.StatusNotImplemented, "capability_unsupported", "Sequenced playback progress is not supported by this plan store")
	}
	record, err := h.ownedProgressAttemptV2(ctx, caller, sessionID)
	if err != nil {
		return PlaybackMutationView{}, err
	}
	if record.StoppedAt != nil {
		return PlaybackMutationView{}, h.stoppedAttemptError(ctx, sessionID, record)
	}
	if err := h.confirmPartyProgress(ctx, record, command); err != nil {
		if errors.Is(err, errPartyNotPlaying) {
			return PlaybackMutationView{Outcome: playback.ProgressStaleSampleV3}, nil
		}
		return PlaybackMutationView{}, err
	}
	sample := playback.ProgressSampleV3{Sequence: command.Sequence, Position: command.Position, IsPaused: command.IsPaused}
	receipt, err := store.ApplyProgress(ctx, sessionID, sample)
	switch {
	case errors.Is(err, playback.ErrProgressConflictV3):
		return PlaybackMutationView{}, playbackOperationError(http.StatusConflict, PlaybackCodeProgressConflict, "The sequence already has different progress")
	case errors.Is(err, playback.ErrAttemptStoppedV3):
		return PlaybackMutationView{}, h.stoppedAttemptError(ctx, sessionID, nil)
	case errors.Is(err, playback.ErrSessionNotFound):
		return PlaybackMutationView{}, playbackSessionNotFoundOperationError()
	case err != nil:
		return PlaybackMutationView{}, playbackStoreOperationError()
	}
	h.noteProgressReceipt(ctx, record, sample, receipt)
	view := PlaybackMutationView{Outcome: receipt.Outcome, Accepted: acceptedProgressV2(receipt.Accepted)}
	// An applied sample persists. A replayed one (the exact latest sample
	// again) persists too: the client retried because the first reply was
	// lost, which may have been before the side effects ran. The writers
	// are idempotent for an identical position, so redoing them is safe.
	if receipt.Outcome != playback.ProgressAppliedV3 && receipt.Outcome != playback.ProgressReplayedV3 {
		return view, nil
	}
	h.persistProgressV2(ctx, store, record, sessionID, sample, receipt.AcceptedAt)
	if receipt.PauseChanged {
		h.scrobblePauseChange(ctx, record, sample)
	}
	return view, nil
}

// maxProgressWritePassesV2 bounds how many times persistProgressV2 rewrites
// the side effects after the row moved under it. Each extra pass needs the
// row to have advanced while the previous write ran, so one is the norm.
const maxProgressWritePassesV2 = 3

// latestAcceptedSampleV2 reads the attempt's latest accepted sample by
// probing the row with sample: a repeat of the latest sample is "replayed",
// a stale one carries the newer sample in Accepted. ok is false when the
// attempt is stopped, gone, or the store failed, and nothing should be
// persisted.
func latestAcceptedSampleV2(ctx context.Context, store playback.ProgressStoreV3, sessionID string, sample playback.ProgressSampleV3) (playback.ProgressSampleV3, time.Time, bool) {
	receipt, err := store.ApplyProgress(ctx, sessionID, sample)
	if err != nil || receipt.Accepted == nil {
		return playback.ProgressSampleV3{}, time.Time{}, false
	}
	return *receipt.Accepted, receipt.AcceptedAt, true
}

// persistProgressV2 runs the side effects of a sample its receipt just
// reported as the attempt's latest, and reconciles them with the attempt row:
// another replica can accept a newer sequence before or during the write. A
// store that orders samples itself checks that the sample is still the latest,
// so one it accepted needs no second look at the row, written or not; every
// other outcome does. The user store also orders samples across attempts by
// acceptance time.
func (h *PlaybackHandler) persistProgressV2(ctx context.Context, store playback.ProgressStoreV3, record *playback.AttemptRecordV3, sessionID string, sample playback.ProgressSampleV3, acceptedAt time.Time) {
	// Within one replica the passes are serialized per session so two local
	// writers cannot interleave inside a pass.
	effects, waited := h.lockProgressSideEffects(sessionID)
	defer effects.Unlock()
	// The receipt is as fresh as a new read of the row would be, unless this
	// writer waited or a newer sample's side effects already ran.
	stale := waited || effects.sequence > sample.Sequence
	target := sample
	for pass := 0; ; pass++ {
		if pass > 0 || stale {
			latest, latestAt, ok := latestAcceptedSampleV2(ctx, store, sessionID, target)
			if !ok || pass > 0 && latest == target {
				return
			}
			if pass == maxProgressWritePassesV2 {
				slog.WarnContext(ctx, "playback progress side effects trail the attempt row", "component", "api", "session", sessionID, "playback_session_id", sessionID, "sequence", latest.Sequence)
				return
			}
			target, acceptedAt = latest, latestAt
		}
		effects.sequence = max(effects.sequence, target.Sequence)
		if h.writeProgressSideEffectsV2(ctx, record, sessionID, target, acceptedAt) {
			return
		}
	}
}

// writeProgressSideEffectsV2 applies one sample to the live session when this
// replica holds it and to the user-store writer either way. It reports
// whether the store found the sample still the attempt's latest (see
// persistProgress).
func (h *PlaybackHandler) writeProgressSideEffectsV2(ctx context.Context, record *playback.AttemptRecordV3, sessionID string, sample playback.ProgressSampleV3, acceptedAt time.Time) bool {
	session, err := h.sessionMgr.GetSession(sessionID)
	if err == nil && session != nil {
		wasPaused := session.IsPaused
		var updateErr error
		if mgr, ok := h.sessionMgr.(interface {
			UpdateProgressSample(string, playback.ProgressSampleV3) error
		}); ok {
			updateErr = mgr.UpdateProgressSample(sessionID, sample)
		} else {
			updateErr = h.sessionMgr.UpdateProgress(sessionID, sample.Position, sample.IsPaused)
		}
		if updateErr != nil && !errors.Is(updateErr, playback.ErrSessionNotFound) {
			slog.WarnContext(ctx, "failed to update live playback progress", "component", "api", "session", sessionID, "playback_session_id", sessionID, "error", updateErr)
		}
		if current, getErr := h.sessionMgr.GetSession(sessionID); getErr == nil && current != nil {
			h.syncSessionsOnPauseChange(ctx, wasPaused, current.IsPaused)
			return h.persistProgress(ctx, current, sample, acceptedAt, holdUntilV3(record))
		}
	}
	h.updateControlOnly(sessionID, sample)
	session, err = h.attemptSessionV2(ctx, record, sample.Position, sample.IsPaused)
	if err != nil {
		slog.WarnContext(ctx, "skipped progress write for an unreadable played file", "component", "api", "session", sessionID, "error", err)
		return false
	}
	return h.persistProgress(ctx, session, sample, acceptedAt, holdUntilV3(record))
}

// progressSideEffects orders one session's progress side effects on this
// replica. sequence is the newest sample they ran for.
type progressSideEffects struct {
	sync.Mutex
	sequence int64
}

// progressSideEffectLock serializes progress side effects for one session.
// Entries are dropped when the session stops (forgetProgressSideEffectLock);
// a late caller that still holds a dropped mutex simply finishes on it.
func (h *PlaybackHandler) progressSideEffectLock(sessionID string) func() {
	effects, _ := h.lockProgressSideEffects(sessionID)
	return effects.Unlock
}

// lockProgressSideEffects is progressSideEffectLock for the progress writer.
// waited reports that another holder had the lock first.
func (h *PlaybackHandler) lockProgressSideEffects(sessionID string) (effects *progressSideEffects, waited bool) {
	entry, ok := h.progressSideEffectLocks.Load(sessionID)
	if !ok {
		entry, _ = h.progressSideEffectLocks.LoadOrStore(sessionID, &progressSideEffects{})
	}
	effects, ok = entry.(*progressSideEffects)
	if !ok {
		effects = &progressSideEffects{}
	}
	if !effects.TryLock() {
		waited = true
		effects.Lock()
	}
	return effects, waited
}

// forgetProgressSideEffectLock releases the per-session lock entry once the
// attempt is terminal, so a long-lived replica does not retain one entry per
// historical session.
func (h *PlaybackHandler) forgetProgressSideEffectLock(sessionID string) {
	// Keep the mutex identity for the lifetime of the handler. Deleting it
	// while a writer still holds the old mutex lets a late writer create a
	// second mutex for the same session and run side effects concurrently.
}

// scrobblePauseChange tells the watch provider about the pause or resume an
// accepted sample made. The attempt row decides that it is one, not a copy of the
// session: any server can receive the report, whether it plays the session, holds
// a control-only copy or holds nothing. A pause or resume an administrator asked
// for is told the same way, by the report the player makes of it.
func (h *PlaybackHandler) scrobblePauseChange(ctx context.Context, record *playback.AttemptRecordV3, sample playback.ProgressSampleV3) {
	// A start still queued here must reach the provider first. It then tells the
	// provider of a pause accepted meanwhile (scrobblePauseAfterStart).
	if h.WatchScrobbler == nil || h.playbackStartUntold(record.SessionID) {
		return
	}
	// The change is reported once, so a client that hangs up must not lose it.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	h.sendPauseChange(ctx, record, sample)
}

// scrobblePauseAfterStart repeats to the watch provider the pause a play is in,
// after its start was sent. The pause can have been accepted, here or on another
// server, before the provider heard of the start, which would leave it playing.
func (h *PlaybackHandler) scrobblePauseAfterStart(ctx context.Context, sessionID string) {
	if h.WatchScrobbler == nil {
		return
	}
	record, err := h.realtimeProgressAttempt(ctx, sessionID)
	if err != nil || record == nil || record.LastSample == nil || !record.LastSample.IsPaused {
		return
	}
	sample := *record.LastSample
	sample.Sequence = record.PauseSequence
	h.sendPauseChange(ctx, record, sample)
}

// sendPauseChange sends the event of sample, which changed the pause state. It is
// built from the attempt alone: a copy held here can predate a replan.
func (h *PlaybackHandler) sendPauseChange(ctx context.Context, record *playback.AttemptRecordV3, sample playback.ProgressSampleV3) {
	sess, err := h.attemptSessionV2(ctx, record, sample.Position, sample.IsPaused)
	if err != nil || sess.DisableProgressPersistence {
		return
	}
	file, err := h.loadFileByPreferredID(ctx, requestedMediaFileID(sess), sess.MediaFileID)
	if err != nil || file == nil {
		return
	}
	event, ok := h.sessionScrobbleEvent(ctx, sess, file)
	if !ok {
		return
	}
	owner, err := h.playbackHistory(ctx, sess)
	if err != nil || !owner.Writer {
		return
	}
	if owner.ViewingID != "" {
		event.PlaybackSessionID = owner.ViewingID
	}
	// Last, because any server can end the play or accept a newer report during
	// the reads above. The lock keeps a newer change on this server from reaching
	// the provider between the check and the send.
	unlock := h.progressSideEffectLock(sess.ID)
	defer unlock()
	if !h.pauseChangeStands(ctx, sess.ID, sample) {
		return
	}
	if sample.IsPaused {
		err = h.WatchScrobbler.ScrobblePause(ctx, event)
	} else {
		err = h.WatchScrobbler.ScrobbleStart(ctx, event)
	}
	if err != nil {
		slog.WarnContext(ctx, "failed to queue watch provider pause or resume scrobble", "component", "api",
			"session", sess.ID, "playback_session_id", sess.ID, "paused", sample.IsPaused, "error", err)
	}
}

// pauseChangeStands reports whether a native play goes on and sample is still its
// latest pause or resume; a newer one has its own event. The end of a play stops
// the attempt and writes the deny marker, in either order, before it tells the
// watch provider, and the stop can fail to be written, so both are read. Nothing
// is sent for an attempt that cannot be read.
func (h *PlaybackHandler) pauseChangeStands(ctx context.Context, sessionID string, sample playback.ProgressSampleV3) bool {
	attempt, err := h.realtimeProgressAttempt(ctx, sessionID)
	if err != nil {
		slog.WarnContext(ctx, "skipped a watch provider pause or resume: could not read the playback attempt", "component", "api",
			"session", sessionID, "playback_session_id", sessionID, "error", err)
		return false
	}
	if attempt == nil || attempt.StoppedAt != nil || attempt.LastSample == nil || attempt.LastSample.IsPaused != sample.IsPaused {
		return false
	}
	// A server too old to store the sequence leaves only the state to go by.
	if attempt.PauseSequence != 0 && attempt.PauseSequence != sample.Sequence {
		return false
	}
	return !h.playRevoked(ctx, sessionID)
}

// startStands reports whether a play has not ended, on any server, before the
// watch provider hears of its start. A start is sent when that cannot be read.
func (h *PlaybackHandler) startStands(ctx context.Context, sessionID string) bool {
	attempt, err := h.realtimeProgressAttempt(ctx, sessionID)
	if err == nil && attempt != nil && attempt.StoppedAt != nil {
		return false
	}
	return !h.playRevoked(ctx, sessionID)
}

// playRevoked reads the deny marker past its cache, which can lag a stop.
func (h *PlaybackHandler) playRevoked(ctx context.Context, sessionID string) bool {
	denied, err := h.StreamDeny.Lookup(ctx, sessionID)
	if err != nil {
		slog.WarnContext(ctx, "could not read the stream deny marker before a watch provider event", "component", "api",
			"session", sessionID, "playback_session_id", sessionID, "error", err)
	}
	return denied
}

// StopPlaybackV2 is DELETE /api/v2/playback/{session_id}. The first stop wins
// the compare-and-set on stopped_at: it applies the optional final sample,
// runs the v1 stop/history writer, stops the local session and transcode,
// writes the stream deny marker, and records the receipt on the row. Every
// later stop, with any stop id, replays the stored receipt.
func (h *PlaybackHandler) StopPlaybackV2(ctx context.Context, caller PlaybackCaller, sessionID string, command PlaybackStopCommand) (PlaybackMutationView, error) {
	if err := h.validatePlaybackCaller(ctx, caller); err != nil {
		return PlaybackMutationView{}, err
	}
	if err := validatePlaybackSessionID(sessionID); err != nil {
		return PlaybackMutationView{}, err
	}
	if id, err := uuid.Parse(command.StopID); err != nil || id == uuid.Nil || id.String() != command.StopID {
		return PlaybackMutationView{}, playbackOperationError(http.StatusBadRequest, "bad_request", "A canonical stop_id is required")
	}
	if serverStopID(sessionID, command.StopID) {
		// The server's own stop ids say who ended the attempt; a client
		// stop must not claim one.
		return PlaybackMutationView{}, playbackOperationError(http.StatusBadRequest, "bad_request", "The stop_id is reserved")
	}
	if command.Sequence < 0 || (command.Position == nil) != (command.Sequence == 0) ||
		(command.Position != nil && (*command.Position < 0 || math.IsNaN(*command.Position) || math.IsInf(*command.Position, 0))) {
		return PlaybackMutationView{}, playbackOperationError(http.StatusBadRequest, "bad_request", "Invalid stop identity or final sample")
	}
	store, ok := h.PlanStoreV3.(playback.ProgressStoreV3)
	if !ok {
		return PlaybackMutationView{}, playbackOperationError(http.StatusNotImplemented, "capability_unsupported", "Sequenced playback stop is not supported by this plan store")
	}
	record, err := h.ownedAttemptV2(ctx, caller, sessionID)
	if err != nil {
		return PlaybackMutationView{}, err
	}
	var final *playback.ProgressSampleV3
	if command.Position != nil {
		final = &playback.ProgressSampleV3{Sequence: command.Sequence, Position: *command.Position, IsPaused: command.IsPaused}
	}
	receipt, first, err := store.StopAttempt(ctx, sessionID, command.StopID, final)
	switch {
	case errors.Is(err, playback.ErrInvalidStopIDV3):
		return PlaybackMutationView{}, playbackOperationError(http.StatusBadRequest, "bad_request", "A canonical stop_id is required")
	case errors.Is(err, playback.ErrSessionNotFound):
		return PlaybackMutationView{}, playbackSessionNotFoundOperationError()
	case err != nil:
		return PlaybackMutationView{}, playbackStoreOperationError()
	}
	outcome := PlaybackOutcomeStopped
	if !first {
		outcome = PlaybackOutcomeReplayed
	}
	if !receipt.Finalized {
		// This stop won, or a replay found the winner's side effects
		// unfinished (the winning replica died between the CAS and the
		// writers). The history writer mints a new row per call, so exactly
		// one caller may run it: claim finalization on the row first. A
		// caller that loses the claim replays the receipt as stored.
		receipt = h.finalizeStopV2(ctx, store, record, sessionID, receipt)
	}
	h.forgetProgressSideEffectLock(sessionID)
	return PlaybackMutationView{Outcome: outcome, Accepted: acceptedProgressV2(receipt.Accepted), StopID: receipt.StopID, HistoryID: receipt.HistoryID}, nil
}

// stopFinalizationLease bounds how long a claimed finalization may run before
// another replay may take it over.
const stopFinalizationLease = 30 * time.Second

// finalizeStopV2 claims finalization, runs the stop side effects, and records
// the finalized receipt. When the claim is lost the stored receipt is returned
// unchanged. The request cannot fail from here: the receipt is already durable.
func (h *PlaybackHandler) finalizeStopV2(ctx context.Context, store playback.ProgressStoreV3, record *playback.AttemptRecordV3, sessionID string, receipt playback.StopReceiptV3) playback.StopReceiptV3 {
	leaseUntil := time.Now().Add(stopFinalizationLease)
	// The attempt already accepted the stop. Let the initial claim reach the
	// store even if the player closed its connection in the meantime.
	claimCtx, cancelClaim := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	claimed, err := store.ClaimStopFinalization(claimCtx, sessionID, leaseUntil)
	cancelClaim()
	if err != nil {
		slog.WarnContext(ctx, "failed to claim playback stop finalization", "component", "api", "session", sessionID, "playback_session_id", sessionID, "error", err)
		return receipt
	}
	if !claimed {
		// Another caller holds the lease. Wait for it to finish, or for its
		// lease to lapse and take over, bounded by the request context. The
		// receipt is re-read each round so the lease judged is the one the
		// store holds now, not the one read before the winner claimed.
		for {
			if replay, _, err := store.StopAttempt(ctx, sessionID, receipt.StopID, nil); err == nil {
				if replay.Finalized {
					return replay
				}
				receipt = replay
			} else if errors.Is(err, playback.ErrSessionNotFound) {
				// Cleanup may have reclaimed a retained stop after the other
				// finalizer finished. There is no lease left to take over.
				return receipt
			}
			if !receipt.FinalizingUntil.IsZero() && !time.Now().Before(receipt.FinalizingUntil) {
				leaseUntil = time.Now().Add(stopFinalizationLease)
				claimed, err = store.ClaimStopFinalization(ctx, sessionID, leaseUntil)
				if err == nil && claimed {
					break
				}
			}
			timer := time.NewTimer(25 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return receipt
			case <-timer.C:
			}
		}
	}
	// A player may close its HTTP connection once it has sent the stop.
	// Finish the durable claim within its lease even if that happens.
	ctx, cancel := context.WithDeadline(context.WithoutCancel(ctx), leaseUntil)
	defer cancel()
	historyID, err := h.finishStop(ctx, record, sessionID, receipt)
	if err != nil {
		slog.WarnContext(ctx, "failed to finalize playback stop", "component", "api", "session", sessionID, "error", err)
		return receipt
	}
	receipt.HistoryID = historyID
	receipt.Finalized = true
	receipt.FinalizingUntil = time.Time{}
	if err := store.RecordStopReceipt(ctx, sessionID, receipt); err != nil {
		slog.WarnContext(ctx, "failed to record playback stop receipt", "component", "api", "session", sessionID, "playback_session_id", sessionID, "error", err)
	}
	return receipt
}

// attemptSessionV2 synthesizes the session the v1 writers read when this
// replica does not hold the live one. Only the fields the writers consult are
// populated. It fails when it cannot read the played file to tell whether the
// attempt may save a part's progress: an attempt that did not negotiate
// multipart_item_timeline_v1 must not save one, and the writer's own read of
// the file could succeed where this one failed.
func (h *PlaybackHandler) attemptSessionV2(ctx context.Context, record *playback.AttemptRecordV3, position float64, paused bool) (*playback.Session, error) {
	session := &playback.Session{
		ID:                   record.SessionID,
		UserID:               record.UserID,
		ProfileID:            record.ProfileID,
		MediaFileID:          record.EffectiveMediaFileID,
		RequestedMediaFileID: record.RequestedMediaFileID,
		Position:             position,
		IsPaused:             paused,
	}
	session.DisableProgressPersistence = record.NormalizedRequest.ProgressPersistence == playback.ProgressPersistenceClientV3
	if !session.DisableProgressPersistence && h.fileResolver != nil {
		file, err := h.fileResolver.GetByID(ctx, record.EffectiveMediaFileID)
		needsCheck := !playback.HasFeatureV3(record.NormalizedRequest.ClientFeatures, playback.FeatureMultipartItemTimelineV3)
		if needsCheck && err != nil && !isPlaybackFileLookupMissing(err) && ctx.Err() == nil {
			// A detached writer used to get a second read. Retry the eligibility
			// check here so a transient error cannot drop an ordinary sample.
			file, err = h.fileResolver.GetByID(ctx, record.EffectiveMediaFileID)
		}
		switch {
		case err == nil:
			session.DisableProgressPersistence = !sessionKeepsMultipartProgressV3(file, record.NormalizedRequest.ClientFeatures)
		case needsCheck && !isPlaybackFileLookupMissing(err):
			return nil, fmt.Errorf("load played file %d: %w", record.EffectiveMediaFileID, err)
		}
	}
	return session, nil
}

// attemptOwnedBy reports whether the attempt belongs to the caller's profile.
func attemptOwnedBy(record *playback.AttemptRecordV3, caller PlaybackCaller) bool {
	return record != nil && record.UserID == caller.UserID && record.ProfileID == caller.ProfileID
}

func acceptedProgressV2(sample *playback.ProgressSampleV3) *PlaybackAcceptedProgress {
	if sample == nil {
		return nil
	}
	return &PlaybackAcceptedProgress{Sequence: sample.Sequence, Position: sample.Position, IsPaused: sample.IsPaused}
}

// ReplanPlaybackV2 is POST /api/v2/playback/{session_id}/replan: the full v1
// replan application (seek, track, quality and output changes).
func (h *PlaybackHandler) ReplanPlaybackV2(ctx context.Context, caller PlaybackCaller, sessionID string, command PlaybackReplanCommand) (playback.DecisionResponseV3, error) {
	if err := h.validatePlaybackCaller(ctx, caller); err != nil {
		return playback.DecisionResponseV3{}, err
	}
	if err := validatePlaybackSessionID(sessionID); err != nil {
		return playback.DecisionResponseV3{}, err
	}
	if command.Request.PlaybackAttemptID == "" || command.Request.ReplanRequestID == "" {
		return playback.DecisionResponseV3{}, playbackOperationError(http.StatusBadRequest, "bad_request", "Invalid replan request")
	}
	body, err := json.Marshal(command.Request)
	if err != nil {
		return playback.DecisionResponseV3{}, playbackOperationError(http.StatusBadRequest, "bad_request", "Invalid replan request")
	}
	// A stop accepted on any replica ends the attempt; a late recovery or
	// seek must not launch a replacement transport the deny marker will
	// refuse to serve. The store's commit predicate refuses stopped rows too.
	// Only the attempt's owner learns how it ended; anyone else gets the 403
	// the replan itself answers.
	record, err := h.PlanStoreV3.GetAttempt(ctx, sessionID)
	if refused := refuseOtherStream(ctx, caller, record, err); refused != nil {
		return playback.DecisionResponseV3{}, refused
	}
	if err == nil && record != nil && record.StoppedAt != nil {
		if !attemptOwnedBy(record, caller) {
			return playback.DecisionResponseV3{}, playbackOperationError(http.StatusForbidden, "forbidden", "Session belongs to another profile")
		}
		return playback.DecisionResponseV3{}, h.stoppedAttemptError(ctx, sessionID, record)
	}
	// Use the existing lookup only to skip speculative work for a replay,
	// stale plan or other profile. The locked read still decides the request.
	mayAwaitDirect := err == nil && record != nil && attemptOwnedBy(record, caller) &&
		record.PlaybackAttemptID == command.Request.PlaybackAttemptID &&
		record.CurrentPlanID == command.Request.FailedPlanID &&
		record.CurrentReplanRequestID != command.Request.ReplanRequestID
	response, err := h.replanPlaybackApplicationV3(playbackCallerSessionRequest(ctx, caller, sessionID), sessionID, body, mayAwaitDirect)
	if err != nil {
		// A stop that lands after the check above reaches the replan as a
		// missing live session or a refused commit, both reported as not
		// found. Re-read the attempt so an administrator stop, the paused
		// timeout or a stalled end still answers 410 instead of the 404 the
		// player renews from.
		var opErr *PlaybackOperationError
		if errors.Is(err, playback.ErrAttemptStoppedV3) || (errors.As(err, &opErr) && opErr.Status == http.StatusNotFound) {
			if record, getErr := h.PlanStoreV3.GetAttempt(ctx, sessionID); getErr == nil && attemptOwnedBy(record, caller) {
				if ended := endedAttemptError(record); ended != nil {
					return playback.DecisionResponseV3{}, ended
				}
			}
		}
		if errors.Is(err, playback.ErrAttemptStoppedV3) {
			return playback.DecisionResponseV3{}, playbackSessionNotFoundOperationError()
		}
	}
	return withNativeServerFeaturesV3(response), err
}

// ReportRouteEventV2 is POST /api/v2/playback/route-events. Only the ownership
// check waits on the store; the event itself is queued, and event_id dedups a
// retried report.
func (h *PlaybackHandler) ReportRouteEventV2(ctx context.Context, caller PlaybackCaller, command PlaybackRouteEventCommand) error {
	if err := h.validatePlaybackCaller(ctx, caller); err != nil {
		return err
	}
	if id, err := uuid.Parse(command.EventID); err != nil || id == uuid.Nil || id.String() != command.EventID {
		return playbackOperationError(http.StatusBadRequest, "bad_request", "A canonical event_id is required")
	}
	event := command.Event
	if !validRouteEventV3(event) {
		return playbackOperationError(http.StatusBadRequest, "bad_request", "Invalid route event")
	}
	if !h.allowRouteEventV3(caller.UserID, event.PlaybackAttemptID) {
		return playbackOperationError(http.StatusTooManyRequests, "event_rate_limited", "Playback route event rate exceeded")
	}
	var identity *playback.AttemptIdentityV3
	// planIdentity is the plan read of a plan summary, which keys the sample
	// by the plan the summary reports; every other event reads the identity only.
	var planIdentity *playback.AttemptPlanIdentityV3
	var err error
	switch {
	case event.Event == playback.RouteEventPlanSummaryV3 && event.SessionID != "":
		planIdentity, err = h.PlanStoreV3.GetAttemptPlanIdentity(ctx, event.SessionID, event.PlanID)
	case event.Event == playback.RouteEventPlanSummaryV3:
		planIdentity, err = h.PlanStoreV3.GetAttemptPlanIdentityByPlaybackAttemptID(ctx, event.PlaybackAttemptID, event.PlanID)
	case event.SessionID != "":
		identity, err = h.PlanStoreV3.GetAttemptIdentity(ctx, event.SessionID)
	default:
		identity, err = h.PlanStoreV3.GetAttemptIdentityByPlaybackAttemptID(ctx, event.PlaybackAttemptID)
	}
	if planIdentity != nil {
		identity = &planIdentity.AttemptIdentityV3
	}
	if err != nil {
		if !errors.Is(err, playback.ErrSessionNotFound) {
			return playbackStoreOperationError()
		}
		return playbackOperationError(http.StatusForbidden, "forbidden", "Route event does not belong to this profile")
	}
	if identity.UserID != caller.UserID || identity.ProfileID != caller.ProfileID ||
		(event.SessionID != "" && identity.PlaybackAttemptID != event.PlaybackAttemptID) ||
		(identity.SessionID == "" && !terminalStartRouteEventV3(event)) {
		return playbackOperationError(http.StatusForbidden, "forbidden", "Route event does not belong to this profile")
	}
	// A session another app opened reports only on attempts its own login
	// session started, as it acts only on those.
	if err := mayActOnAttempt(ctx, identity.LoginSessionID, caller); err != nil {
		return err
	}
	event.Diagnostics = sanitizeDiagnosticsV3(event.Diagnostics)
	// OutcomeSessionID is the session of the identity read above, not the
	// event's own session_id: a client that reports by attempt id alone still
	// reaches its session's plan outcome row. It never reaches the raw row.
	record := playback.RouteEventRecordV3{RouteEventV3: event, EventID: command.EventID, UserID: caller.UserID, ProfileID: caller.ProfileID, ClientName: caller.ClientName, ClientVersion: caller.ClientVersion, ClientBuild: caller.ClientBuild, ClientChannel: caller.ClientChannel, ClientModel: event.Diagnostics["device_model"], OutcomeSessionID: identity.SessionID}
	if event.Event == playback.RouteEventPlanSummaryV3 {
		record.ConnectionDeviceID = connectionDeviceV3(caller.ConnectionDeviceID)
		record.ConnectionKey = h.sampleConnectionKeyV3(ctx, caller.UserID, record.ConnectionDeviceID, planIdentity)
		record.ReceivedAt = time.Now().UTC()
		record.SampleLifetime = h.playbackConfig().BandwidthProbeMaxAge()
		if planIdentity != nil {
			record.ObservedAt = planIdentity.ReadAt
		}
		h.preparePlanSummaryRecoveryV3(ctx, &record, planIdentity)
		// Deduplicate plan_summary by event_id before applying synchronous
		// connection updates so a retried report after a lost 202 never
		// re-applies playback_sample or post-stall recovery.
		dedupCtx, cancelDedup := context.WithTimeout(ctx, planSummaryConnectionUpdateTimeout)
		inserted, dedupErr := h.PlanStoreV3.RecordRouteEvent(dedupCtx, record)
		cancelDedup()
		switch {
		case dedupErr == nil && !inserted:
			return nil
		case dedupErr == nil:
			record.EventPersisted = true
			h.applyPlanSummaryConnectionUpdatesV3(ctx, &record, planIdentity)
		default:
			slog.WarnContext(ctx, "playback plan_summary dedup write failed; deferring to queue", "error", dedupErr)
		}
	}
	h.enqueueRouteEventV3(record)
	return nil
}

// ReplanDigestV3 fingerprints the exact replan body so a reused request id with
// different input is a detectable idempotency violation.
func ReplanDigestV3(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func validatePlaybackSessionID(sessionID string) error {
	id, err := uuid.Parse(sessionID)
	if err != nil || id == uuid.Nil || id.String() != sessionID {
		return playbackOperationError(http.StatusBadRequest, "bad_request", "Invalid playback session ID")
	}
	return nil
}

// attemptStoppedElsewhere reports whether the attempt row is already stopped,
// so a replica reaping its stale local copy does not overwrite a stop another
// replica accepted. Unknown rows (no plan store, not found) report false.
func (h *PlaybackHandler) attemptStoppedElsewhere(ctx context.Context, sessionID string) bool {
	if h == nil || h.PlanStoreV3 == nil || sessionID == "" {
		return false
	}
	record, err := h.PlanStoreV3.GetAttempt(ctx, sessionID)
	return err == nil && record != nil && record.StoppedAt != nil
}

// attemptActiveElsewhere reports whether the attempt row saw progress more
// recently than this replica's copy did. Media and progress requests can land
// on another replica, leaving the local activity clock stale; that copy is
// dropped without finalizing so the live session elsewhere keeps serving.
func (h *PlaybackHandler) attemptActiveElsewhere(ctx context.Context, session *playback.Session) bool {
	if h == nil || h.PlanStoreV3 == nil || session == nil {
		return false
	}
	record, err := h.PlanStoreV3.GetAttempt(ctx, session.ID)
	if err != nil || record == nil || record.LastSample == nil || record.LastSampleAt.IsZero() {
		return false
	}
	return record.LastSampleAt.After(session.LastActivityAt)
}
