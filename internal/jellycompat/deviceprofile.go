package jellycompat

import (
	"encoding/json"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	subtitleCodecASS    = "ass"
	subtitleCodecSRT    = "srt"
	subtitleCodecSSA    = "ssa"
	subtitleCodecVTT    = "vtt"
	subtitleCodecWebVTT = "webvtt"
	subtitleCodecSubRip = "subrip"
)

// DeviceProfile captures the subset of Jellyfin client capabilities the
// compat layer needs for direct-play, remux, and transcode negotiation.
type DeviceProfile struct {
	Name                string               `json:"Name,omitempty"`
	MaxStreamingBitrate int64                `json:"MaxStreamingBitrate,omitempty"`
	DirectPlayProfiles  []DirectPlayProfile  `json:"DirectPlayProfiles,omitempty"`
	TranscodingProfiles []TranscodingProfile `json:"TranscodingProfiles,omitempty"`
	ContainerProfiles   []ContainerProfile   `json:"ContainerProfiles,omitempty"`
	CodecProfiles       []CodecProfile       `json:"CodecProfiles,omitempty"`
	SubtitleProfiles    []SubtitleProfile    `json:"SubtitleProfiles,omitempty"`

	// hlsRemuxSampleEntry, when set, is the sample entry a copy-video HLS remux
	// will write, overriding the one derived from the source's Dolby Vision
	// profile. The HDR10 strip sets it because its output is always hvc1.
	hlsRemuxSampleEntry string
}

type ContainerProfile struct {
	Type       string             `json:"Type,omitempty"`
	Container  string             `json:"Container,omitempty"`
	Conditions []ProfileCondition `json:"Conditions,omitempty"`
}

type DirectPlayProfile struct {
	Type       string `json:"Type,omitempty"`
	Container  string `json:"Container,omitempty"`
	VideoCodec string `json:"VideoCodec,omitempty"`
	AudioCodec string `json:"AudioCodec,omitempty"`
}

type TranscodingProfile struct {
	MaxAudioChannels string             `json:"MaxAudioChannels,omitempty"`
	Conditions       []ProfileCondition `json:"Conditions,omitempty"`
	Type             string             `json:"Type,omitempty"`
	Container        string             `json:"Container,omitempty"`
	Protocol         string             `json:"Protocol,omitempty"`
	Context          string             `json:"Context,omitempty"`
	VideoCodec       string             `json:"VideoCodec,omitempty"`
	AudioCodec       string             `json:"AudioCodec,omitempty"`
}

type CodecProfile struct {
	Type            string             `json:"Type,omitempty"`
	Codec           string             `json:"Codec,omitempty"`
	Container       string             `json:"Container,omitempty"`
	SubContainer    string             `json:"SubContainer,omitempty"`
	Conditions      []ProfileCondition `json:"Conditions,omitempty"`
	ApplyConditions []ProfileCondition `json:"ApplyConditions,omitempty"`
}

type SubtitleProfile struct {
	Format    string `json:"Format,omitempty"`
	Method    string `json:"Method,omitempty"`
	Container string `json:"Container,omitempty"`
}

type ProfileCondition struct {
	Condition  string `json:"Condition,omitempty"`
	Property   string `json:"Property,omitempty"`
	Value      string `json:"Value,omitempty"`
	IsRequired bool   `json:"IsRequired"` // always written: a missing key reads back as true
}

// DeviceProfileStore keeps the last reported device profile per compat token.
type DeviceProfileStore struct {
	pool     *pgxpool.Pool
	mu       sync.RWMutex
	profiles map[string]storedDeviceProfile
	ttl      time.Duration
	now      func() time.Time
}

type storedDeviceProfile struct {
	profile   DeviceProfile
	expiresAt time.Time
}

// NewDeviceProfileStore creates a new in-memory device profile store.
func NewDeviceProfileStore(ttl time.Duration, now func() time.Time) *DeviceProfileStore {
	if now == nil {
		now = time.Now
	}
	if ttl <= 0 {
		ttl = 6 * time.Hour
	}
	return &DeviceProfileStore{
		profiles: make(map[string]storedDeviceProfile),
		ttl:      ttl,
		now:      now,
	}
}

