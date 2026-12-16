package playback

import (
	"fmt"
	"strconv"
	"strings"
)

// nvencFilterComplexOutput is the label every NVENC filter_complex graph
// gives the frames it hands to the encoder.
const nvencFilterComplexOutput = "[vout]"

// pinNVENCOutputSize ends a CUDA-decoded NVENC graph, built from args[start:],
// at a fixed output size and turns off FFmpeg's automatic output scale.
//
// When the CUDA decoder replaces its frames context mid-stream (a switch
// between 8- and 10-bit HEVC, or a new resolution), FFmpeg rebuilds the graph
// and, to keep the first frame's size, appends a software scale filter. That
// filter cannot take CUDA frames, so FFmpeg exits with "Error reinitializing
// filters!" at the same frame on every restart. -noautoscale leaves it out,
// and the final scale_cuda takes its place on the GPU: every frame reaches the
// encoder at the size it was opened with, even when the new frames have a
// different shape. When the frames already have that size, scale_cuda passes
// them through untouched.
//
// The size needs the catalog's source dimensions. Without them, and on the
// routes this does not cover, FFmpeg keeps its automatic scale: CPU decode,
// where FFmpeg rotates frames by the display matrix the catalog does not
// record, and a software encode, which downloads its frames first.
func pinNVENCOutputSize(args []string, start int, opts TranscodeOpts) []string {
	if opts.HWAccel != transcodeHWNVENC || opts.SoftwareVideoDecode || opts.softwareEncode {
		return args
	}
	width, height, ok := nvencOutputSize(opts)
	if !ok {
		return args
	}
	pin := fmt.Sprintf("scale_cuda=w=%d:h=%d", width, height)
	for i := start; i+1 < len(args); i++ {
		switch args[i] {
		case videoFilterOption:
			if !nvencGraphPinsExactSize(args[i+1], width, height) {
				args[i+1] += "," + pin
			}
		case videoFilterComplexOption:
			graph, found := strings.CutSuffix(args[i+1], nvencFilterComplexOutput)
			if !found {
				return args
			}
			if !nvencGraphPinsExactSize(graph, width, height) {
				args[i+1] = graph + "," + pin + nvencFilterComplexOutput
			}
		default:
			continue
		}
		return append(args, "-noautoscale")
	}
	return args
}

// nvencGraphPinsExactSize reports whether the final filter stage in graph is
// already a CUDA scaler pinned to exact w=width and h=height, so
// pinNVENCOutputSize only needs to emit -noautoscale without appending a
// redundant second scale_cuda stage.
func nvencGraphPinsExactSize(graph string, width, height int) bool {
	stage := graph
	if idx := strings.LastIndexAny(stage, ",;"); idx >= 0 {
		stage = stage[idx+1:]
	}
	for strings.HasPrefix(stage, "[") {
		end := strings.IndexByte(stage, ']')
		if end < 0 {
			break
		}
		stage = stage[end+1:]
	}
	name, paramStr, ok := strings.Cut(stage, "=")
	if !ok || (name != "scale_cuda" && name != siloScaleCUDAFilterName) {
		return false
	}
	wantW := "w=" + strconv.Itoa(width)
	wantH := "h=" + strconv.Itoa(height)
	var hasW, hasH bool
	for part := range strings.SplitSeq(paramStr, ":") {
		switch part {
		case wantW:
			hasW = true
		case wantH:
			hasH = true
		}
	}
	return hasW && hasH
}

// nvencOutputSize returns the size an NVENC graph gives the source's frames:
// the target height with the width FFmpeg's w=-2 derives from the source
// aspect, or the source size when there is no target height. It reports false
// when the source size is unknown or odd, which 4:2:0 output cannot take.
func nvencOutputSize(opts TranscodeOpts) (width, height int, ok bool) {
	sourceWidth, sourceHeight := opts.SourceVideoWidth, opts.SourceVideoHeight
	if sourceWidth <= 0 || sourceHeight <= 0 {
		return 0, 0, false
	}
	if target, scaled := scaleTargetHeight(opts.TargetResolution); scaled {
		// w=-2 rounds height*sourceWidth/sourceHeight to the nearest even
		// width, rounding halves up, as FFmpeg's av_rescale does.
		return (target*sourceWidth + sourceHeight) / (2 * sourceHeight) * 2, target, true
	}
	if sourceWidth%2 != 0 || sourceHeight%2 != 0 {
		return 0, 0, false
	}
	return sourceWidth, sourceHeight, true
}
