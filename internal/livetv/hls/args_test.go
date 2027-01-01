package hls

import (
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/internal/mpegts"
)

// FFmpeg's only input is standard input. It may open no other protocol, and every path in
// it is the epoch directory's or a render device.
func TestFFmpegArgumentsNameNothingButThePipeAndTheEpoch(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ingest1", "r1", "1")
	plans := []livetv.RenditionPlan{
		copyPlan(),
		{VideoCodec: codecH264, Width: 1920, Height: 1080, FrameRate: 29.97, Deinterlace: true, VideoBitrate: 8_000_000, AudioCodec: codecAAC, AudioChannels: 2, AudioBitrate: AudioBitrate},
		{VideoCodec: codecH264, Width: 720, Height: 576},
	}
	for _, plan := range plans {
		for _, backend := range []string{BackendNone, BackendNVENC, BackendQSV, BackendVAAPI, BackendVideoToolbox} {
			args := ffmpegArgs(plan, livetv.StreamInfo{}, Encoder{Backend: backend, Device: "/dev/dri/renderD129"}, "", 1, dir)
			inputs := 0
			for i, arg := range args {
				if arg == "-i" {
					inputs++
					if args[i+1] != "pipe:0" {
						t.Fatalf("input %q", args[i+1])
					}
				}
				if strings.Contains(arg, "://") {
					t.Fatalf("%s: an address in the arguments: %q", backend, arg)
				}
				if strings.Contains(arg, "/") && !strings.HasPrefix(arg, dir+string(filepath.Separator)) &&
					!strings.Contains(arg, "/dev/dri/") && !strings.HasPrefix(arg, "expr:") {
					t.Fatalf("%s: a path outside the epoch: %q", backend, arg)
				}
			}
			whitelist := slices.Index(args, "-protocol_whitelist")
			if inputs != 1 || whitelist < 0 || args[whitelist+1] != "pipe" || whitelist > slices.Index(args, "-i") {
				t.Fatalf("%s: the input is not standard input alone: %q", backend, args)
			}
			if plan.VideoCopy != slices.Contains(args, "copy") {
				t.Fatalf("%s: copy %t but %q", backend, plan.VideoCopy, args)
			}
			if plan.AudioCodec == "" && slices.Contains(args, "0:a:0?") {
				t.Fatalf("%s: audio mapped for a plan without it", backend)
			}
			// The epoch rides through only what FFmpeg rebases, so FFmpeg is
			// told where that starts, before its input.
			threshold := slices.Index(args, "-dts_delta_threshold")
			if threshold < 0 || threshold > slices.Index(args, "-i") || args[threshold+1] != strconv.Itoa(dtsDeltaThreshold) ||
				rebasedAhead <= dtsDeltaThreshold {
				t.Fatalf("%s: rebase threshold %q against a ride-through past %d s", backend, args, rebasedAhead)
			}
		}
	}
}

// A source that changes its picture size mid-stream (an ad splice, a program
// change) makes FFmpeg rebuild the filter graph, and FFmpeg then puts its own
// software scaler after the last filter to keep the first output size. After
// hwupload that last filter carries VAAPI or QSV frames, which a software
// scaler cannot take, so the rendition dies (measured on Intel Arc with both
// encoders: "Impossible to convert between the formats ... 'auto_scale_0'").
// The graph already scales to the planned size before the upload, so those
// encoders are told not to add a scaler. The other encoders take software
// frames and keep FFmpeg's default.
func TestHardwareUploadEncodesAddNoScalerAfterTheUpload(t *testing.T) {
	dir := t.TempDir()
	sized := livetv.RenditionPlan{VideoCodec: codecH264, Width: 1280, Height: 720, FrameRate: 30}
	unsized := livetv.RenditionPlan{VideoCodec: codecH264, FrameRate: 30}
	for _, tc := range []struct {
		backend string
		plan    livetv.RenditionPlan
		want    bool
	}{
		{BackendQSV, sized, true},
		{BackendVAAPI, sized, true},
		{BackendQSV, unsized, true},
		{BackendVAAPI, unsized, true},
		{BackendNone, sized, false},
		{BackendNVENC, sized, false},
		{BackendVideoToolbox, sized, false},
	} {
		args := ffmpegArgs(tc.plan, livetv.StreamInfo{}, Encoder{Backend: tc.backend}, "", 1, dir)
		at := slices.Index(args, "-noautoscale")
		if (at >= 0) != tc.want {
			t.Fatalf("%s %dx%d: -noautoscale present %t, want %t: %q", tc.backend, tc.plan.Width, tc.plan.Height, at >= 0, tc.want, args)
		}
		// It is an output option: after the input, before the muxer.
		if at >= 0 && (at < slices.Index(args, "-i") || at > slices.Index(args, "mpegts") && at > slices.Index(args, ffmpegOutput)) {
			t.Fatalf("%s: -noautoscale at %d is not among the output options: %q", tc.backend, at, args)
		}
	}
}