// Put stores a device profile for a compat session token.
func (s *DeviceProfileStore) Put(token string, profile DeviceProfile) {
	if token == "" {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.profiles[token] = storedDeviceProfile{
		profile:   profile,
		expiresAt: s.now().Add(s.ttl),
	}
}

// Get returns the last device profile reported for a compat session token.
func (s *DeviceProfileStore) Get(token string) (DeviceProfile, bool) {
	s.mu.RLock()
	entry, ok := s.profiles[token]
	s.mu.RUnlock()
	if !ok {
		return DeviceProfile{}, false
	}
	if !entry.expiresAt.After(s.now()) {
		s.Delete(token)
		return DeviceProfile{}, false
	}
	return entry.profile, true
}

// Delete removes a stored device profile.
func (s *DeviceProfileStore) Delete(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.profiles, token)
}

// HasData reports whether the profile contains usable capability information.
func (p DeviceProfile) HasData() bool {
	return strings.TrimSpace(p.Name) != "" ||
		p.MaxStreamingBitrate > 0 ||
		len(p.DirectPlayProfiles) > 0 ||
		len(p.TranscodingProfiles) > 0 ||
		len(p.CodecProfiles) > 0 ||
		len(p.SubtitleProfiles) > 0 || len(p.ContainerProfiles) > 0
}

// ExternalSubtitleFormat returns the client-requested format for delivering an
// extractable text subtitle separately from the video. Prefer an exact codec
// match (preserving ASS styling), then the WebVTT conversion profile used by
// Jellyfin Web and WebOS.
func (p DeviceProfile) ExternalSubtitleFormat(codec string) (string, bool) {
	codec = normalizeSubtitleProfileFormat(codec)
	for _, profile := range p.SubtitleProfiles {
		if !strings.EqualFold(strings.TrimSpace(profile.Method), "External") {
			continue
		}
		format := normalizeSubtitleProfileFormat(profile.Format)
		if format == codec {
			return subtitleRouteFormat(format), true
		}
	}
	for _, profile := range p.SubtitleProfiles {
		if !strings.EqualFold(strings.TrimSpace(profile.Method), "External") {
			continue
		}
		format := normalizeSubtitleProfileFormat(profile.Format)
		if format == subtitleCodecVTT {
			return subtitleCodecVTT, true
		}
	}
	return "", false
}

func normalizeSubtitleProfileFormat(format string) string {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case subtitleCodecSubRip:
		return subtitleCodecSRT
	case subtitleCodecSSA:
		return subtitleCodecASS
	case subtitleCodecWebVTT:
		return subtitleCodecVTT
	default:
		return strings.ToLower(strings.TrimSpace(format))
	}
}

// refusesDirectPlay reports a profile that describes its transcodes but lists
// no DirectPlayProfiles. As in Jellyfin, it accepts no original file: Roku
// clients send exactly that to ask for a remux after direct play failed.
// Profiles without transcoding profiles keep the permissive fallback that
// checks codec profiles alone.
func (p DeviceProfile) refusesDirectPlay() bool {
	return len(p.DirectPlayProfiles) == 0 && len(p.TranscodingProfiles) > 0
}

// SupportsDirectPlay reports whether a version can be served as-is.
func (p DeviceProfile) SupportsDirectPlay(version catalog.FileVersion) bool {
	return p.SupportsDirectPlayForAudioStream(version, nil)
}

func (p DeviceProfile) SupportsDirectPlayForAudioStream(version catalog.FileVersion, audioStreamIndex *int) bool {
	if len(p.DirectPlayProfiles) == 0 {
		return !p.refusesDirectPlay() && p.codecProfileCompatibility(version, audioStreamIndex).supportsDirectPlay()
	}
	audioCodec := compatAudioCodec(version, audioStreamIndex)
	for _, profile := range p.DirectPlayProfiles {
		if !matchesVideoType(profile.Type) {
			continue
		}
		if matchesCSV(profile.Container, version.Container) &&
			matchesCSV(profile.VideoCodec, version.CodecVideo) &&
			matchesSourceAudioCSV(profile.AudioCodec, version, audioCodec) {
			return p.codecProfileCompatibility(version, audioStreamIndex).supportsDirectPlay()
		}
	}
	return false
}

// SupportsDirectStream reports whether a version can be remuxed without a full
// video transcode.
func (p DeviceProfile) SupportsDirectStream(version catalog.FileVersion) bool {
	version.Container = compatContainerMP4
	if len(p.DirectPlayProfiles) == 0 {
		return !p.refusesDirectPlay() && p.codecProfileCompatibility(version, nil).supportsDirectPlay()
	}
	for _, profile := range p.DirectPlayProfiles {
		if !matchesVideoType(profile.Type) {
			continue
		}
		if matchesCSV(profile.VideoCodec, version.CodecVideo) &&
			matchesSourceAudioCSV(profile.AudioCodec, version, version.CodecAudio) {
			return p.codecProfileCompatibility(version, nil).supportsDirectPlay()
		}
	}
	return false
}

