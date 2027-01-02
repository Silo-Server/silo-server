package tonemap

import (
	"bytes"
	"cmp"
	"iter"
	"strconv"
	"strings"
)

// SourceParameters builds the FFmpeg setparams stage that declares the input
// base signal before conversion. SourceDolbyVision is declared as the PQ
// BT.2020 signal its RPU reshapes to; the RPU, not these tags, drives the
// conversion. SourcePQFullRange keeps each frame's own range.
func SourceParameters(kind SourceKind) string {
	rangeParameter := "range=tv:"
	if kind == SourcePQFullRange {
		rangeParameter = ""
	}
	return "setparams=" + rangeParameter + "color_primaries=" + SourcePrimaries(kind) + ":color_trc=" + SourceTransfer(kind) + ":colorspace=" + SourceMatrix(kind)
}

// SoftwareConversionFilter builds the software HDR-to-SDR conversion graph for
// a source kind using the selected filter, without removing HDR frame side
// data. Still-image outputs (MJPEG) never carry HDR side data and may run on
// FFmpeg builds whose sidedata filter does not know DOVI_RPU_BUFFER.
func SoftwareConversionFilter(kind SourceKind, filterName string) string {
	return SoftwareConversionFilterScaled(kind, filterName, 0)
}

// siloTonemapStage builds one of Silo FFmpeg's tone-map stages (silo_tonemap,
// silo_tonemap_cuda, silo_tonemap_opencl, silo_tonemap_vt). Leaving peak unset
// lets each filter derive peak luminance from mastering display / MaxCLL / RPU
// metadata automatically (defaulting to 1000 nits when metadata is absent).
func siloTonemapStage(filter, format string, kind SourceKind, height int) string {
	stage := filter + "=tonemap=bt2390:format=" + format + ":p=bt709:t=bt709:m=bt709:r=tv" + gpuDolbyVisionOption(kind)
	if height > 0 {
		stage += ":w=-2:h=" + strconv.Itoa(height)
	}
	return stage
}

// softwareBT2390Stage returns the tonemapx stage writing BT.709 limited-range
// YUV 4:2:0 directly so no trailing zscale pass is needed.
func softwareBT2390Stage(extraOptions string) string {
	return SoftwareFilterBT2390 + "=tonemap=bt2390" + toneMapPeakOption + ":p=bt709:t=bt709:m=bt709:r=tv:format=yuv420p" + extraOptions
}

const softwareHableTail = ",format=gbrpf32le,tonemap=hable,zscale=p=bt709:t=bt709:m=bt709:r=tv,format=yuv420p"

// UnclassifiedSoftwareConversionFilter builds the best-effort software
// HDR-to-SDR conversion graph when no SourceKind is classified (relying on the
// decoded frames' own color tags), sharing the same conversion stage as
// SoftwareConversionFilterScaled.
func UnclassifiedSoftwareConversionFilter(filterName string) string {
	if filterName == SoftwareFilterSilo {
		return SoftwareFilterSilo + "=tonemap=bt2390:format=yuv420p:p=bt709:t=bt709:m=bt709:r=tv"
	}
	if filterName == SoftwareFilterBT2390 {
		return softwareBT2390Stage("")
	}
	return "zscale=t=linear:npl=100" + softwareHableTail
}

