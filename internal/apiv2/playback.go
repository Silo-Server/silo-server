package apiv2

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/netaccess"
	"github.com/Silo-Server/silo-server/internal/playback"
)

const playbackCacheControl = "no-store"

const (
	opGetPlaybackCapabilities  = "getPlaybackCapabilities"
	opStartPlayback            = "startPlayback"
	opUpdatePlaybackProgress   = "updatePlaybackProgress"
	opStopPlayback             = "stopPlayback"
	opReplanPlayback           = "replanPlayback"
	opReportPlaybackRouteEvent = "reportPlaybackRouteEvent"
)

// PlaybackService is the application seam behind the v2 playback operations.
// It is *handlers.PlaybackHandler in production; the same code answers the
// v1 bridge routes.
type PlaybackService interface {
	PlaybackCapabilities(context.Context, int, string) (handlers.PlaybackCapabilitiesView, error)
	StartPlaybackV2(context.Context, handlers.PlaybackCaller, playback.StartRequestV3) (playback.DecisionResponseV3, error)
	ApplyProgressV2(context.Context, handlers.PlaybackCaller, string, handlers.PlaybackProgressCommand) (handlers.PlaybackMutationView, error)
	StopPlaybackV2(context.Context, handlers.PlaybackCaller, string, handlers.PlaybackStopCommand) (handlers.PlaybackMutationView, error)
	ReplanPlaybackV2(context.Context, handlers.PlaybackCaller, string, handlers.PlaybackReplanCommand) (playback.DecisionResponseV3, error)
	ReportRouteEventV2(context.Context, handlers.PlaybackCaller, handlers.PlaybackRouteEventCommand) error
}

type PlaybackCapabilities struct {
	BandwidthProbeURL           string `json:"bandwidth_probe_url,omitempty" format:"uri"`
	BandwidthProbeTargetKbps    *int   `json:"bandwidth_probe_target_kbps,omitempty" nullable:"false" doc:"With connection_speed_v1: the rate a quick speed test has to prove, the highest bitrate the server would plan for this viewer plus 25%. Absent when the server has no bitrates to set it from."`
	BandwidthProbeAutomatic     *bool  `json:"bandwidth_probe_automatic,omitempty" nullable:"false" doc:"With connection_speed_v1: false when the administrator turned automatic speed tests off. Test speed still works."`
	BandwidthProbeMaxAgeSeconds *int   `json:"bandwidth_probe_max_age_seconds,omitempty" nullable:"false" doc:"With connection_speed_v1: how long a speed reading stays current."`
	Capability
	InstallationID   ID                    `json:"installation_id,omitempty"`
	ProtocolVersions []int                 `json:"protocol_versions"`
	Features         []string              `json:"features"`
	Deliveries       []playback.DeliveryV3 `json:"deliveries"`
}
type WatchPartyPreparationV3 struct {
	RoomID       string `json:"room_id" minLength:"1" maxLength:"128"`
	TransitionID string `json:"transition_id" minLength:"1" maxLength:"128"`
}

// PlaybackStartOptions is what a start says about the attempt and the player,
// apart from what it plays and for whom.
type PlaybackStartOptions struct {
	InstallationID             ID                                 `json:"installation_id" minLength:"1"`
	ProtocolVersion            int                                `json:"protocol_version"`
	ClientFeatures             []string                           `json:"client_features"`
	PlaybackAttemptID          string                             `json:"playback_attempt_id"`
	QualityPreference          string                             `json:"quality_preference" doc:"auto (the default), a resolution such as 1080p, or a rung label from available_qualities. auto plays the source unless the device cannot, a measured bandwidth_estimate_kbps cannot carry it, or it is above bandwidth_cap_kbps. original is a deprecated alias of auto."`
	AllowAlternateVersions     *bool                              `json:"allow_alternate_versions,omitempty" nullable:"false" doc:"False keeps the requested source file for this attempt, including quality changes and failure recovery. A multipart resume can open another part of the same version. Omitted or true allows alternate versions."`
	SubtitleFidelityPreference playback.SubtitleFidelityV3        `json:"subtitle_fidelity_preference"`
	StartPosition              *float64                           `json:"start_position,omitempty" nullable:"false"`
	ProgressPersistence        playback.ProgressPersistenceV3     `json:"progress_persistence,omitempty" enum:"server,client"`
	Origin                     playback.PlayOriginV3              `json:"origin,omitempty" enum:"library,tv" doc:"What the play came from: library, or tv for a play started from a TV channel after tuneTVChannel. Omitted means library. It labels the play in the admin session and history views and changes nothing about what the caller may play. With tv, a fallback to another version prefers one as long as the requested file, and moves start_position so that both would end together, or to 0 when that is before its beginning, and it then ends early. tv requires progress_persistence client, so the play writes no resume point."`
	AudioTrackID               string                             `json:"audio_track_id,omitempty" doc:"Explicit audio track identity picked by the viewer. Omit both audio_track_id and audio_track_index when the viewer did not pick a track (do not echo effective_audio_track_index) so the server resolves saved/profile preference and refines for unconverted playback."`
	AudioTrackIndex            *int                               `json:"audio_track_index,omitempty" nullable:"false" doc:"Explicit zero-based audio track ordinal picked by the viewer. Omit when no track was picked so the server resolves preference and avoids unnecessary audio conversion."`
	SubtitleTrackID            string                             `json:"subtitle_track_id,omitempty" doc:"Selected subtitle track identity. Omitting both subtitle_track_id and subtitle_track_index means subtitles off; clients rely on omission for off and for burn-in refusal retries."`
	SubtitleTrackIndex         *int                               `json:"subtitle_track_index,omitempty" nullable:"false" doc:"Selected subtitle track index in the combined inventory. Omitting both subtitle_track_id and subtitle_track_index means subtitles off."`
	Metered                    bool                               `json:"metered,omitempty" doc:"Deprecated; ignored. A client on a metered link sends its cellular quality as quality_preference and bandwidth_cap_kbps instead." deprecated:"true"`
	BandwidthEstimateKbps      *int                               `json:"bandwidth_estimate_kbps,omitempty" nullable:"false" doc:"Measured throughput to this server, such as a bandwidth probe result. auto sends a source whose bitrate fits 80% of it as-is and lowers only one that does not. Omit it rather than send a guess."`
	BandwidthEstimateSource    string                             `json:"bandwidth_estimate_source,omitempty" enum:"probe,observed_rebuffer"`
	ObservedThroughputKbps     *int                               `json:"observed_throughput_kbps,omitempty" nullable:"false" minimum:"100" maximum:"1000000" doc:"What the plan that kept buffering received, measured as plan_summary throughput_kbps. Only with bandwidth_estimate_source observed_rebuffer; the server plans with, and learns, the lower of it and bandwidth_estimate_kbps."`
	LearnedLimit               string                             `json:"learned_limit,omitempty" enum:"ignore,clear"`
	BandwidthCapKbps           *int                               `json:"bandwidth_cap_kbps,omitempty" nullable:"false"`
	MediaTransport             string                             `json:"media_transport,omitempty" enum:"regular,direct" doc:"The transport the client asks the media to use. direct asks for the direct path to this server; send it only when the local route is not active, the device is enrolled and the engine is up. Omitted means regular."`
	Capabilities               playback.ClientCodecCapabilitiesV3 `json:"client_capabilities"`
	ClientPlaybackContext      playback.ClientPlaybackContextV3   `json:"client_playback_context"`
}

