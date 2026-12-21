package jellycompat

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"encoding/json"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/fspath"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/httpstream"
	"github.com/Silo-Server/silo-server/internal/logredact"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/netaccess"
	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/scanner"
	"github.com/Silo-Server/silo-server/internal/streamlocation"
	"github.com/Silo-Server/silo-server/internal/subtitles"
	"github.com/Silo-Server/silo-server/internal/tonemap"
	"github.com/Silo-Server/silo-server/internal/transcodeproxy"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/watchsync"
)

const (
	compatRoutingPolicyUnsatisfiedCode = "RoutingPolicyUnsatisfied"
	compatRouteCapacityUnavailableCode = "RouteCapacityUnavailable"
	compatPlaybackRouteUnboundCode     = "PlaybackRouteUnbound"
)

func compatSourceTargetVideoCodec(source PlaybackMediaSource) string {
	if compatHLSCopiesVideo(source) {
		return compatCopyCodec
	}
	if strings.EqualFold(strings.TrimSpace(source.TargetVideoCodec), compatVideoCodecHEVC) {
		return compatVideoCodecHEVC
	}
	return compatTargetVideoCodec
}

func compatSourceVideoSampleEntry(source PlaybackMediaSource) string {
	if compatSourceTargetVideoCodec(source) == compatVideoCodecHEVC {
		return playback.VideoSampleEntryHVC1
	}
	return ""
}

var errServerBitrateScopeUnavailable = errors.New("stream bitrate policy unavailable")
var errServerBitrateDirectUnavailable = errors.New("direct playback exceeds server bitrate limit")

// compatRouteOutcomeCode maps an unselected route outcome onto the Jellyfin
// error code the client sees. Exhausted capacity is transient and must stay
// distinguishable from a policy conflict no retry can ever satisfy.
func compatRouteOutcomeCode(outcome noderouting.Outcome) string {
	if outcome == noderouting.OutcomeCapacityUnavailable {
		return compatRouteCapacityUnavailableCode
	}
	return compatRoutingPolicyUnsatisfiedCode
}

// compatLocalHLSRouteAllowed reports whether an API-hosted HLS runtime may
// satisfy both halves of the workload's policy. Local execution necessarily
// uses API egress; adopting it must not cross either hard boundary.
func compatLocalHLSRouteAllowed(workload noderouting.Workload, policy config.PlaybackRoutingPolicy) bool {
	policy = config.EffectivePlaybackRoutingPolicy(policy)
	switch workload {
	case noderouting.WorkloadRemux:
		return policy.RemuxExecution != config.PlaybackExecutionWorkerOnly &&
			policy.RemuxEgress != config.PlaybackEgressProxyOnly
	case noderouting.WorkloadVideoTranscode:
		return policy.VideoTranscodeExecution != config.PlaybackExecutionWorkerOnly &&
			policy.VideoTranscodeEgress != config.PlaybackEgressProxyOnly
	default:
		return false
	}
}

// compatWorkerHLSRouteAllowed reports whether the workload may use a pooled
// transcode executor. Its capabilities must not influence planning when the
// API host is the hard execution boundary.
func compatWorkerHLSRouteAllowed(workload noderouting.Workload, policy config.PlaybackRoutingPolicy) bool {
	policy = config.EffectivePlaybackRoutingPolicy(policy)
	switch workload {
	case noderouting.WorkloadRemux:
		return policy.RemuxExecution != config.PlaybackExecutionAPIOnly
	case noderouting.WorkloadVideoTranscode:
		return policy.VideoTranscodeExecution != config.PlaybackExecutionAPIOnly
	default:
		return false
	}
}

// compatChildHLSRouteMatches reports whether a durable recipe has a route
// assignment committed by the master manifest. Child handlers cannot select
// or redirect a route of their own, and this API origin may only serve the
// workload when its committed egress is the API. Execution may legitimately
// change later (for example, during an audio switch), so the current recipe is
// authoritative for its local-versus-worker executor.
func compatChildHLSRouteMatches(source PlaybackMediaSource, recipe *playback.RecipeCard, assignment *playback.NodeRoutingAssignment) bool {
	if recipe == nil || assignment == nil {
		return false
	}
	workload := noderouting.WorkloadRemux
	if !compatHLSCopiesVideo(source) {
		workload = noderouting.WorkloadVideoTranscode
	}
	return assignment.Workload == string(workload) &&
		assignment.Execution != "" &&
		assignment.Egress == string(noderouting.EgressAPI)
}

// compatChildHLSSource is the source a child HLS request names, or else the
// version the play streams. Only the master manifest switches versions.
func compatChildHLSSource(playSession *PlaybackSession, mediaSourceID string) *PlaybackMediaSource {
	return playbackRouteSource(playSession, mediaSourceID, false, false)
}

func (h *PlaybackHandler) requireCompatChildHLSRoute(w http.ResponseWriter, playSession *PlaybackSession, source PlaybackMediaSource) bool {
	if playSession == nil || playSession.Recipe == nil || playSession.RoutingAssignment == nil {
		writeError(w, http.StatusConflict, compatPlaybackRouteUnboundCode, "Request the master manifest before child HLS resources")
		return false
	}
	if playSession.UpstreamPlayMethod != string(playback.PlayTranscode) ||
		playSession.Recipe.SessionID != playSession.UpstreamSessionID || !upstreamServesSource(playSession, source) {
		writeError(w, http.StatusServiceUnavailable, compatRoutingPolicyUnsatisfiedCode, "The child HLS request belongs to an obsolete playback route")
		return false
	}
	if !compatChildHLSRouteMatches(source, playSession.Recipe, playSession.RoutingAssignment) {
		writeError(w, http.StatusServiceUnavailable, compatRoutingPolicyUnsatisfiedCode, "The child HLS request does not match the route bound by the master manifest")
		return false
	}
	return true
}

// Jellyfin Web is sensitive to startup latency. Use shorter compat segments
// than the native global playback default so the first requested HLS chunk and
// the near-head follow-up segments arrive quickly enough for browser playback.
const (
	compatSegmentDuration      = 2
	compatHLSPathSegment       = "hls"
	compatAudioV2PathSegment   = "audio-v2"
	compatRemuxV1PathSegment   = "remux-v1"
	compatRemuxTSV1PathSegment = "remux-ts-v1"
	compatRemuxDVV1PathSegment = "remux-dv-v1"
	compatHEVCV1PathSegment    = "hevc-v1"
)

type compatAudioV2RouteContextKey struct{}
type compatRemuxV1RouteContextKey struct{}
type compatRemuxTSV1RouteContextKey struct{}
type compatRemuxDVV1RouteContextKey struct{}
type compatHEVCV1RouteContextKey struct{}

func withCompatAudioV2Route(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), compatAudioV2RouteContextKey{}, true))
}

func isCompatAudioV2Route(r *http.Request) bool {
	marked, _ := r.Context().Value(compatAudioV2RouteContextKey{}).(bool)
	return marked
}

func withCompatRemuxV1Route(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), compatRemuxV1RouteContextKey{}, true))
}

func isCompatRemuxV1Route(r *http.Request) bool {
	marked, _ := r.Context().Value(compatRemuxV1RouteContextKey{}).(bool)
	return marked
}

func withCompatRemuxTSV1Route(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), compatRemuxTSV1RouteContextKey{}, true))
}

func isCompatRemuxTSV1Route(r *http.Request) bool {
	marked, _ := r.Context().Value(compatRemuxTSV1RouteContextKey{}).(bool)
	return marked
}

func withCompatRemuxDVV1Route(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), compatRemuxDVV1RouteContextKey{}, true))
}

func isCompatRemuxDVV1Route(r *http.Request) bool {
	marked, _ := r.Context().Value(compatRemuxDVV1RouteContextKey{}).(bool)
	return marked
}

func withCompatHEVCV1Route(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), compatHEVCV1RouteContextKey{}, true))
}

func isCompatHEVCV1Route(r *http.Request) bool {
	marked, _ := r.Context().Value(compatHEVCV1RouteContextKey{}).(bool)
	return marked
}

// validateCompatHLSRoute checks that the request arrived on the one versioned
// route compatHLSRoutePathSegment names for source.
func validateCompatHLSRoute(w http.ResponseWriter, r *http.Request, source PlaybackMediaSource) bool {
	if isCompatHEVCV1Route(r) == compatHLSUsesHEVCV1Route(source) &&
		isCompatAudioV2Route(r) == compatHLSUsesAudioV2Route(source) &&
		isCompatRemuxV1Route(r) == compatHLSUsesRemuxV1Route(source) &&
		isCompatRemuxDVV1Route(r) == compatHLSUsesRemuxDVV1Route(source) &&
		isCompatRemuxTSV1Route(r) == compatHLSUsesRemuxTSV1Route(source) {
		return true
	}
	writeError(w, http.StatusNotFound, "NotFound", "Playback route not found")
	return false
}

func validateCompatAudioV2Route(w http.ResponseWriter, r *http.Request, required bool) bool {
	if isCompatAudioV2Route(r) == required {
		return true
	}
	writeError(w, http.StatusNotFound, "NotFound", "Playback route not found")
	return false
}

func validateCompatAudioV2RouteIdentity(
	w http.ResponseWriter,
	r *http.Request,
	playSession *PlaybackSession,
	source *PlaybackMediaSource,
	routeItemID, routeMediaSourceID string,
) bool {
	if !isCompatAudioV2Route(r) && !isCompatHEVCV1Route(r) {
		return true
	}
	if playSession == nil || source == nil || routeItemID == "" || routeMediaSourceID == "" ||
		!playbackRouteMatches(playSession, routeItemID, routeMediaSourceID) ||
		!mediaSourceIDsEqual(source.ID, routeMediaSourceID) {
		writeError(w, http.StatusNotFound, "NotFound", "Playback route not found")
		return false
	}
	return true
}

func compatProgressiveRequiresAudioV2(source PlaybackMediaSource, method string) bool {
	return method == string(playback.PlayRemux) && source.TranscodeAudio && compatSourceHasSurroundAudio(source)
}

func compatHLSRequiresAudioV2(source PlaybackMediaSource) bool {
	// Every compatibility HLS encode targets AAC, including a full video
	// transcode where TranscodeAudio is false. Audio-copy remuxes use their own
	// route version. Version AAC recipes when any selectable track can need v2:
	// audio selection changes do not mint a new playlist URL, so selected-track-
	// only routing would permit a later switch to cross back onto an old API pod.
	return compatHLSTranscodesAudio(source) && compatSourceHasSurroundAudio(source)
}

func compatHLSUsesAudioCopyV1(source PlaybackMediaSource) bool {
	return source.HLSRemux && !source.TranscodeAudio
}

func compatHLSRoutePathSegment(source PlaybackMediaSource) string {
	if compatHLSUsesHEVCV1Route(source) {
		return compatHEVCV1PathSegment
	}
	if compatHLSUsesRemuxDVV1Route(source) {
		return compatRemuxDVV1PathSegment
	}
	if compatHLSUsesRemuxTSV1Route(source) {
		return compatRemuxTSV1PathSegment
	}
	if compatHLSUsesRemuxV1Route(source) {
		return compatRemuxV1PathSegment
	}
	if compatHLSUsesAudioV2Route(source) {
		return compatAudioV2PathSegment
	}
	return ""
}

func compatHLSUsesAudioV2Route(source PlaybackMediaSource) bool {
	return !source.HLSRemuxMPEGTS && !compatHLSUsesRemuxDVV1Route(source) && !compatHLSUsesHEVCV1Route(source) && compatHLSRequiresAudioV2(source)
}

func compatHLSUsesRemuxTSV1Route(source PlaybackMediaSource) bool {
	return source.HLSRemuxMPEGTS && !compatHLSUsesRemuxDVV1Route(source)
}

// HEVC encoding uses a route older API binaries cannot serve. Those binaries
// preserve TargetVideoCodec in shared session JSON but still execute H.264.
// This route also includes the audio-v2 recipe when the source needs downmixing.
func compatHLSUsesHEVCV1Route(source PlaybackMediaSource) bool {
	return compatSourceTargetVideoCodec(source) == compatVideoCodecHEVC
}

func compatHLSUsesRemuxV1Route(source PlaybackMediaSource) bool {
	return !source.HLSRemuxMPEGTS && !compatHLSUsesRemuxDVV1Route(source) && compatHLSUsesAudioCopyV1(source)
}

// compatHLSUsesRemuxDVV1Route gives the Dolby Vision strip its own route. A
// binary that predates the strip keeps the session field but ignores it and
// would copy Dolby Vision to a client that rejected it; it has no handler for
// this segment, so it answers 404 instead. The segment subsumes remux-v1 and
// audio-v2, which every binary serving it also implements.
func compatHLSUsesRemuxDVV1Route(source PlaybackMediaSource) bool {
	return source.DVStripToHDR10 && compatHLSCopiesVideo(source)
}

func compatHLSCopiesVideo(source PlaybackMediaSource) bool {
	// TranscodeAudio implied the legacy fMP4/video-copy route before HLSRemux
	// was stored explicitly. Keep that interpretation for durable sessions
	// negotiated by an older process during a rolling deployment.
	return source.HLSRemux || source.TranscodeAudio
}

func compatHLSUsesFMP4(source PlaybackMediaSource) bool {
	return (compatHLSCopiesVideo(source) && !source.HLSRemuxMPEGTS) ||
		compatSourceTargetVideoCodec(source) == compatVideoCodecHEVC
}

func compatWebOSDVMPEGTS(userAgent string, source PlaybackMediaSource) bool {
	ua := strings.ToLower(userAgent)
	if (!strings.Contains(ua, "web0s") && !strings.Contains(ua, "webos")) ||
		source.SupportsDirectPlay || !compatHLSCopiesVideo(source) || source.DVStripToHDR10 {
		return false
	}
	video := compatPrimaryVideoTrack(source.Version)
	return playback.VideoSampleEntryForDVCopy(video.DVProfile) == playback.VideoSampleEntryDVH1
}

// compatContainerTS is the MPEG-TS container name in device profiles.
const compatContainerTS = "ts"

// compatRokuMPEGTS packages a Roku's video-copy HLS stream as MPEG-TS. Roku
// players can play the audio of an fMP4 copy silently (JellyRock issue #573),
// and Roku clients list their MPEG-TS transcoding profile first, as Jellyfin
// would use it. The copy was negotiated for fMP4, so the profile's MPEG-TS
// rules must accept the same video and audio. The Dolby Vision strip keeps
// fMP4, which its hvc1 output needs.
func compatRokuMPEGTS(userAgent string, profile DeviceProfile, source PlaybackMediaSource) bool {
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(userAgent)), "roku/") ||
		!compatHLSCopiesVideo(source) || source.DVStripToHDR10 {
		return false
	}
	if source.TranscodeAudio {
		return profile.supportsHLSRemuxWithAudioTranscodeIn(source.Version, source.SelectedAudioStreamIndex, source.TargetAudioChannels, compatContainerTS)
	}
	return profile.supportsHLSRemuxIn(source.Version, source.SelectedAudioStreamIndex, compatContainerTS)
}

func compatHLSTranscodesAudio(source PlaybackMediaSource) bool {
	if compatHLSCopiesVideo(source) {
		return source.TranscodeAudio
	}
	return true
}

func compatHLSRecipeSourceAudioChannels(source PlaybackMediaSource) int {
	if !compatHLSTranscodesAudio(source) {
		return 0
	}
	channels := compatSourceAudioChannels(source)
	if !playback.IsAudioToAACStereoDownmixV3(channels, "aac", source.TargetAudioChannels) {
		return 0
	}
	return channels
}

func compatSourceHasSurroundAudio(source PlaybackMediaSource) bool {
	for _, track := range source.Version.AudioTracks {
		if track.Channels > 2 {
			return true
		}
	}
	return false
}

// compatRecipeFileID is the media file the play session's transcode reads,
// when it is the file source names, or 0.
func compatRecipeFileID(playSession *PlaybackSession, source PlaybackMediaSource) int {
	if playSession == nil {
		return 0
	}
	fileID := playSession.UpstreamMediaFileID
	if playSession.Recipe != nil {
		fileID = playSession.Recipe.MediaFileID
	}
	if fileID == 0 || fileID != source.FileID {
		return 0
	}
	return fileID
}

func compatRecipeMatchesSource(recipe *playback.RecipeCard, source PlaybackMediaSource) bool {
	return recipe != nil &&
		recipe.MediaFileID == source.FileID &&
		compatRecipeTargetVideoMatchesSource(recipe, source) &&
		recipe.AudioTrackIndex == compatAudioTrackIndexOrDefault(source) &&
		compatAudioRequirementMatches(recipe.RequireAudioTrack, source) &&
		recipe.SourceAudioChannels == compatHLSRecipeSourceAudioChannels(source) &&
		recipe.CopyVideoMPEGTS == source.HLSRemuxMPEGTS &&
		(!compatHLSCopiesVideo(source) || recipe.KeyframePlaylist == source.KeyframePlaylist) &&
		recipe.SubtitleBurnIn == source.SubtitleBurnIn && (!source.SubtitleBurnIn || (recipe.SubtitleTrackIndex == source.SubtitleTrackIndex && recipe.SubtitleCodec == source.SubtitleCodec)) &&
		(source.TargetBitrateKbps == 0 || recipe.TargetBitrateKbps == source.TargetBitrateKbps) &&
		(source.TargetResolution == "" || recipe.TargetResolution == source.TargetResolution)
}

// compatRecipeTargetVideoMatchesSource accepts target-less cards written
// before target codec became part of the compat session schema. New HEVC
// sources always carry a target, so they cannot adopt that legacy H.264/card
// ambiguity.
func compatRecipeTargetVideoMatchesSource(recipe *playback.RecipeCard, source PlaybackMediaSource) bool {
	if recipe == nil {
		return false
	}
	actual := strings.TrimSpace(recipe.TargetCodecVideo)
	if actual == "" {
		return strings.TrimSpace(source.TargetVideoCodec) == ""
	}
	return strings.EqualFold(actual, compatSourceTargetVideoCodec(source))
}

// Versioned wrappers put a literal path segment in every byte URL whose
// execution depends on audio_to_aac@2. An older router has no matching shape
// and returns 404; current handlers additionally validate the persisted source
// before delegating to any side-effecting work.
func (h *PlaybackHandler) HandleAudioV2VideoStream(w http.ResponseWriter, r *http.Request) {
	h.HandleVideoStream(w, withCompatAudioV2Route(r))
}

func (h *PlaybackHandler) HandleAudioV2MasterManifest(w http.ResponseWriter, r *http.Request) {
	h.HandleMasterManifest(w, withCompatAudioV2Route(r))
}

func (h *PlaybackHandler) HandleAudioV2HLSManifest(w http.ResponseWriter, r *http.Request) {
	h.HandleHLSManifest(w, withCompatAudioV2Route(r))
}

func (h *PlaybackHandler) HandleAudioV2HLSSegment(w http.ResponseWriter, r *http.Request) {
	h.HandleHLSSegment(w, withCompatAudioV2Route(r))
}

func (h *PlaybackHandler) HandleRemuxV1MasterManifest(w http.ResponseWriter, r *http.Request) {
	h.HandleMasterManifest(w, withCompatRemuxV1Route(r))
}

func (h *PlaybackHandler) HandleRemuxV1HLSManifest(w http.ResponseWriter, r *http.Request) {
	h.HandleHLSManifest(w, withCompatRemuxV1Route(r))
}

func (h *PlaybackHandler) HandleRemuxV1HLSSegment(w http.ResponseWriter, r *http.Request) {
	h.HandleHLSSegment(w, withCompatRemuxV1Route(r))
}

func (h *PlaybackHandler) HandleRemuxTSV1MasterManifest(w http.ResponseWriter, r *http.Request) {
	h.HandleMasterManifest(w, withCompatRemuxTSV1Route(r))
}

func (h *PlaybackHandler) HandleRemuxTSV1HLSManifest(w http.ResponseWriter, r *http.Request) {
	h.HandleHLSManifest(w, withCompatRemuxTSV1Route(r))
}

func (h *PlaybackHandler) HandleRemuxTSV1HLSSegment(w http.ResponseWriter, r *http.Request) {
	h.HandleHLSSegment(w, withCompatRemuxTSV1Route(r))
}

func (h *PlaybackHandler) HandleRemuxDVV1MasterManifest(w http.ResponseWriter, r *http.Request) {
	h.HandleMasterManifest(w, withCompatRemuxDVV1Route(r))
}

func (h *PlaybackHandler) HandleRemuxDVV1HLSManifest(w http.ResponseWriter, r *http.Request) {
	h.HandleHLSManifest(w, withCompatRemuxDVV1Route(r))
}

func (h *PlaybackHandler) HandleRemuxDVV1HLSSegment(w http.ResponseWriter, r *http.Request) {
	h.HandleHLSSegment(w, withCompatRemuxDVV1Route(r))
}

func (h *PlaybackHandler) HandleHEVCV1MasterManifest(w http.ResponseWriter, r *http.Request) {
	h.HandleMasterManifest(w, withCompatHEVCV1Route(r))
}

func (h *PlaybackHandler) HandleHEVCV1HLSManifest(w http.ResponseWriter, r *http.Request) {
	h.HandleHLSManifest(w, withCompatHEVCV1Route(r))
}

func (h *PlaybackHandler) HandleHEVCV1HLSSegment(w http.ResponseWriter, r *http.Request) {
	h.HandleHLSSegment(w, withCompatHEVCV1Route(r))
}

// errUpstreamReplaced signals that a concurrent request attached a different
// upstream session to the play session while this one was being created.
var errUpstreamReplaced = errors.New("upstream session replaced concurrently")

// errAudioDownmixCapabilityUnavailable keeps the exact audio_to_aac recipe
// probe failure internal while allowing Jellyfin transports to return a
// retryable unavailable response instead of starting an incompatible FFmpeg
// filter graph.
var errAudioDownmixCapabilityUnavailable = errors.New("audio downmix capability is temporarily unavailable")

// errCompatRecipeSourceMismatch prevents a segment request from reconstructing
// bytes for an earlier media source or audio selection after durable state has
// moved on. The client may retry through the master route, which builds and
// persists a fresh recipe from the frozen source.
var errCompatRecipeSourceMismatch = errors.New("transcode recipe does not match the selected media source")

// errCompatHLSRemuxAudioUnsupported prevents an audio-copy playlist from
// switching to a track the negotiated device profile cannot carry in fMP4.
// The playlist route freezes copy semantics, so changing to AAC encoding would
// require a new PlaybackInfo negotiation and a differently versioned URL.
var errCompatHLSRemuxAudioUnsupported = errors.New("selected audio stream is not supported by the negotiated HLS remux")

// requireLocalAudioDownmixCapability gates only recipes whose bytes use the
// versioned surround-to-stereo boost. Zero is the normalized legacy value for
// stereo, mono, unknown-channel, and audio-copy paths; those must retain their
// historical behavior without requiring the new probe.
func (h *PlaybackHandler) requireLocalAudioDownmixCapability(ctx context.Context, sourceAudioChannels int) error {
	if sourceAudioChannels <= 0 {
		return nil
	}
	registry, err := h.localAudioTransformationRegistry(ctx)
	if err != nil {
		return fmt.Errorf("%w: probe audio_to_aac recipe: %w", errAudioDownmixCapabilityUnavailable, err)
	}
	if !compatSupportsAudioBoost(registry.Advertised()) {
		return errAudioDownmixCapabilityUnavailable
	}
	return nil
}

// localAudioTransformationRegistry mirrors the native v3 registry's
// success-only cache. Complete positive and negative capabilities are stable
// for one FFmpeg path; incomplete optional HEVC probes expire for a retry.
func (h *PlaybackHandler) localAudioTransformationRegistry(ctx context.Context) (*playback.TransformationRegistryV3, error) {
	ffmpegPath := playback.ResolveFFmpegPath(h.FFmpegPath)
	h.compatAudioRegistryMu.Lock()
	defer h.compatAudioRegistryMu.Unlock()
	if h.compatAudioRegistryPath == ffmpegPath && !h.compatAudioRegistry.NeedsRefresh(time.Now()) {
		return h.compatAudioRegistry, nil
	}
	probe := playback.ProbeTransformationRegistryWithToneMapV3Result
	if h.compatAudioRegistryProbe != nil {
		probe = h.compatAudioRegistryProbe
	}
	registry, err := probe(context.WithoutCancel(ctx), ffmpegPath, nil)
	if err == nil {
		h.compatAudioRegistry = registry
		h.compatAudioRegistryPath = ffmpegPath
	}
	return registry, err
}

// maxSessionReportBodyBytes caps a /Sessions/Playing report. Clients may send
// the whole NowPlayingQueue, so it allows more than the 64 KiB other compat
// bodies get.
const maxSessionReportBodyBytes = 1 << 20

type sessionReportRequest struct {
	ItemID              string         `json:"ItemId"`
	MediaSourceID       string         `json:"MediaSourceId"`
	PlaySessionID       string         `json:"PlaySessionId"`
	PositionTicks       *int64         `json:"PositionTicks,omitempty"`
	IsPaused            bool           `json:"IsPaused"`
	AudioStreamIndex    compatIntValue `json:"AudioStreamIndex"`
	SubtitleStreamIndex compatIntValue `json:"SubtitleStreamIndex"`
}