// Segments are cut at the keyframes forced every two seconds. NVENC makes those
// plain intra pictures, at which nothing is cut, unless told otherwise. A stream
// that states no frame rate was then cut every 60 pictures: over the target of
// two seconds at 24 a second, which fails the channel on every start.
func TestNVENCForcesKeyframesSegmentsAreCutAt(t *testing.T) {
	args := ffmpegArgs(livetv.RenditionPlan{VideoCodec: codecH264}, livetv.StreamInfo{}, Encoder{Backend: BackendNVENC}, "", 1, t.TempDir())
	option := func(name string) string {
		if at := slices.Index(args, name); at >= 0 {
			return args[at+1]
		}
		return ""
	}
	if option("-forced-idr") != "1" || option("-force_key_frames") != forcedKeyframes() {
		t.Errorf("forced keyframes are not IDR pictures: %q", args)
	}
	// Its own keyframe must not come right before a forced one.
	if longest, _ := strconv.Atoi(option("-g")); longest <= gopFrames(0) {
		t.Errorf("the longest group of pictures is %d, want more than the %d between forced keyframes", longest, gopFrames(0))
	}
}

// Most of a 4K conversion is decoding. It keeps up on four processors only
// while the decoder is told, ahead of the input, what it may leave out.
func TestALightConversionSavesOnDecoding(t *testing.T) {
	plan := livetv.RenditionPlan{VideoCodec: codecH264, Width: 1280, Height: 720, FrameRate: 25, Light: true, HalfRate: true}
	args := ffmpegArgs(plan, livetv.StreamInfo{}, Encoder{}, "", 1, t.TempDir())
	decoder := strings.Join(args[:slices.Index(args, "-i")], " ")
	for _, want := range []string{"-skip_frame noref", "-skip_loop_filter all", "-threads 4"} {
		if !strings.Contains(decoder, want) {
			t.Errorf("the decoder is not told %q: %s", want, decoder)
		}
	}
	// Every picture is wanted at the full rate.
	plan.HalfRate = false
	if args := ffmpegArgs(plan, livetv.StreamInfo{}, Encoder{}, "", 1, t.TempDir()); slices.Contains(args, "-skip_frame") {
		t.Errorf("pictures are left out at the full rate: %v", args)
	}
}

// FFmpeg reads a start for a fifth of a second when the program map tells it what
// it gets. Behind a large keyframe the first sound comes later than that, and a
// sound whose kind it has to see is then none it can map: it ends, and the channel
// begins a second later.
func TestFFmpegReadsOnForASoundItHasToSee(t *testing.T) {
	picture := livetv.StreamInfo{VideoCodec: codecH264, VideoProfile: "high", Width: 1280, Height: 720, FrameRate: 25, BitDepth: 8, Chroma: livetv.Chroma420}
	for _, tc := range []struct {
		name, codec string
		kind        byte
		want        string
	}{
		{"AAC in ADTS", codecAAC, mpegts.ADTS, quickAnalysis},
		{"AC-3", codecAC3, 0x81, quickAnalysis},
		{"AAC in LATM", codecLATM, 0x11, fullAnalysis},
		{"AAC on a private stream", codecAAC, 0x06, fullAnalysis},
	} {
		info := picture
		info.AudioCodec, info.AudioType = tc.codec, tc.kind
		plan, err := NewPlanner().Plan(info)
		if err != nil {
			t.Fatal(err)
		}
		args := ffmpegArgs(plan, info, Encoder{}, "", 1, t.TempDir())
		if got := args[slices.Index(args, "-analyzeduration")+1]; got != tc.want {
			t.Errorf("%s: FFmpeg reads %s microseconds, want %s", tc.name, got, tc.want)
		}
	}
}
