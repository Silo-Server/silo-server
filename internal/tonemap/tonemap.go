// Package tonemap owns HDR-to-SDR source classification and FFmpeg execution
// capability probing shared by playback transcodes and other media workers.
package tonemap

import (
	"slices"
	"strings"

	"github.com/Silo-Server/silo-server/internal/models"
)

const (
	SoftwareFilterSilo             = "silo_tonemap"
	SoftwareFilterBT2390           = "tonemapx"
	SoftwareFilterHable            = "tonemap"
	HardwareFilterSiloOpenCL       = "silo_tonemap_opencl"
	HardwareFilterOpenCL           = "tonemap_opencl"
	HardwareFilterVAAPI            = "tonemap_vaapi"
	HardwareFilterLibplacebo       = "libplacebo"
	HardwareFilterSiloCUDA         = "silo_tonemap_cuda"
	HardwareFilterCUDA             = "tonemap_cuda"
	HardwareFilterSiloVideoToolbox = "silo_tonemap_vt"
	HardwareFilterVideoToolbox     = "scale_vt"

	BackendSoftware     = "software"
	BackendQSV          = "qsv"
	BackendVAAPI        = "vaapi"
	BackendNVENC        = "nvenc"
	BackendVideoToolbox = "videotoolbox"

	DynamicRangeHDRUnknown  = "hdr_unknown"
	DynamicRangeSDR         = "sdr"
	DynamicRangeDolbyVision = "dolby_vision"
	DynamicRangeHDR10Plus   = "hdr10_plus"
	DynamicRangeHLG         = "hlg"
	DynamicRangeHDR10       = "hdr10"
	ColorTransferHLG        = "arib-std-b67"
	ColorTransferPQ         = "smpte2084"

	colorBT709             = "bt709"
	colorBT2020            = "bt2020"
	colorBT2020NC          = "bt2020nc"
	colorUnknown           = "unknown"
	colorUnspecified       = "unspecified"
	defaultDRIRenderDevice = "/dev/dri/renderD128"
	ffmpegHideBannerArg    = "-hide_banner"
	ffmpegLogLevelArg      = "-loglevel"
	ffmpegErrorLogLevel    = "error"
	codecHEVC              = "hevc"
	pixelFormatNV12        = "nv12"
	pixelFormatP010LE      = "p010le"
)

// Mode identifies the class of executor used to convert an HDR source to SDR.
type Mode string

const (
	ModeHardware Mode = "hardware"
	ModeSoftware Mode = BackendSoftware
)

// Policy records which executor modes an administrator permits.
type Policy string

const (
	PolicyNone                 Policy = "none"
	PolicyHardwareOnly         Policy = "hardware_only"
	PolicySoftwareOnly         Policy = "software_only"
	PolicyHardwareThenSoftware Policy = "hardware_then_software"
)

// NewPolicy combines the independent hardware and software settings into a
// stable value that can be frozen in a playback or download recipe.
func NewPolicy(hardwareEnabled, softwareEnabled bool) Policy {
	switch {
	case hardwareEnabled && softwareEnabled:
		return PolicyHardwareThenSoftware
	case hardwareEnabled:
		return PolicyHardwareOnly
	case softwareEnabled:
		return PolicySoftwareOnly
	default:
		return PolicyNone
	}
}

// Allows reports whether the policy permits the requested executor mode.
func (p Policy) Allows(mode Mode) bool {
	switch p {
	case PolicyHardwareThenSoftware:
		return mode == ModeHardware || mode == ModeSoftware
	case PolicyHardwareOnly:
		return mode == ModeHardware
	case PolicySoftwareOnly:
		return mode == ModeSoftware
	default:
		return false
	}
}

// SurfaceDownloadPixelFormat is the only pixel format an hwdownload can write
// for a CUDA, VAAPI or QSV surface decoded at the given depth. hwdownload does
// not convert — it copies the surface out in the software format the frames
// context was created with — so naming any other format there makes the whole
// filter graph fail to configure. Callers that need something else append a
// second, separate format= conversion.
func SurfaceDownloadPixelFormat(sourceVideoBitDepth int) string {
	if sourceVideoBitDepth > 8 {
		return pixelFormatP010LE
	}
	return pixelFormatNV12
}

// NVENCSoftwareFallbackPixelFormat preserves the decoded source depth when
// CUDA frames must be downloaded for a software color conversion.
func NVENCSoftwareFallbackPixelFormat(sourceVideoBitDepth int) string {
	return SurfaceDownloadPixelFormat(sourceVideoBitDepth)
}

