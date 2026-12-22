package playback

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

// RecipeCard is the small, durable "recipe" needed to reconstruct a transcode
// session after the server forgets its in-memory state (e.g. a restart). It
// captures session identity, ownership, and the full set of encode parameters
// that affect output bytes — everything required to re-spawn an equivalent
// ffmpeg seeked to any requested segment.
//
// It deliberately omits non-serializable runtime fields (the ffmpeg process,
// context, channels, log sink). Those are re-wired on reconstruct from the
// live config and request.
type RecipeCard struct {
	// Read from the current attempt during recovery. This state can change
	// after the card is issued, so never freeze it into a token or recipe.
	PreparingParty       bool      `json:"-"`
	SessionID            string    `json:"session_id"`
	UserID               int       `json:"user_id"`
	ProfileID            string    `json:"profile_id"`
	MediaFileID          int       `json:"media_file_id"`
	TranscodeNodeURL     string    `json:"transcode_node_url,omitempty"`
	TranscodeTransportID string    `json:"transcode_transport_id,omitempty"`
	OriginalStartedAt    time.Time `json:"original_started_at,omitempty"`
	StreamLocation       string    `json:"stream_location,omitempty"`
	// Routing fields freeze the committed media-serving boundary so a token or
	// stored card cannot lose a proxy-only assignment when it reconstructs a
	// session on another process. Stable execution and egress identities bind
	// the artifact to the nodes whose capacity the planner reserved; internal
	// URLs stay out of the portable recipe.
	RoutingNetworkProvider *string `json:"routing_network_provider,omitempty"`
	RoutingWorkload        string  `json:"routing_workload,omitempty"`
	RoutingExecution       string  `json:"routing_execution,omitempty"`
	RoutingExecutionNodeID int     `json:"routing_execution_node_id,omitzero"`
	RoutingEgress          string  `json:"routing_egress,omitempty"`
	RoutingEgressNodeID    int     `json:"routing_egress_node_id,omitempty"`

	// MediaTransport and PathGeneration mirror Session's connection
	// attribution so a rebuilt session keeps it. Stored cards carry them;
	// stream-token claims never do.
	MediaTransport string `json:"media_transport,omitempty"`
	PathGeneration uint64 `json:"path_generation,omitempty"`
	// MoveGeneration is the monotonic compare-and-set generation of a remote
	// failover move (e.g. ABS HLS) so a slower mover cannot overwrite a newer
	// executor's recipe card in Redis.
	MoveGeneration int `json:"move_generation,omitempty"`

	// PlayMethod discriminates which serve path reconstructs this session
	// (direct / remux / transcode). Empty decodes as PlayTranscode for
	// back-compat with cards written before direct/remux were reconstructable.
	PlayMethod PlayMethod `json:"play_method,omitempty"`
	// TranscodeAudio mirrors Session.TranscodeAudio; used by the remux path to
	// re-spawn ffmpeg with the same audio handling on reconstruct, and by the
	// admin activity views to classify the reconstructed session (audio
	// re-encode vs repackage).
	TranscodeAudio bool        `json:"transcode_audio,omitempty"`
	RemuxDVMode    RemuxDVMode `json:"remux_dv_mode,omitempty"`
	// RemuxResumeLeadingPictureDrop restores the best-effort leading-picture
	// drop for a seeked progressive remux after a restart.
	RemuxResumeLeadingPictureDrop bool `json:"remux_resume_leading_picture_drop,omitempty"`

	// Client metadata mirrored from the session so admin views (client label,
	// Jellyfin pill) survive reconstruction. Carried only by stored cards —
	// deliberately NOT projected into stream-token claims, where client metadata
	// would bloat every stream URL.
	ClientName       string `json:"client_name,omitempty"`
	ClientVersion    string `json:"client_version,omitempty"`
	ClientBuild      string `json:"client_build,omitempty"`
	ClientChannel    string `json:"client_channel,omitempty"`
	ClientUserAgent  string `json:"client_user_agent,omitempty"`
	DeviceID         string `json:"device_id,omitempty"`
	DevicePlatform   string `json:"device_platform,omitempty"`
	IsJellyfinCompat bool   `json:"is_jellyfin_compat,omitempty"`
	// AdaptationReasons is the admin views' account of why the route adapts,
	// kept like the client metadata above and never projected into claims.
	AdaptationReasons []string `json:"adaptation_reasons,omitempty"`
	// Subtitle is the subtitle the committed plan delivers, kept for the
	// admin views like AdaptationReasons.
	Subtitle *SessionSubtitle `json:"subtitle,omitempty"`

	// Header-authenticated recovery. A session that negotiated
	// header_authenticated_media_v1 publishes no stream token, so the API keeps
	// its recipe server-side instead (see noderecipe.NewSessionRecipeStore).
	// These fields exist only on that stored copy and are never projected into
	// stream-token claims. PlanID binds the card to the v3 plan it was committed
	// under, so a card a later replan failed to overwrite cannot rebuild a
	// superseded transport. RequireMediaAuthorization carries the mode onto the
	// rebuilt session, whose UUID must stay a route identifier rather than a
	// bearer. RequestedMediaFileID and DisableProgressPersistence are the live
	// session's when the card is written, so the rebuilt session keeps them.
	PlanID                     string `json:"plan_id,omitempty"`
	RequireMediaAuthorization  bool   `json:"require_media_authorization,omitempty"`
	RequestedMediaFileID       int    `json:"requested_media_file_id,omitempty"`
	DisableProgressPersistence bool   `json:"disable_progress_persistence,omitempty"`

	// Encode parameters — mirror of the byte-affecting TranscodeOpts fields.
	// Direct cards leave them zero; remux cards use the audio targets when the
	// selected stream must be converted.
	InputPath    string `json:"input_path"`
	OutputSubdir string `json:"output_subdir,omitempty"`
	// DVProfile and AudioOnly are source facts the catalog owns and a remote
	// executor cannot look up for itself: the remux needs the Dolby Vision
	// profile to strip a dangling Profile 7 RPU, and the audio-only flag to keep
	// the content type the plan promised. They ride the card so a proxy serving
	// this session from a grant produces the same bytes the API would have.
	DVProfile                  int                    `json:"dv_profile,omitempty"`
	AudioOnly                  bool                   `json:"audio_only,omitempty"`
	CopyAudioCodec             string                 `json:"copy_audio_codec,omitempty"`
	SourceVideoCodec           string                 `json:"source_video_codec,omitempty"`
	SourceVideoProfile         string                 `json:"source_video_profile,omitempty"`
	SourceVideoBitDepth        int                    `json:"source_video_bit_depth,omitempty"`
	SourceVideoProgressive     bool                   `json:"source_video_progressive,omitempty"`
	SourceVideoWidth           int                    `json:"source_video_width,omitempty"`
	SourceVideoHeight          int                    `json:"source_video_height,omitempty"`
	SourceFrameRate            float64                `json:"source_frame_rate,omitempty"`
	TranscodePreset            string                 `json:"transcode_preset,omitempty"`
	SourceAudioChannels        int                    `json:"source_audio_channels,omitempty"`
	SoftwareVideoDecode        bool                   `json:"software_video_decode,omitempty"`
	ToneMapPolicy              tonemap.Policy         `json:"tone_map_policy,omitempty"`
	ToneMapMode                tonemap.Mode           `json:"tone_map_mode,omitempty"`
	ToneMapSourceKind          tonemap.SourceKind     `json:"tone_map_source_kind,omitempty"`
	ToneMapFilter              string                 `json:"tone_map_filter,omitempty"`
	ToneMapRecipeVersion       string                 `json:"tone_map_recipe_version,omitempty"`
	CopyFMP4RecipeVersion      string                 `json:"copy_fmp4_recipe_version,omitempty"`
	ToneMapPreflightRequired   bool                   `json:"tone_map_preflight_required,omitempty"`
	ToneMapSourceRevision      tonemap.SourceRevision `json:"tone_map_source_revision,omitzero"`
	ToneMapDVConfigPresent     bool                   `json:"tone_map_dv_config_present,omitempty"`
	ToneMapDVBLCompatIDPresent bool                   `json:"tone_map_dv_bl_compat_id_present,omitempty"`
	ToneMapDVBLPresent         bool                   `json:"tone_map_dv_bl_present,omitempty"`
	ToneMapDVRPUPresent        bool                   `json:"tone_map_dv_rpu_present,omitempty"`
	VideoBitstreamFilter       string                 `json:"video_bitstream_filter,omitempty"`
	VideoSampleEntry           string                 `json:"video_sample_entry,omitempty"`
	VideoRange                 string                 `json:"video_range,omitempty"`
	CopyVideoMPEGTS            bool                   `json:"copy_video_mpegts,omitempty"`
	KeyframePlaylist           bool                   `json:"keyframe_playlist,omitempty"`
	KeyframePlanned            bool                   `json:"keyframe_planned,omitempty"`
	KeyframePlanResume         bool                   `json:"keyframe_plan_resume,omitempty"`
	KeyframePlanTimeline       *float64               `json:"keyframe_plan_timeline,omitempty"`
	SeekSeconds                float64                `json:"seek_seconds"`
	StreamOriginSeconds        float64                `json:"stream_origin_seconds,omitempty"`
	CopySeekAnchorResolved     bool                   `json:"copy_seek_anchor_resolved,omitempty"`
	TargetResolution           string                 `json:"target_resolution,omitempty"`
	TargetCodecVideo           string                 `json:"target_codec_video,omitempty"`
	TargetCodecAudio           string                 `json:"target_codec_audio,omitempty"`
	TargetAudioChannels        int                    `json:"target_audio_channels,omitempty"`
	TargetAudioBitrateKbps     int                    `json:"target_audio_bitrate_kbps,omitempty"`
	SegmentDuration            int                    `json:"segment_duration"`
	StartSegmentNumber         int                    `json:"start_segment_number"`
	HWAccel                    string                 `json:"hw_accel,omitempty"`
	EncoderHWAccel             string                 `json:"encoder_hw_accel,omitempty"`
	HWDevice                   string                 `json:"hw_device,omitempty"`
	SubtitleTrackIndex         int                    `json:"subtitle_track_index"`
	SubtitleBurnIn             bool                   `json:"subtitle_burn_in,omitempty"`
	SubtitleCodec              string                 `json:"subtitle_codec,omitempty"`
	SubtitleRendition          bool                   `json:"subtitle_rendition,omitempty"`
	AudioTrackIndex            int                    `json:"audio_track_index"`
	RequireAudioTrack          bool                   `json:"require_audio_track,omitempty"`
	TargetBitrateKbps          int                    `json:"target_bitrate_kbps,omitempty"`
	TotalDuration              float64                `json:"total_duration"`
	FastStart                  bool                   `json:"fast_start,omitempty"`
	ThrottleSeconds            int                    `json:"throttle_seconds,omitempty"`

	// SubtitleRenditionTracks are the on-demand renditions
	// (TranscodeOpts.SubtitleRenditionTracks). A stream token carries only
	// their track numbers and the default (ToClaims).
	SubtitleRenditionTracks []SubtitleRenditionTrack `json:"subtitle_rendition_tracks,omitempty"`
	SubtitleRenditionSource SubtitleRenditionSource  `json:"subtitle_rendition_source,omitzero"`

	// HLSVariableSubstitution mirrors TranscodeOpts.HLSVariableSubstitution so
	// a reconstructed session, and the API relaying a node's playlist, keep
	// the playlist form the client negotiated.
	HLSVariableSubstitution bool `json:"hls_variable_substitution,omitempty"`

	// AudiobookFiles are the files of an audiobook HLS run
	// (TranscodeOpts.AudiobookFiles), with their catalog paths. Its card's
	// PlayMethod is PlayAudiobookHLSV1. A transcode node reads each file
	// through its own source grant, never the path.
	AudiobookFiles []AudiobookFile `json:"audiobook_files,omitempty"`
}

