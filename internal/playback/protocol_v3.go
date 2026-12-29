package playback

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	BandwidthEstimateProbeV3            = "probe"
	BandwidthEstimateObservedRebufferV3 = "observed_rebuffer"
	LearnedLimitIgnoreV3                = "ignore"
	LearnedLimitClearV3                 = "clear"

	// MediaTransportRegularV3 and MediaTransportDirectV3 are the closed values
	// of media_transport: the transport a client asks for on start and replan,
	// and the one a plan reports.
	MediaTransportRegularV3 = "regular"
	MediaTransportDirectV3  = "direct"

	ProtocolV3                               = 3
	FeatureBufferingQualityV1                = "buffering_quality_v1"
	FeatureConnectionSpeedV1                 = "connection_speed_v1"
	FeatureParallelBandwidthProbeV1          = "parallel_bandwidth_probe_v1"
	FeatureConnectionRecoveryV1              = "connection_recovery_v1"
	FeaturePlaybackPlanSummaryV1             = "playback_plan_summary_v1"
	FeaturePlaybackPlanV3                    = "playback_plan_v3"
	FeatureServerRemoteStreamBitratePolicyV3 = "server_remote_stream_bitrate_policy_v1"
	FeatureServerLocalStreamBitratePolicyV3  = "server_local_stream_bitrate_policy_v1"
	FeatureEmbeddedSubtitlesV3               = "embedded_subtitles_v1"
	FeatureNeutralContractV3                 = "neutral_playback_v3_contract_v1"
	FeatureLayoutPassthrough                 = "layout_aware_passthrough"
	FeatureClientVideoTransforms             = "client_video_transformations_v1"
	FeatureRouteDiagnostics                  = "playback_route_diagnostics"
	FeatureDeviceQuirksV3                    = "device_quirks_v1"
	FeatureSeekReanchorV3                    = "seek_reanchor_v1"
	FeatureOutputChangeV3                    = "output_change_v1"
	// FeatureOutputDisplayEvidenceV3 tells a client this server understands
	// output.display and its hdr_evidence tier. A pre-feature server ignores
	// the field and falls back from a missing output.hdr_details to the
	// device-level HDR facts, so a client that sends output.display must
	// always send output.hdr_details (decoder ∩ display) as well; it may
	// rely on the evidence tier being honored only when this token is
	// advertised.
	FeatureOutputDisplayEvidenceV3 = "output_display_evidence_v1"
	FeatureDirectStreamResumeV3    = "direct_stream_resume_v1"
	FeaturePlanSourceDurationV3    = "plan_source_duration_v1"
	// FeatureSoftwareVideoDecodeV3 lets a strict evidence-tier client opt into
	// bounded hardware:false video_decode entries. Without the feature, exact
	// and platform_attested retain their historical hardware-only direct-play
	// policy, so older clients cannot become software-decoding candidates by
	// accident.
	FeatureSoftwareVideoDecodeV3 = "software_video_decode_v1"
	// FeatureHeaderAuthenticatedMediaV3 advertises an opt-in transport mode
	// whose client-visible stream and subtitle URLs carry no signed playback
	// credential. A client that sends this token promises to attach its normal
	// access-token Authorization header to every media request, including HLS
	// manifests/segments and sidecar subtitle/font requests.
	FeatureHeaderAuthenticatedMediaV3 = "header_authenticated_media_v1"
	// FeatureAuthorizedMediaOriginsV3 is the client's promise to fetch media
	// from the absolute URLs a plan returns on server-designated origins (proxy
	// nodes), attaching its normal access-token Authorization header to those
	// requests exactly as it does to the API origin. It is meaningful only
	// together with header_authenticated_media_v1: on its own there is nothing
	// to designate, because a legacy attempt already receives signed proxy URLs
	// that authenticate themselves.
	//
	// Without it a header-authenticated attempt stays entirely on the API
	// origin, so every byte egresses from the API server; with it the plan may
	// hand out credential-free proxy origins and distributed egress is restored.
	FeatureAuthorizedMediaOriginsV3 = "authorized_media_origins_v1"
	// FeatureParallelRangeOriginV1 is the client's promise about the plan's
	// stream.parallel_range_url: when the plan has one, the client may read the
	// file's byte ranges from it, uses it exactly as given, and adds no account
	// token to it. The URL authorizes itself. The server names the admin's
	// media origin, the stream URL itself, or a proxy node's own URL there. A
	// plan without the field is read from stream.url, and stream.url stays
	// valid either way: a client may read the warm head, overflow ranges, or a
	// natively played file from it. The server leaves the field out when the
	// attempt negotiated header_authenticated_media_v1. Without the feature the
	// plan carries no such field.
	FeatureParallelRangeOriginV1 = "parallel_range_origin_v1"
	// FeaturePlanInvalidatedV3 is the client's promise to handle the realtime
	// plan_invalidated command: ack it, replan off the named plan with operation
	// failure_recovery and the invalidated plan's attempt key in
	// attempted_plan_keys, then report the result.
	//
	// It exists because the server may only learn a route is wrong after the
	// plan is already playing — the H.264 copy-safety scan now runs
	// asynchronously so playback never waits on it. A session that did not
	// negotiate the token, or has no realtime connection, is stopped instead;
	// the client's ordinary recovery then mints a fresh attempt that plans
	// against the now-persisted verdict.
	FeaturePlanInvalidatedV3 = "plan_invalidated_v1"
	// FeatureSubripSidecarV3 is the client's statement that it parses SubRip
	// itself, including {\anN} placement. An opted-in client receives
	// external and downloaded SRT tracks as the original .srt bytes instead
	// of the WebVTT conversion, which cannot carry every SRT feature. Embedded
	// SRT tracks keep their existing delivery. It exists only on /api/v2 (see
	// NativeServerFeaturesV3).
	FeatureMarkerThumbnailsV3 = "marker_thumbnails_v1"
	FeatureSubripSidecarV3    = "subrip_sidecar_v1"
	// FeatureSurroundBitstreamConversionV3 tells a client the server may
	// convert a multichannel track it would decode to PCM into E-AC-3 or AC-3
	// 5.1 that its sink validates (decision_reason surround_bitstream_conversion).
	FeatureSurroundBitstreamConversionV3 = "surround_bitstream_conversion_v1"
	// FeatureHLSSubtitleRenditionsV3 is the client's statement that it plays
	// a subtitle carried as a WebVTT SUBTITLES rendition of the plan's HLS
	// stream (subtitle.hls_rendition) instead of a sidecar artifact. A
	// server_transcode_hls plan uses it for an embedded text track, and a
	// server_remux_hls plan too when the client also lists
	// FeatureHLSRemuxSubtitleRenditionsV3. It exists only on /api/v2 (see
	// NativeServerFeaturesV3).
	FeatureHLSSubtitleRenditionsV3 = "hls_subtitle_renditions_v1"
	// FeatureHLSRemuxSubtitleRenditionsV3 extends FeatureHLSSubtitleRenditionsV3,
	// which it requires, to HLS copy remuxes: an opted-in client receives a
	// server_remux_hls plan's embedded text track as subtitle.hls_rendition,
	// on a subtitle playlist that follows the remux's keyframe-cut segments
	// (a VOD keyframe plan or FFmpeg's EVENT playlist). Without it a remux
	// keeps its sidecar. It exists only on /api/v2 (see NativeServerFeaturesV3).
	FeatureHLSRemuxSubtitleRenditionsV3 = "hls_remux_subtitle_renditions_v1"
	// FeatureHLSSubtitleRenditionsAllV3 extends FeatureHLSSubtitleRenditionsV3,
	// which it requires, to every embedded text track: an opted-in client's
	// server_transcode_hls plan, and server_remux_hls plan when it also lists
	// FeatureHLSRemuxSubtitleRenditionsV3, lists each embedded text track the
	// source's index can read as a WebVTT rendition of one SUBTITLES group,
	// whose segments the server reads on demand. Those inventory rows carry
	// hls_rendition; the plan's selected one is DEFAULT=YES and is also
	// subtitle.hls_rendition. The client switches among them with its own
	// media selection and reports it with a subtitle_track_changed replan,
	// which keeps the stream. It exists only on /api/v2 (see
	// NativeServerFeaturesV3).
	FeatureHLSSubtitleRenditionsAllV3 = "hls_subtitle_renditions_all_v1"
	// FeaturePlanActiveQualityV3 tells a client the plan names the
	// available_qualities entry it delivers in active_quality, so an absent
	// active_quality means "no entry" rather than "a server that predates
	// the field". It exists only on /api/v2 (see NativeServerFeaturesV3).
	FeaturePlanActiveQualityV3 = "plan_active_quality_v1"
	// FeatureHLSCopyMPEGTSV3 is an hls delivery feature: a client lists it in
	// deliveries.hls.features to have HLS copy remuxes of H.264 or HEVC video
	// packaged as MPEG-TS segments instead of fragmented MP4. Players such as
	// Roku's play the audio of a muxed fMP4 copy silently but play the same
	// remux in MPEG-TS. The plan records the choice in
	// effective_recipe.segment_container, which is part of its identity.
	// Encoded video keeps its packaging. It exists only on /api/v2 (see
	// NativeServerFeaturesV3).
	FeatureHLSCopyMPEGTSV3 = "hls_copy_mpegts_v1"
	// SegmentContainerMPEGTSV3 is effective_recipe.segment_container for an
	// HLS plan packaged as MPEG-TS because the client asked for it.
	SegmentContainerMPEGTSV3 = "mpegts"
	// FeatureDV8BaseLayerCompatibilityIDsV3 tells a client that the server
	// honors an original_http delivery's dv8_base_layer_compatibility_ids:
	// ClaimClientDV8BaseLayerFallbackV3 then covers only the ids it names. A
	// server without it does not honor the list (a closed delivery schema
	// rejects the unknown field), so a client sends the list, and makes the
	// narrowed claim, only when this is advertised. It exists only on /api/v2
	// (see NativeServerFeaturesV3).
	FeatureDV8BaseLayerCompatibilityIDsV3 = "dv8_base_layer_compatibility_ids_v1"
	// FailureSubtitleHLSRenditionFailedV3 is the failure_recovery
	// classification a client sends when the plan's subtitle rendition never
	// became selectable in its player. The server stops offering renditions
	// for the rest of the attempt, as subtitle_embedded_failed does for
	// native embedded selection.
	FailureSubtitleHLSRenditionFailedV3 = "subtitle_hls_rendition_failed"
	// FailureSubtitleEmbeddedFailedV3 is the failure_recovery classification
	// for a native embedded selection the player could not mount.
	FailureSubtitleEmbeddedFailedV3 = "subtitle_embedded_failed"
	PlanRecipeVersionV3             = "v3.4"
	ClientDV7ToDV81V3               = "client_dv7_to_dv81"
	ClientDV7ToHDR10V3              = "client_dv7_to_hdr10"
	ClientDVTransformVersionV3      = "1"
	// ClaimClientManagedDynamicRangeV3 is scoped to the original_http
	// delivery. A client that advertises it accepts responsibility for mapping
	// any source dynamic range it declares decodable onto the active output;
	// the server must not require native sink-HDR support before delivering the
	// original bytes. Packaged server deliveries remain output-gated.
	ClaimClientManagedDynamicRangeV3 = "client_managed_dynamic_range_v1"
	ClaimClientSelectedAudioTrackV3  = "client_selected_audio_track_v1"
	ClaimNativeMP4DefaultAudioV3     = "native_mp4_default_audio_v1"
	// ClaimClientDV8BaseLayerFallbackV3 is scoped to the original_http
	// delivery. The executor decodes a single-layer Dolby Vision Profile 8
	// stream through an ordinary HEVC decoder and presents its
	// standards-compatible base layer when the active output lacks native
	// Dolby Vision. It is deliberately narrower than
	// ClaimClientManagedDynamicRangeV3: the server still decides which base
	// range the plan promises (from dv_bl_compat_id), still requires the
	// active output to carry that range, and never claims Dolby Vision output.
	ClaimClientDV8BaseLayerFallbackV3 = "client_dv8_base_layer_fallback_v1"
	// ClaimClientDV10BaseLayerFallbackV3 is the AV1 counterpart, with the same
	// original_http scope and server gates: the executor decodes a
	// single-layer Dolby Vision Profile 10 stream through an ordinary AV1
	// decoder and presents its standards-compatible base layer. It is a
	// separate claim because the Profile 8 claim promises an HEVC decoder.
	ClaimClientDV10BaseLayerFallbackV3 = "client_dv10_base_layer_fallback_v1"
	ClientDV8HDR10PlusSanitizerV3      = "client_dv8_hdr10plus_sanitizer_v1"
	ClientNativeHLSPlaybackV3          = "native_hls_playback_v1"
	ClientPostResumeRecoveryV3         = "client_post_resume_video_recovery_v1"
	ClientSurfaceRecoveryV3            = "client_surface_recovery_v1"
	DeviceQuirkRegistryRevisionV3      = "2026-07-13.1"
)

// FeatureExplicitCodecListsV3 means the delivery lists every video and audio
// codec it accepts. An empty list rules out that type of stream.
const FeatureExplicitCodecListsV3 = "explicit_codec_lists_v1"

// FeatureH2648BitOnlyV3 restricts H.264 copies on one web delivery to 8 bits.
const FeatureH2648BitOnlyV3 = "h264_8bit_only_v1"

// FeatureAACWithoutXHEV3 on a delivery means its "aac" does not cover xHE-AAC,
// so a track in that profile is never copied to it.
const FeatureAACWithoutXHEV3 = "aac_without_xhe_v1"

// FeatureCodecManagedRangeV3 advertises codec-specific presentation claims
// on original_http. The generic claim remains valid for older clients.
const FeatureCodecManagedRangeV3 = "codec_managed_dynamic_range_v1"

// FeatureHLSVariableSubstitutionV3 is an hls delivery feature: the client
// resolves EXT-X-DEFINE variables in media playlists, so a playlist the
// server builds (the synthetic VOD or keyframe playlist) or rewrites
// (FFmpeg's real copy playlist, a transcode node's playlist relayed by the
// API) may carry a credential-sized query once instead of on every segment
// URI. Long titles otherwise exceed the 4 MiB some players accept. Without
// it every playlist stays literal, since players such as webOS's and Tizen
// AVPlay's do not resolve EXT-X-DEFINE. /api/v2 advertises it in the
// capabilities features list.
const FeatureHLSVariableSubstitutionV3 = "hls_variable_substitution_v1"