// SourceKind describes the transfer function and color primaries of the base
// signal that an executor must convert.
type SourceKind string

const (
	SourcePQ SourceKind = "pq"
	// SourcePQFullRange is a PQ BT.2020 signal whose stream is tagged full
	// (pc) range. A container can tag a stream full range while its bitstream
	// codes limited levels, so its graphs take the range from the decoded
	// frames instead of declaring one. Only executors whose filter reads that
	// range convert it; read as limited range, full-range shadows and
	// highlights come out stretched.
	SourcePQFullRange SourceKind = "pq_full_range"
	SourceHLG         SourceKind = DynamicRangeHLG
	SourceHLGBT709    SourceKind = "hlg_bt709"
	SourceSDRBT709    SourceKind = "sdr_bt709"
	SourceSDRBT2020   SourceKind = "sdr_bt2020"
	// SourceDolbyVision is a Dolby Vision base layer that is not a standard
	// signal on its own: Profile 5's IPTPQc2, or a compatibility id of 0. Only
	// an executor that applies the stream's RPU reshaping can convert it; read
	// as plain PQ it comes out green and magenta.
	SourceDolbyVision SourceKind = DynamicRangeDolbyVision
	// SourcePQWithRPU is a SourcePQ base whose graph also applies the Dolby
	// Vision Profile 8.1 RPU. Only GraphSource returns it, on the executor that
	// runs the graph. It is never probed, advertised or put in a recipe, where
	// the source stays SourcePQ and any executor can convert it.
	SourcePQWithRPU SourceKind = "pq_with_rpu"
)

// SourceMetadata contains the catalog facts used to resolve an HDR base signal
// without trusting a single dynamic-range label in isolation.
type SourceMetadata struct {
	DynamicRange        string
	DVProfile           int
	DVBLCompatID        int
	DVConfigPresent     bool
	DVBLCompatIDPresent bool
	DVBLPresent         bool
	DVRPUPresent        bool
	ColorRange          string
	// FrameColorRange is the range on the first decoded frame, as the
	// scanner recorded it: models.VideoTrack.FrameColorRange.
	FrameColorRange string
	ColorPrimaries  string
	ColorTransfer   string
	ColorSpace      string
}

// SourceResolution is the safe execution classification for one HDR source.
// A non-empty Kind with PreflightRequired is a candidate, not permission to
// execute: the selected node must validate decoded frames before publishing
// output. An empty Kind is a hard rejection.
type SourceResolution struct {
	Kind              SourceKind
	PreflightRequired bool
}

// SampledFrameSource classifies file's base signal for sampled frames
// (trickplay sheets and chapter, marker, and extra stills). A candidate that
// playback would confirm by decoding frames first is taken as it is, since
// sampled frames have always been best effort. A file the facts cannot
// classify, such as a legacy row without Dolby Vision presence flags, stays
// unclassified, except a Profile 5 one: its base is not a signal any chain
// without its RPU can show, so it takes the Dolby Vision signal and an
// RPU-applying executor.
func SampledFrameSource(file *models.MediaFile) SourceKind {
	if file == nil {
		return ""
	}
	source := ResolveSource(MetadataForFile(file)).Kind
	if source == "" && file.PrimaryDVProfile() == 5 {
		return SourceDolbyVision
	}
	return source
}

// MetadataForFile extracts tone-map classification facts from a media file's
// primary video track, retaining an HDR fallback for legacy catalog rows.
func MetadataForFile(file *models.MediaFile) SourceMetadata {
	if file == nil {
		return SourceMetadata{}
	}
	if len(file.VideoTracks) == 0 {
		if file.HDR {
			return SourceMetadata{DynamicRange: DynamicRangeHDRUnknown}
		}
		return SourceMetadata{DynamicRange: DynamicRangeSDR}
	}
	track := file.VideoTracks[0]
	dynamicRange := DynamicRangeForVideoTrack(track)
	if dynamicRange == "" && file.HDR {
		dynamicRange = DynamicRangeHDRUnknown
	}
	return SourceMetadata{
		DynamicRange:        dynamicRange,
		DVProfile:           track.DVProfile,
		DVBLCompatID:        track.DVBLCompatID,
		DVConfigPresent:     track.DVConfigPresent,
		DVBLCompatIDPresent: track.DVBLCompatIDPresent,
		DVBLPresent:         track.DVBLPresent,
		DVRPUPresent:        track.DVRPUPresent,
		ColorRange:          track.ColorRange,
		FrameColorRange:     track.FrameColorRange,
		ColorPrimaries:      track.ColorPrimaries,
		ColorTransfer:       track.ColorTransfer,
		ColorSpace:          track.ColorSpace,
	}
}