// HandleVideoStream serves Jellyfin-style progressive stream URLs.
func (h *PlaybackHandler) HandleVideoStream(w http.ResponseWriter, r *http.Request) {
	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Unauthorized", "Missing authentication token")
		return
	}

	routeID := chiURLParam(r, "id")
	mediaSourceID := firstNonEmpty(r.URL.Query().Get("mediaSourceId"), r.URL.Query().Get("MediaSourceId"))
	staticRequest := strings.EqualFold(newCaseInsensitiveQuery(r.URL.Query()).Get("Static"), "true")
	playSession, source, err := h.resolvePlaybackRoute(r, session, routeID, mediaSourceID)
	if errors.Is(err, ErrSessionNotFound) && staticRequest {
		// Infuse uses Static=true for direct play without calling PlaybackInfo first.
		// Create an on-the-fly play session so the stream can proceed. The key
		// lookup must be case-insensitive: SenPlayer sends "static=true"
		// (lowercase) and a case-sensitive Get("Static") would miss it, dropping
		// the client to a 404 "Playback session not found" on every direct play.
		clientPlaySessionID := newCaseInsensitiveQuery(r.URL.Query()).Get("PlaySessionId")
		playSession, source, err = h.createStaticPlaySession(r.Context(), session, routeID, mediaSourceID, clientPlaySessionID)
	}
	if err != nil {
		if writeIfPlaySessionUnreadable(w, r, err) {
			return
		}
		if errors.Is(err, errServerBitrateScopeUnavailable) {
			writeError(w, http.StatusServiceUnavailable, "PlaybackUnavailable", "The server could not resolve the stream bitrate limit")
			return
		}
		if errors.Is(err, errServerBitrateDirectUnavailable) {
			writeError(w, http.StatusBadRequest, "PlaybackUnavailable", "This stream exceeds the server bitrate limit; this direct-play request cannot transcode it")
			return
		}
		writeError(w, http.StatusNotFound, "NotFound", "Playback session not found")
		return
	}
	if source == nil {
		writeError(w, http.StatusBadRequest, "BadRequest", "Media source is required")
		return
	}
	if staticRequest && source.ServerBitrateCapKbps > 0 && !source.SupportsDirectPlay {
		writeError(w, http.StatusBadRequest, "PlaybackUnavailable", "This stream exceeds the server bitrate limit; this direct-play request cannot transcode it")
		return
	}
	method := "direct"
	if !staticRequest && !source.SupportsDirectPlay {
		if source.SupportsDirectStream {
			method = "remux"
		} else {
			writeError(w, http.StatusBadRequest, "BadRequest", "Media source requires transcoding")
			return
		}
	}
	if !validateCompatAudioV2RouteIdentity(w, r, playSession, source, routeID, mediaSourceID) {
		return
	}
	if !validateCompatAudioV2Route(w, r, compatProgressiveRequiresAudioV2(*source, method)) {
		return
	}
	if upstreamReusable(playSession, *source, method) {
		// A play whose upstream session was denied stays ended, as it does on
		// a proxy and on the relays: an administrator ended it, or it
		// expired. The request below would rebuild the session under the
		// same id and serve a stream that the deny then cuts mid-response.
		if h.remoteCompatDenied(r.Context(), playSession) {
			writeCompatSessionEnded(w)
			return
		}
		// A switch retires the current upstream: attributing this stream to
		// it would keep its bytes there. The attach below takes the new one.
		attachCompatStream(r.Context(), session, playSession, source.FileID)
	}

	playSession, err = h.ensureUpstreamPlayback(r.Context(), session, playSession.ID, *source, method)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	// The attach above is a no-op on the first request of a session, which has
	// no upstream id yet. Now it does, and no byte has been written.
	attachCompatStream(r.Context(), session, playSession, source.FileID)
	if method == "remux" {
		if h.recordOutputFormat(playSession.UpstreamSessionID, playback.OutputContainerFMP4, playback.OutputProtocolHTTP) {
			h.syncSessionsNow(r.Context(), "compat_remux_output_format")
		}
	}

	if h.fileResolver == nil {
		writeError(w, http.StatusInternalServerError, "ServerError", "File resolver not available")
		return
	}
	file, err := h.fileResolver.GetByID(r.Context(), source.FileID)
	if err != nil {
		h.endPlayIfFileGone(r, playSession, err)
		writeCompatFileLookupError(w, r, source.FileID, err)
		return
	}

	seekSeconds := seekSecondsFromTicks(r.URL.Query().Get("StartTimeTicks"))
	if d := float64(source.Version.Duration); d > 0 && seekSeconds > d {
		seekSeconds = d
	}
	requiresAudioBoost := method == string(playback.PlayRemux) && source.TranscodeAudio && compatSourceAudioChannels(*source) > 0
	routingPolicy := h.playbackRoutingPolicy()
	decision := h.resolveCompatIdentityRouteWithPolicy(r.Context(), playSession.UpstreamSessionID, method, source.Version.Bitrate, requiresAudioBoost, routingPolicy)
	if !decision.Selected() {
		h.teardownPlaySession(context.WithoutCancel(r.Context()), playSession)
		writeError(w, http.StatusServiceUnavailable, compatRouteOutcomeCode(decision.Outcome),
			"No playback route satisfies the configured policy and current node availability")
		return
	}
	if proxyNode := decision.Plan.ProxyNode; proxyNode != nil {
		if redirectURL, redirectErr := h.buildProxyRedirectURL(playSession.ID, playSession.UpstreamSessionID, method, file, *source, session, playSession.CreatedAt, "", seekSeconds, proxyNode, netaccess.PathFromContext(r.Context())); redirectErr == nil {
			assignment := playback.NodeRoutingAssignment{
				Workload: string(decision.Shape.Workload), Execution: string(decision.Shape.Execution),
				Egress: string(decision.Shape.Egress), EgressNodeID: proxyNode.ID, EgressNodeURL: proxyNode.URL,
			}
			if decision.Shape.Execution == noderouting.ExecutionProxy {
				assignment.ExecutionNodeID = proxyNode.ID
				assignment.ExecutionNodeURL = proxyNode.URL
			}
			if err := h.recordNodeRoutingAssignment(r.Context(), playSession, nil, assignment); err != nil {
				h.teardownPlaySession(context.WithoutCancel(r.Context()), playSession)
				writeError(w, http.StatusInternalServerError, "ServerError", "Failed to bind playback route")
				return
			}
			http.Redirect(w, r, redirectURL, http.StatusTemporaryRedirect)
			return
		}
		if releaser, ok := h.NodePlanner.(compatSessionReservationReleaser); ok {
			releaser.ReleaseSession(playSession.UpstreamSessionID)
		}
		localAllowed := false
		switch decision.Shape.Workload {
		case noderouting.WorkloadDirectPlay:
			localAllowed = routingPolicy.DirectPlayEgress != config.PlaybackEgressProxyOnly
		case noderouting.WorkloadRemux:
			localAllowed = routingPolicy.RemuxExecution != config.PlaybackExecutionWorkerOnly &&
				routingPolicy.RemuxEgress != config.PlaybackEgressProxyOnly
		}
		if !localAllowed {
			h.teardownPlaySession(context.WithoutCancel(r.Context()), playSession)
			writeError(w, http.StatusServiceUnavailable, compatRoutingPolicyUnsatisfiedCode, "The selected proxy route could not establish playback authority and API fallback is forbidden")
			return
		}
	}
	localExecution := noderouting.ExecutionNone
	if decision.Shape.Workload == noderouting.WorkloadRemux {
		localExecution = noderouting.ExecutionAPI
	}
	if err := h.recordNodeRoutingAssignment(r.Context(), playSession, nil, playback.NodeRoutingAssignment{
		Workload: string(decision.Shape.Workload), Execution: string(localExecution), Egress: string(noderouting.EgressAPI),
	}); err != nil {
		h.teardownPlaySession(context.WithoutCancel(r.Context()), playSession)
		writeError(w, http.StatusInternalServerError, "ServerError", "Failed to bind playback route")
		return
	}
	if requiresAudioBoost {
		if capabilityErr := h.requireLocalAudioDownmixCapability(r.Context(), compatSourceAudioChannels(*source)); capabilityErr != nil {
			h.teardownPlaySession(context.WithoutCancel(r.Context()), playSession)
			writeCompatTranscodeError(w, capabilityErr)
			return
		}
	}

	// Mark an in-flight media transport, mirroring the native stream handler:
	// a long-lived direct-play range transfer emits no progress reports, and
	// without the transport marker stale cleanup reaps the session mid-stream.
	if h.sessionMgr != nil && playSession.UpstreamSessionID != "" {
		upstreamSessionID := playSession.UpstreamSessionID
		w = httpstream.NotifyDelivery(w, r, func() {
			h.sessionMgr.TouchPlayback(upstreamSessionID, playback.WholeStream)
		})
		if err := h.sessionMgr.BeginTransport(upstreamSessionID); err == nil {
			defer func() {
				_ = h.sessionMgr.EndTransport(upstreamSessionID)
			}()
		}
	}

	// Either branch can be one response for the rest of the title. A deny of
	// the upstream session ends it; a switch of play method, which stops the
	// session without denying it, does not. So does the end of the Silo login
	// session the compat sign-in opened, as for a native response authorized
	// by an access token; a session for an sa_ API key has none.
	openStream := playback.OpenStream{SessionID: playSession.UpstreamSessionID}
	if session.LoginSessionID != "" && session.StreamAppUserID > 0 {
		openStream.UserID, openStream.LoginSessionID = session.StreamAppUserID, session.LoginSessionID
	}
	revoked, releaseRevoked := h.OpenStreams.Watch(openStream)
	defer releaseRevoked()

	switch method {
	case "remux":
		audioTrackIndex := -1
		if resolvedAudioTrackIndex, ok := compatAudioTrackIndex(*source); ok {
			audioTrackIndex = resolvedAudioTrackIndex
		}
		sourceAudioChannels := 0
		copyAudioCodec := ""
		if source.TranscodeAudio {
			sourceAudioChannels = compatSourceAudioChannels(*source)
		} else {
			copyAudioCodec = compatSourceAudioCodec(*source)
		}
		// A progressive remux is one long response whose ffmpeg belongs to
		// this request. No later request exists for a stop to refuse, so the
		// stop has to reach the stream itself, as in the native handler.
		var stopped <-chan struct{}
		if watcher, ok := h.sessionMgr.(transportStopWatcher); ok {
			var release func()
			stopped, release = watcher.WatchTransportStop(playSession.UpstreamSessionID)
			defer release()
		}
		// The watcher hears a stop on this replica; the registry hears a deny
		// another server wrote.
		abort, releaseAbort := playback.FirstClosed(stopped, revoked)
		defer releaseAbort()
		_ = playback.ServeRemuxWithOptions(w, r, file.FilePath, "mp4", seekSeconds, source.TranscodeAudio, audioTrackIndex, file.PrimaryDVProfile(), playback.RemuxServeOptions{
			ContentType:         playback.RemuxContentType(file.IsAudioOnly()),
			AudioOnly:           file.IsAudioOnly(),
			FFmpegPath:          h.FFmpegPath,
			SourceAudioChannels: sourceAudioChannels,
			CopyAudioCodec:      copyAudioCodec,
			Abort:               abort,
		})
	default:
		_ = playback.ServeDirectPlayWithOptions(w, r, file.FilePath, playback.DirectPlayOptions{Abort: revoked})
	}
}

// lookupOwnPlaySession returns the play session playSessionID names when it
// belongs to the requesting compat session. Otherwise it answers the request
// and reports false: a retryable 503 when the playback store could not be
// read, so a brief outage does not end playback, and 404 when the session is
// absent or another token's.
func (h *PlaybackHandler) lookupOwnPlaySession(w http.ResponseWriter, r *http.Request, session *Session, playSessionID string) (*PlaybackSession, bool) {
	playSession, found, err := h.playbackStore.Lookup(playSessionID)
	if err != nil {
		writePlaySessionLookupFailed(w, r, playSessionID, err)
		return nil, false
	}
	if !found || playSession.CompatToken != session.Token {
		writeError(w, http.StatusNotFound, "NotFound", "Playback session not found")
		return nil, false
	}
	return playSession, true
}

// HandleMasterManifest serves the compat-owned HLS manifest route.
// It returns a full-duration VOD manifest so clients can seek to any position.
// Segments that haven't been transcoded yet are served on-demand by the segment handler.
func (h *PlaybackHandler) HandleMasterManifest(w http.ResponseWriter, r *http.Request) {
	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Unauthorized", "Missing authentication token")
		return
	}

	playSessionID := newCaseInsensitiveQuery(r.URL.Query()).Get("PlaySessionId")
	if playSessionID == "" {
		writeError(w, http.StatusBadRequest, "BadRequest", "PlaySessionId is required")
		return
	}

	playSession, ok := h.lookupOwnPlaySession(w, r, session, playSessionID)
	if !ok {
		return
	}

	routeID := chiURLParam(r, "id")
	mediaSourceID := firstNonEmpty(r.URL.Query().Get("MediaSourceId"), r.URL.Query().Get("mediaSourceId"))
	if routeID != "" && !playbackRouteMatches(playSession, routeID, mediaSourceID) {
		writeError(w, http.StatusNotFound, "NotFound", "Playback route not found")
		return
	}
	var source *PlaybackMediaSource
	if mediaSourceID != "" && playbackSessionAcceptsSource(playSession, mediaSourceID) {
		source = findMediaSource(playSession, mediaSourceID)
	} else if mediaSourceID == "" && routeID != "" && playbackSessionAcceptsSource(playSession, routeID) {
		source = findMediaSource(playSession, routeID)
	}
	if source == nil {
		writeError(w, http.StatusBadRequest, "BadRequest", "Media source is required")
		return
	}
	if !validateCompatAudioV2RouteIdentity(w, r, playSession, source, routeID, mediaSourceID) {
		return
	}
	if !validateCompatHLSRoute(w, r, *source) {
		return
	}
	// A DLNA controller checks the URL with HEAD before handing it to a TV.
	// Like Jellyfin's, that HEAD starts nothing; the GET that follows does.
	if r.Method == http.MethodHead {
		h.headMasterManifest(w, r, playSession, source.FileID)
		return
	}
	// Attach BEFORE ensureUpstreamPlayback below: this route can start a
	// transcode before it writes a byte, which is the whole reason §4.2 enrolls
	// manifest routes. A cut has to be able to act here, not after the side
	// effect. See the boundary note in streamtelemetry.go. A switch retires
	// the current upstream, so its request attaches once the new one exists.
	if upstreamReusable(playSession, *source, "transcode") {
		attachCompatStream(r.Context(), session, playSession, source.FileID)
	}

	playSession, finishStart, err := h.prepareCompatMaster(r.Context(), session, playSession, *source)
	if err != nil {
		writeCompatTranscodeError(w, err)
		return
	}
	defer func() { finishStart() }()
	attachCompatStream(r.Context(), session, playSession, source.FileID)

	if h.fileResolver == nil {
		writeError(w, http.StatusInternalServerError, "ServerError", "File resolver not available")
		return
	}
	file, err := h.fileResolver.GetByID(r.Context(), source.FileID)
	if err != nil {
		h.endPlayIfFileGone(r, playSession, err)
		writeCompatFileLookupError(w, r, source.FileID, err)
		return
	}

	upstreamSession, err := h.sessionMgr.GetSession(playSession.UpstreamSessionID)
	if err != nil {
		writeCompatUpstreamError(w, err)
		return
	}
	if !h.adoptMaster(playSession, *source, upstreamSession) {
		writeCompatTranscodeError(w, playback.ErrManifestNotReady)
		return
	}
	// A denied session is refused before route resolution reserves node
	// capacity or a node job starts: the relay below forwards to the node it
	// starts, and refusing only then would leave both behind.
	if h.remoteCompatDenied(r.Context(), playSession) {
		writeCompatSessionEnded(w)
		return
	}

	requiredToneMapMode := tonemap.Mode("")
	excludedNodes := make(map[string]struct{})
	excludedShapes := make(map[string]struct{})
	localRouteSelected := false
	localRoutingWorkload := noderouting.Workload("")
	routingPolicy := h.playbackRoutingPolicy()
	var lastPreparationErr error
	reader := compatWorkerRead{play: playSession, published: publishedCompatWorker(playSession, upstreamSession, *source)}
	// A worker may have failed before the poll or between the poll
	// and this request. Move its existing recipe in either case.
	var unreachable string
	if health, ok := h.NodePlanner.(compatTranscodeNodeHealth); ok && reader.published &&
		playSession.RoutingAssignment != nil && !health.TranscodeNodeHealthy(upstreamSession.TranscodeNodeURL) {
		unreachable = upstreamSession.TranscodeNodeURL
	}
	for attempts := 0; attempts < 32; attempts++ {
		if unreachable != "" {
			current, upstream, err := h.moveMasterWorker(r.Context(), reader, *source, unreachable, excludedNodes)
			if err != nil {
				writeCompatTranscodeError(w, playback.ErrManifestNotReady)
				return
			}
			if current == nil {
				localRoutingWorkload = noderouting.Workload(playSession.RoutingAssignment.Workload)
				localRouteSelected = true
				break
			}
			playSession, upstreamSession = current, upstream
			reader = compatWorkerRead{play: current, published: true}
			unreachable = ""
		}
		decision, routeErr := h.resolveCompatHLSRouteOnNodeWithPolicy(
			r.Context(), upstreamSession, file, *source, requiredToneMapMode, "", reader,
			excludedNodes, excludedShapes, routingPolicy,
		)
		if errors.Is(routeErr, playback.ErrManifestNotReady) {
			writeCompatTranscodeError(w, routeErr)
			return
		}
		// A sibling can publish or move a worker during discovery. Retry
		// that binding before refusing or switching to local work.
		if !decision.Selected() || decision.Shape.Execution == noderouting.ExecutionAPI {
			current, upstream, err := h.newlyPublishedWorker(reader, *source, upstreamSession.TranscodeNodeURL)
			if err != nil {
				writeCompatTranscodeError(w, playback.ErrManifestNotReady)
				return
			}
			if current != nil {
				playSession, upstreamSession = current, upstream
				reader = compatWorkerRead{play: current, published: true}
				// A sibling may have restarted the same worker. Only the
				// previous job failed this request.
				delete(excludedNodes, strings.TrimRight(upstream.TranscodeNodeURL, "/"))
				continue
			}
		}
		if decision.Plan.StartInProgress {
			// The first request has reserved a worker but has not published
			// its recipe yet. Leave its upstream intact and let the client retry.
			writeCompatTranscodeError(w, playback.ErrManifestNotReady)
			return
		}
		if routeErr != nil {
			h.teardownPlaySession(context.WithoutCancel(r.Context()), playSession)
			writeCompatTranscodeError(w, routeErr)
			return
		}
		if !decision.Selected() {
			// A full proxy may be counting this very play. Keep the running
			// worker for existing readers, but wait for the planner to admit
			// a redirect before sending any more traffic to the proxy.
			if decision.Outcome == noderouting.OutcomeCapacityUnavailable && reader.published &&
				h.compatWorkerServing(upstreamSession.TranscodeNodeURL) {
				w.Header().Set("Retry-After", "5")
			} else {
				h.teardownPlaySession(context.WithoutCancel(r.Context()), playSession)
			}
			if lastPreparationErr != nil {
				writeCompatTranscodeError(w, lastPreparationErr)
				return
			}
			writeError(w, http.StatusServiceUnavailable, compatRouteOutcomeCode(decision.Outcome),
				"No playback route satisfies the configured policy and current node availability")
			return
		}
		if decision.Shape.Execution == noderouting.ExecutionAPI {
			if err := h.sessionMgr.SetTranscodeNodeURL(playSession.UpstreamSessionID, ""); err != nil {
				h.teardownPlaySession(context.WithoutCancel(r.Context()), playSession)
				writeError(w, http.StatusInternalServerError, "ServerError", "Failed to bind local transcode")
				return
			}
			localRoutingWorkload = decision.Shape.Workload
			localRouteSelected = true
			break
		}

		plan := decision.Plan
		tcNode := plan.TranscodeNode
		remoteNodeURL := tcNode.URL
		var startErr error
		if !plan.ReusesTranscode {
			if r.Context().Err() != nil {
				h.releaseCompatReservation(playSession.UpstreamSessionID, plan.Reservation)
				writeCompatTranscodeError(w, playback.ErrManifestNotReady)
				return
			}
			initialSeekSeconds, _ := compatInitialTranscodePosition(*source, h.compatSegmentDuration(), playSession.InitialSeekSeconds)
			startCtx := r.Context()
			if playSession.MasterClaim != nil {
				startCtx = context.WithValue(startCtx, masterClaimKey{}, playSession.MasterClaim.ID)
			}
			startErr = h.startRemoteTranscodeWithToneMapMode(startCtx, playSession.ID, playSession.UpstreamSessionID, *source, file, initialSeekSeconds, tcNode.URL, requiredToneMapMode, false)
		}
		if errors.Is(startErr, errRemoteStartAdoptedLocal) {
			// Route resolution reserved the remote candidate before the concurrent
			// local winner was observed. Neither the allowed local continuation nor
			// the policy-error path uses those nodes, so return their capacity now.
			h.releaseCompatReservation(playSession.UpstreamSessionID, plan.Reservation)
			if !compatLocalHLSRouteAllowed(decision.Shape.Workload, routingPolicy) {
				h.teardownPlaySession(context.WithoutCancel(r.Context()), playSession)
				writeError(w, http.StatusServiceUnavailable, compatRoutingPolicyUnsatisfiedCode, "A local transcode won a concurrent start but local execution or API egress is forbidden")
				return
			}
			localRoutingWorkload = decision.Shape.Workload
			localRouteSelected = true
			break
		}
		if adoptedRemote, adopted := errors.AsType[*remoteStartAdoptedRemoteError](startErr); adopted {
			remoteNodeURL = adoptedRemote.nodeURL
			if health, ok := h.NodePlanner.(compatTranscodeNodeHealth); ok && !health.TranscodeNodeHealthy(remoteNodeURL) {
				startErr = fmt.Errorf("%w: adopted transcode node is unhealthy", errRemoteTranscodeStartFailed)
			} else {
				startErr = nil
			}
			if startErr == nil && strings.TrimRight(remoteNodeURL, "/") != strings.TrimRight(tcNode.URL, "/") {
				// Return the tentative route before reserving around the winner.
				h.releaseCompatReservation(playSession.UpstreamSessionID, plan.Reservation)
				adopted := compatWorkerRead{published: h.canReadCompatWorker(playSession, *source, remoteNodeURL)}
				adoptedDecision, adoptedRouteErr := h.resolveCompatHLSRouteOnNodeWithPolicy(
					r.Context(), upstreamSession, file, *source, requiredToneMapMode, remoteNodeURL, adopted,
					excludedNodes, excludedShapes, routingPolicy,
				)
				if adoptedRouteErr != nil {
					// The published runtime belongs to the concurrent winner. This
					// contender must not tear it down merely because it cannot bind a
					// legal local route around that executor.
					writeCompatTranscodeError(w, adoptedRouteErr)
					return
				}
				if !adoptedDecision.Selected() || adoptedDecision.Shape.Execution != noderouting.ExecutionTranscode ||
					adoptedDecision.Plan.TranscodeNode == nil ||
					strings.TrimRight(adoptedDecision.Plan.TranscodeNode.URL, "/") != strings.TrimRight(remoteNodeURL, "/") {
					writeError(w, http.StatusServiceUnavailable, compatRouteOutcomeCode(adoptedDecision.Outcome),
						"The published transcode executor has no route satisfying the configured policy and current node availability")
					return
				}
				decision = adoptedDecision
				plan = decision.Plan
				tcNode = plan.TranscodeNode
				remoteNodeURL = tcNode.URL
			}
		}
		if errors.Is(startErr, errUpstreamReplaced) {
			h.releaseCompatReservation(playSession.UpstreamSessionID, plan.Reservation)
			writeCompatTranscodeError(w, playback.ErrManifestNotReady)
			return
		}
		if startErr != nil {
			lastPreparationErr = startErr
			h.releaseCompatReservation(playSession.UpstreamSessionID, plan.Reservation)
			excludedNodes[strings.TrimRight(tcNode.URL, "/")] = struct{}{}
			if errors.Is(startErr, errRemoteSoftwareToneMapStartFailed) {
				requiredToneMapMode = tonemap.ModeSoftware
			}
			continue
		}
		playSession.MasterClaim = nil
		finishStart() // The worker is published. Readers can fetch their own playlists.
		if r.Context().Err() != nil || plan.ReusesTranscode && !h.canReadCompatWorker(playSession, *source, remoteNodeURL) {
			h.releaseCompatReadReservation(playSession.UpstreamSessionID, plan)
			writeCompatTranscodeError(w, playback.ErrManifestNotReady)
			return
		}
		active := playSession
		if !plan.ReusesTranscode || !playSession.TranscodeStarted {
			var found bool
			active, found = h.playbackStore.Get(playSession.ID)
			if !found || active.UpstreamSessionID != playSession.UpstreamSessionID {
				h.releaseCompatReadReservation(playSession.UpstreamSessionID, plan)
				writeCompatTranscodeError(w, playback.ErrManifestNotReady)
				return
			}
		}
		worker := &compatWorkerRoute{node: remoteNodeURL, source: *source, hold: plan.Reservation, generation: active.WorkerGeneration}
		bindWorker := func() bool {
			assignment := playback.NodeRoutingAssignment{
				Workload: string(decision.Shape.Workload), Execution: string(noderouting.ExecutionTranscode),
				ExecutionNodeID: h.compatTranscodeNodeID(remoteNodeURL, tcNode), ExecutionNodeURL: remoteNodeURL,
				Egress: string(decision.Shape.Egress),
			}
			if decision.Shape.Egress == noderouting.EgressProxy {
				assignment.EgressNodeID = plan.ProxyNode.ID
				assignment.EgressNodeURL = plan.ProxyNode.URL
			}
			err := h.recordNodeRoutingAssignment(r.Context(), playSession, worker, assignment)
			if err == nil {
				if committer, ok := h.NodePlanner.(interface {
					CommitReservationEgress(string, nodepool.Reservation, bool)
				}); ok {
					committer.CommitReservationEgress(playSession.UpstreamSessionID, plan.Reservation, plan.ProxyNode != nil)
				} else if plan.ReusesTranscode && plan.ProxyNode == nil {
					h.releaseCompatProxyReservation(playSession.UpstreamSessionID, plan.Reservation)
				}
				return true
			}
			if errors.Is(err, errUpstreamReplaced) || plan.ReusesTranscode {
				h.releaseCompatReadReservation(playSession.UpstreamSessionID, plan)
				writeCompatTranscodeError(w, playback.ErrManifestNotReady)
				return false
			}
			h.teardownPlaySession(context.WithoutCancel(r.Context()), playSession)
			writeError(w, http.StatusInternalServerError, "ServerError", "Failed to bind playback route")
			return false
		}

		if decision.Shape.Egress == noderouting.EgressProxy {
			redirectURL, redirectErr := h.buildProxyRedirectURL(playSession.ID, playSession.UpstreamSessionID, string(playback.PlayTranscode), file, *source, session, playSession.CreatedAt, remoteNodeURL, 0, plan.ProxyNode, netaccess.PathFromContext(r.Context()))
			if redirectErr == nil {
				if !bindWorker() {
					return
				}
				if compatHLSCopiesVideo(*source) {
					playback.WriteHLSManifest(w, r, generateCompatCopyVideoMasterManifestForVariant(*source, redirectURL))
					return
				}
				http.Redirect(w, r, redirectURL, http.StatusTemporaryRedirect)
				return
			}
			h.releaseCompatReadReservation(playSession.UpstreamSessionID, plan)
			excludedShapes[decision.Shape.ID] = struct{}{}
			continue
		}

		manifest, relayErr := h.fetchRemoteCompatManifest(r.Context(), remoteNodeURL, playSession.UpstreamSessionID)
		if relayErr != nil {
			// The node already runs the published transcode. A reader leaving
			// during the playlist fetch must not stop it for the next reader.
			if requestErr := r.Context().Err(); requestErr != nil && errors.Is(relayErr, requestErr) {
				writeCompatTranscodeError(w, playback.ErrManifestNotReady)
				return
			}
			if plan.ReusesTranscode && playSession.RoutingAssignment != nil {
				switch {
				case nodepool.IsConnectFailure(relayErr):
					unreachable = remoteNodeURL
					continue
				case errors.Is(relayErr, errCompatUpstreamSessionGone):
					// A missing recipe can mean revoked access. Do not
					// restore it or start another worker on a read.
					writeCompatTranscodeError(w, relayErr)
					return
				}
			}
			// A failed read cannot retire a route another reader has bound.
			// For an unbound worker, claim its replacement before sending
			// DELETE so no second API can bind or restart the same job.
			release, err := h.claimFailedMaster(r.Context(), playSession, worker)
			if err != nil {
				h.releaseCompatReadReservation(playSession.UpstreamSessionID, plan)
				writeCompatTranscodeError(w, playback.ErrManifestNotReady)
				return
			}
			finishStart = sync.OnceFunc(release)
			reader.published = false
			lastPreparationErr = relayErr
			// The worker is stopped here. Session teardown must not send
			// a second DELETE if route discovery runs out of candidates.
			_ = h.sessionMgr.SetTranscodeNodeURL(playSession.UpstreamSessionID, "")
			upstreamSession.TranscodeNodeURL = ""
			h.tm.StopRemoteTranscodeAfterFailure(playSession.UpstreamSessionID, remoteNodeURL, relayErr)
			h.releaseCompatReservation(playSession.UpstreamSessionID, plan.Reservation)
			excludedNodes[strings.TrimRight(remoteNodeURL, "/")] = struct{}{}
			continue
		}
		if !bindWorker() {
			return
		}
		writeCompatMasterManifest(w, r, manifest, playSession, *source, h.compatSegmentDuration())
		return
	}
	if !localRouteSelected {
		h.teardownPlaySession(context.WithoutCancel(r.Context()), playSession)
		if lastPreparationErr != nil {
			writeCompatTranscodeError(w, lastPreparationErr)
			return
		}
		writeError(w, http.StatusServiceUnavailable, "RoutePreparationFailed", "Playback route preparation exhausted every candidate")
		return
	}

	// Ensure the transcode process is running.
	manifest, err := h.ensureTranscodeManifestWithToneMapMode(r.Context(), session, playSession.ID, *source, requiredToneMapMode)
	finishStart()
	if err == nil {
		if routeErr := h.recordNodeRoutingAssignment(r.Context(), playSession, nil, playback.NodeRoutingAssignment{
			Workload: string(localRoutingWorkload), Execution: string(noderouting.ExecutionAPI), Egress: string(noderouting.EgressAPI),
		}); routeErr != nil {
			if errors.Is(routeErr, errUpstreamReplaced) {
				writeCompatTranscodeError(w, playback.ErrManifestNotReady)
				return
			}
			h.teardownPlaySession(context.WithoutCancel(r.Context()), playSession)
			writeError(w, http.StatusInternalServerError, "ServerError", "Failed to bind playback route")
			return
		}
		// Local-fallback path: the upstream session was minted in here, so this
		// is the first point at which the observation can carry the merged view's
		// canonical key. No-op when the earlier attach already succeeded.
		playSession = h.refreshPlaySession(playSession)
		attachCompatStream(r.Context(), session, playSession, source.FileID)
	}
	if err != nil {
		writeCompatTranscodeError(w, err)
		return
	}

	writeCompatMasterManifest(w, r, manifest, playSession, *source, h.compatSegmentDuration())
}

// A nil result without an error means the existing transport moved here.
// Otherwise plan the next read against the committed worker and egress.
func (h *PlaybackHandler) moveMasterWorker(ctx context.Context, reader compatWorkerRead, source PlaybackMediaSource, failed string, excluded map[string]struct{}) (*PlaybackSession, *playback.Session, error) {
	if len(excluded) >= compatMaxMoveHops || ctx.Err() != nil {
		return nil, nil, playback.ErrManifestNotReady
	}
	next, err := h.moveCompatTranscodeOffNode(ctx, reader.play.UpstreamSessionID, failed, slices.Collect(maps.Keys(excluded))...)
	if err != nil || next == "" {
		return nil, nil, err
	}
	current, upstream, err := h.newlyPublishedWorker(reader, source, failed)
	if err != nil || current == nil {
		return nil, nil, playback.ErrManifestNotReady
	}
	excluded[strings.TrimRight(failed, "/")] = struct{}{}
	return current, upstream, nil
}

// newlyPublishedWorker finds a sibling's completed start or move. A new
// upstream or viewer needs a fresh request with its own source selection.
func (h *PlaybackHandler) newlyPublishedWorker(reader compatWorkerRead, source PlaybackMediaSource, previousURL string) (*PlaybackSession, *playback.Session, error) {
	current, ok := h.playbackStore.Get(reader.play.ID)
	if !ok {
		return nil, nil, nil
	}
	if current.UpstreamSessionID != reader.play.UpstreamSessionID || current.CompatToken != reader.play.CompatToken {
		return nil, nil, errUpstreamReplaced
	}
	if !current.TranscodeStarted {
		return nil, nil, nil
	}
	upstream, err := h.sessionMgr.GetSession(current.UpstreamSessionID)
	if err != nil {
		return nil, nil, err
	}
	if !publishedCompatWorker(current, upstream, source) ||
		reader.published && sameCompatNode(previousURL, upstream.TranscodeNodeURL) {
		return nil, nil, nil
	}
	return current, upstream, nil
}

// A published job belongs to this upstream, source and audio selection.
// A provisional node address alone never grants a read at the job cap.
func publishedCompatWorker(play *PlaybackSession, upstream *playback.Session, source PlaybackMediaSource) bool {
	return play != nil && upstream != nil && play.TranscodeStarted && upstream.TranscodeNodeURL != "" &&
		play.UpstreamSessionID == upstream.ID && upstreamReusable(play, source, "transcode") &&
		compatRecipeMatchesSource(play.Recipe, source) && play.Recipe.SessionID == upstream.ID &&
		play.Recipe.UserID == upstream.UserID && play.Recipe.ProfileID == upstream.ProfileID && upstream.MediaFileID == source.FileID &&
		sameCompatNode(play.Recipe.TranscodeNodeURL, upstream.TranscodeNodeURL) &&
		play.Recipe.RequireAudioTrack == compatRequiresAudioTrack(source) &&
		playback.ValidateCopyFMP4RecipeCard(*play.Recipe) == nil
}

// Capability discovery may have taken time. Recheck the published job
// and the selected track before relaying or signing a proxy redirect.
func (h *PlaybackHandler) canReadCompatWorker(play *PlaybackSession, source PlaybackMediaSource, nodeURL string) bool {
	current, ok := h.playbackStore.Get(play.ID)
	if !ok || current.CompatToken != play.CompatToken || h.tm.GetTranscodeSession(play.UpstreamSessionID) != nil {
		return false
	}
	upstream, err := h.sessionMgr.GetSession(play.UpstreamSessionID)
	if err != nil || !publishedCompatWorker(current, upstream, source) || !sameCompatNode(upstream.TranscodeNodeURL, nodeURL) {
		return false
	}
	selected := findMediaSource(current, source.ID)
	return selected != nil && compatRecipeMatchesSource(current.Recipe, *selected) && h.compatWorkerServing(nodeURL)
}

