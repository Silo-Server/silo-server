package jellycompat

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/mediaprobe"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
)

const codecProfileTargetVideo = "video"

// conditionPropertyVideoRangeType is the normalized VideoRangeType profile
// condition property and its key in conditionValues.
const conditionPropertyVideoRangeType = "videorangetype"

// Dolby Vision 7 range types; the others are with the stream constants.
const (
	compatRangeDOVIWithEL        = "DOVIWithEL"
	compatRangeDOVIWithELHDRPlus = "DOVIWithELHDR10Plus"
)

type codecProfileCompatibility struct {
	VideoSupported bool
	AudioSupported bool
}

func (c codecProfileCompatibility) supportsDirectPlay() bool {
	return c.VideoSupported && c.AudioSupported
}

type conditionValue struct {
	text   string
	number int
	hasNum bool
}

type conditionValues map[string]conditionValue

func (c *ProfileCondition) UnmarshalJSON(data []byte) error {
	var raw struct {
		Condition  string `json:"Condition"`
		Property   string `json:"Property"`
		Value      any    `json:"Value"`
		IsRequired *bool  `json:"IsRequired"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	value, err := stringifyConditionValue(raw.Value)
	if err != nil {
		return err
	}
	c.Condition = raw.Condition
	c.Property = raw.Property
	c.Value = value
	// Jellyfin's C# ProfileCondition defaults IsRequired to true in its
	// parameterless constructor, and its deserializer only overwrites
	// properties actually present in the payload. An omitted key therefore
	// means "required", not the Go zero value.
	c.IsRequired = raw.IsRequired == nil || *raw.IsRequired
	return nil
}

func stringifyConditionValue(value any) (string, error) {
	switch v := value.(type) {
	case nil:
		return "", nil
	case string:
		return v, nil
	case float64:
		if v == float64(int64(v)) {
			return strconv.FormatInt(int64(v), 10), nil
		}
		return strconv.FormatFloat(v, 'f', -1, 64), nil
	case bool:
		return strconv.FormatBool(v), nil
	default:
		data, err := json.Marshal(v)
		if err != nil {
			return "", fmt.Errorf("marshal profile condition value: %w", err)
		}
		return string(data), nil
	}
}

func (p DeviceProfile) codecProfileCompatibility(version catalog.FileVersion, audioStreamIndex *int) codecProfileCompatibility {
	return p.codecProfileCompatibilityWithValues(
		version,
		audioStreamIndex,
		buildConditionValues(version, audioStreamIndex),
		version.Container,
		false,
	)
}

// hlsRemuxCodecProfileCompatibilityIn evaluates codec profiles for a video
// copy into container. Only fMP4 writes a sample entry Silo chooses, so the
// promised VideoCodecTag is set for mp4 alone.
func (p DeviceProfile) hlsRemuxCodecProfileCompatibilityIn(version catalog.FileVersion, audioStreamIndex *int, container string) codecProfileCompatibility {
	values := buildConditionValues(version, audioStreamIndex)
	// Derive the promised sample entry from the same value the serve paths use
	// (PrimaryDVProfile, the probed integer field) — not from
	// compatDolbyVisionProfile's descriptive-string fallback — so negotiation
	// can never promise a dvh1 tag the muxer will not write.
	tag := p.hlsRemuxSampleEntry
	if tag == "" {
		tag = playback.VideoSampleEntryForDVCopy(compatPrimaryVideoTrack(version).DVProfile)
	}
	if tag != "" && container == compatContainerMP4 {
		values["videocodectag"] = conditionValue{text: tag}
	}
	return p.codecProfileCompatibilityWithMatcher(version, audioStreamIndex, values, container, true,
		func(conditions []ProfileCondition, values conditionValues) bool {
			return hlsRemuxConditionsMatch(conditions, values, version)
		})
}

func hlsRemuxConditionsMatch(conditions []ProfileCondition, values conditionValues, version catalog.FileVersion) bool {
	for _, condition := range conditions {
		if conditionMatches(condition, values) ||
			hlsRemuxDV8HDR10BaseLayerConditionMatches(condition, version) ||
			hlsRemuxHDR10PlusConditionMatches(condition, values) {
			continue
		}
		return false
	}
	return true
}

// hdr10PlusFallbackRangeType returns the range type an HDR10+ video reports
// without its dynamic metadata: HDR10Plus is HDR10, DOVIWithHDR10Plus is
// DOVIWithHDR10 and DOVIWithELHDR10Plus is DOVIWithEL. Before the scanner
// detected HDR10+ these files reported that range type, so a condition it
// satisfies keeps the routes such clients already had.
func hdr10PlusFallbackRangeType(rangeType string) (string, bool) {
	switch {
	case strings.EqualFold(rangeType, compatRangeHDR10Plus):
		return compatRangeHDR10, true
	case strings.EqualFold(rangeType, compatRangeDOVIWithHDRPlus):
		return compatRangeDOVIWithHDR, true
	case strings.EqualFold(rangeType, compatRangeDOVIWithELHDRPlus):
		return compatRangeDOVIWithEL, true
	default:
		return "", false
	}
}

// hlsRemuxHDR10PlusConditionMatches mirrors Jellyfin's CanStreamCopyVideo,
// which copies an HDR10+ stream, dynamic metadata included, whenever the
// request accepts HDR10. Jellyfin derives the accepted range types from
// NotEquals exclusion lists as well, so unlike direct play this rule also
// widens negative conditions: a client that excludes HDR10Plus but not HDR10
// (Jellyfin Android TV on an HDR10-only display) gets a copy rather than a
// full encode or no route at all. The Dolby Vision variants keep the copy
// they had before HDR10+ was detected.
func hlsRemuxHDR10PlusConditionMatches(condition ProfileCondition, values conditionValues) bool {
	if normalizeConditionToken(condition.Property) != conditionPropertyVideoRangeType {
		return false
	}
	fallback, ok := hdr10PlusFallbackRangeType(values[conditionPropertyVideoRangeType].text)
	if !ok {
		return false
	}
	return conditionMatches(condition, conditionValues{conditionPropertyVideoRangeType: {text: fallback}})
}

// hlsRemuxDV8HDR10BaseLayerConditionMatches recognizes the precise device
// declaration used by Jellyfin clients that can decode a DV8.1 HDR10-base
// stream in an HLS fMP4 remux. It deliberately never treats the source as
// HDR10: the client must name both DOVI and HDR10 in one positive range
// condition, and every negative or unrelated condition remains exact.
func hlsRemuxDV8HDR10BaseLayerConditionMatches(condition ProfileCondition, version catalog.FileVersion) bool {
	if !isPositiveVideoRangeCondition(condition) || !hlsRemuxDV8HDR10BaseLayerEligible(version) {
		return false
	}
	return stringInConditionSet("DOVI", condition.Value) && stringInConditionSet("HDR10", condition.Value)
}

func isPositiveVideoRangeCondition(condition ProfileCondition) bool {
	if normalizeConditionToken(condition.Property) != conditionPropertyVideoRangeType {
		return false
	}
	switch normalizeConditionToken(condition.Condition) {
	case "equals", "equalsany", "incollection":
		return true
	default:
		return false
	}
}

func hlsRemuxDV8HDR10BaseLayerEligible(version catalog.FileVersion) bool {
	video := compatPrimaryVideoTrack(version)
	codec := strings.ToLower(strings.TrimSpace(video.Codec))
	if codec == "" {
		codec = strings.ToLower(strings.TrimSpace(version.CodecVideo))
	}
	if codec != compatVideoCodecHEVC && codec != compatVideoCodecH265 ||
		video.DVProfile != 8 || video.DVBLCompatID != 1 ||
		!video.DVConfigPresent || !video.DVBLCompatIDPresent || !video.DVBLPresent ||
		video.DVELPresent || !dv8HDR10BaseRangeType(compatVideoRangeType(video, version.HDR)) {
		return false
	}

	// Match native planning: legacy tracks with no EL field are single-layer
	// only when no EL is present; an explicit unknown, MEL, or FEL fails closed.
	switch strings.ToLower(strings.TrimSpace(video.DVEnhancementLayer)) {
	case "", compatClientNone:
		return true
	default:
		return false
	}
}

func (p DeviceProfile) codecProfileCompatibilityWithValues(
	version catalog.FileVersion,
	audioStreamIndex *int,
	values conditionValues,
	container string,
	useSubContainer bool,
) codecProfileCompatibility {
	return p.codecProfileCompatibilityWithMatcher(version, audioStreamIndex, values, container, useSubContainer, conditionsMatch)
}

func (p DeviceProfile) codecProfileCompatibilityWithMatcher(
	version catalog.FileVersion,
	audioStreamIndex *int,
	values conditionValues,
	container string,
	useSubContainer bool,
	matchConditions func([]ProfileCondition, conditionValues) bool,
) codecProfileCompatibility {
	compat := codecProfileCompatibility{VideoSupported: true, AudioSupported: true}
	for _, profile := range p.ContainerProfiles {
		if matchesVideoType(profile.Type) && matchesCSV(profile.Container, container) && !matchConditions(profile.Conditions, values) {
			compat.VideoSupported = false
			compat.AudioSupported = false
		}
	}
	if len(p.CodecProfiles) == 0 {
		return compat
	}

	for _, profile := range p.CodecProfiles {
		target := codecProfileTarget(profile)
		if target == "" || !codecProfileApplies(profile, version, audioStreamIndex, container, useSubContainer) {
			continue
		}
		if !conditionsMatch(profile.ApplyConditions, values) {
			continue
		}
		conditionsMatchProfile := conditionsMatch
		if target == codecProfileTargetVideo {
			conditionsMatchProfile = matchConditions
		}
		if conditionsMatchProfile(profile.Conditions, values) {
			continue
		}

		if target == "audio" || conditionsOnlyTargetAudio(profile.Conditions) {
			compat.AudioSupported = false
		} else {
			compat.VideoSupported = false
		}
	}
	return compat
}

func codecProfileTarget(profile CodecProfile) string {
	typ := normalizeConditionToken(profile.Type)
	switch {
	case typ == "videoaudio" || typ == "audio":
		return "audio"
	case typ == "" || typ == "video":
		return "video"
	default:
		return ""
	}
}

func codecProfileApplies(
	profile CodecProfile,
	version catalog.FileVersion,
	audioStreamIndex *int,
	container string,
	useSubContainer bool,
) bool {
	profileContainers := profile.Container
	// Jellyfin's CodecProfile substitutes SubContainer only when Container is
	// exactly "hls" (ordinal, case-insensitive) — a multi-token list such as
	// "hls,dash" keeps the literal Container list.
	if useSubContainer && strings.EqualFold(strings.TrimSpace(profile.Container), "hls") {
		profileContainers = profile.SubContainer
	}
	if !matchesCodecProfileContainer(profileContainers, container) {
		return false
	}
	// Jellyfin evaluates audio codec profiles only against an audio stream.
	if codecProfileTarget(profile) == "audio" && compatHasNoAudio(version) {
		return false
	}
	if strings.TrimSpace(profile.Codec) == "" {
		return true
	}
	switch codecProfileTarget(profile) {
	case "audio":
		return matchesCSV(profile.Codec, compatAudioCodec(version, audioStreamIndex))
	case "video":
		return matchesCSV(profile.Codec, version.CodecVideo)
	default:
		return false
	}
}

// matchesCodecProfileContainer mirrors Jellyfin's ContainerHelper semantics:
// a leading '-' makes the comma-separated list an exclusion list, while an
// empty list applies to every container.
func matchesCodecProfileContainer(profileContainers, inputContainers string) bool {
	profileContainers = strings.TrimSpace(profileContainers)
	negative := strings.HasPrefix(profileContainers, "-")
	if negative {
		profileContainers = strings.TrimSpace(strings.TrimPrefix(profileContainers, "-"))
	}
	if profileContainers == "" {
		return true
	}

	matched := false
	for input := range strings.SplitSeq(inputContainers, ",") {
		for profile := range strings.SplitSeq(profileContainers, ",") {
			input = strings.TrimSpace(input)
			profile = strings.TrimSpace(profile)
			if input != "" && profile != "" && strings.EqualFold(input, profile) {
				matched = true
				break
			}
		}
		if matched {
			break
		}
	}
	if negative {
		return !matched
	}
	return matched
}

func conditionsOnlyTargetAudio(conditions []ProfileCondition) bool {
	if len(conditions) == 0 {
		return false
	}
	for _, condition := range conditions {
		if normalizeConditionToken(condition.Property) != "audiochannels" {
			return false
		}
	}
	return true
}

// encodeOutputConditionValues are the condition values of a planned encode.
// Unlike a scanned file's, an encode's unknown reference-frame count gets no
// FFmpeg 7 stand-in (see buildConditionValues): the encoder chooses it.
func encodeOutputConditionValues(output catalog.FileVersion, audioStreamIndex *int) conditionValues {
	values := buildConditionValues(output, audioStreamIndex)
	if compatPrimaryVideoTrack(output).ReferenceFrames <= 0 {
		delete(values, conditionPropertyRefFrames)
	}
	return values
}

// Normalized condition properties of the facts an encoder chooses.
const (
	conditionPropertyRefFrames    = "refframes"
	conditionPropertyVideoProfile = "videoprofile"
	conditionPropertyVideoLevel   = "videolevel"
)

// encodeOutputConditionsMatch matches conditions against a planned H.264
// encode. Its reference frames are the encoder's choice and Silo does not yet
// pass a client's limit to the encoder, so, as Jellyfin's StreamBuilder treats
// a RefFrames rule (ApplyTranscodingConditions), the rule is an encode target
// rather than a refusal. An optional rule on the stated profile or level
// is an encode target too. A required level rule can only test an upper
// limit because the encoder picks its own level.
func encodeOutputConditionsMatch(conditions []ProfileCondition, values conditionValues) bool {
	for _, condition := range conditions {
		property := normalizeConditionToken(condition.Property)
		if _, known := values[property]; !known && property == conditionPropertyRefFrames {
			continue
		}
		if !condition.IsRequired && (property == conditionPropertyVideoProfile || property == conditionPropertyVideoLevel) {
			continue
		}
		if property == conditionPropertyVideoLevel {
			switch normalizeConditionToken(condition.Condition) {
			case "lessthanequal", "lessthanorequal", "lowerthanequal", "lowerthanorequal", "lessthan", "lowerthan":
				// Check the ceiling against the client's upper bound below.
			default:
				return false
			}
		}
		if !conditionMatches(condition, values) {
			return false
		}
	}
	return true
}

func conditionsMatch(conditions []ProfileCondition, values conditionValues) bool {
	for _, condition := range conditions {
		if !conditionMatches(condition, values) {
			return false
		}
	}
	return true
}

func conditionMatches(condition ProfileCondition, values conditionValues) bool {
	actual, ok := values[normalizeConditionToken(condition.Property)]
	if !ok {
		return !condition.IsRequired
	}
	if hdr10PlusMatchesPositiveHDR10Condition(condition, actual) {
		return true
	}
	if hdr10PlusExcludedWithHDR10(condition, actual) {
		return false
	}

	switch normalizeConditionToken(condition.Condition) {
	case "equals":
		return stringInConditionSet(actual.text, condition.Value)
	case "equalsany", "incollection":
		return stringInConditionSet(actual.text, condition.Value)
	case "notequals":
		return !stringInConditionSet(actual.text, condition.Value)
	case "notequalsany", "notincollection":
		return !stringInConditionSet(actual.text, condition.Value)
	case "lessthanequal", "lessthanorequal", "lowerthanequal", "lowerthanorequal":
		want, ok := firstConditionNumber(condition.Value)
		return ok && actual.hasNum && actual.number <= want
	case "greaterthanequal", "greaterthanorequal":
		want, ok := firstConditionNumber(condition.Value)
		return ok && actual.hasNum && actual.number >= want
	case "lessthan", "lowerthan":
		want, ok := firstConditionNumber(condition.Value)
		return ok && actual.hasNum && actual.number < want
	case "greaterthan":
		want, ok := firstConditionNumber(condition.Value)
		return ok && actual.hasNum && actual.number > want
	default:
		return false
	}
}

// dv8HDR10BaseRangeType reports a Dolby Vision 8.1 range type: an HDR10
// base layer, with or without HDR10+ metadata in it.
func dv8HDR10BaseRangeType(rangeType string) bool {
	return strings.EqualFold(rangeType, compatRangeDOVIWithHDR) || strings.EqualFold(rangeType, compatRangeDOVIWithHDRPlus)
}

// hdr10PlusMatchesPositiveHDR10Condition mirrors Jellyfin 10.11's
// ConditionProcessor, where HDR10 also satisfies a range condition for an
// HDR10+ video: HDR10+ only adds dynamic metadata to an HDR10 stream, and a
// display without HDR10+ support ignores it. The Dolby Vision variants fall
// back the same way so they keep the direct play they had before HDR10+ was
// detected. Silo widens only positive conditions (Equals, EqualsAny), so a
// client that excludes an HDR10+ range type with NotEquals keeps it excluded
// for direct play. Jellyfin reaches the same result for the pipe-separated
// exclusion lists clients send, which it cannot parse as a single range type.
func hdr10PlusMatchesPositiveHDR10Condition(condition ProfileCondition, actual conditionValue) bool {
	if !isPositiveVideoRangeCondition(condition) {
		return false
	}
	fallback, ok := hdr10PlusFallbackRangeType(actual.text)
	return ok && stringInConditionSet(fallback, condition.Value)
}

// hdr10PlusExcludedWithHDR10 reports a negative range condition that excludes
// an HDR10+ video's HDR10 form. A client that excludes HDR10 (an SDR display)
// but predates the HDR10+ range types excluded these files when they reported
// HDR10, and still does.
func hdr10PlusExcludedWithHDR10(condition ProfileCondition, actual conditionValue) bool {
	if normalizeConditionToken(condition.Property) != conditionPropertyVideoRangeType {
		return false
	}
	switch normalizeConditionToken(condition.Condition) {
	case "notequals", "notequalsany", "notincollection":
	default:
		return false
	}
	fallback, ok := hdr10PlusFallbackRangeType(actual.text)
	return ok && stringInConditionSet(fallback, condition.Value)
}

func buildConditionValues(version catalog.FileVersion, audioStreamIndex *int) conditionValues {
	video := compatPrimaryVideoTrack(version)
	audio := compatAudioTrack(version, audioStreamIndex)

	values := conditionValues{
		conditionPropertyVideoRangeType: {text: compatVideoRangeType(video, version.HDR)},
		"isinterlaced":                  {text: strconv.FormatBool(video.Interlaced)},
	}

	// Everything below is only inserted when Silo actually knows the value,
	// except a scanned file's reference frames (see below). An absent key
	// falls through to conditionMatches' IsRequired handling, mirroring how
	// Jellyfin's ConditionProcessor treats a null value.
	if strings.TrimSpace(video.Profile) != "" {
		values["videoprofile"] = conditionValue{text: video.Profile}
	}
	if level := intConditionValue(video.Level); level.hasNum {
		values["videolevel"] = level
	}
	if refFrames := intConditionValue(video.ReferenceFrames); refFrames.hasNum {
		values["refframes"] = refFrames
	} else {
		// FFmpeg 8.1 reports a stream's reference frames only while reading
		// frames, so no scanned file carries a count (see mediaprobe.Stream).
		// Under FFmpeg 7, ffprobe reported the decoder default of 1 for every
		// file, Jellyfin recorded that 1, and clients tuned their rules to it:
		// Moonfin requires RefFrames <= 4 from 1900 pixels wide. A planned
		// encode does not get this stand-in (see encodeOutputConditionValues).
		// Failing such a rule here would force an encode of every HD H.264
		// file those clients direct play on Jellyfin, so evaluate it against
		// the same 1. Reading max_num_ref_frames from the SPS at scan time
		// would replace this with the real count.
		values["refframes"] = intConditionValue(1)
	}
	if width := intConditionValue(video.Width); width.hasNum {
		values["width"] = width
	}
	if height := intConditionValue(video.Height); height.hasNum {
		values["height"] = height
	}
	if bitDepth := intConditionValue(video.BitDepth); bitDepth.hasNum {
		values["videobitdepth"] = bitDepth
	}
	if channels := intConditionValue(audio.Channels); channels.hasNum {
		values["audiochannels"] = channels
	}
	if strings.TrimSpace(video.Codec) != "" {
		values["isavc"] = conditionValue{text: strconv.FormatBool(strings.EqualFold(video.Codec, "h264"))}
	}
	if anamorphic, known := compatIsAnamorphic(video); known {
		values["isanamorphic"] = conditionValue{text: strconv.FormatBool(anamorphic)}
	}
	if frameRate := parseCompatFrameRate(video.FrameRate); frameRate > 0 {
		rounded := int(math.Round(frameRate))
		values["videoframerate"] = conditionValue{text: strconv.Itoa(rounded), number: rounded, hasNum: true}
	}
	// Track and file bitrates are kbps; profile conditions are bits per second.
	videoBitrate := video.Bitrate * 1000
	if videoBitrate == 0 && version.Bitrate > 0 {
		videoBitrate = version.Bitrate * 1000
	}
	if videoBitrate > 0 {
		values["videobitrate"] = intConditionValue(videoBitrate)
	}
	if audio.Bitrate > 0 {
		values["audiobitrate"] = intConditionValue(audio.Bitrate * 1000)
	}
	if audio.SampleRate > 0 {
		values["audiosamplerate"] = intConditionValue(audio.SampleRate)
	}
	if strings.TrimSpace(audio.Profile) != "" {
		values["audioprofile"] = conditionValue{text: audio.Profile}
	}
	return values
}

// compatIsAnamorphic reports whether a video track's display aspect ratio
// disagrees with its storage aspect ratio, and whether that determination
// could be made at all. Jellyfin treats an unknown value as "no answer"
// rather than false, so callers must respect the second return value.
func compatIsAnamorphic(track models.VideoTrack) (anamorphic, known bool) {
	displayRatio, ok := parseCompatAspectRatio(track.AspectRatio)
	if !ok || track.Width <= 0 || track.Height <= 0 {
		return false, false
	}
	storageRatio := float64(track.Width) / float64(track.Height)
	// The tolerance absorbs rounding in reported DARs, e.g. 1920x816
	// reported as "40:17".
	const tolerance = 0.02
	return math.Abs(displayRatio-storageRatio)/storageRatio > tolerance, true
}

// parseCompatAspectRatio parses an ffprobe display aspect ratio ("16:9").
// A bare decimal ratio is accepted too; anything else is unknown.
func parseCompatAspectRatio(raw string) (float64, bool) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return 0, false
	}
	if numerator, denominator, found := strings.Cut(value, ":"); found {
		width, widthErr := strconv.ParseFloat(strings.TrimSpace(numerator), 64)
		height, heightErr := strconv.ParseFloat(strings.TrimSpace(denominator), 64)
		if widthErr != nil || heightErr != nil || width <= 0 || height <= 0 {
			return 0, false
		}
		return width / height, true
	}
	ratio, err := strconv.ParseFloat(value, 64)
	if err != nil || ratio <= 0 {
		return 0, false
	}
	return ratio, true
}

func intConditionValue(value int) conditionValue {
	return conditionValue{text: strconv.Itoa(value), number: value, hasNum: value > 0}
}

func compatPrimaryVideoTrack(version catalog.FileVersion) models.VideoTrack {
	if len(version.VideoTracks) > 0 {
		return version.VideoTracks[0]
	}
	return models.VideoTrack{Codec: version.CodecVideo}
}

func compatAudioTrack(version catalog.FileVersion, streamIndex *int) models.AudioTrack {
	if streamIndex != nil {
		audioIndex := *streamIndex - len(version.VideoTracks)
		if audioIndex >= 0 && audioIndex < len(version.AudioTracks) {
			return version.AudioTracks[audioIndex]
		}
	}
	if len(version.AudioTracks) > 0 {
		return version.AudioTracks[playback.SelectAudioTrack(version.AudioTracks, "", nil)]
	}
	return models.AudioTrack{Codec: version.CodecAudio}
}

// compatHasNoAudio reports a video-only source, using the same test as the
// native planner. A track the probe could not name is still audio and keeps
// the strict checks.
func compatHasNoAudio(version catalog.FileVersion) bool {
	return len(version.AudioTracks) == 0 && strings.TrimSpace(version.CodecAudio) == ""
}

// compatAudioExceedsChannels reports whether a channel ceiling rejects the
// selected audio track: it has more channels than maxChannels, or an unknown
// count. A ceiling of zero or less is no ceiling, and a video-only source has
// no channels to exceed.
func compatAudioExceedsChannels(version catalog.FileVersion, streamIndex *int, maxChannels int) bool {
	if maxChannels <= 0 || compatHasNoAudio(version) {
		return false
	}
	channels := compatAudioTrack(version, streamIndex).Channels
	return channels <= 0 || channels > maxChannels
}

func compatAudioCodec(version catalog.FileVersion, streamIndex *int) string {
	if track := compatAudioTrack(version, streamIndex); track.Codec != "" {
		return track.Codec
	}
	return version.CodecAudio
}

func compatVideoRange(track models.VideoTrack, versionHDR bool) string {
	rangeType := compatVideoRangeType(track, versionHDR)
	switch rangeType {
	case compatRangeSDR, compatRangeDOVIWithSDR:
		// Jellyfin reports a Dolby Vision stream with an SDR base layer as
		// SDR: a client without Dolby Vision shows that base layer.
		return compatRangeSDR
	case compatRangeUnknown:
		return compatRangeUnknown
	default:
		return "HDR"
	}
}

func compatVideoRangeType(track models.VideoTrack, versionHDR bool) string {
	if value := strings.TrimSpace(track.VideoRangeType); value != "" {
		// Scans before profile 10 was mapped stored every profile 10 stream as
		// DOVI. The stored compatibility id still names its base layer, so a
		// 10.1, 10.2 or 10.4 file gets its real range type without a rescan.
		if strings.EqualFold(value, compatRangeDOVI) && compatDolbyVisionProfile(track) == 10 {
			return mediaprobe.Profile10RangeType(track.DVBLCompatID, track.HDR10Plus)
		}
		return value
	}
	if profile := compatDolbyVisionProfile(track); profile > 0 {
		switch profile {
		case 5:
			return "DOVI"
		case 7:
			if track.HDR10Plus {
				return "DOVIWithELHDR10Plus"
			}
			return "DOVIWithEL"
		case 8:
			if track.HDR10Plus {
				return "DOVIWithHDR10Plus"
			}
			switch track.DVBLCompatID {
			case 1:
				return "DOVIWithHDR10"
			case 2:
				return "DOVIWithSDR"
			case 4:
				return "DOVIWithHLG"
			default:
				if compatIsHLG(track.ColorTransfer) {
					return "DOVIWithHLG"
				}
				if compatIsHDR(track.ColorTransfer) || versionHDR || strings.EqualFold(track.VideoRange, "HDR") {
					return "DOVIWithHDR10"
				}
				return "DOVIWithSDR"
			}
		case 10:
			return mediaprobe.Profile10RangeType(track.DVBLCompatID, track.HDR10Plus)
		default:
			return "DOVI"
		}
	}
	if track.HDR10Plus {
		return "HDR10Plus"
	}
	if compatIsHLG(track.ColorTransfer) {
		return "HLG"
	}
	if compatIsHDR(track.ColorTransfer) || versionHDR || strings.EqualFold(track.VideoRange, "HDR") {
		return "HDR10"
	}
	return "SDR"
}

func compatDolbyVisionProfile(track models.VideoTrack) int {
	if track.DVProfile > 0 {
		return track.DVProfile
	}
	raw := strings.ToLower(track.DolbyVision)
	for _, field := range strings.FieldsFunc(raw, func(r rune) bool {
		return r < '0' || r > '9'
	}) {
		if value, err := strconv.Atoi(field); err == nil && value > 0 {
			return value
		}
	}
	return 0
}

func compatIsHDR(colorTransfer string) bool {
	value := strings.ToLower(colorTransfer)
	return strings.Contains(value, "smpte2084") || strings.Contains(value, "arib-std-b67")
}

func compatIsHLG(colorTransfer string) bool {
	return strings.Contains(strings.ToLower(colorTransfer), "arib-std-b67")
}

func stringInConditionSet(actual, rawSet string) bool {
	actual = normalizeConditionToken(actual)
	for _, value := range splitConditionSet(rawSet) {
		if actual == normalizeConditionToken(value) {
			return true
		}
	}
	return false
}

func splitConditionSet(raw string) []string {
	return strings.FieldsFunc(raw, func(r rune) bool {
		return r == '|' || r == ','
	})
}

func firstConditionNumber(raw string) (int, bool) {
	for _, value := range splitConditionSet(raw) {
		number, err := strconv.Atoi(strings.TrimSpace(value))
		if err == nil {
			return number, true
		}
	}
	return 0, false
}

func normalizeConditionToken(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// declaresVideoRangeType reports whether a video codec profile for codec
// explicitly lists rangeType in a VideoRangeType Equals/EqualsAny condition.
// Jellyfin 12 gates its Dolby Vision HLS variant on this declaration rather
// than on permissive profiles that merely omit range conditions.
func (p DeviceProfile) declaresVideoRangeType(codec, rangeType string) bool {
	for _, codecProfile := range p.CodecProfiles {
		if codecProfile.Type != "" && !strings.EqualFold(codecProfile.Type, "Video") {
			continue
		}
		if !matchesCSV(codecProfile.Codec, codec) {
			continue
		}
		for _, condition := range codecProfile.Conditions {
			if !strings.EqualFold(condition.Property, "VideoRangeType") {
				continue
			}
			if !strings.EqualFold(condition.Condition, "Equals") && !strings.EqualFold(condition.Condition, "EqualsAny") {
				continue
			}
			for value := range strings.FieldsFuncSeq(condition.Value, func(r rune) bool { return r == '|' || r == ',' }) {
				if strings.EqualFold(strings.TrimSpace(value), rangeType) {
					return true
				}
			}
		}
	}
	return false
}

// compatDOVIVariantEligible reports whether a version's primary video gets the
// dvh1/dav1 HLS variant Jellyfin 12 advertises for Dolby Vision with no
// compatible base layer and a known level: HEVC profile 5 or AV1 profile 10.
// Other codecs have no dvh1/dav1 sample entry to advertise. AV1 10.1 and
// 10.4 keep the variant: Jellyfin signals them with SUPPLEMENTAL-CODECS on
// the av01 variant, which Silo cannot write because HDR AV1 gets no CODECS
// entry, and the variant is only offered to clients that list DOVI. 10.2,
// with an SDR base layer, gets no Dolby Vision signaling, as in Jellyfin.
func compatDOVIVariantEligible(version catalog.FileVersion) bool {
	video := compatPrimaryVideoTrack(version)
	if video.DVLevel <= 0 {
		return false
	}
	rangeType := compatVideoRangeType(video, version.HDR)
	switch strings.ToLower(strings.TrimSpace(video.Codec)) {
	case compatVideoCodecHEVC, compatVideoCodecH265:
		return video.DVProfile == 5 && rangeType == compatRangeDOVI
	case compatVideoCodecAV1:
		return video.DVProfile == 10 && rangeType != compatRangeDOVIWithSDR
	default:
		return false
	}
}