// FeatureProgressiveRangeRefusalV3 is a progressive delivery feature: the
// client recovers from a refused mid-stream range on a progressive remux by
// reopening the stream at its current position. A progressive remux is one
// forward-only response, so it cannot honor `Range: bytes=N-` for N > 0, and
// the 200 it answers instead restarts at the stream's origin. A browser takes
// that 200 as the whole resource and reads it again from byte zero, which on
// a long title stalls for longer each time. With the opt-in the plan's
// progressive remux URL carries RemuxRangeQueryParam, and the stream answers
// such a range 409 before it starts any work. /api/v2 advertises it in the
// capabilities features list.
const FeatureProgressiveRangeRefusalV3 = "progressive_range_refusal_v1"

// ProgressiveRangeRefusalV3 reports whether the request's progressive delivery
// listed progressive_range_refusal_v1.
func ProgressiveRangeRefusalV3(request StartRequestV3) bool {
	return deliverySupportsFeatureV3(request, DeliveryClassProgressiveV3, FeatureProgressiveRangeRefusalV3)
}

// FeatureHLSClientCacheV3 is an hls delivery feature: the client keeps the HLS
// segments it downloads, so any part of the title it has fetched seeks without
// the server. Two things follow. A copy remux lists the whole title from its
// first keyframe wherever playback starts (configurePlannedCopyTimelineV3 in
// the API handlers), because a playlist that starts at a resume position
// cannot name what comes before it. And an HLS copy is chosen over an original
// or a progressive remux, whose bytes the client cannot keep, when it converts
// nothing that route would not. A copy of a title
// without a usable keyframe index resumes as it does without the feature.
// /api/v2 advertises it in the capabilities features list.
const FeatureHLSClientCacheV3 = "hls_client_cache_v1"

// HLSClientCacheV3 reports whether the request's hls delivery listed
// hls_client_cache_v1.
func HLSClientCacheV3(request StartRequestV3) bool {
	return deliverySupportsFeatureV3(request, DeliveryClassHLSV3, FeatureHLSClientCacheV3)
}

// FeaturePausedTimeoutV3 is the client's statement that it handles the
// playback_session_paused_timeout problem: a session the server ended after
// it stayed paused past the administrator's timeout answers progress, replan
// and control-ticket requests 410 with that type, and the client leaves the
// player the way an administrator stop makes it, with its paused-timeout
// notice. A client without it gets playback_session_ended for the same end.
// It is attempt-sticky (see AttemptStickyFeaturesV3). It exists only on
// /api/v2 (see NativeServerFeaturesV3).
const FeaturePausedTimeoutV3 = "paused_timeout_v1"

// FeatureMultipartItemTimelineV3 is the client's statement that it reads a
// multipart presentation's saved position (a multipart movie's CD1/CD2, a
// split episode's part1/part2) as a position on the whole item: it resumes
// by mapping that position to a part and a position inside it, or by leaving
// start_position out. With it, the server saves a part's progress, history,
// and watched state on the item's whole timeline. Without it the server saves
// nothing for a part, because a client that sent the whole-item position back
// as a position inside one part would seek wrongly and overwrite it.
// Multipart audiobooks are unaffected: their clients report the item position
// themselves. It is attempt-sticky (see AttemptStickyFeaturesV3). It exists
// only on /api/v2 (see NativeServerFeaturesV3).
const FeatureMultipartItemTimelineV3 = "multipart_item_timeline_v1"

// FeatureHLSTransportMarkerV3 is an hls delivery feature: the client accepts
// the TransportQueryParam marker on the HLS URLs a plan publishes and follows
// the playlist's URIs as given, so its requests keep naming the transport its
// playlist came from. With the opt-in a request from a playlist a replan
// replaced answers 404 playback_transport_superseded instead of driving the
// new transport (playback protocol v3 §6). A client that validates media URL
// queries (header_authenticated_media_v1 clients do) gets unmarked URLs
// without it. /api/v2 advertises it in the capabilities features list.
const FeatureHLSTransportMarkerV3 = "hls_transport_marker_v1"

// HLSTransportMarkerV3 reports whether the request's hls delivery listed
// hls_transport_marker_v1.
func HLSTransportMarkerV3(request StartRequestV3) bool {
	return deliverySupportsFeatureV3(request, DeliveryClassHLSV3, FeatureHLSTransportMarkerV3)
}

// FeatureCodecChannelCeilingsV3 tells a client that the server honors a
// delivery's max_channels_by_codec. /api/v2 advertises it in the capabilities
// features list.
const FeatureCodecChannelCeilingsV3 = "codec_channel_ceilings_v1"

// Worker transport features are protocol capabilities rather than media
// transformations. They let route planning exclude an older worker before a
// client is handed a URL that worker cannot serve.
const (
	TransportFeatureProgressiveRemuxExecutionV1 = "progressive_remux_execution_v1"
	TransportFeatureProgressiveRemuxRelayV1     = "progressive_remux_relay_v1"
	// A proxy that refuses a mid-stream range on a progressive remux URL
	// carrying RemuxRangeQueryParam. An older proxy streams such a range from
	// the origin, so the planner publishes the parameter only to one that
	// advertises this.
	TransportFeatureRemuxRangeRefusalV1 = "remux_range_refusal_v1"
	// Theme audio markers: a proxy that serves /stream/theme, and a transcode
	// node that approves theme files as progressive AAC inputs.
	TransportFeatureBandwidthProbeV1 = "bandwidth_probe_v1"
	// A proxy that sends a Silo-Connection-Receipt header with the probe bytes
	// it serves for a probe token that names a device.
	TransportFeatureConnectionReceiptV1   = "connection_receipt_v1"
	TransportFeatureThemeAudioEgressV1    = "theme_audio_egress_v1"
	TransportFeatureThemeAudioExecutionV1 = "theme_audio_execution_v1"
	// A transcode node that executes the multi-track prepared-download layout
	// (PreparedTracksRecipeVersion).
	TransportFeaturePreparedTracksV1 = "prepared_tracks_v1"
	// A transcode node that makes trickplay sheets (POST /trickplay/extract).
	TransportFeatureTrickplayExtractV1 = "trickplay_extract_v1"
	// A trickplay node that converts HDR with the tone-map source signal a
	// request names, decodes on CUDA, and repairs missing and repeated cells.
	// API servers that send the signal only use nodes that advertise it.
	TransportFeatureTrickplayExtractV2 = "trickplay_extract_v2"
	// A transcode node that emits and serves an HLS WebVTT subtitle rendition
	// (TranscodeOpts.SubtitleRendition).
	TransportFeatureHLSSubtitleRenditionV1 = "hls_subtitle_rendition_v1"
	// A transcode node that also emits the rendition for an HLS copy remux,
	// whose subtitle playlist follows the keyframe plan or FFmpeg's EVENT
	// playlist. Nodes with only hls_subtitle_rendition_v1 refuse it.
	TransportFeatureHLSRemuxSubtitleRenditionV1 = "hls_remux_subtitle_rendition_v1"
	// A transcode node that serves every listed embedded text track as an
	// on-demand rendition (TranscodeOpts.SubtitleRenditionTracks), for an
	// encode and a copy remux alike.
	TransportFeatureHLSOnDemandSubtitleRenditionsV1 = "hls_on_demand_subtitle_renditions_v1"
	// A transcode node that runs an audiobook HLS stream of several files
	// (the start request's audiobook_files, a PlayAudiobookHLSV1 card) and
	// rebuilds it from its card. Audiobookshelf-compatible transcoded
	// playback places its streams only on nodes that advertise it.
	TransportFeatureAudiobookHLSV1 = "audiobook_hls_v1"
)

// HLSSubtitleRenditionTransportFeatureV3 is the transport feature a node must
// advertise to emit the subtitle rendition of a stream whose video target is
// targetVideoCodec.
func HLSSubtitleRenditionTransportFeatureV3(targetVideoCodec string) string {
	if strings.EqualFold(strings.TrimSpace(targetVideoCodec), codecCopyV3) {
		return TransportFeatureHLSRemuxSubtitleRenditionV1
	}
	return TransportFeatureHLSSubtitleRenditionV1
}

// HLSSubtitleRenditionTransportFeaturesV3 are the transport features a node
// must advertise to run a planner result's subtitle renditions: the
// rendition feature for its video target, and for on-demand renditions
// TransportFeatureHLSOnDemandSubtitleRenditionsV1 too. Nil without one.
func HLSSubtitleRenditionTransportFeaturesV3(result PlannerResultV3) []string {
	if !result.SubtitleRendition {
		return nil
	}
	features := []string{HLSSubtitleRenditionTransportFeatureV3(result.TargetVideoCodec)}
	if len(result.SubtitleRenditionTracks) > 0 {
		features = append(features, TransportFeatureHLSOnDemandSubtitleRenditionsV1)
	}
	return features
}

// Degradation warning codes reported by playback plans.
const (
	DegradationWarningHDRToneMappedV3 = "hdr_tone_mapped"
	// A carried-over audio selection is not on the effective file, so the plan
	// plays the file's default audio track instead of refusing to start.
	DegradationWarningAudioTrackUnavailableV3 = "audio_track_unavailable"
	// A carried-over subtitle selection has no equivalent on the effective
	// file, so the plan starts with subtitles off instead of refusing to start.
	DegradationWarningSubtitleTrackUnavailableV3 = "subtitle_track_unavailable"
)

// AudioTrackUnavailableWarningV3 reports an audio selection that fell back to
// the file's default track.
func AudioTrackUnavailableWarningV3() DegradationWarningV3 {
	return DegradationWarningV3{Code: DegradationWarningAudioTrackUnavailableV3, Message: "The selected audio track is not on this file; playing its default instead."}
}

// SubtitleTrackUnavailableWarningV3 reports a subtitle selection that was
// dropped because the effective file has no equivalent track.
func SubtitleTrackUnavailableWarningV3() DegradationWarningV3 {
	return DegradationWarningV3{Code: DegradationWarningSubtitleTrackUnavailableV3, Message: "The selected subtitle track is not on this file; starting without it."}
}

// SubtitleNotShownWarningV3 reports a selected subtitle that is on the file
// but cannot be shown with any route the file can take (a bitmap burn-in an
// HDR source cannot be re-encoded for, say), so playback continues without
// it. The code is the one SubtitleTrackUnavailableWarningV3 uses: clients
// handle both the same way.
func SubtitleNotShownWarningV3() DegradationWarningV3 {
	return DegradationWarningV3{Code: DegradationWarningSubtitleTrackUnavailableV3, Message: "The selected subtitle cannot be shown on this file; playing without it."}
}

// ServerFeaturesV3 returns the complete feature set advertised by protocol-v3
// capability and decision responses. A fresh slice prevents callers from
// mutating the shared contract.
func ServerFeaturesV3() []string {
	return []string{
		FeaturePlaybackPlanV3,
		FeatureServerRemoteStreamBitratePolicyV3,
		FeatureServerLocalStreamBitratePolicyV3,
		FeatureNeutralContractV3,
		FeatureEmbeddedSubtitlesV3,
		FeatureLayoutPassthrough,
		FeatureRouteDiagnostics,
		FeatureDeviceQuirksV3,
		FeatureSeekReanchorV3,
		FeatureOutputChangeV3,
		FeatureOutputDisplayEvidenceV3,
		FeatureDirectStreamResumeV3,
		FeatureHeaderAuthenticatedMediaV3,
		FeatureAuthorizedMediaOriginsV3,
		FeatureSoftwareVideoDecodeV3,
		FeaturePlanInvalidatedV3,
		// Advertised so a client can tell "this server does not populate
		// source.duration_seconds" apart from "this server knows the runtime
		// is genuinely unknown". Without the distinction both look like an
		// absent field, and a client cannot decide whether its own catalog
		// fallback is still required.
		FeaturePlanSourceDurationV3,
	}
}

// NativeServerFeaturesV3 is ServerFeaturesV3 plus the features the server
// advertises and honors only on /api/v2. They postdate the /api/v1 freeze, so
// the frozen surface neither advertises nor negotiates them.
func NativeServerFeaturesV3() []string {
	return append(ServerFeaturesV3(), FeatureBufferingQualityV1, FeaturePlaybackPlanSummaryV1, FeatureSubripSidecarV3, FeatureMarkerThumbnailsV3, FeatureHLSSubtitleRenditionsV3, FeaturePlanActiveQualityV3, FeatureHLSRemuxSubtitleRenditionsV3, FeatureHLSCopyMPEGTSV3, FeatureHLSVariableSubstitutionV3, FeatureCodecChannelCeilingsV3, FeatureNativeEmbeddedLimitationsV3, FeatureHLSSubtitleRenditionsAllV3, FeatureProgressiveRangeRefusalV3, FeatureSurroundBitstreamConversionV3, FeatureParallelRangeOriginV1, FeaturePausedTimeoutV3, FeatureHLSTransportMarkerV3, FeatureDV8BaseLayerCompatibilityIDsV3, FeatureConnectionRecoveryV1, FeatureExplicitCodecListsV3, FeatureCodecManagedRangeV3, FeatureH2648BitOnlyV3, FeatureMultipartItemTimelineV3, FeatureHLSClientCacheV3, FeatureAACWithoutXHEV3)
}

// HLSVariableSubstitutionV3 reports whether the request's hls delivery
// listed hls_variable_substitution_v1.
func HLSVariableSubstitutionV3(request StartRequestV3) bool {
	return deliverySupportsFeatureV3(request, DeliveryClassHLSV3, FeatureHLSVariableSubstitutionV3)
}

// SinkTypeCastV3 is the client_playback_context.output.sink_type a sender
// reports while its output is a Google Cast receiver.
const SinkTypeCastV3 = "cast"

// CastSinkV3 reports whether the request's output is a Google Cast receiver.
func CastSinkV3(request StartRequestV3) bool {
	return strings.EqualFold(strings.TrimSpace(request.ClientPlaybackContext.Output.SinkType), SinkTypeCastV3)
}

