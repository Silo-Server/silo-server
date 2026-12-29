package playback

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/mediaprobe"
)

const (
	// minPlausibleVideoToolboxSAR and maxPlausibleVideoToolboxSAR match the
	// 1:4..4:1 plausibility range used by mediasample so corrupt container
	// metadata never injects an absurd pixel aspect ratio into the H.264 VUI.
	minPlausibleVideoToolboxSAR = 0.25
	maxPlausibleVideoToolboxSAR = 4.0

	// squarePixelSARTolerance leaves square-pixel sources (including common
	// rounded display ratios such as 2.39:1 on 1920x804) untouched so
	// h264_metadata runs only on genuinely anamorphic inputs.
	squarePixelSARTolerance = 0.01

	// vtVerifiedSARTolerance allows minor catalog/scaler rounding (e.g. 2.35:1
	// vs 40:17 or legacy 588 vs 586 width rounding) while rejecting orientation
	// or canvas-rotation SAR mismatches such as 9:20 vs 45:64 or 64:45.
	vtVerifiedSARTolerance = 0.02

	// maxH264SARComponent is the 16-bit unsigned range of H.264 VUI
	// Extended_SAR (sar_width and sar_height).
	maxH264SARComponent = 65535

	maxAspectRatioTermLen = 32

	maxVTOrientationCacheEntries = 256
)

// vtSourceOrientation records whether an anamorphic source carries a display
// rotation that swaps coded axes when FFmpeg autorotates decoded frames.
// Derived at runtime on every start or seek restart, never frozen into recipe
// cards or stream tokens.
type vtSourceOrientation uint8

const (
	vtOrientationUnset vtSourceOrientation = iota
	vtOrientationUnrotated
	vtOrientationQuarterTurn
	vtOrientationUncertain
)

type vtOrientationCacheKey struct {
	ffprobePath    string
	inputPath      string
	revision       string
	seekMillis     int64
	targetHeight   int
	hardwareDecode bool
	preparedFile   bool
}

type vtOrientationCacheEntry struct {
	orientation      vtSourceOrientation
	width            int
	height           int
	frameMatrix      bool
	geometryVerified bool
	actualOutW       int
	actualOutH       int
	actualSARNum     int64
	actualSARDen     int64
}

var (
	vtOrientationCacheMu sync.RWMutex
	vtOrientationCache   = map[vtOrientationCacheKey]vtOrientationCacheEntry{}

	ffmpegOutputDimsRe = regexp.MustCompile(`(?:^|,\s*)(\d+)x(\d+)(?:\s|\[|,|$)`)
	ffmpegOutputSARRe  = regexp.MustCompile(`(?:^|[\s\[,])SAR\s+(\d+):(\d+)(?:[\s\],]|$)`)

	// probeVideoToolboxSourceOrientation is the runtime orientation probe seam;
	// tests replace it when building args for synthetic non-existent paths.
	probeVideoToolboxSourceOrientation = probeVideoToolboxSourceOrientationFFprobe
)

// videoToolboxDecodesHardwareSurface reports whether appendHWAccelArgs asks
// FFmpeg to keep decoded frames on videotoolbox_vld hardware surfaces. When
// false, FFmpeg decodes to system memory and autorotates frames by any display
// matrix before -vf runs.
func videoToolboxDecodesHardwareSurface(opts TranscodeOpts) bool {
	if opts.HWAccel != transcodeHWVideoToolbox || opts.SoftwareVideoDecode || opts.gpuDecodeFailed {
		return false
	}
	if RequiresSoftwareVideoDecode(opts.SourceVideoCodec, opts.SourceVideoProfile, opts.SourceVideoBitDepth) {
		return false
	}
	return videoToolboxUsesHardwareSurface(opts)
}

func videoToolboxExpectedOutputDimensions(opts TranscodeOpts) (outW, outH int) {
	effW, effH := opts.SourceVideoWidth, opts.SourceVideoHeight
	if opts.vtOrientation == vtOrientationQuarterTurn && !videoToolboxDecodesHardwareSurface(opts) {
		effW, effH = opts.SourceVideoHeight, opts.SourceVideoWidth
	}
	outW, outH = effW, effH
	if targetHeight, scaled := scaleTargetHeight(opts.TargetResolution); scaled && effW > 0 && effH > 0 {
		outH = targetHeight
		outW = max(2, scaledEvenWidth(effW, effH, targetHeight))
	}
	return outW, outH
}