type PlaybackStartBody struct {
	PlaybackStartOptions
	WatchPartyPreparation *WatchPartyPreparationV3 `json:"watch_party_preparation,omitempty" nullable:"false" doc:"Prepare the next Watch Party episode paused. The connected profile, transition and pinned file must match the room. Viewing begins on the first advancing frame after release."`
	FileID                ID                       `json:"file_id"`
	ProfileID             ID                       `json:"profile_id"`
}
type PlaybackBandwidthLimit struct {
	Kbps      int    `json:"kbps"`
	Source    string `json:"source" enum:"observed_rebuffer"`
	ExpiresAt string `json:"expires_at" format:"date-time"`
}

type PlaybackPlan struct {
	BandwidthLimit         *PlaybackBandwidthLimit         `json:"bandwidth_limit,omitempty"`
	ProtocolVersion        int                             `json:"protocol_version"`
	PlanID                 string                          `json:"plan_id"`
	PlanAttemptKey         string                          `json:"plan_attempt_key"`
	SessionID              string                          `json:"session_id,omitempty"`
	ExpiresAt              string                          `json:"expires_at,omitempty"`
	Delivery               playback.DeliveryV3             `json:"delivery"`
	Stream                 playback.StreamV3               `json:"stream"`
	Timeline               playback.TimelineV3             `json:"timeline"`
	SelectedTracks         playback.SelectedTracksV3       `json:"selected_tracks"`
	EffectiveRecipe        playback.EffectiveRecipeV3      `json:"effective_recipe"`
	Claims                 playback.ValidationClaimsV3     `json:"claims"`
	Subtitle               playback.SubtitleDecisionV3     `json:"subtitle"`
	Transformations        []playback.TransformationV3     `json:"transformations"`
	AppliedQuirks          []playback.AppliedQuirkV3       `json:"applied_quirks"`
	RuntimeCorrections     []string                        `json:"runtime_corrections"`
	AvailableQualities     []playback.AvailableQualityV3   `json:"available_qualities" doc:"Fixed quality rungs a quality_change replan may request, in menu order. The source is not listed: quality_preference auto returns to it. Empty when no rung applies."`
	DegradationWarnings    []playback.DegradationWarningV3 `json:"degradation_warnings"`
	DecisionReason         string                          `json:"decision_reason"`
	RequestedMediaFileID   ID                              `json:"requested_media_file_id"`
	EffectiveMediaFileID   ID                              `json:"effective_media_file_id"`
	Source                 PlaybackSource                  `json:"source"`
	SubtitleFidelityPolicy string                          `json:"subtitle_fidelity_policy"`
	ActiveQuality          string                          `json:"active_quality,omitempty" doc:"The available_qualities label this plan delivers, so a client can mark that menu entry: the label quality_preference named while the menu lists it and the encode keeps its resolution, otherwise the rung whose resolution class and bitrate the encode matches. Absent when the plan delivers no listed entry, such as the source played unchanged or a plain-resolution or auto request whose capped encode falls between two rungs. Present on servers that advertise plan_active_quality_v1."`
	MediaTransport         string                          `json:"media_transport" enum:"regular,direct" doc:"The transport this plan's media uses. direct means the client carries the media requests it would send to its saved base URL through the direct path to the api host; regular means the saved base URL, or the local route."`
}
type PlaybackSource struct {
	MediaFileID        ID                          `json:"media_file_id"`
	DurationSeconds    *float64                    `json:"duration_seconds,omitempty"`
	Container          string                      `json:"container,omitempty"`
	VideoCodec         string                      `json:"video_codec,omitempty"`
	VideoProfile       string                      `json:"video_profile,omitempty"`
	VideoLevel         int                         `json:"video_level,omitempty"`
	BitDepth           int                         `json:"bit_depth,omitempty"`
	ColorRange         string                      `json:"color_range,omitempty"`
	Width              int                         `json:"width,omitempty"`
	Height             int                         `json:"height,omitempty"`
	FrameRate          float64                     `json:"frame_rate,omitempty"`
	BitrateKbps        int                         `json:"bitrate_kbps,omitempty"`
	DynamicRange       string                      `json:"dynamic_range,omitempty"`
	HDR10Plus          bool                        `json:"hdr10_plus"`
	DVProfile          int                         `json:"dolby_vision_profile,omitempty"`
	DVLevel            int                         `json:"dolby_vision_level,omitempty"`
	DVBLCompatID       int                         `json:"dv_bl_compat_id,omitempty"`
	DVBaseLayerProven  bool                        `json:"dv_base_layer_proven,omitempty"`
	DVEnhancementLayer playback.EnhancementLayerV3 `json:"dv_enhancement_layer"`
	AudioCodec         string                      `json:"audio_codec,omitempty"`
	AudioChannels      int                         `json:"audio_channels,omitempty"`
	AudioLayout        string                      `json:"audio_layout,omitempty"`
	VideoCopyUnsafe    bool                        `json:"video_copy_unsafe,omitempty"`
}