// hlsVideoTranscodingContainers lists the containers of the profile's HLS
// video transcoding profiles, for logging why no encode fit.
func (p DeviceProfile) hlsVideoTranscodingContainers() []string {
	var containers []string
	for _, profile := range p.TranscodingProfiles {
		if !matchesVideoType(profile.Type) || !strings.EqualFold(strings.TrimSpace(profile.Protocol), compatHLSPathSegment) {
			continue
		}
		container := strings.ToLower(strings.TrimSpace(profile.Container))
		if container != "" && !slices.Contains(containers, container) {
			containers = append(containers, container)
		}
	}
	return containers
}

// SupportsTranscoding reports whether the client advertises HLS transcoding.
func (p DeviceProfile) SupportsTranscoding(version catalog.FileVersion) bool {
	return p.supportsTranscodingOutput(version, 2, 0, "")
}

func (p DeviceProfile) supportsTranscodingOutput(version catalog.FileVersion, channels, videoBitrateKbps int, resolution string) bool {
	return p.supportsVideoTranscodingOutput(version, channels, videoBitrateKbps, resolution, compatTargetVideoCodec, "ts", false)
}

// supportsHEVCTranscodingOutput requires an explicit HLS fMP4 profile. HEVC
// output has no permissive fallback because decode support is not encode-route support.
func (p DeviceProfile) supportsHEVCTranscodingOutput(version catalog.FileVersion, channels, videoBitrateKbps int, resolution string) bool {
	return p.supportsVideoTranscodingOutput(version, channels, videoBitrateKbps, resolution, compatVideoCodecHEVC, compatContainerMP4, true)
}

// encodeLimits returns the ceilings a video encode to videoCodec must fit:
// the smallest LessThanEqual VideoBitrate (bit/s), Height and Width set by the
// profile's Video codec profiles for that codec and by its HLS video
// transcoding profiles. Jellyfin's StreamBuilder encodes to these limits
// rather than rejecting the output, and clients such as Roku rely on it.
// Zero means no limit. Codec profiles scoped by container or by
// ApplyConditions are left to the output checks, which still fail closed.
func (p DeviceProfile) encodeLimits(videoCodec string) (videoBitrate int64, height, width int) {
	apply := func(conditions []ProfileCondition) {
		for _, condition := range conditions {
			if !strings.EqualFold(strings.TrimSpace(condition.Condition), "LessThanEqual") {
				continue
			}
			limit, ok := firstConditionNumber(condition.Value)
			if !ok || limit <= 0 {
				continue
			}
			switch normalizeConditionToken(condition.Property) {
			case "videobitrate":
				if videoBitrate == 0 || int64(limit) < videoBitrate {
					videoBitrate = int64(limit)
				}
			case fieldHeight:
				if height == 0 || limit < height {
					height = limit
				}
			case fieldWidth:
				if width == 0 || limit < width {
					width = limit
				}
			}
		}
	}
	for _, profile := range p.CodecProfiles {
		if strings.EqualFold(strings.TrimSpace(profile.Type), "Video") && strings.TrimSpace(profile.Codec) != "" &&
			matchesCSV(profile.Codec, videoCodec) && strings.TrimSpace(profile.Container) == "" && len(profile.ApplyConditions) == 0 {
			apply(profile.Conditions)
		}
	}
	for _, profile := range p.TranscodingProfiles {
		protocol := strings.ToLower(strings.TrimSpace(profile.Protocol))
		if matchesVideoType(profile.Type) && (protocol == "" || protocol == compatHLSPathSegment) && matchesCSV(profile.VideoCodec, videoCodec) {
			apply(profile.Conditions)
		}
	}
	return videoBitrate, height, width
}