// videoToolboxEmittedGeometry returns the effective post-orientation coded
// output size, generated SAR bitstream filter, orientation, and uncertainty
// flag for an anamorphic h264_videotoolbox encode, so restart cleanup detects
// geometry, SAR, or unverified-orientation changes between generations without
// affecting square-pixel sources, other codecs, or other backends.
func videoToolboxEmittedGeometry(opts TranscodeOpts) (outW, outH int, sarBSF string, orientation vtSourceOrientation, uncertain bool) {
	if opts.softwareEncode || effectiveTargetVideoCodec(opts) != transcodeCodecH264 ||
		!strings.EqualFold(strings.TrimSpace(opts.HWAccel), transcodeHWVideoToolbox) {
		return 0, 0, "", vtOrientationUnset, false
	}
	if _, ok := parsePlausibleAnamorphicDAR(opts); !ok {
		return 0, 0, "", vtOrientationUnset, false
	}
	if opts.vtOrientation != vtOrientationUnrotated && opts.vtOrientation != vtOrientationQuarterTurn {
		return 0, 0, "", vtOrientationUncertain, true
	}
	outW, outH = videoToolboxExpectedOutputDimensions(opts)
	return outW, outH, videoToolboxH264SARBitstreamFilter(opts), opts.vtOrientation, false
}

// shouldCleanInheritedOutputForReconstruct reports whether a reconstructed
// session may inherit on-disk encoded segments whose VideoToolbox SAR or
// orientation recipe cannot be verified from memory. Unrelated reconstructions
// (square-pixel sources, copy/non-H.264 targets, and non-VideoToolbox backends)
// keep inherited output intact.
func shouldCleanInheritedOutputForReconstruct(opts TranscodeOpts) bool {
	if !opts.Reconstructed {
		return false
	}
	if effectiveTargetVideoCodec(opts) != transcodeCodecH264 {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(opts.HWAccel), transcodeHWVideoToolbox) {
		return false
	}
	_, anamorphic := parsePlausibleAnamorphicDAR(opts)
	return anamorphic
}

func needsVideoToolboxSAROrientationProbe(opts TranscodeOpts) bool {
	if opts.vtOrientation != vtOrientationUnset || opts.softwareEncode {
		return false
	}
	if opts.HWAccel != transcodeHWVideoToolbox || effectiveTargetVideoCodec(opts) != transcodeCodecH264 {
		return false
	}
	_, ok := parsePlausibleAnamorphicDAR(opts)
	return ok
}

// resolveVideoToolboxSAROrientationContext checks the source's display matrix
// at opts.SeekSeconds for anamorphic h264_videotoolbox encodes so quarter-turn
// autorotation uses the rotated post-scale SAR and uncertain orientation safely
// omits the bitstream filter instead of injecting an inverted SAR.
func resolveVideoToolboxSAROrientationContext(ctx context.Context, opts TranscodeOpts) (TranscodeOpts, error) {
	// Prepared retries can keep the encoder but switch to CPU decode.
	// Revalidate the frame geometry only when leaving hardware surfaces.
	if opts.vtOrientationFromSurface && !videoToolboxDecodesHardwareSurface(opts) {
		opts.vtOrientation = vtOrientationUnset
		opts.vtOrientationFromSurface = false
	}
	if !needsVideoToolboxSAROrientationProbe(opts) {
		return opts, nil
	}
	if err := ctx.Err(); err != nil {
		return opts, err
	}
	orientation, err := probeVideoToolboxSourceOrientation(ctx, opts)
	if ctx.Err() != nil {
		return opts, ctx.Err()
	}
	if err != nil || orientation == vtOrientationUnset {
		// An optional probe failure disables the SAR override for this run.
		orientation = vtOrientationUncertain
	}
	opts.vtOrientation = orientation
	opts.vtOrientationFromSurface = videoToolboxDecodesHardwareSurface(opts)
	return opts, nil
}