const playMethodCopyFMP4V1 PlayMethod = streamtoken.PlayMethodCopyFMP4Transcode

var ErrCopyFMP4RecipeVersionMismatch = errors.New("copy-fmp4 recipe version mismatch")

// EffectiveEncoderHWAccel preserves older cards that recorded only one
// backend, while new cards distinguish CPU encoding from GPU tone mapping.
func (c RecipeCard) EffectiveEncoderHWAccel() string {
	if c.EncoderHWAccel != "" {
		return c.EncoderHWAccel
	}
	return c.HWAccel
}

// IsTranscodeRecipe reports whether a card is a legacy/current transcode or a
// versioned copy-fMP4 transcode. The versioned method is deliberately distinct
// so binaries predating it reject the card instead of reconstructing old bytes.
func (c RecipeCard) IsTranscodeRecipe() bool {
	return c.PlayMethod == "" || c.PlayMethod == PlayTranscode || c.PlayMethod == playMethodCopyFMP4V1
}

// RecipeExecutor identifies a transcode node by its stream_nodes row id and
// the route URL stored on that row. Either is zero while the node has not
// resolved its row.
type RecipeExecutor struct {
	NodeID  int
	NodeURL string
}

// NamesAnotherNode reports whether card was issued for a different node to
// run, so that e must not delete it. The API moves a transport to another node
// under the same transport id, so a stop the old node runs late can find the
// new node's card stored there. Only a card whose row id and node URL both
// differ from e's counts: when either side lacks one, or either matches, the
// card is treated as e's and deleted as it always was, because keeping a card
// a stop should remove leaves the stopped transport reconstructable. A node
// whose row or URL changed while it ran a transport therefore still deletes
// that transport's card.
func (e RecipeExecutor) NamesAnotherNode(card RecipeCard) bool {
	nodeURL, cardURL := normalizeExecutorURL(e.NodeURL), normalizeExecutorURL(card.TranscodeNodeURL)
	return e.NodeID > 0 && card.RoutingExecutionNodeID > 0 && card.RoutingExecutionNodeID != e.NodeID &&
		nodeURL != "" && cardURL != "" && cardURL != nodeURL
}

