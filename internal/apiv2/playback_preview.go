package apiv2

import (
	"context"
	"net/http"
	"strconv"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// PlaybackPreviewBody is the startPlayback body, so a client can preview the
// body it is about to start with. Fields that only a started session uses are
// accepted and ignored. Its fields match PlaybackStartBody one for one, which
// the conversion in domain checks at compile time.
type PlaybackPreviewBody struct {
	InstallationID             ID                                 `json:"installation_id" minLength:"1"`
	ProtocolVersion            int                                `json:"protocol_version"`
	ClientFeatures             []string                           `json:"client_features"`
	FileID                     ID                                 `json:"file_id"`
	ProfileID                  ID                                 `json:"profile_id"`
	PlaybackAttemptID          string                             `json:"playback_attempt_id,omitempty" doc:"Ignored: a preview has no attempt, and a start may reuse this id."`
	QualityPreference          string                             `json:"quality_preference" doc:"As on startPlayback."`
	AllowAlternateVersions     *bool                              `json:"allow_alternate_versions,omitempty" nullable:"false" doc:"As on startPlayback. False previews only the requested file."`
	SubtitleFidelityPreference playback.SubtitleFidelityV3        `json:"subtitle_fidelity_preference"`
	StartPosition              *float64                           `json:"start_position,omitempty" nullable:"false" doc:"As on startPlayback. Omitted means the saved resume point, which picks the part of a multipart item."`
	ProgressPersistence        playback.ProgressPersistenceV3     `json:"progress_persistence,omitempty" enum:"server,client" doc:"Validated as on startPlayback, then ignored: it applies to a started session."`
	AudioTrackID               string                             `json:"audio_track_id,omitempty"`
	AudioTrackIndex            *int                               `json:"audio_track_index,omitempty" nullable:"false"`
	SubtitleTrackID            string                             `json:"subtitle_track_id,omitempty"`
	SubtitleTrackIndex         *int                               `json:"subtitle_track_index,omitempty" nullable:"false"`
	Metered                    bool                               `json:"metered,omitempty" doc:"Deprecated; ignored, as on startPlayback." deprecated:"true"`
	BandwidthEstimateKbps      *int                               `json:"bandwidth_estimate_kbps,omitempty" nullable:"false" doc:"As on startPlayback."`
	BandwidthEstimateSource    string                             `json:"bandwidth_estimate_source,omitempty" enum:"probe,observed_rebuffer" doc:"As on startPlayback. A preview plans with an observed_rebuffer estimate and learns no limit from it."`
	ObservedThroughputKbps     *int                               `json:"observed_throughput_kbps,omitempty" nullable:"false" minimum:"100" maximum:"1000000" doc:"As on startPlayback."`
	LearnedLimit               string                             `json:"learned_limit,omitempty" enum:"ignore,clear" doc:"ignore previews without the connection's learned limit, and clear previews what a start that clears it would play. A preview never clears or records a limit."`
	BandwidthCapKbps           *int                               `json:"bandwidth_cap_kbps,omitempty" nullable:"false"`
	MediaTransport             string                             `json:"media_transport,omitempty" enum:"regular,direct"`
	Capabilities               playback.ClientCodecCapabilitiesV3 `json:"client_capabilities"`
	ClientPlaybackContext      playback.ClientPlaybackContextV3   `json:"client_playback_context"`
}

type PlaybackPreviewInput struct {
	PlaybackRequestHeaders
	Body PlaybackPreviewBody
}

// PlaybackPreview is the decision a start would make now, without the parts
// only a started session has: no session, plan id or URL.
type PlaybackPreview struct {
	Outcome              playback.DecisionOutcomeV3      `json:"outcome" doc:"playable, or adaptation_unavailable when a start would end in terminal."`
	RequestedMediaFileID ID                              `json:"requested_media_file_id"`
	EffectiveMediaFileID ID                              `json:"effective_media_file_id,omitempty" doc:"The version a start would play. Present when outcome is playable; it differs from requested_media_file_id when the server would play another version."`
	Delivery             playback.DeliveryV3             `json:"delivery,omitempty" doc:"How a start would deliver it. Present when outcome is playable."`
	DecisionReason       string                          `json:"decision_reason,omitempty"`
	ActiveQuality        string                          `json:"active_quality,omitempty" doc:"As on a playback plan."`
	SelectedTracks       *playback.SelectedTracksV3      `json:"selected_tracks,omitempty" doc:"The audio and subtitle tracks a start would play, in the effective version's track ids. The server picks the audio when the request names none. Present when outcome is playable."`
	Subtitle             *PlaybackPreviewSubtitle        `json:"subtitle,omitempty" doc:"How a start would show the selected subtitle. Present when outcome is playable."`
	EffectiveRecipe      *playback.EffectiveRecipeV3     `json:"effective_recipe,omitempty" doc:"What a start would send: the output's codecs, resolution, bitrate and audio channels, as on a playback plan. Present when outcome is playable."`
	Transformations      []playback.TransformationV3     `json:"transformations" doc:"The conversions a start would apply, as on a playback plan."`
	DegradationWarnings  []playback.DegradationWarningV3 `json:"degradation_warnings" doc:"As on a playback plan: what the start would change from the request, such as another version, a missing track, or a subtitle it cannot show."`
	Source               *PlaybackSource                 `json:"source,omitempty" doc:"The stored metadata of the version a start would play. Present when outcome is playable."`
	Terminal             *playback.TerminalV3            `json:"terminal,omitempty" doc:"Why a start would not play. Present when outcome is adaptation_unavailable."`
}

// PlaybackPreviewSubtitle is a plan's subtitle decision without its URLs,
// which exist only once a session does.
type PlaybackPreviewSubtitle struct {
	Mode    playback.SubtitleModeV3 `json:"mode" enum:"off,render,convert,burn_in" doc:"off when no subtitle would show; render when the client draws the track, which an HLS stream or a sidecar may carry as WebVTT; convert when the server converts it to a format the client draws; burn_in when the server draws it into the video, which transcodes the video."`
	TrackID string                  `json:"track_id,omitempty" doc:"The subtitle track a start would show. Absent when mode is off."`
}

type PlaybackPreviewOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         PlaybackPreview
}