// resolveVideoToolboxSAROrientation fills opts.vtOrientation lazily when
// buildFFmpegArgs or buildPrepareFileArgs is invoked directly without an
// earlier StartTranscode/PrepareFile resolution step.
func resolveVideoToolboxSAROrientation(opts TranscodeOpts) TranscodeOpts {
	resolved, _ := resolveVideoToolboxSAROrientationContext(context.Background(), opts)
	return resolved
}

func normalizedOrientationSeekMillis(seekSeconds float64) int64 {
	if math.IsNaN(seekSeconds) || math.IsInf(seekSeconds, 0) || seekSeconds <= 0 {
		return 0
	}
	return int64(math.Round(seekSeconds * 1000))
}

func orientationReadInterval(seekMillis int64) string {
	if seekMillis <= 0 {
		return "%+#1"
	}
	// "+" makes the seek relative to the file's start time, like ffmpeg -ss.
	return fmt.Sprintf("+%.3f%%+#1", float64(seekMillis)/1000.0)
}

func probeVideoToolboxSourceOrientationFFprobe(ctx context.Context, opts TranscodeOpts) (vtSourceOrientation, error) {
	inputPath := strings.TrimSpace(opts.InputPath)
	if inputPath == "" {
		return vtOrientationUncertain, nil
	}
	if err := ctx.Err(); err != nil {
		return vtOrientationUncertain, err
	}
	ffmpegPath := ResolveFFmpegPath(opts.FFmpegPath)
	ffprobePath := mediaprobe.FFprobePathFromFFmpeg(ffmpegPath)
	seekMillis := normalizedOrientationSeekMillis(opts.SeekSeconds)
	hwDecode := videoToolboxDecodesHardwareSurface(opts)
	targetHeight := 0
	if sourceNeedsScale(opts) {
		targetHeight, _ = scaleTargetHeight(opts.TargetResolution)
	}

	probeCtx, cancel := context.WithTimeout(ctx, hwProbeCommandTimeout)
	defer cancel()

	var cacheKey vtOrientationCacheKey
	revision, revErr := copySeekRevision(probeCtx, inputPath)
	if ctx.Err() != nil {
		return vtOrientationUncertain, ctx.Err()
	}
	if revErr == nil && revision != "" {
		cacheKey = vtOrientationCacheKey{
			ffprobePath:    ffprobePath,
			inputPath:      inputPath,
			revision:       revision,
			seekMillis:     seekMillis,
			targetHeight:   targetHeight,
			hardwareDecode: hwDecode,
			preparedFile:   opts.preparedFileEncode,
		}
		vtOrientationCacheMu.RLock()
		cached, ok := vtOrientationCache[cacheKey]
		vtOrientationCacheMu.RUnlock()
		if ok {
			return applyVideoToolboxOrientationEntry(cached, opts), nil
		}
	}

	args := make([]string, 0, 20)
	if !fspath.IsRelayed(inputPath) {
		args = append(args, localMediaInputRestrictions()...)
	}
	args = append(args,
		"-v", "error",
		"-threads", "1",
		"-select_streams", "V:0",
		"-read_intervals", orientationReadInterval(seekMillis),
		"-show_entries", "stream=width,height:stream_tags=rotate:stream_side_data=side_data_type,rotation:frame_side_data=side_data_type,rotation",
		"-of", "json",
		"-i", inputPath,
	)
	data, err := fspath.CommandContext(probeCtx, ffprobePath, args...).Output()
	if err != nil {
		return vtOrientationUncertain, err
	}
	entry := classifyVideoToolboxOrientationProbe(data)
	// When system-memory decode seeks or encounters a display matrix (including
	// mid-stream H.264 SEI with B-frames), ffprobe +seek%+#1 can land on a
	// different orientation than FFmpeg's filtergraph initialization. Verify
	// the actual 1-frame output geometry and SAR with FFmpeg before emitting an
	// override so mismatches safely omit -bsf:v.
	if (entry.orientation == vtOrientationUnrotated || entry.orientation == vtOrientationQuarterTurn) &&
		!hwDecode && (seekMillis > 0 || entry.orientation == vtOrientationQuarterTurn || entry.frameMatrix) {
		outW, outH, sarNum, sarDen, geoOK, geoErr := probeVideoToolboxFFmpegOutputGeometry(probeCtx, ffmpegPath, opts, seekMillis, targetHeight)
		if ctx.Err() != nil {
			return vtOrientationUncertain, ctx.Err()
		}
		if geoErr != nil || !geoOK {
			return vtOrientationUncertain, geoErr
		}
		entry.geometryVerified = true
		entry.actualOutW = outW
		entry.actualOutH = outH
		entry.actualSARNum = sarNum
		entry.actualSARDen = sarDen
	}
	if cacheKey.revision != "" &&
		(entry.orientation == vtOrientationUnrotated || entry.orientation == vtOrientationQuarterTurn) &&
		entry.width > 0 && entry.height > 0 {
		vtOrientationCacheMu.Lock()
		if len(vtOrientationCache) >= maxVTOrientationCacheEntries {
			clear(vtOrientationCache)
		}
		vtOrientationCache[cacheKey] = entry
		vtOrientationCacheMu.Unlock()
	}
	return applyVideoToolboxOrientationEntry(entry, opts), nil
}