// SoftwareConversionFilterScaled builds the software HDR-to-SDR conversion
// graph, optionally downscaling to height before tone mapping when safe.
// Scaling in 10-bit HDR space before tonemapx/tonemap (or fused inside
// silo_tonemap) avoids running per-pixel tone-mapping math across 4K pixels
// only to discard 75-89% of them afterward. Legacy tonemapx/tonemap keeps
// SourceDolbyVision at full resolution ahead of RPU reshaping so L5 active-area
// coordinates stay aligned with the source frame; silo_tonemap reshapes at
// source resolution internally before scaling in PQ BT.2020 space, so it fuses
// w=-2:h=<height> directly for every source kind including Dolby Vision.
func SoftwareConversionFilterScaled(kind SourceKind, filterName string, height int) string {
	if filterName == SoftwareFilterSilo {
		return SourceParameters(kind) + "," + siloTonemapStage(SoftwareFilterSilo, "yuv420p", kind, height)
	}
	scaleSuffix := ""
	scalePrefix := ""
	if height > 0 && kind != SourceDolbyVision {
		scaleSuffix = ":w=-2:h=" + strconv.Itoa(height) + ":f=bilinear"
		scalePrefix = ",zscale=w=-2:h=" + strconv.Itoa(height) + ":f=bilinear"
	}
	if IsSDRSource(kind) {
		return SourceParameters(kind) +
			",zscale=p=bt709:t=bt709:m=bt709:r=tv" + scaleSuffix + ",format=yuv420p"
	}
	if filterName == SoftwareFilterBT2390 {
		return SourceParameters(kind) +
			scalePrefix +
			"," + softwareBT2390Stage(softwareDolbyVisionOption(kind))
	}
	return SourceParameters(kind) +
		",zscale=t=linear:npl=100" + scaleSuffix + softwareHableTail
}

// SoftwareFilter builds the complete software conversion graph for a source
// kind using the filter selected during capability probing.
func SoftwareFilter(kind SourceKind, filterName string) string {
	return SoftwareConversionFilter(kind, filterName) + "," + HDRMetadataRemovalFilter()
}

// SoftwareFilterScaled builds the complete software conversion graph with
// optional pre-tonemap downscaling to height.
func SoftwareFilterScaled(kind SourceKind, filterName string, height int) string {
	return SoftwareConversionFilterScaled(kind, filterName, height) + "," + HDRMetadataRemovalFilter()
}

// FilterNames yields the name column of each FFmpeg -filters entry.
// Descriptions can mention other filters, so ignore the rest of the line.
func FilterNames(output []byte) iter.Seq[string] {
	return func(yield func(string) bool) {
		for line := range bytes.Lines(output) {
			var flags, name []byte
			for field := range bytes.FieldsSeq(line) {
				if flags == nil {
					flags = field
					continue
				}
				if name == nil {
					name = field
					continue
				}
				if bytes.Contains(field, []byte("->")) && !yield(string(name)) {
					return
				}
				break
			}
		}
	}
}

// FilterListingHas reports whether FFmpeg listed this exact filter.
func FilterListingHas(output []byte, name string) bool {
	for filter := range FilterNames(output) {
		if strings.EqualFold(filter, name) {
			return true
		}
	}
	return false
}

// VAAPIFilter builds the VAAPI conversion graph for the source kind.
func VAAPIFilter(kind SourceKind) string {
	if IsSDRSource(kind) {
		return SourceParameters(kind) + "," + vaapiSDRFilter()
	}
	return SourceParameters(kind) + "," + vaapiToneMapFilter()
}

// IntelFilter builds the Intel HDR-to-SDR conversion graph that QSV and VAAPI
// on an Intel GPU share using the selected OpenCL tone-map filter
// (silo_tonemap_opencl or tonemap_opencl), scaled to height (0 keeps the
// source size). Intel's VAAPI/VPP tone mapper crushes PQ midtones and turns
// HLG teal and inverted (#2414), so HDR frames take the GPU OpenCL path and
// return to VAAPI surfaces, which the VAAPI encoder takes directly and QSV
// takes through QSVInteropFilter. SDR base layers only need color conversion
// and retain the cheaper VAAPI path.
//
// HDR frames are scaled before tone mapping, never after. A VAAPI filter that
// reads the OpenCL output releases the surface back to the tone mapper's pool
// without waiting for the GPU, and on Intel Arrow Lake (iHD 26.3, jellyfin-ffmpeg
// 8.1.3) the scaled frames then came out with blocks of the next frame during
// motion, although the OpenCL interop should order that access itself. Passing
// the surface straight to the encoder, which holds it until the encode
// completes, avoids it.
func IntelFilter(filter string, kind SourceKind, height int) string {
	if IsSDRSource(kind) {
		sdrFilter := VAAPIFilter(kind)
		if height > 0 {
			sdrFilter += ",scale_vaapi=w=-2:h=" + strconv.Itoa(height) + ":format=nv12"
		}
		return sdrFilter
	}
	return IntelOpenCLToneMapFilter(filter, kind, height) + "," + IntelOpenCLReturnFilter()
}