// NeedsToneMap preserves the broad chapter-thumbnail policy gate: thumbnails
// may attempt best-effort conversion for incomplete legacy HDR metadata, while
// full video transcodes require ResolveSource to return a safe base or a
// candidate that passes executor preflight.
func NeedsToneMap(file *models.MediaFile) bool {
	if file == nil {
		return false
	}
	if file.HDR {
		return true
	}
	for _, track := range file.VideoTracks {
		if strings.TrimSpace(track.DolbyVision) != "" {
			return true
		}
	}
	return false
}

// VideoRangeTypeIsHDR10Plus reports whether a stored video range type names
// HDR10+. The scanner spells it "HDR10Plus" (also inside DOVIWithHDR10Plus);
// "HDR10+" is accepted for values written by other tools.
func VideoRangeTypeIsHDR10Plus(rangeType string) bool {
	value := strings.ToLower(rangeType)
	return strings.Contains(value, "hdr10plus") || strings.Contains(value, "hdr10+")
}

// DynamicRangeForVideoTrack derives a normalized dynamic-range label from the
// scanner's Dolby Vision, HDR10+, transfer, and range metadata.
func DynamicRangeForVideoTrack(track models.VideoTrack) string {
	if track.DVProfile > 0 || strings.Contains(strings.ToLower(track.VideoRangeType), "dovi") || strings.Contains(strings.ToLower(track.DolbyVision), "dolby") {
		return DynamicRangeDolbyVision
	}
	if track.HDR10Plus || VideoRangeTypeIsHDR10Plus(track.VideoRangeType) {
		return DynamicRangeHDR10Plus
	}
	joined := strings.ToLower(strings.Join([]string{track.VideoRange, track.VideoRangeType, track.ColorTransfer}, " "))
	if strings.Contains(joined, DynamicRangeHLG) || strings.Contains(joined, ColorTransferHLG) {
		return DynamicRangeHLG
	}
	if strings.Contains(joined, "hdr") || strings.Contains(joined, ColorTransferPQ) || strings.Contains(joined, "pq") {
		return DynamicRangeHDR10
	}
	if strings.TrimSpace(joined) == "" {
		return ""
	}
	return DynamicRangeSDR
}

// ResolveSource determines the base signal an executor may use and whether the
// classification must be confirmed by decoding representative frames.
func ResolveSource(source SourceMetadata) SourceResolution {
	dynamicRange := strings.ToLower(strings.TrimSpace(source.DynamicRange))
	var candidate SourceKind
	preflight := false
	switch dynamicRange {
	case DynamicRangeHDR10, DynamicRangeHDR10Plus:
		candidate = SourcePQ
	case DynamicRangeHLG:
		// Cameras also record HLG with BT.709 primaries. Declaring those as
		// BT.2020 oversaturates the conversion, and their decoded frames fail
		// the source preflight. SourceHLGBT709 declares a BT.709 matrix too,
		// while its preflight also accepts BT.2020-matrix frames, so it needs
		// both tags. Any other mix keeps the BT.2020 kind, whose preflight
		// rejects it rather than decoding it with the wrong matrix.
		primaries := normalizeColorValue(source.ColorPrimaries)
		matrix := normalizeColorValue(source.ColorSpace)
		candidate = SourceHLG
		if colorIsBT709(primaries) && colorIsBT709(matrix) {
			candidate = SourceHLGBT709
		}
	case DynamicRangeDolbyVision:
		// Legacy rows omit the presence facts, so their default zero values
		// cannot establish a base layer.
		if !source.DVConfigPresent || !source.DVBLCompatIDPresent || !source.DVBLPresent {
			return SourceResolution{}
		}
		// Profile 5 and compatibility id 0 carry a Dolby-proprietary base
		// signal that only the RPU can map back to PQ, so they convert only
		// through an executor that applies it. Profile 5 always signals this.
		// On any other profile id 0 is nonstandard and says nothing about the
		// base: only a PQ-tagged one takes this path, because an untagged base
		// can be plain SDR that the RPU path renders blown out. Its decoded
		// frames must then prove both the tag and the RPU.
		if source.DVProfile == 5 || source.DVBLCompatID == 0 {
			if !source.DVRPUPresent {
				return SourceResolution{}
			}
			if source.DVProfile == 5 {
				return SourceResolution{Kind: SourceDolbyVision}
			}
			if !transferIsPQ(normalizeColorValue(source.ColorTransfer)) {
				return SourceResolution{}
			}
			return SourceResolution{Kind: SourceDolbyVision, PreflightRequired: true}
		}
		candidate = sourceKindForCompatibilityID(source.DVBLCompatID)
		if candidate == "" {
			candidate = sourceKindFromColorMetadata(source)
			preflight = candidate != ""
		} else if !standardProfileCompatibility(source.DVProfile, source.DVBLCompatID) {
			preflight = true
		}
	case DynamicRangeHDRUnknown:
		candidate = sourceKindFromColorMetadata(source)
		preflight = candidate != ""
	default:
		return SourceResolution{}
	}
	if candidate == "" {
		return SourceResolution{}
	}
	// The decoder takes the range from the bitstream before the container's
	// tag, and the graphs see the decoder's value, so an explicit range on the
	// first decoded frame overrides a stream tag that contradicts it. A track
	// whose frame was not read yet keeps its tag until the scanner or the
	// HDR10+ backfill reads it.
	frameRange := normalizeColorValue(source.FrameColorRange)
	if rangeIsFull(frameRange) || rangeIsLimited(frameRange) {
		source.ColorRange = frameRange
	}
	// Graphs for this kind trust the decoded frames' range, so the frames
	// must prove they carry one.
	if candidate == SourcePQ && rangeIsFull(normalizeColorValue(source.ColorRange)) {
		candidate = SourcePQFullRange
		preflight = true
	}
	complete, compatible := sourceMetadataCompatibility(candidate, source)
	if !compatible || !complete {
		preflight = true
	}
	return SourceResolution{Kind: candidate, PreflightRequired: preflight}
}