// compatFitResolution lowers resolution, a TargetResolution value ("" keeps
// the source height), until the scaled frame fits maxHeight and maxWidth.
// Encoders scale to the height with width=-2, so the width follows the
// source aspect ratio rounded to even.
func compatFitResolution(resolution string, track models.VideoTrack, maxHeight, maxWidth int) string {
	height := track.Height
	if parsed, err := strconv.Atoi(strings.TrimSuffix(resolution, "p")); err == nil && parsed > 0 {
		height = parsed
	}
	if height <= 0 || track.Width <= 0 || track.Height <= 0 {
		return resolution
	}
	widthAt := func(height int) int {
		return playback.MaxScaledWidth(track.Width, track.Height, height)
	}
	fitted := height
	if maxHeight > 0 && fitted > maxHeight {
		fitted = maxHeight
	}
	if maxWidth > 0 {
		for fitted > 2 && widthAt(fitted) > maxWidth {
			fitted = min(fitted-2, maxWidth*track.Height/track.Width)
		}
	}
	fitted -= fitted % 2
	if fitted == height {
		return resolution
	}
	return strconv.Itoa(fitted) + "p"
}

// transcodeAudioAccepted reports whether a transcoding profile's AudioCodec
// list admits the AAC encode. Roku clients (jellyfin-roku, Moonfin for Roku)
// leave AAC out of their video transcoding profiles although every Roku
// decodes stereo AAC; JellyRock fixed the same bug by always listing it first.
// So a list without AAC still admits it when the profile declares AAC decode
// elsewhere, and the codec profiles then check the stereo AAC-LC output.
func (p DeviceProfile) transcodeAudioAccepted(list string) bool {
	return matchesCSV(list, compatTargetAudioCodec) || p.declaresAudioDecode(compatTargetAudioCodec)
}

// declaresAudioDecode reports whether the profile names codec among the
// audio it plays in a video: a video direct-play profile that lists it, or a
// VideoAudio codec profile for it.
func (p DeviceProfile) declaresAudioDecode(codec string) bool {
	for _, profile := range p.DirectPlayProfiles {
		if matchesVideoType(profile.Type) && strings.TrimSpace(profile.AudioCodec) != "" && matchesCSV(profile.AudioCodec, codec) {
			return true
		}
	}
	for _, profile := range p.CodecProfiles {
		if strings.EqualFold(strings.TrimSpace(profile.Type), "VideoAudio") && strings.TrimSpace(profile.Codec) != "" && matchesCSV(profile.Codec, codec) {
			return true
		}
	}
	return false
}