func registerPlaybackPreview(reg *Registry, op func(method, path, id string) Operation) {
	Register(reg, op(http.MethodPost, "/preview", opPreviewPlayback), func(ctx context.Context, in *PlaybackPreviewInput) (*PlaybackPreviewOutput, error) {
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
		// Validate as a start would, with a stand-in for the attempt a preview
		// does not have.
		validationRequest := request
		validationRequest.PlaybackAttemptID = "preview-validation"
		if _, err := validationRequest.NormalizeAndValidate(); err != nil {
			return nil, validationProblem("body", "invalid", err.Error())
		}
		response, err := reg.deps.Playback.PreviewPlaybackV2(ctx, caller, request)
		if err != nil {
			return nil, playbackProblem(err)
		}
		return &PlaybackPreviewOutput{CacheControl: playbackCacheControl, Body: playbackPreview(fileID, response)}, nil
	})
}

func (in PlaybackPreviewBody) domain(fileID int) playback.StartRequestV3 {
	request := PlaybackStartBody(in).domain(fileID)
	request.PlaybackAttemptID = ""
	return request
}

func playbackPreview(requestedFileID int, in playback.DecisionResponseV3) PlaybackPreview {
	out := PlaybackPreview{Outcome: in.Outcome, RequestedMediaFileID: ID(strconv.Itoa(requestedFileID)), Transformations: []playback.TransformationV3{}, DegradationWarnings: []playback.DegradationWarningV3{}, Terminal: in.Terminal}
	if plan := in.PlaybackPlan; plan != nil && in.Terminal == nil {
		source := playbackSource(plan.Source)
		tracks := plan.SelectedTracks
		recipe := plan.EffectiveRecipe
		out.EffectiveMediaFileID = ID(strconv.Itoa(plan.EffectiveMediaFileID))
		out.Delivery = plan.Delivery
		out.DecisionReason = plan.DecisionReason
		out.ActiveQuality = plan.ActiveQuality
		out.SelectedTracks = &tracks
		out.Subtitle = &PlaybackPreviewSubtitle{Mode: plan.Subtitle.Mode, TrackID: plan.Subtitle.TrackID}
		out.EffectiveRecipe = &recipe
		out.Transformations = append(out.Transformations, plan.Transformations...)
		out.DegradationWarnings = append(out.DegradationWarnings, plan.DegradationWarnings...)
		out.Source = &source
	}
	return out
}

var _ PlaybackService = (*handlers.PlaybackHandler)(nil)