// WithoutFeatureV3 returns features with every spelling of feature removed.
func WithoutFeatureV3(features []string, feature string) []string {
	return slices.DeleteFunc(slices.Clone(features), func(candidate string) bool {
		return strings.EqualFold(strings.TrimSpace(candidate), feature)
	})
}

type DecisionOutcomeV3 string

const (
	OutcomePlayableV3              DecisionOutcomeV3 = "playable"
	OutcomeAdaptationUnavailableV3 DecisionOutcomeV3 = "adaptation_unavailable"
)

type DeliveryV3 string

const (
	DeliveryOriginalHTTPV3     DeliveryV3 = "original_http"
	DeliveryRemuxHLSV3         DeliveryV3 = "server_remux_hls"
	DeliveryRemuxProgressiveV3 DeliveryV3 = "server_remux_progressive"
	DeliveryTranscodeHLSV3     DeliveryV3 = "server_transcode_hls"
)

// Delivery classes are the client-side negotiation unit: a client advertises
// the delivery classes it can execute in ClientPlaybackContextV3.Deliveries,
// and each client maps them onto its own player internally. The server-side
// DeliveryV3 values above are the finer-grained plan outcomes; DeliveryClassV3
// folds them onto the negotiation keys.
const (
	DeliveryClassOriginalHTTPV3 = "original_http"
	DeliveryClassProgressiveV3  = "progressive"
	DeliveryClassHLSV3          = "hls"
)

// DeliveryClassV3 maps a plan delivery to the capability class the client
// advertises for it.
func DeliveryClassV3(d DeliveryV3) string {
	switch d {
	case DeliveryOriginalHTTPV3:
		return DeliveryClassOriginalHTTPV3
	case DeliveryRemuxProgressiveV3:
		return DeliveryClassProgressiveV3
	case DeliveryRemuxHLSV3, DeliveryTranscodeHLSV3:
		return DeliveryClassHLSV3
	default:
		return string(d)
	}
}

type StreamProtocolV3 string

const (
	StreamHTTPProgressiveV3 StreamProtocolV3 = "http_progressive"
	StreamHLSV3             StreamProtocolV3 = "hls"
)

type HeaderRefreshModeV3 string

const (
	HeaderRefreshNoneV3    HeaderRefreshModeV3 = "none"
	HeaderRefreshSessionV3 HeaderRefreshModeV3 = "session"
)

// AudioOnlyRemuxMIMEV3 is the content type of the fragmented MP4 the remux
// pipeline produces for a source with no video track. The transport serves the
// same value, so a client that gates attachment on the advertised MIME sees a
// promise the response keeps.
const AudioOnlyRemuxMIMEV3 = "audio/mp4"

// Dynamic-range vocabulary shared by source descriptors, effective recipes and
// the range a transformation promises to produce.
const (
	DynamicRangeSDRV3         = "sdr"
	DynamicRangeHDR10V3       = "hdr10"
	DynamicRangeHDR10PlusV3   = "hdr10_plus"
	DynamicRangeHLGV3         = "hlg"
	DynamicRangeDolbyVisionV3 = "dolby_vision"
	DynamicRangeHDRUnknownV3  = "hdr_unknown"
)

// Server transformation names. A plan names the transformations its serving
// executor must run; the registry keys availability by the same names.
const (
	TransformationAudioToAACV3      = "audio_to_aac"
	TransformationAudioToEAC3V3     = "audio_to_eac3"
	TransformationAudioToAC3V3      = "audio_to_ac3"
	TransformationVideoToH264V3     = "video_to_h264"
	TransformationVideoToHEVCV3     = "video_to_hevc"
	TransformationServerDV7HDR10V3  = "server_dv7_to_hdr10"
	TransformationServerDV7DV81V3   = "server_dv7_to_dv81"
	TransformationHDRToSDRToneMapV3 = "hdr_to_sdr_tonemap"

	TransformationVideoToH264RecipeVersionV3     = "2"
	TransformationVideoToHEVCRecipeVersionV3     = "1"
	TransformationAudioToAACRecipeVersionV3      = "4"
	TransformationAudioToEAC3RecipeVersionV3     = "1"
	TransformationAudioToAC3RecipeVersionV3      = "1"
	TransformationHDRToSDRToneMapRecipeVersionV3 = "1"
	// TransformationServerDV7HDR10RecipeVersionV3 2 also removes the Profile 7
	// enhancement-layer NAL units (see DV7ToHDR10BitstreamFilter), so an
	// executor still on version 1 cannot claim the corrected output.
	TransformationServerDV7HDR10RecipeVersionV3 = "2"
	// TransformationServerDV7DV81RecipeVersionV3 names the bytes dovirpu
	// writes; bump it whenever the converted RPUs or segments change.
	TransformationServerDV7DV81RecipeVersionV3 = "1"
)

// Transformation executors: who runs the transformation. A "server"
// transformation is performed by the serving executor before the bytes leave
// the server; a "client" one is the client's own responsibility.
const (
	ExecutorServerV3 = "server"
	ExecutorClientV3 = "client"
)

// Validated claims a server transformation asserts about its output: neutral
// statements about the bytes, not client-framework decoder names.
const (
	ClaimAudioDecodeV3                = "audio_decode"
	ClaimH264DecodeV3                 = "h264_decode"
	ClaimHEVCDecodeV3                 = "hevc_decode"
	ClaimDolbyVisionMetadataRemovedV3 = "dolby_vision_metadata_removed"
	ClaimHDR10BaseLayerPreservedV3    = "hdr10_base_layer_preserved"
	ClaimEnhancementLayerDiscardedV3  = "enhancement_layer_discarded"
	ClaimProfile7RPUToProfile81V3     = "profile7_rpu_converted_to_profile81"
	ClaimHDRMetadataRemovedV3         = "hdr_metadata_removed"
	ClaimSDRBT709OutputV3             = "sdr_bt709_output"
)

// DV7ToHDR10ClaimsV3 returns the claims the server DV7→HDR10 transformation
// asserts. A fresh slice keeps callers from mutating the shared contract.
func DV7ToHDR10ClaimsV3() []string {
	return []string{ClaimDolbyVisionMetadataRemovedV3, ClaimHDR10BaseLayerPreservedV3, ClaimEnhancementLayerDiscardedV3}
}

// DV7ToDV81ClaimsV3 returns the claims the server DV7→DV8.1 transformation
// asserts, the same ones the client-side conversion makes.
func DV7ToDV81ClaimsV3() []string {
	return []string{ClaimProfile7RPUToProfile81V3, ClaimHDR10BaseLayerPreservedV3, ClaimEnhancementLayerDiscardedV3}
}

// Terminal reasons reported when a required conversion toolchain is absent.
const (
	TerminalAudioConversionUnsupportedV3 = "audio_conversion_unsupported"
	TerminalVideoConversionUnsupportedV3 = "video_conversion_unsupported"
	TerminalHDRTranscodeUnsupportedV3    = "hdr_transcode_unsupported"
	TerminalDVConversionUnsupportedV3    = "dv_conversion_unsupported"
)

// TerminalSourceUnreadableV3 reports that ffprobe rejected the effective file
// (zero-byte, corrupt, truncated) and no stream metadata exists for it. Unlike
// source_metadata_incomplete, which covers a file that has not been probed
// yet, retrying cannot help until the file is replaced and rescanned.
const TerminalSourceUnreadableV3 = "source_unreadable"

// TerminalSourceUnreadableMessageV3 is the planner message for
// TerminalSourceUnreadableV3.
const TerminalSourceUnreadableMessageV3 = "The source file could not be read; it appears to be empty or damaged."

// Planner messages for TerminalAudioConversionUnsupportedV3 when the selected
// audio track's codec has no FFmpeg decoder (see AudioTrackDecodable), with
// and without another track the viewer could choose instead.
const (
	TerminalAudioTrackUndecodableMessageV3 = "The selected audio track uses a codec the server cannot decode. Choose another audio track."
	TerminalNoDecodableAudioMessageV3      = "None of this file's audio tracks use a codec the server can decode."
)

// TerminalBitratePolicyUnavailableV3 reports that no route fits the
// administrator's local or remote per-stream bitrate limit for this version.
const TerminalBitratePolicyUnavailableV3 = "bitrate_policy_unavailable"

// TerminalNoAlternateVersionV3 reports that the requested quality needs a
// lower-resolution version of the item: 4K transcoding is disabled, or a lower
// version serves that quality. The caller's alternate-version fallback acts on
// it, so a client sees it only when no version plays.
const TerminalNoAlternateVersionV3 = "no_alternate_version"

// TerminalTranscodingDisabledV3 reports that the version needs a video
// transcode and transcoding is off, on the server or for the viewer's account.
// Another version may play without one.
const TerminalTranscodingDisabledV3 = "transcoding_disabled"

// TerminalAudioTranscodingDisabledV3 reports that every route of the version
// converts its audio and the viewer's account may not convert audio. It is the
// reason session admission gives for the same refusal. Another version may
// play its audio as it is.
const TerminalAudioTranscodingDisabledV3 = AdmissionReasonAudioTranscodingDisabled

// TerminalAudioTranscodingDisabledMessageV3 is the planner message for
// TerminalAudioTranscodingDisabledV3, the one admission sends too.
const TerminalAudioTranscodingDisabledMessageV3 = "The selected audio adaptation is disabled."

// TerminalSubtitleConversionUnsupportedV3 reports that the selected subtitle
// cannot be delivered: its format cannot meet the fidelity policy, or it needs
// a burn-in transcode the source cannot take.
const TerminalSubtitleConversionUnsupportedV3 = "subtitle_conversion_unsupported"

type SubtitleModeV3 string

const (
	SubtitleOffV3     SubtitleModeV3 = "off"
	SubtitleRenderV3  SubtitleModeV3 = "render"
	SubtitleConvertV3 SubtitleModeV3 = "convert"
	SubtitleBurnInV3  SubtitleModeV3 = "burn_in"
)

type SubtitleFidelityV3 string

const (
	SubtitleFidelityPreserveV3   SubtitleFidelityV3 = "preserve"
	SubtitleFidelityCompatibleV3 SubtitleFidelityV3 = "compatible"
)

type EnhancementLayerV3 string

const (
	EnhancementNoneV3    EnhancementLayerV3 = "none"
	EnhancementMELV3     EnhancementLayerV3 = "mel"
	EnhancementFELV3     EnhancementLayerV3 = "fel"
	EnhancementUnknownV3 EnhancementLayerV3 = "unknown"
)

type HDRCapabilitiesV3 struct {
	HDR10                    bool                             `json:"hdr10"`
	HDR10Plus                bool                             `json:"hdr10_plus"`
	HLG                      bool                             `json:"hlg"`
	HDR10MaxWidth            int                              `json:"hdr10_max_width,omitempty"`
	HDR10MaxHeight           int                              `json:"hdr10_max_height,omitempty"`
	HDR10MaxFrameRate        float64                          `json:"hdr10_max_frame_rate,omitempty"`
	HDR10MaxBitrateKbps      int                              `json:"hdr10_max_bitrate_kbps,omitempty"`
	DolbyVisionProfiles      []int                            `json:"dolby_vision_profiles"`
	DolbyVisionProfileLevels []DolbyVisionProfileCapabilityV3 `json:"dolby_vision_profile_levels,omitempty"`
}

type DolbyVisionProfileCapabilityV3 struct {
	Profile            int   `json:"profile"`
	MaxLevel           int   `json:"max_level"`
	BLCompatibilityIDs []int `json:"bl_compatibility_ids,omitempty"`
}

type AudioPassthroughV3 struct {
	PassthroughCodecs  []string                  `json:"passthrough_codecs"`
	SpatializerEnabled bool                      `json:"spatializer_enabled"`
	MaxChannels        int                       `json:"max_channels"`
	Entries            []AudioPassthroughEntryV3 `json:"entries,omitempty"`
}

type AudioPassthroughEntryV3 struct {
	Codec         string   `json:"codec"`
	ChannelCounts []int    `json:"channel_counts,omitempty"`
	Layouts       []string `json:"layouts,omitempty"`
}

type VideoDecodeCapabilityV3 struct {
	Codec          string   `json:"codec"`
	DecoderName    string   `json:"decoder_name,omitempty"`
	Profiles       []string `json:"profiles,omitempty"`
	Levels         []int    `json:"levels,omitempty"`
	BitDepths      []int    `json:"bit_depths,omitempty"`
	MaxWidth       int      `json:"max_width,omitempty"`
	MaxHeight      int      `json:"max_height,omitempty"`
	MaxFrameRate   float64  `json:"max_frame_rate,omitempty"`
	MaxBitrateKbps int      `json:"max_bitrate_kbps,omitempty"`
	Hardware       bool     `json:"hardware"`
}

// Capability evidence tiers. Each area (video, audio) declares how its
// capability facts were produced, and planner strictness follows the tier:
//
//   - exact: per-codec profiles/levels/bit-depths/bounds from a real platform
//     probe (Android MediaCodecList). Full strict validation.
//   - platform_attested: platform-level decoder-stack attestation without
//     profile/level enumeration (for example Apple's VideoToolbox plus a
//     pinned software stack). Codec, resolution, bit depth, frame rate, and
//     dynamic range are validated; profile/level matching is skipped instead
//     of failing conservative. Software entries require an explicit feature.
//   - declared: boolean support statements (web MediaSource.isTypeSupported).
//     Copy routes are granted on codec+container+range match from the flat
//     codec lists; no strict direct claims are made.
type CapabilityEvidenceV3 string

const (
	EvidenceExactV3            CapabilityEvidenceV3 = "exact"
	EvidencePlatformAttestedV3 CapabilityEvidenceV3 = "platform_attested"
	EvidenceDeclaredV3         CapabilityEvidenceV3 = "declared"
)

func validCapabilityEvidenceV3(v CapabilityEvidenceV3) bool {
	return v == EvidenceExactV3 || v == EvidencePlatformAttestedV3 || v == EvidenceDeclaredV3
}