type PlaybackDecision struct {
	ProtocolVersion int                        `json:"protocol_version"`
	ServerFeatures  []string                   `json:"server_features"`
	Outcome         playback.DecisionOutcomeV3 `json:"outcome"`
	SessionID       string                     `json:"session_id,omitempty" doc:"Present only when outcome is playable. A terminal decision (adaptation_unavailable), from start or replan, carries none; read outcome before comparing sessions."`
	PlaybackPlan    *PlaybackPlan              `json:"playback_plan,omitempty"`
	Terminal        *playback.TerminalV3       `json:"terminal,omitempty"`
}

type PlaybackRequestHeaders struct {
	SiloDeviceID string `header:"X-Silo-Device-Id" doc:"The client's stable device identifier; a successful start records it in the profile's device registry (first 128 characters)" example:"iphone-1"`

	UserAgent       string `header:"User-Agent"`
	DeviceID        string `header:"X-Device-ID"`
	ClientName      string `header:"X-Client-Name" doc:"App name; when non-blank, the X-Client-* headers supply the whole client identity and X-Silo-Client* is ignored"`
	ClientVersion   string `header:"X-Client-Version"`
	ClientBuild     string `header:"X-Client-Build"`
	ClientChannel   string `header:"X-Client-Channel"`
	ClientModel     string `header:"X-Client-Model"`
	ClientPlatform  string `header:"X-Client-Platform"`
	ClientOSVersion string `header:"X-Client-OS-Version"`
	SiloClient      string `header:"X-Silo-Client" doc:"App name the first-party clients send on every request; when non-blank and X-Client-Name is absent or blank, the X-Silo-Client* headers supply the client identity" example:"Silo Android TV"`
	SiloVersion     string `header:"X-Silo-Client-Version" doc:"Marketing version paired with X-Silo-Client" example:"1.0.0"`
	SiloBuild       string `header:"X-Silo-Client-Build" doc:"Opaque build identifier paired with X-Silo-Client" example:"5"`
	SiloChannel     string `header:"X-Silo-Client-Channel" doc:"Opaque distribution channel paired with X-Silo-Client" example:"release"`
}

// clientInfo resolves the caller's app identity from one header set, never a
// mix of both. X-Client-Name is the declared v2 header, so a caller that sends
// it keeps its X-Client-* values; the first-party apps and the web player send
// only X-Silo-Client*, the app identity headers the v1 bridge reads. Values are
// clamped here, where the request is read, like the bridge does.
func (h PlaybackRequestHeaders) clientInfo() playback.ClientInfo {
	info := playback.ClientInfo{Name: h.ClientName, Version: h.ClientVersion, Build: h.ClientBuild, Channel: h.ClientChannel}
	if strings.TrimSpace(h.ClientName) == "" && strings.TrimSpace(h.SiloClient) != "" {
		info = playback.ClientInfo{Name: h.SiloClient, Version: h.SiloVersion, Build: h.SiloBuild, Channel: h.SiloChannel}
	}
	return info.Normalized()
}

// PlaybackDeviceHeaders declare the client's device on a playback start. A
// successful start records it in the profile's device registry, as a settings
// read does; they do not change the playback device X-Device-ID names.
// Unlike the settings operations they carry no length limits: an over-long
// value is clamped when recorded, and must never refuse playback.
type PlaybackDeviceHeaders struct {
	SiloDeviceName     string `header:"X-Silo-Device-Name" doc:"Optional display name recorded on the device registry (first 120 characters)" example:"Living room"`
	SiloDevicePlatform string `header:"X-Silo-Device-Platform" doc:"Optional platform recorded on the device registry (first 40 characters)" example:"iOS"`
}

type PlaybackStartInput struct {
	PlaybackRequestHeaders
	PlaybackDeviceHeaders
	Body PlaybackStartBody
}
type PlaybackCapabilitiesOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         PlaybackCapabilities
}
type PlaybackStartOutput struct {
	Body PlaybackDecision
}
type PlaybackProgressBody struct {
	InstallationID ID      `json:"installation_id" minLength:"1"`
	Sequence       int64   `json:"sequence" minimum:"1"`
	Position       float64 `json:"position" minimum:"0"`
	IsPaused       bool    `json:"is_paused"`
}
type PlaybackStopBody struct {
	InstallationID ID       `json:"installation_id" minLength:"1"`
	StopID         ID       `json:"stop_id" minLength:"1"`
	Sequence       int64    `json:"sequence,omitempty" minimum:"1"`
	Position       *float64 `json:"position,omitempty" nullable:"false" minimum:"0"`
	IsPaused       bool     `json:"is_paused,omitempty"`
}
type PlaybackProgressInput struct {
	PlaybackRequestHeaders
	SessionID ID `path:"session_id" minLength:"1"`
	Body      PlaybackProgressBody
}
type PlaybackStopInput struct {
	PlaybackRequestHeaders
	SessionID ID `path:"session_id" minLength:"1"`
	Body      PlaybackStopBody
}
type PlaybackAccepted struct {
	Sequence int64   `json:"sequence"`
	Position float64 `json:"position"`
	IsPaused bool    `json:"is_paused"`
}

// PlaybackMutation is the receipt for a progress or stop mutation. Outcome is
// applied, stale_sample or replayed for progress; stopped or replayed for
// stop. Accepted is the latest committed sample when one exists.
type PlaybackMutation struct {
	Outcome   string            `json:"outcome"`
	Accepted  *PlaybackAccepted `json:"accepted,omitempty"`
	StopID    ID                `json:"stop_id,omitempty"`
	HistoryID ID                `json:"history_id,omitempty"`
}
type PlaybackMutationOutput struct {
	Body PlaybackMutation
}