// sourceKindForCompatibilityID maps standardized Dolby Vision base-layer
// compatibility identifiers to their underlying transfer and primaries.
func sourceKindForCompatibilityID(id int) SourceKind {
	switch id {
	case 1, 6:
		return SourcePQ
	case 2:
		return SourceSDRBT709
	case 3:
		return SourceHLGBT709
	case 4:
		return SourceHLG
	case 5:
		return SourceSDRBT2020
	}
	return ""
}

// standardProfileCompatibility reports whether a Dolby Vision profile and
// compatibility identifier form a standardized pairing that needs no probe.
func standardProfileCompatibility(profile, compatibilityID int) bool {
	switch profile {
	case 4:
		return compatibilityID == 2
	case 7:
		return compatibilityID == 6
	case 8:
		return compatibilityID == 1 || compatibilityID == 2 || compatibilityID == 4
	case 9:
		return compatibilityID == 2
	case 10:
		return compatibilityID == 1 || compatibilityID == 2 || compatibilityID == 4
	case 0:
		return false
	default:
		// Retired profiles and legacy compatibility ids are accepted only
		// after source preflight, not from their catalog tags alone.
		return false
	}
}

// sourceKindFromColorMetadata infers a candidate base signal from explicit
// transfer and primaries metadata when Dolby Vision signaling is incomplete.
func sourceKindFromColorMetadata(source SourceMetadata) SourceKind {
	transfer := normalizeColorValue(source.ColorTransfer)
	primaries := normalizeColorValue(source.ColorPrimaries)
	switch {
	case transferIsPQ(transfer):
		return SourcePQ
	case transferIsHLG(transfer) && colorIsBT709(primaries):
		return SourceHLGBT709
	case transferIsHLG(transfer):
		return SourceHLG
	case transferIsSDR(transfer) && colorIsBT2020(primaries):
		return SourceSDRBT2020
	case transferIsSDR(transfer) && colorIsBT709(primaries):
		return SourceSDRBT709
	}
	return ""
}