func normalizeAndValidateVideoCapabilitiesV3(c *ClientCodecCapabilitiesV3, features []string) error {
	if !validCapabilityEvidenceV3(c.VideoEvidence) {
		return errors.New("video_evidence is required and must be exact, platform_attested, or declared")
	}
	if len(features) > 64 || len(c.CodecsVideo) > 64 || len(c.CodecsVideoHardware) > 64 || len(c.VideoDecode) > 64 {
		return errors.New("video capability list exceeds supported size")
	}
	for _, feature := range features {
		if len(feature) > 128 {
			return errors.New("client feature exceeds supported size")
		}
	}
	for _, values := range [][]string{c.CodecsVideo, c.CodecsVideoHardware} {
		for i := range values {
			values[i] = strings.ToLower(strings.TrimSpace(values[i]))
			if len(values[i]) > 128 {
				return errors.New("capability value exceeds supported size")
			}
		}
	}
	for i := range c.VideoDecode {
		entry := &c.VideoDecode[i]
		entry.Codec = strings.ToLower(strings.TrimSpace(entry.Codec))
		if entry.Codec == "" || len(entry.DecoderName) > 128 || entry.MaxWidth < 0 || entry.MaxHeight < 0 || entry.MaxFrameRate < 0 || entry.MaxBitrateKbps < 0 {
			return errors.New("invalid detailed video capability")
		}
		if len(entry.Profiles) > 64 || len(entry.Levels) > 64 || len(entry.BitDepths) > 64 {
			return errors.New("detailed video capability exceeds supported size")
		}
		for _, profile := range entry.Profiles {
			if len(profile) > 64 {
				return errors.New("detailed video capability value exceeds supported size")
			}
		}
	}
	return nil
}

type ClientCodecCapabilitiesV3 struct {
	// VideoEvidence and AudioEvidence are required closed enums declaring the
	// provenance of the respective capability facts.
	VideoEvidence       CapabilityEvidenceV3      `json:"video_evidence"`
	AudioEvidence       CapabilityEvidenceV3      `json:"audio_evidence"`
	CodecsVideo         []string                  `json:"codecs_video"`
	CodecsVideoHardware []string                  `json:"codecs_video_hardware"`
	CodecsAudio         []string                  `json:"codecs_audio"`
	Containers          []string                  `json:"containers"`
	MaxResolution       string                    `json:"max_resolution,omitempty"`
	HDR                 bool                      `json:"hdr"`
	HDRDetails          *HDRCapabilitiesV3        `json:"hdr_details,omitempty"`
	AudioPassthrough    *AudioPassthroughV3       `json:"audio_passthrough,omitempty"`
	VideoDecode         []VideoDecodeCapabilityV3 `json:"video_decode,omitempty"`
}

// DeviceContextV3 is platform-neutral device identity. Manufacturer and model
// stay first-class because the quirk registry matches on them; everything
// platform-specific (Android sdk_int, soc_model, build fields, …) travels in
// PlatformDetails as opaque bounded strings.
type DeviceContextV3 struct {
	Platform        string            `json:"platform,omitempty"`
	OSVersion       string            `json:"os_version,omitempty"`
	Manufacturer    string            `json:"manufacturer,omitempty"`
	Model           string            `json:"model,omitempty"`
	PlatformDetails map[string]string `json:"platform_details,omitempty"`
}

type OutputContextV3 struct {
	HDRDetails       *HDRCapabilitiesV3  `json:"hdr_details,omitempty"`
	AudioPassthrough *AudioPassthroughV3 `json:"audio_passthrough,omitempty"`
	CurrentSink      string              `json:"current_sink,omitempty"`
	SinkType         string              `json:"sink_type,omitempty"`
	// Display carries the raw active-display HDR facts and how they were
	// obtained. It is additive: HDRDetails above remains the native-output
	// authority (decoder ∩ display) that older servers already read. When a
	// client sends Display at all, the server never falls back from a missing
	// output HDRDetails to the device-level capability, and an unknown
	// evidence tier disables native HDR/DV output claims.
	Display *OutputDisplayV3 `json:"display,omitempty"`
	// OutputContextID is an optional opaque token identifying the current
	// output route. The server only ever compares it for equality — in attempt
	// keys and plan invalidation — so any stable platform-native identity
	// works: Android supplies its route generation stringified, Apple its
	// synthetic sink hash, web omits it.
	OutputContextID string `json:"output_context_id,omitempty"`
}

// OutputDisplayV3 is the raw display probe with its evidence tier.
type OutputDisplayV3 struct {
	// HDREvidence is OutputHDREvidenceExactV3 for a successful probe (an
	// empty HDRTypes then means a confirmed SDR panel) or
	// OutputHDREvidenceUnknownV3 when the platform could not answer.
	HDREvidence string             `json:"hdr_evidence"`
	HDRTypes    *HDRCapabilitiesV3 `json:"hdr_types,omitempty"`
	DisplayID   string             `json:"display_id,omitempty"`
}

const (
	OutputHDREvidenceExactV3   = "exact"
	OutputHDREvidenceUnknownV3 = "unknown"
)

const (
	subtitleIdentityFFmpegV3    = "ffmpeg_stream_index"
	subtitleIdentityContainerV3 = "container_track_id"
)

// Native embedded subtitle limitations: renderer defects a client declares on a
// native_embedded entry so the planner keeps the tracks that player would get
// wrong off the native route. Honored on /api/v2, which advertises
// FeatureNativeEmbeddedLimitationsV3.
const (
	// NativeEmbeddedLimitationForcedUnlistedV3: the player cannot select a
	// track flagged Forced.
	NativeEmbeddedLimitationForcedUnlistedV3 = "forced_unlisted"
	// NativeEmbeddedLimitationHiddenTrackPreemptionV3: the player draws a track
	// it does not list instead of the selected one when the file has a Forced
	// track in the playing audio's language or a default-flagged bitmap track.
	NativeEmbeddedLimitationHiddenTrackPreemptionV3 = "hidden_track_preemption"
	// NativeEmbeddedLimitationLiteralOverrideTagsV3: the player prints ASS
	// override tags such as {\an8} inside text cues instead of applying them.
	NativeEmbeddedLimitationLiteralOverrideTagsV3 = "literal_override_tags"
)

// FeatureNativeEmbeddedLimitationsV3 tells a client the server honors
// native_embedded limitations. A client that needs one must not send its
// native_embedded entry to a server that does not advertise this. It exists
// only on /api/v2 (see NativeServerFeaturesV3).
const FeatureNativeEmbeddedLimitationsV3 = "native_embedded_limitations_v1"

// NativeEmbeddedSubtitleCapabilityV3 attests native selection for one container
// and codec set. Stream indexes and container track IDs are distinct namespaces.
type NativeEmbeddedSubtitleCapabilityV3 struct {
	Container       string   `json:"container"`
	Codecs          []string `json:"codecs"`
	TrackIdentity   string   `json:"track_identity"`
	ASSStyling      bool     `json:"ass_styling"`
	FontAttachments bool     `json:"font_attachments"`
	// Limitations narrows the entry to the tracks its player shows correctly.
	// Planning skips an entry that names a value it does not know, rather than
	// guess what that player gets wrong.
	Limitations []string `json:"limitations,omitempty" maxItems:"16" minLength:"1" maxLength:"64" doc:"Renderer limitations of this native route: forced_unlisted, hidden_track_preemption, literal_override_tags. Honored when the server advertises native_embedded_limitations_v1; an entry naming a value the server does not know is not used for native selection."`
}

type DeliverySubtitleCapabilitiesV3 struct {
	NativeEmbedded  []NativeEmbeddedSubtitleCapabilityV3 `json:"native_embedded,omitempty"`
	EmbeddedText    bool                                 `json:"embedded_text"`
	SidecarText     bool                                 `json:"sidecar_text"`
	ASSStyling      bool                                 `json:"ass_styling"`
	EmbeddedBitmap  bool                                 `json:"embedded_bitmap"`
	SidecarBitmap   bool                                 `json:"sidecar_bitmap"`
	FontAttachments bool                                 `json:"font_attachments"`
}

type DeliveryCapabilityV3 struct {
	Enabled                bool     `json:"enabled"`
	SupportedOnDevice      bool     `json:"supported_on_device"`
	FailureReason          string   `json:"failure_reason,omitempty"`
	Containers             []string `json:"containers"`
	VideoCodecs            []string `json:"video_codecs"`
	AudioDecodeCodecs      []string `json:"audio_decode_codecs"`
	AudioPassthroughCodecs []string `json:"audio_passthrough_codecs"`
	// MaxChannels caps the channel count of the audio stream this class
	// delivers: the most channels the client can play from it. A client whose
	// player downmixes surround itself omits it. A source track above it is
	// converted to AAC within the ceiling, on a video-copy remux when the
	// video can be copied. Zero or less means unset.
	MaxChannels *int `json:"max_channels,omitempty"`
	// MaxChannelsByCodec caps the channel count per audio codec, on top of
	// MaxChannels: {"aac": 2} from a client that decodes AAC only in stereo
	// but plays E-AC-3 5.1. A copied track above its codec's ceiling is
	// converted, and an AAC conversion stays within the "aac" entry. Keys are
	// codec names as in audio_decode_codecs; a value of zero or less means
	// unset. Honored when the server advertises codec_channel_ceilings_v1.
	MaxChannelsByCodec map[string]int     `json:"max_channels_by_codec,omitempty" maxProperties:"32"`
	HDRDetails         *HDRCapabilitiesV3 `json:"hdr_details,omitempty"`
	// DV8BaseLayerCompatibilityIDs narrows ClaimClientDV8BaseLayerFallbackV3
	// to the Profile 8 base-layer compatibility ids the executor presents.
	// Empty keeps every standard id the claim allows. Repeats are refused by
	// validateBLCompatibilityIDsV3, not a uniqueItems tag: huma hashes the
	// elements before it checks their type, so an object or array element
	// would panic into a 500 instead of a 422.
	DV8BaseLayerCompatibilityIDs []int                          `json:"dv8_base_layer_compatibility_ids,omitempty" maxItems:"16" minimum:"0" maximum:"15" doc:"Dolby Vision Profile 8 base-layer compatibility ids this executor presents under client_dv8_base_layer_fallback_v1 (1 is HDR10, 4 is HLG, 2 is SDR), with no repeats. A source whose id is not listed does not take the claim; absent or empty keeps every standard id. Send it only to a server that advertises dv8_base_layer_compatibility_ids_v1."`
	Subtitles                    DeliverySubtitleCapabilitiesV3 `json:"subtitles"`
	Features                     []string                       `json:"features"`
	AuthHeaderRefresh            bool                           `json:"auth_header_refresh"`
	ValidatedClaims              []string                       `json:"validated_claims"`
	Transformations              []TransformationV3             `json:"transformations"`
}

// ClientPlaybackContextV3 carries the client's execution context. Feature
// advertisement lives exclusively in the request's top-level client_features
// list; there is deliberately no second features location here.
type ClientPlaybackContextV3 struct {
	ProtocolVersion int    `json:"protocol_version"`
	FormFactor      string `json:"form_factor"`
	AppVersion      string `json:"app_version"`
	// AppBuild and AppChannel are the request-body fallback for the
	// X-Silo-Client-Build / X-Silo-Client-Channel headers. Both are opaque
	// strings the server stores verbatim.
	AppBuild   string                          `json:"app_build,omitempty"`
	AppChannel string                          `json:"app_channel,omitempty"`
	Device     DeviceContextV3                 `json:"device"`
	Output     OutputContextV3                 `json:"output"`
	Deliveries map[string]DeliveryCapabilityV3 `json:"deliveries"`
}

// MultipartStartV3 is the server's own record of a multipart video start, or of
// a start that holds a saved point in a part that is gone.
type MultipartStartV3 struct {
	// PartIndex is the part that plays, which no replan changes.
	PartIndex int `json:"part_index"`
	// HoldUntilSeconds is the saved whole-item position this start could not
	// resume from. The attempt saves no resume point until it passes it.
	HoldUntilSeconds float64 `json:"hold_until_seconds,omitempty"`
}

// WatchPartyPreparationV3 identifies an upcoming selection. The server
// supplies its revision and validates membership and the pinned file.
type WatchPartyPreparationV3 struct {
	RoomID       string `json:"room_id" minLength:"1" maxLength:"128"`
	TransitionID string `json:"transition_id" minLength:"1" maxLength:"128"`
}

type StartRequestV3 struct {
	WatchPartyPreparation *WatchPartyPreparationV3 `json:"watch_party_preparation,omitempty"`
	// MultipartStart is what the server decided at start (see MultipartStartV3).
	// It is kept on the durable request so another replica
	// sees it, and is never read from a client.
	MultipartStart *MultipartStartV3 `json:"multipart_start,omitempty"`

	ProtocolVersion   int      `json:"protocol_version"`
	ClientFeatures    []string `json:"client_features"`
	FileID            int      `json:"file_id"`
	ProfileID         string   `json:"profile_id"`
	PlaybackAttemptID string   `json:"playback_attempt_id"`
	QualityPreference string   `json:"quality_preference"`
	// False pins the source file through start and every replan. Encoding and
	// delivery can still adapt to the viewer without changing the timeline.
	AllowAlternateVersions     *bool                 `json:"allow_alternate_versions,omitempty"`
	SubtitleFidelityPreference SubtitleFidelityV3    `json:"subtitle_fidelity_preference"`
	StartPosition              *float64              `json:"start_position,omitempty"`
	ProgressPersistence        ProgressPersistenceV3 `json:"progress_persistence,omitempty"`
	// Origin says what the play came from: library, or tv for a play a
	// client started from a TV channel. Omitted means library. It is a label
	// for the admin views, except as FollowsSchedule says.
	Origin                  PlayOriginV3 `json:"origin,omitempty"`
	AudioTrackID            string       `json:"audio_track_id,omitempty"`
	AudioTrackIndex         *int         `json:"audio_track_index,omitempty"`
	SubtitleTrackID         string       `json:"subtitle_track_id,omitempty"`
	SubtitleTrackIndex      *int         `json:"subtitle_track_index,omitempty"`
	Metered                 bool         `json:"metered"`
	BandwidthEstimateKbps   *int         `json:"bandwidth_estimate_kbps,omitempty"`
	BandwidthEstimateSource string       `json:"bandwidth_estimate_source,omitempty"`
	ObservedThroughputKbps  *int         `json:"observed_throughput_kbps,omitempty"`
	LearnedLimit            string       `json:"learned_limit,omitempty"`
	BandwidthCapKbps        *int         `json:"bandwidth_cap_kbps,omitempty"`
	// MediaTransport is the transport the client asks the media to use:
	// regular or direct. Omitted means regular. Only /api/v2 honors it.
	MediaTransport        string                    `json:"media_transport,omitempty"`
	Capabilities          ClientCodecCapabilitiesV3 `json:"client_capabilities"`
	ClientPlaybackContext ClientPlaybackContextV3   `json:"client_playback_context"`
}

