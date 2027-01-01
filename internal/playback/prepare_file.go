package playback

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/procgroup"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

const directorySyncUnsupportedGOOS = "windows"

// prepareFileNice is the nice value of a download's FFmpeg. Its encoder uses
// every core, and at normal priority it more than doubled how long a live
// software transcode took to start. Library analysis runs at 19, so a download
// somebody asked for still goes ahead of that.
const prepareFileNice = 10

// PrepareTarget describes the concrete encode target for a prepared download
// artifact (remux or transcode-to-file).
type PrepareTarget struct {
	Container                  string
	CodecVideo                 string // "copy" for remux, else an encoder codec (e.g. "h264")
	CodecAudio                 string // "copy" or "aac"
	Resolution                 string // "" = keep source resolution (no scale)
	AudioTrackIndex            int
	TargetBitrateKbps          int // 0 = encoder default/CRF; >0 caps video bitrate
	ToneMapPolicy              tonemap.Policy
	ToneMapMode                tonemap.Mode
	ToneMapSourceKind          tonemap.SourceKind
	ToneMapRecipeVersion       string
	ToneMapPreflightRequired   bool
	ToneMapSourceRevision      tonemap.SourceRevision
	ToneMapDVConfigPresent     bool
	ToneMapDVBLCompatIDPresent bool
	ToneMapDVBLPresent         bool
	ToneMapDVRPUPresent        bool
}

// ResolveRemuxTarget computes the encode target for a remux download of file,
// reusing Resolve so a download's audio decision matches the streaming
// decision for the same client: copy video, copy audio unless the client
// can't decode it (then AAC), and keep the source resolution.
func ResolveRemuxTarget(file *models.MediaFile, caps ClientCapabilities, settings AdminSettings) PrepareTarget {
	t := PrepareTarget{Container: containerMP4V3, CodecVideo: codecCopyV3, CodecAudio: codecCopyV3, AudioTrackIndex: -1}
	if Resolve(file, caps, settings).TranscodeAudio {
		t.CodecAudio = audioCodecAACV3
	}
	return t
}

// DownloadTranscodeSettings are the server switches and policy limits a
// bitrate-capped download encode honors.
type DownloadTranscodeSettings struct {
	AllowHEVCEncoding bool
	// MaxHeight is a policy ceiling on the output ladder class; 0 means none.
	MaxHeight int
}

// ResolveDownloadTranscodeTarget computes a bitrate-capped download encode.
// The bitrate picks the largest ladder class it encodes well at the source's
// frame rate (LadderClassForBitrate); the class steps down until the device's
// decoder can take the box-fit output; and the source is never enlarged nor
// re-encoded above its own bitrate. HEVC is chosen when the server allows HEVC
// encoding and the caps attest an 8-bit HEVC decoder that reaches at least the
// class H.264 would, otherwise the output is H.264. ok is false when the caps
// attest no decoder, for any codec the server may encode, that takes at least
// the smallest ladder class.
//
// Resolution holds the ladder class label ("1080p") when the source must be
// downscaled and is empty when the source already fits; DownloadScaleResolution
// turns the class back into the exact encoder height for this file.
func ResolveDownloadTranscodeTarget(file *models.MediaFile, caps ClientCapabilities, capKbps int, settings DownloadTranscodeSettings) (PrepareTarget, bool) {
	source := SourceDescriptorFromFileV3(file, 0)
	codec := transcodeCodecH264
	decoder, class, ok := bestDownloadDecoder(source, downloadDecodersFor(caps, codec, source.FrameRate), capKbps, codec, settings.MaxHeight)
	if settings.AllowHEVCEncoding && caps.hasDetailedVideoEvidence() {
		hevc, hevcClass, hevcOK := bestDownloadDecoder(source, downloadDecodersFor(caps, transcodeCodecHEVC, source.FrameRate), capKbps, transcodeCodecHEVC, settings.MaxHeight)
		if hevcOK && (!ok || hevcClass >= class) {
			codec, decoder, class, ok = transcodeCodecHEVC, hevc, hevcClass, true
		}
	}
	if !ok {
		return PrepareTarget{}, false
	}
	target := PrepareTarget{Container: containerMP4V3, CodecVideo: codec, CodecAudio: audioCodecAACV3, AudioTrackIndex: -1, TargetBitrateKbps: capKbps}
	if width, height := FitLadderBox(source.Width, source.Height, class); height == 0 || width != source.Width || height != source.Height {
		target.Resolution = heightLabel(class)
	}
	if sourceKbps := sourceEquivalentKbps(source, codec); sourceKbps > 0 {
		target.TargetBitrateKbps = min(capKbps, sourceKbps)
	}
	if decoder.maxBitrateKbps > 0 {
		target.TargetBitrateKbps = min(target.TargetBitrateKbps, decoder.maxBitrateKbps)
	}
	return target, true
}