// sourceMetadataCompatibility checks whether the available color fields agree
// with a candidate source kind and separately reports whether all fields exist.
func sourceMetadataCompatibility(kind SourceKind, source SourceMetadata) (complete, compatible bool) {
	values := []string{source.ColorRange, source.ColorPrimaries, source.ColorTransfer, source.ColorSpace}
	complete = true
	for _, value := range values {
		if normalizeColorValue(value) == "" || normalizeColorValue(value) == colorUnknown || normalizeColorValue(value) == colorUnspecified {
			complete = false
		}
	}
	rangeValue := normalizeColorValue(source.ColorRange)
	if rangeValue != "" && rangeValue != colorUnknown && rangeValue != colorUnspecified && !colorRangeMatchesKind(kind, rangeValue) {
		return complete, false
	}
	primaries := normalizeColorValue(source.ColorPrimaries)
	transfer := normalizeColorValue(source.ColorTransfer)
	matrix := normalizeColorValue(source.ColorSpace)
	return complete,
		colorValueMatchesPrimaries(kind, primaries) &&
			colorValueMatchesTransfer(kind, transfer) &&
			colorValueMatchesMatrix(kind, matrix)
}

// normalizeColorValue canonicalizes scanner color fields for comparison.
func normalizeColorValue(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

// colorValueMatchesPrimaries accepts missing metadata for preflight while
// rejecting explicit primaries that contradict the candidate source kind.
func colorValueMatchesPrimaries(kind SourceKind, value string) bool {
	if value == "" || value == colorUnknown || value == colorUnspecified {
		return true
	}
	if kind == SourceHLGBT709 || kind == SourceSDRBT709 {
		return colorIsBT709(value)
	}
	return colorIsBT2020(value)
}

// colorValueMatchesTransfer accepts missing metadata for preflight while
// rejecting an explicit transfer function that contradicts the source kind.
func colorValueMatchesTransfer(kind SourceKind, value string) bool {
	if value == "" || value == colorUnknown || value == colorUnspecified {
		return true
	}
	switch kind {
	case SourcePQ, SourcePQFullRange:
		return transferIsPQ(value)
	case SourceHLG, SourceHLGBT709:
		return transferIsHLG(value)
	case SourceSDRBT709, SourceSDRBT2020:
		return transferIsSDR(value)
	default:
		return false
	}
}

// colorValueMatchesMatrix accepts missing metadata for preflight while
// validating explicit BT.709 and BT.2020 matrix coefficients.
func colorValueMatchesMatrix(kind SourceKind, value string) bool {
	if value == "" || value == colorUnknown || value == colorUnspecified {
		return true
	}
	if kind == SourceSDRBT709 {
		return colorIsBT709(value)
	}
	if kind == SourceHLGBT709 {
		return colorIsBT709(value) || colorIsBT2020(value)
	}
	return colorIsBT2020(value)
}

// transferIsPQ recognizes FFmpeg's names for the SMPTE ST 2084 transfer.
func transferIsPQ(value string) bool {
	return strings.Contains(value, ColorTransferPQ) || value == "pq"
}

// transferIsHLG recognizes FFmpeg's names for the ARIB STD-B67 transfer.
func transferIsHLG(value string) bool {
	return strings.Contains(value, ColorTransferHLG) || value == DynamicRangeHLG
}

// transferIsSDR recognizes the SDR transfer functions accepted as Dolby
// Vision compatible base layers.
func transferIsSDR(value string) bool {
	return value == colorBT709 || value == "bt1886" || value == "bt470bg" || value == "gamma28"
}

// colorIsBT709 reports whether a normalized color field names BT.709.
func colorIsBT709(value string) bool {
	return strings.Contains(value, colorBT709)
}

// colorIsBT2020 reports whether a normalized color field names BT.2020.
func colorIsBT2020(value string) bool {
	return strings.Contains(value, colorBT2020)
}

// rangeIsLimited recognizes FFmpeg's names for limited-range video levels.
func rangeIsLimited(value string) bool {
	return value == "tv" || value == "mpeg" || value == "limited"
}

// rangeIsFull recognizes FFmpeg's names for full-range video levels.
func rangeIsFull(value string) bool {
	return value == "pc" || value == "jpeg" || value == "full"
}

// colorRangeMatchesKind accepts either explicit range for SourcePQFullRange,
// whose graphs read it from the frame, and requires limited range for every
// other kind.
func colorRangeMatchesKind(kind SourceKind, value string) bool {
	if kind == SourcePQFullRange {
		return rangeIsFull(value) || rangeIsLimited(value)
	}
	return rangeIsLimited(value)
}

// SourceTransfer returns the FFmpeg transfer characteristic for a source kind.
func SourceTransfer(kind SourceKind) string {
	if kind == SourceHLG || kind == SourceHLGBT709 {
		return ColorTransferHLG
	}
	if kind == SourceSDRBT709 || kind == SourceSDRBT2020 {
		return colorBT709
	}
	return ColorTransferPQ
}

// SourcePrimaries returns the FFmpeg color primaries for a source kind.
func SourcePrimaries(kind SourceKind) string {
	if kind == SourceHLGBT709 || kind == SourceSDRBT709 {
		return colorBT709
	}
	return colorBT2020
}

// SourceMatrix returns the FFmpeg matrix coefficients for a source kind.
func SourceMatrix(kind SourceKind) string {
	if kind == SourceHLGBT709 || kind == SourceSDRBT709 {
		return colorBT709
	}
	return colorBT2020NC
}

// IsSDRSource reports whether the Dolby Vision compatible base is already SDR
// and therefore needs gamut conversion but no luminance tone mapping.
func IsSDRSource(kind SourceKind) bool {
	return kind == SourceSDRBT709 || kind == SourceSDRBT2020
}

// SoftwareUploadFilter moves CPU-decoded frames onto a QSV or VAAPI device
// ahead of the hardware tone-map graph: 8-bit nv12 for SDR sources, 10-bit
// p010le for HDR ones. Playback and the source preflight share it so the
// preflight tests the upload playback actually runs.
func SoftwareUploadFilter(kind SourceKind) string {
	format := pixelFormatP010LE
	if IsSDRSource(kind) {
		format = pixelFormatNV12
	}
	return "format=" + format + ",hwupload,"
}

// AllSourceKinds returns every base signal supported by capability probes.
func AllSourceKinds() []SourceKind {
	return append(StandardSourceKinds(), SourcePQFullRange, SourceDolbyVision)
}

// StandardSourceKinds returns the base signals every executor class converts.
// SourcePQFullRange and SourceDolbyVision are left out: only some filters
// convert them, so their absence does not make every inventory incomplete.
func StandardSourceKinds() []SourceKind {
	return []SourceKind{SourcePQ, SourceHLG, SourceHLGBT709, SourceSDRBT709, SourceSDRBT2020}
}

// IsSoftwareFilter reports whether filter is a supported software tone-map
// filter.
func IsSoftwareFilter(filter string) bool {
	return filter == SoftwareFilterSilo || filter == SoftwareFilterBT2390 || filter == SoftwareFilterHable
}

// IsOpenCLFilter reports whether filter is an OpenCL GPU tone-map filter.
func IsOpenCLFilter(filter string) bool {
	return filter == HardwareFilterSiloOpenCL || filter == HardwareFilterOpenCL
}

// IsVulkanFilter reports whether filter is a Vulkan GPU tone-map filter.
func IsVulkanFilter(filter string) bool {
	return filter == HardwareFilterLibplacebo
}

// IsCUDAFilter reports whether filter is a CUDA GPU tone-map filter.
func IsCUDAFilter(filter string) bool {
	return filter == HardwareFilterSiloCUDA || filter == HardwareFilterCUDA
}

// IsVideoToolboxFilter reports whether filter is a VideoToolbox tone-map
// filter.
func IsVideoToolboxFilter(filter string) bool {
	return filter == HardwareFilterSiloVideoToolbox || filter == HardwareFilterVideoToolbox
}

// VideoToolboxOutputsHardwareNV12 reports whether a VideoToolbox tone-map
// filter emits hardware NV12 IOSurfaces directly (silo_tonemap_vt) instead of
// retaining the decoded bit depth for CPU download (scale_vt).
func VideoToolboxOutputsHardwareNV12(filter string) bool {
	return filter == HardwareFilterSiloVideoToolbox
}

// CUDASupportsSDR reports whether a CUDA tone-map filter converts SDR Dolby
// Vision base layers directly on CUDA without a CPU download roundtrip.
func CUDASupportsSDR(filter string) bool {
	return filter == HardwareFilterSiloCUDA
}

// FilterAppliesDolbyVision reports whether a probed tone-map filter can apply
// a Dolby Vision RPU, the only safe way to convert SourceDolbyVision. Silo
// FFmpeg's silo_tonemap* filters and Jellyfin FFmpeg's tonemapx,
// tonemap_opencl, and tonemap_cuda take apply_dovi, and libplacebo takes
// apply_dolbyvision; tonemap_vaapi, scale_vt, and the Hable fallback do not.
func FilterAppliesDolbyVision(filter string) bool {
	switch filter {
	case SoftwareFilterSilo, SoftwareFilterBT2390,
		HardwareFilterSiloOpenCL, HardwareFilterOpenCL,
		HardwareFilterSiloCUDA, HardwareFilterCUDA,
		HardwareFilterSiloVideoToolbox, HardwareFilterLibplacebo:
		return true
	}
	return false
}

// HasProfile81RPU reports whether track is Dolby Vision Profile 8.1: an HDR10
// base (compatibility id 1) whose RPU refines it. Other profiles with a
// standard base keep converting that base. The filters skip a dual-layer
// Profile 7 RPU themselves, 8.4 stays on its HLG base, and AV1 Profile 10.1 has
// not been compared against a reference.
func HasProfile81RPU(track models.VideoTrack) bool {
	return track.DVProfile == 8 && track.DVBLCompatID == 1 &&
		track.DVConfigPresent && track.DVBLCompatIDPresent && track.DVBLPresent && track.DVRPUPresent
}

// FileHasProfile81RPU is HasProfile81RPU for file's primary video track.
func FileHasProfile81RPU(file *models.MediaFile) bool {
	return file != nil && len(file.VideoTracks) > 0 && HasProfile81RPU(file.VideoTracks[0])
}

// GraphSource returns the kind to build filter's graph for. A SourcePQ base
// with a Profile 8.1 RPU becomes SourcePQWithRPU on Silo FFmpeg's filters and
// libplacebo, which map it as the RPU describes and convert a stream that turns
// out to have none as HDR10. Every other filter converts the base layer alone.
func GraphSource(kind SourceKind, filter string, profile81RPU bool) SourceKind {
	if !profile81RPU || kind != SourcePQ {
		return kind
	}
	switch filter {
	case SoftwareFilterSilo, HardwareFilterSiloOpenCL, HardwareFilterSiloCUDA,
		HardwareFilterSiloVideoToolbox, HardwareFilterLibplacebo:
		return SourcePQWithRPU
	}
	return kind
}

// graphAppliesRPU reports whether a graph built for kind applies the RPU.
func graphAppliesRPU(kind SourceKind) bool {
	return kind == SourceDolbyVision || kind == SourcePQWithRPU
}

// FilterConvertsFullRange reports whether a probed tone-map filter reads each
// frame's range, the only safe way to convert SourcePQFullRange. The software
// graphs' zscale, Jellyfin FFmpeg's tonemapx, and Silo FFmpeg's silo_tonemap*
// filters do. Legacy hardware filters stay off until shown to convert a
// full-range source to the same picture as its limited-range copy.
func FilterConvertsFullRange(filter string) bool {
	switch filter {
	case SoftwareFilterSilo, SoftwareFilterBT2390, SoftwareFilterHable,
		HardwareFilterSiloOpenCL, HardwareFilterSiloCUDA, HardwareFilterSiloVideoToolbox:
		return true
	}
	return false
}

// softwareDolbyVisionOption makes RPU application explicit on tonemapx's
// SourceDolbyVision graph instead of relying on the filter's default. Every
// other kind keeps that default: tonemapx reshapes only through a Profile 5
// style RPU, so a standard base already converts as declared.
func softwareDolbyVisionOption(kind SourceKind) string {
	if kind == SourceDolbyVision {
		return ":apply_dovi=1"
	}
	return ""
}

// gpuDolbyVisionOption sets apply_dovi explicitly on the silo_tonemap filters,
// tonemap_opencl and tonemap_cuda. By default they reshape a standard base
// through any single-layer RPU, tonemap_opencl depending on the GPU model. It is
// on only for the kinds whose graph applies the RPU.
func gpuDolbyVisionOption(kind SourceKind) string {
	if graphAppliesRPU(kind) {
		return ":apply_dovi=1"
	}
	return ":apply_dovi=0"
}

// ValidSourceKind reports whether kind is a supported, serializable base signal.
func ValidSourceKind(kind SourceKind) bool {
	for _, candidate := range AllSourceKinds() {
		if candidate == kind {
			return true
		}
	}
	return false
}

// Capability records one validated executor and the source kinds its smoke
// tests successfully converted.
type Capability struct {
	Mode        Mode         `json:"mode"`
	Backend     string       `json:"backend"`
	Filter      string       `json:"filter"`
	SourceKinds []SourceKind `json:"source_kinds"`
}

// Capabilities is the validated executor inventory for one server or node.
type Capabilities []Capability

// ProbeResult keeps live retry information separate from the routes that
// passed. A worker can have pending checks even if no route passed.
type ProbeResult struct {
	Capabilities
	VulkanTimeouts
}

// VulkanTimeouts tracks only the source kinds a Vulkan deadline left
// unverified. It travels in the live worker header, never in stored reports.
type VulkanTimeouts struct {
	kinds []SourceKind
}

// Clone isolates the result from changes to a pooled inventory.
func (p *ProbeResult) Clone() ProbeResult {
	result := *p
	result.Capabilities = slices.Clone(p.Capabilities)
	result.kinds = slices.Clone(p.kinds)
	return result
}

// Merge includes a worker's validated routes and outstanding checks.
func (p *ProbeResult) Merge(other ProbeResult) {
	p.Capabilities = append(p.Capabilities, other.Capabilities...)
	for _, kind := range other.kinds {
		p.MarkVulkanTimeout(kind)
	}
}

// MarkVulkanTimeout records a kind left unverified by a Vulkan deadline.
func (v *VulkanTimeouts) MarkVulkanTimeout(kind SourceKind) {
	if ValidSourceKind(kind) && !IsSDRSource(kind) && kind != SourcePQFullRange && !slices.Contains(v.kinds, kind) {
		v.kinds = append(v.kinds, kind)
	}
}

// VulkanTimedOut reports whether the probe needs an early retry.
func (v *VulkanTimeouts) VulkanTimedOut() bool {
	return len(v.kinds) != 0
}

// VulkanTimedOutFor includes checks skipped after an opening PQ timeout.
func (v *VulkanTimeouts) VulkanTimedOutFor(kind SourceKind) bool {
	return slices.Contains(v.kinds, kind)
}

// ProbePending reports whether a missing route could become available on
// retry. A validated route allowed by policy can be used immediately.
func (p *ProbeResult) ProbePending(policy Policy, kind SourceKind) bool {
	return policy.Allows(ModeHardware) && p.VulkanTimedOutFor(kind) && !p.SupportsPolicy(policy, kind)
}

// ExecutorPending checks the exact mode frozen into an existing recipe.
// A software route cannot satisfy a request for a pending hardware route.
func (p *ProbeResult) ExecutorPending(mode Mode, kind SourceKind) bool {
	return mode == ModeHardware && p.ProbePending(PolicyHardwareOnly, kind)
}

// lookup finds an executor of the requested mode that supports the source kind.
func (c Capabilities) lookup(mode Mode, kind SourceKind) (Capability, bool) {
	for _, capability := range c {
		if capability.Mode == mode && slices.Contains(capability.SourceKinds, kind) {
			return capability, true
		}
	}
	return Capability{}, false
}

// rpuVerdict reports whether the executor of mode that runs filter passed the
// SourceDolbyVision conversion. tested is false when the inventory selected
// another filter, which says nothing about this one.
func (c Capabilities) rpuVerdict(mode Mode, filter string) (passed, tested bool) {
	for _, capability := range c {
		if capability.Mode == mode && capability.Filter == filter {
			return slices.Contains(capability.SourceKinds, SourceDolbyVision), true
		}
	}
	return false, false
}

// Supports reports whether a validated executor can process the source kind.
func (c Capabilities) Supports(mode Mode, kind SourceKind) bool {
	_, ok := c.lookup(mode, kind)
	return ok
}

// FilterFor returns the probed FFmpeg filter for a compatible executor.
func (c Capabilities) FilterFor(mode Mode, kind SourceKind) string {
	if capability, ok := c.lookup(mode, kind); ok {
		return capability.Filter
	}
	return ""
}

// BackendFor returns the hardware or software backend for a compatible executor.
func (c Capabilities) BackendFor(mode Mode, kind SourceKind) string {
	if capability, ok := c.lookup(mode, kind); ok {
		return capability.Backend
	}
	return ""
}

// SupportsPolicy reports whether at least one allowed executor supports kind.
func (c Capabilities) SupportsPolicy(policy Policy, kind SourceKind) bool {
	return policy.Allows(ModeHardware) && c.Supports(ModeHardware, kind) ||
		policy.Allows(ModeSoftware) && c.Supports(ModeSoftware, kind)
}

// PreferredMode chooses a validated hardware executor before software when the
// policy permits both, and returns an empty mode when neither is usable.
func (c Capabilities) PreferredMode(policy Policy, kind SourceKind) Mode {
	if policy.Allows(ModeHardware) && c.Supports(ModeHardware, kind) {
		return ModeHardware
	}
	if policy.Allows(ModeSoftware) && c.Supports(ModeSoftware, kind) {
		return ModeSoftware
	}
	return ""
}