func probeVideoToolboxFFmpegOutputGeometry(
	ctx context.Context,
	ffmpegPath string,
	opts TranscodeOpts,
	seekMillis int64,
	targetHeight int,
) (outW, outH int, sarNum, sarDen int64, ok bool, err error) {
	inputPath := strings.TrimSpace(opts.InputPath)
	analyzeDuration, probeSize := "3000000", "5000000"
	if !opts.preparedFileEncode {
		analyzeDuration, probeSize = inputProbeBudget(inputPath, opts.copyGroupPrefix != "")
	}

	args := make([]string, 0, 32)
	args = append(args,
		"-nostdin",
		"-hide_banner",
		"-loglevel", "info",
		"-fflags", "+genpts+fastseek",
		"-analyzeduration", analyzeDuration,
		"-probesize", probeSize,
		"-threads", "1",
	)
	if !opts.preparedFileEncode && seekMillis > 0 {
		args = append(args, "-ss", fmt.Sprintf("%.3f", float64(seekMillis)/1000.0))
	}
	if !fspath.IsRelayed(inputPath) {
		args = append(args, localMediaInputRestrictions()...)
	}
	args = append(args,
		"-i", inputPath,
		"-map", "0:V:0",
		"-an", "-sn", "-dn",
	)
	if !opts.preparedFileEncode {
		negativeTS := "disabled"
		if videoUsesFMP4(opts) {
			negativeTS = "make_non_negative"
		}
		args = append(args, "-copyts", "-avoid_negative_ts", negativeTS)
	}
	if targetHeight > 0 {
		args = append(args, "-vf", fmt.Sprintf("scale=-2:%d", targetHeight))
	}
	args = append(args, "-frames:v", "1", "-f", "null", "-")

	out, err := fspath.CommandContext(ctx, ffmpegPath, args...).CombinedOutput()
	if err != nil {
		return 0, 0, 0, 0, false, err
	}
	outW, outH, sarNum, sarDen, ok = parseFFmpegNullOutputGeometry(out)
	return outW, outH, sarNum, sarDen, ok, nil
}

func parseFFmpegNullOutputGeometry(output []byte) (outW, outH int, sarNum, sarDen int64, ok bool) {
	inOutput := false
	for _, rawLine := range strings.Split(string(output), "\n") {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "Output #0") {
			inOutput = true
			continue
		}
		if !inOutput || !strings.HasPrefix(line, "Stream #0:") {
			continue
		}
		_, afterVideo, found := strings.Cut(line, "Video:")
		if !found {
			continue
		}
		dims := ffmpegOutputDimsRe.FindStringSubmatch(afterVideo)
		if len(dims) != 3 {
			continue
		}
		w, errW := strconv.Atoi(dims[1])
		h, errH := strconv.Atoi(dims[2])
		if errW != nil || errH != nil || w <= 0 || h <= 0 {
			continue
		}
		if sar := ffmpegOutputSARRe.FindStringSubmatch(afterVideo); len(sar) == 3 {
			n, errN := strconv.ParseInt(sar[1], 10, 64)
			d, errD := strconv.ParseInt(sar[2], 10, 64)
			if errN == nil && errD == nil && n > 0 && d > 0 {
				sarNum, sarDen = n, d
			}
		}
		return w, h, sarNum, sarDen, true
	}
	return 0, 0, 0, 0, false
}