// IntelOpenCLToneMapFilter is the HDR part of IntelFilter that ends with the
// tone-mapped frame still on the OpenCL device using the selected OpenCL
// tone-map filter (silo_tonemap_opencl or tonemap_opencl), for graphs that
// composite onto it there. IntelOpenCLReturnFilter then hands it back to VAAPI.
//
// When using silo_tonemap_opencl, scaling is fused directly inside the OpenCL
// filter (separable Mitchell-Netravali 4:4:4 scaling + 7x8 Mitchell 4:2:0
// chroma, with Dolby Vision Profile 5 RPU reshaping at source resolution before
// downscaling) while keeping zero VAAPI filters after OpenCL.
func IntelOpenCLToneMapFilter(filter string, kind SourceKind, height int) string {
	if filter == HardwareFilterSiloOpenCL {
		return SourceParameters(kind) +
			",scale_vaapi=format=p010" +
			",hwmap=derive_device=opencl:mode=read" +
			"," + siloTonemapStage(HardwareFilterSiloOpenCL, pixelFormatNV12, kind, height)
	}
	size := ""
	if height > 0 {
		size = "w=-2:h=" + strconv.Itoa(height) + ":"
	}
	return SourceParameters(kind) +
		",scale_vaapi=" + size + "format=p010" +
		",hwmap=derive_device=opencl:mode=read" +
		"," + OpenCLToneMapFilter(filter, kind)
}

// IntelOpenCLReturnFilter hands OpenCL frames back to VAAPI: the reverse hwmap
// makes the filter before it render into VAAPI surfaces, so that filter must
// allocate its output frames rather than pass its input through. Before a QSV
// encode only QSVInteropFilter may follow it, and before a VAAPI encode no
// VAAPI filter may.
func IntelOpenCLReturnFilter() string {
	return intelOpenCLReturnFilter("hwmap", "write")
}

// IntelOpenCLSubtitleMap names the writable output mapping so failures
// can be distinguished from the input map used by both subtitle paths.
const IntelOpenCLSubtitleMap = "hwmap@silo_subtitle_output"

// IntelOpenCLSubtitleReturnFilter lets the text compositor read and write
// the area it blends on the VAAPI surface supplied to the tone mapper.
func IntelOpenCLSubtitleReturnFilter() string {
	return intelOpenCLReturnFilter(IntelOpenCLSubtitleMap, "read+write")
}

func intelOpenCLReturnFilter(name, mode string) string {
	return name + "=derive_device=vaapi:mode=" + mode + ":reverse=1:extra_hw_frames=16,format=vaapi"
}

// VulkanSize keeps the VAAPI output separate from the final render
// height. Zero VAAPI dimensions leave sizing to the ordinary graph.
type VulkanSize struct {
	VAAPIWidth, VAAPIHeight int
	Height                  int
}

// VulkanFilter builds the HDR-to-SDR conversion graph VAAPI uses on an AMD
// GPU, scaled to height (0 keeps the source size). AMD's VAAPI driver refuses
// HDR input to tonemap_vaapi, so HDR frames are scaled on VAAPI, tone mapped
// by libplacebo on the same GPU's Vulkan device, and returned to VAAPI
// surfaces for the encoder. SDR base layers only need color conversion and
// keep VAAPIFilter; VulkanToneMaps tells the two apart.
func VulkanFilter(kind SourceKind, height int) string {
	return VulkanPlaybackFilter(kind, VulkanSize{Height: height}, false)
}

const vulkanReturnToVAAPI = ",format=vulkan,hwmap=derive_device=vaapi,format=vaapi"