// PlaybackReplanBody is the v3 replan request: failure recovery, seek
// re-anchor, and track, quality or output changes for a live session.
type PlaybackReplanBody struct {
	InstallationID          ID                                 `json:"installation_id" minLength:"1"`
	ProtocolVersion         int                                `json:"protocol_version"`
	ClientFeatures          []string                           `json:"client_features,omitempty"`
	Operation               playback.ReplanOperationV3         `json:"operation,omitempty" enum:"failure_recovery,seek_reanchor,seek_failure_recovery,track_change,quality_change,output_change"`
	PlaybackAttemptID       string                             `json:"playback_attempt_id" minLength:"8" maxLength:"128"`
	ReplanRequestID         string                             `json:"replan_request_id" minLength:"8" maxLength:"128" doc:"Client-minted identity of this replan; a retry with the same body replays the durable decision"`
	FailedPlanID            string                             `json:"failed_plan_id" minLength:"8" maxLength:"128"`
	PlanAttemptID           string                             `json:"plan_attempt_id" minLength:"8" maxLength:"128"`
	PlanAttemptKey          string                             `json:"plan_attempt_key" minLength:"8" maxLength:"128"`
	AttemptedPlanKeys       []string                           `json:"attempted_plan_keys" maxItems:"16"`
	LocalMutations          []string                           `json:"local_mutations,omitempty" maxItems:"8"`
	AttemptCount            int                                `json:"attempt_count" minimum:"1" maximum:"8"`
	QualityPreference       string                             `json:"quality_preference" doc:"auto (the default), a resolution such as 1080p, or a rung label from available_qualities. auto plays the source unless the device cannot, a measured bandwidth_estimate_kbps cannot carry it, or it is above bandwidth_cap_kbps. original is a deprecated alias of auto."`
	PositionSeconds         float64                            `json:"position_seconds" minimum:"0"`
	Metered                 bool                               `json:"metered,omitempty" doc:"Deprecated; ignored. A client on a metered link sends its cellular quality as quality_preference and bandwidth_cap_kbps instead." deprecated:"true"`
	BandwidthEstimateKbps   *int                               `json:"bandwidth_estimate_kbps,omitempty" nullable:"false" doc:"Measured throughput to this server, such as a bandwidth probe result. auto sends a source whose bitrate fits 80% of it as-is and lowers only one that does not. Omit it rather than send a guess."`
	BandwidthEstimateSource string                             `json:"bandwidth_estimate_source,omitempty" enum:"probe,observed_rebuffer"`
	ObservedThroughputKbps  *int                               `json:"observed_throughput_kbps,omitempty" nullable:"false" minimum:"100" maximum:"1000000" doc:"What the plan that kept buffering received, measured as plan_summary throughput_kbps. Only with bandwidth_estimate_source observed_rebuffer; the server plans with, and learns, the lower of it and bandwidth_estimate_kbps."`
	LearnedLimit            string                             `json:"learned_limit,omitempty" enum:"ignore,clear"`
	BandwidthCapKbps        *int                               `json:"bandwidth_cap_kbps,omitempty" nullable:"false"`
	MediaTransport          string                             `json:"media_transport,omitempty" enum:"regular,direct" doc:"The transport the client asks the media to use. direct asks for the direct path to this server; send it only when the local route is not active, the device is enrolled and the engine is up. Omitted means regular."`
	SelectedTracks          playback.SelectedTracksV3          `json:"selected_tracks"`
	Failure                 playback.FailureV3                 `json:"failure,omitzero"`
	Capabilities            playback.ClientCodecCapabilitiesV3 `json:"client_capabilities"`
	ClientPlaybackContext   playback.ClientPlaybackContextV3   `json:"client_playback_context"`
}
type PlaybackReplanInput struct {
	PlaybackRequestHeaders
	SessionID ID `path:"session_id" minLength:"1"`
	Body      PlaybackReplanBody
}
type PlaybackReplanOutput struct {
	Body PlaybackDecision
}

// PlaybackRouteEventBody is the v3 diagnostic route event plus a client-minted
// event identity. Diagnostics never control playback and a 429 means drop.
type PlaybackRouteEventBody struct {
	InstallationID        ID                `json:"installation_id" minLength:"1"`
	EventID               ID                `json:"event_id" minLength:"1" doc:"Client-minted UUID; a retry with the same id after a lost 202 is recorded once"`
	ProtocolVersion       int               `json:"protocol_version"`
	PlaybackAttemptID     string            `json:"playback_attempt_id" minLength:"8" maxLength:"128"`
	SessionID             string            `json:"session_id,omitempty" maxLength:"128"`
	PlanID                string            `json:"plan_id,omitempty" maxLength:"128"`
	PlanAttemptID         string            `json:"plan_attempt_id,omitempty" maxLength:"128"`
	PlanAttemptKey        string            `json:"plan_attempt_key,omitempty" maxLength:"128"`
	Event                 string            `json:"event" enum:"plan_selected,plan_invalidated,plan_failed,first_frame,terminal,stopped,runtime_correction_applied,runtime_correction_succeeded,runtime_correction_failed,seek_reanchor_requested,seek_reanchored,plan_summary"`
	FailureClassification string            `json:"failure_classification,omitempty" maxLength:"64"`
	FallbackReason        string            `json:"fallback_reason,omitempty" maxLength:"64"`
	AppliedQuirkIDs       []string          `json:"applied_quirk_ids,omitempty" maxItems:"16"`
	QuirkRegistryRevision string            `json:"quirk_registry_revision,omitempty" maxLength:"128"`
	OutputContextID       string            `json:"output_context_id,omitempty" maxLength:"128"`
	Diagnostics           map[string]string `json:"diagnostics" maxProperties:"32"`
}
type PlaybackRouteEventInput struct {
	PlaybackRequestHeaders
	Body PlaybackRouteEventBody
}

// PlaybackRouteEventReceipt acknowledges that the identified event was queued
// for recording. It is not proof of a durable write; a lost reply may be
// retried with the same event_id and is recorded once.
type PlaybackRouteEventReceipt struct {
	EventID ID     `json:"event_id"`
	Outcome string `json:"outcome" enum:"accepted"`
}
type PlaybackRouteEventOutput struct {
	Status int
	Body   PlaybackRouteEventReceipt
}