func (h *PlaybackHandler) compatWorkerServing(nodeURL string) bool {
	health, ok := h.NodePlanner.(compatTranscodeNodeHealth)
	drain, canDrain := h.NodePlanner.(compatTranscodeNodeDrain)
	return ok && health.TranscodeNodeHealthy(nodeURL) && canDrain && !drain.TranscodeNodeDrained(nodeURL)
}

func (h *PlaybackHandler) releaseCompatReservation(sessionID string, reservation nodepool.Reservation) {
	if releaser, ok := h.NodePlanner.(interface {
		ReleaseReservation(string, nodepool.Reservation)
	}); ok {
		releaser.ReleaseReservation(sessionID, reservation)
	} else {
		h.releaseCompatSessionReservation(sessionID)
	}
}

// The writer has already started. Drop only what this reader added.
func (h *PlaybackHandler) releaseCompatReadReservation(sessionID string, plan nodepool.Plan) {
	if plan.ProxyNode == nil {
		return
	}
	if plan.ReusesTranscode {
		h.releaseCompatReservation(sessionID, plan.Reservation)
	} else {
		h.releaseCompatProxyReservation(sessionID, plan.Reservation)
	}
}

func (h *PlaybackHandler) releaseCompatProxyReservation(sessionID string, reservation nodepool.Reservation) {
	if releaser, ok := h.NodePlanner.(interface {
		ReleaseReservationProxy(string, nodepool.Reservation)
	}); ok {
		releaser.ReleaseReservationProxy(sessionID, reservation)
	} else if releaser, ok := h.NodePlanner.(compatSessionProxyReservationReleaser); ok {
		releaser.ReleaseSessionProxy(sessionID)
	}
}

// A worker can restart on the same URL while a playlist request is
// waiting. Check both the local job and the durable selection before
// updating or clearing the route.
type compatWorkerRoute struct {
	generation string
	node       string
	source     PlaybackMediaSource
	hold       nodepool.Reservation
}

func (w *compatWorkerRoute) matches(current, play *PlaybackSession) bool {
	if w.hold.WorkerReplaced() || w.generation != current.WorkerGeneration {
		return false
	}
	source, node := w.source, w.node
	if current.Terminal || !current.TranscodeStarted || current.CompatToken != play.CompatToken ||
		current.UpstreamSessionID != play.UpstreamSessionID || !compatRecipeMatchesSource(current.Recipe, source) ||
		(current.Recipe.SessionID != "" && current.Recipe.SessionID != play.UpstreamSessionID) || !sameCompatNode(current.Recipe.TranscodeNodeURL, node) {
		return false
	}
	selected := findMediaSource(current, source.ID)
	return selected != nil && compatRecipeMatchesSource(current.Recipe, *selected)
}

func writeCompatTranscodeError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errToneMapCapabilityUnavailable),
		errors.Is(err, errAudioDownmixCapabilityUnavailable),
		errors.Is(err, errCompatRecipeSourceMismatch),
		errors.Is(err, playback.ErrToneMapSourceValidationUnavailable),
		errors.Is(err, playback.ErrToneMapExecutorUnavailable):
		slog.Warn("compat transcode unavailable", "component", "jellycompat", "error", err)
		writeError(w, http.StatusServiceUnavailable, "TranscodeUnavailable", "Transcode is temporarily unavailable")
	case errors.Is(err, tonemap.ErrSourceRevisionChanged):
		slog.Warn("compat transcode source changed", "component", "jellycompat", "error", err)
		writeError(w, http.StatusUnsupportedMediaType, "TranscodeUnsupported", "The media source changed; refresh playback information")
	case errors.Is(err, tonemap.ErrSourcePreflightRejected):
		writeError(w, http.StatusUnsupportedMediaType, "TranscodeUnsupported", "The media source is unsupported by the selected tone-map executor")
	case errors.Is(err, scanner.ErrFileNotFound):
		writeError(w, http.StatusNotFound, "NotFound", "Media file not found")
	case errors.Is(err, errCompatFileLookupUnavailable):
		slog.Warn("compat transcode file lookup failed", "component", "jellycompat", "error", logredact.SanitizeText(err.Error()))
		writeSessionCheckUnavailable(w)
	case errors.Is(err, errCompatUpstreamSessionGone):
		// As the segment route answers a rebuild whose session is gone.
		writeError(w, http.StatusNotFound, "NotFound", "Upstream session not found")
	case errors.Is(err, errTranscode4KDisallowed):
		writeError(w, http.StatusForbidden, "Forbidden", "4K video transcoding is disabled on this server")
	case errors.Is(err, errHDRTranscodeUnsupported):
		writeError(w, http.StatusUnsupportedMediaType, "TranscodeUnsupported", err.Error())
	case errors.Is(err, errRemoteAtCapacity):
		writeError(w, http.StatusServiceUnavailable, compatRouteCapacityUnavailableCode, "No transcode worker has a free slot")
	case errors.Is(err, errRemoteTranscodeStartFailed), errors.Is(err, errRemoteSoftwareToneMapStartFailed):
		writeError(w, http.StatusBadGateway, "TranscodeStartFailed", "No remote transcode executor could start the stream")
	case errors.Is(err, playback.ErrKeyframePlanChanged):
		// No rebuild can serve the playlist the player holds, so the session
		// is gone, as for one that has ended.
		writeError(w, http.StatusNotFound, "NotFound", "Transcode session not found")
	case errors.Is(err, playback.ErrManifestNotReady), errors.Is(err, playback.ErrKeyframePlanUnavailable):
		writeError(w, http.StatusServiceUnavailable, "NotReady", "Transcode playlist not ready")
	case errors.Is(err, playback.ErrTranscodeFailed):
		writeError(w, http.StatusInternalServerError, "TranscodeFailed", "Transcode session failed")
	default:
		writeCompatUpstreamError(w, err)
	}
}

func isCompatToneMapExecutionError(err error) bool {
	return errors.Is(err, tonemap.ErrSourceRevisionChanged) ||
		errors.Is(err, tonemap.ErrSourcePreflightRejected) ||
		errors.Is(err, playback.ErrToneMapSourceValidationUnavailable) ||
		errors.Is(err, playback.ErrToneMapExecutorUnavailable)
}

// HandleHLSManifest serves the compat playlist route used after the master URL.
func (h *PlaybackHandler) HandleHLSManifest(w http.ResponseWriter, r *http.Request) {
	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Unauthorized", "Missing authentication token")
		return
	}
	playSessionID := chiURLParam(r, "playlistId")
	playSession, ok := h.lookupOwnPlaySession(w, r, session, playSessionID)
	if !ok {
		return
	}
	source := compatChildHLSSource(playSession, firstNonEmpty(r.URL.Query().Get("MediaSourceId"), r.URL.Query().Get("mediaSourceId")))
	if source == nil {
		writeError(w, http.StatusBadRequest, "BadRequest", "Media source is required")
		return
	}
	if !validateCompatAudioV2RouteIdentity(w, r, playSession, source, chiURLParam(r, "id"), firstNonEmpty(r.URL.Query().Get("MediaSourceId"), r.URL.Query().Get("mediaSourceId"))) {
		return
	}
	if !validateCompatHLSRoute(w, r, *source) {
		return
	}
	if !h.requireCompatChildHLSRoute(w, playSession, *source) {
		return
	}
	// Before ensureTranscodeManifest, for the same reason as the master manifest.
	attachCompatStream(r.Context(), session, playSession, source.FileID)
	if playSession.Recipe != nil && playSession.Recipe.TranscodeNodeURL != "" {
		if h.remoteCompatDenied(r.Context(), playSession) {
			writeCompatSessionEnded(w)
			return
		}
		var manifest []byte
		local, relayErr := h.relayRemoteCompat(r.Context(), playSession, func(nodeURL string) error {
			var err error
			manifest, err = h.fetchRemoteCompatManifest(r.Context(), nodeURL, playSession.UpstreamSessionID)
			return err
		})
		if relayErr != nil {
			writeError(w, http.StatusBadGateway, "TranscodeUnavailable", "Remote transcode manifest is unavailable")
			return
		}
		if !local {
			writeCompatManifest(w, r, manifest, playSession, *source, h.compatSegmentDuration())
			return
		}
		// The transcode moved to this process; serve it locally below.
		playSession = h.refreshPlaySession(playSession)
	}

	// Ensure the transcode process is running.
	manifest, err := h.ensureTranscodeManifest(r.Context(), session, playSession.ID, *source)
	if err == nil {
		// Local-fallback path: the upstream session was minted in here, so this
		// is the first point at which the observation can carry the merged view's
		// canonical key. No-op when the earlier attach already succeeded.
		playSession = h.refreshPlaySession(playSession)
		attachCompatStream(r.Context(), session, playSession, source.FileID)
	}
	if err != nil {
		writeCompatTranscodeError(w, err)
		return
	}

	writeCompatManifest(w, r, manifest, playSession, *source, h.compatSegmentDuration())
}

// HandleHLSSegment proxies HLS segment requests through compat-owned routes.
// If a segment doesn't exist yet (seek beyond transcoded range), it restarts
// the transcode from the requested position and waits for the segment.
func (h *PlaybackHandler) HandleHLSSegment(w http.ResponseWriter, r *http.Request) {
	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Unauthorized", "Missing authentication token")
		return
	}

	playSessionID := chiURLParam(r, "playlistId")
	playSession, ok := h.lookupOwnPlaySession(w, r, session, playSessionID)
	if !ok {
		return
	}
	if playSession.UpstreamSessionID == "" {
		writeError(w, http.StatusNotFound, "NotFound", "Playback session not found")
		return
	}
	source := compatChildHLSSource(playSession, firstNonEmpty(r.URL.Query().Get("MediaSourceId"), r.URL.Query().Get("mediaSourceId")))
	if source == nil {
		writeError(w, http.StatusBadRequest, "BadRequest", "Media source is required")
		return
	}
	if !validateCompatAudioV2RouteIdentity(w, r, playSession, source, chiURLParam(r, "id"), firstNonEmpty(r.URL.Query().Get("MediaSourceId"), r.URL.Query().Get("mediaSourceId"))) {
		return
	}
	if !validateCompatHLSRoute(w, r, *source) {
		return
	}
	if !h.requireCompatChildHLSRoute(w, playSession, *source) {
		return
	}
	segmentSourceFileID := source.FileID
	attachCompatStream(r.Context(), session, playSession, segmentSourceFileID)
	name := chiURLParam(r, "segmentId")
	ext := chiURLParam(r, "segmentContainer")
	requestedSegment := -1
	if segNum, parseErr := playback.ParseSegmentNumber(name); parseErr == nil {
		requestedSegment = segNum
	}
	// Whichever path below serves or relays the segment, it is playback
	// progress once its bytes are out, unless it is one of the few segments
	// just counted. A name without an index is an init segment, which a player
	// that is playing follows with media. Like the rest of this handler it is
	// not contact, which only reports and pings refresh.
	if requestedSegment >= 0 {
		upstreamSessionID := playSession.UpstreamSessionID
		w = httpstream.NotifySegmentDelivery(w, r, func() {
			h.sessionMgr.TouchPlayback(upstreamSessionID, requestedSegment)
		})
	}
	playSession, err := h.prepareCompatSegmentRecipe(r.Context(), playSession, *source)
	if err != nil {
		writeCompatTranscodeError(w, err)
		return
	}
	if playSession.Recipe != nil && playSession.Recipe.TranscodeNodeURL != "" {
		if h.remoteCompatDenied(r.Context(), playSession) {
			writeCompatSessionEnded(w)
			return
		}
		segmentName := name + "." + ext
		local, relayErr := h.relayRemoteCompat(r.Context(), playSession, func(nodeURL string) error {
			return h.proxyRemoteCompatSegment(w, r, nodeURL, playSession.UpstreamSessionID, segmentName)
		})
		if relayErr != nil {
			writeError(w, http.StatusBadGateway, "TranscodeUnavailable", "Remote transcode segment is unavailable")
			return
		}
		if !local {
			return
		}
		// The transcode moved to this process: serve the segment from the
		// local reconstruction below, after the local capability checks.
		playSession, err = h.prepareCompatSegmentRecipe(r.Context(), h.refreshPlaySession(playSession), *source)
		if err != nil {
			writeCompatTranscodeError(w, err)
			return
		}
	}

	// Recover the playback session and local runtime as one transaction. If a
	// frozen tone-map recipe cannot be rebuilt, the manager rolls back the exact
	// provisional playback session before this handler returns an error.
	// The master binds its route after persisting the executable recipe, so
	// overlay that durable assignment before reconstructing from a child request.
	card := h.upstreamRecipeCard(playSession, session, *source, playSession.UpstreamPlayMethod)
	_, transcodeSession, status, reconstructErr := h.tm.LoadOrReconstructTranscodeWithError(
		r.Context(), h.sessionMgr.GetSession, playSession.UpstreamSessionID,
		session.StreamAppUserID, requestedSegment, &card,
	)
	switch status {
	case playback.SessionMissing:
		writeError(w, http.StatusNotFound, "NotFound", "Upstream session not found")
		return
	case playback.SessionLoadFailed:
		writeError(w, http.StatusInternalServerError, "ServerError", "Failed to load upstream session")
		return
	case playback.SessionForbidden:
		writeError(w, http.StatusForbidden, "Forbidden", "Session belongs to another user")
		return
	case playback.SessionUnavailable:
		writeCompatTranscodeError(w, reconstructErr)
		return
	case playback.SessionUnauthorized:
		// Defensive against invariant drift, not a reachable path: this caller
		// resolves a non-zero user before loading. Falling through would
		// dereference the nil session the status carries.
		writeError(w, http.StatusUnauthorized, "Unauthorized", "Authentication required")
		return
	}

	if transcodeSession == nil {
		writeError(w, http.StatusNotFound, "NotFound", "Transcode session not found")
		return
	}
	// The manager can adopt a runtime registered after the precheck above.
	// Revalidate the byte-affecting audio tuple before serving a segment.
	if !compatLiveTranscodeMatchesAudioSource(transcodeSession, *source) {
		writeCompatTranscodeError(w, errCompatRecipeSourceMismatch)
		return
	}

	const compatLogComponent = "jellycompat"
	segmentName := name + "." + ext
	segmentLease, err := playback.OpenSegmentWithRecovery(r.Context(), transcodeSession, segmentName, playback.SegmentRecoveryOptions{
		SessionID:         playSession.UpstreamSessionID,
		Component:         compatLogComponent,
		PlaySession:       playSessionFingerprint(playSessionID),
		SegmentNumberName: name,
		Restart: func(ctx context.Context, segNum int, seenGeneration time.Time) (playback.SegmentRecoveryTarget, bool, error) {
			return h.tm.RestartSegmentLocked(ctx, playSession.UpstreamSessionID, transcodeSession, segNum, seenGeneration)
		},
	})
	if err != nil {
		if h.tm.ServePastEndOfStream(r.Context(), w, transcodeSession, compatRecipeFileID(playSession, *source), segmentName, err) {
			return
		}
		if r.Context().Err() != nil {
			// net/http also ends the context of a client that only
			// half-closed and is still reading. Answer it as a timed-out
			// wait would: writing nothing reaches it as an empty 200.
			err = playback.ErrSegmentNotFound
		}
		status, code, message := hlsSegmentErrorResponse(err)
		writeError(w, status, code, message)
		return
	}

	defer func() { _ = segmentLease.Close() }()
	sw := httpstream.NewRollingDeadlineWriter(w)
	http.ServeContent(sw, r, segmentLease.Info.Name(), segmentLease.Info.ModTime(), segmentLease.File)
	if r.Method == http.MethodGet &&
		sw.CompletedFullResponse(segmentLease.Info.Size()) {
		if segNum, parseErr := playback.ParseSegmentNumber(name); parseErr == nil {
			transcodeSession.ReportSegmentDownloadedForGeneration(segNum, segmentLease.Generation)
		}
	}
}

func writeCompatMasterManifest(w http.ResponseWriter, r *http.Request, manifest []byte, playSession *PlaybackSession, source PlaybackMediaSource, segmentDuration int) {
	if compatHLSCopiesVideo(source) {
		manifest = generateCompatCopyVideoMasterManifest(
			source,
			playSession.RouteItemID,
			playSession.ID,
			compatHLSRoutePathSegment(source),
		)
	}
	writeCompatManifest(w, r, manifest, playSession, source, segmentDuration)
}

func writeCompatManifest(w http.ResponseWriter, r *http.Request, manifest []byte, playSession *PlaybackSession, source PlaybackMediaSource, segmentDuration int) {
	if manifest == nil {
		manifest = generateFullManifest(source.Version.Duration, segmentDuration, compatHLSUsesFMP4(source), playSession.InitialSeekSeconds)
	}
	playback.WriteHLSManifest(w, r, rewriteManifest(manifest, playSession.RouteItemID, playSession.ID, source.ID, compatHLSRoutePathSegment(source)))
}

// remoteCompatDenied reports whether the deny marker revokes the remote
// transcode a relay is about to forward to. Every relay to a transcode node
// checks it before it signs the request: the transport id, which is the
// upstream playback session's, and the recipe's playback session when it
// differs. The local direct-play and progressive remux path checks it too,
// before it reuses the play's upstream session. A live node runtime that a failed stop left behind is thereby
// never reached.
func (h *PlaybackHandler) remoteCompatDenied(ctx context.Context, playSession *PlaybackSession) bool {
	if h.StreamDeny == nil || playSession == nil {
		return false
	}
	transportID := playSession.UpstreamSessionID
	if h.StreamDeny.Denied(ctx, transportID) {
		return true
	}
	if playSession.Recipe == nil {
		return false
	}
	sessionID := playSession.Recipe.SessionID
	return sessionID != "" && sessionID != transportID && h.StreamDeny.Denied(ctx, sessionID)
}

// headMasterManifest answers a HEAD on a master playlist without starting
// playback: 410 when the play's upstream session was denied, 404 for a missing
// file, a retryable 503 when the file lookup fails, and otherwise the
// playlist's headers with no body. Those omit Content-Encoding and
// Content-Length: the playlist exists only once a GET starts the transcode,
// which a HEAD must not do.
func (h *PlaybackHandler) headMasterManifest(w http.ResponseWriter, r *http.Request, playSession *PlaybackSession, fileID int) {
	if h.remoteCompatDenied(r.Context(), playSession) {
		writeCompatSessionEnded(w)
		return
	}
	if h.fileResolver == nil {
		writeError(w, http.StatusInternalServerError, "ServerError", "File resolver not available")
		return
	}
	if _, err := h.fileResolver.GetByID(r.Context(), fileID); err != nil {
		writeCompatFileLookupError(w, r, fileID, err)
		return
	}
	playback.SetHLSManifestHeaders(w.Header())
	w.WriteHeader(http.StatusOK)
}

// writeCompatSessionEnded answers a relay request for a denied session: 410,
// no media bytes.
func writeCompatSessionEnded(w http.ResponseWriter) {
	writeError(w, http.StatusGone, "PlaybackSessionEnded", "Playback session ended")
}

func (h *PlaybackHandler) fetchRemoteCompatManifest(ctx context.Context, nodeURL, upstreamSessionID string) ([]byte, error) {
	target := nodepool.NodeEndpoint(nodeURL, "/transcode/"+url.PathEscape(upstreamSessionID)+"/master.m3u8")
	query := url.Values{playback.SourceTimelineQueryParam: []string{"1"}}
	target += "?" + query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	if err := nodeauth.SignTranscode(req, nodeURL, h.NodeKeys); err != nil {
		if transcodeproxy.NodeUnsignable(err) {
			transcodeproxy.WarnNodeUnsignable(ctx, "jellycompat", nodeURL, err)
		}
		return nil, err
	}
	resp, err := transcodeproxy.DoNode(transcodeproxy.NodeClient(), req, nodeURL, "stream")
	if err != nil {
		nodepool.ReportConnectFailure(h.NodePlanner, nodeURL, err)
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		if transcodeproxy.NodeRefusedRelay(resp.StatusCode) {
			transcodeproxy.WarnNodeRefusedRelay(ctx, "jellycompat", nodeURL, resp.StatusCode, h.NodeKeys)
		}
		if resp.StatusCode == http.StatusNotFound {
			return nil, errCompatUpstreamSessionGone
		}
		return nil, fmt.Errorf("remote manifest status %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 4<<20))
}

// proxyRemoteCompatSegment relays one segment from a transcode node and writes
// the answer. When the node cannot be reached at all it writes nothing and
// returns the error (see nodepool.IsConnectFailure), so the caller can move
// the transcode and retry; every other outcome is written and returns nil.
func (h *PlaybackHandler) proxyRemoteCompatSegment(w http.ResponseWriter, r *http.Request, nodeURL, upstreamSessionID, segmentName string) error {
	path := "/transcode/" + url.PathEscape(upstreamSessionID) + "/segment/" + url.PathEscape(segmentName)
	target := nodepool.NodeEndpoint(nodeURL, path)
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, target, nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "ServerError", "Failed to build remote segment request")
		return nil
	}
	if err := nodeauth.SignTranscode(req, nodeURL, h.NodeKeys); err != nil {
		if transcodeproxy.NodeUnsignable(err) {
			// Unavailable to this server, not moved off: a registry that is
			// empty or stale here could sign for no node at all.
			transcodeproxy.WarnNodeUnsignable(r.Context(), "jellycompat", nodeURL, err)
			writeError(w, http.StatusBadGateway, "TranscodeUnavailable", "Remote transcode segment is unavailable")
			return nil
		}
		writeError(w, http.StatusInternalServerError, "ServerError", "Failed to build remote segment request")
		return nil
	}
	transcodeproxy.PrepareRequest(req, r)
	resp, err := transcodeproxy.DoNode(transcodeproxy.NodeClient(), req, nodeURL, "stream")
	if err != nil {
		nodepool.ReportConnectFailure(h.NodePlanner, nodeURL, err)
		if nodepool.IsConnectFailure(err) && r.Context().Err() == nil {
			return err
		}
		writeError(w, http.StatusBadGateway, "TranscodeUnavailable", "Remote transcode segment is unavailable")
		return nil
	}
	defer func() { _ = resp.Body.Close() }()
	if transcodeproxy.NodeRefusedRelay(resp.StatusCode) {
		transcodeproxy.WarnNodeRefusedRelay(r.Context(), "jellycompat", nodeURL, resp.StatusCode, h.NodeKeys)
		writeError(w, http.StatusBadGateway, "TranscodeUnavailable", "Remote transcode segment is unavailable")
		return nil
	}
	generation := resp.Header.Get(transcodeproxy.GenerationHeader)
	transcodeproxy.CopyResponseHeaders(w.Header(), resp.Header)
	sw := httpstream.NewRollingDeadlineWriter(w)
	sw.WriteHeader(resp.StatusCode)
	if _, copyErr := io.Copy(sw, resp.Body); copyErr != nil {
		if r.Context().Err() == nil && errors.Is(copyErr, nodepool.ErrNodeNotAnswering) {
			slog.WarnContext(r.Context(), "transcode node stopped answering during relay body read", "component", "jellycompat", "error", logredact.SanitizeText(copyErr.Error()), "node", logredact.SanitizeURL(nodeURL), "playback_session_id", upstreamSessionID)
		}
		if r.Context().Err() == nil {
			// A clean end would let a chunked client accept the short body as complete.
			panic(http.ErrAbortHandler)
		}
		return nil
	}
	if generation != "" && r.Method == http.MethodGet && sw.CompletedFullResponse(transcodeproxy.FullRepresentationSize(resp)) {
		if err := transcodeproxy.Acknowledge(r.Context(), transcodeproxy.NodeClient(), nodepool.NodeEndpoint(nodeURL, ""), path, h.NodeKeys, generation); err != nil {
			slog.WarnContext(r.Context(), "acknowledge Jellyfin-compatible transcode segment", "component", "jellycompat", "error", err, "playback_session_id", upstreamSessionID)
		}
	}
	return nil
}

// relayRemoteCompat runs relay against the transcode node that runs the play
// session's transcode. When the node cannot be reached, the transcode moves to
// another executor (moveCompatTranscodeOffNode) and relay runs again against
// the new node. local is true when the transcode now runs in this process, and
// the caller serves the request through its local path. err is the relay's own
// error, joined with the move's when the move failed.
func (h *PlaybackHandler) relayRemoteCompat(ctx context.Context, playSession *PlaybackSession, relay func(nodeURL string) error) (local bool, err error) {
	nodeURL := playSession.Recipe.TranscodeNodeURL
	// Nodes this request already found unreachable. The pool can list them as
	// healthy until its next sweep, so each move leaves all of them out.
	var failedNodes []string
	for hop := 0; ; hop++ {
		relayErr := relay(nodeURL)
		if relayErr == nil || !nodepool.IsConnectFailure(relayErr) || ctx.Err() != nil || hop >= compatMaxMoveHops {
			return false, relayErr
		}
		slog.WarnContext(ctx, "Jellyfin-compatible transcode node unreachable from the relay", "component", "jellycompat",
			"node", logredact.SanitizeURL(nodeURL), "error", logredact.SanitizeText(relayErr.Error()),
			"playback_session_id", playSession.UpstreamSessionID)
		next, moveErr := h.moveCompatTranscodeOffNode(ctx, playSession.UpstreamSessionID, nodeURL, failedNodes...)
		if moveErr != nil {
			slog.WarnContext(ctx, "could not move a Jellyfin-compatible transcode off an unreachable node", "component", "jellycompat",
				"node", logredact.SanitizeURL(nodeURL), "error", logredact.SanitizeText(moveErr.Error()),
				"playback_session_id", playSession.UpstreamSessionID)
			return false, errors.Join(relayErr, moveErr)
		}
		if next == "" {
			return true, nil
		}
		failedNodes = append(failedNodes, nodeURL)
		nodeURL = next
	}
}

func (h *PlaybackHandler) prepareCompatSegmentRecipe(
	ctx context.Context,
	playSession *PlaybackSession,
	source PlaybackMediaSource,
) (*PlaybackSession, error) {
	if playSession == nil || h.tm == nil {
		return playSession, nil
	}
	if live := h.tm.GetTranscodeSession(playSession.UpstreamSessionID); live != nil {
		if compatLiveTranscodeMatchesAudioSource(live, source) {
			return playSession, nil
		}
		return nil, errCompatRecipeSourceMismatch
	}
	if !compatRecipeMatchesSource(playSession.Recipe, source) {
		// A local API pod can repair a stale card from the current frozen source.
		// Never replace a remote executor here: its owning node must be restarted
		// through the normal audio-selection/manifest flow and attest v2 itself.
		if h.sessionMgr == nil {
			return nil, errCompatRecipeSourceMismatch
		}
		upstream, err := h.sessionMgr.GetSession(playSession.UpstreamSessionID)
		if err != nil || upstream == nil || upstream.TranscodeNodeURL != "" {
			return nil, errCompatRecipeSourceMismatch
		}
		if _, err = h.ensureTranscodeSession(ctx, playSession.ID, playSession.UpstreamSessionID, source); err != nil {
			return nil, err
		}
		playSession = h.refreshPlaySession(playSession)
		if playSession == nil || !compatRecipeMatchesSource(playSession.Recipe, source) {
			return nil, errCompatRecipeSourceMismatch
		}
	}
	if playSession.Recipe.TranscodeNodeURL == "" {
		if err := h.requireLocalAudioDownmixCapability(ctx, compatHLSRecipeSourceAudioChannels(source)); err != nil {
			return nil, err
		}
	}
	return playSession, nil
}

// hlsSegmentErrorResponse maps a segment-retrieval error to a Jellyfin-faithful
// HTTP status. A manifest that is not ready is transient and remains retryable.
// A segment that is absent (ErrSegmentNotFound) or whose transcode
// process started and then exited non-zero (ErrTranscodeFailed, surfaced by
// WaitForSegment after the recovery/restart path is exhausted) will never
// materialize. Jellyfin serves both as 404: its DynamicHls segment handler falls
// through to a PhysicalFileResult for the missing file, which ASP.NET returns as
// 404, never 500. Reserve 500 for genuinely unexpected errors (e.g. a stat
// failure on a file that does exist).
func hlsSegmentErrorResponse(err error) (status int, code, message string) {
	switch {
	case errors.Is(err, tonemap.ErrSourceRevisionChanged):
		return http.StatusUnsupportedMediaType, "TranscodeUnsupported", "The media source changed; refresh playback information"
	case errors.Is(err, playback.ErrToneMapSourceValidationUnavailable):
		return http.StatusServiceUnavailable, "TranscodeUnavailable", "Transcode is temporarily unavailable"
	case errors.Is(err, playback.ErrToneMapExecutorUnavailable):
		return http.StatusServiceUnavailable, "TranscodeUnavailable", "Transcode is temporarily unavailable"
	case errors.Is(err, playback.ErrManifestNotReady):
		return http.StatusServiceUnavailable, "NotReady", "Transcode playlist not ready"
	case errors.Is(err, tonemap.ErrSourcePreflightRejected):
		return http.StatusUnsupportedMediaType, "TranscodeUnsupported", "The media source is unsupported by the selected tone-map executor"
	case errors.Is(err, playback.ErrSegmentNotFound), errors.Is(err, playback.ErrTranscodeFailed):
		return http.StatusNotFound, "NotFound", "Segment not found"
	default:
		return http.StatusInternalServerError, "ServerError", "Failed to load segment"
	}
}