func (p DeviceProfile) supportsVideoTranscodingOutput(version catalog.FileVersion, channels, videoBitrateKbps int, resolution, videoCodec, container string, requireExplicitProfile bool) bool {
	channels, audioBitrateKbps := playback.ResolveAACOutputV3(channels, 0)
	output := version
	output.Container = container
	output.CodecVideo = videoCodec
	output.CodecAudio = compatTargetAudioCodec
	output.Bitrate = 0
	output.HDR = false
	sourceVideo := compatPrimaryVideoTrack(version)
	// Source codec levels, reference frames and HDR metadata do not describe
	// the encoded stream. An H.264 encode states its profile and estimates
	// a level ceiling. The encoder picks its reference frame count (see
	// encodeOutputConditionsMatch). An HEVC encode's profile, level and
	// reference frames stay unknown, so required rules on them fail closed and
	// an uncertain HEVC encode falls back to H.264. Full HDR encodes are
	// separately gated on tone-map availability.
	video := models.VideoTrack{
		Codec: videoCodec, BitDepth: 8, VideoRangeType: compatRangeSDR,
		Width: sourceVideo.Width, Height: sourceVideo.Height,
		AspectRatio: sourceVideo.AspectRatio, FrameRate: sourceVideo.FrameRate,
		Interlaced: sourceVideo.Interlaced,
	}
	if height, err := strconv.Atoi(strings.TrimSuffix(resolution, "p")); err == nil && height > 0 {
		video.Height = height
		video.Width = 0
		if sourceVideo.Width > 0 && sourceVideo.Height > 0 {
			// All encoder paths use scale width=-2 with the requested height.
			video.Width = int(math.Round(float64(sourceVideo.Width)*float64(height)/float64(sourceVideo.Height)/2)) * 2
		}
	}
	if videoCodec == compatTargetVideoCodec {
		video.Profile = playback.H264EncodeProfile
		encodeKbps := videoBitrateKbps
		if encodeKbps <= 0 {
			// An uncapped encode has no rate ceiling. Estimate it from the source.
			encodeKbps = compatSourceEncodeKbps(version, sourceVideo, compatTargetVideoCodec)
		}
		video.Level = h264EncodeLevelCeiling(sourceVideo, video, encodeKbps)
	}
	if videoBitrateKbps > 0 {
		video.Bitrate = videoBitrateKbps
		output.Bitrate = videoBitrateKbps + audioBitrateKbps
	}
	output.VideoTracks = []models.VideoTrack{video}
	output.AudioTracks = []models.AudioTrack{{Codec: compatTargetAudioCodec, Profile: compatTargetAudioProfile, Channels: channels, Bitrate: audioBitrateKbps}}
	audioIndex := len(output.VideoTracks)
	// Both encoded outputs use HLS. Apply codec profiles scoped to its
	// segment container, including Container=hls with SubContainer=mp4/ts.
	outputValues := encodeOutputConditionValues(output, &audioIndex)
	matchOutput := conditionsMatch
	if videoCodec == compatTargetVideoCodec {
		matchOutput = encodeOutputConditionsMatch
	}
	if !p.codecProfileCompatibilityWithMatcher(output, &audioIndex, outputValues, container, true, matchOutput).supportsDirectPlay() {
		return false
	}

	if len(p.TranscodingProfiles) == 0 && !requireExplicitProfile {
		return true
	}
	for _, profile := range p.TranscodingProfiles {
		if !matchesVideoType(profile.Type) {
			continue
		}
		protocol := strings.ToLower(strings.TrimSpace(profile.Protocol))
		if (requireExplicitProfile && protocol != compatHLSPathSegment) || (!requireExplicitProfile && protocol != "" && protocol != compatHLSPathSegment) {
			continue
		}
		if maxChannels, _ := strconv.Atoi(profile.MaxAudioChannels); maxChannels > 0 && channels > maxChannels {
			continue
		}
		if !matchOutput(profile.Conditions, outputValues) {
			continue
		}
		if (requireExplicitProfile && strings.TrimSpace(profile.VideoCodec) == "") || !matchesCSV(profile.VideoCodec, videoCodec) {
			continue
		}
		if !p.transcodeAudioAccepted(profile.AudioCodec) {
			continue
		}
		if (requireExplicitProfile && strings.TrimSpace(profile.Container) == "") || (profile.Container != "" && !matchesCSV(profile.Container, container) && (container != "ts" || !matchesCSV(profile.Container, "mpegts"))) {
			continue
		}
		return true
	}
	return false
}

// h264LevelAllowance is the lowest level (4.1) an encode is assumed to signal.
const h264LevelAllowance = 41

// h264EncodeLevelCeiling estimates the level an encode needs. A missing or
// implausible frame rate counts as 30 fps (playback.H264LevelFor), and an
// unknown rate leaves only the frame limits. Refusing either would take the
// transcode away from a file whose probe lacks the fact, so an unknown frame
// size keeps the 4.1 allowance too. Zero means no level holds the encode.
func h264EncodeLevelCeiling(source, output models.VideoTrack, kbps int) int {
	if output.Width <= 0 || output.Height <= 0 {
		return h264LevelAllowance
	}
	fps := playback.PlausibleFrameRate(parseCompatFrameRate(output.FrameRate))
	// Silo FFmpeg through silo7 rounds to a whole pixel, then up to even.
	// Two extra pixels can cost another column of macroblocks.
	width := output.Width
	if source.Height > 0 && source.Height != output.Height {
		width = playback.MaxScaledWidth(source.Width, source.Height, output.Height)
	}
	level := playback.H264LevelFor(width, output.Height, fps, kbps)
	// PlaybackInfo runs before the worker chooses an encoder. Keep the
	// existing 4.1 allowance because a backend can signal a higher level
	// than the frame needs. For example, QSV can choose 3.2 for 720p24.
	if level > 0 && level < h264LevelAllowance {
		return h264LevelAllowance
	}
	return level
}

// SupportsHLSRemuxForAudioStream reports whether the client accepts the
// source codecs in an HLS fragmented-MP4 stream. Codec-profile conditions are
// evaluated against the sample entry Silo will write, not against an unknown
// source-container tag.
func (p DeviceProfile) SupportsHLSRemuxForAudioStream(version catalog.FileVersion, audioStreamIndex *int) bool {
	return p.supportsHLSRemuxIn(version, audioStreamIndex, compatContainerMP4)
}