// vulkanFilterWithShaderCache builds VulkanFilter with an explicit
// libplacebo shader_cache path (empty omits the option).
func vulkanFilterWithShaderCache(kind SourceKind, height int, shaderCachePath string) string {
	return vulkanToneMapFilterWithShaderCache(kind, VulkanSize{Height: height}, shaderCachePath) + vulkanReturnToVAAPI
}

// VulkanPlaybackFilter overlaps rendering only for a verified queue attempt.
func VulkanPlaybackFilter(kind SourceKind, size VulkanSize, queued bool) string {
	graph := vulkanToneMapFilter(kind, size)
	if queued {
		graph += ":silo_amd_queue=1"
	}
	return graph + vulkanReturnToVAAPI
}

// VulkanDownloadFilter is VulkanFilter ending in system memory, for graphs
// that render subtitles on the CPU after tone mapping.
func VulkanDownloadFilter(kind SourceKind, size VulkanSize) string {
	// Let libplacebo write NV12 into a software frame. An explicit hwdownload
	// forces it to allocate a Vulkan output surface and copy it back first.
	return vulkanToneMapFilter(kind, size) + ",format=" + pixelFormatNV12
}

// vulkanToneMapFilter ends with the tone-mapped frame on the Vulkan device as
// limited-range NV12, which the VAAPI encoder takes without another filter.
// libplacebo imports the VAAPI surface as a DRM PRIME frame, as Jellyfin's
// AMD graph does: mapping it to a Vulkan frame first
// (hwmap=derive_device=vulkan) fails on AMD (#6177). Peak detection stays off so
// the source peak comes from the frame's mastering, light level, or RPU
// metadata, as it does in the silo_tonemap filters.
//
// Scaling on VAAPI first is the faster order. SourceDolbyVision stays at source
// resolution until libplacebo has applied the RPU and scales there, as the
// silo_tonemap filters do: its base isn't a picture until then. SourcePQWithRPU
// scales on VAAPI, because its base is already HDR10 and the RPU only refines it.
func vulkanToneMapFilter(kind SourceKind, size VulkanSize) string {
	return vulkanToneMapFilterWithShaderCache(kind, size, activeLibplaceboShaderCachePath())
}

func vulkanToneMapFilterWithShaderCache(kind SourceKind, size VulkanSize, shaderCachePath string) string {
	height := size.Height
	vaapiSize, vulkanSize := "", ""
	if size.VAAPIWidth > 0 && size.VAAPIHeight > 0 {
		vaapiSize = "w=" + strconv.Itoa(size.VAAPIWidth) + ":h=" + strconv.Itoa(size.VAAPIHeight) + ":"
	}
	if height > 0 && kind == SourceDolbyVision {
		vulkanSize = "w=round(iw*" + strconv.Itoa(height) + "/ih/2)*2:h=" + strconv.Itoa(height) + ":"
	} else if height > 0 && vaapiSize == "" {
		vaapiSize = "w=-2:h=" + strconv.Itoa(height) + ":"
	}
	filter := SourceParameters(kind) +
		",scale_vaapi=" + vaapiSize + "format=p010" +
		",hwmap=derive_device=drm,format=drm_prime" +
		"," + HardwareFilterLibplacebo + "=" + vulkanSize + "format=" + pixelFormatNV12 + ":tonemapping=bt.2390:peak_detect=0" +
		":color_primaries=bt709:color_trc=bt709:colorspace=bt709:range=tv" + vulkanDolbyVisionOption(kind)
	if shaderCachePath != "" {
		filter += ":shader_cache=" + escapeFFmpegFilterOptionValue(shaderCachePath)
	}
	return filter
}

// vulkanDolbyVisionOption sets libplacebo's apply_dolbyvision explicitly, for
// the reason gpuDolbyVisionOption sets apply_dovi: left at its default the
// filter reshapes a standard base through any RPU.
func vulkanDolbyVisionOption(kind SourceKind) string {
	if graphAppliesRPU(kind) {
		return ":apply_dolbyvision=1"
	}
	return ":apply_dolbyvision=0"
}