// HandleSubtitleStream proxies subtitle requests through the native stream subtitle route.
func (h *PlaybackHandler) HandleSubtitleStream(w http.ResponseWriter, r *http.Request) {
	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Unauthorized", "Missing authentication token")
		return
	}

	// Subtitle DeliveryUrls are authenticated API-origin auxiliaries published
	// before the primary media route is selected. A proxy egress assignment
	// therefore governs the file or HLS transport, not this sidecar resource.
	playSession, source, err := h.resolvePlaybackRoute(r, session, chiURLParam(r, "routeItemId"), chiURLParam(r, "routeMediaSourceId"))
	if writeIfPlaySessionUnreadable(w, r, err) {
		return
	}
	if err != nil || source == nil {
		writeError(w, http.StatusNotFound, "NotFound", "Playback session not found")
		return
	}

	if h.fileResolver == nil {
		writeError(w, http.StatusInternalServerError, "ServerError", "File resolver not available")
		return
	}
	file, err := h.fileResolver.GetByID(r.Context(), source.FileID)
	if err != nil {
		writeCompatFileLookupError(w, r, source.FileID, err)
		return
	}
	// Identity is fully known here. The later 400/404 branches for a bad index or
	// a missing subtitle then record an outcome on a real session, which is
	// correct: they are failures by an already-authorized principal.
	attachCompatStream(r.Context(), session, playSession, source.FileID)
	segmentPTSOffset := compatSubtitleSegmentPTSOffset90k(playSession.UpstreamPlayMethod, *source, file)

	routeIndex := chiURLParam(r, "routeIndex")
	trackIndex, parseErr := strconv.Atoi(routeIndex)
	if parseErr != nil {
		writeError(w, http.StatusBadRequest, "BadRequest", "Invalid subtitle index")
		return
	}
	requestedFormat := strings.ToLower(strings.TrimSpace(chiURLParam(r, "routeFormat")))
	if requestedFormat == "" {
		requestedFormat = "vtt"
	}

	// A stored subtitle's issued URL names it by ID, so deleting an earlier
	// stored subtitle cannot move the URL onto whichever one now holds its
	// stream index. A URL without the ID (built by the client) resolves by
	// position below.
	if storedIDs := newCaseInsensitiveQuery(r.URL.Query()).Values(storedSubtitleIDQuery); len(storedIDs) > 0 {
		storedID, parseErr := strconv.Atoi(storedIDs[0])
		if parseErr != nil {
			// The server never issues a malformed ID.
			writeError(w, http.StatusNotFound, "NotFound", "Subtitle not found")
			return
		}
		sub, lookupErr := h.findStoredSubtitle(r.Context(), file.ID, storedID)
		if lookupErr != nil {
			writeError(w, http.StatusInternalServerError, "ServerError", "Failed to load subtitle")
			return
		}
		if sub == nil {
			writeError(w, http.StatusNotFound, "NotFound", "Subtitle not found")
			return
		}
		h.serveStoredSubtitle(w, r, *sub, requestedFormat, segmentPTSOffset)
		return
	}

	// Check for external subtitles first.
	for i, sub := range file.ExternalSubtitles {
		if externalSubtitleRouteIndex(file, i) == trackIndex {
			// A sidecar's timing correction can change behind the same URL.
			w.Header().Set("Cache-Control", "private, no-cache")
			if subtitles.SupportsRetime(subtitles.SubtitleFormat(sub.Format)) {
				data, err := playback.LoadExternalSubtitle(r.Context(), h.ExternalTimings, file.ID, sub)
				if err != nil {
					writeError(w, http.StatusInternalServerError, "ServerError", "Failed to load subtitle")
					return
				}
				h.subtitlePlayed(r, subtitles.SyncTarget{MediaFileID: file.ID, ExternalPath: sub.Path})
				h.deliverTextSubtitle(w, r, sub.Format, data, requestedFormat, segmentPTSOffset)
				return
			}
			// Serve ASS/SSA as raw data when requested.
			if requestedFormat == "ass" && playback.IsASS(sub.Format) {
				data, readErr := fspath.ReadFile(sub.Path)
				if readErr != nil {
					writeError(w, http.StatusInternalServerError, "ServerError", "Failed to load subtitle")
					return
				}
				h.deliverSubtitle(w, r, "ass", data, segmentPTSOffset)
				return
			}
			if requestedFormat == "srt" && subtitleCanServeSRT(sub.Format) {
				data, readErr := fspath.ReadFile(sub.Path)
				if readErr != nil {
					writeError(w, http.StatusInternalServerError, "ServerError", "Failed to load subtitle")
					return
				}
				h.deliverSubtitle(w, r, requestedFormat, data, segmentPTSOffset)
				return
			}
			data, subErr := playback.LoadExternalSubtitleAsVTT(r.Context(), sub, h.FFmpegPath)
			if subErr != nil {
				writeError(w, http.StatusInternalServerError, "ServerError", "Failed to load subtitle")
				return
			}
			h.deliverSubtitle(w, r, "vtt", data, segmentPTSOffset)
			return
		}
	}

	// Check downloaded subtitles (from blob storage).
	if h.SubtitleRepo != nil && h.SubtitleBlobs != nil {
		downloaded, _ := h.SubtitleRepo.ListDownloadedSubtitles(r.Context(), file.ID)
		// Compute the base index for downloaded subtitles to match how PlaybackInfo assigns them.
		// Downloaded subs are indexed after all existing streams (last existing index + 1).
		baseIndex := computeDownloadedSubBaseIndex(file)
		downloadedIndex := trackIndex - baseIndex
		if downloadedIndex >= 0 && downloadedIndex < len(downloaded) {
			h.serveStoredSubtitle(w, r, downloaded[downloadedIndex], requestedFormat, segmentPTSOffset)
			return
		}
	}

	embeddedOrdinal, embeddedTrack := findEmbeddedSubtitle(file, trackIndex)
	if embeddedOrdinal < 0 {
		writeError(w, http.StatusNotFound, "NotFound", "Subtitle not found")
		return
	}
	if playback.NeedsBurnIn(embeddedTrack.Codec) {
		writeError(w, http.StatusBadRequest, "BadRequest", "Subtitle requires burn-in")
		return
	}

	// Serve ASS/SSA as raw ASS when requested, preserving styled subtitle data.
	if requestedFormat == "ass" && playback.IsASS(embeddedTrack.Codec) {
		data, err := h.extractEmbeddedTextSubtitle(r.Context(), file, embeddedOrdinal, "ass")
		if err != nil {
			writeSubtitleExtractError(w, err)
			return
		}
		h.deliverSubtitle(w, r, "ass", data, segmentPTSOffset)
		return
	}

	data, subErr := h.extractEmbeddedTextSubtitle(r.Context(), file, embeddedOrdinal, "srt")
	if subErr != nil {
		writeSubtitleExtractError(w, subErr)
		return
	}
	format := "srt"
	if requestedFormat == "srt" && subtitleCanServeSRT(format) {
		h.deliverSubtitle(w, r, requestedFormat, data, segmentPTSOffset)
		return
	}
	vttData, convErr := playback.ConvertToVTT(data, format)
	if convErr != nil {
		writeError(w, http.StatusInternalServerError, "ServerError", "Failed to convert subtitle")
		return
	}
	h.deliverSubtitle(w, r, "vtt", vttData, segmentPTSOffset)
}

func findEmbeddedSubtitle(file *models.MediaFile, routeIndex int) (int, models.SubtitleTrack) {
	for i, track := range file.SubtitleTracks {
		if subtitleTrackRouteIndex(file, i, track) == routeIndex {
			return i, track
		}
	}
	return -1, models.SubtitleTrack{}
}

func subtitleTrackRouteIndex(file *models.MediaFile, ordinal int, track models.SubtitleTrack) int {
	if track.Index > 0 {
		return track.Index
	}
	return len(file.VideoTracks) + len(file.AudioTracks) + ordinal
}

func externalSubtitleRouteIndex(file *models.MediaFile, ordinal int) int {
	nextIndex := len(file.VideoTracks) + len(file.AudioTracks)
	for i, track := range file.SubtitleTracks {
		index := subtitleTrackRouteIndex(file, i, track)
		if index >= nextIndex {
			nextIndex = index + 1
		}
	}
	if nextIndex < 1 {
		nextIndex = 1
	}
	return nextIndex + ordinal
}

func subtitleCanServeSRT(format string) bool {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "srt", "subrip":
		return true
	default:
		return false
	}
}

// extractEmbeddedTextSubtitle serves one embedded text track: from the cache,
// a kept copy, or the file's index. When only a demux can produce it, the
// demux extracts every text track of the file at once, so switching to
// another track later does not read the whole source again.
func (h *PlaybackHandler) extractEmbeddedTextSubtitle(ctx context.Context, file *models.MediaFile, trackIndex int, format string) ([]byte, error) {
	// A kept copy of the track, or one read through the file's index, needs
	// no demux at all.
	ref := playback.EmbeddedSubtitleRefFor(file, trackIndex)
	if data, ok, err := h.SubtitleCache.ExtractSourcedText(ctx, file.FilePath, ref, trackIndex, format, h.FFmpegPath); ok || err != nil {
		return data, err
	}
	if ref != nil && ref.IndexOnly {
		return nil, playback.ErrSubtitleIndexOnly
	}
	want := playback.TextSubtitleTrack{Ordinal: trackIndex, Format: format}
	return h.SubtitleCache.ExtractTextTracks(ctx, file.FilePath, want, compatTextSubtitleTracks(file), h.extractTextSubtitleBatch,
		func(ctx context.Context) ([]byte, error) {
			return playback.ExtractSubtitleWithFormat(ctx, file.FilePath, trackIndex, format, h.FFmpegPath)
		})
}

// writeSubtitleExtractError answers a failed embedded text extraction: a
// node with no room for another demux (playback.ErrSubtitleReadsBusy) as a
// retryable 503, anything else as a 500.
func writeSubtitleExtractError(w http.ResponseWriter, err error) {
	if errors.Is(err, playback.ErrSubtitleReadsBusy) {
		w.Header().Set("Retry-After", strconv.Itoa(playback.SubtitleReadsRetryAfter))
		writeError(w, http.StatusServiceUnavailable, "ServiceUnavailable", "The server is busy; try again in a moment")
		return
	}
	writeError(w, http.StatusInternalServerError, "ServerError", "Failed to extract subtitle")
}

func (h *PlaybackHandler) extractTextSubtitleBatch(ctx context.Context, inputPath string, outputs []playback.TextSubtitleOutput) error {
	return playback.ExtractTextSubtitlesToFiles(ctx, inputPath, outputs, h.FFmpegPath)
}

// compatTextSubtitleTracks lists the text renditions of a file's embedded
// subtitle streams, indexed by their position among its subtitle streams. An
// index-only track is left out: FFmpeg can't demux it, and one stream it
// can't read fails the batch for every other track.
func compatTextSubtitleTracks(file *models.MediaFile) []playback.TextSubtitleTrack {
	codecs := make([]string, len(file.SubtitleTracks))
	for i, track := range file.SubtitleTracks {
		if !track.IndexOnly {
			codecs[i] = track.Codec
		}
	}
	return playback.TextSubtitleTracks(codecs)
}

// compatWarmTextSubtitlesTimeout bounds the file lookup that starts a warm.
const compatWarmTextSubtitlesTimeout = 10 * time.Second

// warmCompatTextSubtitles extracts a file's embedded text subtitles in the
// background. Jellyfin Web requests a track only when the viewer selects it,
// and the first extraction reads the whole source, which takes minutes for a
// large remux on network storage; starting it with playback makes a later
// switch instant.
func (h *PlaybackHandler) warmCompatTextSubtitles(fileID int) {
	if h.SubtitleCache == nil || h.fileResolver == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), compatWarmTextSubtitlesTimeout)
		file, err := h.fileResolver.GetByID(ctx, fileID)
		cancel()
		if err != nil || file == nil {
			return
		}
		h.SubtitleCache.WarmEmbeddedTextTracks(file.FilePath, compatTextSubtitleTracks(file), func(ordinal int) *playback.EmbeddedSubtitleRef {
			return playback.EmbeddedSubtitleRefFor(file, ordinal)
		}, h.extractTextSubtitleBatch, h.FFmpegPath)
	}()
}

const (
	compatStreamTypeAudio          = "Audio"
	compatStreamTypeSubtitle       = "Subtitle"
	compatSubtitleDeliveryExternal = "External"
)

// compatWarmsTextSubtitles reports whether PlaybackInfo should extract a
// source's embedded text subtitles ahead of time: the client fetches them
// from the server, and the viewer has not turned subtitles off entirely.
func compatWarmsTextSubtitles(subtitleMode string, streams []mediaStreamDTO) bool {
	return subtitleMode != compatSubtitleNone && compatFetchesEmbeddedTextSubtitles(streams)
}

// compatFetchesEmbeddedTextSubtitles reports whether the client will fetch an
// embedded text subtitle from the server rather than read it from the stream.
func compatFetchesEmbeddedTextSubtitles(streams []mediaStreamDTO) bool {
	return slices.ContainsFunc(streams, func(stream mediaStreamDTO) bool {
		return stream.Type == compatStreamTypeSubtitle && !stream.IsExternal && stream.IsTextSubtitleStream &&
			stream.DeliveryMethod == compatSubtitleDeliveryExternal
	})
}

type jellyfinSubtitleTrackEvent struct {
	ID                 string `json:"Id"`
	Text               string `json:"Text"`
	StartPositionTicks int64  `json:"StartPositionTicks"`
	EndPositionTicks   int64  `json:"EndPositionTicks"`
}

// jellyfinJSONSubtitle encodes WebVTT cues as Jellyfin's JSON subtitle
// document (TrackEvents).
func jellyfinJSONSubtitle(data []byte) ([]byte, error) {
	events := []jellyfinSubtitleTrackEvent{}
	if bytes.Contains(data, []byte(" --> ")) {
		cues, err := subtitles.ParseCues(data)
		if err != nil {
			return nil, err
		}
		for i, cue := range cues {
			events = append(events, jellyfinSubtitleTrackEvent{
				ID:                 strconv.Itoa(i + 1),
				Text:               strings.Join(cue.Lines, "\n"),
				StartPositionTicks: int64(cue.Start / (100 * time.Nanosecond)),
				EndPositionTicks:   int64(cue.End / (100 * time.Nanosecond)),
			})
		}
	}
	return json.Marshal(struct {
		TrackEvents []jellyfinSubtitleTrackEvent `json:"TrackEvents"`
	}{TrackEvents: events})
}

// HandleSessionPlaying handles POST /Sessions/Playing.
func (h *PlaybackHandler) HandleSessionPlaying(w http.ResponseWriter, r *http.Request) {
	h.handlePlaybackReport(w, r, false)
}

// HandleSessionPlayingProgress handles POST /Sessions/Playing/Progress.
func (h *PlaybackHandler) HandleSessionPlayingProgress(w http.ResponseWriter, r *http.Request) {
	h.handlePlaybackReport(w, r, false)
}

// HandleSessionPlayingStopped handles POST /Sessions/Playing/Stopped.
func (h *PlaybackHandler) HandleSessionPlayingStopped(w http.ResponseWriter, r *http.Request) {
	h.handlePlaybackReport(w, r, true)
}

// HandleDeleteActiveEncodings handles DELETE /Videos/ActiveEncodings.
//
// Jellyfin clients (e.g. JellyCon) call this endpoint when playback stops to
// signal the server to tear down any running HLS transcode for the session.
// Without it, the transcode process keeps running until the playback session
// TTL expires (default 6 h). We honour the request by stopping the transcode
// identified by the playSessionId query parameter.
func (h *PlaybackHandler) HandleDeleteActiveEncodings(w http.ResponseWriter, r *http.Request) {
	session := SessionFromContext(r.Context())
	if session == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	q := newCaseInsensitiveQuery(r.URL.Query())
	// DeviceId is intentionally ignored: Silo's playback store is keyed by
	// PlaySessionId, clients always send it, and Jellyfin's own teardown matches
	// by playSessionId (ignoring deviceId) whenever playSessionId is non-empty.
	playSessionID := q.Get("PlaySessionId")
	if playSessionID == "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	// Ownership guard (mirrors the Stopped report path): only the session's own
	// caller may tear it down, and a session with no upstream transcode yet has
	// nothing to tear down. The PlaybackSession is created by PlaybackInfo with
	// an empty UpstreamSessionID; it is only populated once the first manifest
	// request reaches ensureUpstreamPlayback. Deleting it before then would drop
	// a live session and 404 the pending manifest, so an unknown, not-owned, or
	// not-yet-started PlaySessionId is a uniform idempotent 204 no-op (no
	// cross-session teardown, no ownership oracle, no premature deletion).
	playSession, ok := h.playbackStore.GetFinalizable(playSessionID, session.Token)
	if !ok || playSession.Terminal || playSession.UpstreamSessionID == "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	fallback := compatScrobbleFallbackSession(session, playSession, nil, 0, false, false)
	playSession, upstreamSession, transcodeNodeURL, staged := h.stageCompatStop(r.Context(), playSession, fallback, nil, compatEncodingStop)
	switch {
	case staged:
		// stageCompatStop ran cleanup and scheduled the fallback delivery.
	case playSession.Terminal:
		// A concurrent stop staged its event while this request waited; that
		// stop owns delivery, so keep its record.
		h.cleanupPlaySession(r.Context(), playSession, upstreamSession, transcodeNodeURL)
	case upstreamSession == nil:
		// With no native session and no reported position, publishing a zero-value
		// fallback could move provider progress backwards. Keep only the terminal
		// authenticated mapping for a possible later Stopped report.
		if err := h.playbackStore.HideFromRouting(playSession.ID, playSession.CompatToken); err != nil {
			if !errors.Is(err, ErrSessionNotFound) {
				h.scheduleCompatTerminalHide(playSession.ID, playSession.CompatToken, playSession.ExpiresAt, 1)
			}
		} else if hidden, ok := h.playbackStore.GetFinalizable(playSession.ID, playSession.CompatToken); ok && hidden.Terminal {
			playSession = hidden
		}
		h.cleanupPlaySession(r.Context(), playSession, nil, transcodeNodeURL)
	default:
		playSession = h.deleteStoppedPlay(playSession)
		h.cleanupPlaySession(r.Context(), playSession, upstreamSession, transcodeNodeURL)
	}

	w.WriteHeader(http.StatusNoContent)
}

type compatStopReason int

const (
	compatEncodingStop compatStopReason = iota
	compatReportedStop
	compatFailedRequest
)

func (h *PlaybackHandler) teardownPlaySession(ctx context.Context, playSession *PlaybackSession) {
	h.endCompatPlay(ctx, playSession, nil, nil, compatFailedRequest)
}

// endCompatPlay stages the authoritative stop before resource cleanup,
// then delivers it through a leased durable record. The record is removed only
// after watch-sync accepts the event, so a provider-queue failure remains
// retryable by the client or the delayed ActiveEncodings fallback.
func (h *PlaybackHandler) endCompatPlay(
	ctx context.Context,
	playSession *PlaybackSession,
	fallbackSession *playback.Session,
	positionOverride *float64,
	reason compatStopReason,
) {
	playSession, upstreamSession, transcodeNodeURL, staged := h.stageCompatStop(ctx, playSession, fallbackSession, positionOverride, reason)
	switch {
	case staged:
		// stageCompatStop ran cleanup and started delivering the stop.
	case playSession.Terminal:
		// A late Stopped report without PositionTicks cannot replace a staged
		// fallback after ActiveEncodings already removed the native session. Keep
		// that durable event (or terminal shell) and retry its delivery instead of
		// deleting the only recoverable stop position.
		h.cleanupPlaySession(ctx, playSession, upstreamSession, transcodeNodeURL)
		if playSession.TerminalScrobbleEvent != nil {
			h.deliverCompatTerminalDetached(
				ctx,
				playSession.ID,
				playSession.CompatToken,
				playSession.TerminalAuthoritative,
				playSession.ExpiresAt,
				true,
			)
		}
	default:
		playSession = h.deleteStoppedPlay(playSession)
		h.cleanupPlaySession(ctx, playSession, upstreamSession, transcodeNodeURL)
	}
}

// A move between this server's last playlist and a stop can leave
// both the cache and the native session pointing at the previous worker.
func (h *PlaybackHandler) deleteStoppedPlay(play *PlaybackSession) *PlaybackSession {
	if removed := h.playbackStore.Delete(play.ID); removed != nil &&
		removed.CompatToken == play.CompatToken && removed.UpstreamSessionID == play.UpstreamSessionID {
		return removed
	}
	return play
}

// compatStopSnapshot returns the native session a stop finishes: the live one,
// or else a copy of fallbackSession. The copy's MediaFileID is the streamed
// file only when the play identified it. Otherwise it is 0, and the first
// listed version goes in RequestedMediaFileID: history still has a file to
// record, while nothing takes that guess as the streamed version (no credits).
func (h *PlaybackHandler) compatStopSnapshot(
	playSession *PlaybackSession,
	fallbackSession *playback.Session,
) (upstreamSession *playback.Session, transcodeNodeURL string) {
	if h.sessionMgr != nil {
		if current, err := h.sessionMgr.GetSession(playSession.UpstreamSessionID); err == nil {
			upstreamSession = current
			transcodeNodeURL = upstreamSession.TranscodeNodeURL
		}
	}
	if upstreamSession == nil && fallbackSession != nil {
		copy := *fallbackSession
		copy.ID = playSession.UpstreamSessionID
		if copy.MediaFileID <= 0 {
			if source := compatScrobbleSource(playSession, &copy, nil); source != nil {
				copy.RequestedMediaFileID = source.FileID
			}
		}
		upstreamSession = &copy
	}
	return upstreamSession, transcodeNodeURL
}

// cleanupPlaySession performs idempotent process/resource cleanup after the
// terminal provider event has been staged (or intentionally omitted).
func (h *PlaybackHandler) cleanupPlaySession(
	ctx context.Context,
	playSession *PlaybackSession,
	upstreamSession *playback.Session,
	transcodeNodeURL string,
) {
	// Use the worker on the row the stop hid or deleted. A replica's
	// native session may be missing or may still name a previous worker.
	if recipe := playSession.Recipe; playSession.TranscodeStarted && recipe != nil &&
		recipe.SessionID == playSession.UpstreamSessionID && recipe.TranscodeNodeURL != "" {
		transcodeNodeURL = recipe.TranscodeNodeURL
	}
	h.tm.CloseTranscodeSession(playSession.UpstreamSessionID, transcodeNodeURL)
	if h.sessionMgr != nil {
		// The play is over, so finish rather than stop the native session: its
		// finish hook records the play in watch and admin history. Mid-play
		// replacements keep using StopSession.
		if finisher, ok := h.sessionMgr.(sessionFinisher); ok {
			err := finisher.FinishSession(ctx, playSession.UpstreamSessionID)
			// The stop reached a replica without the native copy. Record the
			// play from the stop's snapshot, or, when the stop reported no
			// position, from the play's identity, which the finish hook
			// completes from the shared live row.
			if detached, ok := h.sessionMgr.(detachedFinisher); ok && errors.Is(err, playback.ErrSessionNotFound) {
				detached.FinishDetached(ctx, compatDetachedSnapshot(playSession, upstreamSession))
			}
		} else {
			_ = h.sessionMgr.StopSession(playSession.UpstreamSessionID)
		}
	}
	// A rebuild or a fresh start holds the session lifecycle lock from before it
	// starts FFmpeg until it has registered the transcode, so the close above
	// finds nothing while one is in flight. Wait for it and close what it
	// registered: the play is over, and nothing else would. The close above
	// stays outside the lock because a restart holds the lock through its hook,
	// which can wait on its FFmpeg context. That close cancels the context at
	// once; one under the lock would wait out restartHookTimeout first.
	unlock := h.tm.LockSessionLifecycle(playSession.UpstreamSessionID)
	h.tm.CloseTranscodeSession(playSession.UpstreamSessionID, "")
	// Deliberate stop: drop the node recipe so a buffered/retrying request after
	// a node restart cannot reconstruct a fresh ffmpeg for this stopped session.
	// Best effort and bounded — never fail teardown on a recipe-store hiccup.
	// The lock also orders the delete after a transcode move that is rewriting
	// the record (commitCompatTranscodeMove).
	if h.RecipeNodeStore != nil {
		delCtx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), 2*time.Second)
		err := h.RecipeNodeStore.Delete(delCtx, playSession.UpstreamSessionID)
		cancel()
		if err != nil {
			slog.WarnContext(ctx, "delete node transcode recipe failed", "component", "jellycompat", "error", err,
				"playback_session_id", playSession.UpstreamSessionID)
		}
	}
	unlock()
	// Clients often drop the connection right after reporting a stop, so detach
	// the sync from request cancellation to keep the admin view accurate.
	h.syncSessionsNow(context.WithoutCancel(ctx), "compat_stop")
}

// compatTargetAudioProfile is the profile FFmpeg's native aac encoder writes;
// clients such as Roku require AudioProfile != Main, so leaving it unknown
// would fail that rule closed.
const compatTargetAudioProfile = "LC"

// The compat transcode ladder always lands on H.264/AAC; these name the
// target codecs the Jellyfin-compat pipeline hands to ffmpeg.
const (
	compatTargetVideoCodec     = "h264"
	compatTargetAudioCodec     = "aac"
	compatCopyCodec            = "copy"
	compatAudioCodecAC3        = "ac3"
	compatAudioCodecEAC3       = "eac3"
	compatAudioCodecFLAC       = "flac"
	compatAudioCodecMP3        = "mp3"
	compatAudioCodecOpus       = "opus"
	compatContainerMP4         = "mp4"
	compatVideoCodecHEVC       = "hevc"
	compatVideoCodecH265       = "h265"
	compatVideoCodecAV1        = "av1"
	compatVideoCodecVP9        = "vp9"
	compatRangeDOVI            = "DOVI"
	compatRangeDOVIWithHLG     = "DOVIWithHLG"
	compatRangeDOVIWithHDR     = "DOVIWithHDR10"
	compatRangeDOVIWithHDRPlus = "DOVIWithHDR10Plus"
	compatRangeDOVIWithSDR     = "DOVIWithSDR"
	compatRangeHDR10Plus       = "HDR10Plus"
	compatRangeHDR10           = "HDR10"
	compatRangeHLG             = "HLG"
	compatRangeSDR             = "SDR"
	compatRangeUnknown         = "Unknown"
)

const (
	// compatConfirmedStopTimeout bounds one confirmed stop delivery: watch-sync's
	// per-provider budget plus time for the reads it makes before dispatch. A
	// provider plugin needs most of that budget, since it keeps a reserve before
	// the host deadline and may make a cold provider write.
	compatConfirmedStopTimeout = watchsync.ConfirmedStopDispatchTimeout + 15*time.Second
	// compatTerminalClaimLease outlasts a delivery and its completion write, so
	// the recovery scan or another server cannot claim a stop still in flight.
	compatTerminalClaimLease = compatConfirmedStopTimeout + 15*time.Second
	// compatConfirmedStopRetryWindow is how long a staged stop that keeps
	// failing is retried, measured from when the play stopped. After it the
	// stop is dropped with one warning, as a play that ends by expiry drops a
	// stop the provider refuses. History export can still deliver a dropped
	// completed play, but only when watched export is on for that connection
	// and the play was recorded in local watch history.
	compatConfirmedStopRetryWindow     = time.Hour
	compatTerminalInitialRetryDelay    = 250 * time.Millisecond
	compatTerminalMaxRetryDelay        = 30 * time.Second
	defaultCompatTerminalFallbackDelay = 2 * time.Second
)

// compatTerminalRequestWait is how long a request that staged a stop waits
// for its delivery before answering. Delivery carries on detached.
func (h *PlaybackHandler) compatTerminalRequestWait() time.Duration {
	if h != nil && h.terminalRequestWait > 0 {
		return h.terminalRequestWait
	}
	return compatSessionSyncTimeout
}

func (h *PlaybackHandler) compatTerminalFallbackDelay() time.Duration {
	if h != nil && h.terminalFallbackDelay > 0 {
		return h.terminalFallbackDelay
	}
	return defaultCompatTerminalFallbackDelay
}

func compatTerminalRetryDelay(attempt int) time.Duration {
	delay := compatTerminalInitialRetryDelay
	for i := 0; i < attempt && delay < compatTerminalMaxRetryDelay; i++ {
		delay *= 2
		if delay > compatTerminalMaxRetryDelay {
			return compatTerminalMaxRetryDelay
		}
	}
	return delay
}

// stageCompatStop snapshots the play's upstream session, builds its stop
// event, and stages it, all under the upstream session's scrobble lock. A
// report already applying or queueing a start or pause finishes first, so the
// stop carries the position it left and stays the last event; a report that
// takes the lock later finds the play terminal and sends nothing. Cleanup and
// delivery run after the lock is released, since a confirmed stop can wait on
// the provider.
//
// A request for an obsolete upstream is already handled. Otherwise
// it reports staged=false, doing nothing more, when the play has no stop event
// to send. The play it returns then is reread under the lock: a concurrent
// stop may have staged its own event and removed the native session while
// this one waited, and the caller must not delete that record.
func (h *PlaybackHandler) stageCompatStop(
	ctx context.Context,
	playSession *PlaybackSession,
	fallbackSession *playback.Session,
	positionOverride *float64,
	reason compatStopReason,
) (current *PlaybackSession, upstreamSession *playback.Session, transcodeNodeURL string, staged bool) {
	authoritative := reason != compatEncodingStop
	unlock := h.compatScrobbleLocks.lock(playSession.UpstreamSessionID)
	if current, found := h.playbackStore.GetFinalizable(playSession.ID, playSession.CompatToken); found {
		// A late failure must not end the replacement stream.
		if current.UpstreamSessionID != playSession.UpstreamSessionID {
			unlock()
			return playSession, nil, "", true
		}
		playSession = current
	}
	// A source switch can commit between the read and the stop.
	// Hide only the upstream this request is finishing.
	if reason == compatFailedRequest && !playSession.Terminal {
		err := h.publishMaster(playSession.ID, func(row *PlaybackSession) error {
			if row.UpstreamSessionID != playSession.UpstreamSessionID || row.Terminal {
				return errUpstreamReplaced
			}
			row.Terminal = true
			return nil
		})
		if errors.Is(err, errUpstreamReplaced) {
			unlock()
			return playSession, nil, "", true
		}
	}
	upstreamSession, transcodeNodeURL = h.compatStopSnapshot(playSession, fallbackSession)
	event, ok := h.compatScrobbleEvent(
		ctx, compatScrobbleStop, playSession, upstreamSession, nil, positionOverride,
	)
	if !ok {
		unlock()
		return playSession, upstreamSession, transcodeNodeURL, false
	}
	stagedSession, err := h.playbackStore.StageTerminal(playSession.ID, playSession.CompatToken, event, authoritative)
	unlock()
	h.finishCompatTerminalStage(
		ctx, playSession, upstreamSession, transcodeNodeURL, event, authoritative, false, 0, stagedSession, err,
	)
	return playSession, upstreamSession, transcodeNodeURL, true
}