// supportsHLSRemuxIn reports whether the client accepts the source codecs in
// a video- and audio-copy HLS stream packaged as container.
func (p DeviceProfile) supportsHLSRemuxIn(version catalog.FileVersion, audioStreamIndex *int, container string) bool {
	if len(p.TranscodingProfiles) == 0 {
		return false
	}
	audioCodec := compatAudioCodec(version, audioStreamIndex)
	for _, profile := range p.TranscodingProfiles {
		if maxChannels, _ := strconv.Atoi(profile.MaxAudioChannels); compatAudioExceedsChannels(version, audioStreamIndex, maxChannels) {
			continue
		}
		if !conditionsMatch(profile.Conditions, buildConditionValues(version, audioStreamIndex)) {
			continue
		}
		if !matchesVideoType(profile.Type) {
			continue
		}
		if protocol := strings.ToLower(strings.TrimSpace(profile.Protocol)); protocol != "" && protocol != compatHLSPathSegment {
			continue
		}
		if !matchesCSV(profile.Container, container) ||
			!matchesCSV(profile.VideoCodec, version.CodecVideo) ||
			!matchesSourceAudioCSV(profile.AudioCodec, version, audioCodec) {
			continue
		}
		return p.hlsRemuxCodecProfileCompatibilityIn(version, audioStreamIndex, container).supportsDirectPlay()
	}
	return false
}

func (p DeviceProfile) supportsHLSRemuxWithAudioTranscodeForAudioStream(version catalog.FileVersion, audioStreamIndex *int, targetAudioChannels int) bool {
	return p.supportsHLSRemuxWithAudioTranscodeIn(version, audioStreamIndex, targetAudioChannels, compatContainerMP4)
}

// supportsHLSRemuxWithAudioTranscodeIn reports whether the client accepts a
// video copy with the AAC encode, packaged as container.
func (p DeviceProfile) supportsHLSRemuxWithAudioTranscodeIn(version catalog.FileVersion, audioStreamIndex *int, targetAudioChannels int, container string) bool {
	targetAudioChannels, audioBitrateKbps := playback.ResolveAACOutputV3(targetAudioChannels, 0)
	outputVersion := version
	outputAudio := compatAudioTrack(version, audioStreamIndex)
	outputAudio.Codec = compatTargetAudioCodec
	outputAudio.Profile = compatTargetAudioProfile
	outputAudio.Bitrate = audioBitrateKbps
	outputAudio.Channels = targetAudioChannels
	outputAudio.Default = true
	outputVersion.CodecAudio = compatTargetAudioCodec
	outputVersion.AudioTracks = []models.AudioTrack{outputAudio}
	outputAudioStreamIndex := len(outputVersion.VideoTracks)
	if len(p.TranscodingProfiles) == 0 {
		// Omitted profiles retain the permissive legacy audio-remux fallback,
		// while explicit profiles below must authorize the actual container.
		videoSupported := len(p.DirectPlayProfiles) == 0
		for _, profile := range p.DirectPlayProfiles {
			if matchesVideoType(profile.Type) && matchesCSV(profile.VideoCodec, version.CodecVideo) {
				videoSupported = true
				break
			}
		}
		if !videoSupported {
			return false
		}
		return p.hlsRemuxCodecProfileCompatibilityIn(outputVersion, &outputAudioStreamIndex, container).supportsDirectPlay()
	}
	for _, profile := range p.TranscodingProfiles {
		if maxChannels, _ := strconv.Atoi(profile.MaxAudioChannels); maxChannels > 0 && maxChannels < targetAudioChannels {
			continue
		}
		if !matchesVideoType(profile.Type) {
			continue
		}
		if protocol := strings.ToLower(strings.TrimSpace(profile.Protocol)); protocol != "" && protocol != compatHLSPathSegment {
			continue
		}
		if !matchesCSV(profile.Container, container) ||
			!matchesCSV(profile.VideoCodec, version.CodecVideo) ||
			!p.transcodeAudioAccepted(profile.AudioCodec) {
			continue
		}

		if conditionsMatch(profile.Conditions, buildConditionValues(outputVersion, &outputAudioStreamIndex)) && p.hlsRemuxCodecProfileCompatibilityIn(outputVersion, &outputAudioStreamIndex, container).supportsDirectPlay() {
			return true
		}
	}
	return false
}

// DefaultDeviceProfile is a permissive fallback when a client has not reported
// capabilities yet.
func DefaultDeviceProfile() DeviceProfile {
	return DeviceProfile{
		Name: "generic",
		DirectPlayProfiles: []DirectPlayProfile{
			{Type: "Video"},
		},
		TranscodingProfiles: []TranscodingProfile{
			{Type: "Video", Protocol: "hls", Container: "ts", VideoCodec: "h264", AudioCodec: "aac"},
		},
	}
}