// toneMapPeakOption pins the source peak tonemapx, tonemap_opencl, and
// tonemap_cuda map to SDR at 1000 nits (the option counts in tens of nits), so
// every backend converts on the same curve. Left unset, the filters read a
// title's mastering/RPU peak instead, and a title mastered at 4000 nits comes
// out noticeably darker in the midtones on backends that omit the pin.
const toneMapPeakOption = ":peak=100"

// OpenCLToneMapFilter returns the OpenCL GPU tone-map stage for the selected
// filter (silo_tonemap_opencl or tonemap_opencl). Callers supply
// SourceParameters(kind) and map the VAAPI P010 surface onto OpenCL ahead of it.
func OpenCLToneMapFilter(filter string, kind SourceKind) string {
	if filter == HardwareFilterSiloOpenCL {
		return siloTonemapStage(HardwareFilterSiloOpenCL, pixelFormatNV12, kind, 0)
	}
	return openCLToneMapFilter(kind)
}

// openCLToneMapFilter matches Jellyfin's BT.2390 GPU recipe.
func openCLToneMapFilter(kind SourceKind) string {
	return HardwareFilterOpenCL + "=format=nv12:p=bt709:t=bt709:m=bt709:tonemap=bt2390" + toneMapPeakOption + ":desat=0" + gpuDolbyVisionOption(kind)
}

// vaapiToneMapFilter returns the HDR luminance and color conversion stage.
func vaapiToneMapFilter() string {
	return HardwareFilterVAAPI + "=format=nv12:p=bt709:t=bt709:m=bt709"
}

// vaapiSDRFilter returns the color-only conversion used by SDR base layers.
func vaapiSDRFilter() string {
	return "scale_vaapi=format=nv12:out_color_primaries=bt709:out_color_transfer=bt709:out_color_matrix=bt709:out_range=tv"
}

// CUDAFilter returns Jellyfin's CUDA HDR-to-SDR conversion stage.
func CUDAFilter(kind SourceKind) string {
	return HardwareFilterCUDA + "=tonemap=bt2390" + toneMapPeakOption + ":format=nv12:p=bt709:t=bt709:m=bt709:r=tv" + gpuDolbyVisionOption(kind)
}

// CUDAFilterWith returns the CUDA HDR-to-SDR conversion stage for the selected
// filter (silo_tonemap_cuda or tonemap_cuda). When height > 0, silo_tonemap_cuda
// fuses scaling directly into the CUDA tone-map kernel while legacy tonemap_cuda
// appends scale_cuda so callers never silently drop a requested scale height.
func CUDAFilterWith(filter string, kind SourceKind, height int) string {
	if filter == HardwareFilterSiloCUDA {
		return siloTonemapStage(HardwareFilterSiloCUDA, pixelFormatNV12, kind, height)
	}
	stage := CUDAFilter(kind)
	if height > 0 {
		stage += ",scale_cuda=w=-2:h=" + strconv.Itoa(height) + ":format=nv12"
	}
	return stage
}

// VideoToolboxFilter builds Apple's HDR-to-SDR pixel-transfer conversion.
// VTPixelTransferSession performs tone mapping when HDR source attachments are
// converted to the BT.709 destination properties. The output surface retains
// the decoded bit depth, so callers must download it with
// VideoToolboxDownloadFilter before an 8-bit H.264 encode.
func VideoToolboxFilter(width, height string) string {
	width = cmp.Or(strings.TrimSpace(width), "iw")
	height = cmp.Or(strings.TrimSpace(height), "ih")
	return HardwareFilterVideoToolbox + "=w=" + width + ":h=" + height + ":color_matrix=bt709:color_primaries=bt709:color_transfer=bt709"
}

// VideoToolboxToneMapFilter builds the VideoToolbox tone-map stage for filter
// (silo_tonemap_vt or scale_vt) with optional downscaling to height.
// silo_tonemap_vt outputs 8-bit NV12 IOSurfaces directly on Metal with fused
// scaling, avoiding scale_vt's CPU P010->NV12 download roundtrip.
func VideoToolboxToneMapFilter(filter string, kind SourceKind, height int) string {
	if filter == HardwareFilterSiloVideoToolbox {
		return siloTonemapStage(HardwareFilterSiloVideoToolbox, pixelFormatNV12, kind, height)
	}
	if height > 0 {
		return VideoToolboxFilter("-2", strconv.Itoa(height))
	}
	return VideoToolboxFilter("iw", "ih")
}