// stageCompatTerminal retries staging an already-built stop event, under the
// scrobble lock for the same reason as stageCompatStop.
func (h *PlaybackHandler) stageCompatTerminal(
	ctx context.Context,
	playSession *PlaybackSession,
	upstreamSession *playback.Session,
	transcodeNodeURL string,
	event watchsync.ScrobbleEvent,
	authoritative bool,
	cleanupDone bool,
	attempt int,
) {
	unlock := h.compatScrobbleLocks.lock(playSession.UpstreamSessionID)
	staged, err := h.playbackStore.StageTerminal(playSession.ID, playSession.CompatToken, event, authoritative)
	unlock()
	h.finishCompatTerminalStage(
		ctx, playSession, upstreamSession, transcodeNodeURL, event, authoritative, cleanupDone, attempt, staged, err,
	)
}

// finishCompatTerminalStage cleans up after a staging attempt and delivers
// the staged stop, or schedules a retry when staging failed.
func (h *PlaybackHandler) finishCompatTerminalStage(
	ctx context.Context,
	playSession *PlaybackSession,
	upstreamSession *playback.Session,
	transcodeNodeURL string,
	event watchsync.ScrobbleEvent,
	authoritative bool,
	cleanupDone bool,
	attempt int,
	staged *PlaybackSession,
	err error,
) {
	if err != nil {
		// Production durable staging installs its local marker before I/O. Keep
		// the interface invariant for alternate stores that fail before doing so.
		_ = h.playbackStore.HideFromRouting(playSession.ID, playSession.CompatToken)
		if errors.Is(err, ErrSessionNotFound) {
			if !cleanupDone {
				h.cleanupPlaySession(ctx, playSession, upstreamSession, transcodeNodeURL)
			}
			return
		}
		if !cleanupDone {
			h.cleanupPlaySession(ctx, playSession, upstreamSession, transcodeNodeURL)
			cleanupDone = true
		}
		if playSession.ExpiresAt.IsZero() || time.Now().Before(playSession.ExpiresAt) {
			h.scheduleCompatTerminalStage(
				playSession, upstreamSession, transcodeNodeURL, event, authoritative, cleanupDone, attempt+1,
			)
		} else if !cleanupDone {
			h.cleanupPlaySession(ctx, playSession, upstreamSession, transcodeNodeURL)
		}
		return
	}
	if !cleanupDone {
		h.cleanupPlaySession(ctx, staged, upstreamSession, transcodeNodeURL)
	}
	if authoritative {
		h.deliverCompatTerminalDetached(ctx, staged.ID, staged.CompatToken, true, staged.ExpiresAt, true)
		return
	}
	h.scheduleCompatTerminalDelivery(
		staged.ID, staged.CompatToken, false, staged.ExpiresAt, h.compatTerminalFallbackDelay(), 0,
	)
}

func (h *PlaybackHandler) scheduleCompatTerminalHide(
	playSessionID string,
	compatToken string,
	expiresAt time.Time,
	attempt int,
) {
	time.AfterFunc(compatTerminalRetryDelay(attempt), func() {
		if !expiresAt.IsZero() && !time.Now().Before(expiresAt) {
			return
		}
		err := h.playbackStore.HideFromRouting(playSessionID, compatToken)
		if err != nil && !errors.Is(err, ErrSessionNotFound) {
			h.scheduleCompatTerminalHide(playSessionID, compatToken, expiresAt, attempt+1)
		}
	})
}

func (h *PlaybackHandler) scheduleCompatTerminalStage(
	playSession *PlaybackSession,
	upstreamSession *playback.Session,
	transcodeNodeURL string,
	event watchsync.ScrobbleEvent,
	authoritative bool,
	cleanupDone bool,
	attempt int,
) {
	playSessionCopy := *playSession
	var upstreamCopy *playback.Session
	if upstreamSession != nil {
		copy := *upstreamSession
		upstreamCopy = &copy
	}
	time.AfterFunc(compatTerminalRetryDelay(attempt), func() {
		h.stageCompatTerminal(
			context.Background(), &playSessionCopy, upstreamCopy, transcodeNodeURL,
			event, authoritative, cleanupDone, attempt,
		)
	})
}

func (h *PlaybackHandler) scheduleCompatTerminalDelivery(
	playSessionID string,
	compatToken string,
	requireAuthoritative bool,
	expiresAt time.Time,
	delay time.Duration,
	attempt int,
) {
	time.AfterFunc(delay, func() {
		h.deliverCompatTerminal(
			context.Background(), playSessionID, compatToken, requireAuthoritative, expiresAt, attempt, true,
		)
	})
}

// deliverCompatTerminal leases the staged event, persists it into watch-sync's
// durable queue, and only then completes the compat terminal record. A
// provisional ActiveEncodings fallback remains available for a later
// authoritative Stopped replacement.
func (h *PlaybackHandler) deliverCompatTerminal(
	ctx context.Context,
	playSessionID string,
	compatToken string,
	requireAuthoritative bool,
	expiresAt time.Time,
	attempt int,
	retry bool,
) {
	if h == nil || h.playbackStore == nil || h.WatchScrobbler == nil {
		return
	}
	if !expiresAt.IsZero() && !time.Now().Before(expiresAt) {
		return
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	claimUntil := now.Add(compatTerminalClaimLease)
	playSession, err := h.playbackStore.ClaimTerminal(playSessionID, compatToken, claimUntil)
	if err != nil {
		if !requireAuthoritative && errors.Is(err, ErrTerminalClaimUnavailable) {
			if pending, ok := h.playbackStore.GetFinalizable(playSessionID, compatToken); ok &&
				pending.TerminalFallbackSent && !pending.TerminalAuthoritative {
				return
			}
		}
		if retry && !errors.Is(err, ErrSessionNotFound) {
			h.scheduleCompatTerminalDelivery(
				playSessionID, compatToken, requireAuthoritative, expiresAt,
				compatTerminalRetryDelay(attempt), attempt+1,
			)
		}
		return
	}
	ownedClaimUntil := playSession.TerminalClaimUntil
	if playSession.TerminalScrobbleEvent == nil || (requireAuthoritative && !playSession.TerminalAuthoritative) {
		h.playbackStore.ReleaseTerminalClaim(
			playSessionID, compatToken, ownedClaimUntil, playSession.TerminalClaimVersion, false,
		)
		if retry {
			h.scheduleCompatTerminalDelivery(
				playSessionID, compatToken, requireAuthoritative, expiresAt,
				compatTerminalRetryDelay(attempt), attempt+1,
			)
		}
		return
	}

	err = h.dispatchCompatScrobbleEventConfirmed(
		ctx,
		compatScrobbleStop,
		*playSession.TerminalScrobbleEvent,
		playSession.TerminalAuthoritative,
	)
	// A stop another dispatch is still confirming has no outcome yet, so it is
	// kept whatever its age: that dispatch may still fail and need a retry.
	if err != nil && !errors.Is(err, watchsync.ErrConfirmedStopInProgress) &&
		compatTerminalRetryWindowPassed(*playSession.TerminalScrobbleEvent, time.Now()) {
		slog.WarnContext(ctx, "dropped jellycompat watch provider stop after its retry window",
			"component", "jellycompat",
			"playback_session_id", playSession.TerminalScrobbleEvent.PlaybackSessionID,
			"stopped_at", playSession.TerminalScrobbleEvent.OccurredAt,
			"error", err,
		)
		// Finish the record as a delivery would, so neither this retry chain
		// nor the recovery scan picks the stop up again.
		err = nil
	}
	if err != nil {
		h.playbackStore.ReleaseTerminalClaim(
			playSessionID, compatToken, ownedClaimUntil, playSession.TerminalClaimVersion, false,
		)
		if retry {
			h.scheduleCompatTerminalDelivery(
				playSessionID, compatToken, requireAuthoritative, expiresAt,
				compatTerminalRetryDelay(attempt), attempt+1,
			)
		}
		return
	}
	if playSession.TerminalAuthoritative {
		h.playbackStore.CompleteTerminal(
			playSessionID, compatToken, ownedClaimUntil, playSession.TerminalClaimVersion,
		)
		// If a newer authoritative report replaced this event while it was in
		// flight, completion intentionally failed. Release the old lease so the
		// replacement can be claimed immediately instead of waiting for expiry.
		h.playbackStore.ReleaseTerminalClaim(
			playSessionID, compatToken, ownedClaimUntil, playSession.TerminalClaimVersion, false,
		)
		return
	}
	h.playbackStore.ReleaseTerminalClaim(
		playSessionID, compatToken, ownedClaimUntil, playSession.TerminalClaimVersion, true,
	)
}

// deliverCompatTerminalDetached delivers a staged stop off the caller's
// request or recovery scan. A confirmed stop can take up to
// compatConfirmedStopTimeout, so the caller waits only
// compatTerminalRequestWait: a provider that answers in time still has the stop
// before the client's next report, and a stalled one holds neither the request
// nor the rest of a recovery batch.
func (h *PlaybackHandler) deliverCompatTerminalDetached(
	ctx context.Context,
	playSessionID string,
	compatToken string,
	requireAuthoritative bool,
	expiresAt time.Time,
	retry bool,
) {
	if ctx == nil {
		ctx = context.Background()
	}
	detached := context.WithoutCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.deliverCompatTerminal(detached, playSessionID, compatToken, requireAuthoritative, expiresAt, 0, retry)
	}()
	timer := time.NewTimer(h.compatTerminalRequestWait())
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
}

// compatTerminalRetryWindowPassed reports whether a staged stop that failed
// has been retried for long enough. An event without a stop time is retried
// until its play session expires.
func compatTerminalRetryWindowPassed(event watchsync.ScrobbleEvent, now time.Time) bool {
	return !event.OccurredAt.IsZero() && now.Sub(event.OccurredAt) >= compatConfirmedStopRetryWindow
}

// compatSessionSyncTimeout bounds the immediate session sync issued from
// request paths, so a stalled database degrades to the periodic reconciler
// tick instead of pinning request goroutines.
const compatSessionSyncTimeout = 5 * time.Second

func compatDetachedContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return compatDetachedContextFor(ctx, compatSessionSyncTimeout)
}

func compatDetachedContextFor(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	} else {
		ctx = context.WithoutCancel(ctx)
	}
	return context.WithTimeout(ctx, timeout)
}

// syncSessionsNow flushes the native-session snapshot to the shared admin
// live-session table so compat start/stop events are visible immediately
// instead of on the next reconciler tick.
func (h *PlaybackHandler) syncSessionsNow(ctx context.Context, reason string) {
	if h == nil || h.SessionSyncer == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, compatSessionSyncTimeout)
	defer cancel()
	if err := h.SessionSyncer.SyncNow(ctx); err != nil {
		slog.ErrorContext(ctx, "jellycompat: failed to sync sessions", "component", "jellycompat", "reason", reason, "error", err)
	}
}

func (h *PlaybackHandler) handlePlaybackReport(w http.ResponseWriter, r *http.Request, stop bool) {
	session := SessionFromContext(r.Context())
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Unauthorized", "Missing authentication token")
		return
	}

	var req sessionReportRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSessionReportBodyBytes)).Decode(&req); err != nil && err != io.EOF {
		writeError(w, http.StatusBadRequest, "BadRequest", "Invalid session report")
		return
	}
	var playSession *PlaybackSession
	var ok bool
	unidentified := req.PlaySessionID == ""
	if unidentified {
		var lookupErr error
		playSession, lookupErr = h.playbackStore.FindUnidentifiedPlayback(session.Token, req.ItemID, req.MediaSourceID)
		ok = lookupErr == nil && playSession != nil
		if !ok {
			w.WriteHeader(http.StatusNoContent)
			return
		}
	} else if stop {
		playSession, ok = h.playbackStore.GetFinalizable(req.PlaySessionID, session.Token)
	} else {
		playSession, ok = h.playbackStore.Get(req.PlaySessionID)
		if ok && playSession.CompatToken != session.Token {
			playSession, ok = nil, false
		}
	}
	if !ok {
		// Static=true direct play (Infuse, SenPlayer) skips PlaybackInfo, so the
		// client reports progress under its own generated PlaySessionId. The
		// stream path recorded that id as an alias on the play session it
		// bound; resolve by the alias first, then fall back to the same
		// route-scoped lookup the stream path uses (see resolvePlaybackRoute).
		// Without either, these reports silently no-op, the admin activity view
		// position freezes, and stale cleanup drops the still-active session.
		if stop {
			playSession, ok = h.playbackStore.FindFinalizableByClientPlaySessionID(
				session.Token, req.PlaySessionID, req.ItemID, req.MediaSourceID,
			)
		} else {
			playSession, ok = h.playbackStore.FindByClientPlaySessionID(session.Token, req.PlaySessionID)
		}
		if ok && !reportMatchesPlaySession(playSession, req) {
			playSession, ok = nil, false
		}
	}
	if !ok && !stop {
		for _, routeID := range []string{req.ItemID, req.MediaSourceID} {
			if routeID == "" {
				continue
			}
			playSession, _, ok = h.playbackStore.FindByRoute(session.Token, routeID)
			if ok && reportMatchesPlaySession(playSession, req) {
				break
			}
			playSession, ok = nil, false
		}
	}
	if !ok || playSession.UpstreamSessionID == "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	touchStaticStreamGrant(h.playbackStore, playSession, stop)

	positionSeconds := 0.0
	positionReported := req.PositionTicks != nil
	if positionReported {
		positionSeconds = float64(*req.PositionTicks) / 10_000_000
		if positionSeconds < 0 {
			positionSeconds = 0
		}
	}
	// remembered is the report the series' remembered tracks follow; an audio
	// switch the server refused leaves out its audio.
	remembered := req
	// Jellyfin web/mobile clients send AudioStreamIndex on every progress
	// report, not just on track changes. Restarting ffmpeg on each report
	// (every ~10s) tears down segments the player is still appending and
	// causes an hls.js retry loop. Only act when the index actually changes.
	if selectedAudioStreamIndex, ok := req.AudioStreamIndex.get(); (!stop || !unidentified) && ok && audioSelectionChanged(playSession, req.MediaSourceID, selectedAudioStreamIndex) {
		var accepted bool
		playSession, accepted = h.applyReportedAudioSelection(r.Context(), playSession, req.MediaSourceID, selectedAudioStreamIndex, positionSeconds)
		if !accepted {
			remembered.AudioStreamIndex = compatIntValue{}
		}
	}
	if !stop || !unidentified {
		h.rememberCompatTracks(r.Context(), session, playSession, remembered, stop)
	}
	if positionReported && h.sessionMgr != nil {
		err := h.applyCompatReport(
			r.Context(), playSession, findMediaSource(playSession, req.MediaSourceID),
			positionSeconds, req.IsPaused, !stop,
		)
		if errors.Is(err, playback.ErrSessionNotFound) && !stop {
			// The upstream session was reaped as stale (e.g. the client buffered
			// far ahead and went quiet between range requests). The report proves
			// the client is still playing, so recreate the session instead of
			// dropping it from session tracking for the rest of playback.
			if revived := h.reviveUpstreamForReport(r.Context(), session, playSession, req.MediaSourceID); revived != nil {
				playSession = revived
				// The revive sent a fresh start from the new session's state;
				// this report is compared against that state, not the reaped one.
				_ = h.applyCompatReport(
					r.Context(), playSession, findMediaSource(playSession, req.MediaSourceID),
					positionSeconds, req.IsPaused, true,
				)
			}
		}
	}
	// Jellyfin reports carry no sequence: the pause state they report is
	// announced in arrival order. A Stopped report ends the play instead.
	if !stop && h.sessionMgr != nil {
		if announcer, ok := h.sessionMgr.(lifecycleAnnouncer); ok {
			announcer.ReportPause(r.Context(), playSession.UpstreamSessionID, req.IsPaused)
		}
	}
	// An ID-less Stopped report can't end the play (see below): it may be a
	// stale stop from an earlier play of the same item. It must not touch the
	// pause state either, since a paused session's long idle grace is what
	// keeps a really-paused play alive (#1454 review). Mark it instead, which
	// only hides it from the live admin view until its next progress report.
	if stop && unidentified && h.sessionMgr != nil {
		if marker, ok := h.sessionMgr.(interface{ MarkStopReported(string) error }); ok {
			if err := marker.MarkStopReported(playSession.UpstreamSessionID); err == nil {
				h.syncSessionsNow(context.WithoutCancel(r.Context()), "compat_unidentified_stop")
			} else if !errors.Is(err, playback.ErrSessionNotFound) {
				slog.WarnContext(r.Context(), "jellycompat could not mark an unidentified stop", "component", "jellycompat",
					"play_session_id", playSessionFingerprint(playSession.ID), "error", err)
			}
		}
	}
	// Only the Stopped report and the report that marks the item watched change
	// the taste profile; a position-only report does not. A Stopped report
	// refreshes even when it carries no position: the play's earlier reports
	// already wrote its progress, and a stop that reaches a replica without
	// the native session records no history there to refresh the profile.
	refreshTasteProfile := stop
	// Ignore early zero reports while a client is still seeking to its resume
	// point, matching the native playback persistence rule.
	if positionSeconds > 0 && h.storeProvider != nil && playSession.ItemID != "" {
		if store, storeErr := h.storeProvider.ForUser(r.Context(), session.StreamAppUserID); storeErr == nil {
			source, identified := reportedSource(playSession, req.MediaSourceID)
			duration := 0.0
			if source != nil {
				duration = float64(source.Version.Duration)
			}
			completed, err := userstore.UpdateProgressReportingCompletion(r.Context(), store, session.ProfileID, playSession.ItemID, positionSeconds, duration, h.sourceThresholds(r.Context(), source, identified))
			if err == nil && completed {
				refreshTasteProfile = true
				// A player that never sends Stopped still finished the item;
				// the observer takes a finished movie off the watchlist.
				if h.completionObserver != nil {
					h.completionObserver.HandleWatchedCompleted(r.Context(), session.StreamAppUserID, session.ProfileID, []string{playSession.ItemID})
				}
			}
		}
	}
	if refreshTasteProfile && playSession.ItemID != "" {
		notifySignalsChanged(r.Context(), h.signalsNotifier, session.StreamAppUserID, session.ProfileID)
	}
	// ID-less players still supply a final resume sample on Stopped. Persist
	// it above, but do not use an item/source match to tear down a play: a
	// delayed report has no generation identifier. Normal idle cleanup owns
	// resource expiry for these clients. Their samples are last-write-wins,
	// just like progress reports (including intentional backward seeks).
	if stop && !unidentified {
		// Direct ids and recorded aliases are per-play, caller-owned identifiers.
		// Route-only matching is intentionally excluded for Stopped reports: a
		// delayed stop for an earlier play of the same item must never tear down
		// the current play.
		source := findMediaSource(playSession, req.MediaSourceID)
		fallback := compatScrobbleFallbackSession(
			session, playSession, source, positionSeconds, positionReported, req.IsPaused,
		)
		var positionOverride *float64
		if positionReported {
			positionOverride = &positionSeconds
		}
		h.endCompatPlay(r.Context(), playSession, fallback, positionOverride, compatReportedStop)
	}

	w.WriteHeader(http.StatusNoContent)
}

// upstreamRecipeCard returns the reconstruction recipe for a compat upstream
// session. A transcode carries its full recipe in the compat store
// (PlaybackSession.Recipe); direct/remux need only identity, rebuilt here from
// the compat session and the negotiated source.
func (h *PlaybackHandler) upstreamRecipeCard(ps *PlaybackSession, cs *Session, source PlaybackMediaSource, method string) playback.RecipeCard {
	var card playback.RecipeCard
	if ps != nil && ps.Recipe != nil {
		card = *ps.Recipe
	} else if method == "remux" {
		card = playback.NewRemuxRecipeCard(ps.UpstreamSessionID, cs.StreamAppUserID, cs.ProfileID, source.FileID, source.TranscodeAudio, compatAudioTrackIndexOrDefault(source))
		if source.TranscodeAudio {
			card.SourceAudioChannels = compatSourceAudioChannels(source)
		}
	} else {
		card = playback.NewDirectRecipeCard(ps.UpstreamSessionID, cs.StreamAppUserID, cs.ProfileID, source.FileID)
		if method == string(playback.PlayTranscode) {
			// A transcode whose recipe isn't saved yet still rebuilds as a
			// transcode, so the user's transcode limit admits and counts it.
			card.PlayMethod = playback.PlayTranscode
		}
	}
	if ps != nil && !ps.CreatedAt.IsZero() {
		card.OriginalStartedAt = ps.CreatedAt
	}
	if source.StreamLocation != "" {
		card.StreamLocation = source.StreamLocation
	}
	if ps != nil && ps.RoutingAssignment != nil {
		card.RoutingNetworkProvider = ps.RoutingAssignment.NetworkProvider
		card.RoutingExecutionNodeID = ps.RoutingAssignment.ExecutionNodeID
		card.RoutingWorkload = ps.RoutingAssignment.Workload
		card.RoutingExecution = ps.RoutingAssignment.Execution
		card.RoutingEgress = ps.RoutingAssignment.Egress
		card.RoutingEgressNodeID = ps.RoutingAssignment.EgressNodeID
	}
	return card
}

// reportMatchesPlaySession rejects an alias-resolved session whose item or
// media source contradicts the report, so a stale or reused client id cannot
// route a report (or its teardown) to the wrong play.
func reportMatchesPlaySession(playSession *PlaybackSession, req sessionReportRequest) bool {
	if req.ItemID != "" && !playbackRouteMatches(playSession, req.ItemID, req.MediaSourceID) {
		return false
	}
	if req.MediaSourceID != "" && !playbackSessionAcceptsSource(playSession, req.MediaSourceID) {
		return false
	}
	return true
}

// reviveUpstreamForReport recreates the upstream playback session backing a
// progress report after stale cleanup reaped it. Returns nil when the play
// session has no usable media source or the recreation fails.
func (h *PlaybackHandler) reviveUpstreamForReport(ctx context.Context, session *Session, playSession *PlaybackSession, mediaSourceID string) *PlaybackSession {
	if playSession.UpstreamPlayMethod == "" {
		return nil
	}
	// A revive restores the version the play streams. A report naming another
	// one is late or stale, and must not switch the play.
	source := boundMediaSource(playSession)
	if source == nil {
		source = findMediaSource(playSession, mediaSourceID)
	}
	if source == nil {
		source = firstMediaSource(playSession)
	}
	if source == nil {
		return nil
	}
	revived, err := h.ensureBoundUpstreamPlayback(ctx, session, playSession.ID, *source, playSession.UpstreamPlayMethod)
	if err != nil {
		slog.WarnContext(ctx, "jellycompat upstream session revive failed", "component", "jellycompat",
			"play_session_id", playSessionFingerprint(playSession.ID),
			"upstream_session_id", playSession.UpstreamSessionID,
			"error", err,
		)
		return nil
	}
	return revived
}

// refreshPlaySession re-reads a play session from the store so a caller that
// just triggered upstream-session creation sees the minted UpstreamSessionID.
// Returns the original on a miss so callers never have to nil-check.
func (h *PlaybackHandler) refreshPlaySession(current *PlaybackSession) *PlaybackSession {
	if current == nil {
		return nil
	}
	if refreshed, ok := h.playbackStore.Get(current.ID); ok && refreshed != nil {
		return refreshed
	}
	return current
}

// withNegotiatedClientInfo names the client from its PlaybackInfo request when
// the stream request didn't send a MediaBrowser header, so the native session
// isn't labeled from the User-Agent alone. The device is the DeviceId that
// request carried; Jellyfin declares no platform.
func withNegotiatedClientInfo(ctx context.Context, playSession *PlaybackSession) context.Context {
	info := playback.ClientInfoFromContext(ctx)
	if info.Name == "" && playSession.ClientName != "" {
		info.Name, info.Version = playSession.ClientName, playSession.ClientVersion
	}
	info.DeviceID = playSession.ClientDeviceID
	return playback.WithClientInfo(ctx, info)
}

// fillReconstructedClientInfo labels a recipe card that is about to rebuild a
// native session. Cards minted before client metadata was recorded (and the
// direct/remux fallback cards built from scratch) carry none; the current
// compat request identifies the client, so the reconstructed session keeps its
// label and JF pill. A card minted from the User-Agent alone, by a binary that
// didn't yet name the client from PlaybackInfo, still takes the name. A card
// without a device takes the play's negotiated DeviceId.
func fillReconstructedClientInfo(card *playback.RecipeCard, info playback.ClientInfo) {
	card.IsJellyfinCompat = info.IsCompat
	if card.DeviceID == "" {
		card.DeviceID = info.DeviceID
	}
	if card.ClientName == "" && card.ClientUserAgent == "" {
		card.ClientName, card.ClientVersion, card.ClientUserAgent = info.Name, info.Version, info.UserAgent
	} else if card.ClientName == "" && info.Name != "" {
		card.ClientName, card.ClientVersion = info.Name, info.Version
	}
}

// ensureUpstreamPlayback returns the play's upstream session for source and
// method, starting one, or replacing one that streams another play method or
// version. Only the routes a client opens to start or switch a stream call it.
func (h *PlaybackHandler) ensureUpstreamPlayback(ctx context.Context, compatSession *Session, playSessionID string, source PlaybackMediaSource, method string) (*PlaybackSession, error) {
	return h.ensureUpstream(ctx, compatSession, playSessionID, source, method, true)
}

// ensureBoundUpstreamPlayback is ensureUpstreamPlayback for requests that
// follow a stream already opened, such as a child HLS playlist or a progress
// report: they never replace the play's upstream. One naming another play
// method or version than the play now streams is late, and gets
// errUpstreamReplaced.
func (h *PlaybackHandler) ensureBoundUpstreamPlayback(ctx context.Context, compatSession *Session, playSessionID string, source PlaybackMediaSource, method string) (*PlaybackSession, error) {
	return h.ensureUpstream(ctx, compatSession, playSessionID, source, method, false)
}

func (h *PlaybackHandler) ensureUpstream(
	ctx context.Context,
	compatSession *Session,
	playSessionID string,
	source PlaybackMediaSource,
	method string,
	mayReplace bool,
) (*PlaybackSession, error) {
	playSession, ok := h.playbackStore.Get(playSessionID)
	if !ok {
		return nil, ErrSessionNotFound
	}
	// A late playlist request must not restore the old audio selection on
	// the native session after a progress report switched tracks.
	if !mayReplace && method == string(playback.PlayTranscode) {
		if selected := findMediaSource(playSession, source.ID); selected != nil &&
			!compatOptionalIntEqual(selected.SelectedAudioStreamIndex, source.SelectedAudioStreamIndex) {
			return nil, errCompatRecipeSourceMismatch
		}
	}
	ctx = withNegotiatedClientInfo(ctx, playSession)
	// Captured before any mutation: the CAS attach below verifies no concurrent
	// request replaced the upstream session this request observed.
	observedUpstreamID := playSession.UpstreamSessionID
	if h.sessionMgr == nil {
		return nil, fmt.Errorf("session manager not available")
	}
	if upstreamReusable(playSession, source, method) {
		if done, err := h.reuseUpstream(ctx, compatSession, playSession, source, method); err != nil {
			return nil, err
		} else if done {
			return playSession, nil
		}
	} else if playSession.UpstreamSessionID != "" && playSession.UpstreamPlayMethod != "" && !mayReplace {
		return nil, errUpstreamReplaced
	}

	// replaced is this replica's copy of the upstream session a switch of play
	// method or media source retires. Its play ends once the switch has moved
	// the play off it.
	var replaced *playback.Session
	if playSession.UpstreamSessionID != "" && playSession.UpstreamPlayMethod != "" {
		// Not reusable for this request: another play method or version.
		replaced = h.retireUpstream(ctx, compatSession, playSession)
	}

	// Every exit from here ends the replaced session's play once: the switch
	// moves the play off it, or the replacement fails after its copy stopped.
	replacedFinished := false
	finishReplaced := func() {
		if !replacedFinished {
			replacedFinished = true
			h.finishReplacedUpstream(ctx, replaced)
		}
	}
	defer finishReplaced()

	session, err := h.startCompatUpstream(ctx, compatSession, source, method)
	if err != nil {
		return nil, err
	}
	_ = h.syncUpstreamAudioSelection(&PlaybackSession{
		UpstreamSessionID:  session.ID,
		UpstreamPlayMethod: method,
	}, source)
	// Attach the new upstream session only if no concurrent request replaced
	// the one we observed (range requests race with progress-report revives).
	// The loser stops its session instead of leaving an orphan that counts
	// toward the user's stream limits until stale cleanup.
	claimID, _ := ctx.Value(masterClaimKey{}).(string)
	attach := h.playbackStore.Update
	if claimID != "" {
		attach = h.publishMaster
	}
	updateErr := attach(playSessionID, func(current *PlaybackSession) error {
		if current.Terminal || current.UpstreamSessionID != observedUpstreamID {
			return errUpstreamReplaced
		}
		// Keep the original claim through the first attachment. A late
		// owner must not overwrite a replacement claim after expiry.
		if claimID == "" {
			current.MasterClaim = nil
		} else if current.MasterClaim == nil || current.MasterClaim.ID != claimID {
			return errUpstreamReplaced
		}
		current.UpstreamSessionID = session.ID
		current.WorkerGeneration = ""
		current.UpstreamMediaFileID = source.FileID
		current.UpstreamPlayMethod = method
		current.TranscodeStarted = false
		// A new upstream session has no committed HLS route yet. Retaining the
		// previous recipe and assignment would let a late child playlist or
		// segment revive that obsolete transport without running the resolver.
		current.Recipe = nil
		current.RoutingAssignment = nil
		current.ProgressPersistenceKnown = true
		current.DisableProgressPersistence = session.DisableProgressPersistence
		return nil
	})
	if updateErr != nil {
		_ = h.sessionMgr.StopSession(session.ID)
		if !errors.Is(updateErr, errUpstreamReplaced) {
			return nil, updateErr
		}
		finishReplaced()
		// Only adopt an equivalent winner already admitted here.
		// Reconstructing a remote winner before it publishes a recipe
		// could start a second transcode under the same ID.
		winner, ok := h.playbackStore.Get(playSessionID)
		if !ok || winner.UpstreamPlayMethod != method || winner.UpstreamMediaFileID != source.FileID {
			return nil, errUpstreamReplaced
		}
		if _, err := h.sessionMgr.GetSession(winner.UpstreamSessionID); err != nil {
			return nil, errUpstreamReplaced
		}
		return winner, nil
	}
	finishReplaced()
	updated, ok := h.playbackStore.Get(playSessionID)
	if !ok {
		return nil, ErrSessionNotFound
	}
	if updated.UpstreamSessionID != "" && updated.UpstreamSessionID != session.ID {
		// A concurrent switch replaced the session this request just attached;
		// serving under the newer one would stream this request's file as
		// another version's play. The switch stopped this session only if it
		// ran on this replica.
		_ = h.sessionMgr.StopSession(session.ID)
		return nil, errUpstreamReplaced
	}
	h.syncSessionsNow(ctx, "compat_start")
	if announcer, ok := h.sessionMgr.(lifecycleAnnouncer); ok {
		announcer.AnnounceStart(ctx, session.ID, "jellyfin")
	}
	h.sendCompatResumeStart(ctx, updated, session, &source)
	return updated, nil
}