// IssuedForAnotherRoute is NamesAnotherNode for the core stopping the node at
// e.NodeURL, the URL it dialed. The core knows that URL exactly, so the card's
// own node URL decides: a card naming a different node URL was written for
// another start of the transport id (a move, or the next candidate a
// Jellyfin-compatible start tried) and is kept, whatever row id it carries,
// which a candidate's card may lack or carry stale. Only a card without a URL
// falls back to the row ids, kept when both are known and differ.
func (e RecipeExecutor) IssuedForAnotherRoute(card RecipeCard) bool {
	stopped, issued := nodepool.CanonicalNodeURL(e.NodeURL), nodepool.CanonicalNodeURL(card.TranscodeNodeURL)
	if stopped != "" && issued != "" {
		return issued != stopped
	}
	return e.NodeID > 0 && card.RoutingExecutionNodeID > 0 && card.RoutingExecutionNodeID != e.NodeID
}

func normalizeExecutorURL(nodeURL string) string {
	return strings.TrimRight(strings.TrimSpace(nodeURL), "/")
}

// ValidateCopyFMP4RecipeCard rejects an old copy card under the current
// byte-affecting FFmpeg recipe and rejects malformed attempts to attach the
// marker to another recipe. Identity-only node-hop cards may carry the marker
// with no target codec; the complete recipe is then loaded from the store.
func ValidateCopyFMP4RecipeCard(c RecipeCard) error {
	copyTarget := strings.EqualFold(strings.TrimSpace(c.TargetCodecVideo), "copy")
	marked := c.PlayMethod == playMethodCopyFMP4V1
	versioned := c.CopyFMP4RecipeVersion != ""
	if copyTarget || marked || versioned {
		if !marked || c.CopyFMP4RecipeVersion != CopyFMP4RecipeVersion || (!copyTarget && c.TargetCodecVideo != "") {
			return fmt.Errorf("%w: method=%q target_codec=%q recipe_version=%q",
				ErrCopyFMP4RecipeVersionMismatch, c.PlayMethod, c.TargetCodecVideo, c.CopyFMP4RecipeVersion)
		}
	}
	return nil
}