// sourceEquivalentKbps is the source's video bitrate converted to codec, the
// most a re-encode of it ever needs; 0 when the source bitrate is unknown.
func sourceEquivalentKbps(source SourceDescriptorV3, codec string) int {
	if source.BitrateKbps <= 0 {
		return 0
	}
	return max(int(float64(source.BitrateKbps)*codecEfficiency(codec)/codecEfficiency(source.VideoCodec)), 1)
}

// bestDownloadDecoder returns the decoder whose limits let the encode reach
// the tallest ladder class, and that class. A tie goes to the higher bitrate
// limit, so a large but slow decoder never wins over one the preset can use in
// full. ok is false when no decoder takes any ladder class.
func bestDownloadDecoder(source SourceDescriptorV3, decoders []downloadDecoder, capKbps int, codec string, maxHeight int) (best downloadDecoder, class int, ok bool) {
	for _, decoder := range decoders {
		decoderClass, fits := downloadLadderClass(source, decoder, capKbps, codec, maxHeight)
		if fits && (!ok || decoderClass > class || decoderClass == class && bitrateLimitAbove(decoder.maxBitrateKbps, best.maxBitrateKbps)) {
			best, class, ok = decoder, decoderClass, true
		}
	}
	return best, class, ok
}

// bitrateLimitAbove reports whether limit a allows more than b, treating zero
// as unlimited.
func bitrateLimitAbove(a, b int) bool {
	return b > 0 && (a == 0 || a > b)
}

// DownloadScaleResolution converts a download artifact's ladder class into
// the exact height the encoder scales to, so a cinema-aspect source keeps its
// shape inside the class box. An empty class, or a source already inside the
// box, leaves the source unscaled unless its frame is odd.
func DownloadScaleResolution(file *models.MediaFile, classLabel string) string {
	source := SourceDescriptorFromFileV3(file, 0)
	class := resolutionHeightV3(classLabel)
	if class <= 0 && classLabel != "" {
		return classLabel
	}
	width, height := downloadFrame(source, class)
	switch {
	case height == 0:
		return classLabel
	case width == source.Width && height == source.Height:
		return ""
	default:
		return heightLabel(height)
	}
}

// Prepared files store the class, not the decoder limits. Use the same
// even height for planning and encoding, and check the wider of the two
// widths the supported scalers can produce at that height.
func downloadFrame(source SourceDescriptorV3, class int) (int, int) {
	width, height := source.Width, source.Height
	if class > 0 {
		width, height = FitLadderBox(width, height, class)
	}
	width, height = encodedFrame(source.Width, source.Height, width, height)
	if width <= 0 || height <= 0 {
		return width, height
	}
	height = fitScaledHeight(source.Width, source.Height, width, height)
	return MaxScaledWidth(source.Width, source.Height, height), height
}

// downloadLadderClass returns the tallest ladder class, at or below the one
// the bitrate earns, whose box-fit output fits the device's decoder. The
// budget is the preset or the decoder's bitrate limit, whichever is lower, so
// a 3 Mbps decoder limit never earns a class that needs 5 Mbps. The H.264
// level is checked at the bitrate the encoder will get, which never exceeds
// the source's own. fits is false when even the smallest class is too large
// for the decoder: the ladder does not go below it.
func downloadLadderClass(source SourceDescriptorV3, decoder downloadDecoder, capKbps int, codec string, maxHeight int) (class int, fits bool) {
	source.FrameRate = PlausibleFrameRate(source.FrameRate)
	budget := capKbps
	if decoder.maxBitrateKbps > 0 {
		budget = min(budget, decoder.maxBitrateKbps)
	}
	encodeKbps := budget
	if sourceKbps := sourceEquivalentKbps(source, codec); sourceKbps > 0 {
		encodeKbps = min(encodeKbps, sourceKbps)
	}
	top := LadderClassForBitrate(budget, source.FrameRate, codec)
	if maxHeight > 0 {
		top = min(top, maxHeight)
	}
	for _, class := range ladderClassesFrom(top) {
		// The decoder must take the frame the encoder writes, which evens an
		// odd source size.
		width, height := downloadFrame(source, class.Height)
		if width == 0 {
			// An unknown width is checked as the full class box.
			width, height = class.Width, max(height, class.Height)
		}
		if decoder.maxWidth > 0 && width > decoder.maxWidth || decoder.maxHeight > 0 && height > decoder.maxHeight {
			continue
		}
		if decoder.maxLevel > 0 && !h264LevelAtMost(h264LevelFor(width, height, source.FrameRate, encodeKbps), decoder.maxLevel) {
			continue
		}
		return class.Height, true
	}
	return 0, false
}