func (r StartRequestV3) AllowsAlternateVersions() bool {
	return r.AllowAlternateVersions == nil || *r.AllowAlternateVersions
}

// FollowsSchedule reports a play that a TV channel's schedule places: the slot
// was laid out for the length of the file the start names, so another version
// stands in best when it is as long.
func (r StartRequestV3) FollowsSchedule() bool {
	return r.Origin == PlayOriginTVV3
}

// PlayOriginV3 is what a client says a play came from. It labels the session
// for an administrator. No access, concurrency, quality or transcode decision
// reads it. The search for another version does, only to prefer versions as
// long as the requested one and to move the position so that the others end when
// it would. A client that claims tv for any file gains nothing by it.
//
// The value is declared by the client and never verified: the server does
// not check that a tune preceded a start that says tv, or that none preceded
// one that says library. So nothing may use it to leave a play out of a view
// or a count, or to hide one: not Insights, not a parental view, not a
// history filter that someone relies on. A client that wanted a play missing
// from such a view would only have to send the other value. A feature that
// needs to know a play came from a channel needs a source the server
// verified, such as a tune it recorded.
type PlayOriginV3 string

const (
	PlayOriginLibraryV3 PlayOriginV3 = "library"
	PlayOriginTVV3      PlayOriginV3 = "tv"
)

// NormalizePlayOrigin reads a stored or declared origin: tv, and library
// for everything else, which includes the empty origin of a play that
// declared none.
func NormalizePlayOrigin(origin string) PlayOriginV3 {
	if origin == string(PlayOriginTVV3) {
		return PlayOriginTVV3
	}
	return PlayOriginLibraryV3
}

// ProgressPersistenceV3 declares which side owns durable item resume/history.
// Session progress is still reported in both modes so live playback state and
// diagnostics remain accurate.
type ProgressPersistenceV3 string

const (
	ProgressPersistenceServerV3 ProgressPersistenceV3 = "server"
	ProgressPersistenceClientV3 ProgressPersistenceV3 = "client"
)

type TrackIdentityV3 struct {
	ID    string `json:"id"`
	Index *int   `json:"index,omitempty"`
}

type SelectedTracksV3 struct {
	Audio    *TrackIdentityV3 `json:"audio,omitempty"`
	Subtitle *TrackIdentityV3 `json:"subtitle,omitempty"`
}

type FailureV3 struct {
	Classification string `json:"classification"`
	Message        string `json:"message,omitempty"`
	DecoderName    string `json:"decoder_name,omitempty"`
}

type ReplanOperationV3 string

const (
	ReplanOperationFailureRecoveryV3     ReplanOperationV3 = "failure_recovery"
	ReplanOperationSeekReanchorV3        ReplanOperationV3 = "seek_reanchor"
	ReplanOperationSeekFailureRecoveryV3 ReplanOperationV3 = "seek_failure_recovery"
	// ReplanOperationTrackChangeV3 replaces the legacy audio PATCH: the client
	// sends new selected_tracks and no failure classification. It runs through
	// the same replan transaction as failure recovery, inheriting idempotency
	// and restart safety.
	ReplanOperationTrackChangeV3 ReplanOperationV3 = "track_change"
	// ReplanOperationQualityChangeV3 replaces the client-recipe half of the
	// legacy transcode start: the client sends a quality_preference chosen from
	// the plan's available_qualities and no failure classification.
	ReplanOperationQualityChangeV3 ReplanOperationV3 = "quality_change"
	// ReplanOperationOutputChangeV3 refreshes output capabilities without
	// declaring the active route failed, so an unchanged route stays eligible.
	ReplanOperationOutputChangeV3 ReplanOperationV3 = "output_change"
)

type ReplanRequestV3 struct {
	ProtocolVersion int `json:"protocol_version"`
	// ClientFeatures is the single feature-advertisement location; the
	// playback context deliberately carries no second features list.
	ClientFeatures    []string          `json:"client_features,omitempty"`
	Operation         ReplanOperationV3 `json:"operation,omitempty"`
	PlaybackAttemptID string            `json:"playback_attempt_id"`
	ReplanRequestID   string            `json:"replan_request_id"`
	FailedPlanID      string            `json:"failed_plan_id"`
	PlanAttemptID     string            `json:"plan_attempt_id"`
	PlanAttemptKey    string            `json:"plan_attempt_key"`
	AttemptedPlanKeys []string          `json:"attempted_plan_keys"`
	// LocalMutations reports client-applied local plan mutations (for example
	// a PCM recovery route) so the server can fold them into the attempt key it
	// computes for the failed plan. Clients never hash anything themselves.
	LocalMutations          []string `json:"local_mutations,omitempty"`
	AttemptCount            int      `json:"attempt_count"`
	QualityPreference       string   `json:"quality_preference"`
	PositionSeconds         float64  `json:"position_seconds"`
	Metered                 bool     `json:"metered"`
	BandwidthEstimateKbps   *int     `json:"bandwidth_estimate_kbps,omitempty"`
	BandwidthEstimateSource string   `json:"bandwidth_estimate_source,omitempty"`
	ObservedThroughputKbps  *int     `json:"observed_throughput_kbps,omitempty"`
	LearnedLimit            string   `json:"learned_limit,omitempty"`
	BandwidthCapKbps        *int     `json:"bandwidth_cap_kbps,omitempty"`
	// MediaTransport is the transport the client asks the replacement plan's
	// media to use; omitted means regular. Only /api/v2 honors it.
	MediaTransport        string                    `json:"media_transport,omitempty"`
	SelectedTracks        SelectedTracksV3          `json:"selected_tracks"`
	Failure               FailureV3                 `json:"failure,omitzero"`
	Capabilities          ClientCodecCapabilitiesV3 `json:"client_capabilities"`
	ClientPlaybackContext ClientPlaybackContextV3   `json:"client_playback_context"`
}

const (
	RouteEventPlanSelectedV3               = "plan_selected"
	RouteEventPlanInvalidatedV3            = "plan_invalidated"
	RouteEventPlanFailedV3                 = "plan_failed"
	RouteEventPlanSummaryV3                = "plan_summary"
	RouteEventFirstFrameV3                 = "first_frame"
	RouteEventTerminalV3                   = "terminal"
	RouteEventStoppedV3                    = "stopped"
	RouteEventRuntimeCorrectionAppliedV3   = "runtime_correction_applied"
	RouteEventRuntimeCorrectionSucceededV3 = "runtime_correction_succeeded"
	RouteEventRuntimeCorrectionFailedV3    = "runtime_correction_failed"
	RouteEventSeekReanchorRequestedV3      = "seek_reanchor_requested"
	RouteEventSeekReanchoredV3             = "seek_reanchored"
)

var routeEventNamesV3 = []string{
	RouteEventPlanSummaryV3,
	RouteEventPlanSelectedV3,
	RouteEventPlanInvalidatedV3,
	RouteEventPlanFailedV3,
	RouteEventFirstFrameV3,
	RouteEventTerminalV3,
	RouteEventStoppedV3,
	RouteEventRuntimeCorrectionAppliedV3,
	RouteEventRuntimeCorrectionSucceededV3,
	RouteEventRuntimeCorrectionFailedV3,
	RouteEventSeekReanchorRequestedV3,
	RouteEventSeekReanchoredV3,
}

// RouteEventNamesV3 returns the complete protocol-v3 telemetry event contract.
func RouteEventNamesV3() []string {
	return append([]string(nil), routeEventNamesV3...)
}

// ValidRouteEventNameV3 reports whether name is part of the protocol-v3
// telemetry contract shared by handlers, persistence, and clients.
func ValidRouteEventNameV3(name string) bool {
	return slices.Contains(routeEventNamesV3, name)
}

// EffectiveOperation keeps clients which predate the explicit operation field
// on the ordinary failure-recovery path. Seek operations are deliberately
// opt-in because both pin the current media version and user intent; an exact
// reanchor also preserves the current route instead of walking the ladder.
func (r ReplanRequestV3) EffectiveOperation() ReplanOperationV3 {
	if r.Operation == "" {
		return ReplanOperationFailureRecoveryV3
	}
	return r.Operation
}

type RouteEventV3 struct {
	ProtocolVersion       int               `json:"protocol_version"`
	PlaybackAttemptID     string            `json:"playback_attempt_id"`
	SessionID             string            `json:"session_id,omitempty"`
	PlanID                string            `json:"plan_id,omitempty"`
	PlanAttemptID         string            `json:"plan_attempt_id,omitempty"`
	PlanAttemptKey        string            `json:"plan_attempt_key,omitempty"`
	Event                 string            `json:"event"`
	FailureClassification string            `json:"failure_classification,omitempty"`
	FallbackReason        string            `json:"fallback_reason,omitempty"`
	AppliedQuirkIDs       []string          `json:"applied_quirk_ids,omitempty"`
	QuirkRegistryRevision string            `json:"quirk_registry_revision,omitempty"`
	OutputContextID       string            `json:"output_context_id,omitempty"`
	Diagnostics           map[string]string `json:"diagnostics"`
}

type StreamV3 struct {
	URL              string              `json:"url" format:"uri-reference"`
	Protocol         StreamProtocolV3    `json:"protocol"`
	Container        string              `json:"container,omitempty"`
	MIMEType         string              `json:"mime_type,omitempty"`
	Headers          map[string]string   `json:"headers"`
	HeaderRefresh    HeaderRefreshModeV3 `json:"header_refresh"`
	HeaderRefreshURL string              `json:"header_refresh_url,omitempty" format:"uri-reference"`
	// ParallelRangeURL is where a client that negotiated
	// parallel_range_origin_v1 may read the file's byte ranges over several
	// connections: the same stream on the admin's media origin, the stream URL
	// itself (relative to the API root, as URL is), or the proxy node's own
	// URL. It authorizes itself; the client uses it as given and adds no
	// account token. Absent, the client reads URL as before.
	ParallelRangeURL string `json:"parallel_range_url,omitempty" format:"uri-reference"`
}

type TimelineV3 struct {
	SourceStartSeconds     float64  `json:"source_start_seconds"`
	StreamOriginSeconds    float64  `json:"stream_origin_seconds"`
	PlayerStartSeconds     float64  `json:"player_start_seconds"`
	TimelineOffsetSeconds  float64  `json:"timeline_offset_seconds"`
	SeekWindowStartSeconds *float64 `json:"seek_window_start_seconds,omitempty"`
	SeekWindowEndSeconds   *float64 `json:"seek_window_end_seconds,omitempty"`
	CanSeekAnywhere        bool     `json:"can_seek_anywhere"`
	SeekRestoration        string   `json:"seek_restoration"`
}

type EffectiveRecipeV3 struct {
	VideoCodec       string `json:"video_codec,omitempty"`
	VideoSampleEntry string `json:"video_sample_entry,omitempty"`
	// SegmentContainer is "mpegts" on an HLS copy remux packaged as MPEG-TS
	// because the client's hls delivery listed hls_copy_mpegts_v1. Such a
	// plan has no video_sample_entry, which only fragmented MP4 carries.
	// Absent means the server's default packaging.
	SegmentContainer string   `json:"segment_container,omitempty"`
	AudioCodec       string   `json:"audio_codec,omitempty"`
	Width            *int     `json:"width,omitempty"`
	Height           *int     `json:"height,omitempty"`
	FrameRate        *float64 `json:"frame_rate,omitempty"`
	BitrateKbps      *int     `json:"bitrate_kbps,omitempty"`
	DynamicRange     string   `json:"dynamic_range,omitempty"`
	AudioChannels    *int     `json:"audio_channels,omitempty"`
	AudioLayout      string   `json:"audio_layout,omitempty"`
}

type SourceDescriptorV3 struct {
	MediaFileID int `json:"media_file_id"`
	// DurationSeconds is the full runtime of this source, independent of where
	// the delivery's timeline is anchored: never `total - source_start`, and
	// never adjusted by timeline_offset_seconds.
	//
	// Absent means the server does not know the runtime. It is omitted rather
	// than sent as null: clients that coerce null to a numeric default would
	// read it as zero, which is the value this field exists to stop them
	// inventing. A client must not substitute the playback engine's reported
	// duration for it — on an HLS copy remux the engine reports the length
	// produced so far, not the runtime.
	DurationSeconds *float64 `json:"duration_seconds,omitempty"`
	Container       string   `json:"container,omitempty"`
	VideoCodec      string   `json:"video_codec,omitempty"`
	VideoProfile    string   `json:"video_profile,omitempty"`
	VideoLevel      int      `json:"video_level,omitempty"`
	BitDepth        int      `json:"bit_depth,omitempty"`
	ColorRange      string   `json:"color_range,omitempty"`
	Width           int      `json:"width,omitempty"`
	Height          int      `json:"height,omitempty"`
	FrameRate       float64  `json:"frame_rate,omitempty"`
	BitrateKbps     int      `json:"bitrate_kbps,omitempty"`
	DynamicRange    string   `json:"dynamic_range,omitempty"`
	HDR10Plus       bool     `json:"hdr10_plus"`
	DVProfile       int      `json:"dolby_vision_profile,omitempty"`
	DVLevel         int      `json:"dolby_vision_level,omitempty"`
	DVBLCompatID    int      `json:"dv_bl_compat_id,omitempty"`
	// DVBaseLayerProven is true only when the scan recorded a Dolby Vision
	// configuration record, an explicit compatibility id, and a present base
	// layer. A legacy or contradictory row keeps the numeric id but cannot
	// prove a decodable compatible base signal.
	DVBaseLayerProven  bool               `json:"dv_base_layer_proven,omitempty"`
	DVEnhancementLayer EnhancementLayerV3 `json:"dv_enhancement_layer"`
	AudioCodec         string             `json:"audio_codec,omitempty"`
	AudioChannels      int                `json:"audio_channels,omitempty"`
	AudioLayout        string             `json:"audio_layout,omitempty"`
	// VideoCopyUnsafe marks an H.264 source whose copy-safety verdict is
	// unsafe: the scan found picture parameter sets redefined in-band with
	// conflicting content, which strict decoders fail whether copied or played
	// as is, or a synchronous scan could not finish. Streaming plans it like
	// any other source and leaves it to recovery, except that web clients
	// with strict decoders get the encode on the first plan; downloads, which
	// cannot recover, never remux it.
	VideoCopyUnsafe bool `json:"video_copy_unsafe,omitempty"`
	// videoMaxDecPicBuffering is the decoded picture buffer an HEVC source's
	// sequence parameter set declares, 0 when unknown. It is a planner input
	// read from the file on every plan, unexported so it stays off the wire.
	videoMaxDecPicBuffering int
	// xheAAC marks AAC audio in the xHE-AAC profile (see isXHEAACTrack), a
	// planner input kept off the wire in the same way.
	xheAAC bool
}