func registerPlayback(reg *Registry) {
	registerRemotePlayback(reg)
	summaries := map[string]string{
		opGetPlaybackCapabilities:  "Discover the playback installation, protocol versions, features and deliveries this server offers the viewer.",
		opStartPlayback:            "Start a playback attempt and receive the protocol-v3 decision. Replaying the same attempt id with the same request returns the stored decision.",
		opUpdatePlaybackProgress:   "Report a sequenced progress sample. A lower sequence is stale; an equal sequence with a different payload conflicts.",
		opStopPlayback:             "Stop the session with a client-minted stop id and an optional final sample. Every later stop for the session replays the stored receipt.",
		opReplanPlayback:           "Replan the session after a route failure, a seek, or a track, quality or output change. The reply is a whole replacement plan.",
		opReportPlaybackRouteEvent: "Record one playback route diagnostic for an attempt this profile owns. Never retried automatically; a 429 means drop the event.",
	}
	op := func(method, path, id string) Operation {
		operation := Operation{Operation: humaOp(method, Prefix+"/playback"+path, id, "playback", summaries[id]), Class: ClassProfileScoped, ServiceBacked: true}
		if method != http.MethodGet {
			operation.RetrySafety = RetrySafetyDomainIdentity
			operation.Errors = []int{http.StatusConflict, http.StatusUnprocessableEntity, http.StatusServiceUnavailable}
		}
		switch id {
		case opStartPlayback:
			operation.DefaultStatus = http.StatusCreated
		case opReplanPlayback:
			operation.Errors = append(operation.Errors, http.StatusNotFound)
		case opReportPlaybackRouteEvent:
			operation.RetrySafety = RetrySafetyNonRetryable
			operation.DefaultStatus = http.StatusAccepted
			operation.Errors = []int{http.StatusForbidden, http.StatusUnprocessableEntity, http.StatusTooManyRequests, http.StatusServiceUnavailable}
		}
		return operation
	}
	Register(reg, withOrigins(op(http.MethodGet, "/capabilities", opGetPlaybackCapabilities), grantedCapability), func(ctx context.Context, _ *CapabilityInput) (*PlaybackCapabilitiesOutput, error) {
		userID, profileID, p := viewerIdentity(ctx)
		if p != nil {
			return nil, p
		}
		if reg.deps.Playback == nil {
			return &PlaybackCapabilitiesOutput{CacheControl: playbackCacheControl, Body: PlaybackCapabilities{Capability: Capability{State: StateNotConfigured}, ProtocolVersions: []int{}, Features: []string{}, Deliveries: []playback.DeliveryV3{}}}, nil
		}
		view, err := reg.deps.Playback.PlaybackCapabilities(ctx, userID, profileID)
		if err != nil {
			return nil, playbackProblem(err)
		}
		body := PlaybackCapabilities{InstallationID: ID(view.InstallationID), Capability: Capability{State: view.State, Allowed: new(view.Allowed)}, ProtocolVersions: append([]int{}, view.ProtocolVersions...), Features: append([]string{}, view.Features...), Deliveries: append([]playback.DeliveryV3{}, view.Deliveries...)}
		if view.Allowed && reg.deps.PlaybackRemote != nil {
			if _, p := reg.remoteViewer(ctx); p == nil {
				body.Features = append(body.Features, "remote_devices_v1", "remote_sample_time_v1", "playback_move_v1", "playback_group_v1", "playback_launch_v1")
			}
		}
		if playback.HasFeatureV3(view.Features, playback.FeatureConnectionSpeedV1) {
			if r := requestFrom(ctx); r != nil {
				body.BandwidthProbeURL = reg.bandwidthProbeBaseURL(r) + Prefix + "/playback/bandwidth-probe?media_path=true"
			}
			body.BandwidthProbeAutomatic = new(view.BandwidthProbeAutomatic)
			body.BandwidthProbeMaxAgeSeconds = new(view.BandwidthProbeMaxAgeSeconds)
			if view.BandwidthProbeTargetKbps > 0 {
				body.BandwidthProbeTargetKbps = new(view.BandwidthProbeTargetKbps)
			}
		}
		return &PlaybackCapabilitiesOutput{CacheControl: playbackCacheControl, Body: body}, nil
	})
	Register(reg, withOrigins(op(http.MethodPost, "/start", opStartPlayback), grantedPlayback), func(ctx context.Context, in *PlaybackStartInput) (*PlaybackStartOutput, error) {
		if in.Body.BandwidthEstimateSource != "" && in.Body.BandwidthEstimateKbps == nil {
			return nil, NewProblem(TypeMalformedRequest, "bandwidth_estimate_source requires bandwidth_estimate_kbps")
		}
		caller, p := reg.playbackCaller(ctx, in.PlaybackRequestHeaders, in.Body.InstallationID)
		if p != nil {
			return nil, p
		}
		fileID, p := in.Body.FileID.positive("body.file_id")
		if p != nil {
			return nil, p
		}
		if string(in.Body.ProfileID) != caller.ProfileID {
			return nil, validationProblem("body.profile_id", "invalid", "Profile must match the authenticated viewer.")
		}
		request := in.Body.domain(fileID)
		if grantedAppSession(claimsFrom(ctx)) {
			request.ClientPlaybackContext = withDeclaredVersionsOnly(request.ClientPlaybackContext)
		}
		if p := validatePlaybackStart(request); p != nil {
			return nil, p
		}
		caller.DeclaredDevice = handlers.NewDeviceMetadata(in.SiloDeviceID, in.SiloDeviceName, in.SiloDevicePlatform)
		response, err := reg.deps.Playback.StartPlaybackV2(ctx, caller, request)
		if err != nil {
			return nil, playbackProblem(err)
		}
		return &PlaybackStartOutput{Body: playbackDecision(response)}, nil
	})
	Register(reg, withOrigins(op(http.MethodPost, "/{session_id}/progress", opUpdatePlaybackProgress), grantedOwnStream), func(ctx context.Context, in *PlaybackProgressInput) (*PlaybackMutationOutput, error) {
		caller, p := reg.playbackCaller(ctx, in.PlaybackRequestHeaders, in.Body.InstallationID)
		if p != nil {
			return nil, p
		}
		view, err := reg.deps.Playback.ApplyProgressV2(ctx, caller, string(in.SessionID), handlers.PlaybackProgressCommand{Sequence: in.Body.Sequence, Position: in.Body.Position, IsPaused: in.Body.IsPaused})
		return playbackMutation(ctx, in.SessionID, view, err)
	})
	registerPlaybackReplan(reg, op)
	registerPlaybackRouteEvents(reg, op)
	Register(reg, withOrigins(op(http.MethodDelete, "/{session_id}", opStopPlayback), grantedOwnStream), func(ctx context.Context, in *PlaybackStopInput) (*PlaybackMutationOutput, error) {
		caller, p := reg.playbackCaller(ctx, in.PlaybackRequestHeaders, in.Body.InstallationID)
		if p != nil {
			return nil, p
		}
		command, p := in.Body.command()
		if p != nil {
			return nil, p
		}
		view, err := reg.deps.Playback.StopPlaybackV2(ctx, caller, string(in.SessionID), command)
		return playbackMutation(ctx, in.SessionID, view, err)
	})
}