// h264Level is one row of the H.264 level limits (Table A-1): frame size in
// macroblocks, macroblocks per second, and the High-profile bitrate and
// coded-picture-buffer ceilings in kbit.
type h264Level struct {
	idc, maxFrameMBs, maxMBPerSecond, maxHighKbps, maxHighCPB int
}

var h264Levels = []h264Level{
	{10, 99, 1_485, 80, 218},
	{9, 99, 1_485, 160, 437}, // High profile signals level 1b as 9.
	{11, 396, 3_000, 240, 625},
	{12, 396, 6_000, 480, 1_250},
	{13, 396, 11_880, 960, 2_500},
	{20, 396, 11_880, 2_500, 2_500},
	{21, 792, 19_800, 5_000, 5_000},
	{22, 1_620, 20_250, 5_000, 5_000},
	{30, 1_620, 40_500, 12_500, 12_500},
	{31, 3_600, 108_000, 17_500, 17_500},
	{32, 5_120, 216_000, 25_000, 25_000},
	{40, 8_192, 245_760, 25_000, 31_250},
	{41, 8_192, 245_760, 62_500, 78_125},
	{42, 8_704, 522_240, 62_500, 78_125},
	{50, 22_080, 589_824, 168_750, 168_750},
	{51, 36_864, 983_040, 300_000, 300_000},
	{52, 36_864, 2_073_600, 300_000, 300_000},
	{60, 139_264, 4_177_920, 300_000, 300_000},
	{61, 139_264, 8_355_840, 600_000, 600_000},
	{62, 139_264, 16_711_680, 1_000_000, 1_000_000},
}

// maxPlausibleFrameRate is the highest stored rate the planner believes.
// Container timing can yield rates in the thousands.
const maxPlausibleFrameRate = 240

// PlausibleFrameRate returns frameRate, or 0 (unknown) when it cannot be a
// video's rate.
func PlausibleFrameRate(frameRate float64) float64 {
	if frameRate > 0 && frameRate <= maxPlausibleFrameRate {
		return frameRate
	}
	return 0
}

// h264LevelFor is the lowest H.264 level (as level_idc, 41 for 4.1) that
// holds a width x height stream at frameRate and kbps with the encoder's
// buffer of twice the rate. Encoders may signal a higher level. Unknown
// frame rates count as 30 fps. Return zero for unknown dimensions or
// for an output that exceeds the level table.
func h264LevelFor(width, height int, frameRate float64, kbps int) int {
	if width <= 0 || height <= 0 {
		return 0
	}
	if frameRate <= 0 {
		frameRate = 30
	}
	cols, rows := (width-1)/16+1, (height-1)/16+1
	// Reject impossible dimensions before multiplying macroblock counts.
	maxSideSquared := 8 * h264Levels[len(h264Levels)-1].maxFrameMBs
	if cols > maxSideSquared/cols || rows > maxSideSquared/rows {
		return 0
	}
	frameMBs := cols * rows
	mbPerSecond := float64(frameMBs) * frameRate
	for _, level := range h264Levels {
		// Each side must fit sqrt(8 * MaxFS). Only level 1.1 can run
		// out of decoded picture buffer before four frames reach MaxFS.
		if cols*cols > 8*level.maxFrameMBs || rows*rows > 8*level.maxFrameMBs ||
			(level.idc == 11 && 4*frameMBs > 900) {
			continue
		}
		if frameMBs <= level.maxFrameMBs && mbPerSecond <= float64(level.maxMBPerSecond) &&
			kbps <= level.maxHighKbps && kbps <= level.maxHighCPB/2 {
			return level.idc
		}
	}
	return 0
}

// h264LevelAtMost reports whether a known H.264 encode fits a level ceiling.
// High profile signals level 1b as 9, between level 1 (10) and 1.1 (11).
func h264LevelAtMost(level, limit int) bool {
	if limit == 9 || limit == 10 {
		return level == 10 || level == 9 && limit == 9
	}
	return level > 0 && level <= limit
}