// startCompatUpstream starts a native session streaming source with method.
func (h *PlaybackHandler) startCompatUpstream(ctx context.Context, compatSession *Session, source PlaybackMediaSource, method string) (*playback.Session, error) {
	playMethod := compatPlayMethod(method)
	// Only a remux transcodes audio on its own; a transcode encodes it anyway.
	transcodeAudio := playMethod == playback.PlayRemux && source.TranscodeAudio
	var session *playback.Session
	var err error
	if starter, ok := h.sessionMgr.(sessionStarterContext); ok {
		session, err = starter.StartSessionWithContext(ctx, compatSession.StreamAppUserID, compatSession.ProfileID, source.FileID, playMethod, transcodeAudio)
	} else {
		session, err = h.sessionMgr.StartSession(compatSession.StreamAppUserID, compatSession.ProfileID, source.FileID, playMethod, transcodeAudio)
	}
	if err != nil {
		return nil, err
	}
	if source.StreamLocation != "" {
		if setter, ok := h.sessionMgr.(interface{ SetStreamLocation(string, string) error }); ok {
			if err := setter.SetStreamLocation(session.ID, source.StreamLocation); err != nil {
				_ = h.sessionMgr.StopSession(session.ID)
				return nil, err
			}
		}
	}
	return session, nil
}

// reuseUpstream serves a request from the upstream session the play already
// has, rebuilding its native session after a restart. done is false when the
// upstream can't be rebuilt: playSession then has its upstream cleared, and
// the caller starts a fresh one.
func (h *PlaybackHandler) reuseUpstream(
	ctx context.Context,
	compatSession *Session,
	playSession *PlaybackSession,
	source PlaybackMediaSource,
	method string,
) (done bool, err error) {
	current, err := h.sessionMgr.GetSession(playSession.UpstreamSessionID)
	if err == nil {
		if !playSession.ProgressPersistenceKnown || playSession.DisableProgressPersistence != current.DisableProgressPersistence {
			h.recordCompatProgressPersistence(playSession.ID, current.DisableProgressPersistence)
		}
		_ = h.syncUpstreamAudioSelection(playSession, source)
		return true, nil
	}
	if !errors.Is(err, playback.ErrSessionNotFound) {
		return false, err
	}
	// After a restart the durable play session survives but the in-memory
	// native session is gone; rebuild it from the recipe card so ownership and
	// accounting are restored before the transcode is (re)started.
	if h.tm != nil {
		if rebuilt, err := h.reconstructUpstream(ctx, compatSession, playSession, source, method); err != nil || rebuilt {
			return rebuilt, err
		}
		// The durable compat row outlived the native session and no recipe
		// card can rebuild it. Any transcode still keyed to the stale id must
		// go first, or a second ffmpeg would start alongside it.
		h.tm.CloseTranscodeSession(playSession.UpstreamSessionID, "")
	}
	// The caller creates a fresh upstream session and persists the
	// replacement instead of serving under a stale ID.
	playSession.UpstreamSessionID = ""
	playSession.UpstreamPlayMethod = ""
	playSession.TranscodeStarted = false
	return false, nil
}

// reconstructUpstream rebuilds the play's native upstream session from its
// recipe card and reports whether it did.
func (h *PlaybackHandler) reconstructUpstream(
	ctx context.Context,
	compatSession *Session,
	playSession *PlaybackSession,
	source PlaybackMediaSource,
	method string,
) (bool, error) {
	card := h.upstreamRecipeCard(playSession, compatSession, source, method)
	fillReconstructedClientInfo(&card, playback.ClientInfoFromContext(ctx))
	reconstructed, admissionErr := h.tm.ReconstructSessionWithError(ctx, playSession.UpstreamSessionID, compatSession.StreamAppUserID, card)
	if admissionErr != nil {
		// The user's limits refused the play. Keep its upstream session
		// id: replacing it here could detach a transcode that another
		// API server is still starting, and a retry admits under it.
		return false, admissionErr
	}
	if reconstructed == nil {
		return false, nil
	}
	if !playSession.ProgressPersistenceKnown ||
		playSession.DisableProgressPersistence != reconstructed.DisableProgressPersistence {
		h.recordCompatProgressPersistence(playSession.ID, reconstructed.DisableProgressPersistence)
	}
	_ = h.syncUpstreamAudioSelection(playSession, source)
	h.sendCompatResumeStart(ctx, playSession, reconstructed, &source)
	return true, nil
}

// retireUpstream stops the play's upstream session for a switch of play
// method or version and returns the session whose play the switch ends: this
// replica's copy, or one built from the play's identity when the copy is
// elsewhere.
func (h *PlaybackHandler) retireUpstream(ctx context.Context, compatSession *Session, playSession *PlaybackSession) (replaced *playback.Session) {
	oldUpstreamSessionID := playSession.UpstreamSessionID
	transcodeNodeURL := ""
	if current, err := h.sessionMgr.GetSession(oldUpstreamSessionID); err == nil {
		transcodeNodeURL = current.TranscodeNodeURL
		_ = h.dispatchCompatScrobble(ctx, compatScrobbleStop, playSession, current, nil)
		snapshot := *current
		replaced = &snapshot
	} else {
		// The old session's copy is on another replica, or a concurrent
		// switch already removed it here. Its play still ends once this
		// switch moves the play off it.
		replaced = &playback.Session{
			ID: oldUpstreamSessionID, UserID: compatSession.StreamAppUserID, ProfileID: compatSession.ProfileID,
			MediaFileID: playSession.UpstreamMediaFileID, IsJellyfinCompat: true, Position: playback.PositionUnknown,
		}
	}
	_ = h.sessionMgr.StopSession(oldUpstreamSessionID)
	h.tm.CloseTranscodeSession(oldUpstreamSessionID, transcodeNodeURL)
	// The switch discards the old upstream session: drop its node recipe so
	// the abandoned id cannot reconstruct ffmpeg after a node restart. Best
	// effort and bounded — never block the new session's start on a store hiccup.
	if h.RecipeNodeStore != nil {
		delCtx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), 2*time.Second)
		if err := h.RecipeNodeStore.Delete(delCtx, oldUpstreamSessionID); err != nil {
			slog.WarnContext(ctx, "delete node transcode recipe failed", "component", "jellycompat", "error", err,
				"playback_session_id", oldUpstreamSessionID)
		}
		cancel()
	}
	return replaced
}

// upstreamServesSource reports whether the play's upstream session streams
// source's file. A play stored before its upstream file was recorded counts
// as a match.
func upstreamServesSource(playSession *PlaybackSession, source PlaybackMediaSource) bool {
	return playSession.UpstreamMediaFileID == 0 || playSession.UpstreamMediaFileID == source.FileID
}

// upstreamReusable reports whether a request for source with method can be
// served by the play's current upstream session.
func upstreamReusable(playSession *PlaybackSession, source PlaybackMediaSource, method string) bool {
	return playSession.UpstreamSessionID != "" && playSession.UpstreamPlayMethod == method && upstreamServesSource(playSession, source)
}

// compatDetachedSnapshot is the session a Jellyfin stop records when no copy
// of it is left here: the stop's own snapshot, or the play's identity with
// its position unknown.
func compatDetachedSnapshot(playSession *PlaybackSession, upstreamSession *playback.Session) playback.Session {
	snapshot := playback.Session{
		ID:                         playSession.UpstreamSessionID,
		MediaFileID:                playSession.UpstreamMediaFileID,
		Position:                   playback.PositionUnknown,
		DisableProgressPersistence: !playSession.ProgressPersistenceKnown || playSession.DisableProgressPersistence,
	}
	if upstreamSession != nil {
		snapshot = *upstreamSession
	}
	snapshot.IsJellyfinCompat = true
	return snapshot
}

// finishReplacedUpstream records the end of an upstream session a switch of
// play method or version replaced, after the switch has moved the play off
// it. The play goes on under the new session, so only the admin log records
// the old one.
func (h *PlaybackHandler) finishReplacedUpstream(ctx context.Context, replaced *playback.Session) {
	if replaced == nil {
		return
	}
	if finisher, ok := h.sessionMgr.(detachedFinisher); ok {
		snapshot := *replaced
		snapshot.IsJellyfinCompat = true
		finisher.FinishDetached(playback.WithEndReason(context.WithoutCancel(ctx), playback.EndReasonReplaced), snapshot)
	}
}

func (h *PlaybackHandler) recordCompatProgressPersistence(playSessionID string, disabled bool) {
	if h == nil || h.playbackStore == nil || playSessionID == "" {
		return
	}
	_ = h.playbackStore.Update(playSessionID, func(session *PlaybackSession) error {
		session.ProgressPersistenceKnown = true
		session.DisableProgressPersistence = disabled
		return nil
	})
}

func (h *PlaybackHandler) ensureTranscodeManifest(ctx context.Context, compatSession *Session, playSessionID string, source PlaybackMediaSource) ([]byte, error) {
	return h.ensureTranscodeManifestWithToneMapMode(ctx, compatSession, playSessionID, source, "")
}

// ensureTranscodeManifestWithToneMapMode starts or serves the play's local
// transcode. It never replaces the play's upstream: its callers, a child
// playlist and the master manifest after its own switch, act on the stream
// already opened, and one that a newer switch overtook gets
// errUpstreamReplaced.
func (h *PlaybackHandler) ensureTranscodeManifestWithToneMapMode(
	ctx context.Context,
	compatSession *Session,
	playSessionID string,
	source PlaybackMediaSource,
	requiredToneMapMode tonemap.Mode,
) ([]byte, error) {
	playSession, err := h.ensureBoundUpstreamPlayback(ctx, compatSession, playSessionID, source, "transcode")
	if err != nil {
		return nil, err
	}

	transcodeSession, err := h.ensureTranscodeSessionWithToneMapMode(ctx, playSessionID, playSession.UpstreamSessionID, source, requiredToneMapMode)
	if err != nil {
		if errors.Is(err, playback.ErrSessionSuperseded) || errors.Is(err, errUpstreamReplaced) {
			return nil, playback.ErrManifestNotReady
		}
		requestErr := ctx.Err()
		// A rebuild that found the native session gone has closed its own
		// transcode. Either the play has already ended, or its session expired
		// and the play can still resume, which a teardown here would prevent by
		// deleting its row.
		// Temporary file lookup and keyframe read failures need the same
		// play and recipe when the client retries the manifest.
		// An audio switch may also have replaced this reader's recipe.
		if !errors.Is(err, errCompatRecipeSourceMismatch) &&
			!errors.Is(err, errCompatUpstreamSessionGone) && !errors.Is(err, errCompatFileLookupUnavailable) &&
			!errors.Is(err, playback.ErrKeyframePlanUnavailable) &&
			(requestErr == nil || !errors.Is(err, requestErr)) {
			h.teardownPlaySession(ctx, playSession)
		}
		return nil, err
	}

	// Registration lets Stop and concurrent readers find a process that
	// startup may still replace. Let readers retry until its recipe is saved.
	if _, starting := h.compatLocalStarts.Load(playSession.UpstreamSessionID); starting {
		return nil, playback.ErrManifestNotReady
	}

	// Encoded video uses a synthetic VOD manifest when its segment count stays
	// bounded. Copy video must expose FFmpeg's real keyframe-aligned durations;
	// longer encoded media also uses the bounded real playlist.
	var manifest []byte
	if !shouldGenerateCompatFullManifest(source, h.compatSegmentDuration()) {
		manifest, err = transcodeSession.BuildSourceAlignedPlaybackManifestContext(ctx, "", "")
	}

	// A stop or a fallback can retire the session during adoption or the
	// playlist read. A late reader must not serve it or close its successor.
	if h.tm.GetTranscodeSession(playSession.UpstreamSessionID) != transcodeSession {
		return nil, playback.ErrManifestNotReady
	}
	if err != nil {
		// A departing reader leaves the shared transcode and its recipe
		// available for another request. Still answer 503 if the client can read it.
		if requestErr := ctx.Err(); requestErr != nil && errors.Is(err, requestErr) {
			return nil, fmt.Errorf("%w: %w", playback.ErrManifestNotReady, err)
		}
		h.teardownPlaySession(ctx, playSession)
		return nil, err
	}
	return manifest, nil
}

var compatManifestStartupTimeout = playback.ManifestStartupTimeout

// errCompatUpstreamSessionGone means a rebuilt or newly started transcode was
// closed because the play's native session went away while it was starting.
var errCompatUpstreamSessionGone = errors.New("upstream session ended during the transcode rebuild")

// errCompatFileLookupUnavailable means the media file lookup failed for a
// reason other than a missing file row, such as a database timeout.
var errCompatFileLookupUnavailable = errors.New("media file lookup unavailable")

func compatTranscodeSessionUsesToneMapMode(session *playback.TranscodeSession, required tonemap.Mode) bool {
	return required == "" || (session != nil && session.Opts().ToneMapMode == required)
}

// ensureTranscodeSession returns, reconstructs, or starts the requested transcode.
func (h *PlaybackHandler) ensureTranscodeSession(ctx context.Context, playSessionID, upstreamSessionID string, source PlaybackMediaSource) (*playback.TranscodeSession, error) {
	return h.ensureTranscodeSessionWithToneMapMode(ctx, playSessionID, upstreamSessionID, source, "")
}

func (h *PlaybackHandler) ensureTranscodeSessionWithToneMapMode(
	ctx context.Context,
	playSessionID, upstreamSessionID string,
	source PlaybackMediaSource,
	requiredToneMapMode tonemap.Mode,
) (*playback.TranscodeSession, error) {
	sourceAudioChannels := compatHLSRecipeSourceAudioChannels(source)
	audioTrackIndex := compatAudioTrackIndexOrDefault(source)
	if existing := h.tm.GetTranscodeSession(upstreamSessionID); existing != nil && compatTranscodeSessionUsesToneMapMode(existing, requiredToneMapMode) {
		if compatLiveTranscodeMatchesAudioSource(existing, source) {
			return existing, nil
		}
		return nil, errCompatRecipeSourceMismatch
	}
	if err := h.requireLocalAudioDownmixCapability(ctx, sourceAudioChannels); err != nil {
		return nil, err
	}
	// If a recipe survived in the compat store (e.g. a server restart), rebuild
	// the transcode from it — at the recipe's position — rather than starting
	// fresh at the original seek. On a first play there is no recipe yet, so this
	// is a no-op and we fall through to the normal start below.
	if h.playbackStore != nil {
		if ps, ok := h.playbackStore.Get(playSessionID); ok && compatRecipeMatchesSource(ps.Recipe, source) {
			// A forced software failover must not reconstruct the stale hardware
			// recipe that preceded it. If a concurrent caller already registered a
			// runtime, also verify the returned process rather than trusting the card.
			// Callers reach here only once the route runs on this server, so a
			// recipe still naming an earlier node is rebuilt here; the manager
			// refuses to start a card that names a node.
			localRecipe := *ps.Recipe
			localRecipe.TranscodeNodeURL = ""
			if requiredToneMapMode != "" && ps.Recipe.ToneMapMode != requiredToneMapMode {
				// Fall through to build a newly validated recipe in the required mode.
			} else if reconstructed, reconstructErr := h.tm.ReconstructTranscodeWithError(ctx, upstreamSessionID, -1, localRecipe); reconstructErr != nil &&
				(ps.Recipe.ToneMapMode != "" || localRecipe.KeyframePlanned || localRecipe.KeyframePlanResume || errors.Is(reconstructErr, playback.ErrKeyframePlanChanged)) {
				// A fresh start could bypass tone-map validation or replace the
				// player's planned playlist with different segment boundaries.
				return nil, reconstructErr
			} else if reconstructed != nil && compatTranscodeSessionUsesToneMapMode(reconstructed, requiredToneMapMode) {
				// ReconstructTranscodeWithError may return a runtime that raced into
				// the manager after the fast-path check. Never adopt it solely by ID.
				if !compatLiveTranscodeMatchesAudioSource(reconstructed, source) {
					return nil, errCompatRecipeSourceMismatch
				}
				// A stop, an expiry or an administrator's end that ran while this
				// rebuild was starting found no transcode to close. With the native
				// session gone, nothing else would close the one just registered.
				if h.tm.CloseTranscodeSessionIfSessionGone(upstreamSessionID, reconstructed, func() bool {
					_, err := h.sessionMgr.GetSession(upstreamSessionID)
					return !errors.Is(err, playback.ErrSessionNotFound)
				}) {
					return nil, errCompatUpstreamSessionGone
				}
				h.recordTranscodeStreamDetails(ctx, upstreamSessionID, reconstructed.Opts())
				return reconstructed, nil
			}
		}
	}
	if !compatHLSCopiesVideo(source) && is4KResolution(source.Version.Resolution) && !h.allow4KVideoTranscode(ctx) {
		return nil, errTranscode4KDisallowed
	}
	if h.fileResolver == nil {
		return nil, fmt.Errorf("file resolver not available")
	}

	file, err := h.fileResolver.GetByID(ctx, source.FileID)
	if err != nil {
		if !errors.Is(err, scanner.ErrFileNotFound) {
			err = fmt.Errorf("%w: %w", errCompatFileLookupUnavailable, err)
		}
		return nil, fmt.Errorf("resolve file: %w", err)
	}
	if err := os.MkdirAll(h.TranscodeDir, 0o755); err != nil {
		return nil, fmt.Errorf("prepare transcode dir: %w", err)
	}
	sourceVideoCodec, sourceVideoProfile, sourceVideoBitDepth := playback.SourceVideoTranscodeFacts(file)
	sourceVideoWidth, sourceVideoHeight := playback.SourceVideoDimensions(file)

	initialSeekSeconds := 0.0
	startSegmentNumber := 0
	if playSession, ok := h.playbackStore.Get(playSessionID); ok {
		initialSeekSeconds, startSegmentNumber = compatInitialTranscodePosition(
			source,
			h.compatSegmentDuration(),
			playSession.InitialSeekSeconds,
		)
	}

	streamOriginSeconds := 0.0
	copySeekAnchorResolved := source.SiloSeekReanchor && compatHLSCopiesVideo(source)
	if copySeekAnchorResolved {
		streamOriginSeconds, startSegmentNumber, err = playback.ResolveCopySeekAnchor(ctx, h.FFmpegPath, file.FilePath, initialSeekSeconds, h.compatSegmentDuration())
		if err != nil {
			return nil, fmt.Errorf("resolve compatibility seek anchor: %w", err)
		}
	}

	opts := playback.TranscodeOpts{
		SessionID:              upstreamSessionID,
		InputPath:              file.FilePath,
		SourceVideoCodec:       sourceVideoCodec,
		SourceVideoProfile:     sourceVideoProfile,
		SourceVideoBitDepth:    sourceVideoBitDepth,
		SourceVideoProgressive: playback.SourceVideoProgressive(file),
		SourceVideoWidth:       sourceVideoWidth,
		SourceVideoHeight:      sourceVideoHeight,
		SourceFrameRate:        playback.FileFrameRate(file),
		OutputDir:              filepath.Join(h.TranscodeDir, upstreamSessionID),
		SeekSeconds:            initialSeekSeconds,
		StreamOriginSeconds:    streamOriginSeconds,
		CopySeekAnchorResolved: copySeekAnchorResolved,
		StartSegmentNumber:     startSegmentNumber,
		SubtitleBurnIn:         source.SubtitleBurnIn,
		SubtitleTrackIndex:     source.SubtitleTrackIndex,
		SubtitleCodec:          source.SubtitleCodec,
		TargetBitrateKbps:      source.TargetBitrateKbps,
		TargetResolution:       source.TargetResolution,
		TargetAudioChannels:    source.TargetAudioChannels,
		TargetCodecVideo:       compatSourceTargetVideoCodec(source),
		TargetCodecAudio:       compatTargetAudioCodec,
		VideoSampleEntry:       compatSourceVideoSampleEntry(source),
		FFmpegPath:             h.FFmpegPath,
		HWAccel:                h.HWAccel,
		HWDevice:               h.localHWDevice(),
		TranscodePreset:        h.transcodePreset(ctx),
		AudioTrackIndex:        audioTrackIndex,
		RequireAudioTrack:      compatRequiresAudioTrack(source),
		SourceAudioChannels:    sourceAudioChannels,
		TotalDuration:          float64(source.Version.Duration),
		FastStart:              true,
	}
	opts.SegmentRetentionSeconds = h.segmentRetentionSeconds()
	if sourceAudioChannels > 0 && opts.TargetAudioChannels == 0 {
		opts.TargetAudioChannels = 2
	}
	if compatHLSCopiesVideo(source) {
		opts.TargetCodecVideo = compatCopyCodec
		opts.VideoSampleEntry, opts.VideoBitstreamFilter = compatCopyVideoRecipe(source, file.PrimaryDVProfile())
		opts.CopyVideoMPEGTS = source.HLSRemuxMPEGTS
		opts.KeyframePlaylist = source.KeyframePlaylist
	}
	if !compatHLSTranscodesAudio(source) {
		opts.TargetCodecAudio = compatCopyCodec
		opts.CopyAudioCodec = compatSourceAudioCodec(source)
	}
	var toneMapProbe tonemap.ProbeResult
	autoVideoToolboxBitrate := 0
	if !compatHLSCopiesVideo(source) {
		metadata := tonemap.MetadataForFile(file)
		if metadata.DynamicRange != "" && metadata.DynamicRange != playback.DynamicRangeSDRV3 {
			var capabilityErr error
			toneMapProbe, capabilityErr = h.localToneMapCapabilities(ctx)
			if capabilityErr != nil {
				return nil, fmt.Errorf("%w: %w", errToneMapCapabilityUnavailable, capabilityErr)
			}
		}
		toneMapRecipe, toneMapErr := h.resolveCompatToneMapRecipe(ctx, file, toneMapProbe, requiredToneMapMode)
		if toneMapErr != nil {
			return nil, toneMapErr
		}
		if toneMapErr = requireCompatToneMapMode(&toneMapRecipe, toneMapProbe.Capabilities, requiredToneMapMode); toneMapErr != nil {
			return nil, toneMapErr
		}
		toneMapRecipe.apply(&opts)
		autoVideoToolboxBitrate = compatVideoToolboxToneMapBitrateKbps(source.Version, toneMapRecipe, source.TargetBitrateKbps)
		if autoVideoToolboxBitrate > 0 {
			opts.TargetBitrateKbps = autoVideoToolboxBitrate
		}
	}
	opts.SegmentDuration = h.compatSegmentDuration()
	autoPipeline := h.newCompatAutoTranscodePipeline(ctx, opts)

	// Hold the per-session lifecycle lock across "check existing → spawn →
	// register" so a concurrent reconstruct cannot run a second ffmpeg writer
	// against this session's output dir. Readiness waits happen after registration
	// and outside this lock so concurrent manifest requests can use the same session.
	unlock := h.tm.LockSessionLifecycle(upstreamSessionID)
	if existing := h.tm.GetTranscodeSession(upstreamSessionID); existing != nil {
		if compatTranscodeSessionUsesToneMapMode(existing, requiredToneMapMode) &&
			compatLiveTranscodeMatchesAudioSource(existing, source) {
			unlock()
			return existing, nil
		}
		if compatTranscodeSessionUsesToneMapMode(existing, requiredToneMapMode) {
			unlock()
			return nil, errCompatRecipeSourceMismatch
		}
		// The failed remote sequence has narrowed this session to software.
		// Remove a concurrently started or stale hardware writer before spawning
		// the replacement in the same output directory.
		h.tm.CloseTranscodeSessionIf(upstreamSessionID, existing, "")
	}
	manifestDeadline := time.Now().Add(compatManifestStartupTimeout)
	// A disabled pipeline returns opts unchanged. An enabled one never carries
	// a tone-map recipe, so the tone-map downgrade below cannot apply to it.
	transcodeSession, err := playback.StartTranscode(ctx, autoPipeline.Current())
	if err != nil && downgradeCompatLocalToneMap(&opts, toneMapProbe.Capabilities, autoVideoToolboxBitrate) {
		transcodeSession, err = playback.StartTranscode(ctx, opts)
		if err == nil {
			manifestDeadline = time.Now().Add(compatManifestStartupTimeout)
		}
	}
	if err != nil {
		unlock()
		return nil, err
	}
	// Mark the start before registration. Keep the same marker across
	// retries and leave a superseding start's marker alone.
	h.compatLocalStarts.Store(upstreamSessionID, transcodeSession)
	defer h.compatLocalStarts.CompareAndDelete(upstreamSessionID, transcodeSession)
	if !h.tm.RegisterTranscodeSession(upstreamSessionID, transcodeSession) {
		unlock()
		return nil, context.Canceled
	}
	unlock()

	if opts.ToneMapMode != "" {
		if _, readyErr := transcodeSession.WaitForManifest(time.Until(manifestDeadline)); readyErr != nil {
			fallbackEligible := downgradeCompatLocalToneMap(&opts, toneMapProbe.Capabilities, autoVideoToolboxBitrate)
			replaceUnlock := h.tm.LockSessionLifecycle(upstreamSessionID)
			if live := h.tm.GetTranscodeSession(upstreamSessionID); live != transcodeSession {
				replaceUnlock()
				if live != nil && compatTranscodeSessionUsesToneMapMode(live, requiredToneMapMode) {
					if compatLiveTranscodeMatchesAudioSource(live, source) {
						return live, nil
					}
					return nil, errCompatRecipeSourceMismatch
				}
				if live != nil {
					return nil, errHDRTranscodeUnsupported
				}
				return nil, readyErr
			}
			h.tm.CloseTranscodeSessionIf(upstreamSessionID, transcodeSession, "")
			if !fallbackEligible {
				replaceUnlock()
				return nil, readyErr
			}
			transcodeSession, err = playback.StartTranscode(ctx, opts)
			if err != nil {
				replaceUnlock()
				return nil, err
			}
			if !h.tm.RegisterTranscodeSession(upstreamSessionID, transcodeSession) {
				replaceUnlock()
				return nil, context.Canceled
			}
			replaceUnlock()
			fallbackManifestDeadline := time.Now().Add(compatManifestStartupTimeout)
			if _, fallbackErr := transcodeSession.WaitForManifest(time.Until(fallbackManifestDeadline)); fallbackErr != nil {
				cleanupUnlock := h.tm.LockSessionLifecycle(upstreamSessionID)
				h.tm.CloseTranscodeSessionIf(upstreamSessionID, transcodeSession, "")
				cleanupUnlock()
				return nil, fallbackErr
			}
		}
	} else if autoPipeline.Enabled() || playback.HardwareDecodeRetryEligible(opts) {
		// An explicit hardware backend has no fallback order, but its decoder
		// can still reject the source, so it is waited on too.
		var successor *playback.TranscodeSession
		transcodeSession, successor, err = h.awaitCompatAutoTranscode(ctx, upstreamSessionID, source, requiredToneMapMode, autoPipeline, transcodeSession)
		if err != nil {
			return nil, err
		}
		if successor != nil {
			return successor, nil
		}
	}
	if h.compatLocalTranscodeReady != nil {
		h.compatLocalTranscodeReady(transcodeSession)
	}

	// Readiness is not ownership: another caller may replace this runtime after
	// it becomes ready but before its execution facts and durable recipe are
	// published. Fence that publication under the same lifecycle lock used for
	// replacement, and yield to an exact live successor rather than publishing
	// stale facts or rolling the successor back.
	publishUnlock := h.tm.LockSessionLifecycle(upstreamSessionID)
	if live := h.tm.GetTranscodeSession(upstreamSessionID); live != transcodeSession {
		publishUnlock()
		if live != nil && compatTranscodeSessionUsesToneMapMode(live, requiredToneMapMode) {
			if compatLiveTranscodeMatchesAudioSource(live, source) {
				return live, nil
			}
			return nil, errCompatRecipeSourceMismatch
		}
		if live != nil {
			return nil, errHDRTranscodeUnsupported
		}
		return nil, playback.ErrSessionSuperseded
	}
	// As for a rebuild: a stop, an expiry or an administrator's end that ran
	// while this start was registering found no transcode to close, and with
	// the native session gone nothing else would close it (#4130).
	if h.sessionMgr != nil && h.tm.CloseTranscodeSessionIfSessionGoneLocked(upstreamSessionID, transcodeSession, func() bool {
		_, err := h.sessionMgr.GetSession(upstreamSessionID)
		return !errors.Is(err, playback.ErrSessionNotFound)
	}) {
		publishUnlock()
		return nil, errCompatUpstreamSessionGone
	}
	effectiveOpts := transcodeSession.Opts()

	// Mirror the actual encode decisions onto the upstream session before the
	// recipe is persisted — video-copy HLS must not sync as a video transcode.
	h.recordTranscodeStreamDetails(ctx, upstreamSessionID, effectiveOpts)

	// Register the exit monitor and persist the reconstruction recipe (shared with
	// the remote path). On a failed compat-store write roll back this abandoned
	// transcode rather than leaking it.
	transcodeSession.SetRestartHook(func(ctx context.Context) {
		if h.tm.StartThrottler != nil {
			h.tm.StartThrottler(ctx, transcodeSession)
		}
		h.tm.MonitorLocalTranscodeExit(upstreamSessionID, transcodeSession)
	})
	h.tm.StartInitialThrottler(ctx, transcodeSession)
	h.tm.MonitorLocalTranscodeExit(upstreamSessionID, transcodeSession)

	if err := h.persistTranscodeRecipe(ctx, playSessionID, upstreamSessionID, effectiveOpts); err != nil {
		h.tm.CloseTranscodeSessionIf(upstreamSessionID, transcodeSession, "")
		publishUnlock()
		return nil, err
	}
	publishUnlock()

	return transcodeSession, nil
}