// validatePlaybackStart runs the application's own validation on a copy, since
// it also normalizes the request.
func validatePlaybackStart(request playback.StartRequestV3) *Problem {
	data, err := json.Marshal(request)
	if err != nil {
		return validationProblem("body", "invalid", "Invalid playback request.")
	}
	var copied playback.StartRequestV3
	if err := json.Unmarshal(data, &copied); err != nil {
		return validationProblem("body", "invalid", "Invalid playback request.")
	}
	if _, err := copied.NormalizeAndValidate(); err != nil {
		return validationProblem("body", "invalid", err.Error())
	}
	return nil
}
func registerPlaybackReplan(reg *Registry, op func(method, path, id string) Operation) {
	Register(reg, withOrigins(op(http.MethodPost, "/{session_id}/replan", opReplanPlayback), grantedOwnStream), func(ctx context.Context, in *PlaybackReplanInput) (*PlaybackReplanOutput, error) {
		caller, p := reg.playbackCaller(ctx, in.PlaybackRequestHeaders, in.Body.InstallationID)
		if p != nil {
			return nil, p
		}
		command, p := in.Body.command()
		if p != nil {
			return nil, p
		}
		response, err := reg.deps.Playback.ReplanPlaybackV2(ctx, caller, string(in.SessionID), command)
		if err != nil {
			return nil, playbackProblem(err)
		}
		notePlaybackSession(ctx, in.SessionID)
		return &PlaybackReplanOutput{Body: playbackDecision(response)}, nil
	})
}
func (in PlaybackReplanBody) command() (handlers.PlaybackReplanCommand, *Problem) {
	if in.BandwidthEstimateSource != "" && in.BandwidthEstimateKbps == nil {
		return handlers.PlaybackReplanCommand{}, NewProblem(TypeMalformedRequest, "bandwidth_estimate_source requires bandwidth_estimate_kbps")
	}
	request := in.domain()
	if err := request.Validate(); err != nil {
		return handlers.PlaybackReplanCommand{}, validationProblem("body", "invalid", err.Error())
	}
	// The digest fingerprints the exact accepted body, not the raw bytes,
	// so header-only differences never masquerade as a reused request id.
	canonical, err := json.Marshal(request)
	if err != nil {
		return handlers.PlaybackReplanCommand{}, validationProblem("body", "invalid", "Invalid replan request.")
	}
	return handlers.PlaybackReplanCommand{Request: request, Digest: handlers.ReplanDigestV3(canonical)}, nil
}
func (in PlaybackReplanBody) domain() playback.ReplanRequestV3 {
	return playback.ReplanRequestV3{ProtocolVersion: in.ProtocolVersion, ClientFeatures: in.ClientFeatures, Operation: in.Operation, PlaybackAttemptID: in.PlaybackAttemptID, ReplanRequestID: in.ReplanRequestID, FailedPlanID: in.FailedPlanID, PlanAttemptID: in.PlanAttemptID, PlanAttemptKey: in.PlanAttemptKey, AttemptedPlanKeys: in.AttemptedPlanKeys, LocalMutations: in.LocalMutations, AttemptCount: in.AttemptCount, QualityPreference: in.QualityPreference, PositionSeconds: in.PositionSeconds, Metered: in.Metered, BandwidthEstimateKbps: in.BandwidthEstimateKbps, BandwidthEstimateSource: in.BandwidthEstimateSource, ObservedThroughputKbps: in.ObservedThroughputKbps, LearnedLimit: in.LearnedLimit, BandwidthCapKbps: in.BandwidthCapKbps, MediaTransport: in.MediaTransport, SelectedTracks: in.SelectedTracks, Failure: in.Failure, Capabilities: in.Capabilities, ClientPlaybackContext: in.ClientPlaybackContext}
}
func registerPlaybackRouteEvents(reg *Registry, op func(method, path, id string) Operation) {
	Register(reg, withOrigins(op(http.MethodPost, "/route-events", opReportPlaybackRouteEvent), grantedOwnRouteEvent), func(ctx context.Context, in *PlaybackRouteEventInput) (*PlaybackRouteEventOutput, error) {
		caller, p := reg.playbackCaller(ctx, in.PlaybackRequestHeaders, in.Body.InstallationID)
		if p != nil {
			return nil, p
		}
		command, p := in.Body.command()
		if p != nil {
			return nil, p
		}
		if err := reg.deps.Playback.ReportRouteEventV2(ctx, caller, command); err != nil {
			return nil, playbackProblem(err)
		}
		return &PlaybackRouteEventOutput{Status: http.StatusAccepted, Body: PlaybackRouteEventReceipt{EventID: in.Body.EventID, Outcome: adminHistoryAccepted}}, nil
	})
}
func (in PlaybackRouteEventBody) command() (handlers.PlaybackRouteEventCommand, *Problem) {
	if !playbackUUID(string(in.EventID)) {
		return handlers.PlaybackRouteEventCommand{}, validationProblem("body.event_id", "invalid", "Expected a canonical UUID.")
	}
	return handlers.PlaybackRouteEventCommand{EventID: string(in.EventID), Event: playback.RouteEventV3{ProtocolVersion: in.ProtocolVersion, PlaybackAttemptID: in.PlaybackAttemptID, SessionID: in.SessionID, PlanID: in.PlanID, PlanAttemptID: in.PlanAttemptID, PlanAttemptKey: in.PlanAttemptKey, Event: in.Event, FailureClassification: in.FailureClassification, FallbackReason: in.FallbackReason, AppliedQuirkIDs: in.AppliedQuirkIDs, QuirkRegistryRevision: in.QuirkRegistryRevision, OutputContextID: in.OutputContextID, Diagnostics: in.Diagnostics}}, nil
}
func (in PlaybackStopBody) command() (handlers.PlaybackStopCommand, *Problem) {
	if !playbackUUID(string(in.StopID)) {
		return handlers.PlaybackStopCommand{}, validationProblem("body.stop_id", "invalid", "Expected a canonical UUID.")
	}
	if (in.Sequence == 0) != (in.Position == nil) {
		return handlers.PlaybackStopCommand{}, validationProblem("body", "invalid", "A final sample requires sequence and position together.")
	}
	return handlers.PlaybackStopCommand{StopID: string(in.StopID), Sequence: in.Sequence, Position: in.Position, IsPaused: in.IsPaused}, nil
}
func playbackUUID(raw string) bool {
	id, err := uuid.Parse(raw)
	return err == nil && id != uuid.Nil && id.String() == raw
}
func (reg *Registry) playbackCaller(ctx context.Context, headers PlaybackRequestHeaders, installation ID) (handlers.PlaybackCaller, *Problem) {
	if reg.deps.Playback == nil {
		return handlers.PlaybackCaller{}, NewProblem(TypeCapabilityNotConfigured, "Playback is not configured.")
	}
	userID, profileID, p := viewerIdentity(ctx)
	if p != nil {
		return handlers.PlaybackCaller{}, p
	}
	caller, p := playbackClient(ctx, headers, installation)
	if p != nil {
		return handlers.PlaybackCaller{}, p
	}
	caller.UserID, caller.ProfileID = userID, profileID
	caller.LoginSessionID, caller.MayReachOtherDevices = reg.otherDevicesRule(ctx)
	return caller, nil
}