// H264LevelFor is h264LevelFor for callers outside this package.
func H264LevelFor(width, height int, frameRate float64, kbps int) int {
	return h264LevelFor(width, height, frameRate, kbps)
}

// EncodeEquivalentKbps is the rate an encode to targetCodec of a source at
// sourceKbps in sourceCodec needs for the same quality (sourceEquivalentKbps),
// or 0 when the source's rate is unknown.
func EncodeEquivalentKbps(sourceKbps int, sourceCodec, targetCodec string) int {
	return sourceEquivalentKbps(SourceDescriptorV3{BitrateKbps: sourceKbps, VideoCodec: sourceCodec}, targetCodec)
}

// Level 1b follows level 1 despite its smaller identifier. Prefer the
// highest recognized level. For an unrecognized positive limit, stop
// at the preceding level in the table.
func h264DecoderLevelV3(levels []int) int {
	fallback := 0
	for _, level := range slices.Backward(h264Levels) {
		if slices.Contains(levels, level.idc) {
			return level.idc
		}
		if fallback == 0 && containsAtLeastV3(levels, level.idc) {
			fallback = level.idc
		}
	}
	if fallback == 0 && containsAtLeastV3(levels, 1) {
		return 10
	}
	return fallback
}

// h264LevelBitrateKbps is the highest cap whose rate and doubled buffer fit
// the given level; 0 for an unknown level.
func h264LevelBitrateKbps(idc int) int {
	for _, level := range h264Levels {
		if level.idc == idc {
			return min(level.maxHighKbps, level.maxHighCPB/2)
		}
	}
	return 0
}

// h264HighProfileV3 is the profile every H.264 encode here produces.
const h264HighProfileV3 = "high"

// H264EncodeProfile is h264HighProfileV3 for callers outside this package.
const H264EncodeProfile = h264HighProfileV3

// downloadDecoder is the decoder bound a download encode must fit. Zero
// fields are unbounded.
type downloadDecoder struct {
	maxWidth, maxHeight, maxBitrateKbps int
	// maxLevel is the highest H.264 level_idc the decoder lists when its
	// levels are checked.
	maxLevel int
}

// downloadDecodersFor returns the decoders the caps say play an 8-bit
// download in codec. Strict-tier video_decode entries are authoritative and
// prefer hardware decoders, since a download plays back later on the same
// device. A decoder qualifies when it takes the source's frame rate and lists
// the profile the encode produces; as in HLS playback, a platform-attested
// hardware decoder is exempt from the profile and level lists, and a
// level-bound HEVC decoder is skipped because the HEVC recipe does not pin a
// level. If no listed H.264 decoder qualifies, their sizes still bound the
// output, since H.264 is the fallback and a smaller frame is the best the
// encode can offer. Strict caps with no decoder for codec return none.
// Without strict entries the coarse max_resolution ceiling applies.
func downloadDecodersFor(caps ClientCapabilities, codec string, frameRate float64) []downloadDecoder {
	if caps.hasDetailedVideoEvidence() {
		if decoders := strictDownloadDecoders(caps, codec, frameRate, true); len(decoders) > 0 || codec != transcodeCodecH264 {
			return decoders
		}
		return strictDownloadDecoders(caps, codec, frameRate, false)
	}
	if height := resolutionHeightV3(caps.MaxResolution); height > 0 {
		width, _ := dimensionsFromResolutionV3(heightLabel(height))
		return []downloadDecoder{{maxWidth: width, maxHeight: height}}
	}
	return []downloadDecoder{{}}
}