// NewRecipeCard builds a RecipeCard from the durable identity fields plus the
// TranscodeOpts used to start the session. The non-serializable opts fields
// (FFmpegLogSink) are dropped; FFmpegPath/HWAccel/HWDevice are intentionally
// re-resolved from live config on reconstruct rather than pinned here, so an
// operator's config change applies to reconstructed sessions too.
func NewRecipeCard(userID int, profileID string, mediaFileID int, transcodeNodeURL string, opts TranscodeOpts) RecipeCard {
	opts = resolveSoftwareVideoDecode(opts)
	playMethod := PlayTranscode
	copyFMP4RecipeVersion := ""
	switch {
	case audiobookHLS(opts):
		playMethod = PlayAudiobookHLSV1
	case strings.EqualFold(strings.TrimSpace(opts.TargetCodecVideo), "copy"):
		playMethod = playMethodCopyFMP4V1
		copyFMP4RecipeVersion = CopyFMP4RecipeVersion
	}
	return RecipeCard{
		SessionID:                  opts.SessionID,
		UserID:                     userID,
		ProfileID:                  profileID,
		MediaFileID:                mediaFileID,
		TranscodeNodeURL:           transcodeNodeURL,
		TranscodeTransportID:       opts.TranscodeTransportID,
		PlayMethod:                 playMethod,
		CopyFMP4RecipeVersion:      copyFMP4RecipeVersion,
		TranscodeAudio:             TranscodesAudio(opts.TargetCodecAudio),
		InputPath:                  opts.InputPath,
		OutputSubdir:               opts.OutputSubdir,
		SourceVideoCodec:           opts.SourceVideoCodec,
		SourceVideoProfile:         opts.SourceVideoProfile,
		SourceVideoBitDepth:        opts.SourceVideoBitDepth,
		SourceVideoProgressive:     opts.SourceVideoProgressive,
		SourceVideoWidth:           opts.SourceVideoWidth,
		SourceVideoHeight:          opts.SourceVideoHeight,
		SourceFrameRate:            opts.SourceFrameRate,
		TranscodePreset:            opts.TranscodePreset,
		SourceAudioChannels:        opts.SourceAudioChannels,
		SoftwareVideoDecode:        opts.SoftwareVideoDecode,
		ToneMapPolicy:              opts.ToneMapPolicy,
		ToneMapMode:                opts.ToneMapMode,
		ToneMapSourceKind:          opts.ToneMapSourceKind,
		ToneMapFilter:              opts.ToneMapFilter,
		ToneMapRecipeVersion:       opts.ToneMapRecipeVersion,
		ToneMapPreflightRequired:   opts.ToneMapPreflightRequired,
		ToneMapSourceRevision:      opts.ToneMapSourceRevision,
		ToneMapDVConfigPresent:     opts.ToneMapDVConfigPresent,
		ToneMapDVBLCompatIDPresent: opts.ToneMapDVBLCompatIDPresent,
		ToneMapDVBLPresent:         opts.ToneMapDVBLPresent,
		ToneMapDVRPUPresent:        opts.ToneMapDVRPUPresent,
		VideoBitstreamFilter:       opts.VideoBitstreamFilter,
		VideoSampleEntry:           opts.VideoSampleEntry,
		VideoRange:                 opts.VideoRange,
		CopyVideoMPEGTS:            opts.CopyVideoMPEGTS,
		KeyframePlaylist:           opts.KeyframePlaylist,
		KeyframePlanned:            opts.KeyframePlanned,
		KeyframePlanResume:         opts.KeyframePlanResume,
		KeyframePlanTimeline:       opts.KeyframePlanTimeline,
		SeekSeconds:                opts.SeekSeconds,
		StreamOriginSeconds:        opts.StreamOriginSeconds,
		CopySeekAnchorResolved:     opts.CopySeekAnchorResolved,
		TargetResolution:           opts.TargetResolution,
		TargetCodecVideo:           opts.TargetCodecVideo,
		TargetCodecAudio:           opts.TargetCodecAudio,
		CopyAudioCodec:             opts.CopyAudioCodec,
		TargetAudioChannels:        opts.TargetAudioChannels,
		TargetAudioBitrateKbps:     opts.TargetAudioBitrateKbps,
		SegmentDuration:            opts.SegmentDuration,
		StartSegmentNumber:         opts.StartSegmentNumber,
		HWAccel:                    opts.HWAccel,
		EncoderHWAccel:             opts.EffectiveEncoderHWAccel(),
		HWDevice:                   opts.HWDevice,
		SubtitleTrackIndex:         opts.SubtitleTrackIndex,
		SubtitleBurnIn:             opts.SubtitleBurnIn,
		SubtitleCodec:              opts.SubtitleCodec,
		SubtitleRendition:          opts.SubtitleRendition,
		SubtitleRenditionTracks:    slices.Clone(opts.SubtitleRenditionTracks),
		SubtitleRenditionSource:    opts.SubtitleRenditionSource,
		AudioTrackIndex:            opts.AudioTrackIndex,
		RequireAudioTrack:          opts.RequireAudioTrack,
		TargetBitrateKbps:          opts.TargetBitrateKbps,
		TotalDuration:              opts.TotalDuration,
		FastStart:                  opts.FastStart,
		ThrottleSeconds:            opts.ThrottleSeconds,
		HLSVariableSubstitution:    opts.HLSVariableSubstitution,
		AudiobookFiles:             slices.Clone(opts.AudiobookFiles),
	}
}

// NewDirectRecipeCard builds a card for a direct-play session. Only identity is
// needed to rebuild the Session: the file is served by HTTP byte range and the
// client re-supplies its position, so there are no encode parameters and no
// runtime to reconstruct beyond the Session itself.
func NewDirectRecipeCard(sessionID string, userID int, profileID string, mediaFileID int) RecipeCard {
	return RecipeCard{
		SessionID:   sessionID,
		UserID:      userID,
		ProfileID:   profileID,
		MediaFileID: mediaFileID,
		PlayMethod:  PlayDirect,
	}
}