// SupportsVideoCodecForDirectStream reports whether the client can accept the
// source video codec for a remux-style stream, regardless of whether the audio
// codec must be transcoded separately.
func (p DeviceProfile) SupportsVideoCodecForDirectStream(version catalog.FileVersion) bool {
	return p.SupportsVideoCodecForDirectStreamForAudioStream(version, nil)
}

func (p DeviceProfile) SupportsVideoCodecForDirectStreamForAudioStream(version catalog.FileVersion, audioStreamIndex *int) bool {
	// Progressive remux writes MP4 even when the original is Matroska.
	version.Container = compatContainerMP4
	if len(p.DirectPlayProfiles) == 0 {
		return !p.refusesDirectPlay() && p.codecProfileCompatibility(version, audioStreamIndex).VideoSupported
	}
	for _, profile := range p.DirectPlayProfiles {
		if !matchesVideoType(profile.Type) {
			continue
		}
		if matchesCSV(profile.VideoCodec, version.CodecVideo) {
			return p.codecProfileCompatibility(version, audioStreamIndex).VideoSupported
		}
	}
	return false
}

// SupportsAudioCodecForDirectStream reports whether the client can accept the
// source audio codec in a progressive MP4 remux stream.
func (p DeviceProfile) SupportsAudioCodecForDirectStream(version catalog.FileVersion) bool {
	return p.SupportsAudioCodecForDirectStreamForAudioStream(version, nil)
}

func (p DeviceProfile) SupportsAudioCodecForDirectStreamForAudioStream(version catalog.FileVersion, audioStreamIndex *int) bool {
	version.Container = compatContainerMP4
	if len(p.DirectPlayProfiles) == 0 {
		return !p.refusesDirectPlay() && p.codecProfileCompatibility(version, audioStreamIndex).AudioSupported
	}
	audioCodec := compatAudioCodec(version, audioStreamIndex)
	for _, profile := range p.DirectPlayProfiles {
		if !matchesVideoType(profile.Type) {
			continue
		}
		if matchesSourceAudioCSV(profile.AudioCodec, version, audioCodec) {
			return p.codecProfileCompatibility(version, audioStreamIndex).AudioSupported
		}
	}
	return false
}

// decodeDeviceProfile extracts a device profile from either a wrapped
// Jellyfin request body or a direct DeviceProfile payload.
func decodeDeviceProfile(r io.Reader) (DeviceProfile, error) {
	body, err := readDeviceProfileRequest(r)
	if err != nil {
		return DeviceProfile{}, err
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		return DeviceProfile{}, nil
	}

	var wrapper struct {
		DeviceProfile json.RawMessage `json:"DeviceProfile"`
	}
	if err := json.Unmarshal(body, &wrapper); err == nil && len(wrapper.DeviceProfile) > 0 {
		var profile DeviceProfile
		if err := json.Unmarshal(wrapper.DeviceProfile, &profile); err != nil {
			return DeviceProfile{}, err
		}
		return profile, nil
	}

	var profile DeviceProfile
	if err := json.Unmarshal(body, &profile); err != nil {
		return DeviceProfile{}, err
	}
	return profile, nil
}

func matchesVideoType(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "*", "video":
		return true
	default:
		return false
	}
}

func matchesCSV(raw, want string) bool {
	if strings.TrimSpace(raw) == "" || raw == "*" {
		return true
	}
	want = normalizeCompatToken(want)
	for part := range strings.SplitSeq(raw, ",") {
		if normalizeCompatToken(part) == want {
			return true
		}
	}
	return false
}

// matchesSourceAudioCSV matches a profile's AudioCodec list against the
// source audio codec. A video-only source has no audio for the list to
// reject, so it always matches, as in Jellyfin's StreamBuilder.
func matchesSourceAudioCSV(raw string, version catalog.FileVersion, audioCodec string) bool {
	return compatHasNoAudio(version) || matchesCSV(raw, audioCodec)
}

func normalizeCompatToken(raw string) string {
	token := strings.ToLower(strings.TrimSpace(raw))
	switch token {
	case "ts":
		return "mpegts"
	case "x-matroska":
		return "mkv"
	case "h265":
		return "hevc"
	default:
		return token
	}
}