// strictDownloadDecoders lists the strict-tier decoders for codec: the
// hardware ones when any is usable, else the opted-in software ones. With
// qualify set it also applies the frame rate, profile and level rules
// downloadDecodersFor describes.
func strictDownloadDecoders(caps ClientCapabilities, codec string, frameRate float64, qualify bool) []downloadDecoder {
	softwareOptIn := HasFeatureV3(caps.ClientFeatures, FeatureSoftwareVideoDecodeV3)
	outputProfile := h264HighProfileV3
	if codec == transcodeCodecHEVC {
		outputProfile = hevcMainProfileV3
	}
	for _, hardware := range []bool{true, false} {
		// Platform attestation vouches for the platform's hardware decoders only.
		checkLists := caps.VideoEvidence == EvidenceExactV3 || !hardware
		var decoders []downloadDecoder
		for _, decoder := range caps.VideoDecode {
			if decoder.Hardware != hardware || (!hardware && !softwareOptIn) ||
				!strings.EqualFold(decoder.Codec, codec) ||
				(len(decoder.BitDepths) > 0 && !containsIntV3(decoder.BitDepths, 8)) {
				continue
			}
			if qualify && ((decoder.MaxFrameRate > 0 && frameRate > decoder.MaxFrameRate+0.01) ||
				(checkLists && len(decoder.Profiles) > 0 && !videoProfileSupportedV3(codec, outputProfile, decoder.Profiles)) ||
				(codec == transcodeCodecHEVC && len(decoder.Levels) > 0)) {
				continue
			}
			bound := downloadDecoder{maxWidth: decoder.MaxWidth, maxHeight: decoder.MaxHeight, maxBitrateKbps: decoder.MaxBitrateKbps}
			if checkLists && codec == transcodeCodecH264 && len(decoder.Levels) > 0 {
				bound.maxLevel = h264DecoderLevelV3(decoder.Levels)
				// The level also bounds the rate and buffer the encode may use.
				bound.maxBitrateKbps = minPositiveV3(bound.maxBitrateKbps, h264LevelBitrateKbps(bound.maxLevel))
			}
			decoders = append(decoders, bound)
		}
		if len(decoders) > 0 {
			return decoders
		}
	}
	return nil
}