// NewRemuxRecipeCard builds a card for a remux session: identity plus the audio
// selection. The remux ffmpeg is a single pipe re-spawned at the client-supplied
// ?seek= on the next request, so no segment/encode parameters are pinned.
func NewRemuxRecipeCard(sessionID string, userID int, profileID string, mediaFileID int, transcodeAudio bool, audioTrackIndex int, dvMode ...RemuxDVMode) RecipeCard {
	mode := RemuxDVMode("")
	if len(dvMode) > 0 {
		mode = dvMode[0]
	}
	return RecipeCard{
		SessionID:       sessionID,
		UserID:          userID,
		ProfileID:       profileID,
		MediaFileID:     mediaFileID,
		PlayMethod:      PlayRemux,
		TranscodeAudio:  transcodeAudio,
		RemuxDVMode:     mode,
		AudioTrackIndex: audioTrackIndex,
	}
}

// VideoStreamCopy reports whether this recipe delivers the source video
// bitstream without re-encoding it: a progressive remux, or an HLS transport
// whose video target was pinned to an explicit copy. Those are exactly the
// routes an H.264 multi-PPS verdict disqualifies — a real transcode re-encodes
// the bitstream and is unaffected by conflicting in-band parameter sets.
func (c RecipeCard) VideoStreamCopy() bool {
	if c.PlayMethod == PlayRemux {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(c.TargetCodecVideo), "copy")
}

// TranscodeOpts rebuilds the encode parameters for a reconstruct. outputDir,
// ffmpegPath and logSink are supplied by the caller from live config because
// they are environment-specific and not pinned in the card. ToneMapFilter may
// also be empty after token reconstruction and is resolved from live capability
// data before the transcode starts.
func (c RecipeCard) TranscodeOpts(outputDir, ffmpegPath string, logSink FFmpegLogSink) TranscodeOpts {
	return TranscodeOpts{
		InputPath:                  c.InputPath,
		MediaFileID:                c.MediaFileID,
		OutputSubdir:               c.OutputSubdir,
		OutputDir:                  outputDir,
		SessionID:                  c.SessionID,
		TranscodeTransportID:       c.TranscodeTransportID,
		SourceVideoCodec:           c.SourceVideoCodec,
		SourceVideoProfile:         c.SourceVideoProfile,
		SourceVideoBitDepth:        c.SourceVideoBitDepth,
		SourceVideoProgressive:     c.SourceVideoProgressive,
		SourceVideoWidth:           c.SourceVideoWidth,
		SourceVideoHeight:          c.SourceVideoHeight,
		SourceFrameRate:            c.SourceFrameRate,
		TranscodePreset:            c.TranscodePreset,
		SourceAudioChannels:        c.SourceAudioChannels,
		SoftwareVideoDecode:        c.SoftwareVideoDecode,
		ToneMapPolicy:              c.ToneMapPolicy,
		ToneMapMode:                c.ToneMapMode,
		ToneMapSourceKind:          c.ToneMapSourceKind,
		ToneMapFilter:              c.ToneMapFilter,
		ToneMapRecipeVersion:       c.ToneMapRecipeVersion,
		CopyFMP4RecipeVersion:      c.CopyFMP4RecipeVersion,
		ToneMapPreflightRequired:   c.ToneMapPreflightRequired,
		ToneMapSourceRevision:      c.ToneMapSourceRevision,
		ToneMapDVConfigPresent:     c.ToneMapDVConfigPresent,
		ToneMapDVBLCompatIDPresent: c.ToneMapDVBLCompatIDPresent,
		ToneMapDVBLPresent:         c.ToneMapDVBLPresent,
		ToneMapDVRPUPresent:        c.ToneMapDVRPUPresent,
		VideoBitstreamFilter:       c.VideoBitstreamFilter,
		VideoSampleEntry:           c.VideoSampleEntry,
		VideoRange:                 c.VideoRange,
		CopyVideoMPEGTS:            c.CopyVideoMPEGTS,
		KeyframePlaylist:           c.KeyframePlaylist,
		KeyframePlanned:            c.KeyframePlanned,
		KeyframePlanResume:         c.KeyframePlanResume,
		KeyframePlanTimeline:       c.KeyframePlanTimeline,
		SeekSeconds:                c.SeekSeconds,
		StreamOriginSeconds:        c.StreamOriginSeconds,
		CopySeekAnchorResolved:     c.CopySeekAnchorResolved,
		TargetResolution:           c.TargetResolution,
		TargetCodecVideo:           c.TargetCodecVideo,
		TargetCodecAudio:           c.TargetCodecAudio,
		CopyAudioCodec:             c.CopyAudioCodec,
		TargetAudioChannels:        c.TargetAudioChannels,
		TargetAudioBitrateKbps:     c.TargetAudioBitrateKbps,
		SegmentDuration:            c.SegmentDuration,
		StartSegmentNumber:         c.StartSegmentNumber,
		FFmpegPath:                 ffmpegPath,
		HWAccel:                    c.HWAccel,
		EncoderHWAccel:             c.EncoderHWAccel,
		HWDevice:                   c.HWDevice,
		SubtitleTrackIndex:         c.SubtitleTrackIndex,
		SubtitleBurnIn:             c.SubtitleBurnIn,
		SubtitleCodec:              c.SubtitleCodec,
		SubtitleRendition:          c.SubtitleRendition,
		SubtitleRenditionTracks:    slices.Clone(c.SubtitleRenditionTracks),
		SubtitleRenditionSource:    c.SubtitleRenditionSource,
		AudioTrackIndex:            c.AudioTrackIndex,
		RequireAudioTrack:          c.RequireAudioTrack,
		TargetBitrateKbps:          c.TargetBitrateKbps,
		TotalDuration:              c.TotalDuration,
		FastStart:                  c.FastStart,
		ThrottleSeconds:            c.ThrottleSeconds,
		HLSVariableSubstitution:    c.HLSVariableSubstitution,
		AudiobookFiles:             slices.Clone(c.AudiobookFiles),
		NodeType:                   "integrated",
		ExecutionMode:              "integrated",
		FFmpegLogSink:              logSink,
	}
}