type VideoClaimsV3 struct {
	HDR10             bool   `json:"hdr10"`
	HDR10Plus         bool   `json:"hdr10_plus"`
	HLG               bool   `json:"hlg"`
	DolbyVision       bool   `json:"dolby_vision"`
	DolbyVisionReason string `json:"dolby_vision_reason,omitempty"`
}

type AudioClaimsV3 struct {
	Codec          string `json:"codec,omitempty"`
	Passthrough    bool   `json:"passthrough"`
	AtmosPreserved bool   `json:"atmos_preserved"`
	DTSVariant     string `json:"dts_variant,omitempty"`
	Reason         string `json:"reason,omitempty"`
}

type SubtitleClaimsV3 struct {
	ASSStylingPreserved bool   `json:"ass_styling_preserved"`
	BitmapOverlay       bool   `json:"bitmap_overlay"`
	BitmapSidecar       bool   `json:"bitmap_sidecar"`
	Reason              string `json:"reason,omitempty"`
}

type ValidationClaimsV3 struct {
	Video     VideoClaimsV3    `json:"video"`
	Audio     AudioClaimsV3    `json:"audio"`
	Subtitles SubtitleClaimsV3 `json:"subtitles"`
}

type SubtitleArtifactV3 struct {
	URL                 string  `json:"url" format:"uri-reference"`
	MIMEType            string  `json:"mime_type"`
	Format              string  `json:"format"`
	TimingOriginSeconds float64 `json:"timing_origin_seconds"`
}

// EmbeddedSubtitleV3 selects a track in the unmodified media source. The
// container identifier is canonical decimal when the probe supplies one.
type EmbeddedSubtitleV3 struct {
	StreamIndex      int    `json:"stream_index"`
	ContainerTrackID string `json:"container_track_id,omitempty"`
}

// HLSSubtitleRenditionV3 places the selected subtitle inside the plan's HLS
// presentation: the stream URL is a multivariant playlist whose SUBTITLES
// group GroupID holds the track as a WebVTT rendition named Name, segmented
// on the video's own timeline. Index is set when the group lists every
// embedded text track (hls_subtitle_renditions_all_v1).
type HLSSubtitleRenditionV3 struct {
	GroupID  string `json:"group_id"`
	Name     string `json:"name"`
	Format   string `json:"format"`
	MIMEType string `json:"mime_type"`
	Index    int    `json:"index,omitempty" minimum:"1" doc:"1-based position of the rendition in its SUBTITLES group, set when the group lists every embedded text track (hls_subtitle_renditions_all_v1); equal to the selected inventory row's hls_rendition.index"`
}

// SubtitleInventoryHLSRenditionV3 places an inventory row's track in the
// plan's HLS presentation, under hls_subtitle_renditions_all_v1: the
// EXT-X-MEDIA of group GroupID named Name, at 1-based position Index in the
// group (Roku names it webvtt/<index>).
type SubtitleInventoryHLSRenditionV3 struct {
	GroupID string `json:"group_id" doc:"The rendition's EXT-X-MEDIA GROUP-ID"`
	Name    string `json:"name" doc:"The rendition's EXT-X-MEDIA NAME, unique in the group"`
	Index   int    `json:"index" minimum:"1" doc:"1-based position of the rendition in its group, in inventory order"`
}

type SubtitleDecisionV3 struct {
	Embedded *EmbeddedSubtitleV3 `json:"embedded,omitempty"`
	// HLSRendition is the selected track carried in the HLS stream itself,
	// mutually exclusive with Embedded and Artifact. It is published only to
	// clients that negotiated hls_subtitle_renditions_v1.
	HLSRendition *HLSSubtitleRenditionV3 `json:"hls_rendition,omitempty"`
	Mode         SubtitleModeV3          `json:"mode"`
	TrackID      string                  `json:"track_id,omitempty"`
	// Artifact is the selected sidecar, mutually exclusive with Embedded. It exists only under
	// SubtitleRenderV3 and SubtitleConvertV3; SubtitleOffV3 and
	// SubtitleBurnInV3 have no client-fetchable artifact and must publish none,
	// including on a plan derived from an earlier plan of the same session.
	// SubtitleOffV3 carries no TrackID either. Inventory URLs are independent
	// of the selection and stay published in every mode.
	Artifact *SubtitleArtifactV3 `json:"artifact,omitempty"`
	// Inventory is the complete, gap-free combined-ordinal subtitle track list
	// for the effective source. It is authoritative: a client selects a track
	// by echoing an entry's track_id or combined_index and never derives an
	// ordinal by counting, summing track arrays, or taking max(index)+1.
	Inventory []SubtitleInventoryItemV3 `json:"inventory"`
}

type TransformationV3 struct {
	Name            string   `json:"name"`
	Executor        string   `json:"executor"`
	RecipeVersion   string   `json:"recipe_version"`
	ValidatedClaims []string `json:"validated_claims"`
}

type AppliedQuirkV3 struct {
	ID               string `json:"id"`
	RegistryRevision string `json:"registry_revision"`
	Action           string `json:"action"`
	Reason           string `json:"reason,omitempty"`
}

type DegradationWarningV3 struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// QualityOriginalV3 labels the source entry of the frozen v1 quality menu.
// As a quality preference it is a legacy alias of "auto", which already
// preserves the source whenever the device can play it. Distinct from
// OriginalLanguageSentinel, which selects a track's original language.
const QualityOriginalV3 = "original"

// QualityAutoV3 is the default quality preference: preserve the source unless
// the device, a bandwidth cap, or the server rules it out.
const QualityAutoV3 = "auto"

// Compound ladder rung labels pin a bitrate as well as a resolution class.
// The plain resolution labels remain valid for stored/default preferences;
// menu selections use these explicit variants so every visible entry has
// unambiguous quality semantics, including at the source's own resolution.
const (
	QualityRung2160pHighV3   = "2160p-high"
	QualityRung2160pMediumV3 = "2160p-medium"
	QualityRung2160pLowV3    = "2160p-low"
	QualityRung1080pHighV3   = "1080p-high"
	QualityRung1080pMediumV3 = "1080p-medium"
	QualityRung1080pLowV3    = "1080p-low"
	QualityRung720pHighV3    = "720p-high"
	QualityRung720pMediumV3  = "720p-medium"
	QualityRung720pLowV3     = "720p-low"
	QualityRung480pLowV3     = "480p-low"
	QualityRung360pV3        = "360p"
)

// AvailableQualityV3 is one server-ladder rung valid for this source and
// client, published on the plan so clients can render a quality menu without
// owning a bitrate table. The QualityOriginalV3 entry preserves the source
// and is published on v1 only; DisplayName gives compound rungs their
// human-facing High/Medium/Low label.
type AvailableQualityV3 struct {
	Label           string `json:"label"`
	DisplayName     string `json:"display_name,omitempty"`
	Height          int    `json:"height,omitempty"`
	BitrateKbps     int    `json:"bitrate_kbps,omitempty"`
	PreservesSource bool   `json:"preserves_source"`
}

type BandwidthLimitV3 struct {
	Kbps      int    `json:"kbps"`
	Source    string `json:"source"`
	ExpiresAt string `json:"expires_at"`
}

type PlanV3 struct {
	BandwidthLimit  *BandwidthLimitV3 `json:"bandwidth_limit,omitempty"`
	ProtocolVersion int               `json:"protocol_version"`
	PlanID          string            `json:"plan_id"`
	// PlanAttemptKey is the server-computed opaque loop-prevention token for
	// this plan. Clients store the keys of attempted plans and echo them in
	// attempted_plan_keys on replan; they never compute keys themselves.
	PlanAttemptKey         string                 `json:"plan_attempt_key"`
	SessionID              string                 `json:"session_id,omitempty"`
	ExpiresAt              string                 `json:"expires_at,omitempty"`
	Delivery               DeliveryV3             `json:"delivery"`
	Stream                 StreamV3               `json:"stream"`
	Timeline               TimelineV3             `json:"timeline"`
	SelectedTracks         SelectedTracksV3       `json:"selected_tracks"`
	EffectiveRecipe        EffectiveRecipeV3      `json:"effective_recipe"`
	Claims                 ValidationClaimsV3     `json:"claims"`
	Subtitle               SubtitleDecisionV3     `json:"subtitle"`
	Transformations        []TransformationV3     `json:"transformations"`
	AppliedQuirks          []AppliedQuirkV3       `json:"applied_quirks"`
	RuntimeCorrections     []string               `json:"runtime_corrections"`
	AvailableQualities     []AvailableQualityV3   `json:"available_qualities"`
	DegradationWarnings    []DegradationWarningV3 `json:"degradation_warnings"`
	DecisionReason         string                 `json:"decision_reason"`
	RequestedMediaFileID   int                    `json:"requested_media_file_id"`
	EffectiveMediaFileID   int                    `json:"effective_media_file_id"`
	Source                 SourceDescriptorV3     `json:"source"`
	SubtitleFidelityPolicy string                 `json:"subtitle_fidelity_policy"`
	// ActiveQuality is the AvailableQualities label this plan delivers, or
	// empty when it delivers none of them (see activeQualityV3). Published
	// on /api/v2 only, under FeaturePlanActiveQualityV3.
	ActiveQuality string `json:"active_quality,omitempty"`
	// MediaTransport is the transport the plan's media uses, regular or direct.
	// Published on /api/v2 only.
	MediaTransport string `json:"media_transport,omitempty"`
}

type TerminalV3 struct {
	Reason    string `json:"reason"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
}

type DecisionResponseV3 struct {
	ProtocolVersion int               `json:"protocol_version"`
	ServerFeatures  []string          `json:"server_features"`
	Outcome         DecisionOutcomeV3 `json:"outcome"`
	SessionID       string            `json:"session_id,omitempty"`
	PlaybackPlan    *PlanV3           `json:"playback_plan,omitempty"`
	Terminal        *TerminalV3       `json:"terminal,omitempty"`
}

type CapabilityResponseV3 struct {
	Enabled          bool               `json:"enabled"`
	ProtocolVersions []int              `json:"protocol_versions"`
	Features         []string           `json:"features"`
	Deliveries       []DeliveryV3       `json:"deliveries"`
	Transformations  []TransformationV3 `json:"transformations"`
	Reason           string             `json:"reason,omitempty"`
}

var boundedIdentifierV3 = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{7,127}$`)

func (r *StartRequestV3) NormalizeAndValidate() ([]DegradationWarningV3, error) {
	if r.ProtocolVersion != ProtocolV3 {
		return nil, fmt.Errorf("protocol_version must be %d", ProtocolV3)
	}
	if r.FileID <= 0 || strings.TrimSpace(r.ProfileID) == "" {
		return nil, errors.New("file_id and profile_id are required")
	}
	if !boundedIdentifierV3.MatchString(r.PlaybackAttemptID) {
		return nil, errors.New("playback_attempt_id is invalid")
	}
	if r.ClientPlaybackContext.ProtocolVersion != ProtocolV3 {
		return nil, errors.New("client_playback_context.protocol_version must be 3")
	}
	if r.StartPosition != nil && (!isFiniteV3(*r.StartPosition) || *r.StartPosition < 0 || *r.StartPosition > 31_536_000) {
		return nil, errors.New("start_position is outside the supported range")
	}
	if r.ProgressPersistence == "" {
		r.ProgressPersistence = ProgressPersistenceServerV3
	}
	if r.ProgressPersistence != ProgressPersistenceServerV3 && r.ProgressPersistence != ProgressPersistenceClientV3 {
		return nil, errors.New("progress_persistence is invalid")
	}
	if r.ProgressPersistence == ProgressPersistenceClientV3 && r.StartPosition == nil {
		return nil, errors.New("start_position is required when progress_persistence is client")
	}
	// An omitted origin stays omitted: the stored request of a client that
	// does not send one has no such member.
	if r.Origin != "" && r.Origin != PlayOriginLibraryV3 && r.Origin != PlayOriginTVV3 {
		return nil, errors.New("origin is invalid")
	}
	// A channel plays a file from wherever the schedule is, so its position
	// is not a place the viewer chose to stop: a TV play must not write one
	// as the title's resume point. The request has to say so itself, so a
	// client that forgets learns it here and not from its Continue Watching.
	if r.Origin == PlayOriginTVV3 && r.ProgressPersistence != ProgressPersistenceClientV3 {
		return nil, errors.New("progress_persistence must be client when origin is tv")
	}
	if err := validateBufferingQualityV3(r.ClientFeatures, r.BandwidthEstimateSource, r.LearnedLimit, r.BandwidthEstimateKbps, r.ObservedThroughputKbps); err != nil {
		return nil, err
	}
	if err := validateOptionalBoundedIntV3(r.BandwidthEstimateKbps, 100, 1_000_000, "bandwidth_estimate_kbps"); err != nil {
		return nil, err
	}
	if err := validateOptionalBoundedIntV3(r.ObservedThroughputKbps, 100, 1_000_000, "observed_throughput_kbps"); err != nil {
		return nil, err
	}
	if err := validateOptionalBoundedIntV3(r.BandwidthCapKbps, 100, 1_000_000, "bandwidth_cap_kbps"); err != nil {
		return nil, err
	}
	if err := validateMediaTransportV3(r.MediaTransport); err != nil {
		return nil, err
	}
	if r.SubtitleFidelityPreference != SubtitleFidelityPreserveV3 && r.SubtitleFidelityPreference != SubtitleFidelityCompatibleV3 {
		return nil, errors.New("subtitle_fidelity_preference is invalid")
	}
	if len(r.ClientFeatures) > 64 {
		return nil, errors.New("client_features exceeds supported size")
	}
	for _, feature := range r.ClientFeatures {
		if len(feature) > 128 {
			return nil, errors.New("client feature exceeds supported size")
		}
	}
	if err := validateCapabilitiesV3(&r.Capabilities, &r.ClientPlaybackContext, r.ClientFeatures); err != nil {
		return nil, err
	}
	if err := validateTrackPairV3(r.FileID, "audio", r.AudioTrackID, r.AudioTrackIndex); err != nil {
		return nil, err
	}
	if err := validateTrackPairV3(r.FileID, "subtitle", r.SubtitleTrackID, r.SubtitleTrackIndex); err != nil {
		return nil, err
	}
	quality, changed := NormalizeQualityV3(r.QualityPreference)
	r.QualityPreference = quality
	if changed {
		return []DegradationWarningV3{{Code: "quality_preference_normalized", Message: "Unknown quality preference was normalized to auto."}}, nil
	}
	return nil, nil
}

