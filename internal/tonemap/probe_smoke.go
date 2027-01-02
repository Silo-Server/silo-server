package tonemap

import (
	"encoding/base64"
	"os"
	"strings"
)

// One deterministic 256x256 HEVC Main 10 frame. Keeping the compressed fixture
// in the binary lets production probes exercise the real decoder without
// depending on a media mount or generating source files with an encoder whose
// availability is itself under test. The dimensions deliberately exceed the
// 144x144 minimum reported by Pascal-generation NVIDIA NVDEC; a 64x64 fixture
// produced a false negative on otherwise capable GPUs such as the GeForce GTX
// 1050 Ti.
//
// The SPS must signal general_profile_idc 2 (Main 10). The 256x256 fixture
// that replaced the 64x64 one was encoded as profile_idc 4 (Rext, format
// range extensions) even though its pixel format was yuv420p10le, and every
// Intel VAAPI/QSV hardware decoder refused it with "No support for codec hevc
// profile 4", so no Intel node advertised hardware tone mapping. Software
// decoding accepts Rext and hid the regression from the software smoke, so
// check the profile when you replace this fixture.
const decodeProbeFixtureBitDepth = 10

const decodeProbeFixtureBase64 = "AAAAAUABDAH//wIgAAADALAAAAMAAAMAPAjAkAAAAAFCAQECIAAAAwCwAAADAAADADygCAgEBNiAjuRZFL/y5/E/rAWoEBAQBAAAAAFEAcBy8FMkAAAAAU4BBTJHVkrcXExDP5TvxRE80UOoAQAAAwABAwAAAwABAgADX/8LAAADAAADAAErEAwDkSsBDf////+AAAAAASgBrxAgmwzKq+iGPv/9kz4R2XADPFSQkYVLvPxAuVCAAuhvgvlhUQRRzuAARkAHHgAADpgAAAMAATcAAAMADvgAAAMAY0A="

// smokeConversion describes the full path for one source kind. A group
// may share its input only with conversions that open the same device.
type smokeConversion struct {
	input          []string
	graph, encoder string
	groupable      bool
}

func (c smokeConversion) args() []string {
	return append(c.input, "-vf", c.graph, "-frames:v", "1", "-c:v", c.encoder, "-f", "null", "-")
}

func softwareSmoke(fixturePath string, kind SourceKind, filterName string) smokeConversion {
	return smokeConversion{
		input: []string{ffmpegHideBannerArg, ffmpegLogLevelArg, ffmpegErrorLogLevel, "-f", codecHEVC, "-i", fixturePath},
		graph: SoftwareFilter(kind, filterName), encoder: "libx264",
		groupable: filterName == SoftwareFilterSilo || filterName == SoftwareFilterBT2390,
	}
}

// hardwareSmokeArgs checks a single device before a multi-device probe.
func hardwareSmokeArgs(fixturePath, backend, filter, hardwareDevice string, kind SourceKind) []string {
	return hardwareSmoke(fixturePath, backend, filter, hardwareDevice, kind).args()
}

func hardwareSmokeArgsWithCache(fixturePath, backend, filter, hardwareDevice string, kind SourceKind, shaderCachePath string) []string {
	return hardwareSmokeWithCache(fixturePath, backend, filter, hardwareDevice, kind, shaderCachePath).args()
}

func hardwareSmoke(fixturePath, backend, filter, hardwareDevice string, kind SourceKind) smokeConversion {
	return hardwareSmokeWithCache(fixturePath, backend, filter, hardwareDevice, kind, "")
}