// MaxTokenTTL is the absolute lifetime of a stream token, and therefore the
// longest a session can remain reconstructable. Under token-carried
// reconstruction there is no durable server-side card index, so segment-dir
// cleanup spares a dir that is not live in memory only until this age elapses:
// past it, no surviving token could still reconstruct the session, so the dir is
// safe to reap. It must comfortably outlast any realistic restart outage.
const MaxTokenTTL = 24 * time.Hour

// ToClaims projects the reconstruction recipe into stream-token claims so the
// card can travel with the client instead of a shared per-session store. The
// environment-specific knobs (HWAccel/HWDevice) are intentionally NOT carried —
// they are re-resolved from live config on reconstruct, so an operator's config
// change applies to reconstructed sessions too.
func (c RecipeCard) ToClaims() streamtoken.Claims {
	playMethod := string(c.PlayMethod)
	sourceAudioChannels := 0
	targetAudioChannels := c.TargetAudioChannels
	if c.TranscodeAudio && IsAudioToAACStereoDownmixV3(c.SourceAudioChannels, c.TargetCodecAudio, targetAudioChannels) {
		sourceAudioChannels = c.SourceAudioChannels
		// Tokens cross executor generations, so spell out the effective stereo
		// default before selecting the v2-only method discriminator.
		targetAudioChannels = 2
		switch c.PlayMethod {
		case PlayTranscode:
			playMethod = streamtoken.PlayMethodAudioDownmixTranscode
		case PlayRemux:
			playMethod = streamtoken.PlayMethodAudioDownmixRemux
		}
	} else if c.PlayMethod == PlayTranscode && c.ToneMapMode != "" {
		// Older binaries do not understand the frozen tone-map claims. Give
		// them a method they reject instead of silently reconstructing SDR
		// output without the required recipe.
		playMethod = streamtoken.PlayMethodToneMapTranscode
	}
	if len(c.SubtitleRenditionTracks) > 0 {
		// Nor do they understand on-demand renditions, and would rebuild the
		// stream with one rendition for every silo_track. The downmix and
		// tone-map facts travel in their own claims, which every binary that
		// knows this method reads.
		switch c.PlayMethod {
		case PlayTranscode:
			playMethod = streamtoken.PlayMethodSubtitleRenditionsTranscode
		case playMethodCopyFMP4V1:
			playMethod = streamtoken.PlayMethodSubtitleRenditionsCopyFMP4
		}
	}
	claims := streamtoken.Claims{
		SessionID:                     c.SessionID,
		MediaPath:                     c.InputPath,
		OutputSubdir:                  c.OutputSubdir,
		DVProfile:                     c.DVProfile,
		AudioOnly:                     c.AudioOnly,
		PlayMethod:                    playMethod,
		TranscodeAudio:                c.TranscodeAudio,
		RemuxDVMode:                   string(c.RemuxDVMode),
		RemuxResumeLeadingPictureDrop: c.RemuxResumeLeadingPictureDrop,
		TranscodeNode:                 c.TranscodeNodeURL,
		TranscodeTransportID:          c.TranscodeTransportID,
		RoutingNetworkProvider:        c.RoutingNetworkProvider,
		StreamLocation:                c.StreamLocation,
		RoutingWorkload:               c.RoutingWorkload,
		RoutingExecution:              c.RoutingExecution,
		RoutingExecutionNodeID:        c.RoutingExecutionNodeID,
		RoutingEgress:                 c.RoutingEgress,
		RoutingEgressNodeID:           c.RoutingEgressNodeID,
		TargetCodec:                   c.TargetCodecVideo,
		TargetRes:                     c.TargetResolution,
		AudioTrackIndex:               c.AudioTrackIndex,
		RequireAudioTrack:             c.RequireAudioTrack,
		UserID:                        c.UserID,
		ProfileID:                     c.ProfileID,
		MediaFileID:                   c.MediaFileID,
		OriginalStartedAtUnixNano: func() int64 {
			if c.OriginalStartedAt.IsZero() {
				return 0
			}
			return c.OriginalStartedAt.UnixNano()
		}(),
		SourceVideoCodec:           c.SourceVideoCodec,
		SourceVideoProfile:         c.SourceVideoProfile,
		SourceVideoBitDepth:        c.SourceVideoBitDepth,
		SourceVideoProgressive:     c.SourceVideoProgressive,
		SourceVideoWidth:           c.SourceVideoWidth,
		SourceVideoHeight:          c.SourceVideoHeight,
		SourceFrameRate:            c.SourceFrameRate,
		TranscodePreset:            c.TranscodePreset,
		SourceAudioChannels:        sourceAudioChannels,
		SoftwareVideoDecode:        c.SoftwareVideoDecode,
		ToneMapPolicy:              string(c.ToneMapPolicy),
		ToneMapMode:                string(c.ToneMapMode),
		ToneMapSourceKind:          string(c.ToneMapSourceKind),
		ToneMapRecipeVersion:       c.ToneMapRecipeVersion,
		CopyFMP4RecipeVersion:      c.CopyFMP4RecipeVersion,
		ToneMapPreflightRequired:   c.ToneMapPreflightRequired,
		ToneMapSourceRevision:      c.ToneMapSourceRevision.Encode(),
		ToneMapDVConfigPresent:     c.ToneMapDVConfigPresent,
		ToneMapDVBLCompatIDPresent: c.ToneMapDVBLCompatIDPresent,
		ToneMapDVBLPresent:         c.ToneMapDVBLPresent,
		ToneMapDVRPUPresent:        c.ToneMapDVRPUPresent,
		VideoBitstreamFilter:       c.VideoBitstreamFilter,
		VideoSampleEntry:           c.VideoSampleEntry,
		VideoRange:                 c.VideoRange,
		CopyVideoMPEGTS:            c.CopyVideoMPEGTS,
		KeyframePlaylist:           c.KeyframePlaylist,
		KeyframePlanned:            c.KeyframePlanned,
		KeyframePlanTimeline:       c.KeyframePlanTimeline,
		KeyframePlanResume:         c.KeyframePlanResume,
		SeekSeconds:                c.SeekSeconds,
		StreamOriginSeconds:        c.StreamOriginSeconds,
		CopySeekAnchorResolved:     c.CopySeekAnchorResolved,
		SegmentDuration:            c.SegmentDuration,
		StartSegmentNumber:         c.StartSegmentNumber,
		SubtitleTrackIndex:         c.SubtitleTrackIndex,
		SubtitleBurnIn:             c.SubtitleBurnIn,
		SubtitleCodec:              c.SubtitleCodec,
		SubtitleRendition:          c.SubtitleRendition,
		SubtitleRenditionTracks:    subtitleRenditionTrackNumbers(c.SubtitleRenditionTracks),
		SubtitleRenditionDefault:   subtitleRenditionDefault(c.SubtitleRenditionTracks),
		TargetBitrateKbps:          c.TargetBitrateKbps,
		TotalDuration:              c.TotalDuration,
		FastStart:                  c.FastStart,
		ThrottleSeconds:            c.ThrottleSeconds,
		TargetCodecAudio:           c.TargetCodecAudio,
		CopyAudioCodec:             c.CopyAudioCodec,
		TargetAudioChannels:        targetAudioChannels,
		TargetAudioBitrateKbps:     c.TargetAudioBitrateKbps,
		HLSVariableSubstitution:    c.HLSVariableSubstitution,
	}
	claims.SubtitleRenditionSourceSize = c.SubtitleRenditionSource.Size
	claims.SubtitleRenditionSourceModTime = c.SubtitleRenditionSource.ModTimeUnixNano
	return claims
}