func NormalizeQualityV3(value string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", QualityAutoV3, QualityOriginalV3, "source", "max":
		return QualityAutoV3, false
	case "2160p", "4k", "uhd":
		return "2160p", false
	case "1080p", "fhd":
		return "1080p", false
	case "720p", "hd":
		return "720p", false
	case "480p", "sd":
		return "480p", false
	default:
		if rung, ok := ladderRungForLabelV3(value); ok {
			return rung.Label, false
		}
		return "auto", true
	}
}

func (r *ReplanRequestV3) Validate() error {
	if r == nil {
		return errors.New("replan request is required")
	}
	if r.ProtocolVersion != ProtocolV3 || !boundedIdentifierV3.MatchString(r.PlaybackAttemptID) || !boundedIdentifierV3.MatchString(r.ReplanRequestID) {
		return errors.New("invalid replan identity")
	}
	if len(r.FailedPlanID) < 8 || len(r.FailedPlanID) > 128 || len(r.PlanAttemptID) < 8 || len(r.PlanAttemptID) > 128 || len(r.PlanAttemptKey) < 8 || len(r.PlanAttemptKey) > 128 || !strings.HasPrefix(r.PlanAttemptKey, "v3:") || r.AttemptCount < 1 || r.AttemptCount > 8 {
		return errors.New("invalid replan attempt")
	}
	if len(r.AttemptedPlanKeys) > 16 || len(r.Failure.Classification) > 64 || len(r.Failure.Message) > 512 || len(r.Failure.DecoderName) > 128 || !isFiniteV3(r.PositionSeconds) || r.PositionSeconds < 0 || r.PositionSeconds > 31_536_000 {
		return errors.New("replan bounds exceeded")
	}
	if len(r.LocalMutations) > 8 {
		return errors.New("local_mutations exceeds supported size")
	}
	for _, mutation := range r.LocalMutations {
		if mutation == "" || len(mutation) > 64 {
			return errors.New("invalid local mutation")
		}
	}
	if err := validateBufferingQualityV3(r.ClientFeatures, r.BandwidthEstimateSource, r.LearnedLimit, r.BandwidthEstimateKbps, r.ObservedThroughputKbps); err != nil {
		return err
	}
	if err := validateOptionalBoundedIntV3(r.BandwidthEstimateKbps, 100, 1_000_000, "bandwidth_estimate_kbps"); err != nil {
		return err
	}
	if err := validateOptionalBoundedIntV3(r.ObservedThroughputKbps, 100, 1_000_000, "observed_throughput_kbps"); err != nil {
		return err
	}
	if err := validateOptionalBoundedIntV3(r.BandwidthCapKbps, 100, 1_000_000, "bandwidth_cap_kbps"); err != nil {
		return err
	}
	if err := validateMediaTransportV3(r.MediaTransport); err != nil {
		return err
	}
	if err := validateSelectedTrackIdentityV3("audio", r.SelectedTracks.Audio); err != nil {
		return err
	}
	if err := validateSelectedTrackIdentityV3("subtitle", r.SelectedTracks.Subtitle); err != nil {
		return err
	}
	switch r.EffectiveOperation() {
	case ReplanOperationFailureRecoveryV3, ReplanOperationSeekFailureRecoveryV3:
		if r.Failure.Classification == "" {
			return errors.New("failure recovery requires a failure classification")
		}
	case ReplanOperationSeekReanchorV3:
		// An exact seek reanchor is a timeline operation, not a failed recipe.
		// Classification remains accepted for older callers but is not required
		// and never selects seek semantics.
	case ReplanOperationTrackChangeV3:
		// A user track change is not a failure; no classification is required.
		if r.Failure != (FailureV3{}) {
			return errors.New("track_change must not include failure")
		}
	case ReplanOperationQualityChangeV3:
		// A user quality change is not a failure either, but it must actually
		// name the wanted rung: an empty preference would silently mean "auto",
		// which is a different user intent than the menu selection this
		// operation models.
		if strings.TrimSpace(r.QualityPreference) == "" {
			return errors.New("quality_change requires a quality_preference")
		}
		if r.Failure != (FailureV3{}) {
			return errors.New("quality_change must not include failure")
		}
	case ReplanOperationOutputChangeV3:
		// Output capability refreshes are intent changes, not route failures.
		if r.Failure != (FailureV3{}) {
			return errors.New("output_change must not include failure")
		}
	default:
		return errors.New("invalid replan operation")
	}
	for _, key := range r.AttemptedPlanKeys {
		if len(key) > 128 || !strings.HasPrefix(key, "v3:") {
			return errors.New("invalid attempted plan key")
		}
	}
	if len(r.ClientFeatures) > 64 {
		return errors.New("client_features exceeds supported size")
	}
	for _, feature := range r.ClientFeatures {
		if len(feature) > 128 {
			return errors.New("client feature exceeds supported size")
		}
	}
	return validateCapabilitiesV3(&r.Capabilities, &r.ClientPlaybackContext, r.ClientFeatures)
}

func validateSelectedTrackIdentityV3(kind string, track *TrackIdentityV3) error {
	if track == nil {
		return nil
	}
	if len(track.ID) > 128 {
		return fmt.Errorf("%s track id exceeds supported size", kind)
	}
	if track.Index != nil && (*track.Index < 0 || *track.Index > 10_000) {
		return fmt.Errorf("%s track index is invalid", kind)
	}
	return nil
}

// validateCapabilitiesV3 validates and normalizes the shared capability
// payload. features carries the request's top-level client_features — the
// only feature-advertisement location in the contract.
func validateCapabilitiesV3(c *ClientCodecCapabilitiesV3, ctx *ClientPlaybackContextV3, features []string) error {
	if err := normalizeAndValidateVideoCapabilitiesV3(c, features); err != nil {
		return err
	}
	if !validCapabilityEvidenceV3(c.AudioEvidence) {
		return errors.New("audio_evidence is required and must be exact, platform_attested, or declared")
	}
	if len(c.CodecsVideo) > 64 || len(c.CodecsVideoHardware) > 64 || len(c.CodecsAudio) > 64 || len(c.Containers) > 64 || len(c.VideoDecode) > 64 || len(ctx.Deliveries) > 16 || len(ctx.Device.Platform) > 32 || len(ctx.FormFactor) > 32 {
		return errors.New("capability list exceeds supported size")
	}
	// Version, build, and channel are diagnostic labels, so an over-long value is
	// worth clamping and never worth refusing playback over. The header route
	// (X-Silo-Client-Version / -Build / -Channel) clamps with the same helper; rejecting
	// here would mean the same string plays from a header and 400s from the
	// body.
	ctx.AppVersion = normalizeClientMetadataValue(ctx.AppVersion, 64)
	ctx.AppBuild = normalizeClientMetadataValue(ctx.AppBuild, 64)
	ctx.AppChannel = normalizeClientMetadataValue(ctx.AppChannel, 32)
	deviceValues := []string{
		ctx.Device.OSVersion, ctx.Device.Manufacturer, ctx.Device.Model,
		ctx.Output.CurrentSink, ctx.Output.SinkType, ctx.Output.OutputContextID,
	}
	for _, value := range deviceValues {
		if len(value) > 128 {
			return errors.New("device capability value exceeds supported size")
		}
	}
	if len(ctx.Device.PlatformDetails) > 16 {
		return errors.New("platform_details exceeds supported size")
	}
	for key, value := range ctx.Device.PlatformDetails {
		if key == "" || len(key) > 128 || len(value) > 128 {
			return errors.New("platform_details entry exceeds supported size")
		}
	}
	for _, values := range [][]string{c.CodecsAudio, c.Containers} {
		for i := range values {
			values[i] = strings.ToLower(strings.TrimSpace(values[i]))
			if len(values[i]) > 128 {
				return errors.New("capability value exceeds supported size")
			}
		}
	}
	for _, hdr := range []*HDRCapabilitiesV3{c.HDRDetails, ctx.Output.HDRDetails} {
		if err := validateHDRCapabilitiesV3(hdr); err != nil {
			return err
		}
	}
	if display := ctx.Output.Display; display != nil {
		display.HDREvidence = strings.ToLower(strings.TrimSpace(display.HDREvidence))
		switch display.HDREvidence {
		case OutputHDREvidenceExactV3, OutputHDREvidenceUnknownV3:
		default:
			return errors.New("output display hdr_evidence must be exact or unknown")
		}
		if len(display.DisplayID) > 64 {
			return errors.New("output display id exceeds supported size")
		}
		if err := validateHDRCapabilitiesV3(display.HDRTypes); err != nil {
			return err
		}
		// An exact display record is the raw panel fact; output.hdr_details
		// is supposed to be its intersection with the decoder. Reject a
		// contradiction where hdr_details claims a range the panel does not
		// carry rather than let planning pick whichever one it reads first.
		if display.HDREvidence == OutputHDREvidenceExactV3 && ctx.Output.HDRDetails != nil {
			panel := display.HDRTypes
			if panel == nil {
				panel = &HDRCapabilitiesV3{}
			}
			out := ctx.Output.HDRDetails
			if out.HDR10 && !panel.HDR10 || out.HDR10Plus && !panel.HDR10Plus || out.HLG && !panel.HLG {
				return errors.New("output hdr_details claims a range the exact display record does not carry")
			}
			for _, profile := range out.DolbyVisionProfiles {
				if !containsIntV3(panel.DolbyVisionProfiles, profile) {
					return errors.New("output hdr_details claims a dolby vision profile the exact display record does not carry")
				}
			}
			// Numeric bounds are ceilings: hdr_details may be tighter than
			// the panel (the decoder narrows it) but never looser.
			if boundExceedsV3(out.HDR10MaxWidth, panel.HDR10MaxWidth) || boundExceedsV3(out.HDR10MaxHeight, panel.HDR10MaxHeight) ||
				boundExceedsFloatV3(out.HDR10MaxFrameRate, panel.HDR10MaxFrameRate) || boundExceedsV3(out.HDR10MaxBitrateKbps, panel.HDR10MaxBitrateKbps) {
				return errors.New("output hdr_details hdr10 limits exceed the exact display record")
			}
			for _, capability := range out.DolbyVisionProfileLevels {
				for _, panelCapability := range panel.DolbyVisionProfileLevels {
					if panelCapability.Profile == capability.Profile && capability.MaxLevel > panelCapability.MaxLevel {
						return errors.New("output hdr_details dolby vision level exceeds the exact display record")
					}
				}
			}
		}
	}
	for name, delivery := range ctx.Deliveries {
		if len(name) > 64 || len(delivery.Containers) > 64 || len(delivery.VideoCodecs) > 64 || len(delivery.AudioDecodeCodecs) > 64 || len(delivery.AudioPassthroughCodecs) > 64 || len(delivery.Features) > 64 || len(delivery.ValidatedClaims) > 64 || len(delivery.Transformations) > 16 {
			return errors.New("delivery capability exceeds supported size")
		}
		if err := validateHDRCapabilitiesV3(delivery.HDRDetails); err != nil {
			return err
		}
		if len(delivery.MaxChannelsByCodec) > 32 {
			return errors.New("delivery capability exceeds supported size")
		}
		if len(delivery.MaxChannelsByCodec) > 0 {
			byCodec := make(map[string]int, len(delivery.MaxChannelsByCodec))
			for codec, channels := range delivery.MaxChannelsByCodec {
				codec = normalizeCodecV3(codec)
				if codec == "" || len(codec) > 64 || channels > 64 {
					return errors.New("invalid delivery max_channels_by_codec")
				}
				// Spellings that name one codec keep the lowest ceiling; a
				// ceiling beats an unset value (zero or less).
				if existing, seen := byCodec[codec]; !seen || channels > 0 && (existing <= 0 || channels < existing) {
					byCodec[codec] = channels
				}
			}
			delivery.MaxChannelsByCodec = byCodec
			ctx.Deliveries[name] = delivery
		}
		if err := validateBLCompatibilityIDsV3(delivery.DV8BaseLayerCompatibilityIDs); err != nil {
			return err
		}
		for _, values := range [][]string{delivery.Containers, delivery.VideoCodecs, delivery.AudioDecodeCodecs, delivery.AudioPassthroughCodecs, delivery.Features, delivery.ValidatedClaims} {
			for _, value := range values {
				if len(value) > 64 {
					return errors.New("delivery capability value exceeds supported size")
				}
			}
		}
		if len(delivery.Subtitles.NativeEmbedded) > 16 {
			return errors.New("native subtitle capability list exceeds supported size")
		}
		for i := range delivery.Subtitles.NativeEmbedded {
			native := &delivery.Subtitles.NativeEmbedded[i]
			native.Container = strings.ToLower(strings.TrimSpace(native.Container))
			if native.Container == "" || len(native.Container) > 32 || len(native.Codecs) == 0 || len(native.Codecs) > 32 {
				return errors.New("invalid native subtitle capability")
			}
			if native.TrackIdentity != subtitleIdentityFFmpegV3 && native.TrackIdentity != subtitleIdentityContainerV3 {
				return errors.New("invalid native subtitle track identity")
			}
			for j, codec := range native.Codecs {
				if strings.TrimSpace(codec) == "" || len(codec) > 64 {
					return errors.New("invalid native subtitle codec")
				}
				native.Codecs[j] = normalizeNativeSubtitleCodecV3(codec)
			}
			// Only the shape is validated: a value this server does not know
			// disables its entry during planning instead of failing a request
			// that a newer client may legitimately send.
			if len(native.Limitations) > 16 {
				return errors.New("native subtitle limitation list exceeds supported size")
			}
			for j, limitation := range native.Limitations {
				limitation = strings.ToLower(strings.TrimSpace(limitation))
				if limitation == "" || len(limitation) > 64 {
					return errors.New("invalid native subtitle limitation")
				}
				native.Limitations[j] = limitation
			}
		}
		seenTransformations := make(map[string]struct{}, len(delivery.Transformations))
		for i := range delivery.Transformations {
			transformation := &delivery.Transformations[i]
			transformation.Name = strings.ToLower(strings.TrimSpace(transformation.Name))
			transformation.Executor = strings.ToLower(strings.TrimSpace(transformation.Executor))
			transformation.RecipeVersion = strings.TrimSpace(transformation.RecipeVersion)
			if transformation.Name == "" || len(transformation.Name) > 64 ||
				(transformation.Executor != "client" && transformation.Executor != "server") ||
				transformation.RecipeVersion == "" || len(transformation.RecipeVersion) > 32 ||
				len(transformation.ValidatedClaims) > 32 {
				return errors.New("invalid delivery transformation capability")
			}
			if transformation.Executor == ExecutorClientV3 {
				if !delivery.Enabled || !delivery.SupportedOnDevice || !HasFeatureV3(features, FeatureClientVideoTransforms) {
					return errors.New("client transformation capability is not enabled")
				}
			}
			key := transformation.Executor + ":" + transformation.Name + ":" + transformation.RecipeVersion
			if _, exists := seenTransformations[key]; exists {
				return errors.New("duplicate delivery transformation capability")
			}
			seenTransformations[key] = struct{}{}
			for _, claim := range transformation.ValidatedClaims {
				if len(claim) > 128 {
					return errors.New("transformation claim exceeds supported size")
				}
			}
		}
		ctx.Deliveries[name] = delivery
	}
	for _, passthrough := range []*AudioPassthroughV3{c.AudioPassthrough, ctx.Output.AudioPassthrough} {
		if passthrough == nil {
			continue
		}
		if len(passthrough.PassthroughCodecs) > 64 || len(passthrough.Entries) > 64 || passthrough.MaxChannels < 0 || passthrough.MaxChannels > 64 {
			return errors.New("audio passthrough capability exceeds supported size")
		}
		for _, entry := range passthrough.Entries {
			if len(entry.Codec) > 64 || len(entry.ChannelCounts) > 32 || len(entry.Layouts) > 32 {
				return errors.New("audio passthrough entry exceeds supported size")
			}
		}
	}
	return nil
}