func (h *PlaybackHandler) newCompatAutoTranscodePipeline(ctx context.Context, opts playback.TranscodeOpts) *playback.AutoTranscodePipeline {
	if h.compatAutoTranscodePipeline != nil {
		return h.compatAutoTranscodePipeline(ctx, opts)
	}
	return playback.NewAutoTranscodePipeline(ctx, opts)
}

// awaitCompatAutoTranscode waits for a registered hw_accel=auto transcode and,
// when FFmpeg exits before its first manifest, replaces it under the lifecycle
// lock with the pipeline's next safer path. A process still running at the
// deadline is kept: it is already registered for concurrent manifest requests,
// and a second encoder would duplicate it. It returns the ready (or slow)
// session, or the live successor another caller installed instead.
//
// An explicit backend retries a rejected decoder or a failed GPU subtitle
// filter through playback.NewSoftwareDecodeRetryPipeline. For any other
// early exit, leave the registered session to its exit monitor.
func (h *PlaybackHandler) awaitCompatAutoTranscode(
	ctx context.Context,
	upstreamSessionID string,
	source PlaybackMediaSource,
	requiredToneMapMode tonemap.Mode,
	pipeline *playback.AutoTranscodePipeline,
	transcodeSession *playback.TranscodeSession,
) (*playback.TranscodeSession, *playback.TranscodeSession, error) {
	var stageDeadline time.Time
	for {
		if stageDeadline.IsZero() {
			stageDeadline = time.Now().Add(compatManifestStartupTimeout)
		}
		remaining := time.Until(stageDeadline)
		if remaining < 0 {
			remaining = 0
		}
		_, readyErr := transcodeSession.WaitForGenerationManifest(remaining)
		if readyErr == nil {
			pipeline.RememberSuccess()
			return transcodeSession, nil, nil
		}
		if transcodeSession.IsRunning() {
			slog.WarnContext(ctx, "compat transcode slow to produce a manifest",
				"component", "jellycompat", "playback_session_id", upstreamSessionID, "error", readyErr)
			return transcodeSession, nil, nil
		}
		failed := transcodeSession.Opts()
		failedDevice := failed.HWDevice
		explicit := !pipeline.Enabled()
		if explicit {
			pipeline = transcodeSession.DecodeRetryPipeline(pipeline.Current(), readyErr)
			if !pipeline.Enabled() {
				return transcodeSession, nil, nil
			}
		}
		replaceUnlock := h.tm.LockSessionLifecycle(upstreamSessionID)
		if live := h.tm.GetTranscodeSession(upstreamSessionID); live != transcodeSession {
			replaceUnlock()
			if live != nil && compatTranscodeSessionUsesToneMapMode(live, requiredToneMapMode) {
				if compatLiveTranscodeMatchesAudioSource(live, source) {
					return nil, live, nil
				}
				return nil, nil, errCompatRecipeSourceMismatch
			}
			if live != nil {
				return nil, nil, errHDRTranscodeUnsupported
			}
			return nil, nil, readyErr
		}
		if !h.tm.CloseTranscodeSessionIf(upstreamSessionID, transcodeSession, "") {
			replaceUnlock()
			return nil, nil, playback.ErrSessionSuperseded
		}
		// Waiting for the lock or reaping FFmpeg can consume the remaining
		// hardware time. Only a change of decode stage starts a fresh wait.
		if explicit {
			var retry bool
			stageDeadline, retry = pipeline.ResumeHardwareStage(stageDeadline, failedDevice)
			if !retry {
				replaceUnlock()
				return nil, nil, readyErr
			}
		} else if !time.Now().Before(stageDeadline) || !pipeline.RetryOnCPUComposite(readyErr) {
			if !pipeline.AdvanceAfterExit(failed) {
				replaceUnlock()
				return nil, nil, readyErr
			}
			stageDeadline = time.Time{}
		}
		next := pipeline.Current()
		slog.WarnContext(ctx, "compat transcode exited during startup; trying a safer path",
			"component", "jellycompat",
			"playback_session_id", upstreamSessionID,
			"failed_device", failedDevice,
			"next_hw_accel", next.HWAccel,
			"next_software_decode", next.SoftwareVideoDecode,
			"error", readyErr,
		)
		replacement, err := playback.StartTranscode(ctx, next)
		if err != nil {
			replaceUnlock()
			return nil, nil, err
		}
		if !h.tm.RegisterTranscodeSession(upstreamSessionID, replacement) {
			replaceUnlock()
			return nil, nil, context.Canceled
		}
		replaceUnlock()
		transcodeSession = replacement
	}
}

// downgradeCompatLocalToneMap removes the bitrate synthesized solely for a
// VideoToolbox hardware attempt when the local session falls back to software.
// Explicit client constraints are represented by a zero automatic bitrate and
// remain intact.
func downgradeCompatLocalToneMap(opts *playback.TranscodeOpts, capabilities tonemap.Capabilities, autoVideoToolboxBitrate int) bool {
	if opts == nil || !downgradeToSoftwareToneMap(
		opts.ToneMapPolicy, &opts.ToneMapMode, &opts.ToneMapFilter, &opts.HWAccel,
		opts.ToneMapSourceKind, capabilities,
	) {
		return false
	}
	if autoVideoToolboxBitrate > 0 && opts.TargetBitrateKbps == autoVideoToolboxBitrate {
		opts.TargetBitrateKbps = 0
	}
	return true
}

func compatLiveTranscodeMatchesAudioSource(transcodeSession *playback.TranscodeSession, source PlaybackMediaSource) bool {
	if transcodeSession == nil {
		return false
	}
	opts := transcodeSession.Opts()
	return opts.AudioTrackIndex == compatAudioTrackIndexOrDefault(source) &&
		compatAudioRequirementMatches(opts.RequireAudioTrack, source) &&
		opts.SourceAudioChannels == compatHLSRecipeSourceAudioChannels(source) &&
		opts.CopyVideoMPEGTS == source.HLSRemuxMPEGTS &&
		(!compatHLSCopiesVideo(source) || opts.KeyframePlaylist == source.KeyframePlaylist) &&
		opts.SubtitleBurnIn == source.SubtitleBurnIn && (!source.SubtitleBurnIn || (opts.SubtitleTrackIndex == source.SubtitleTrackIndex && opts.SubtitleCodec == source.SubtitleCodec)) &&
		(source.TargetBitrateKbps == 0 || opts.TargetBitrateKbps == source.TargetBitrateKbps) &&
		(source.TargetResolution == "" || opts.TargetResolution == source.TargetResolution)
}

func shouldGenerateCompatFullManifest(source PlaybackMediaSource, segmentDuration int) bool {
	if compatHLSCopiesVideo(source) {
		return false
	}
	return playback.CanGenerateSyntheticManifest(float64(source.Version.Duration), segmentDuration)
}

// compatInitialTranscodePosition starts legacy Jellyfin-compatible HLS at source zero.
// Jellyfin 10.11's native webOS player must load init.mp4 and the beginning of
// the source-aligned media playlist before it applies its own resume seek. A
// pre-seeked process advertises segments 0..K-1 that can never exist and makes
// the player's initial segment-zero request fail. Later segment-K requests use
// the normal on-demand restart path. Clients opting into SiloSeekReanchor instead
// receive a fresh generation anchored at their explicit source-time request.
func compatInitialTranscodePosition(source PlaybackMediaSource, _ int, requested float64) (float64, int) {
	if source.SiloSeekReanchor && compatHLSCopiesVideo(source) {
		return math.Max(0, requested), 0 // Segment numbering is resolved from the actual anchor before start.
	}
	return 0, 0
}

// audioSelectionChanged reports whether an incoming AudioStreamIndex differs
// from what the play session already records for the target media source.
// Used to short-circuit progress reports that merely echo the current
// selection — restarting ffmpeg for no-op updates causes segment churn and
// stalls the client player.
func audioSelectionChanged(session *PlaybackSession, mediaSourceID string, incomingStreamIndex int) bool {
	if session == nil || len(session.MediaSources) == 0 {
		return true
	}
	for _, source := range session.MediaSources {
		if mediaSourceID != "" && !mediaSourceIDsEqual(source.ID, mediaSourceID) {
			continue
		}
		if source.SelectedAudioStreamIndex == nil {
			return true
		}
		return *source.SelectedAudioStreamIndex != incomingStreamIndex
	}
	// Unknown media source — fall back to the original behavior.
	return true
}

func compatPlaybackSource(session *PlaybackSession, mediaSourceID string) (*PlaybackMediaSource, error) {
	if session == nil || len(session.MediaSources) == 0 {
		return nil, ErrSessionNotFound
	}
	sourceIndex := 0
	if mediaSourceID != "" {
		sourceIndex = -1
		for index := range session.MediaSources {
			if mediaSourceIDsEqual(session.MediaSources[index].ID, mediaSourceID) {
				sourceIndex = index
				break
			}
		}
	}
	if sourceIndex < 0 || sourceIndex >= len(session.MediaSources) {
		return nil, ErrSessionNotFound
	}
	source := session.MediaSources[sourceIndex]
	return &source, nil
}

// selectedCompatAudioSource validates a requested stream against a detached
// source copy. Report handlers use it to prove an integrated v2 recipe is
// executable before mutating the durable play session or its upstream mirror.
func selectedCompatAudioSource(session *PlaybackSession, mediaSourceID string, audioStreamIndex int) (*PlaybackMediaSource, error) {
	source, err := compatPlaybackSource(session, mediaSourceID)
	if err != nil {
		return nil, err
	}
	if !isValidCompatAudioStreamIndex(source.Version, audioStreamIndex) {
		return nil, fmt.Errorf("invalid compat audio stream index")
	}
	if !compatHLSRemuxSupportsAudioStream(*source, audioStreamIndex) {
		return nil, errCompatHLSRemuxAudioUnsupported
	}
	source.SelectedAudioStreamIndex = intPtr(audioStreamIndex)
	return source, nil
}

func compatHLSRemuxSupportsAudioStream(source PlaybackMediaSource, audioStreamIndex int) bool {
	if !compatHLSUsesAudioCopyV1(source) {
		return true
	}
	for _, supportedStreamIndex := range source.HLSRemuxAudioStreamIndexes {
		if supportedStreamIndex == audioStreamIndex {
			return true
		}
	}
	return false
}

func (h *PlaybackHandler) preflightCompatAudioSelection(ctx context.Context, playSession *PlaybackSession, source PlaybackMediaSource) error {
	if playSession == nil || playSession.UpstreamSessionID == "" || playSession.UpstreamPlayMethod != "transcode" || h.tm == nil {
		return nil
	}
	if h.tm.GetTranscodeSession(playSession.UpstreamSessionID) == nil {
		// A remote node executes this restart and independently attests the exact
		// recipe. The API-local capability only governs an integrated process.
		return nil
	}
	return h.requireLocalAudioDownmixCapability(ctx, compatHLSRecipeSourceAudioChannels(source))
}

// applyReportedAudioSelection switches a playback session to the audio stream a
// progress report names. It returns the session to continue with and whether
// the server accepted the switch.
func (h *PlaybackHandler) applyReportedAudioSelection(ctx context.Context, playSession *PlaybackSession, mediaSourceID string, selectedAudioStreamIndex int, positionSeconds float64) (*PlaybackSession, bool) {
	audioTrackIndex := 0
	updatedPlaySession, updatedSource, restarted, selectionErr := h.applyCompatAudioSelection(
		ctx, playSession, mediaSourceID, selectedAudioStreamIndex, positionSeconds,
	)
	if updatedPlaySession != nil {
		playSession = updatedPlaySession
	}
	if selectionErr != nil {
		slog.WarnContext(ctx, "jellycompat audio selection update failed", "component", "jellycompat",
			"play_session_id", playSessionFingerprint(playSession.ID),
			"audio_stream_index", selectedAudioStreamIndex,
			"error", selectionErr,
		)
		return playSession, false
	}
	if updatedSource != nil {
		if resolvedAudioTrackIndex, ok := compatAudioTrackIndex(*updatedSource); ok {
			audioTrackIndex = resolvedAudioTrackIndex
		}
		slog.InfoContext(ctx, "jellycompat audio selection updated", "component", "jellycompat",
			"play_session_id", playSessionFingerprint(playSession.ID),
			"media_source_id", updatedSource.ID,
			"audio_stream_index", selectedAudioStreamIndex,
			"audio_track_index", audioTrackIndex,
			"transcode_restarted", restarted,
		)
	}
	return playSession, true
}

func (h *PlaybackHandler) applyCompatAudioSelection(
	ctx context.Context,
	playSession *PlaybackSession,
	mediaSourceID string,
	audioStreamIndex int,
	positionSeconds float64,
) (*PlaybackSession, *PlaybackMediaSource, bool, error) {
	if playSession == nil {
		return nil, nil, false, ErrSessionNotFound
	}
	if h.tm != nil {
		unlock := h.tm.LockSessionLifecycle("compat-audio-selection\x00" + playSession.ID)
		defer unlock()
		if current, ok := h.playbackStore.Get(playSession.ID); ok {
			playSession = current
		}
	}
	if !audioSelectionChanged(playSession, mediaSourceID, audioStreamIndex) {
		currentSource, err := compatPlaybackSource(playSession, mediaSourceID)
		return playSession, currentSource, false, err
	}
	originalSource, err := compatPlaybackSource(playSession, mediaSourceID)
	if err != nil {
		return playSession, nil, false, err
	}
	candidateSource, err := selectedCompatAudioSource(playSession, mediaSourceID, audioStreamIndex)
	if err != nil {
		return playSession, nil, false, err
	}
	if err = h.preflightCompatAudioSelection(ctx, playSession, *candidateSource); err != nil {
		return playSession, nil, false, err
	}

	// Key mutations by the resolved session id: after an alias or route
	// fallback, the client's PlaySessionId is not necessarily a store key.
	updatedPlaySession, updatedSource, err := h.setSelectedAudioStream(playSession.ID, mediaSourceID, audioStreamIndex)
	if err != nil {
		restored, rollbackErr := h.rollbackCompatAudioSelection(playSession.ID, mediaSourceID, *originalSource, *candidateSource)
		return restored, nil, false, errors.Join(err, rollbackErr)
	}
	if err = h.syncUpstreamAudioSelection(updatedPlaySession, *updatedSource); err != nil {
		restored, rollbackErr := h.rollbackCompatAudioSelection(updatedPlaySession.ID, mediaSourceID, *originalSource, *candidateSource)
		return restored, nil, false, errors.Join(err, rollbackErr)
	}
	restarted, err := h.restartCompatTranscodeForAudioSelection(ctx, updatedPlaySession, *updatedSource, positionSeconds)
	if err != nil {
		restored, rollbackErr := h.rollbackCompatAudioSelection(updatedPlaySession.ID, mediaSourceID, *originalSource, *candidateSource)
		return restored, nil, false, errors.Join(err, rollbackErr)
	}
	return updatedPlaySession, updatedSource, restarted, nil
}

func (h *PlaybackHandler) rollbackCompatAudioSelection(
	playSessionID, mediaSourceID string,
	originalSource, attemptedSource PlaybackMediaSource,
) (*PlaybackSession, error) {
	if h.playbackStore == nil {
		return nil, ErrSessionNotFound
	}
	updateErr := h.playbackStore.Update(playSessionID, func(current *PlaybackSession) error {
		for index := range current.MediaSources {
			if mediaSourceID == "" && index == 0 || mediaSourceIDsEqual(current.MediaSources[index].ID, originalSource.ID) {
				if !compatOptionalIntEqual(current.MediaSources[index].SelectedAudioStreamIndex, attemptedSource.SelectedAudioStreamIndex) {
					return nil
				}
				if originalSource.SelectedAudioStreamIndex == nil {
					current.MediaSources[index].SelectedAudioStreamIndex = nil
				} else {
					current.MediaSources[index].SelectedAudioStreamIndex = intPtr(*originalSource.SelectedAudioStreamIndex)
				}
				return nil
			}
		}
		return ErrSessionNotFound
	})
	restored, ok := h.playbackStore.Get(playSessionID)
	if !ok {
		return nil, errors.Join(updateErr, ErrSessionNotFound)
	}
	restoredSource, sourceErr := compatPlaybackSource(restored, mediaSourceID)
	if sourceErr != nil {
		return restored, errors.Join(updateErr, sourceErr)
	}
	if !compatOptionalIntEqual(restoredSource.SelectedAudioStreamIndex, originalSource.SelectedAudioStreamIndex) {
		return restored, updateErr
	}
	if syncErr := h.syncUpstreamAudioSelection(restored, originalSource); syncErr != nil {
		return restored, errors.Join(updateErr, fmt.Errorf("restore upstream audio selection: %w", syncErr))
	}
	return restored, updateErr
}

func compatOptionalIntEqual(left, right *int) bool {
	return left == nil && right == nil || left != nil && right != nil && *left == *right
}

func (h *PlaybackHandler) setSelectedAudioStream(playSessionID, mediaSourceID string, audioStreamIndex int) (*PlaybackSession, *PlaybackMediaSource, error) {
	var updatedSource PlaybackMediaSource
	if err := h.playbackStore.Update(playSessionID, func(current *PlaybackSession) error {
		sourceIndex := 0
		if mediaSourceID != "" {
			sourceIndex = -1
			for index := range current.MediaSources {
				if mediaSourceIDsEqual(current.MediaSources[index].ID, mediaSourceID) {
					sourceIndex = index
					break
				}
			}
		}
		if sourceIndex < 0 || sourceIndex >= len(current.MediaSources) {
			return ErrSessionNotFound
		}
		if !isValidCompatAudioStreamIndex(current.MediaSources[sourceIndex].Version, audioStreamIndex) {
			return fmt.Errorf("invalid compat audio stream index")
		}
		current.MediaSources[sourceIndex].SelectedAudioStreamIndex = intPtr(audioStreamIndex)
		updatedSource = current.MediaSources[sourceIndex]
		return nil
	}); err != nil {
		return nil, nil, err
	}

	updatedPlaySession, ok := h.playbackStore.Get(playSessionID)
	if !ok {
		return nil, nil, ErrSessionNotFound
	}
	return updatedPlaySession, &updatedSource, nil
}

func (h *PlaybackHandler) syncUpstreamAudioSelection(playSession *PlaybackSession, source PlaybackMediaSource) error {
	if h.sessionMgr == nil || playSession == nil || playSession.UpstreamSessionID == "" {
		return nil
	}
	audioTrackIndex, ok := compatAudioTrackIndex(source)
	if !ok {
		return nil
	}
	return h.sessionMgr.UpdateAudioTrack(
		playSession.UpstreamSessionID,
		audioTrackIndex,
		compatPlayMethod(playSession.UpstreamPlayMethod),
	)
}

func (h *PlaybackHandler) restartCompatTranscodeForAudioSelection(
	ctx context.Context,
	playSession *PlaybackSession,
	source PlaybackMediaSource,
	positionSeconds float64,
) (bool, error) {
	if playSession == nil || playSession.UpstreamSessionID == "" || playSession.UpstreamPlayMethod != "transcode" {
		return false, nil
	}

	audioTrackIndex, ok := compatAudioTrackIndex(source)
	if !ok {
		return false, nil
	}

	if transcodeSession := h.tm.GetTranscodeSession(playSession.UpstreamSessionID); transcodeSession != nil {
		sourceAudioChannels := compatHLSRecipeSourceAudioChannels(source)
		if err := h.requireLocalAudioDownmixCapability(ctx, sourceAudioChannels); err != nil {
			return false, err
		}
		previousOpts := transcodeSession.Opts()
		transcodeSession.SetAudioTrackIndex(audioTrackIndex)
		// A new selection is always mandatory, even on a runtime rebuilt from a
		// recipe written before negotiated audio was.
		transcodeSession.SetRequireAudioTrack(compatRequiresAudioTrack(source))
		transcodeSession.SetSourceAudioChannels(sourceAudioChannels)
		// A keyframe-planned session's segments vary in length, so the
		// session maps the position to its segment.
		startSegment := transcodeSession.SegmentAt(positionSeconds)
		if err := h.tm.RestartSessionLocked(ctx, playSession.UpstreamSessionID, transcodeSession, positionSeconds, startSegment); err != nil {
			transcodeSession.SetAudioTrackIndex(previousOpts.AudioTrackIndex)
			transcodeSession.SetRequireAudioTrack(previousOpts.RequireAudioTrack)
			transcodeSession.SetSourceAudioChannels(previousOpts.SourceAudioChannels)
			if errors.Is(err, playback.ErrSessionSuperseded) {
				return false, err
			}
			rollbackErr := h.tm.RestartSessionLocked(
				context.WithoutCancel(ctx),
				playSession.UpstreamSessionID,
				transcodeSession,
				positionSeconds,
				startSegment,
			)
			if rollbackErr != nil {
				return false, errors.Join(err, fmt.Errorf("restore previous audio recipe: %w", rollbackErr))
			}
			return false, err
		}
		// Re-persist the durable recipe so reconstruct after a central restart
		// rebuilds ffmpeg from the newly selected audio track rather than the
		// stale original. SetAudioTrackIndex mutated the live opts, so read them
		// back. Best-effort: a stale recipe only costs node-restart resilience,
		// not the live stream. A keyframe-planned session's recipe keeps its
		// start at the beginning, so a rebuild serves the same planned playlist.
		opts := transcodeSession.RecipeOpts()
		if err := h.persistTranscodeRecipe(context.WithoutCancel(ctx), playSession.ID, playSession.UpstreamSessionID, opts); err != nil {
			slog.WarnContext(ctx, "persist audio-restarted transcode recipe", "component", "jellycompat", "error", err,
				"play_session_id", playSessionFingerprint(playSession.ID), "playback_session_id", playSession.UpstreamSessionID)
		}
		return true, nil
	}

	if h.sessionMgr == nil {
		return false, nil
	}
	upstreamSession, err := h.sessionMgr.GetSession(playSession.UpstreamSessionID)
	if err != nil {
		return false, err
	}
	if upstreamSession.TranscodeNodeURL == "" {
		return false, nil
	}
	if h.fileResolver == nil {
		return false, fmt.Errorf("file resolver not available")
	}
	file, err := h.fileResolver.GetByID(ctx, source.FileID)
	if err != nil {
		return false, err
	}
	// The player holds a keyframe-planned session's playlist, planned from the
	// beginning. The node starts the replacement in a new output directory and
	// plans only a run from the beginning, so restart from the recipe's start,
	// as RecipeOpts keeps a local session's recipe: the node plans the same
	// segments, and the player's next segment request restarts FFmpeg at the
	// planned segment for its position once the from-start run has set the
	// timeline (#4044). The recipe records whether the node planned: a session
	// that kept FFmpeg's playlist, because the node couldn't plan it or
	// predates the attestation, restarts at the position. A planned session's
	// replacement must plan too: one that keeps FFmpeg's playlist, because the
	// index has become unreadable or the plan can't be recorded, is stopped
	// and the switch fails rather than serve segments the playlist doesn't
	// list.
	seekSeconds := positionSeconds
	planned := false
	if recipe := playSession.Recipe; recipe != nil && recipe.KeyframePlanned &&
		recipe.SeekSeconds == 0 && recipe.StartSegmentNumber == 0 {
		seekSeconds, planned = 0, true
	}
	if err := h.startRemoteTranscodeWithToneMapMode(context.WithoutCancel(ctx), playSession.ID, playSession.UpstreamSessionID,
		source, file, seekSeconds, upstreamSession.TranscodeNodeURL, "", planned); err != nil {
		if errors.Is(err, errRemoteStartAdoptedLocal) || errors.Is(err, errRemoteStartAdoptedRemote) {
			return true, nil
		}
		return false, err
	}
	return true, nil
}

func (h *PlaybackHandler) compatSegmentDuration() int {
	return compatSegmentDuration
}

// createStaticPlaySession builds an on-the-fly play session for Infuse-style
// Static=true direct play requests that skip PlaybackInfo. clientPlaySessionID
// is the client's own PlaySessionId (if it sent one) so later playback reports
// carrying it can resolve this session directly.
func (h *PlaybackHandler) createStaticPlaySession(ctx context.Context, session *Session, routeID, mediaSourceID, clientPlaySessionID string) (*PlaybackSession, *PlaybackMediaSource, error) {
	contentID, routeFileID, err := decodeContentOrMediaSourceID(ctx, h.codec, routeID)
	if err != nil {
		return nil, nil, ErrSessionNotFound
	}
	sourceFromRoute := mediaSourceID == "" && routeFileID > 0
	if sourceFromRoute {
		mediaSourceID = h.codec.EncodeIntID(EncodedIDMediaSource, routeFileID)
	}
	detail, err := h.content.GetItemDetail(ctx, session, contentID, nil)
	if err != nil || detail == nil || len(detail.Versions) == 0 {
		return nil, nil, ErrSessionNotFound
	}

	playSessionID := h.codec.EncodeStringID(EncodedIDPlaySession, uuidNewString())
	sources := make([]PlaybackMediaSource, 0, len(detail.Versions))
	serverBitrateCapKbps, err := h.serverBitrateCap(ctx, session)
	if err != nil {
		return nil, nil, errServerBitrateScopeUnavailable
	}
	allow4KTranscode := h.allow4KVideoTranscode(ctx)
	for _, version := range detail.Versions {
		// Reused requests and reports may omit MediaSourceId. Keep their
		// default source bound to the file selected by the route.
		if sourceFromRoute && int64(version.FileID) != routeFileID {
			continue
		}
		source := h.buildPlaybackSource(routeID, playSessionID, version, DeviceProfile{}, playbackInfoRequest{serverBitrateCapKbps: serverBitrateCapKbps, streamLocation: string(streamlocation.FromContext(ctx)), episode: detail.Type == compatEpisodeType}, allow4KTranscode)
		sources = append(sources, source)
	}

	ps := &PlaybackSession{
		ID:                  playSessionID,
		CompatToken:         session.Token,
		ItemID:              detail.ContentID,
		RouteItemID:         routeID,
		ClientPlaySessionID: clientPlaySessionID,
		UserID:              session.PseudoUserID.String(),
		MediaSources:        sources,
	}
	if sourceFromRoute && findMediaSource(ps, mediaSourceID) == nil {
		// The route named a version the item no longer has. Without this, the
		// item alias below would match RouteItemID and play the first version.
		return nil, nil, ErrSessionNotFound
	}
	matched := playbackRouteSource(ps, mediaSourceID, true, true)
	if matched != nil {
		if serverBitrateCapKbps > 0 && !matched.SupportsDirectPlay {
			return nil, nil, errServerBitrateDirectUnavailable
		}
		ps.StaticSourceID = matched.ID
		h.playbackStore.Put(*ps)
	}
	return ps, matched, nil
}

var errPlaybackRouteMismatch = errors.New("playback session does not match requested item")

// playSessionReadError is a route resolution that failed because the playback
// store could not be read and held no cached session, not because the
// session is absent.
type playSessionReadError struct {
	playSessionID string
	err           error
}

func (e *playSessionReadError) Error() string { return "reading play session: " + e.err.Error() }
func (e *playSessionReadError) Unwrap() error { return e.err }

// endPlayIfFileGone ends a play whose file row is gone, as the other terminal
// failures of a playback start do. Any other lookup failure keeps the play so
// the client's retry of the retryable 503 finds it.
func (h *PlaybackHandler) endPlayIfFileGone(r *http.Request, playSession *PlaybackSession, err error) {
	if errors.Is(err, scanner.ErrFileNotFound) {
		h.teardownPlaySession(context.WithoutCancel(r.Context()), playSession)
	}
}

// writeCompatFileLookupError answers a media route whose file lookup failed:
// 404 only when the file row is gone. Any other failure (a database timeout,
// an exhausted pool) says nothing about the file, so the client gets a
// retryable 503 instead of being told the file was removed.
func writeCompatFileLookupError(w http.ResponseWriter, r *http.Request, fileID int, err error) {
	if errors.Is(err, scanner.ErrFileNotFound) {
		writeError(w, http.StatusNotFound, "NotFound", "Media file not found")
		return
	}
	if r.Context().Err() == nil {
		slog.WarnContext(r.Context(), "jellycompat: media file lookup failed; answering 503", "component", "jellycompat",
			"path", redactHLSPlaySessionID(r.URL.Path), "file_id", fileID, "error", logredact.SanitizeText(err.Error()))
	}
	writeSessionCheckUnavailable(w)
}

// writeIfPlaySessionUnreadable answers the retryable 503 for a route
// resolution that failed on an unreadable playback store, and reports whether
// it did, so a brief outage does not end playback with a 404 (#4067).
func writeIfPlaySessionUnreadable(w http.ResponseWriter, r *http.Request, err error) bool {
	readErr, ok := errors.AsType[*playSessionReadError](err)
	if !ok {
		return false
	}
	writePlaySessionLookupFailed(w, r, readErr.playSessionID, readErr.err)
	return true
}