// PrepareFile encodes a single finalized MP4 (with a relocated moov atom via
// -movflags +faststart, enabling clean seek/resume) from opts.InputPath. It
// writes to outputPath+".part" and atomically renames on success so a partial
// file is never observable at outputPath. The call blocks until ffmpeg exits.
// A source that stops being readable partway fails the call when ffmpeg logs
// the error, even though it then exits 0 with a shorter file (see
// ffmpegDemuxErrorLine).
func PrepareFile(ctx context.Context, opts TranscodeOpts, outputPath string) error {
	if outputPath == "" {
		return fmt.Errorf("prepare-file: empty output path")
	}
	opts = normalizeTranscodeOptsContext(ctx, opts)
	if err := validateToneMapOpts(opts); err != nil {
		return fmt.Errorf("prepare-file: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(outputPath), 0o755); err != nil {
		return fmt.Errorf("prepare-file: create output dir: %w", err)
	}
	partPath := outputPath + ".part"
	// A reclaimed job overwrites its own .part; ffmpeg -y handles that, but remove
	// any stale partial first so a failed prior attempt can't be mistaken for output.
	_ = os.Remove(partPath)

	// Resolve a multi-device hw_device list to one concrete GPU for this
	// encode. Run blocks until ffmpeg exits, so the deferred release fires at
	// exactly the process-exit boundary.
	hwDevice, releaseHWDevice := AcquireHWDevice(opts.HWDevice, opts.HWAccel)
	opts.HWDevice = hwDevice
	opts.preparedFileEncode = !strings.EqualFold(opts.TargetCodecVideo, codecCopyV3)
	defer releaseHWDevice()
	var encoderErr error
	opts, encoderErr = resolveHEVCTranscodeEncoder(ctx, opts)
	if encoderErr != nil {
		return fmt.Errorf("prepare-file: %w", encoderErr)
	}
	if opts, encoderErr = resolveVAAPIRateControl(ctx, opts); encoderErr != nil {
		return fmt.Errorf("prepare-file: %w", encoderErr)
	}
	if opts.HWAccel == transcodeHWNone {
		releaseHWDevice()
	}
	if opts, encoderErr = resolveNVENCOverlayCUDAContext(ctx, opts); encoderErr != nil {
		return fmt.Errorf("prepare-file: %w", encoderErr)
	}
	if opts, encoderErr = resolveGPUTextSubtitleContext(ctx, opts); encoderErr != nil {
		return fmt.Errorf("prepare-file: %w", encoderErr)
	}
	opts = resolveBitmapSubtitleFit(opts)
	if opts, encoderErr = resolveHardwareDeinterlace(ctx, opts); encoderErr != nil {
		return fmt.Errorf("prepare-file: %w", encoderErr)
	}
	if opts, encoderErr = resolveSDRCapabilitiesContext(ctx, opts); encoderErr != nil {
		return fmt.Errorf("prepare-file: %w", encoderErr)
	}
	opts.vtOrientation = vtOrientationUnset
	if opts, encoderErr = resolveToneMapSource(ctx, opts); encoderErr != nil {
		return fmt.Errorf("prepare-file: %w", encoderErr)
	}

	logs := newPrepareLogWriter(ctx, opts)
	// wroteOutput records whether the last failed attempt had written any of
	// the artifact. FFmpeg writes the container header only once every encoder
	// has opened, so an attempt that wrote nothing died while starting.
	wroteOutput := false
	runOnce := func(runOpts TranscodeOpts) error {
		args, err := buildPrepareFileArgsContext(ctx, runOpts, partPath)
		if err != nil {
			return fmt.Errorf("prepare-file: %w", err)
		}
		bin := runOpts.FFmpegPath
		if bin == "" {
			bin = ffmpegBinary()
		}

		cmd := fspath.CommandContext(ctx, bin, args...)
		stderr := newBoundedTailBuffer(stderrTailMaxBytes)
		cmd.Stderr = stderr
		if logs != nil {
			logs.setHWAccel(runOpts.HWAccel)
			cmd.Stderr = io.MultiWriter(stderr, logs)
		}
		if slices.Contains(args, "-hwaccel") {
			// Stops a GPU decode FFmpeg's AV1 decoder can't run, as a
			// playback start does (see stopOnHardwareDecodeUnavailable), so
			// the CPU-decode retry below runs without reading the whole input
			// first. It goes after the tail buffer so the exit classifies
			// with the line.
			stop := &ffmpegStderrWriter{ctx: ctx, cmd: cmd, sessionID: runOpts.SessionID}
			cmd.Stderr = io.MultiWriter(cmd.Stderr, stop)
		}
		if runOpts.PrepareProgressSink != nil {
			// Copied video keeps the source's own timing, which the probed
			// average rate can misstate, so a remux reads out_time alone.
			frameRate := runOpts.SourceFrameRate
			if runOpts.AudioOnly || runOpts.TargetCodecVideo == codecCopyV3 {
				frameRate = 0
			}
			cmd.Stdout = newPrepareProgressWriter(runOpts.PrepareProgressSink, runOpts.TotalDuration, frameRate)
		}
		cmd.WaitDelay = 3 * time.Second

		logs.event("ffmpeg process starting", "")
		release := trackEncoder(runOpts, func() {})
		err = cmd.Start()
		if err == nil {
			if niceErr := procgroup.Renice(cmd, prepareFileNice); niceErr != nil {
				slog.DebugContext(ctx, "prepared encode keeps normal priority", "component", "playback", "error", niceErr)
			}
			err = cmd.Wait()
		}
		release()
		logs.flush()
		if before, after, stopped := strings.Cut(stderr.String(), ffmpegDemuxErrorLine); stopped {
			reason, _, _ := strings.Cut(after, "\n")
			reason = strings.TrimSpace(strings.TrimPrefix(reason, ":"))
			readFailed := demuxReadFailed(ctx, before, reason, runOpts.InputPath)
			switch {
			case !readFailed && err == nil:
				slog.WarnContext(ctx, "prepared file ends where ffmpeg could not parse its source",
					"component", "playback", "output", outputPath, "reason", reason)
			case readFailed && err == nil:
				err = errRemuxSourceEndedEarly
			case readFailed:
				err = fmt.Errorf("%w: %w", errRemuxSourceEndedEarly, err)
			}
		}
		if err != nil {
			info, statErr := os.Stat(partPath)
			wroteOutput = statErr == nil && info.Size() > 0
			_ = os.Remove(partPath)
			logs.event("ffmpeg process exit error", formatWaitError(err))
			retained := stderr.String()
			if tail := truncateStderr(retained); tail != "" {
				return classifyGenerationFailure(fmt.Errorf("%w: %w (stderr: %s)", ErrTranscodeFailed, err, tail), runOpts, retained)
			}
			return fmt.Errorf("%w: %w", ErrTranscodeFailed, err)
		}
		logs.event("ffmpeg process exited", "")
		return nil
	}

	// retry answers a failed first attempt, mirroring the transport startup
	// retry. A VideoToolbox encode the hardware cannot perform (e.g. at the
	// artifact's dimensions) retries once in software. A frozen hardware
	// tone-map recipe cannot take that shortcut: changing only HWAccel would
	// drop its conversion graph while still tagging the unconverted output as
	// SDR (StartupRetryHWAccel keeps its backend). A failed overlay_cuda
	// composite is the one retry such a recipe takes: it keeps the executor
	// and moves only the subtitle to the CPU. A source that could not be read
	// takes no retry here: another encoder would read the same source, and the
	// download job makes its own later attempt.
	retry := func(err error) error {
		if errors.Is(err, errRemuxSourceEndedEarly) {
			return err
		}
		if retryAccel := StartupRetryHWAccel(opts); retryAccel != opts.HWAccel {
			slog.WarnContext(ctx, "prepared encode failed; retrying with software encoding",
				"hw_accel", opts.HWAccel, "output", outputPath, "error", err)
			logs.event("retrying with software encoding", "")
			retryOpts := opts
			retryOpts.HWAccel = retryAccel
			return runOnce(retryOpts)
		}
		decodeRetry := NewSoftwareDecodeRetryPipeline(opts, err)
		if !decodeRetry.Enabled() {
			return err
		}
		// The hardware decoder rejected the source, or the GPU subtitle
		// composite failed, so the same command fails again. Take the safer
		// path, then fall back to software, as a playback start does.
		slog.WarnContext(ctx, "prepared encode failed in the hardware decoder; retrying with CPU decoding",
			"hw_accel", opts.HWAccel, "output", outputPath, "error", err)
		logs.event("retrying with CPU decoding", "")
		for {
			err = runOnce(decodeRetry.Current())
			// Only an attempt that died while starting says the hardware
			// path is unusable. One that had written output got past
			// encoder startup, and its failure (a full disk, say) would
			// fail a software encode too.
			if err == nil || ctx.Err() != nil || wroteOutput || errors.Is(err, errRemuxSourceEndedEarly) || !decodeRetry.AdvanceAfterFailure("") {
				return err
			}
			if decodeRetry.Current().HWAccel == transcodeHWNone {
				// A software encode occupies no GPU; don't count it
				// against the device for the rest of the encode.
				releaseHWDevice()
			}
			logs.event("retrying with software encoding", "")
		}
	}

	err := runOnce(opts)
	if err != nil && ctx.Err() == nil && (opts.ToneMapMode != tonemap.ModeHardware || errors.Is(err, ErrGPUCompositeFailed)) {
		err = retry(err)
	}
	if err != nil {
		return err
	}

	if err := syncPreparedFile(partPath); err != nil {
		_ = os.Remove(partPath)
		return fmt.Errorf("prepare-file: sync artifact: %w", err)
	}
	if err := os.Rename(partPath, outputPath); err != nil {
		_ = os.Remove(partPath)
		return fmt.Errorf("prepare-file: finalize artifact: %w", err)
	}
	if err := syncPreparedDirectory(filepath.Dir(outputPath)); err != nil {
		return fmt.Errorf("prepare-file: sync artifact directory: %w", err)
	}
	return nil
}

// ffmpegInvalidData is FFmpeg's text for AVERROR_INVALIDDATA.
const ffmpegInvalidData = "Invalid data found when processing input"

// ffmpegHTTPError starts FFmpeg's texts for an HTTP error status, which a
// relayed input can answer a read with.
const ffmpegHTTPError = "Server returned "

// sourceReadErrors are the errors a read of a source fails with when its disk,
// network share or relay does.
var sourceReadErrors = []syscall.Errno{
	syscall.EIO, syscall.ESTALE, syscall.ETIMEDOUT,
	syscall.ENOTCONN, syscall.ECONNRESET, syscall.ECONNABORTED,
	syscall.EHOSTDOWN, syscall.EHOSTUNREACH, syscall.ENETUNREACH,
	syscall.ENODEV, syscall.ENXIO, syscall.ENOENT, syscall.EACCES, syscall.EBADF,
}

// linuxReadErrors are more of them, as text: not every platform Silo builds for
// has ENODATA (a bad sector) and EREMOTEIO (a fault on an NFS server).
var linuxReadErrors = []string{"No data available", "Remote I/O error"}

// partialFileOffset matches the line FFmpeg's MP4 demuxer logs when it can't
// seek to a position, and captures that position.
var partialFileOffset = regexp.MustCompile(`offset 0x([0-9a-f]+): partial file`)

// demuxReadFailed reports whether a demux error (see ffmpegDemuxErrorLine)
// came from a failed read of the source rather than from its content. reason
// is the error's text, and before what FFmpeg logged ahead of it.
//
// Only known read errors count. FFmpeg's demuxers stop on damaged or
// unsupported content with many other errors, "Cannot allocate memory" for a
// damaged packet size and "Invalid argument" for joined Ogg files among them.
// They stop at the same place every time, so what comes before it is all a
// prepared file can ever hold.
//
// The MP4 demuxer also reports invalid data when a seek fails because the
// source can't be read. The seek's target tells the two apart: only damage or
// a cut-off file points past the end of the source.
//
// Not covered: a read that fails inside a fragment's header can end as invalid
// data with no seek logged, which looks like damage.
func demuxReadFailed(ctx context.Context, before, reason, input string) bool {
	if strings.HasPrefix(reason, ffmpegHTTPError) || slices.Contains(linuxReadErrors, reason) || slices.ContainsFunc(sourceReadErrors, func(e syscall.Errno) bool {
		// Both texts are the C library's, which Go puts in lower case.
		return strings.EqualFold(reason, e.Error())
	}) {
		return true
	}
	seeks := partialFileOffset.FindAllStringSubmatch(before, -1)
	if reason != ffmpegInvalidData || len(seeks) == 0 {
		return false
	}
	target, err := strconv.ParseInt(seeks[len(seeks)-1][1], 16, 64)
	if err != nil {
		// Too large for any file.
		return false
	}
	source, err := fspath.StatContext(ctx, input)
	return err != nil || target < source.Size()
}

func syncPreparedFile(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	return file.Sync()
}

func syncPreparedDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	if err := dir.Sync(); err != nil && runtime.GOOS != directorySyncUnsupportedGOOS {
		return err
	}
	return nil
}