// subtitleRenditionTrackNumbers keeps on-demand renditions in a stream token
// as their track numbers in order, with subtitleRenditionDefault, so the
// token stays small enough for every segment URL. Names, languages and
// FORCED don't change what the stream serves.
func subtitleRenditionTrackNumbers(tracks []SubtitleRenditionTrack) []uint64 {
	if len(tracks) == 0 {
		return nil
	}
	numbers := make([]uint64, len(tracks))
	for i, track := range tracks {
		numbers[i] = track.TrackNumber
	}
	return numbers
}

// subtitleRenditionDefault is the default rendition's track number, or 0.
func subtitleRenditionDefault(tracks []SubtitleRenditionTrack) uint64 {
	for _, track := range tracks {
		if track.Default {
			return track.TrackNumber
		}
	}
	return 0
}

// subtitleRenditionTracksFromClaims rebuilds the tracks a stream token
// carries. They are known by number alone, which the multivariant playlist
// names them by.
func subtitleRenditionTracksFromClaims(numbers []uint64, defaultNumber uint64) []SubtitleRenditionTrack {
	if len(numbers) == 0 {
		return nil
	}
	tracks := make([]SubtitleRenditionTrack, len(numbers))
	for i, number := range numbers {
		tracks[i] = SubtitleRenditionTrack{TrackNumber: number, StreamIndex: -1, Default: number == defaultNumber && number != 0}
	}
	return tracks
}