func applyVideoToolboxOrientationEntry(entry vtOrientationCacheEntry, opts TranscodeOpts) vtSourceOrientation {
	orient := applyExpectedDimensions(entry, opts.SourceVideoWidth, opts.SourceVideoHeight)
	if orient != vtOrientationUnrotated && orient != vtOrientationQuarterTurn {
		return vtOrientationUncertain
	}
	if !entry.geometryVerified {
		return orient
	}
	if entry.actualOutW <= 0 || entry.actualOutH <= 0 {
		return vtOrientationUncertain
	}
	probeOpts := opts
	probeOpts.vtOrientation = orient
	expW, expH := videoToolboxExpectedOutputDimensions(probeOpts)
	if expW <= 0 || expH <= 0 || entry.actualOutH != expH || absInt(entry.actualOutW-expW) > 2 {
		return vtOrientationUncertain
	}
	if entry.actualSARNum > 0 && entry.actualSARDen > 0 {
		expSARNum, expSARDen, ok := videoToolboxH264OutputSAR(probeOpts)
		if !ok {
			return vtOrientationUncertain
		}
		actualSAR := float64(entry.actualSARNum) / float64(entry.actualSARDen)
		expectedSAR := float64(expSARNum) / float64(expSARDen)
		if math.Abs(actualSAR-expectedSAR)/expectedSAR > vtVerifiedSARTolerance {
			return vtOrientationUncertain
		}
	}
	return orient
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

type vtOrientationProbeOutput struct {
	Streams []vtOrientationProbeStream `json:"streams"`
	Frames  []vtOrientationProbeFrame  `json:"frames"`
}

type vtOrientationProbeStream struct {
	Width        int                     `json:"width"`
	Height       int                     `json:"height"`
	Tags         map[string]string       `json:"tags"`
	SideDataList []vtOrientationSideData `json:"side_data_list"`
}

type vtOrientationProbeFrame struct {
	SideDataList []vtOrientationSideData `json:"side_data_list"`
}

type vtOrientationSideData struct {
	SideDataType string          `json:"side_data_type"`
	Rotation     json.RawMessage `json:"rotation"`
}

// classifyVideoToolboxOrientation determines from ffprobe JSON whether the
// primary video stream is unrotated (0°/±180°), quarter-turn rotated
// (±90°/±270°), or uncertain (missing frame, stale coded dimensions,
// tag-only rotation without a display matrix, non-90° rotation, or conflicting
// display matrices).
func classifyVideoToolboxOrientation(data []byte, sourceWidth, sourceHeight int) vtSourceOrientation {
	return applyExpectedDimensions(classifyVideoToolboxOrientationProbe(data), sourceWidth, sourceHeight)
}

func applyExpectedDimensions(entry vtOrientationCacheEntry, expectedWidth, expectedHeight int) vtSourceOrientation {
	if entry.orientation != vtOrientationUnrotated && entry.orientation != vtOrientationQuarterTurn {
		return vtOrientationUncertain
	}
	if entry.width <= 0 || entry.height <= 0 {
		return vtOrientationUncertain
	}
	if expectedWidth > 0 && expectedHeight > 0 && (entry.width != expectedWidth || entry.height != expectedHeight) {
		return vtOrientationUncertain
	}
	return entry.orientation
}

func classifyVideoToolboxOrientationProbe(data []byte) vtOrientationCacheEntry {
	var parsed vtOrientationProbeOutput
	if err := json.Unmarshal(data, &parsed); err != nil || len(parsed.Streams) != 1 || len(parsed.Frames) == 0 {
		return vtOrientationCacheEntry{orientation: vtOrientationUncertain}
	}
	stream := parsed.Streams[0]
	if stream.Width <= 0 || stream.Height <= 0 {
		return vtOrientationCacheEntry{orientation: vtOrientationUncertain}
	}

	seenMatrix := false
	matrixClass := vtOrientationUnrotated
	checkSideData := func(list []vtOrientationSideData) (found bool, ok bool) {
		for _, sd := range list {
			if !isDisplayMatrixSideData(sd.SideDataType) {
				continue
			}
			deg, degOK := parseJSONRotationDegrees(sd.Rotation)
			if !degOK {
				return found, false
			}
			class := classifyRotationDegrees(deg)
			if class == vtOrientationUncertain {
				return found, false
			}
			if seenMatrix && matrixClass != class {
				return found, false
			}
			matrixClass = class
			seenMatrix = true
			found = true
		}
		return found, true
	}
	streamHasMatrix, streamOK := checkSideData(stream.SideDataList)
	frameHasMatrix, frameOK := checkSideData(parsed.Frames[0].SideDataList)
	if !streamOK || !frameOK {
		return vtOrientationCacheEntry{orientation: vtOrientationUncertain, width: stream.Width, height: stream.Height}
	}

	for k, v := range stream.Tags {
		if !strings.EqualFold(k, "rotate") {
			continue
		}
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			continue
		}
		// Containers such as Matroska can carry a plain ROTATE metadata tag
		// without a Display Matrix; FFmpeg does not autorotate from that tag
		// alone, so treat tag-only rotation as uncertain.
		if !seenMatrix {
			return vtOrientationCacheEntry{orientation: vtOrientationUncertain, width: stream.Width, height: stream.Height}
		}
		deg, err := strconv.ParseFloat(trimmed, 64)
		if err != nil {
			return vtOrientationCacheEntry{orientation: vtOrientationUncertain, width: stream.Width, height: stream.Height}
		}
		tagClass := classifyRotationDegrees(deg)
		if tagClass == vtOrientationUncertain || matrixClass != tagClass {
			return vtOrientationCacheEntry{orientation: vtOrientationUncertain, width: stream.Width, height: stream.Height}
		}
	}

	orientation := vtOrientationUnrotated
	if seenMatrix {
		orientation = matrixClass
	}
	return vtOrientationCacheEntry{
		orientation: orientation,
		width:       stream.Width,
		height:      stream.Height,
		frameMatrix: frameHasMatrix && !streamHasMatrix,
	}
}