// playbackClient is the caller's client and network facts, without an identity.
func playbackClient(ctx context.Context, headers PlaybackRequestHeaders, installation ID) (handlers.PlaybackCaller, *Problem) {
	if !playbackUUID(string(installation)) {
		return handlers.PlaybackCaller{}, validationProblem("body.installation_id", "invalid", "Expected the installation identifier from capabilities.")
	}
	client := headers.clientInfo()
	return handlers.PlaybackCaller{InstallationID: string(installation), DeviceID: headers.DeviceID, ConnectionDeviceID: headers.SiloDeviceID, UserAgent: headers.UserAgent, ClientName: client.Name, ClientVersion: client.Version, ClientBuild: client.Build, ClientChannel: client.Channel, DeviceName: headers.ClientModel, Platform: headers.ClientPlatform, RemoteAddr: clientip.FromContext(ctx)}, nil
}

// playbackProblem maps a service error onto the shared problem catalog: the
// v1 400/426 bodies are v2 validation problems, a code the catalog names at
// the same status keeps that type, and anything else takes the status default.
func playbackProblem(err error) *Problem {
	operation, ok := errors.AsType[*handlers.PlaybackOperationError](err)
	if !ok {
		return NewProblem(TypeDependencyUnavailable, "Playback is temporarily unavailable.")
	}
	kind := playbackProblemType(operation.Status, operation.Code)
	problem := NewProblem(kind, operation.Message)
	if operation.Reason != "" && (kind == TypePlaybackSessionEnded || kind == TypeWatchPartyGuestEnded) {
		problem = problem.WithReason(operation.Reason)
	}
	if operation.RetryAfter > 0 {
		problem = problem.WithRetryAfter(operation.RetryAfter)
	}
	return problem
}
func playbackProblemType(status int, code string) ProblemType {
	if status == http.StatusBadRequest || status == http.StatusUpgradeRequired {
		status = http.StatusUnprocessableEntity
	}
	kind := TypeForStatus(status)
	if code == "playback_attempt_reused" {
		kind = TypeIdempotencyConflict
	}
	for _, candidate := range Catalog() {
		if candidate.ID == code && candidate.Status == status {
			return candidate
		}
	}
	return kind
}
func playbackMutation(ctx context.Context, sessionID ID, view handlers.PlaybackMutationView, err error) (*PlaybackMutationOutput, error) {
	if err != nil {
		return nil, playbackProblem(err)
	}
	notePlaybackSession(ctx, sessionID)
	body := PlaybackMutation{Outcome: view.Outcome, StopID: ID(view.StopID), HistoryID: ID(view.HistoryID)}
	if view.Accepted != nil {
		body.Accepted = &PlaybackAccepted{Sequence: view.Accepted.Sequence, Position: view.Accepted.Position, IsPaused: view.Accepted.IsPaused}
	}
	return &PlaybackMutationOutput{Body: body}, nil
}
func (in PlaybackStartBody) domain(fileID int) playback.StartRequestV3 {
	request := in.PlaybackStartOptions.domain()
	request.FileID, request.ProfileID = fileID, string(in.ProfileID)
	request.WatchPartyPreparation = (*playback.WatchPartyPreparationV3)(in.WatchPartyPreparation)
	return request
}
func (in PlaybackStartOptions) domain() playback.StartRequestV3 {
	return playback.StartRequestV3{ProtocolVersion: in.ProtocolVersion, ClientFeatures: in.ClientFeatures, PlaybackAttemptID: in.PlaybackAttemptID, QualityPreference: in.QualityPreference, AllowAlternateVersions: in.AllowAlternateVersions, SubtitleFidelityPreference: in.SubtitleFidelityPreference, StartPosition: in.StartPosition, ProgressPersistence: in.ProgressPersistence, Origin: in.Origin, AudioTrackID: in.AudioTrackID, AudioTrackIndex: in.AudioTrackIndex, SubtitleTrackID: in.SubtitleTrackID, SubtitleTrackIndex: in.SubtitleTrackIndex, Metered: in.Metered, BandwidthEstimateKbps: in.BandwidthEstimateKbps, BandwidthEstimateSource: in.BandwidthEstimateSource, ObservedThroughputKbps: in.ObservedThroughputKbps, LearnedLimit: in.LearnedLimit, BandwidthCapKbps: in.BandwidthCapKbps, MediaTransport: in.MediaTransport, Capabilities: in.Capabilities, ClientPlaybackContext: in.ClientPlaybackContext}
}
func playbackDecision(in playback.DecisionResponseV3) PlaybackDecision {
	out := PlaybackDecision{ProtocolVersion: in.ProtocolVersion, ServerFeatures: in.ServerFeatures, Outcome: in.Outcome, SessionID: in.SessionID, Terminal: in.Terminal}
	if in.PlaybackPlan != nil {
		p := in.PlaybackPlan
		stream := p.Stream
		stream.URL = playbackV2MediaURL(stream.URL)
		out.PlaybackPlan = &PlaybackPlan{ProtocolVersion: p.ProtocolVersion, PlanID: p.PlanID, PlanAttemptKey: p.PlanAttemptKey, SessionID: p.SessionID, ExpiresAt: p.ExpiresAt, Delivery: p.Delivery, Stream: stream, Timeline: p.Timeline, SelectedTracks: p.SelectedTracks, EffectiveRecipe: p.EffectiveRecipe, BandwidthLimit: playbackBandwidthLimit(p.BandwidthLimit), Claims: p.Claims, Subtitle: playbackV2Subtitle(p.Subtitle), Transformations: p.Transformations, AppliedQuirks: p.AppliedQuirks, RuntimeCorrections: p.RuntimeCorrections, AvailableQualities: playbackQualities(p.AvailableQualities), DegradationWarnings: p.DegradationWarnings, DecisionReason: p.DecisionReason, RequestedMediaFileID: ID(strconv.Itoa(p.RequestedMediaFileID)), EffectiveMediaFileID: ID(strconv.Itoa(p.EffectiveMediaFileID)), Source: playbackSource(p.Source), SubtitleFidelityPolicy: p.SubtitleFidelityPolicy, ActiveQuality: p.ActiveQuality, MediaTransport: playbackMediaTransport(p.MediaTransport)}
	}
	return out
}