// buildPrepareFileArgsContext constructs single-file ffmpeg args. It mirrors
// buildFFmpegArgs' input/stream/codec/audio/subtitle handling but emits one
// faststart MP4 instead of HLS segments. Full-file output needs no seek or
// segment-boundary keyframes.
func buildPrepareFileArgsContext(ctx context.Context, opts TranscodeOpts, outputPath string) ([]string, error) {
	opts = normalizeTranscodeOptsContext(ctx, opts)
	isVideoCopy := opts.TargetCodecVideo == codecCopyV3
	if !isVideoCopy {
		opts.preparedFileEncode = true
	}
	opts = resolveNVENCOverlayCUDA(opts)
	opts = resolveGPUTextSubtitle(opts)
	opts = resolveSDRCapabilities(opts)
	// Each attempt probes with the job context and its actual decoder.
	// A CPU retry needs geometry that a hardware surface cannot verify.
	opts, err := resolveVideoToolboxSAROrientationContext(ctx, opts)
	if err != nil {
		return nil, err
	}
	isAudioCopy := opts.TargetCodecAudio == codecCopyV3
	if opts.PreparedTracks != nil {
		isAudioCopy = opts.PreparedTracks.AllAudioCopied()
	}

	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error"}
	if opts.PrepareProgressSink != nil {
		// Machine-readable progress on stdout; the output is a file, so stdout
		// is otherwise unused.
		args = append(args, "-progress", "pipe:1", "-nostats")
	}

	if !isVideoCopy {
		args = appendHWAccelArgs(args, opts)
	}
	args = append(args,
		"-fflags", "+genpts+fastseek",
		"-analyzeduration", "3000000",
		"-probesize", "5000000",
	)
	if !fspath.IsRelayed(opts.InputPath) {
		args = append(args, localMediaInputRestrictions()...)
	}
	args = append(args, "-i", opts.InputPath)
	args = append(args, "-map_metadata", "-1", "-map_chapters", "-1")
	if opts.PreparedTracks != nil {
		args = appendPreparedTrackArgs(args, opts)
	} else {
		args = appendStreamSelectionArgs(args, opts)
	}

	if isVideoCopy {
		args = append(args, "-c:v", "copy")
	} else {
		args = appendVideoArgs(args, opts)
		if strings.EqualFold(opts.TargetCodecVideo, transcodeCodecHEVC) {
			// Apple players only open HEVC in MP4 under the hvc1 sample entry;
			// FFmpeg's default hev1 plays elsewhere but not on iOS or tvOS.
			args = append(args, "-tag:v", VideoSampleEntryHVC1)
		}
	}
	if isVideoCopy && !isAudioCopy {
		args = append(args, "-threads", "1", "-filter_threads", "1", "-filter_complex_threads", "1")
	}
	if opts.PreparedTracks == nil {
		args = appendAudioArgs(args, opts)
	}

	if !isVideoCopy {
		args = appendVideoFilterArgs(args, opts)
	}

	// One finalized MP4. +faststart relocates the moov atom in a finalization pass
	// (impossible over a pure pipe) so the file is cleanly seekable and resumable.
	args = append(args, "-movflags", "+faststart", "-f", "mp4", "-y", outputPath)
	return args, nil
}