// RecipeCardFromClaims rebuilds the reconstruction recipe from verified
// stream-token claims. HWAccel, HWDevice, and ToneMapFilter are deliberately
// absent (re-resolved from live config by the reconstruct path). An empty
// PlayMethod decodes to PlayTranscode for back-compat with any token minted
// before the discriminator.
func RecipeCardFromClaims(c *streamtoken.Claims) RecipeCard {
	if c == nil {
		return RecipeCard{}
	}
	method := PlayMethod(c.PlayMethod)
	switch c.PlayMethod {
	case streamtoken.PlayMethodToneMapTranscode, streamtoken.PlayMethodAudioDownmixTranscode:
		method = PlayTranscode
	case streamtoken.PlayMethodAudioDownmixRemux:
		method = PlayRemux
	case streamtoken.PlayMethodCopyFMP4Transcode, streamtoken.PlayMethodSubtitleRenditionsCopyFMP4:
		method = playMethodCopyFMP4V1
	case streamtoken.PlayMethodSubtitleRenditionsTranscode:
		method = PlayTranscode
	}
	if method == "" {
		method = PlayTranscode
	}
	sourceRevision, err := tonemap.DecodeSourceRevision(c.ToneMapSourceRevision)
	if err != nil {
		// A malformed frozen revision must fail source validation rather than
		// silently becoming an unfrozen legacy recipe.
		sourceRevision = tonemap.SourceRevision{MediaFileID: -1}
	}
	card := RecipeCard{
		SessionID:                     c.SessionID,
		UserID:                        c.UserID,
		ProfileID:                     c.ProfileID,
		MediaFileID:                   c.MediaFileID,
		TranscodeNodeURL:              c.TranscodeNode,
		TranscodeTransportID:          c.TranscodeTransportID,
		RoutingNetworkProvider:        c.RoutingNetworkProvider,
		StreamLocation:                c.StreamLocation,
		RoutingWorkload:               c.RoutingWorkload,
		RoutingExecution:              c.RoutingExecution,
		RoutingExecutionNodeID:        c.RoutingExecutionNodeID,
		RoutingEgress:                 c.RoutingEgress,
		RoutingEgressNodeID:           c.RoutingEgressNodeID,
		PlayMethod:                    method,
		TranscodeAudio:                c.TranscodeAudio,
		RemuxDVMode:                   RemuxDVMode(c.RemuxDVMode),
		RemuxResumeLeadingPictureDrop: c.RemuxResumeLeadingPictureDrop,
		InputPath:                     c.MediaPath,
		OutputSubdir:                  c.OutputSubdir,
		DVProfile:                     c.DVProfile,
		AudioOnly:                     c.AudioOnly,
		SourceVideoCodec:              c.SourceVideoCodec,
		SourceVideoProfile:            c.SourceVideoProfile,
		SourceVideoBitDepth:           c.SourceVideoBitDepth,
		SourceVideoProgressive:        c.SourceVideoProgressive,
		SourceVideoWidth:              c.SourceVideoWidth,
		SourceVideoHeight:             c.SourceVideoHeight,
		SourceFrameRate:               c.SourceFrameRate,
		TranscodePreset:               c.TranscodePreset,
		SourceAudioChannels:           c.SourceAudioChannels,
		SoftwareVideoDecode:           c.SoftwareVideoDecode,
		ToneMapPolicy:                 tonemap.Policy(c.ToneMapPolicy),
		ToneMapMode:                   tonemap.Mode(c.ToneMapMode),
		ToneMapSourceKind:             tonemap.SourceKind(c.ToneMapSourceKind),
		ToneMapRecipeVersion:          c.ToneMapRecipeVersion,
		CopyFMP4RecipeVersion:         c.CopyFMP4RecipeVersion,
		ToneMapPreflightRequired:      c.ToneMapPreflightRequired,
		ToneMapSourceRevision:         sourceRevision,
		ToneMapDVConfigPresent:        c.ToneMapDVConfigPresent,
		ToneMapDVBLCompatIDPresent:    c.ToneMapDVBLCompatIDPresent,
		ToneMapDVBLPresent:            c.ToneMapDVBLPresent,
		ToneMapDVRPUPresent:           c.ToneMapDVRPUPresent,
		VideoBitstreamFilter:          c.VideoBitstreamFilter,
		VideoSampleEntry:              c.VideoSampleEntry,
		VideoRange:                    c.VideoRange,
		CopyVideoMPEGTS:               c.CopyVideoMPEGTS,
		KeyframePlaylist:              c.KeyframePlaylist,
		KeyframePlanned:               c.KeyframePlanned,
		KeyframePlanTimeline:          c.KeyframePlanTimeline,
		KeyframePlanResume:            c.KeyframePlanResume,
		SeekSeconds:                   c.SeekSeconds,
		StreamOriginSeconds:           c.StreamOriginSeconds,
		CopySeekAnchorResolved:        c.CopySeekAnchorResolved,
		TargetResolution:              c.TargetRes,
		TargetCodecVideo:              c.TargetCodec,
		TargetCodecAudio:              c.TargetCodecAudio,
		CopyAudioCodec:                c.CopyAudioCodec,
		TargetAudioChannels:           c.TargetAudioChannels,
		TargetAudioBitrateKbps:        c.TargetAudioBitrateKbps,
		SegmentDuration:               c.SegmentDuration,
		StartSegmentNumber:            c.StartSegmentNumber,
		SubtitleTrackIndex:            c.SubtitleTrackIndex,
		SubtitleBurnIn:                c.SubtitleBurnIn,
		SubtitleCodec:                 c.SubtitleCodec,
		SubtitleRendition:             c.SubtitleRendition,
		SubtitleRenditionTracks:       subtitleRenditionTracksFromClaims(c.SubtitleRenditionTracks, c.SubtitleRenditionDefault),
		SubtitleRenditionSource:       SubtitleRenditionSource{Size: c.SubtitleRenditionSourceSize, ModTimeUnixNano: c.SubtitleRenditionSourceModTime},
		AudioTrackIndex:               c.AudioTrackIndex,
		RequireAudioTrack:             c.RequireAudioTrack,
		TargetBitrateKbps:             c.TargetBitrateKbps,
		TotalDuration:                 c.TotalDuration,
		FastStart:                     c.FastStart,
		ThrottleSeconds:               c.ThrottleSeconds,
		HLSVariableSubstitution:       c.HLSVariableSubstitution,
	}
	if c.OriginalStartedAtUnixNano != 0 {
		card.OriginalStartedAt = time.Unix(0, c.OriginalStartedAtUnixNano).UTC()
	}
	return card
}