func hardwareSmokeWithCache(fixturePath, backend, filter, hardwareDevice string, kind SourceKind, shaderCachePath string) smokeConversion {
	device := firstDevice(hardwareDevice)
	if device == "" && backend != BackendNVENC && backend != BackendVideoToolbox {
		device = defaultDRIRenderDevice
	}
	base := []string{ffmpegHideBannerArg, ffmpegLogLevelArg, ffmpegErrorLogLevel}
	switch backend {
	case BackendQSV:
		base = append(base, QSVInitDeviceArgs(device)...)
		base = append(base,
			"-init_hw_device", "opencl=ocl@va",
			"-filter_hw_device", "va",
			"-hwaccel", BackendVAAPI, "-hwaccel_output_format", BackendVAAPI,
		)
	case BackendVAAPI:
		base = append(base, VAAPIToneMapDeviceArgs("va", device, filter, kind)...)
		base = append(base, "-hwaccel", BackendVAAPI, "-hwaccel_output_format", BackendVAAPI)
	case BackendNVENC:
		cudaDevice := device
		if cudaDevice == "" {
			cudaDevice = "0"
		}
		base = append(base, CUDADecodeDeviceArgs("cu", cudaDevice)...)
	case BackendVideoToolbox:
		base = append(base, "-hwaccel", BackendVideoToolbox, "-hwaccel_output_format", "videotoolbox_vld")
	}
	return smokeConversion{
		input:   append(base, "-f", codecHEVC, "-i", fixturePath),
		graph:   hardwareSmokeFilterWithCache(backend, filter, kind, decodeProbeFixtureBitDepth, shaderCachePath),
		encoder: hardwareEncoder(backend),
		groupable: filter == HardwareFilterSiloCUDA || VulkanToneMaps(filter, kind) ||
			(backend == BackendQSV && filter == HardwareFilterSiloOpenCL),
	}
}

// hardwareSmokeFilter builds the backend-specific graph used to validate both
// HDR and already-SDR Dolby Vision base layers.
func hardwareSmokeFilter(backend, filter string, kind SourceKind, sourceVideoBitDepth int) string {
	return hardwareSmokeFilterWithCache(backend, filter, kind, sourceVideoBitDepth, "")
}

func hardwareSmokeFilterWithCache(backend, filter string, kind SourceKind, sourceVideoBitDepth int, shaderCachePath string) string {
	if backend == BackendVideoToolbox {
		if VideoToolboxOutputsHardwareNV12(filter) {
			return SourceParameters(kind) + "," + VideoToolboxToneMapFilter(filter, kind, 0) + "," + HDRMetadataRemovalFilter()
		}
		return SourceParameters(kind) + "," + VideoToolboxFilter("iw", "ih") + "," + VideoToolboxDownloadFilter(sourceVideoBitDepth) + "," + HDRMetadataRemovalFilter()
	}
	if backend == BackendNVENC {
		if IsSDRSource(kind) && !CUDASupportsSDR(filter) {
			return "hwdownload,format=" + NVENCSoftwareFallbackPixelFormat(sourceVideoBitDepth) + "," + SoftwareFilter(kind, "") + ",format=nv12,hwupload"
		}
		return SourceParameters(kind) + "," + CUDAFilterWith(filter, kind, 0) + "," + HDRMetadataRemovalFilter()
	}
	switch {
	case backend == BackendQSV:
		return IntelFilter(filter, kind, 0) + "," + QSVInteropFilter() + "," + HDRMetadataRemovalFilter()
	case IsOpenCLFilter(filter):
		return IntelFilter(filter, kind, 0) + "," + HDRMetadataRemovalFilter()
	case VulkanToneMaps(filter, kind):
		return vulkanFilterWithShaderCache(kind, 0, shaderCachePath) + "," + HDRMetadataRemovalFilter()
	default:
		return VAAPIFilter(kind) + "," + HDRMetadataRemovalFilter()
	}
}

// writeDecodeProbeFixture materializes the embedded HEVC frame and returns an
// idempotent cleanup function for the caller.
func writeDecodeProbeFixture() (string, func(), error) {
	data, err := base64.StdEncoding.DecodeString(decodeProbeFixtureBase64)
	if err != nil {
		return "", func() {}, err
	}
	file, err := os.CreateTemp("", "silo-tonemap-probe-*.hevc")
	if err != nil {
		return "", func() {}, err
	}
	path := file.Name()
	cleanup := func() { _ = os.Remove(path) }
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		cleanup()
		return "", func() {}, err
	}
	if err := file.Close(); err != nil {
		cleanup()
		return "", func() {}, err
	}
	return path, cleanup, nil
}

// hardwareEncoder returns the H.264 encoder paired with a probed backend.
func hardwareEncoder(backend string) string {
	switch backend {
	case BackendQSV:
		return "h264_qsv"
	case BackendVAAPI:
		return "h264_vaapi"
	case BackendVideoToolbox:
		return "h264_videotoolbox"
	default:
		return "h264_nvenc"
	}
}

// firstDevice extracts the first configured device for a single FFmpeg command.
func firstDevice(value string) string {
	if i := strings.IndexByte(value, ','); i >= 0 {
		value = value[:i]
	}
	return strings.TrimSpace(value)
}