func validateHDRCapabilitiesV3(hdr *HDRCapabilitiesV3) error {
	if hdr == nil {
		return nil
	}
	if hdr.HDR10MaxWidth < 0 || hdr.HDR10MaxHeight < 0 || hdr.HDR10MaxFrameRate < 0 || hdr.HDR10MaxBitrateKbps < 0 {
		return errors.New("invalid hdr10 capability limit")
	}
	if !hdr.HDR10 && (hdr.HDR10MaxWidth > 0 || hdr.HDR10MaxHeight > 0 || hdr.HDR10MaxFrameRate > 0 || hdr.HDR10MaxBitrateKbps > 0) {
		return errors.New("hdr10 capability limits require hdr10 support")
	}
	if len(hdr.DolbyVisionProfiles) > 16 || len(hdr.DolbyVisionProfileLevels) > 16 {
		return errors.New("dolby vision profile list exceeds supported size")
	}
	seenProfiles := make(map[int]struct{}, len(hdr.DolbyVisionProfileLevels))
	for _, capability := range hdr.DolbyVisionProfileLevels {
		// Profile 0 (dvav.per) is a real, if legacy, profile; MediaTek TV
		// decoders list it alongside the modern ones.
		if capability.Profile < 0 || capability.MaxLevel < 1 || capability.MaxLevel > 13 {
			return errors.New("invalid dolby vision profile level capability")
		}
		if _, exists := seenProfiles[capability.Profile]; exists {
			return errors.New("duplicate dolby vision profile level capability")
		}
		seenProfiles[capability.Profile] = struct{}{}
		if err := validateBLCompatibilityIDsV3(capability.BLCompatibilityIDs); err != nil {
			return err
		}
	}
	return nil
}

// validateBLCompatibilityIDsV3 checks a list of Dolby Vision base-layer
// compatibility ids: at most 16, each 0-15, none repeated.
func validateBLCompatibilityIDsV3(ids []int) error {
	if len(ids) > 16 {
		return errors.New("dolby vision base-layer compatibility list exceeds supported size")
	}
	seen := make(map[int]struct{}, len(ids))
	for _, id := range ids {
		if id < 0 || id > 15 {
			return errors.New("invalid dolby vision base-layer compatibility id")
		}
		if _, exists := seen[id]; exists {
			return errors.New("duplicate dolby vision base-layer compatibility id")
		}
		seen[id] = struct{}{}
	}
	return nil
}

func validateTrackPairV3(fileID int, kind, id string, index *int) error {
	if len(id) > 128 {
		return fmt.Errorf("%s_track_id exceeds supported size", kind)
	}
	if index != nil && (*index < 0 || *index > 10_000) {
		return fmt.Errorf("%s_track_index is invalid", kind)
	}
	if id == "" || index == nil {
		return nil
	}
	want := TrackIDV3(fileID, kind, *index)
	if id != want {
		return fmt.Errorf("%s track id and index disagree", kind)
	}
	return nil
}

func validateOptionalBoundedIntV3(v *int, min, max int, name string) error {
	if v != nil && (*v < min || *v > max) {
		return fmt.Errorf("%s is outside the supported range", name)
	}
	return nil
}

func isFiniteV3(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

func HasFeatureV3(features []string, wanted string) bool {
	return slices.ContainsFunc(features, func(v string) bool { return strings.EqualFold(strings.TrimSpace(v), wanted) })
}

// AttemptStickyFeaturesV3 lists the client features that are negotiated once,
// at start, and are fixed for the lifetime of the playback attempt. Each of
// them selects a contract the durable plan and its live transport are built
// around rather than a per-plan preference:
//
//   - header_authenticated_media_v1 picks the media security contract. A legacy
//     signed URL from an earlier plan can outlive the plan that minted it, so
//     switching mid-attempt would leave two contracts alive for one session.
//   - authorized_media_origins_v1 selects which origins may serve the attempt's
//     media. The trust set a client honors must not change mid-attempt: a plan
//     that already handed out a proxy origin outlives the replan that would
//     revoke it, so the client would be left holding a URL it no longer trusts.
//   - software_video_decode_v1 widens the direct-play evidence tiers. Dropping
//     it on a replan silently converts a direct route into a transcode and
//     persists that downgrade into the durable normalized request.
//   - subrip_sidecar_v1 picks the representation of every SRT sidecar URL.
//     Switching it mid-attempt would publish one track under two URLs, and a
//     seek reanchor must reproduce the frozen plan's artifact exactly.
//   - hls_subtitle_renditions_v1 decides whether the transcode's stream URL
//     is a multivariant playlist carrying the subtitle or a media playlist
//     beside a sidecar, hls_remux_subtitle_renditions_v1 the same for a copy
//     remux, and hls_subtitle_renditions_all_v1 whether it lists every
//     embedded text track. A reused HLS transport keeps the shape it was
//     built with, so the attempt has to keep the same answer.
//   - paused_timeout_v1 picks which problem the attempt's end answers when it
//     stayed paused too long. The server reads it from the durable normalized
//     request, which a replan rewrites, so a replan that omitted it would
//     turn the client's notice into the legacy answer.
//   - multipart_item_timeline_v1 decides whether a part's progress is saved
//     on its item's whole timeline or not at all. A writer on another replica
//     reads it from the durable normalized request, so a replan that omitted
//     it would stop saving the play partway through.
//
// Stop/start is the explicit boundary for changing any of them.
func AttemptStickyFeaturesV3() []string {
	return []string{FeatureHeaderAuthenticatedMediaV3, FeatureAuthorizedMediaOriginsV3, FeatureSoftwareVideoDecodeV3, FeatureSubripSidecarV3, FeatureMarkerThumbnailsV3, FeatureHLSSubtitleRenditionsV3, FeatureHLSRemuxSubtitleRenditionsV3, FeatureHLSSubtitleRenditionsAllV3, FeaturePausedTimeoutV3, FeatureMultipartItemTimelineV3}
}

// PinAttemptStickyFeaturesV3 returns requested with every attempt-sticky
// feature forced back to the state the start negotiation established: a replan
// can neither add nor remove one, whatever its own client_features list says.
// Non-sticky features are passed through untouched and in order.
func PinAttemptStickyFeaturesV3(requested, negotiated []string) []string {
	sticky := AttemptStickyFeaturesV3()
	pinned := make([]string, 0, len(requested)+len(sticky))
	for _, feature := range requested {
		if slices.ContainsFunc(sticky, func(candidate string) bool {
			return strings.EqualFold(strings.TrimSpace(feature), candidate)
		}) {
			continue
		}
		pinned = append(pinned, feature)
	}
	for _, feature := range sticky {
		if HasFeatureV3(negotiated, feature) {
			pinned = append(pinned, feature)
		}
	}
	return pinned
}

// PinHLSVariableSubstitutionV3 forces hls_variable_substitution_v1 in
// requested's hls delivery back to the state the start negotiated. Like the
// attempt-sticky client features, the playlist form is fixed at start: a
// reused HLS transport keeps serving the form its session was built with, so
// a replan must not record or plan a different one. Stop/start is the
// boundary for changing it.
//
// The decision is the feature's presence in the hls delivery's list,
// whether or not that delivery is currently enabled, because a replan's
// context replaces the durable request's. A replan that omits the hls
// delivery keeps the opt-in on a disabled placeholder entry, which plans
// exactly like an absent one, so a later replan that brings HLS back still
// gets the form the attempt started with.
func PinHLSVariableSubstitutionV3(requested *ClientPlaybackContextV3, negotiated StartRequestV3) {
	pinned := HasFeatureV3(negotiated.ClientPlaybackContext.Deliveries[DeliveryClassHLSV3].Features, FeatureHLSVariableSubstitutionV3)
	delivery, ok := requested.Deliveries[DeliveryClassHLSV3]
	if !ok && !pinned {
		return
	}
	if !ok {
		// The placeholder is persisted, and the schema requires these lists
		// to be arrays, never null.
		delivery = DeliveryCapabilityV3{
			Containers: []string{}, VideoCodecs: []string{}, AudioDecodeCodecs: []string{},
			AudioPassthroughCodecs: []string{}, ValidatedClaims: []string{}, Transformations: []TransformationV3{},
		}
	}
	delivery.Features = WithoutFeatureV3(delivery.Features, FeatureHLSVariableSubstitutionV3)
	if pinned {
		delivery.Features = append(delivery.Features, FeatureHLSVariableSubstitutionV3)
	}
	if requested.Deliveries == nil {
		requested.Deliveries = map[string]DeliveryCapabilityV3{}
	}
	requested.Deliveries[DeliveryClassHLSV3] = delivery
}

func NewTerminalResponseV3(reason, message string, retryable bool) DecisionResponseV3 {
	return DecisionResponseV3{
		ProtocolVersion: ProtocolV3,
		ServerFeatures:  ServerFeaturesV3(),
		Outcome:         OutcomeAdaptationUnavailableV3,
		Terminal:        &TerminalV3{Reason: reason, Message: message, Retryable: retryable},
	}
}

func NewPlanExpiryV3(now time.Time) string { return now.Add(MaxTokenTTL).UTC().Format(time.RFC3339) }

// boundExceedsV3 reports whether an output ceiling is looser than the panel's.
// Zero means "no ceiling declared" on either side.
func boundExceedsV3(output, panel int) bool {
	return panel > 0 && (output == 0 || output > panel)
}

func boundExceedsFloatV3(output, panel float64) bool {
	return panel > 0 && (output == 0 || output > panel)
}

// validateMediaTransportV3 accepts the two closed values and the omitted field.
func validateMediaTransportV3(transport string) error {
	switch transport {
	case "", MediaTransportRegularV3, MediaTransportDirectV3:
		return nil
	}
	return errors.New("invalid media_transport")
}

func validateBufferingQualityV3(features []string, source, limit string, estimate, observed *int) error {
	if source == "" && limit == "" && observed == nil {
		return nil
	}
	if !HasFeatureV3(features, FeatureBufferingQualityV1) {
		return errors.New("buffering_quality_v1 is required for buffering quality fields")
	}
	if source != "" && source != BandwidthEstimateProbeV3 && source != BandwidthEstimateObservedRebufferV3 {
		return errors.New("invalid bandwidth_estimate_source")
	}
	if source != "" && estimate == nil {
		return errors.New("bandwidth_estimate_source requires bandwidth_estimate_kbps")
	}
	if observed != nil && source != BandwidthEstimateObservedRebufferV3 {
		return errors.New("observed_throughput_kbps requires bandwidth_estimate_source observed_rebuffer")
	}
	if limit != "" && limit != LearnedLimitIgnoreV3 && limit != LearnedLimitClearV3 {
		return errors.New("invalid learned_limit")
	}
	return nil
}