func isDisplayMatrixSideData(sideDataType string) bool {
	return strings.EqualFold(sideDataType, "Display Matrix") || strings.EqualFold(sideDataType, "3x3 displaymatrix")
}

func parseJSONRotationDegrees(raw json.RawMessage) (float64, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return 0, false
	}
	trimmed = strings.Trim(trimmed, "\"")
	deg, err := strconv.ParseFloat(strings.TrimSpace(trimmed), 64)
	if err != nil || math.IsNaN(deg) || math.IsInf(deg, 0) {
		return 0, false
	}
	return deg, true
}

func classifyRotationDegrees(deg float64) vtSourceOrientation {
	if math.IsNaN(deg) || math.IsInf(deg, 0) {
		return vtOrientationUncertain
	}
	rem := math.Abs(math.Remainder(deg, 180))
	if rem < 0.01 {
		return vtOrientationUnrotated
	}
	if math.Abs(rem-90) < 0.01 {
		return vtOrientationQuarterTurn
	}
	return vtOrientationUncertain
}

// videoToolboxH264SARBitstreamFilter returns an h264_metadata bitstream filter
// that restores the output sample aspect ratio for anamorphic h264_videotoolbox
// encodes. VideoToolbox omits the H.264 VUI SAR on macOS, so MPEG-TS segments
// carry no pixel aspect ratio and players stretch non-square-pixel video.
// Returns "" for square-pixel sources, unknown/unparseable aspect ratios,
// implausible metadata, or uncertain display rotation.
func videoToolboxH264SARBitstreamFilter(opts TranscodeOpts) string {
	num, den, ok := videoToolboxH264OutputSAR(opts)
	if !ok {
		return ""
	}
	return fmt.Sprintf("h264_metadata=sample_aspect_ratio=%d/%d", num, den)
}