// VideoToolboxDownloadFilter moves the converted IOSurface to system memory
// and normalizes it to the 8-bit NV12 format accepted by the H.264 encoder and
// CPU subtitle filters. scale_vt preserves its input surface depth.
func VideoToolboxDownloadFilter(sourceVideoBitDepth int) string {
	format := videoToolboxSurfacePixelFormat(sourceVideoBitDepth)
	filter := "hwdownload,format=" + format
	if format == pixelFormatP010LE {
		filter += ",format=" + pixelFormatNV12
	}
	return filter
}

// VideoToolboxUploadFilter gives software-decoded frames the complete source
// signal attachments that VTPixelTransferSession consumes before uploading
// them to an IOSurface.
func VideoToolboxUploadFilter(kind SourceKind, sourceVideoBitDepth int) string {
	return SourceParameters(kind) + ",format=" + videoToolboxSurfacePixelFormat(sourceVideoBitDepth) + ",hwupload"
}

func videoToolboxSurfacePixelFormat(sourceVideoBitDepth int) string {
	if sourceVideoBitDepth > 0 && sourceVideoBitDepth <= 8 {
		return pixelFormatNV12
	}
	return pixelFormatP010LE
}

// QSVInteropFilter normalizes the VAAPI tone-map surface before deriving the
// QSV encoder surface. The extra scale_vaapi stage is required by Intel's
// driver for real decoded HEVC frames even when tonemap_vaapi already emitted
// NV12; omitting it leaves FFmpeg trying an unsupported software auto-scale.
// After the OpenCL tone mapper its scale_vaapi must stay a passthrough, with
// no size or color options, so no VAAPI filter reads the OpenCL output (see
// IntelFilter).
func QSVInteropFilter() string {
	return "scale_vaapi=format=nv12,hwmap=derive_device=qsv:mode=read+write,format=qsv"
}

// qsvVAAPIInitDevice builds the Intel-specific VAAPI device declaration used
// to derive a QSV encoding device.
func qsvVAAPIInitDevice(device string) string {
	return "vaapi=va:" + device + ",driver=iHD,kernel_driver=i915,vendor_id=" + intelPCIVendorID
}

// initHWDeviceFlag is FFmpeg's hardware-device declaration flag, shared by
// every init chain built here.
const initHWDeviceFlag = "-init_hw_device"

// QSVInitDeviceArgs declares the Intel VAAPI display and derives the QSV
// device from it. Every QSV command line in the server — transcode, encoder
// warmup, capability probes, tone-map smoke tests, chapter thumbnails — must
// initialize hardware through this chain, so a driver constraint is fixed in
// one place.
func QSVInitDeviceArgs(device string) []string {
	return []string{initHWDeviceFlag, qsvVAAPIInitDevice(device), initHWDeviceFlag, "qsv=qs@va"}
}

// VAAPIInitDeviceArgs declares one VAAPI device under the alias the caller's
// filter graph and encoder reference.
func VAAPIInitDeviceArgs(alias, device string) []string {
	return []string{initHWDeviceFlag, "vaapi=" + alias + ":" + device}
}

// CUDAInitDeviceArgs declares one CUDA device under alias for hardware decode
// and filter graphs. An empty device selects CUDA's default GPU.
func CUDAInitDeviceArgs(alias, device string) []string {
	spec := "cuda=" + alias
	if trimmed := strings.TrimSpace(device); trimmed != "" {
		spec += ":" + trimmed
	}
	return []string{initHWDeviceFlag, spec}
}