func (h *PlaybackHandler) resolvePlaybackRoute(r *http.Request, compatSession *Session, routeID, mediaSourceID string) (*PlaybackSession, *PlaybackMediaSource, error) {
	clientPlaySessionID := newCaseInsensitiveQuery(r.URL.Query()).Get("PlaySessionId")
	// Only progressive routes support Jellyfin's MediaSource.Id == Item.Id
	// convention. Subtitle and attachment routes identify an exact source.
	allowItemAlias := chiURLParam(r, "routeMediaSourceId") == ""
	staticRequest := strings.EqualFold(newCaseInsensitiveQuery(r.URL.Query()).Get("Static"), "true")
	// readErr keeps a failed read of the client's PlaySessionId: the route
	// lookup below may still find the session cached, and only when it doesn't
	// is the request answered as unreadable rather than absent.
	var readErr error
	// A request authorized by a play's PlaySessionId or per-play tag is
	// served as that play, whatever PlaySessionId it also carries: a tag
	// request carries none, and the ID-less fallback below would pick
	// whichever started play matches. A play that can't be read answers as
	// retryable; one that is gone falls through.
	if grant := playbackGrantFromContext(r.Context()); grant != nil {
		playSession, ok, err := h.playbackStore.Lookup(grant.ID)
		if err != nil {
			return nil, nil, &playSessionReadError{playSessionID: grant.ID, err: err}
		}
		if ok && playSession.CompatToken == compatSession.Token {
			if source, matched := resolvePlaybackSessionRouteSource(playSession, routeID, mediaSourceID, allowItemAlias, staticRequest); matched {
				return playSession, source, nil
			}
		}
	}
	if clientPlaySessionID != "" {
		playSession, ok, err := h.playbackStore.Lookup(clientPlaySessionID)
		if err != nil {
			readErr = &playSessionReadError{playSessionID: clientPlaySessionID, err: err}
		}
		if ok && playSession.CompatToken == compatSession.Token {
			source, matched := resolvePlaybackSessionRouteSource(playSession, routeID, mediaSourceID, allowItemAlias, staticRequest)
			if !matched {
				return nil, nil, errPlaybackRouteMismatch
			}
			return playSession, source, nil
		}
		// Clients that skip PlaybackInfo reuse their own PlaySessionId on range
		// requests. Reuse remains scoped to this token and the requested item.
	}

	// An ID-less direct player's repeated range requests and resumes belong
	// to the already-started stream, not an unstarted PlaybackInfo negotiation.
	if clientPlaySessionID == "" && staticRequest {
		active, err := h.playbackStore.FindUnidentifiedPlayback(compatSession.Token, routeID, mediaSourceID)
		if err != nil {
			// Two started plays matching is an answer: the request can't be
			// bound to either. Any other failure (an unreadable store, a write
			// still pending, an identity that changed mid-lookup) passes, so
			// the request is answered as retryable.
			if errors.Is(err, errUnidentifiedPlaybackAmbiguous) {
				return nil, nil, err
			}
			return nil, nil, &playSessionReadError{err: err}
		}
		if active != nil {
			source, matched := resolvePlaybackSessionRouteSource(active, routeID, mediaSourceID, allowItemAlias, staticRequest)
			if !matched {
				return nil, nil, errPlaybackRouteMismatch
			}
			return active, source, nil
		}
	}

	playSession, _, ok, err := h.playbackStore.LookupByRoute(compatSession.Token, routeID)
	if err != nil {
		return nil, nil, &playSessionReadError{playSessionID: clientPlaySessionID, err: err}
	}
	if !ok {
		if readErr != nil {
			return nil, nil, readErr
		}
		return nil, nil, ErrSessionNotFound
	}
	source, matched := resolvePlaybackSessionRouteSource(playSession, routeID, mediaSourceID, allowItemAlias, staticRequest)
	if !matched {
		return nil, nil, errPlaybackRouteMismatch
	}
	if source == nil {
		return playSession, nil, nil
	}
	if clientPlaySessionID != "" && playSession.ClientPlaySessionID != clientPlaySessionID {
		// Remember the client's ID only after item and source validation.
		if h.playbackStore.Update(playSession.ID, func(current *PlaybackSession) error {
			current.ClientPlaySessionID = clientPlaySessionID
			return nil
		}) == nil {
			playSession.ClientPlaySessionID = clientPlaySessionID
		}
	}
	return playSession, source, nil
}

// resolvePlaybackSessionRouteSource verifies that routeID names session's
// negotiated item or one of its offered media sources (without a contradicting
// mediaSourceID) and returns the selected source within that session.
func resolvePlaybackSessionRouteSource(
	session *PlaybackSession,
	routeID, mediaSourceID string,
	allowItemAlias, staticRequest bool,
) (*PlaybackMediaSource, bool) {
	if !playbackRouteMatches(session, routeID, mediaSourceID) {
		return nil, false
	}
	if mediaSourceIDsEqual(session.RouteItemID, routeID) {
		return playbackRouteSource(session, mediaSourceID, allowItemAlias, staticRequest), true
	}
	return findMediaSource(session, routeID), true
}

func playbackRouteSource(session *PlaybackSession, mediaSourceID string, allowItemAlias, staticRequest bool) *PlaybackMediaSource {
	// A session keyed on a media-source id has a RouteItemID that is also a
	// source id, so an exact source match wins over the item alias.
	if source := findMediaSource(session, mediaSourceID); source != nil {
		return source
	}
	if mediaSourceID == "" || (allowItemAlias && mediaSourceIDsEqual(mediaSourceID, session.RouteItemID)) {
		// A request that names no version follows the one the play streams,
		// as child HLS requests do; only a named version switches the play.
		if bound := boundMediaSource(session); bound != nil &&
			(!staticRequest || bound.ServerBitrateCapKbps == 0 || bound.SupportsDirectPlay) {
			return bound
		}
		if staticRequest {
			for _, source := range session.MediaSources {
				if source.ServerBitrateCapKbps > 0 && source.SupportsDirectPlay {
					copy := source
					return &copy
				}
			}
		}
		return firstMediaSource(session)
	}
	return nil
}

func firstMediaSource(session *PlaybackSession) *PlaybackMediaSource {
	if session == nil || len(session.MediaSources) == 0 {
		return nil
	}
	source := session.MediaSources[0]
	return &source
}

// playedMediaSource returns the version a play is streaming: the source the
// report's MediaSourceId names, or else the one whose file the upstream session
// streams. A play negotiated without a MediaSourceId (PlaybackInfo without
// one, or Static=true direct play) lists every version, so the first one
// listed can be another cut. Nil when neither identifies a source.
func playedMediaSource(session *PlaybackSession, mediaSourceID string) *PlaybackMediaSource {
	if source := findMediaSource(session, mediaSourceID); source != nil {
		return source
	}
	return boundMediaSource(session)
}

// boundMediaSource returns the play's source for the file its upstream
// session streams, or nil when none is recorded.
func boundMediaSource(session *PlaybackSession) *PlaybackMediaSource {
	if session == nil || session.UpstreamMediaFileID == 0 {
		return nil
	}
	return mediaSourceByFileID(session, session.UpstreamMediaFileID)
}

// mediaSourceByFileID returns a copy of the play's source for fileID, or nil.
func mediaSourceByFileID(session *PlaybackSession, fileID int) *PlaybackMediaSource {
	for _, source := range session.MediaSources {
		if source.FileID == fileID {
			copy := source
			return &copy
		}
	}
	return nil
}

// reportedSource returns the source whose runtime and end credits a progress
// report is judged against: the played version (see playedMediaSource), whose
// runtime is 0 when it has none, or the first listed version with a runtime
// when no version can be identified. identified reports which of the two it
// is; nil when the play lists neither.
func reportedSource(session *PlaybackSession, mediaSourceID string) (source *PlaybackMediaSource, identified bool) {
	if source := playedMediaSource(session, mediaSourceID); source != nil {
		return source, true
	}
	for _, source := range session.MediaSources {
		if source.Version.Duration > 0 {
			return &source, false
		}
	}
	return nil, false
}

func findMediaSource(session *PlaybackSession, mediaSourceID string) *PlaybackMediaSource {
	if session == nil {
		return nil
	}
	for _, source := range session.MediaSources {
		if mediaSourceIDsEqual(source.ID, mediaSourceID) {
			copy := source
			return &copy
		}
	}
	return nil
}

func compatPlayMethod(method string) playback.PlayMethod {
	switch strings.ToLower(strings.TrimSpace(method)) {
	case "remux":
		return playback.PlayRemux
	case "transcode":
		return playback.PlayTranscode
	default:
		return playback.PlayDirect
	}
}

func rewriteManifest(manifest []byte, routeItemID, playlistID, mediaSourceID, routePathSegment string) []byte {
	var out strings.Builder
	scanner := bufio.NewScanner(strings.NewReader(string(manifest)))
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "#EXT-X-MAP:URI=\""):
			prefix := "#EXT-X-MAP:URI=\""
			uri := strings.TrimSuffix(strings.TrimPrefix(line, prefix), "\"")
			line = prefix + buildSegmentProxyPath(routeItemID, playlistID, mediaSourceID, uri, routePathSegment) + "\""
		case line != "" && !strings.HasPrefix(line, "#"):
			line = buildSegmentProxyPath(routeItemID, playlistID, mediaSourceID, line, routePathSegment)
		}
		out.WriteString(line)
		out.WriteByte('\n')
	}
	return []byte(out.String())
}

func buildSegmentProxyPath(routeItemID, playlistID, mediaSourceID, current, routePathSegment string) string {
	base := path.Base(current)
	query := url.Values{}
	if parsed, err := url.Parse(current); err == nil {
		base = path.Base(parsed.Path)
		query = parsed.Query()
	}
	query.Set("PlaySessionId", playlistID)
	if mediaSourceID != "" {
		query.Set("MediaSourceId", mediaSourceID)
	}
	qs := "?" + query.Encode()
	basePath := fmt.Sprintf("/Videos/%s", routeItemID)
	if routePathSegment != "" {
		basePath += "/" + routePathSegment
	}
	if base == "stream.m3u8" {
		return fmt.Sprintf("%s/hls/%s/stream.m3u8%s", basePath, playlistID, qs)
	}
	if strings.Contains(base, ".") {
		ext := path.Ext(base)
		name := strings.TrimSuffix(base, ext)
		return fmt.Sprintf("%s/hls/%s/%s%s%s", basePath, playlistID, name, ext, qs)
	}
	return fmt.Sprintf("%s/hls/%s/%s%s", basePath, playlistID, base, qs)
}

func generateCompatCopyVideoMasterManifest(source PlaybackMediaSource, routeItemID, playlistID, routePathSegment string) []byte {
	variantURL := buildSegmentProxyPath(routeItemID, playlistID, source.ID, "stream.m3u8", routePathSegment)
	return generateCompatCopyVideoMasterManifestForVariant(source, variantURL)
}

func generateCompatCopyVideoMasterManifestForVariant(source PlaybackMediaSource, variantURL string) []byte {
	video := compatPrimaryVideoTrack(source.Version)
	if source.DVStripToHDR10 {
		// The variant carries the HDR10 base layer, not the Dolby Vision source.
		video = compatPrimaryVideoTrack(compatHDR10BaseVersion(source.Version))
	}
	audio := compatAudioTrack(source.Version, effectiveCompatAudioStreamIndex(source))

	bandwidth := source.Version.Bitrate * 1000
	if bandwidth <= 0 {
		bandwidth = (video.Bitrate + audio.Bitrate) * 1000
	}
	if bandwidth <= 0 {
		bandwidth = 1
	}

	attributes := []string{
		fmt.Sprintf("BANDWIDTH=%d", bandwidth),
		fmt.Sprintf("AVERAGE-BANDWIDTH=%d", bandwidth),
	}
	videoRange := compatMasterVideoRange(video, source.Version.HDR)
	if videoRange != "" {
		attributes = append(attributes, "VIDEO-RANGE="+videoRange)
	}
	if codecs := compatMasterCodecs(compatMasterVideoCodec(video), source, audio); codecs != "" {
		attributes = append(attributes, fmt.Sprintf("CODECS=%q", codecs))
		if supplemental := compatMasterSupplementalCodec(video); supplemental != "" {
			attributes = append(attributes, fmt.Sprintf("SUPPLEMENTAL-CODECS=%q", supplemental))
		}
	}
	shape := compatMasterShapeAttributes(video)
	attributes = append(attributes, shape...)

	manifest := "#EXTM3U\n"
	if source.DOVIVariant && !source.HLSRemuxMPEGTS {
		// Jellyfin 12 lists the spec-compliant Dolby Vision variant first so
		// DV-capable players pick it over the hvc1 fallback at equal bandwidth.
		// Only its CODECS sets it apart, so it needs a complete list.
		if codecs := compatMasterCodecs(compatDOVICodecString(video), source, audio); codecs != "" {
			// Dolby Vision keeps its base layer's range: HLG for AV1 10.4 and
			// PQ for the rest.
			doviRange := videoRange
			if doviRange == "" {
				doviRange = "PQ"
			}
			dovi := []string{
				fmt.Sprintf("BANDWIDTH=%d", bandwidth),
				fmt.Sprintf("AVERAGE-BANDWIDTH=%d", bandwidth),
				"VIDEO-RANGE=" + doviRange,
				fmt.Sprintf("CODECS=%q", codecs),
			}
			dovi = append(dovi, shape...)
			manifest += "#EXT-X-STREAM-INF:" + strings.Join(dovi, ",") + "\n" + variantURL + "\n"
		}
	}
	return []byte(manifest + "#EXT-X-STREAM-INF:" + strings.Join(attributes, ",") + "\n" + variantURL + "\n")
}

// compatMasterShapeAttributes returns the RESOLUTION and FRAME-RATE
// attributes shared by every variant of a copy master playlist.
func compatMasterShapeAttributes(video models.VideoTrack) []string {
	var attributes []string
	if video.Width > 0 && video.Height > 0 {
		attributes = append(attributes, fmt.Sprintf("RESOLUTION=%dx%d", video.Width, video.Height))
	}
	if frameRate := parseCompatFrameRate(video.FrameRate); frameRate > 0 {
		rounded := math.Round(frameRate*1000) / 1000
		attributes = append(attributes, "FRAME-RATE="+strconv.FormatFloat(rounded, 'f', -1, 64))
	}
	return attributes
}

// compatDOVICodecString is the Dolby Vision CODECS entry of the dvh1/dav1
// variant (see compatDOVIVariantEligible): dvh1.PP.LL for HEVC, dav1.PP.LL
// for AV1.
func compatDOVICodecString(video models.VideoTrack) string {
	fourCC := "dvh1"
	if strings.EqualFold(strings.TrimSpace(video.Codec), "av1") {
		fourCC = "dav1"
	}
	return fmt.Sprintf("%s.%02d.%02d", fourCC, video.DVProfile, video.DVLevel)
}

func compatMasterVideoRange(video models.VideoTrack, versionHDR bool) string {
	switch compatVideoRangeType(video, versionHDR) {
	case compatRangeHLG, compatRangeDOVIWithHLG:
		return compatRangeHLG
	case compatRangeHDR10, compatRangeHDR10Plus, compatRangeDOVI, compatRangeDOVIWithHDR, compatRangeDOVIWithHDRPlus:
		return "PQ"
	case compatRangeSDR, compatRangeDOVIWithSDR:
		return compatRangeSDR
	default:
		return ""
	}
}

// compatMasterCodecs returns a copy variant's CODECS value: the video entry,
// then the audio entry when the variant carries audio. RFC 8216 requires the
// list to name every format, and Media3 and AVPlayer build their tracks from
// it, so a partial list is worse than none: it returns "" when either entry
// is unknown.
func compatMasterCodecs(videoCodec string, source PlaybackMediaSource, audio models.AudioTrack) string {
	if videoCodec == "" {
		return ""
	}
	audioCodec := compatMasterAudioCodec(source, audio)
	switch {
	case audioCodec != "":
		return videoCodec + "," + audioCodec
	case len(source.Version.AudioTracks) == 0 && strings.TrimSpace(audio.Codec) == "":
		return videoCodec
	default:
		return ""
	}
}

// compatMasterVideoCodec returns the RFC 6381 CODECS entry for the copied
// video, or "" when the probe lacks the level, names a profile the entry
// cannot describe, or lacks another fact the entry needs.
func compatMasterVideoCodec(video models.VideoTrack) string {
	switch strings.ToLower(strings.TrimSpace(video.Codec)) {
	case compatVideoCodecHEVC, "h265":
		profile := compatHEVCCodecProfiles[strings.ToLower(strings.ReplaceAll(video.Profile, " ", ""))]
		if video.Level > 0 && profile != "" {
			return fmt.Sprintf("hvc1.%s.L%d.B0", profile, video.Level)
		}
	case compatTargetVideoCodec, "avc":
		profile := compatH264CodecProfiles[strings.ToLower(strings.TrimSpace(video.Profile))]
		if video.Level > 0 && profile != "" {
			return fmt.Sprintf("avc1.%s%02X", profile, video.Level)
		}
	case compatVideoCodecAV1:
		return compatAV1CodecString(video)
	case compatVideoCodecVP9:
		return compatVP9CodecString(video)
	}
	return ""
}

// compatH264CodecProfiles maps FFprobe's H.264 profile name to the
// profile_idc and constraint flag bytes of the avc1 entry. The intra profiles
// require constraint_set3_flag. Other profiles (Extended, CAVLC 4:4:4) are
// left out rather than declared as a profile the stream does not have.
//
//nolint:goconst // FFprobe profile names, listed verbatim.
var compatH264CodecProfiles = map[string]string{
	"constrained baseline":  "4240",
	"baseline":              "42E0",
	"main":                  "4D40",
	"high":                  "6400",
	"high 10":               "6E00",
	"high 10 intra":         "6E10",
	"high 4:2:2":            "7A00",
	"high 4:2:2 intra":      "7A10",
	"high 4:4:4 predictive": "F400",
	"high 4:4:4 intra":      "F410",
}

// compatHEVCCodecProfiles maps FFprobe's HEVC profile name, spaces removed,
// to the profile and compatibility fields of the hvc1 entry. Range Extensions
// and the other extension profiles are told apart only by constraint flags
// the probe does not report, so they get no entry.
var compatHEVCCodecProfiles = map[string]string{
	"main":   "1.4",
	"main10": "2.4",
}

// compatAV1CodecString builds the short form av01.0.LLM.DD (AV1 ISOBMFF,
// codecs parameter) for Main profile, the 4:2:0 profile the short form
// implies. FFprobe reports the level as seq_level_idx; level 2.0 is 0, which
// the catalog cannot tell apart from an unknown level, so it is left out. It
// does not report seq_tier, so the entry claims Main tier as Jellyfin does:
// the AV1 spec fixes Main tier up to seq_level_idx 7, and encoders write Main
// above it unless told otherwise.
func compatAV1CodecString(video models.VideoTrack) string {
	bitDepth := models.NormalizeVideoBitDepth(video.BitDepth, video.PixelFormat, video.Profile)
	if !strings.EqualFold(strings.TrimSpace(video.Profile), "main") ||
		video.Level <= 0 || video.Level > 31 || (bitDepth != 8 && bitDepth != 10) ||
		!compatShortCodecStringColor(video) {
		return ""
	}
	return fmt.Sprintf("av01.0.%02dM.%02d", video.Level, bitDepth)
}

// compatVP9CodecString builds the short form vp09.PP.LL.DD (VP codec ISO media
// file format binding) for profiles 0 and 2, the 4:2:0 profiles the short form
// implies. The level is the one FFmpeg's MP4 muxer writes into the init
// segment's vpcC box: the probed level when known (FFprobe reports none today),
// else the lowest level whose maximum luma picture size holds the frame,
// whatever the frame rate.
func compatVP9CodecString(video models.VideoTrack) string {
	var profile int
	switch strings.ToLower(strings.TrimSpace(video.Profile)) {
	case "profile 0":
		profile = 0
	case "profile 2":
		profile = 2
	default:
		return ""
	}
	bitDepth := models.NormalizeVideoBitDepth(video.BitDepth, video.PixelFormat, video.Profile)
	if (bitDepth != 8 && bitDepth != 10 && bitDepth != 12) || !compatShortCodecStringColor(video) {
		return ""
	}
	if video.Level > 0 {
		return fmt.Sprintf("vp09.%02d.%02d.%02d", profile, video.Level, bitDepth)
	}
	pictureSize := video.Width * video.Height
	if pictureSize <= 0 {
		return ""
	}
	for _, l := range compatVP9Levels {
		if pictureSize <= l.maxPictureSize {
			return fmt.Sprintf("vp09.%02d.%02d.%02d", profile, l.level, bitDepth)
		}
	}
	return ""
}

// compatShortCodecStringColor reports whether the track has the color the
// short av01 and vp09 forms imply when their optional fields are left out:
// not monochrome, limited range, and BT.709 or untagged primaries, transfer
// and matrix. HDR, full-range and monochrome streams get no CODECS entry
// rather than one that declares BT.709 SDR.
func compatShortCodecStringColor(video models.VideoTrack) bool {
	if strings.HasPrefix(strings.ToLower(video.PixelFormat), "gray") || strings.EqualFold(strings.TrimSpace(video.ColorRange), "pc") {
		return false
	}
	for _, value := range []string{video.ColorPrimaries, video.ColorTransfer, video.ColorSpace} {
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "", "unknown", "bt709": //nolint:goconst // ffprobe color names
		default:
			return false
		}
	}
	return true
}

// compatVP9Levels lists each VP9 level, coded as vpcC writes it, with its
// maximum luma picture size.
var compatVP9Levels = []struct{ level, maxPictureSize int }{
	{10, 36864}, {11, 73728}, {20, 122880}, {21, 245760}, {30, 552960},
	{31, 983040}, {40, 2228224}, {50, 8912896}, {60, 35651584},
}

// compatMasterAudioCodec returns the RFC 6381 CODECS entry for the audio a
// copy master playlist carries, or "" when the codec has none.
func compatMasterAudioCodec(source PlaybackMediaSource, audio models.AudioTrack) string {
	audioCodec := strings.ToLower(strings.TrimSpace(audio.Codec))
	if compatHLSTranscodesAudio(source) {
		audioCodec = compatTargetAudioCodec
	}
	switch audioCodec {
	case compatTargetAudioCodec:
		return compatAACCodecString(audio.Profile, compatHLSTranscodesAudio(source))
	case compatAudioCodecMP3:
		return "mp4a.40.34"
	case compatAudioCodecAC3, "ac-3":
		return "ac-3"
	case compatAudioCodecEAC3, "e-ac-3", "ec-3":
		return "ec-3"
	case compatAudioCodecFLAC:
		return "fLaC"
	case "alac":
		return "alac"
	case compatAudioCodecOpus:
		return "Opus"
	case "truehd", "mlp": //nolint:goconst // probed codec names
		return "mlpa"
	case "dts", "dca": //nolint:goconst // probed codec names
		return compatDTSCodecString(audio.Profile)
	default:
		return ""
	}
}

// compatAACCodecString names a copied AAC track by its probed profile (ffprobe
// reports "HE-AAC" and "HE-AACv2"); the transcode ladder always encodes AAC-LC.
func compatAACCodecString(profile string, transcoded bool) string {
	if transcoded {
		return hlsCodecAACLC
	}
	switch strings.ToUpper(strings.TrimSpace(profile)) {
	case "HE-AAC", "HE": //nolint:goconst // ffprobe AAC profile names
		return "mp4a.40.5"
	case "HE-AACV2":
		return "mp4a.40.29"
	default:
		return hlsCodecAACLC
	}
}

// compatDTSCodecString maps a copied DTS track's probed profile to its HLS
// sample-entry code, matching Jellyfin 12: core DTS (and unknown profiles) is
// dtsc, the lossless and high-resolution DTS-HD profiles are dtsh, and DTS
// Express is dtse. jellyfin-ffmpeg 8 also reports DTS:X on an HRA stream; that
// is still DTS-HD HRA underneath, so it stays dtsh where Jellyfin 12 falls
// back to dtsc.
func compatDTSCodecString(profile string) string {
	switch strings.ToUpper(strings.TrimSpace(profile)) {
	case "DTS-HD HRA", "DTS-HD HRA + DTS:X", "DTS-HD HRA + DTS:X IMAX", "DTS-HD MA", "DTS-HD MA + DTS:X", "DTS-HD MA + DTS:X IMAX": //nolint:goconst // ffprobe DTS profile names
		return hlsCodecDTSHD
	case "DTS EXPRESS":
		return "dtse"
	default:
		return hlsCodecDTSCore
	}
}

// RFC 6381 sample-entry codes used more than once in copy master playlists.
const (
	hlsCodecAACLC   = "mp4a.40.2"
	hlsCodecDTSCore = "dtsc"
	hlsCodecDTSHD   = "dtsh"
)

func compatMasterSupplementalCodec(video models.VideoTrack) string {
	if playback.VideoSampleEntryForDVCopy(video.DVProfile) != playback.VideoSampleEntryDVH1 || video.DVLevel <= 0 {
		return ""
	}
	rangeID := ""
	switch compatVideoRangeType(video, true) {
	case compatRangeDOVIWithHDR, compatRangeDOVIWithHDRPlus:
		rangeID = "db1p"
	case compatRangeDOVIWithHLG:
		rangeID = "db4h"
	}
	if rangeID == "" {
		return ""
	}
	return fmt.Sprintf("dvh1.%02d.%02d/%s", video.DVProfile, video.DVLevel, rangeID)
}

func copyProxyResponse(w http.ResponseWriter, resp *http.Response) {
	for key, values := range resp.Header {
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func chiURLParam(r *http.Request, key string) string {
	return chi.URLParam(r, key)
}

func seekSecondsFromTicks(seekStr string) float64 {
	if seekStr == "" {
		return 0
	}
	ticks, err := strconv.ParseInt(seekStr, 10, 64)
	if err != nil {
		return 0
	}
	return float64(ticks) / 10_000_000
}

// storedSubtitleIDQuery names the stored subtitle a jellycompat subtitle
// DeliveryUrl was issued for (see storedSubtitleDeliveryURL).
const storedSubtitleIDQuery = "StoredSubtitleId"

// findStoredSubtitle looks up a stored subtitle by the ID an issued URL
// carries, returning nil when it is not found. Only the file's own stored
// subtitles match, so an ID from another file is not found.
func (h *PlaybackHandler) findStoredSubtitle(ctx context.Context, fileID, id int) (*subtitles.DownloadedSubtitle, error) {
	if h.SubtitleRepo == nil || h.SubtitleBlobs == nil {
		return nil, nil
	}
	sub, err := h.SubtitleRepo.GetDownloadedSubtitle(ctx, id)
	if err != nil {
		return nil, err
	}
	if sub == nil || sub.MediaFileID != fileID {
		return nil, nil
	}
	return sub, nil
}

func (h *PlaybackHandler) serveStoredSubtitle(w http.ResponseWriter, r *http.Request, dl subtitles.DownloadedSubtitle, requestedFormat string, segmentPTSOffset int64) {
	data, err := h.SubtitleBlobs.Get(r.Context(), dl.S3Key)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "ServerError", "Failed to load subtitle from storage")
		return
	}
	// Apply the stored timing correction before conversion or windowing.
	data, err = subtitles.DeliveryBytes(&dl, data)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "ServerError", "Failed to prepare subtitle")
		return
	}
	// The correction can change behind the same URL.
	w.Header().Set("Cache-Control", "private, no-cache")
	h.subtitlePlayed(r, subtitles.SyncTarget{MediaFileID: dl.MediaFileID, StoredID: dl.ID})
	h.deliverTextSubtitle(w, r, string(dl.Format), data, requestedFormat, segmentPTSOffset)
}

// computeDownloadedSubBaseIndex returns the first index available for downloaded subtitles.
// This mirrors how buildMediaStreams assigns indices in handlers_playback.go:
// video tracks → audio tracks → subtitle tracks (using ffprobe index or positional index).
func computeDownloadedSubBaseIndex(file *models.MediaFile) int {
	maxIndex := -1

	// Check video tracks — indexed positionally starting at 0.
	for i := range file.VideoTracks {
		if i > maxIndex {
			maxIndex = i
		}
	}

	// Check audio tracks — indexed after video tracks.
	for i := range file.AudioTracks {
		idx := len(file.VideoTracks) + i
		if idx > maxIndex {
			maxIndex = idx
		}
	}

	// Check embedded subtitle tracks — they may use ffprobe indices (track.Index)
	// which can be non-sequential. Fall back to positional when Index is 0.
	for i, track := range file.SubtitleTracks {
		var idx int
		if track.Index > 0 {
			idx = track.Index
		} else {
			idx = len(file.VideoTracks) + len(file.AudioTracks) + i
		}
		if idx > maxIndex {
			maxIndex = idx
		}
	}

	// Check external subtitles — indexed after all embedded subtitle entries,
	// mirroring buildVersionSubtitleTracks + subtitleTrackIndex in PlaybackInfo.
	for i := range file.ExternalSubtitles {
		idx := externalSubtitleRouteIndex(file, i)
		if idx > maxIndex {
			maxIndex = idx
		}
	}

	return maxIndex + 1
}

// generateFullManifest builds a complete VOD-style HLS manifest covering the
// entire video duration. This allows clients to seek to any position even
// though segments may not have been transcoded yet.
//
// When startTimeOffsetSeconds > 0 (resume), the playlist still lists every
// segment but emits #EXT-X-START:TIME-OFFSET so the player begins playback at
// the resume position. Trimming the playlist to seg_K..seg_(N-1) instead would
// confuse clients that apply their own initial seek (Jellyfin Android TV's
// ExoPlayer): playlist-time and source-time would diverge, and seekTo(K*segDur)
// would land on seg_2K. The full-playlist + START tag form keeps the two
// timelines aligned for every client.
func generateFullManifest(durationSeconds, segDuration int, fmp4 bool, startTimeOffsetSeconds float64) []byte {
	if durationSeconds <= 0 {
		durationSeconds = 1
	}
	if segDuration <= 0 {
		segDuration = compatSegmentDuration
	}

	numSegments := int(math.Ceil(float64(durationSeconds) / float64(segDuration)))
	if startTimeOffsetSeconds < 0 || startTimeOffsetSeconds >= float64(durationSeconds) {
		startTimeOffsetSeconds = 0
	}

	var b strings.Builder
	b.WriteString("#EXTM3U\n")
	// EXT-X-START is a HLS protocol-version-6 tag, so a TS playlist that
	// emits it must advertise at least version 6 or strict clients can
	// reject the playlist — defeating the very resume case this code path
	// is for. fmp4 already requires version 7.
	hlsVersion := 3
	switch {
	case fmp4:
		hlsVersion = 7
	case startTimeOffsetSeconds > 0:
		hlsVersion = 6
	}
	b.WriteString(fmt.Sprintf("#EXT-X-VERSION:%d\n", hlsVersion))
	b.WriteString(fmt.Sprintf("#EXT-X-TARGETDURATION:%d\n", segDuration))
	b.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n")
	b.WriteString("#EXT-X-PLAYLIST-TYPE:VOD\n")
	if startTimeOffsetSeconds > 0 {
		b.WriteString(fmt.Sprintf("#EXT-X-START:TIME-OFFSET=%.6f,PRECISE=YES\n", startTimeOffsetSeconds))
	}
	if fmp4 {
		b.WriteString("#EXT-X-MAP:URI=\"init.mp4\"\n")
	}

	remaining := float64(durationSeconds)
	for i := range numSegments {
		segLen := math.Min(float64(segDuration), remaining)
		b.WriteString(fmt.Sprintf("#EXTINF:%.6f,\n", segLen))
		if fmp4 {
			b.WriteString(fmt.Sprintf("seg_%05d.m4s\n", i))
		} else {
			b.WriteString(fmt.Sprintf("seg_%05d.ts\n", i))
		}
		remaining -= segLen
	}

	b.WriteString("#EXT-X-ENDLIST\n")
	return []byte(b.String())
}