// appendVideoBitstreamFilter attaches filter to -bsf:v, merging into an
// existing -bsf:v option with a comma because FFmpeg honors only the last
// -bsf:v flag on a stream.
func appendVideoBitstreamFilter(args []string, filter string) []string {
	if filter == "" {
		return args
	}
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-bsf:v" {
			if args[i+1] == "" {
				args[i+1] = filter
			} else {
				args[i+1] += "," + filter
			}
			return args
		}
	}
	return append(args, "-bsf:v", filter)
}

func parsePlausibleAnamorphicDAR(opts TranscodeOpts) (*big.Rat, bool) {
	if opts.SourceVideoWidth <= 0 || opts.SourceVideoHeight <= 0 {
		return nil, false
	}
	dar, ok := parseAspectRatioRational(opts.SourceVideoAspectRatio)
	if !ok {
		return nil, false
	}
	sourceSAR := new(big.Rat).Mul(dar, big.NewRat(int64(opts.SourceVideoHeight), int64(opts.SourceVideoWidth)))
	sourceSARFloat, _ := sourceSAR.Float64()
	if !isPlausibleAnamorphicSAR(sourceSARFloat) {
		return nil, false
	}
	return dar, true
}

// videoToolboxH264OutputSAR derives the encoded stream's sample aspect ratio
// from the catalog display aspect ratio, verified orientation, and post-scale
// coded dimensions (DAR * outHeight / outWidth), reduced to H.264's 16-bit
// Extended_SAR bounds.
func videoToolboxH264OutputSAR(opts TranscodeOpts) (num, den int64, ok bool) {
	dar, ok := parsePlausibleAnamorphicDAR(opts)
	if !ok {
		return 0, 0, false
	}

	effW, effH := opts.SourceVideoWidth, opts.SourceVideoHeight
	effDAR := dar
	switch opts.vtOrientation {
	case vtOrientationUnrotated:
	case vtOrientationQuarterTurn:
		// System-memory decode autorotates ±90°/±270° sources before -vf,
		// swapping coded axes and inverting DAR/SAR. When frames remain on
		// videotoolbox_vld hardware surfaces, omit the override rather than
		// risking an inverted SAR if hardware autorotation differs.
		if videoToolboxDecodesHardwareSurface(opts) {
			return 0, 0, false
		}
		effW, effH = opts.SourceVideoHeight, opts.SourceVideoWidth
		effDAR = new(big.Rat).Inv(dar)
	default:
		return 0, 0, false
	}

	outW, outH := effW, effH
	if targetHeight, scaled := scaleTargetHeight(opts.TargetResolution); scaled {
		outH = targetHeight
		outW = max(2, scaledEvenWidth(effW, effH, targetHeight))
	}

	outputSAR := new(big.Rat).Mul(effDAR, big.NewRat(int64(outH), int64(outW)))
	num, den, ok = reducePositiveRational(outputSAR, maxH264SARComponent)
	if !ok || num <= 0 || den <= 0 || num == den {
		return 0, 0, false
	}
	return num, den, true
}

func isPlausibleAnamorphicSAR(sar float64) bool {
	if math.IsNaN(sar) || math.IsInf(sar, 0) {
		return false
	}
	if sar < minPlausibleVideoToolboxSAR || sar > maxPlausibleVideoToolboxSAR {
		return false
	}
	return math.Abs(sar-1.0) > squarePixelSARTolerance
}

// parseAspectRatioRational parses a display aspect ratio such as "40:17",
// "16:9", or "2.35:1" into a positive exact rational.
func parseAspectRatioRational(raw string) (*big.Rat, bool) {
	a, b, ok := strings.Cut(strings.TrimSpace(raw), ":")
	if !ok || strings.Contains(b, ":") {
		return nil, false
	}
	num, ok := parsePositiveDecimalRational(a)
	if !ok {
		return nil, false
	}
	den, ok := parsePositiveDecimalRational(b)
	if !ok {
		return nil, false
	}
	return new(big.Rat).Quo(num, den), true
}