// CUDADecodeDeviceArgs binds decoding and generic hwupload filters to
// the same CUDA context. A standalone hwupload_cuda opens GPU zero.
func CUDADecodeDeviceArgs(alias, device string) []string {
	return append(CUDAInitDeviceArgs(alias, device), "-filter_hw_device", alias,
		"-hwaccel", "cuda", "-hwaccel_device", alias, "-hwaccel_output_format", "cuda")
}

// VAAPIOpenCLInitArgs declares the OpenCL device a VAAPI graph derives from
// the VAAPI device alias, when OpenCLToneMaps says the graph needs one.
func VAAPIOpenCLInitArgs(alias, filter string, kind SourceKind) []string {
	if !OpenCLToneMaps(filter, kind) {
		return nil
	}
	return []string{initHWDeviceFlag, "opencl=ocl@" + alias}
}

const (
	vulkanDeviceAlias = "vk"
	vulkanDeviceArg   = "vulkan=" + vulkanDeviceAlias + "@dr"
)

// VAAPIToneMapDeviceArgs declares the devices a VAAPI tone-map graph frozen
// with filter runs kind on, and selects the one its filters use.
//
// A Vulkan graph opens the render node as a DRM device and derives both VAAPI
// and Vulkan from it. vulkanToneMapFilter maps VAAPI surfaces to DRM PRIME
// frames, which FFmpeg only does for a VAAPI device with a DRM parent.
// libplacebo takes its Vulkan device from the filter device, so every upload
// in the graph must name VAAPI (VAAPIDerivedUploadFilter).
func VAAPIToneMapDeviceArgs(alias, device, filter string, kind SourceKind) []string {
	if VulkanToneMaps(filter, kind) {
		return []string{
			initHWDeviceFlag, "drm=dr:" + device,
			initHWDeviceFlag, "vaapi=" + alias + "@dr",
			initHWDeviceFlag, vulkanDeviceArg,
			"-filter_hw_device", vulkanDeviceAlias,
		}
	}
	args := VAAPIInitDeviceArgs(alias, device)
	args = append(args, VAAPIOpenCLInitArgs(alias, filter, kind)...)
	return append(args, "-filter_hw_device", alias)
}

// VulkanToneMaps reports whether a recipe frozen with filter converts kind on
// Vulkan. SDR bases convert on VAAPI alone, so they keep working on a host
// without a Vulkan driver.
func VulkanToneMaps(filter string, kind SourceKind) bool {
	return IsVulkanFilter(filter) && !IsSDRSource(kind)
}

// VAAPIDerivedUploadFilter uploads system-memory frames to the VAAPI device
// of a graph whose filter device is Vulkan (see VAAPIToneMapDeviceArgs).
const VAAPIDerivedUploadFilter = "hwupload=derive_device=vaapi"

// VAAPISoftwareUploadFilter is SoftwareUploadFilter for a VAAPI graph frozen
// with filter.
func VAAPISoftwareUploadFilter(filter string, kind SourceKind) string {
	if VulkanToneMaps(filter, kind) {
		return "format=" + pixelFormatP010LE + "," + VAAPIDerivedUploadFilter + ","
	}
	return SoftwareUploadFilter(kind)
}

// OpenCLToneMaps reports whether a recipe frozen with filter converts kind on
// OpenCL. SDR bases convert on VAAPI alone, so they keep working on a host
// without an OpenCL runtime.
func OpenCLToneMaps(filter string, kind SourceKind) bool {
	return IsOpenCLFilter(filter) && !IsSDRSource(kind)
}

// HDRMetadataRemovalFilter removes side data that would otherwise incorrectly
// label the converted SDR frames as HDR or Dolby Vision.
func HDRMetadataRemovalFilter() string {
	return strings.Join([]string{
		"sidedata=mode=delete:type=MASTERING_DISPLAY_METADATA",
		"sidedata=mode=delete:type=CONTENT_LIGHT_LEVEL",
		"sidedata=mode=delete:type=DYNAMIC_HDR_PLUS",
		"sidedata=mode=delete:type=DOVI_RPU_BUFFER",
		"sidedata=mode=delete:type=DOVI_METADATA",
	}, ",")
}