// playbackMediaTransport is the transport a plan publishes: a plan that
// carries none is regular.
func playbackMediaTransport(transport string) string {
	if transport == "" {
		return playback.MediaTransportRegularV3
	}
	return transport
}

// playbackQualities drops the source entry from the v2 menu: auto already
// plays the source whenever the device can, so a separate Original choice
// only duplicated it. The shared plan keeps the entry because v1 serializes
// that plan and is frozen.
func playbackQualities(in []playback.AvailableQualityV3) []playback.AvailableQualityV3 {
	return slices.DeleteFunc(slices.Clone(in), func(quality playback.AvailableQualityV3) bool {
		return quality.Label == playback.QualityOriginalV3
	})
}
func playbackSource(in playback.SourceDescriptorV3) PlaybackSource {
	return PlaybackSource{MediaFileID: ID(strconv.Itoa(in.MediaFileID)), DurationSeconds: in.DurationSeconds, Container: in.Container, VideoCodec: in.VideoCodec, VideoProfile: in.VideoProfile, VideoLevel: in.VideoLevel, BitDepth: in.BitDepth, ColorRange: in.ColorRange, Width: in.Width, Height: in.Height, FrameRate: in.FrameRate, BitrateKbps: in.BitrateKbps, DynamicRange: in.DynamicRange, HDR10Plus: in.HDR10Plus, DVProfile: in.DVProfile, DVLevel: in.DVLevel, DVBLCompatID: in.DVBLCompatID, DVBaseLayerProven: in.DVBaseLayerProven, DVEnhancementLayer: in.DVEnhancementLayer, AudioCodec: in.AudioCodec, AudioChannels: in.AudioChannels, AudioLayout: in.AudioLayout, VideoCopyUnsafe: in.VideoCopyUnsafe}
}

// playbackV2MediaURL projects an API-local v1 media, sidecar or font URL into
// the v2 namespace without touching its signed query. Any other URL (absolute,
// or proxy) is returned unchanged. Domain session-relative routes are API-local.
func playbackV2MediaURL(raw string) string {
	if strings.HasPrefix(raw, "/stream/") || strings.HasPrefix(raw, "/playback/transcode/") {
		return Prefix + raw
	}
	if strings.HasPrefix(raw, "/api/v1/stream/") || strings.HasPrefix(raw, "/api/v1/playback/transcode/") {
		return Prefix + strings.TrimPrefix(raw, "/api/v1")
	}
	return raw
}

// playbackV2Subtitle copies the subtitle decision so the v2 projection never
// mutates the persisted decision, then projects every sidecar and font URL.
func playbackV2Subtitle(in playback.SubtitleDecisionV3) playback.SubtitleDecisionV3 {
	out := in
	// The v2 contract requires an array, including when the source is empty.
	out.Inventory = append([]playback.SubtitleInventoryItemV3{}, in.Inventory...)
	for i := range out.Inventory {
		out.Inventory[i].URL = playbackV2MediaURL(out.Inventory[i].URL)
		out.Inventory[i].FontBundleURL = playbackV2MediaURL(out.Inventory[i].FontBundleURL)
	}
	if in.Artifact != nil {
		artifact := *in.Artifact
		artifact.URL = playbackV2MediaURL(artifact.URL)
		out.Artifact = &artifact
	}
	return out
}

func playbackBandwidthLimit(limit *playback.BandwidthLimitV3) *PlaybackBandwidthLimit {
	if limit == nil {
		return nil
	}
	return &PlaybackBandwidthLimit{Kbps: limit.Kbps, Source: limit.Source, ExpiresAt: limit.ExpiresAt}
}

// bandwidthProbeBaseURL is the origin the speed test URL names: the one the
// client reached, as a reverse proxy forwards it, since r.Host behind a
// TLS-terminating proxy is the internal host the proxy dialed. A client on
// the server's own network keeps the LAN address it used. A proxy that
// rewrites Host to a bare IP address leaves only the address it dialed, which
// a client elsewhere may not reach, unless it is a trusted proxy that names
// the client's host in a single X-Forwarded-Host (clientip.ForwardedHost); then
// the URL is on the configured public URL, when there is one. A network access
// provider's path keeps Host, which can be an overlay IP, so it always keeps
// the origin it reached.
func (reg *Registry) bandwidthProbeBaseURL(r *http.Request) string {
	_, err := netip.ParseAddr((&url.URL{Host: r.Host}).Hostname())
	hostRewritten := err == nil && clientip.ForwardedHost(r) == "" && clientip.HasForwardingHeaders(r.Header) &&
		netaccess.PathFromContext(r.Context()).IsDefault()
	if base := reg.publicBaseURL(); hostRewritten && base != "" {
		return base
	}
	return handlers.RequestBaseURL(r)
}

// withDeclaredVersionsOnly drops the body's app version and build when one
// does not look like a version (playback.LooksLikeClientVersion), and its app
// channel when it is not a known channel (playback.IsKnownClientChannel). The
// start falls back to them when the headers carry none, and the label beside
// a client name shows them, so for a session another app's key opened
// (recorded as playback.GrantedAppClientName) they could otherwise carry a
// client name into it. The origin gate does the same to the headers.
func withDeclaredVersionsOnly(c playback.ClientPlaybackContextV3) playback.ClientPlaybackContextV3 {
	for v, keeps := range map[*string]func(string) bool{&c.AppVersion: playback.LooksLikeClientVersion, &c.AppBuild: playback.LooksLikeClientVersion, &c.AppChannel: playback.IsKnownClientChannel} {
		if !keeps(strings.TrimSpace(*v)) {
			*v = ""
		}
	}
	return c
}