func parsePositiveDecimalRational(raw string) (*big.Rat, bool) {
	s := strings.TrimSpace(raw)
	if len(s) == 0 || len(s) > maxAspectRatioTermLen {
		return nil, false
	}
	dots := 0
	digits := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			digits++
		case c == '.':
			dots++
			if dots > 1 {
				return nil, false
			}
		default:
			return nil, false
		}
	}
	if digits == 0 {
		return nil, false
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok || r.Sign() <= 0 {
		return nil, false
	}
	return r, true
}

// reducePositiveRational approximates a positive rational with numerator and
// denominator bounded by maxVal using continued-fraction convergents and the
// best fitting semi-convergent (matching FFmpeg's av_reduce).
func reducePositiveRational(r *big.Rat, maxVal int64) (int64, int64, bool) {
	if r == nil || r.Sign() <= 0 || maxVal < 1 {
		return 0, 0, false
	}
	p := new(big.Int).Set(r.Num())
	q := new(big.Int).Set(r.Denom())
	limit := big.NewInt(maxVal)
	if p.Cmp(limit) <= 0 && q.Cmp(limit) <= 0 {
		return p.Int64(), q.Int64(), true
	}

	a0P, a0Q := big.NewInt(0), big.NewInt(1)
	a1P, a1Q := big.NewInt(1), big.NewInt(0)
	remP, remQ := new(big.Int).Set(p), new(big.Int).Set(q)
	quot := new(big.Int)

	for remQ.Sign() > 0 {
		nextRem := new(big.Int)
		quot.QuoRem(remP, remQ, nextRem)
		nextP := new(big.Int).Add(new(big.Int).Mul(quot, a1P), a0P)
		nextQ := new(big.Int).Add(new(big.Int).Mul(quot, a1Q), a0Q)
		if nextP.Cmp(limit) > 0 || nextQ.Cmp(limit) > 0 {
			k := new(big.Int).Set(quot)
			if a1P.Sign() > 0 {
				kp := new(big.Int).Quo(new(big.Int).Sub(limit, a0P), a1P)
				if kp.Cmp(k) < 0 {
					k = kp
				}
			}
			if a1Q.Sign() > 0 {
				kq := new(big.Int).Quo(new(big.Int).Sub(limit, a0Q), a1Q)
				if kq.Cmp(k) < 0 {
					k = kq
				}
			}
			bestP, bestQ := a1P, a1Q
			if k.Sign() > 0 {
				semiP := new(big.Int).Add(new(big.Int).Mul(k, a1P), a0P)
				semiQ := new(big.Int).Add(new(big.Int).Mul(k, a1Q), a0Q)
				if semiP.Sign() > 0 && semiQ.Sign() > 0 {
					if bestP.Sign() == 0 || bestQ.Sign() == 0 || rationalCloser(r, semiP, semiQ, bestP, bestQ) {
						bestP, bestQ = semiP, semiQ
					}
				}
			}
			if bestP.Sign() <= 0 || bestQ.Sign() <= 0 || bestP.Cmp(limit) > 0 || bestQ.Cmp(limit) > 0 {
				return 0, 0, false
			}
			return bestP.Int64(), bestQ.Int64(), true
		}
		a0P, a0Q = a1P, a1Q
		a1P, a1Q = nextP, nextQ
		remP, remQ = remQ, nextRem
	}
	if a1P.Sign() <= 0 || a1Q.Sign() <= 0 || a1P.Cmp(limit) > 0 || a1Q.Cmp(limit) > 0 {
		return 0, 0, false
	}
	return a1P.Int64(), a1Q.Int64(), true
}

func rationalCloser(target *big.Rat, p1, q1, p2, q2 *big.Int) bool {
	c1 := new(big.Rat).SetFrac(p1, q1)
	c2 := new(big.Rat).SetFrac(p2, q2)
	d1 := new(big.Rat).Sub(target, c1)
	d1.Abs(d1)
	d2 := new(big.Rat).Sub(target, c2)
	d2.Abs(d2)
	return d1.Cmp(d2) < 0
}
