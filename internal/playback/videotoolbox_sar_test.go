package playback

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

func TestBuildFFmpegArgsVideoToolboxH264SAR(t *testing.T) {
	vtFFmpeg := videoToolboxTestFFmpeg(t)
	base := TranscodeOpts{
		FFmpegPath:             vtFFmpeg,
		InputPath:              "/media/anamorphic.mkv",
		OutputDir:              t.TempDir(),
		SessionID:              "vt-sar",
		SourceVideoCodec:       "hevc",
		SourceVideoBitDepth:    8,
		SourceVideoProgressive: true,
		SourceVideoWidth:       1920,
		SourceVideoHeight:      1080,
		SourceVideoAspectRatio: "40:17",
		SourceFrameRate:        25,
		TargetCodecVideo:       "h264",
		TargetCodecAudio:       "aac",
		TargetBitrateKbps:      2570,
		SegmentDuration:        2,
		HWAccel:                transcodeHWVideoToolbox,
		vtOrientation:          vtOrientationUnrotated,
	}

	tests := []struct {
		name        string
		edit        func(*TranscodeOpts)
		wantEncoder string // expected -c:v value
		wantBSF     string // empty means -bsf:v must be omitted
	}{
		{
			name:        "anamorphic 1920x1080 unscaled keeps 45/34 SAR",
			edit:        func(o *TranscodeOpts) { o.TargetResolution = "" },
			wantEncoder: "h264_videotoolbox",
			wantBSF:     "h264_metadata=sample_aspect_ratio=45/34",
		},
		{
			name:        "anamorphic 1920x1080 at 1080p keeps 45/34 SAR",
			edit:        func(o *TranscodeOpts) { o.TargetResolution = "1080p" },
			wantEncoder: "h264_videotoolbox",
			wantBSF:     "h264_metadata=sample_aspect_ratio=45/34",
		},
		{
			name:        "anamorphic 1920x1080 scaled to 720p keeps 45/34 SAR",
			edit:        func(o *TranscodeOpts) { o.TargetResolution = "720p" },
			wantEncoder: "h264_videotoolbox",
			wantBSF:     "h264_metadata=sample_aspect_ratio=45/34",
		},
		{
			name:        "anamorphic 1920x1080 scaled to 480p adjusts SAR for 854x480 rounding",
			edit:        func(o *TranscodeOpts) { o.TargetResolution = "480p" },
			wantEncoder: "h264_videotoolbox",
			wantBSF:     "h264_metadata=sample_aspect_ratio=9600/7259",
		},
		{
			name: "PAL DVD 720x576 16:9 scaled to 480p keeps 64/45 SAR",
			edit: func(o *TranscodeOpts) {
				o.SourceVideoWidth, o.SourceVideoHeight = 720, 576
				o.SourceVideoAspectRatio = "16:9"
				o.TargetResolution = "480p"
			},
			wantEncoder: "h264_videotoolbox",
			wantBSF:     "h264_metadata=sample_aspect_ratio=64/45",
		},
		{
			name: "cropped PAL DVD 704x576 16:9 scaled to 480p adjusts SAR for 586x480",
			edit: func(o *TranscodeOpts) {
				o.SourceVideoWidth, o.SourceVideoHeight = 704, 576
				o.SourceVideoAspectRatio = "16:9"
				o.TargetResolution = "480p"
			},
			wantEncoder: "h264_videotoolbox",
			wantBSF:     "h264_metadata=sample_aspect_ratio=1280/879",
		},
		{
			name: "NTSC DVD 720x480 4:3 scaled to 360p keeps 8/9 SAR",
			edit: func(o *TranscodeOpts) {
				o.SourceVideoWidth, o.SourceVideoHeight = 720, 480
				o.SourceVideoAspectRatio = "4:3"
				o.TargetResolution = "360p"
			},
			wantEncoder: "h264_videotoolbox",
			wantBSF:     "h264_metadata=sample_aspect_ratio=8/9",
		},
		{
			name: "HDV 1440x1080 16:9 scaled to 720p keeps 4/3 SAR",
			edit: func(o *TranscodeOpts) {
				o.SourceVideoWidth, o.SourceVideoHeight = 1440, 1080
				o.SourceVideoAspectRatio = "16:9"
				o.TargetResolution = "720p"
			},
			wantEncoder: "h264_videotoolbox",
			wantBSF:     "h264_metadata=sample_aspect_ratio=4/3",
		},
		{
			name: "decimal aspect ratio 2.35:1 on 1920x1080",
			edit: func(o *TranscodeOpts) {
				o.SourceVideoAspectRatio = "2.35:1"
				o.TargetResolution = "720p"
			},
			wantEncoder: "h264_videotoolbox",
			wantBSF:     "h264_metadata=sample_aspect_ratio=423/320",
		},
		{
			name: "720x576 H.264 High 10 SAR 64:45 rotated 90 deg scaled to 480p inverts SAR to 45/64",
			edit: func(o *TranscodeOpts) {
				o.SourceVideoCodec = "h264"
				o.SourceVideoProfile = "High 10"
				o.SourceVideoBitDepth = 10
				o.SourceVideoWidth, o.SourceVideoHeight = 720, 576
				o.SourceVideoAspectRatio = "16:9"
				o.TargetResolution = "480p"
				o.vtOrientation = vtOrientationQuarterTurn
			},
			wantEncoder: "h264_videotoolbox",
			wantBSF:     "h264_metadata=sample_aspect_ratio=45/64",
		},
		{
			name: "704x576 SAR 16:11 rotated 90 deg CPU decode scaled to 480p adjusts SAR for 392x480",
			edit: func(o *TranscodeOpts) {
				o.SoftwareVideoDecode = true
				o.SourceVideoWidth, o.SourceVideoHeight = 704, 576
				o.SourceVideoAspectRatio = "16:9"
				o.TargetResolution = "480p"
				o.vtOrientation = vtOrientationQuarterTurn
			},
			wantEncoder: "h264_videotoolbox",
			wantBSF:     "h264_metadata=sample_aspect_ratio=135/196",
		},
		{
			name: "1920x1080 DAR 40:17 rotated 90 deg CPU decode scaled to 720p adjusts SAR for 406x720",
			edit: func(o *TranscodeOpts) {
				o.SoftwareVideoDecode = true
				o.TargetResolution = "720p"
				o.vtOrientation = vtOrientationQuarterTurn
			},
			wantEncoder: "h264_videotoolbox",
			wantBSF:     "h264_metadata=sample_aspect_ratio=153/203",
		},
		{
			name: "1920x1080 DAR 40:17 rotated 90 deg CPU decode unscaled inverts SAR to 34/45",
			edit: func(o *TranscodeOpts) {
				o.SoftwareVideoDecode = true
				o.TargetResolution = ""
				o.vtOrientation = vtOrientationQuarterTurn
			},
			wantEncoder: "h264_videotoolbox",
			wantBSF:     "h264_metadata=sample_aspect_ratio=34/45",
		},
		{
			name: "interlaced SDR rotated 90 deg lands in system memory and uses rotated SAR",
			edit: func(o *TranscodeOpts) {
				o.SourceVideoProgressive = false
				o.SourceVideoWidth, o.SourceVideoHeight = 720, 576
				o.SourceVideoAspectRatio = "16:9"
				o.TargetResolution = "480p"
				o.vtOrientation = vtOrientationQuarterTurn
			},
			wantEncoder: "h264_videotoolbox",
			wantBSF:     "h264_metadata=sample_aspect_ratio=45/64",
		},
		{
			name: "hardware-surface videotoolbox_vld rotated 90 deg safely omits BSF",
			edit: func(o *TranscodeOpts) {
				o.SourceVideoWidth, o.SourceVideoHeight = 720, 576
				o.SourceVideoAspectRatio = "16:9"
				o.TargetResolution = "480p"
				o.vtOrientation = vtOrientationQuarterTurn
			},
			wantEncoder: "h264_videotoolbox",
			wantBSF:     "",
		},
		{
			name: "HDR hardware tone-map on videotoolbox_vld rotated 90 deg safely omits BSF",
			edit: func(o *TranscodeOpts) {
				o.SourceVideoProfile = "Main 10"
				o.SourceVideoBitDepth = 10
				o.SourceVideoWidth, o.SourceVideoHeight = 720, 576
				o.SourceVideoAspectRatio = "16:9"
				o.TargetResolution = "480p"
				o.ToneMapPolicy = tonemap.PolicyHardwareThenSoftware
				o.ToneMapMode = tonemap.ModeHardware
				o.ToneMapSourceKind = tonemap.SourcePQ
				o.ToneMapFilter = tonemap.HardwareFilterVideoToolbox
				o.ToneMapRecipeVersion = TransformationHDRToSDRToneMapRecipeVersionV3
				o.vtOrientation = vtOrientationQuarterTurn
			},
			wantEncoder: "h264_videotoolbox",
			wantBSF:     "",
		},
		{
			name: "HDR hardware tone-map with CPU decode rotated 90 deg uses rotated SAR",
			edit: func(o *TranscodeOpts) {
				o.SourceVideoCodec = "vp9"
				o.SourceVideoProfile = "Profile 2"
				o.SourceVideoBitDepth = 10
				o.SourceVideoWidth, o.SourceVideoHeight = 720, 576
				o.SourceVideoAspectRatio = "16:9"
				o.TargetResolution = "480p"
				o.ToneMapPolicy = tonemap.PolicyHardwareThenSoftware
				o.ToneMapMode = tonemap.ModeHardware
				o.ToneMapSourceKind = tonemap.SourcePQ
				o.ToneMapFilter = tonemap.HardwareFilterVideoToolbox
				o.ToneMapRecipeVersion = TransformationHDRToSDRToneMapRecipeVersionV3
				o.vtOrientation = vtOrientationQuarterTurn
			},
			wantEncoder: "h264_videotoolbox",
			wantBSF:     "h264_metadata=sample_aspect_ratio=45/64",
		},
		{
			name: "uncertain orientation safely omits BSF",
			edit: func(o *TranscodeOpts) {
				o.TargetResolution = "720p"
				o.vtOrientation = vtOrientationUncertain
			},
			wantEncoder: "h264_videotoolbox",
			wantBSF:     "",
		},
		{
			name: "unprobed missing file fails closed to uncertain and omits BSF",
			edit: func(o *TranscodeOpts) {
				o.InputPath = filepath.Join(t.TempDir(), "does-not-exist.mkv")
				o.TargetResolution = "720p"
				o.vtOrientation = vtOrientationUnset
			},
			wantEncoder: "h264_videotoolbox",
			wantBSF:     "",
		},
		{
			name: "HDR hardware tone-map on h264_videotoolbox restores SAR",
			edit: func(o *TranscodeOpts) {
				o.SourceVideoProfile = "Main 10"
				o.SourceVideoBitDepth = 10
				o.TargetResolution = "720p"
				o.ToneMapPolicy = tonemap.PolicyHardwareThenSoftware
				o.ToneMapMode = tonemap.ModeHardware
				o.ToneMapSourceKind = tonemap.SourcePQ
				o.ToneMapFilter = tonemap.HardwareFilterVideoToolbox
				o.ToneMapRecipeVersion = TransformationHDRToSDRToneMapRecipeVersionV3
			},
			wantEncoder: "h264_videotoolbox",
			wantBSF:     "h264_metadata=sample_aspect_ratio=45/34",
		},
		{
			name: "HDR hardware tone-map with silo_tonemap_vt scaled to 480p restores adjusted SAR",
			edit: func(o *TranscodeOpts) {
				o.SourceVideoProfile = "Main 10"
				o.SourceVideoBitDepth = 10
				o.TargetResolution = "480p"
				o.ToneMapPolicy = tonemap.PolicyHardwareThenSoftware
				o.ToneMapMode = tonemap.ModeHardware
				o.ToneMapSourceKind = tonemap.SourcePQ
				o.ToneMapFilter = tonemap.HardwareFilterSiloVideoToolbox
				o.ToneMapRecipeVersion = TransformationHDRToSDRToneMapRecipeVersionV3
			},
			wantEncoder: "h264_videotoolbox",
			wantBSF:     "h264_metadata=sample_aspect_ratio=9600/7259",
		},
		{
			name: "HDR software tone-map falls back to libx264 and omits VideoToolbox BSF",
			edit: func(o *TranscodeOpts) {
				o.SourceVideoProfile = "Main 10"
				o.SourceVideoBitDepth = 10
				o.TargetResolution = "480p"
				o.ToneMapPolicy = tonemap.PolicySoftwareOnly
				o.ToneMapMode = tonemap.ModeSoftware
				o.ToneMapSourceKind = tonemap.SourcePQ
				o.ToneMapFilter = tonemap.SoftwareFilterBT2390
				o.ToneMapRecipeVersion = TransformationHDRToSDRToneMapRecipeVersionV3
			},
			wantEncoder: "libx264",
			wantBSF:     "",
		},
		{
			name: "SDR bitmap subtitle burn-in on VideoToolbox H.264 restores SAR",
			edit: func(o *TranscodeOpts) {
				o.SubtitleBurnIn = true
				o.SubtitleTrackIndex = 0
				o.SubtitleCodec = "hdmv_pgs_subtitle"
				o.TargetResolution = "480p"
			},
			wantEncoder: "h264_videotoolbox",
			wantBSF:     "h264_metadata=sample_aspect_ratio=9600/7259",
		},
		{
			name: "SDR interlaced software-surface VideoToolbox H.264 restores SAR",
			edit: func(o *TranscodeOpts) {
				o.SourceVideoProgressive = false
				o.TargetResolution = "720p"
			},
			wantEncoder: "h264_videotoolbox",
			wantBSF:     "h264_metadata=sample_aspect_ratio=45/34",
		},
		{
			name: "SDR subtitle burn-in on VideoToolbox H.264 restores SAR",
			edit: func(o *TranscodeOpts) {
				o.SubtitleBurnIn = true
				o.SubtitleTrackIndex = 0
				o.SubtitleCodec = "subrip"
				o.TargetResolution = "720p"
			},
			wantEncoder: "h264_videotoolbox",
			wantBSF:     "h264_metadata=sample_aspect_ratio=45/34",
		},
		{
			name: "square pixels 1920x1080 16:9 omit BSF even when scaled to 480p",
			edit: func(o *TranscodeOpts) {
				o.SourceVideoAspectRatio = "16:9"
				o.TargetResolution = "480p"
			},
			wantEncoder: "h264_videotoolbox",
			wantBSF:     "",
		},
		{
			name: "rounded square-pixel cinema 1920x804 2.39:1 omits BSF",
			edit: func(o *TranscodeOpts) {
				o.SourceVideoWidth, o.SourceVideoHeight = 1920, 804
				o.SourceVideoAspectRatio = "2.39:1"
				o.TargetResolution = "720p"
			},
			wantEncoder: "h264_videotoolbox",
			wantBSF:     "",
		},
		{
			name:        "missing aspect ratio omits BSF",
			edit:        func(o *TranscodeOpts) { o.SourceVideoAspectRatio = "" },
			wantEncoder: "h264_videotoolbox",
			wantBSF:     "",
		},
		{
			name:        "invalid or degenerate aspect ratio omits BSF",
			edit:        func(o *TranscodeOpts) { o.SourceVideoAspectRatio = "0:1" },
			wantEncoder: "h264_videotoolbox",
			wantBSF:     "",
		},
		{
			name:        "missing source dimensions omit BSF",
			edit:        func(o *TranscodeOpts) { o.SourceVideoWidth, o.SourceVideoHeight = 0, 0 },
			wantEncoder: "h264_videotoolbox",
			wantBSF:     "",
		},
		{
			name:        "implausible extreme aspect ratio omits BSF",
			edit:        func(o *TranscodeOpts) { o.SourceVideoAspectRatio = "100:1" },
			wantEncoder: "h264_videotoolbox",
			wantBSF:     "",
		},
		{
			name:        "hevc_videotoolbox is unchanged",
			edit:        func(o *TranscodeOpts) { o.TargetCodecVideo = "hevc"; o.TargetResolution = "720p" },
			wantEncoder: "hevc_videotoolbox",
			wantBSF:     "",
		},
		{
			name:        "unconstrained VideoToolbox falls back to libx264 without BSF",
			edit:        func(o *TranscodeOpts) { o.TargetBitrateKbps = 0; o.TargetResolution = "" },
			wantEncoder: "libx264",
			wantBSF:     "",
		},
		{
			name:        "software fallback to libx264 omits VideoToolbox BSF",
			edit:        func(o *TranscodeOpts) { o.softwareEncode = true; o.TargetResolution = "720p" },
			wantEncoder: "libx264",
			wantBSF:     "",
		},
		{
			name:        "CPU libx264 is unchanged",
			edit:        func(o *TranscodeOpts) { o.HWAccel = transcodeHWNone; o.TargetResolution = "720p" },
			wantEncoder: "libx264",
			wantBSF:     "",
		},
		{
			name:        "NVENC h264_nvenc is unchanged",
			edit:        func(o *TranscodeOpts) { o.HWAccel = transcodeHWNVENC; o.TargetResolution = "720p" },
			wantEncoder: "h264_nvenc",
			wantBSF:     "",
		},
		{
			name:        "QSV h264_qsv is unchanged",
			edit:        func(o *TranscodeOpts) { o.HWAccel = transcodeHWQSV; o.TargetResolution = "720p" },
			wantEncoder: "h264_qsv",
			wantBSF:     "",
		},
		{
			name:        "VAAPI h264_vaapi is unchanged",
			edit:        func(o *TranscodeOpts) { o.HWAccel = transcodeHWVAAPI; o.TargetResolution = "720p" },
			wantEncoder: "h264_vaapi",
			wantBSF:     "",
		},
		{
			name:        "copied H.264 stream omits VideoToolbox SAR BSF",
			edit:        func(o *TranscodeOpts) { o.SourceVideoCodec = "h264"; o.TargetCodecVideo = "copy" },
			wantEncoder: "copy",
			wantBSF:     "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			opts := base
			if tc.edit != nil {
				tc.edit(&opts)
			}
			args := buildFFmpegArgs(opts)
			gotEnc, encCount := findFlagValues(args, "-c:v")
			if encCount != 1 || gotEnc[0] != tc.wantEncoder {
				t.Fatalf("got -c:v %v (count=%d), want [%q]; args=%s", gotEnc, encCount, tc.wantEncoder, strings.Join(args, " "))
			}
			gotBSF, count := findFlagValues(args, "-bsf:v")
			if tc.wantBSF == "" {
				if count != 0 {
					t.Fatalf("got -bsf:v %v, want omitted; args=%s", gotBSF, strings.Join(args, " "))
				}
				return
			}
			if count != 1 || gotBSF[0] != tc.wantBSF {
				t.Fatalf("got -bsf:v %v (count=%d), want [%q]; args=%s", gotBSF, count, tc.wantBSF, strings.Join(args, " "))
			}
		})
	}
}

func TestBuildPrepareFileArgsVideoToolboxH264SAR(t *testing.T) {
	opts := TranscodeOpts{
		FFmpegPath:             videoToolboxTestFFmpeg(t),
		InputPath:              "/media/anamorphic.mkv",
		SourceVideoCodec:       "hevc",
		SourceVideoBitDepth:    8,
		SourceVideoProgressive: true,
		SourceVideoWidth:       1920,
		SourceVideoHeight:      1080,
		SourceVideoAspectRatio: "40:17",
		TargetCodecVideo:       "h264",
		TargetCodecAudio:       "aac",
		TargetResolution:       "720p",
		HWAccel:                transcodeHWVideoToolbox,
		vtOrientation:          vtOrientationUnrotated,
	}
	args := buildPrepareFileArgs(opts, filepath.Join(t.TempDir(), "out.mp4"))
	if enc, encCount := findFlagValues(args, "-c:v"); encCount != 1 || enc[0] != "h264_videotoolbox" {
		t.Fatalf("prepare args -c:v = %v, want [h264_videotoolbox]; args=%s", enc, strings.Join(args, " "))
	}
	got, count := findFlagValues(args, "-bsf:v")
	want := "h264_metadata=sample_aspect_ratio=45/34"
	if count != 1 || got[0] != want {
		t.Fatalf("prepare args -bsf:v = %v, want [%q]; args=%s", got, want, strings.Join(args, " "))
	}

	// Rotated High 10 prepare uses CPU decode autorotation and inverted SAR.
	rotOpts := opts
	rotOpts.SourceVideoCodec = "h264"
	rotOpts.SourceVideoProfile = "High 10"
	rotOpts.SourceVideoBitDepth = 10
	rotOpts.SourceVideoWidth, rotOpts.SourceVideoHeight = 720, 576
	rotOpts.SourceVideoAspectRatio = "16:9"
	rotOpts.TargetResolution = "480p"
	rotOpts.vtOrientation = vtOrientationQuarterTurn
	args = buildPrepareFileArgs(rotOpts, filepath.Join(t.TempDir(), "rot.mp4"))
	if got, count := findFlagValues(args, "-bsf:v"); count != 1 || got[0] != "h264_metadata=sample_aspect_ratio=45/64" {
		t.Fatalf("rotated prepare args -bsf:v = %v, want [h264_metadata=sample_aspect_ratio=45/64]", got)
	}

	opts.SourceVideoAspectRatio = "16:9"
	args = buildPrepareFileArgs(opts, filepath.Join(t.TempDir(), "square.mp4"))
	if enc, encCount := findFlagValues(args, "-c:v"); encCount != 1 || enc[0] != "h264_videotoolbox" {
		t.Fatalf("square-pixel prepare args -c:v = %v, want [h264_videotoolbox]", enc)
	}
	if got, count := findFlagValues(args, "-bsf:v"); count != 0 {
		t.Fatalf("square-pixel prepare args got -bsf:v %v, want omitted", got)
	}
}

func TestPrepareFileVideoToolboxDecodeRetryChecksGeometry(t *testing.T) {
	fake := writeFakeFFmpeg(t, successfulVideoToolboxProbe())
	dir := filepath.Dir(fake.path)
	input := filepath.Join(dir, "rotated.mp4")
	if err := os.WriteFile(input, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	probe := `#!/bin/sh
echo '{"streams":[{"width":720,"height":576,"side_data_list":[{"side_data_type":"Display Matrix","rotation":90}]}],"frames":[{}]}'
`
	if err := os.WriteFile(filepath.Join(dir, "ffprobe"), []byte(probe), 0o755); err != nil {
		t.Fatal(err)
	}
	opts, err := resolveVideoToolboxSAROrientationContext(t.Context(), TranscodeOpts{
		FFmpegPath: fake.path, InputPath: input, HWAccel: transcodeHWVideoToolbox,
		SourceVideoCodec: "h264", SourceVideoBitDepth: 8, SourceVideoProgressive: true,
		SourceVideoWidth: 720, SourceVideoHeight: 576, SourceVideoAspectRatio: "16:9",
		TargetCodecVideo: "h264", TargetCodecAudio: "aac", TargetResolution: "480p",
		preparedFileEncode: true,
	})
	if err != nil || opts.vtOrientation != vtOrientationQuarterTurn || !videoToolboxDecodesHardwareSurface(opts) {
		t.Fatalf("hardware orientation = %v, %v", opts.vtOrientation, err)
	}
	output := filepath.Join(dir, "prepared.mp4")
	const geometryProbe = "-frames:v 1 -f null -"
	_ = buildPrepareFileArgs(opts, output)
	if strings.Contains(fakeFFmpegLog(t, fake), geometryProbe) {
		t.Fatal("hardware surface unexpectedly took the CPU geometry probe")
	}

	// Exercise the mixed retry directly. The stub supports the encoder but
	// cannot verify the actual geometry of a software-decoded frame.
	retry := NewSoftwareDecodeRetryPipeline(opts, ErrHardwareDecodeUnsupported).Current()
	args := buildPrepareFileArgs(retry, output)
	if !retry.SoftwareVideoDecode || !strings.Contains(strings.Join(args, " "), "-c:v h264_videotoolbox") {
		t.Fatalf("expected CPU decode with VideoToolbox encoding: %v", args)
	}
	if !strings.Contains(fakeFFmpegLog(t, fake), geometryProbe) {
		t.Error("CPU decode reused an unverified hardware orientation")
	}
	if got, count := findFlagValues(args, "-bsf:v"); count != 0 {
		t.Errorf("unverified retry supplied a SAR override: %v", got)
	}
}

func TestPrepareFileVideoToolboxDecodeRetryCancelsProbe(t *testing.T) {
	fake := writeFakeFFmpeg(t, successfulVideoToolboxProbe())
	opts := TranscodeOpts{
		FFmpegPath: fake.path, InputPath: filepath.Join(t.TempDir(), "rotated.mp4"), HWAccel: transcodeHWVideoToolbox,
		SourceVideoCodec: "h264", SourceVideoBitDepth: 8, SourceVideoProgressive: true,
		SourceVideoWidth: 720, SourceVideoHeight: 576, SourceVideoAspectRatio: "16:9",
		TargetCodecVideo: "h264", TargetCodecAudio: "aac", TargetResolution: "480p",
		preparedFileEncode: true, vtOrientation: vtOrientationQuarterTurn, vtOrientationFromSurface: true,
	}
	// Native VideoToolbox startup failure normally selects full software.
	// Submit the mixed retry itself to exercise the same PrepareFile attempt.
	retry := NewSoftwareDecodeRetryPipeline(opts, ErrHardwareDecodeUnsupported).Current()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	original := probeVideoToolboxSourceOrientation
	t.Cleanup(func() { probeVideoToolboxSourceOrientation = original })
	probed := false
	probeVideoToolboxSourceOrientation = func(probeCtx context.Context, attempt TranscodeOpts) (vtSourceOrientation, error) {
		if !attempt.SoftwareVideoDecode || !attempt.preparedFileEncode || attempt.HWAccel != transcodeHWVideoToolbox {
			t.Fatal("expected a prepared CPU-decode attempt with VideoToolbox encoding")
		}
		probed = true
		cancel()
		if !errors.Is(probeCtx.Err(), context.Canceled) {
			t.Error("canceling the job left the CPU geometry probe running")
		}
		return vtOrientationUncertain, probeCtx.Err()
	}
	output := filepath.Join(t.TempDir(), "prepared.mp4")
	if err := PrepareFile(ctx, retry, output); !probed || !errors.Is(err, context.Canceled) {
		t.Fatalf("probe started = %t, PrepareFile = %v, want cancellation during probe", probed, err)
	}
	if strings.Contains(fakeFFmpegLog(t, fake), output+".part") {
		t.Error("started a prepared encode after cancellation")
	}
}

func TestClassifyVideoToolboxOrientation(t *testing.T) {
	tests := []struct {
		name string
		json string
		w, h int
		want vtSourceOrientation
	}{
		{
			name: "no display matrix is unrotated",
			json: `{"streams":[{"width":720,"height":576}],"frames":[{}]}`,
			w:    720, h: 576,
			want: vtOrientationUnrotated,
		},
		{
			name: "180 degree display matrix is unrotated",
			json: `{"streams":[{"width":720,"height":576,"side_data_list":[{"side_data_type":"Display Matrix","rotation":-180}]}],"frames":[{"side_data_list":[{"side_data_type":"3x3 displaymatrix","rotation":-180}]}]}`,
			w:    720, h: 576,
			want: vtOrientationUnrotated,
		},
		{
			name: "90 degree display matrix is quarter turn",
			json: `{"streams":[{"width":720,"height":576,"side_data_list":[{"side_data_type":"Display Matrix","rotation":90}]}],"frames":[{"side_data_list":[{"side_data_type":"3x3 displaymatrix","rotation":90}]}]}`,
			w:    720, h: 576,
			want: vtOrientationQuarterTurn,
		},
		{
			name: "negative 90 string rotation in frame SEI is quarter turn",
			json: `{"streams":[{"width":720,"height":576}],"frames":[{"side_data_list":[{"side_data_type":"3x3 displaymatrix","rotation":"-90"}]}]}`,
			w:    720, h: 576,
			want: vtOrientationQuarterTurn,
		},
		{
			name: "tag-only stream rotate 90 without display matrix is uncertain",
			json: `{"streams":[{"width":720,"height":576,"tags":{"ROTATE":"90"}}],"frames":[{}]}`,
			w:    720, h: 576,
			want: vtOrientationUncertain,
		},
		{
			name: "tag-only stream rotate 270 without display matrix is uncertain",
			json: `{"streams":[{"width":720,"height":576,"tags":{"rotate":"270"}}],"frames":[{}]}`,
			w:    720, h: 576,
			want: vtOrientationUncertain,
		},
		{
			name: "matching display matrix and stream rotate tag 90 is quarter turn",
			json: `{"streams":[{"width":720,"height":576,"tags":{"rotate":"90"},"side_data_list":[{"side_data_type":"Display Matrix","rotation":90}]}],"frames":[{}]}`,
			w:    720, h: 576,
			want: vtOrientationQuarterTurn,
		},
		{
			name: "conflicting display matrix 0 and stream rotate tag 90 is uncertain",
			json: `{"streams":[{"width":720,"height":576,"tags":{"rotate":"90"},"side_data_list":[{"side_data_type":"Display Matrix","rotation":0}]}],"frames":[{}]}`,
			w:    720, h: 576,
			want: vtOrientationUncertain,
		},
		{
			name: "non-90 degree rotation is uncertain",
			json: `{"streams":[{"width":720,"height":576,"side_data_list":[{"side_data_type":"Display Matrix","rotation":45}]}],"frames":[{}]}`,
			w:    720, h: 576,
			want: vtOrientationUncertain,
		},
		{
			name: "display matrix without rotation value is uncertain",
			json: `{"streams":[{"width":720,"height":576,"side_data_list":[{"side_data_type":"Display Matrix"}]}],"frames":[{}]}`,
			w:    720, h: 576,
			want: vtOrientationUncertain,
		},
		{
			name: "conflicting stream and frame display matrices are uncertain",
			json: `{"streams":[{"width":720,"height":576,"side_data_list":[{"side_data_type":"Display Matrix","rotation":0}]}],"frames":[{"side_data_list":[{"side_data_type":"3x3 displaymatrix","rotation":90}]}]}`,
			w:    720, h: 576,
			want: vtOrientationUncertain,
		},
		{
			name: "stale catalog dimensions are uncertain",
			json: `{"streams":[{"width":1280,"height":720}],"frames":[{}]}`,
			w:    720, h: 576,
			want: vtOrientationUncertain,
		},
		{
			name: "missing decoded frame is uncertain",
			json: `{"streams":[{"width":720,"height":576}],"frames":[]}`,
			w:    720, h: 576,
			want: vtOrientationUncertain,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyVideoToolboxOrientation([]byte(tc.json), tc.w, tc.h); got != tc.want {
				t.Fatalf("classifyVideoToolboxOrientation() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestResolveVideoToolboxSAROrientationRealFFprobe takes ~2s because it runs
// real ffmpeg/ffprobe to synthesize rotated, tag-only Matroska, and mid-stream
// SEI-rotated H.264 High 10 clips and verify display-matrix probing, seek
// reassessment, cache dimension validation, and post-scale SAR end to end.
func TestResolveVideoToolboxSAROrientationRealFFprobe(t *testing.T) {
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not in PATH")
	}
	ffprobeBin, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not in PATH")
	}

	dir := t.TempDir()
	baseMP4 := filepath.Join(dir, "rot0.mp4")
	run := func(bin string, args ...string) string {
		t.Helper()
		out, cmdErr := exec.CommandContext(t.Context(), bin, args...).CombinedOutput()
		if cmdErr != nil {
			t.Fatalf("%s %v failed: %v\n%s", bin, args, cmdErr, out)
		}
		return strings.TrimSpace(string(out))
	}

	// 720x576 H.264 High 10 SAR 64:45 (coded DAR 16:9), 2 frames.
	run(ffmpegBin, "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=720x576:rate=24:duration=0.1,setsar=64/45",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p10le", "-profile:v", "high10", baseMP4)

	rot90MP4 := filepath.Join(dir, "rot90.mp4")
	run(ffmpegBin, "-v", "error", "-y", "-display_rotation:v:0", "90", "-i", baseMP4, "-c", "copy", rot90MP4)

	rot180MP4 := filepath.Join(dir, "rot180.mp4")
	run(ffmpegBin, "-v", "error", "-y", "-display_rotation:v:0", "180", "-i", baseMP4, "-c", "copy", rot180MP4)

	// Tag-only Matroska ROTATE=90 without a Display Matrix: FFmpeg keeps 600x480.
	tagOnlyMKV := filepath.Join(dir, "tag_only_rot90.mkv")
	run(ffmpegBin, "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=720x576:rate=25:duration=0.2,setsar=64/45",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p10le", "-profile:v", "high10",
		"-metadata:s:v:0", "rotate=90", tagOnlyMKV)

	// Two joined 1s High 10 sequences with B-frames (-bf 3): unrotated first
	// 1s, 90° H.264 display orientation SEI only in the second 1s.
	part1TS := filepath.Join(dir, "part1.ts")
	part2TS := filepath.Join(dir, "part2.ts")
	run(ffmpegBin, "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=720x576:rate=25:duration=1,setsar=64/45",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p10le", "-profile:v", "high10", "-g", "25", "-bf", "3", part1TS)
	run(ffmpegBin, "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=720x576:rate=25:duration=1,setsar=64/45",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p10le", "-profile:v", "high10", "-g", "25", "-bf", "3",
		"-bsf:v", "h264_metadata=display_orientation=insert:rotate=90", part2TS)
	joinedMKV := filepath.Join(dir, "joined_sei.mkv")
	run(ffmpegBin, "-v", "error", "-y", "-i", "concat:"+part1TS+"|"+part2TS, "-c", "copy", joinedMKV)

	// Remux the joined fixture with a non-zero start_time (+0.5s) to ensure
	// orientation probing uses source-relative "+seek%+#1" like ffmpeg -ss.
	joinedOffsetMKV := filepath.Join(dir, "joined_sei_offset.mkv")
	run(ffmpegBin, "-v", "error", "-y", "-i", joinedMKV, "-c", "copy", "-output_ts_offset", "0.5", joinedOffsetMKV)

	vtFFmpeg := videoToolboxTestFFmpeg(t)
	newProbeOpts := func(inputPath string, seekSeconds float64, w, h int, targetRes string) TranscodeOpts {
		return TranscodeOpts{
			FFmpegPath:             ffmpegBin,
			InputPath:              inputPath,
			SeekSeconds:            seekSeconds,
			SourceVideoCodec:       "h264",
			SourceVideoProfile:     "High 10",
			SourceVideoBitDepth:    10,
			SourceVideoProgressive: true,
			SourceVideoWidth:       w,
			SourceVideoHeight:      h,
			SourceVideoAspectRatio: "16:9",
			TargetCodecVideo:       "h264",
			TargetResolution:       targetRes,
			TargetBitrateKbps:      2000,
			HWAccel:                transcodeHWVideoToolbox,
		}
	}

	checkCase := func(name, inputPath string, seekSeconds float64, targetRes string, wantOrient vtSourceOrientation, wantBSF, wantProbe string) TranscodeOpts {
		t.Helper()
		resolved, resErr := resolveVideoToolboxSAROrientationContext(context.Background(), newProbeOpts(inputPath, seekSeconds, 720, 576, targetRes))
		if resErr != nil {
			t.Fatalf("%s: resolveVideoToolboxSAROrientationContext: %v", name, resErr)
		}
		if resolved.vtOrientation != wantOrient {
			t.Fatalf("%s: orientation = %v, want %v", name, resolved.vtOrientation, wantOrient)
		}

		resolved.FFmpegPath = vtFFmpeg
		resolved.OutputDir = dir
		args := buildFFmpegArgs(resolved)
		gotBSF, count := findFlagValues(args, "-bsf:v")
		if wantBSF == "" {
			if count != 0 {
				t.Fatalf("%s: got -bsf:v %v, want omitted", name, gotBSF)
			}
			return resolved
		}
		if count != 1 || gotBSF[0] != wantBSF {
			t.Fatalf("%s: args -bsf:v = %v, want [%q]", name, gotBSF, wantBSF)
		}

		// Simulate lost VT SAR on CPU with setsar=1, then restore with the generated BSF.
		outTS := filepath.Join(dir, name+".ts")
		ffArgs := []string{"-v", "error", "-y"}
		if seekSeconds > 0 {
			ffArgs = append(ffArgs, "-fflags", "+genpts+fastseek", "-ss", fmt.Sprintf("%.3f", seekSeconds))
		}
		ffArgs = append(ffArgs, "-i", inputPath, "-map", "0:V:0", "-an", "-sn", "-dn", "-copyts", "-avoid_negative_ts", "disabled")
		if targetRes == "480p" {
			ffArgs = append(ffArgs, "-vf", "scale=-2:480,setsar=1")
		} else {
			ffArgs = append(ffArgs, "-vf", "setsar=1")
		}
		ffArgs = append(ffArgs, "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-bsf:v", gotBSF[0], outTS)
		run(ffmpegBin, ffArgs...)
		gotProbe := run(ffprobeBin, "-v", "error", "-select_streams", "v:0",
			"-show_entries", "stream=width,height,sample_aspect_ratio,display_aspect_ratio", "-of", "csv=p=0", outTS)
		firstLine, _, _ := strings.Cut(gotProbe, "\n")
		if firstLine != wantProbe {
			t.Fatalf("%s: ffprobe = %q, want %q", name, firstLine, wantProbe)
		}
		return resolved
	}

	checkCase("rot0", baseMP4, 0, "480p", vtOrientationUnrotated, "h264_metadata=sample_aspect_ratio=64/45", "600,480,64:45,16:9")
	checkCase("rot180", rot180MP4, 0, "480p", vtOrientationUnrotated, "h264_metadata=sample_aspect_ratio=64/45", "600,480,64:45,16:9")
	checkCase("rot90", rot90MP4, 0, "480p", vtOrientationQuarterTurn, "h264_metadata=sample_aspect_ratio=45/64", "384,480,45:64,9:16")

	// Tag-only Matroska ROTATE=90 must be uncertain and omit BSF.
	checkCase("tag_only_mkv", tagOnlyMKV, 0, "480p", vtOrientationUncertain, "", "")

	// Joined B-frame (-bf 3) sequences at both start_time=0 and +0.5s offset:
	// - 0s: unrotated 600x480 SAR 64/45 DAR 16:9.
	// - 1.04s: ffprobe reports 90° SEI while FFmpeg keeps 600x480 SAR 9:20
	//   DAR 9:16; actual-geometry verification catches the mismatch and omits
	//   -bsf:v instead of injecting 45/64 (which would corrupt DAR to 225:256).
	// - 1.50s: FFmpeg outputs rotated 384x480 SAR 45:64 DAR 9:16 and matches.
	rJoined0 := emittedRecipeOf(checkCase("joined_0s", joinedMKV, 0, "480p", vtOrientationUnrotated, "h264_metadata=sample_aspect_ratio=64/45", "600,480,64:45,16:9"))
	rJoined104 := emittedRecipeOf(checkCase("joined_seek_1_04s", joinedMKV, 1.04, "480p", vtOrientationUncertain, "", ""))
	rJoined150 := emittedRecipeOf(checkCase("joined_seek_1_50s", joinedMKV, 1.50, "480p", vtOrientationQuarterTurn, "h264_metadata=sample_aspect_ratio=45/64", "384,480,45:64,9:16"))
	if rJoined0.compatibleWith(rJoined104) || rJoined104.compatibleWith(rJoined150) || rJoined0.compatibleWith(rJoined150) {
		t.Fatalf("expected incompatible emitted recipes across 0s/1.04s/1.50s: %+v / %+v / %+v", rJoined0, rJoined104, rJoined150)
	}
	if rJoined104.compatibleWith(rJoined104) {
		t.Fatalf("uncertain geometry recipe should never treat another uncertain run as compatible: %+v", rJoined104)
	}

	checkCase("joined_offset_0s", joinedOffsetMKV, 0, "480p", vtOrientationUnrotated, "h264_metadata=sample_aspect_ratio=64/45", "600,480,64:45,16:9")
	checkCase("joined_offset_seek_1_04s", joinedOffsetMKV, 1.04, "480p", vtOrientationUncertain, "", "")
	checkCase("joined_offset_seek_1_50s", joinedOffsetMKV, 1.50, "480p", vtOrientationQuarterTurn, "h264_metadata=sample_aspect_ratio=45/64", "384,480,45:64,9:16")

	// Unscaled (-vf omitted) also catches the 1.04s B-frame mismatch and passes 1.50s.
	checkCase("joined_unscaled_1_04s", joinedMKV, 1.04, "", vtOrientationUncertain, "", "")
	checkCase("joined_unscaled_1_50s", joinedMKV, 1.50, "", vtOrientationQuarterTurn, "h264_metadata=sample_aspect_ratio=45/64", "576,720,45:64,9:16")

	// Cached 720x576 entry must reject stale 720x480 recipe on cache hit.
	staleResolved, staleErr := resolveVideoToolboxSAROrientationContext(context.Background(), newProbeOpts(baseMP4, 0, 720, 480, "480p"))
	if staleErr != nil {
		t.Fatalf("stale-dimension cache lookup error: %v", staleErr)
	}
	if staleResolved.vtOrientation != vtOrientationUncertain {
		t.Fatalf("stale-dimension cache lookup = %v, want vtOrientationUncertain", staleResolved.vtOrientation)
	}
	staleResolved.FFmpegPath = vtFFmpeg
	staleResolved.OutputDir = dir
	if got, count := findFlagValues(buildFFmpegArgs(staleResolved), "-bsf:v"); count != 0 {
		t.Fatalf("stale-dimension recipe emitted -bsf:v %v, want omitted", got)
	}
}

func TestParseFFmpegNullOutputGeometry(t *testing.T) {
	tests := []struct {
		name    string
		output  string
		wantOK  bool
		wantW   int
		wantH   int
		wantNum int64
		wantDen int64
	}{
		{
			name: "b-frame canvas 600x480 SAR 9:20",
			output: "Input #0, matroska:\n" +
				"  Stream #0:0: Video: h264 (High 10), yuv420p10le(progressive), 720x576 [SAR 64:45 DAR 16:9]\n" +
				"Output #0, null, to 'pipe:':\n" +
				"  Stream #0:0: Video: wrapped_avframe, yuv420p10le(progressive), 600x480 [SAR 9:20 DAR 9:16], q=2-31, 200 kb/s, 25 fps, 25 tbn\n",
			wantOK:  true,
			wantW:   600,
			wantH:   480,
			wantNum: 9,
			wantDen: 20,
		},
		{
			name: "rotated 384x480 SAR 45:64 with language tag",
			output: "Output #0, null, to 'pipe:':\n" +
				"  Stream #0:0(eng): Video: wrapped_avframe, yuv420p(tv, bt709, progressive), 384x480 [SAR 45:64 DAR 9:16], q=2-31\n",
			wantOK:  true,
			wantW:   384,
			wantH:   480,
			wantNum: 45,
			wantDen: 64,
		},
		{
			name: "dimensions without SAR",
			output: "Output #0, null, to 'pipe:':\n" +
				"  Stream #0:0: Video: wrapped_avframe, yuv420p(progressive), 1280x720, q=2-31\n",
			wantOK: true,
			wantW:  1280,
			wantH:  720,
		},
		{
			name:   "input stream only without Output #0",
			output: "Input #0, matroska:\n  Stream #0:0: Video: h264, yuv420p, 720x576 [SAR 64:45 DAR 16:9]\n",
			wantOK: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w, h, num, den, ok := parseFFmpegNullOutputGeometry([]byte(tc.output))
			if ok != tc.wantOK || w != tc.wantW || h != tc.wantH || num != tc.wantNum || den != tc.wantDen {
				t.Fatalf("parseFFmpegNullOutputGeometry() = (%d,%d,%d:%d,%v), want (%d,%d,%d:%d,%v)",
					w, h, num, den, ok, tc.wantW, tc.wantH, tc.wantNum, tc.wantDen, tc.wantOK)
			}
		})
	}
}

func TestResolveVideoToolboxSAROrientationHonorsContextCancellation(t *testing.T) {
	origProbe := probeVideoToolboxSourceOrientation
	called := false
	probeVideoToolboxSourceOrientation = func(context.Context, TranscodeOpts) (vtSourceOrientation, error) {
		called = true
		return vtOrientationUnrotated, nil
	}
	t.Cleanup(func() { probeVideoToolboxSourceOrientation = origProbe })

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	opts := TranscodeOpts{
		InputPath:              "/media/anamorphic.mkv",
		SourceVideoWidth:       720,
		SourceVideoHeight:      576,
		SourceVideoAspectRatio: "16:9",
		TargetCodecVideo:       "h264",
		TargetResolution:       "480p",
		HWAccel:                transcodeHWVideoToolbox,
	}
	if _, err := resolveVideoToolboxSAROrientationContext(ctx, opts); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled context error = %v, want context.Canceled", err)
	}
	if called {
		t.Fatal("probe ran despite already-canceled context")
	}
}

func TestTranscodeSessionRestartReassessesVideoToolboxOrientation(t *testing.T) {
	origProbe := probeVideoToolboxSourceOrientation
	var probedSeeks []float64
	probeVideoToolboxSourceOrientation = func(_ context.Context, opts TranscodeOpts) (vtSourceOrientation, error) {
		probedSeeks = append(probedSeeks, opts.SeekSeconds)
		if opts.SeekSeconds >= 1.0 {
			return vtOrientationQuarterTurn, nil
		}
		return vtOrientationUnrotated, nil
	}
	t.Cleanup(func() { probeVideoToolboxSourceOrientation = origProbe })

	dir := t.TempDir()
	fake := writeFakeFFmpeg(t, successfulVideoToolboxProbe())

	session := &TranscodeSession{
		outputDir: dir,
		stderr:    newBoundedTailBuffer(stderrTailMaxBytes),
		opts: TranscodeOpts{
			FFmpegPath:             fake.path,
			InputPath:              "/media/joined.mkv",
			OutputDir:              dir,
			SessionID:              "vt-restart-orient",
			SourceVideoCodec:       "h264",
			SourceVideoProfile:     "High 10",
			SourceVideoBitDepth:    10,
			SourceVideoProgressive: true,
			SourceVideoWidth:       720,
			SourceVideoHeight:      576,
			SourceVideoAspectRatio: "16:9",
			TargetCodecVideo:       "h264",
			TargetCodecAudio:       "aac",
			TargetResolution:       "480p",
			TargetBitrateKbps:      2000,
			SegmentDuration:        2,
			HWAccel:                transcodeHWVideoToolbox,
			vtOrientation:          vtOrientationUnrotated,
		},
		done: make(chan struct{}),
	}
	close(session.done)

	if err := session.restart(context.Background(), 1.04, 1, 0, false); err != nil {
		t.Fatalf("restart(1.04s) error: %v", err)
	}
	<-session.done

	if err := session.restart(context.Background(), 0, 0, 0, false); err != nil {
		t.Fatalf("restart(0s) error: %v", err)
	}
	<-session.done

	if len(probedSeeks) != 2 || probedSeeks[0] != 1.04 || probedSeeks[1] != 0 {
		t.Fatalf("probed seeks = %v, want [1.04 0]", probedSeeks)
	}
	logged, err := os.ReadFile(fake.logPath)
	if err != nil {
		t.Fatalf("read args log: %v", err)
	}
	text := string(logged)
	if !strings.Contains(text, "-bsf:v h264_metadata=sample_aspect_ratio=45/64") {
		t.Fatalf("restart(1.04s) ffmpeg args missing rotated SAR 45/64: %s", text)
	}
	if !strings.Contains(text, "-bsf:v h264_metadata=sample_aspect_ratio=64/45") {
		t.Fatalf("restart(0s) ffmpeg args missing unrotated SAR 64/45: %s", text)
	}
}

func TestOrientationReadIntervalUsesSourceRelativeSeek(t *testing.T) {
	if got := orientationReadInterval(0); got != "%+#1" {
		t.Fatalf("orientationReadInterval(0) = %q, want %%+#1", got)
	}
	if got := orientationReadInterval(1040); got != "+1.040%+#1" {
		t.Fatalf("orientationReadInterval(1040) = %q, want +1.040%%+#1", got)
	}
}

func TestTranscodeSessionRestartCleansIncompatibleOrientationSegments(t *testing.T) {
	tests := []struct {
		name              string
		nextOrientation   vtSourceOrientation
		seekSeconds       float64
		wantSeg0Preserved bool
		wantSeg1Preserved bool
		wantManifestKept  bool
		wantBSF           string
	}{
		{
			name:              "orientation flip 600x480 64/45 to 384x480 45/64 cleans incompatible encoded segments",
			nextOrientation:   vtOrientationQuarterTurn,
			seekSeconds:       1.50,
			wantSeg0Preserved: false,
			wantSeg1Preserved: false,
			wantManifestKept:  false,
			wantBSF:           "-bsf:v h264_metadata=sample_aspect_ratio=45/64",
		},
		{
			name:              "same orientation 600x480 64/45 preserves compatible cached segments",
			nextOrientation:   vtOrientationUnrotated,
			seekSeconds:       0.50,
			wantSeg0Preserved: true,
			wantSeg1Preserved: true,
			wantManifestKept:  true,
			wantBSF:           "-bsf:v h264_metadata=sample_aspect_ratio=64/45",
		},
		{
			name:              "uncertain orientation dropping SAR filter cleans incompatible encoded segments",
			nextOrientation:   vtOrientationUncertain,
			seekSeconds:       1.04,
			wantSeg0Preserved: false,
			wantSeg1Preserved: false,
			wantManifestKept:  false,
			wantBSF:           "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			origProbe := probeVideoToolboxSourceOrientation
			probeVideoToolboxSourceOrientation = func(context.Context, TranscodeOpts) (vtSourceOrientation, error) {
				return tc.nextOrientation, nil
			}
			t.Cleanup(func() { probeVideoToolboxSourceOrientation = origProbe })

			dir := t.TempDir()
			seg0 := filepath.Join(dir, "seg_00000.ts")
			seg1 := filepath.Join(dir, "seg_00001.ts")
			manifest := filepath.Join(dir, "stream.m3u8")
			for _, p := range []string{seg0, seg1, manifest} {
				if err := os.WriteFile(p, []byte("cached"), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			fake := writeFakeFFmpeg(t, successfulVideoToolboxProbe())
			session := &TranscodeSession{
				outputDir: dir,
				stderr:    newBoundedTailBuffer(stderrTailMaxBytes),
				opts: TranscodeOpts{
					FFmpegPath:             fake.path,
					InputPath:              "/media/joined.mkv",
					OutputDir:              dir,
					SessionID:              "vt-restart-cleanup",
					SourceVideoCodec:       "h264",
					SourceVideoProfile:     "High 10",
					SourceVideoBitDepth:    10,
					SourceVideoProgressive: true,
					SourceVideoWidth:       720,
					SourceVideoHeight:      576,
					SourceVideoAspectRatio: "16:9",
					TargetCodecVideo:       "h264",
					TargetCodecAudio:       "aac",
					TargetResolution:       "480p",
					TargetBitrateKbps:      2000,
					SegmentDuration:        2,
					HWAccel:                transcodeHWVideoToolbox,
					vtOrientation:          vtOrientationUnrotated,
				},
				done: make(chan struct{}),
			}
			close(session.done)

			if err := session.restart(context.Background(), tc.seekSeconds, 1, 0, false); err != nil {
				t.Fatalf("restart() error: %v", err)
			}
			<-session.done

			_, seg0Err := os.Stat(seg0)
			if (seg0Err == nil) != tc.wantSeg0Preserved {
				t.Fatalf("seg_00000.ts exists = %v, want %v", seg0Err == nil, tc.wantSeg0Preserved)
			}
			_, seg1Err := os.Stat(seg1)
			if (seg1Err == nil) != tc.wantSeg1Preserved {
				t.Fatalf("seg_00001.ts exists = %v, want %v", seg1Err == nil, tc.wantSeg1Preserved)
			}
			_, manifestErr := os.Stat(manifest)
			if (manifestErr == nil) != tc.wantManifestKept {
				t.Fatalf("stream.m3u8 exists = %v, want %v", manifestErr == nil, tc.wantManifestKept)
			}

			logged, err := os.ReadFile(fake.logPath)
			if err != nil {
				t.Fatalf("read args log: %v", err)
			}
			// Check the last invocation (the restart encode itself).
			lines := strings.Split(strings.TrimSpace(string(logged)), "\n")
			lastCmd := lines[len(lines)-1]
			if tc.wantBSF == "" {
				if strings.Contains(lastCmd, "-bsf:v") {
					t.Fatalf("restart cmd unexpectedly included -bsf:v: %s", lastCmd)
				}
			} else if !strings.Contains(lastCmd, tc.wantBSF) {
				t.Fatalf("restart cmd missing %q: %s", tc.wantBSF, lastCmd)
			}
		})
	}
}

// A failed VideoToolbox subtitle filter moves decoding to system memory, where
// FFmpeg autorotates the frames. The segments already on disk must be compared
// by the recipe that wrote them, not by the fallback this restart picks.
func TestTranscodeSessionRestartAfterSubtitleFilterFailureComparesPreviousRecipe(t *testing.T) {
	tests := []struct {
		name        string
		orientation vtSourceOrientation
		oldBSF      string
		newBSF      string
		wantKept    bool
	}{
		{
			name:        "quarter turn gains a SAR override and drops old segments",
			orientation: vtOrientationQuarterTurn,
			newBSF:      "-bsf:v h264_metadata=sample_aspect_ratio=45/64",
		},
		{
			name:        "unrotated output is unchanged and keeps old segments",
			orientation: vtOrientationUnrotated,
			oldBSF:      "-bsf:v h264_metadata=sample_aspect_ratio=64/45",
			newBSF:      "-bsf:v h264_metadata=sample_aspect_ratio=64/45",
			wantKept:    true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			origProbe := probeVideoToolboxSourceOrientation
			probeVideoToolboxSourceOrientation = func(context.Context, TranscodeOpts) (vtSourceOrientation, error) {
				return tc.orientation, nil
			}
			t.Cleanup(func() { probeVideoToolboxSourceOrientation = origProbe })

			dir := t.TempDir()
			writeFiles := func(names ...string) {
				t.Helper()
				for _, name := range names {
					if err := os.WriteFile(filepath.Join(dir, name), []byte("ts-bytes"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			}
			checkFiles := func(want bool, names ...string) {
				t.Helper()
				for _, name := range names {
					if _, err := os.Stat(filepath.Join(dir, name)); (err == nil) != want {
						t.Errorf("%s exists = %v, want %v (stat err %v)", name, err == nil, want, err)
					}
				}
			}
			checkBSF := func(cmd, want string) {
				t.Helper()
				if want == "" && strings.Contains(cmd, "-bsf:v") || !strings.Contains(cmd, want) {
					t.Fatalf("ffmpeg args want bitstream filter %q: %s", want, cmd)
				}
			}
			writeFiles("seg_00000.ts", "seg_00001.ts", "stream.m3u8")

			fake := writeFakeFFmpeg(t, successfulVideoToolboxProbe())
			session := &TranscodeSession{
				outputDir: dir,
				stderr:    newBoundedTailBuffer(stderrTailMaxBytes),
				waitErr:   errors.New("exit status 1"),
				opts: TranscodeOpts{
					FFmpegPath:             fake.path,
					InputPath:              "/media/anamorphic.mkv",
					OutputDir:              dir,
					SessionID:              "vt-subtitle-fallback",
					SourceVideoCodec:       "h264",
					SourceVideoProfile:     "High",
					SourceVideoBitDepth:    8,
					SourceVideoProgressive: true,
					SourceVideoWidth:       720,
					SourceVideoHeight:      576,
					SourceVideoAspectRatio: "16:9",
					TargetCodecVideo:       "h264",
					TargetCodecAudio:       "aac",
					TargetResolution:       "480p",
					TargetBitrateKbps:      2000,
					SegmentDuration:        2,
					SubtitleBurnIn:         true,
					SubtitleCodec:          "subrip",
					HWAccel:                transcodeHWVideoToolbox,
					gpuTextSubtitleState:   gpuTextSubtitleEnabled,
					vtOrientation:          tc.orientation,
				},
				done: make(chan struct{}),
			}
			close(session.done)
			failedCmd := strings.Join(buildFFmpegArgs(session.opts), " ")
			if !strings.Contains(failedCmd, siloSubtitlesVTFilterName) {
				t.Fatalf("failed run did not use %s: %s", siloSubtitlesVTFilterName, failedCmd)
			}
			checkBSF(failedCmd, tc.oldBSF)
			if _, err := session.stderr.Write([]byte("[Parsed_silo_subtitles_vt_1 @ 0x1] CVMetalTextureCacheCreateTextureFromImage failed (plane 0): -6661\n")); err != nil {
				t.Fatal(err)
			}

			if err := session.restart(context.Background(), 4, 2, 0, false); err != nil {
				t.Fatalf("restart after subtitle filter failure: %v", err)
			}
			<-session.done
			logged, err := os.ReadFile(fake.logPath)
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSpace(string(logged)), "\n")
			fallbackCmd := lines[len(lines)-1]
			if strings.Contains(fallbackCmd, siloSubtitlesVTFilterName) {
				t.Fatalf("restart repeated the failed subtitle filter: %s", fallbackCmd)
			}
			checkBSF(fallbackCmd, tc.newBSF)
			checkFiles(tc.wantKept, "seg_00000.ts", "seg_00001.ts", "stream.m3u8")

			// The fallback is now the previous recipe, so an ordinary seek keeps
			// what it wrote.
			writeFiles("seg_00002.ts", "stream.m3u8")
			if err := session.restart(context.Background(), 20, 10, 0, false); err != nil {
				t.Fatalf("second restart: %v", err)
			}
			<-session.done
			checkFiles(true, "seg_00002.ts", "stream.m3u8")
		})
	}
}

func TestTranscodeSessionRestartInvalidatesNonAdjacentStaleEncodedSegments(t *testing.T) {
	origProbe := probeVideoToolboxSourceOrientation
	probeVideoToolboxSourceOrientation = func(context.Context, TranscodeOpts) (vtSourceOrientation, error) {
		return vtOrientationUnrotated, nil
	}
	t.Cleanup(func() { probeVideoToolboxSourceOrientation = origProbe })

	dir := t.TempDir()
	fake := writeFakeFFmpeg(t, successfulVideoToolboxProbe())

	// Generation 1 starts at segment 3 with a failed/uncertain orientation
	// probe and leaves segments 3-5 on disk without SAR.
	writeFiles := func(names ...string) {
		t.Helper()
		for _, name := range names {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("ts-bytes"), 0o644); err != nil {
				t.Fatalf("write %s: %v", name, err)
			}
		}
	}
	writeFiles("seg_00003.ts", "seg_00004.ts", "seg_00005.ts", "stream.m3u8")

	session := &TranscodeSession{
		outputDir: dir,
		stderr:    newBoundedTailBuffer(stderrTailMaxBytes),
		opts: TranscodeOpts{
			FFmpegPath:             fake.path,
			InputPath:              "/media/anamorphic.mkv",
			OutputDir:              dir,
			SessionID:              "vt-nonadjacent-cleanup",
			SourceVideoCodec:       "h264",
			SourceVideoProfile:     "High 10",
			SourceVideoBitDepth:    10,
			SourceVideoProgressive: true,
			SourceVideoWidth:       720,
			SourceVideoHeight:      576,
			SourceVideoAspectRatio: "16:9",
			TargetCodecVideo:       "h264",
			TargetCodecAudio:       "aac",
			TargetResolution:       "480p",
			TargetBitrateKbps:      2000,
			SegmentDuration:        2,
			StartSegmentNumber:     3,
			HWAccel:                transcodeHWVideoToolbox,
			vtOrientation:          vtOrientationUncertain,
		},
		done: make(chan struct{}),
	}
	close(session.done)

	// Generation 2 restarts ahead at segment 10 with a verified SAR recipe
	// (64/45). Incompatible encoded segments 3-5 must be invalidated immediately
	// across the retained range so neither backward seeks nor later restarts can
	// serve stale no-SAR files.
	if err := session.restart(context.Background(), 20.0, 10, 0, false); err != nil {
		t.Fatalf("restart(seg 10) error: %v", err)
	}
	<-session.done

	for _, stale := range []string{"seg_00003.ts", "seg_00004.ts", "seg_00005.ts", "stream.m3u8"} {
		if _, err := os.Stat(filepath.Join(dir, stale)); !os.IsNotExist(err) {
			t.Fatalf("expected stale %s to be removed on restart at segment 10, stat err = %v", stale, err)
		}
	}
	if lease, err := session.OpenSegment("seg_00004.ts"); !errors.Is(err, ErrSegmentNotFound) {
		if lease != nil {
			if closeErr := lease.Close(); closeErr != nil {
				t.Errorf("close unexpected segment lease: %v", closeErr)
			}
		}
		t.Fatalf("OpenSegment(seg_00004.ts) = %v, want ErrSegmentNotFound", err)
	}

	// Generation 2 produces compatible segments 10-11 with 64/45.
	writeFiles("seg_00010.ts", "seg_00011.ts", "stream.m3u8")

	// Generation 3 restarts at segment 2 with the same verified SAR recipe.
	// Compatible segments 10-11 must be preserved while stale 3-5 stay absent.
	if err := session.restart(context.Background(), 4.0, 2, 0, false); err != nil {
		t.Fatalf("restart(seg 2) error: %v", err)
	}
	<-session.done

	for _, kept := range []string{"seg_00010.ts", "seg_00011.ts", "stream.m3u8"} {
		if _, err := os.Stat(filepath.Join(dir, kept)); err != nil {
			t.Fatalf("expected compatible %s to be preserved on matching restart at segment 2: %v", kept, err)
		}
	}
	if lease, err := OpenSegmentWithRecovery(context.Background(), session, "seg_00003.ts", SegmentRecoveryOptions{
		SessionID: session.opts.SessionID,
	}); !errors.Is(err, ErrSegmentNotFound) {
		if lease != nil {
			_ = lease.Close()
		}
		t.Fatalf("OpenSegmentWithRecovery(seg_00003.ts) = %v, want ErrSegmentNotFound", err)
	}
	// Compatible segment 10 remains directly servable via OpenSegmentWithRecovery.
	if lease, err := OpenSegmentWithRecovery(context.Background(), session, "seg_00010.ts", SegmentRecoveryOptions{
		SessionID: session.opts.SessionID,
	}); err != nil {
		t.Fatalf("OpenSegmentWithRecovery(seg_00010.ts) error: %v", err)
	} else {
		_ = lease.Close()
	}
}

func TestReconstructTranscodeInvalidatesInheritedAnamorphicVideoToolboxSegments(t *testing.T) {
	t.Run("anamorphic h264_videotoolbox reconstruction invalidates unverifiable inherited segments before exposure", func(t *testing.T) {
		origProbe := probeVideoToolboxSourceOrientation
		orient := vtOrientationUncertain
		probeVideoToolboxSourceOrientation = func(context.Context, TranscodeOpts) (vtSourceOrientation, error) {
			return orient, nil
		}
		t.Cleanup(func() { probeVideoToolboxSourceOrientation = origProbe })

		transcodeDir := t.TempDir()
		sessionID := "vt-reconstruct-anamorphic"
		outDir := reconstructionOutputDir(transcodeDir, sessionID, "")
		fake := writeFakeFFmpeg(t, successfulVideoToolboxProbe())

		baseOpts := TranscodeOpts{
			FFmpegPath:             fake.path,
			InputPath:              "/media/anamorphic.mkv",
			OutputDir:              outDir,
			SessionID:              sessionID,
			SourceVideoCodec:       "h264",
			SourceVideoProfile:     "High 10",
			SourceVideoBitDepth:    10,
			SourceVideoProgressive: true,
			SourceVideoWidth:       720,
			SourceVideoHeight:      576,
			SourceVideoAspectRatio: "16:9",
			TargetCodecVideo:       "h264",
			TargetCodecAudio:       "aac",
			TargetResolution:       "480p",
			TargetBitrateKbps:      2000,
			SegmentDuration:        2,
			StartSegmentNumber:     3,
			SeekSeconds:            6.0,
			HWAccel:                transcodeHWVideoToolbox,
		}

		// Generation 1 starts at segment 3 with uncertain orientation and
		// leaves segment 4 on disk without SAR before the process is lost.
		initial, err := StartTranscode(context.Background(), baseOpts)
		if err != nil {
			t.Fatalf("initial StartTranscode() error: %v", err)
		}
		<-initial.Done()
		_ = initial.CloseProcess()

		writeFiles := func(names ...string) {
			t.Helper()
			for _, name := range names {
				if err := os.WriteFile(filepath.Join(outDir, name), []byte("ts-bytes"), 0o644); err != nil {
					t.Fatalf("write %s: %v", name, err)
				}
			}
		}
		writeFiles("seg_00003.ts", "seg_00004.ts", "seg_00005.ts", "stream.m3u8")

		// Subsequent probe succeeds with verified SAR 64/45 on reconstruction
		// at segment 10 and on a matching same-session restart at segment 2.
		orient = vtOrientationUnrotated
		m := NewTranscodeManager()
		t.Cleanup(func() { m.CloseTranscodeSession(sessionID, "") })
		m.Config = func() TranscodeRuntimeConfig {
			return TranscodeRuntimeConfig{
				TranscodeDir: transcodeDir,
				FFmpegPath:   fake.path,
				HWAccel:      transcodeHWVideoToolbox,
			}
		}
		card := NewRecipeCard(5, "p", 77, "", baseOpts)

		reconstructed, err := m.ReconstructTranscodeWithError(context.Background(), sessionID, 10, card)
		if err != nil || reconstructed == nil {
			t.Fatalf("ReconstructTranscodeWithError(10) = (%v, %v), want session", reconstructed, err)
		}
		<-reconstructed.Done()

		// Read 1: immediately after reconstruction, inherited no-SAR segment 4
		// must already be invalidated and never served by OpenSegmentWithRecovery.
		for _, stale := range []string{"seg_00003.ts", "seg_00004.ts", "seg_00005.ts", "stream.m3u8"} {
			if _, statErr := os.Stat(filepath.Join(outDir, stale)); !os.IsNotExist(statErr) {
				t.Fatalf("expected inherited %s to be removed before reconstructed session exposure, stat err = %v", stale, statErr)
			}
		}
		if lease, recErr := OpenSegmentWithRecovery(context.Background(), reconstructed, "seg_00004.ts", SegmentRecoveryOptions{
			SessionID: sessionID,
		}); !errors.Is(recErr, ErrSegmentNotFound) {
			if lease != nil {
				_ = lease.Close()
			}
			t.Fatalf("immediate OpenSegmentWithRecovery(seg_00004.ts) = %v, want ErrSegmentNotFound", recErr)
		}

		// Reconstructed session writes compatible segments 10-11 with SAR 64/45.
		writeFiles("seg_00010.ts", "seg_00011.ts", "stream.m3u8")

		// Matching same-session restart at segment 2 with verified SAR 64/45.
		if err := reconstructed.Restart(context.Background(), 4.0, 2); err != nil {
			t.Fatalf("reconstructed.Restart(seg 2) error: %v", err)
		}
		<-reconstructed.Done()

		// Read 2: stale segment 4 remains absent after the matching restart,
		// while compatible same-session segments 10-11 stay reusable.
		if lease, recErr := OpenSegmentWithRecovery(context.Background(), reconstructed, "seg_00004.ts", SegmentRecoveryOptions{
			SessionID: sessionID,
		}); !errors.Is(recErr, ErrSegmentNotFound) {
			if lease != nil {
				_ = lease.Close()
			}
			t.Fatalf("post-restart OpenSegmentWithRecovery(seg_00004.ts) = %v, want ErrSegmentNotFound", recErr)
		}
		for _, kept := range []string{"seg_00010.ts", "seg_00011.ts", "stream.m3u8"} {
			if _, statErr := os.Stat(filepath.Join(outDir, kept)); statErr != nil {
				t.Fatalf("expected compatible same-session %s to survive matching restart: %v", kept, statErr)
			}
		}
		if lease, recErr := OpenSegmentWithRecovery(context.Background(), reconstructed, "seg_00010.ts", SegmentRecoveryOptions{
			SessionID: sessionID,
		}); recErr != nil {
			t.Fatalf("OpenSegmentWithRecovery(seg_00010.ts) error: %v", recErr)
		} else {
			_ = lease.Close()
		}

		logged, err := os.ReadFile(fake.logPath)
		if err != nil {
			t.Fatalf("read fake ffmpeg log: %v", err)
		}
		if !strings.Contains(string(logged), "-bsf:v h264_metadata=sample_aspect_ratio=64/45") {
			t.Fatalf("reconstructed ffmpeg invocations missing verified 64/45 SAR BSF: %s", string(logged))
		}
	})

	t.Run("unrelated reconstructions preserve inherited segments", func(t *testing.T) {
		tests := []struct {
			name        string
			hwAccel     string
			targetCodec string
			srcW        int
			srcH        int
			srcDAR      string
		}{
			{
				name:        "square-pixel h264_videotoolbox",
				hwAccel:     transcodeHWVideoToolbox,
				targetCodec: "h264",
				srcW:        1920,
				srcH:        1080,
				srcDAR:      "16:9",
			},
			{
				name:        "non-VideoToolbox CPU anamorphic h264",
				hwAccel:     HWAccelNone,
				targetCodec: "h264",
				srcW:        720,
				srcH:        576,
				srcDAR:      "16:9",
			},
			{
				name:        "hevc_videotoolbox anamorphic",
				hwAccel:     transcodeHWVideoToolbox,
				targetCodec: "hevc",
				srcW:        720,
				srcH:        576,
				srcDAR:      "16:9",
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				transcodeDir := t.TempDir()
				sessionID := "reconstruct-unrelated"
				outDir := reconstructionOutputDir(transcodeDir, sessionID, "")
				if err := os.MkdirAll(outDir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(outDir, "seg_00004.ts"), []byte("kept-bytes"), 0o644); err != nil {
					t.Fatal(err)
				}

				fake := writeFakeFFmpeg(t, successfulVideoToolboxProbe())
				m := NewTranscodeManager()
				t.Cleanup(func() { m.CloseTranscodeSession(sessionID, "") })
				m.Config = func() TranscodeRuntimeConfig {
					return TranscodeRuntimeConfig{
						TranscodeDir: transcodeDir,
						FFmpegPath:   fake.path,
						HWAccel:      tc.hwAccel,
					}
				}
				card := NewRecipeCard(5, "p", 77, "", TranscodeOpts{
					SessionID:              sessionID,
					InputPath:              "/media/video.mkv",
					SourceVideoCodec:       "h264",
					SourceVideoProfile:     "High 10",
					SourceVideoBitDepth:    10,
					SourceVideoProgressive: true,
					SourceVideoWidth:       tc.srcW,
					SourceVideoHeight:      tc.srcH,
					SourceVideoAspectRatio: tc.srcDAR,
					TargetCodecVideo:       tc.targetCodec,
					TargetCodecAudio:       "aac",
					TargetResolution:       "480p",
					TargetBitrateKbps:      2000,
					SegmentDuration:        2,
					StartSegmentNumber:     3,
					HWAccel:                tc.hwAccel,
				})

				reconstructed, err := m.ReconstructTranscodeWithError(context.Background(), sessionID, 10, card)
				if err != nil || reconstructed == nil {
					t.Fatalf("ReconstructTranscodeWithError(10) = (%v, %v), want session", reconstructed, err)
				}
				<-reconstructed.Done()

				if lease, recErr := OpenSegmentWithRecovery(context.Background(), reconstructed, "seg_00004.ts", SegmentRecoveryOptions{
					SessionID: sessionID,
				}); recErr != nil {
					t.Fatalf("unrelated reconstruction dropped inherited seg_00004.ts: %v", recErr)
				} else {
					_ = lease.Close()
				}
			})
		}
	})
}

func TestVideoToolboxCleanupErrorPropagationAndRecovery(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permission checks")
	}

	modes := []struct {
		name string
		perm os.FileMode
	}{
		{name: "0500_remove_denied", perm: 0o500},
		{name: "0300_readdir_denied", perm: 0o300},
	}

	for _, mode := range modes {
		t.Run("concurrent_reconstruction_"+mode.name, func(t *testing.T) {
			origProbe := probeVideoToolboxSourceOrientation
			var orient atomic.Uint32
			orient.Store(uint32(vtOrientationUncertain))
			probeVideoToolboxSourceOrientation = func(context.Context, TranscodeOpts) (vtSourceOrientation, error) {
				return vtSourceOrientation(orient.Load()), nil
			}
			t.Cleanup(func() { probeVideoToolboxSourceOrientation = origProbe })

			transcodeDir := t.TempDir()
			sessionID := "vt-reconstruct-perm-" + mode.name
			outDir := reconstructionOutputDir(transcodeDir, sessionID, "")
			t.Cleanup(func() { _ = os.Chmod(outDir, 0o700) })

			fake := writeFakeFFmpeg(t, successfulVideoToolboxProbe())
			baseOpts := TranscodeOpts{
				FFmpegPath:             fake.path,
				InputPath:              "/media/anamorphic.mkv",
				OutputDir:              outDir,
				SessionID:              sessionID,
				SourceVideoCodec:       "h264",
				SourceVideoProfile:     "High 10",
				SourceVideoBitDepth:    10,
				SourceVideoProgressive: true,
				SourceVideoWidth:       720,
				SourceVideoHeight:      576,
				SourceVideoAspectRatio: "16:9",
				TargetCodecVideo:       "h264",
				TargetCodecAudio:       "aac",
				TargetResolution:       "480p",
				TargetBitrateKbps:      2000,
				SegmentDuration:        2,
				StartSegmentNumber:     3,
				SeekSeconds:            6.0,
				HWAccel:                transcodeHWVideoToolbox,
			}

			// Generation 1 writes segment 4 without SAR before the session is lost.
			initial, err := StartTranscode(context.Background(), baseOpts)
			if err != nil {
				t.Fatalf("initial StartTranscode() error: %v", err)
			}
			<-initial.Done()
			_ = initial.CloseProcess()

			for _, name := range []string{"seg_00003.ts", "seg_00004.ts", "seg_00005.ts", "stream.m3u8"} {
				if err := os.WriteFile(filepath.Join(outDir, name), []byte("stale-no-sar"), 0o644); err != nil {
					t.Fatalf("write %s: %v", name, err)
				}
			}

			// Restrict directory permissions so cleanup fails with EACCES.
			if err := os.Chmod(outDir, mode.perm); err != nil {
				t.Fatalf("chmod %o: %v", mode.perm, err)
			}

			orient.Store(uint32(vtOrientationUnrotated))
			m := NewTranscodeManager()
			t.Cleanup(func() { m.CloseTranscodeSession(sessionID, "") })
			m.Config = func() TranscodeRuntimeConfig {
				return TranscodeRuntimeConfig{
					TranscodeDir: transcodeDir,
					FFmpegPath:   fake.path,
					HWAccel:      transcodeHWVideoToolbox,
				}
			}
			card := NewRecipeCard(5, "p", 77, "", baseOpts)

			// 12 concurrent callers attempt reconstruction while cleanup cannot succeed.
			// Every caller must receive an error and no session may be published.
			const callers = 12
			var wg sync.WaitGroup
			errs := make([]error, callers)
			sessions := make([]*TranscodeSession, callers)
			startGate := make(chan struct{})
			for i := 0; i < callers; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-startGate
					sessions[idx], errs[idx] = m.ReconstructTranscodeWithError(context.Background(), sessionID, 10, card)
				}(i)
			}
			close(startGate)
			wg.Wait()

			for i := 0; i < callers; i++ {
				if errs[i] == nil || sessions[i] != nil {
					t.Fatalf("caller %d under %o: got (%v, %v), want (nil, error)", i, mode.perm, sessions[i], errs[i])
				}
			}
			if got := m.GetTranscodeSession(sessionID); got != nil {
				t.Fatalf("manager published session %v despite failed inherited cleanup", got)
			}

			// Restore permissions and retry reconstruction concurrently: stale
			// segments must be purged before exposure and stay absent after a
			// matching restart at segment 2.
			if err := os.Chmod(outDir, 0o700); err != nil {
				t.Fatalf("restore chmod 0700: %v", err)
			}
			var recWG sync.WaitGroup
			recSessions := make([]*TranscodeSession, callers)
			recErrs := make([]error, callers)
			recGate := make(chan struct{})
			for i := 0; i < callers; i++ {
				recWG.Add(1)
				go func(idx int) {
					defer recWG.Done()
					<-recGate
					recSessions[idx], recErrs[idx] = m.ReconstructTranscodeWithError(context.Background(), sessionID, 10, card)
				}(i)
			}
			close(recGate)
			recWG.Wait()

			var rebuilt *TranscodeSession
			for i := 0; i < callers; i++ {
				if recErrs[i] != nil || recSessions[i] == nil {
					t.Fatalf("recovery caller %d: got (%v, %v), want session", i, recSessions[i], recErrs[i])
				}
				rebuilt = recSessions[i]
			}
			<-rebuilt.Done()

			if lease, err := OpenSegmentWithRecovery(context.Background(), rebuilt, "seg_00004.ts", SegmentRecoveryOptions{
				SessionID: sessionID,
			}); !errors.Is(err, ErrSegmentNotFound) {
				if lease != nil {
					_ = lease.Close()
				}
				t.Fatalf("post-recovery OpenSegmentWithRecovery(seg_00004.ts) = %v, want ErrSegmentNotFound", err)
			}

			// Write compatible segment 10, then perform a matching restart at 2.
			for _, name := range []string{"seg_00010.ts", "stream.m3u8"} {
				if err := os.WriteFile(filepath.Join(outDir, name), []byte("verified-64-45"), 0o644); err != nil {
					t.Fatalf("write %s: %v", name, err)
				}
			}
			if err := rebuilt.Restart(context.Background(), 4.0, 2); err != nil {
				t.Fatalf("rebuilt.Restart(2) error: %v", err)
			}
			<-rebuilt.Done()

			if lease, err := OpenSegmentWithRecovery(context.Background(), rebuilt, "seg_00004.ts", SegmentRecoveryOptions{
				SessionID: sessionID,
			}); !errors.Is(err, ErrSegmentNotFound) {
				if lease != nil {
					_ = lease.Close()
				}
				t.Fatalf("post-restart OpenSegmentWithRecovery(seg_00004.ts) = %v, want ErrSegmentNotFound", err)
			}
			if lease, err := OpenSegmentWithRecovery(context.Background(), rebuilt, "seg_00010.ts", SegmentRecoveryOptions{
				SessionID: sessionID,
			}); err != nil {
				t.Fatalf("compatible seg_00010.ts lost after matching restart: %v", err)
			} else {
				_ = lease.Close()
			}
		})

		t.Run("same_session_incompatible_restart_"+mode.name, func(t *testing.T) {
			origProbe := probeVideoToolboxSourceOrientation
			var orient atomic.Uint32
			orient.Store(uint32(vtOrientationUnrotated))
			probeVideoToolboxSourceOrientation = func(context.Context, TranscodeOpts) (vtSourceOrientation, error) {
				return vtSourceOrientation(orient.Load()), nil
			}
			t.Cleanup(func() { probeVideoToolboxSourceOrientation = origProbe })

			outDir := t.TempDir()
			t.Cleanup(func() { _ = os.Chmod(outDir, 0o700) })

			for _, name := range []string{"seg_00003.ts", "seg_00004.ts", "seg_00005.ts", "stream.m3u8"} {
				if err := os.WriteFile(filepath.Join(outDir, name), []byte("stale-no-sar"), 0o644); err != nil {
					t.Fatalf("write %s: %v", name, err)
				}
			}
			fake := writeFakeFFmpeg(t, successfulVideoToolboxProbe())
			session := &TranscodeSession{
				outputDir: outDir,
				stderr:    newBoundedTailBuffer(stderrTailMaxBytes),
				opts: TranscodeOpts{
					FFmpegPath:             fake.path,
					InputPath:              "/media/anamorphic.mkv",
					OutputDir:              outDir,
					SessionID:              "vt-restart-perm-" + mode.name,
					SourceVideoCodec:       "h264",
					SourceVideoProfile:     "High 10",
					SourceVideoBitDepth:    10,
					SourceVideoProgressive: true,
					SourceVideoWidth:       720,
					SourceVideoHeight:      576,
					SourceVideoAspectRatio: "16:9",
					TargetCodecVideo:       "h264",
					TargetCodecAudio:       "aac",
					TargetResolution:       "480p",
					TargetBitrateKbps:      2000,
					SegmentDuration:        2,
					StartSegmentNumber:     3,
					HWAccel:                transcodeHWVideoToolbox,
					vtOrientation:          vtOrientationUncertain,
				},
				done: make(chan struct{}),
			}
			close(session.done)

			if err := os.Chmod(outDir, mode.perm); err != nil {
				t.Fatalf("chmod %o: %v", mode.perm, err)
			}

			// Incompatible restart at 10 (uncertain -> 64/45) must fail, avoid
			// starting replacement FFmpeg, block stale reads, and retain
			// incompatible history.
			const callers = 6
			var wg sync.WaitGroup
			errs := make([]error, callers)
			gate := make(chan struct{})
			for i := 0; i < callers; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-gate
					errs[idx] = session.Restart(context.Background(), 20.0, 10)
				}(i)
			}
			close(gate)
			wg.Wait()

			for i, restartErr := range errs {
				if !errors.Is(restartErr, ErrTranscodeCleanupFailed) {
					t.Fatalf("concurrent restart %d under %o = %v, want ErrTranscodeCleanupFailed", i, mode.perm, restartErr)
				}
			}
			if logged, err := os.ReadFile(fake.logPath); err == nil && strings.Contains(string(logged), "-start_number 10") {
				t.Fatalf("replacement ffmpeg started despite cleanup error: %s", string(logged))
			}

			// Stale segment 4 must not be servable even though it remains on disk.
			if lease, err := OpenSegmentWithRecovery(context.Background(), session, "seg_00004.ts", SegmentRecoveryOptions{
				SessionID: session.opts.SessionID,
			}); !errors.Is(err, ErrSegmentNotFound) {
				if lease != nil {
					_ = lease.Close()
				}
				t.Fatalf("OpenSegmentWithRecovery(seg_00004.ts) while blocked = %v, want ErrSegmentNotFound", err)
			}
			if _, err := session.GetSegment("seg_00004.ts"); !errors.Is(err, ErrSegmentNotFound) {
				t.Fatalf("GetSegment(seg_00004.ts) while blocked = %v, want ErrSegmentNotFound", err)
			}

			// Restore permissions and restart at segment 2 with verified 64/45:
			// retained incompatible history must purge stale 3-5, clear the
			// read block, and allow subsequent compatible reuse.
			if err := os.Chmod(outDir, 0o700); err != nil {
				t.Fatalf("restore chmod 0700: %v", err)
			}
			if err := session.Restart(context.Background(), 4.0, 2); err != nil {
				t.Fatalf("recovery Restart(2) error: %v", err)
			}
			<-session.done

			for _, stale := range []string{"seg_00003.ts", "seg_00004.ts", "seg_00005.ts", "stream.m3u8"} {
				if _, err := os.Stat(filepath.Join(outDir, stale)); !os.IsNotExist(err) {
					t.Fatalf("stale %s survived recovery restart, stat err = %v", stale, err)
				}
			}
			if lease, err := OpenSegmentWithRecovery(context.Background(), session, "seg_00004.ts", SegmentRecoveryOptions{
				SessionID: session.opts.SessionID,
			}); !errors.Is(err, ErrSegmentNotFound) {
				if lease != nil {
					_ = lease.Close()
				}
				t.Fatalf("post-recovery OpenSegmentWithRecovery(seg_00004.ts) = %v, want ErrSegmentNotFound", err)
			}

			// Compatible segment 2 written after recovery remains reusable on
			// a matching restart at segment 6.
			if err := os.WriteFile(filepath.Join(outDir, "seg_00002.ts"), []byte("clean-64-45"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := session.Restart(context.Background(), 12.0, 6); err != nil {
				t.Fatalf("matching Restart(6) error: %v", err)
			}
			<-session.done

			if lease, err := OpenSegmentWithRecovery(context.Background(), session, "seg_00002.ts", SegmentRecoveryOptions{
				SessionID: session.opts.SessionID,
			}); err != nil {
				t.Fatalf("compatible seg_00002.ts lost after recovery restart: %v", err)
			} else {
				_ = lease.Close()
			}
		})
	}
}

func TestVideoToolboxCleanupErrorConcurrentWaitersAndRealManifest(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permission checks")
	}

	modes := []struct {
		name string
		perm os.FileMode
	}{
		{name: "0500_remove_denied", perm: 0o500},
		{name: "0300_readdir_denied", perm: 0o300},
	}

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			origProbe := probeVideoToolboxSourceOrientation
			var enteredProbe, releaseProbe chan struct{}
			var probeOnce sync.Once
			probeVideoToolboxSourceOrientation = func(context.Context, TranscodeOpts) (vtSourceOrientation, error) {
				probeOnce.Do(func() {
					close(enteredProbe)
					<-releaseProbe
				})
				return vtOrientationUnrotated, nil
			}
			t.Cleanup(func() { probeVideoToolboxSourceOrientation = origProbe })

			outDir := t.TempDir()
			t.Cleanup(func() { _ = os.Chmod(outDir, 0o700) })

			staleManifest := "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:11\n#EXTINF:2,\nseg_00011.ts\n"
			for name, body := range map[string]string{
				"seg_00004.ts": "stale-no-sar-4",
				"seg_00011.ts": "stale-no-sar-11",
				"stream.m3u8":  staleManifest,
			} {
				if err := os.WriteFile(filepath.Join(outDir, name), []byte(body), 0o644); err != nil {
					t.Fatalf("write %s: %v", name, err)
				}
			}

			fake := writeFakeFFmpeg(t, successfulVideoToolboxProbe())
			session := &TranscodeSession{
				outputDir: outDir,
				stderr:    newBoundedTailBuffer(stderrTailMaxBytes),
				opts: TranscodeOpts{
					FFmpegPath:             fake.path,
					InputPath:              "/media/anamorphic.mkv",
					OutputDir:              outDir,
					SessionID:              "vt-waiters-" + mode.name,
					SourceVideoCodec:       "h264",
					SourceVideoProfile:     "High 10",
					SourceVideoBitDepth:    10,
					SourceVideoProgressive: true,
					SourceVideoWidth:       720,
					SourceVideoHeight:      576,
					SourceVideoAspectRatio: "16:9",
					TargetCodecVideo:       "h264",
					TargetCodecAudio:       "aac",
					TargetResolution:       "480p",
					TargetBitrateKbps:      2000,
					SegmentDuration:        2,
					TotalDuration:          0, // unknown duration forces real on-disk manifest reads
					StartSegmentNumber:     3,
					HWAccel:                transcodeHWVideoToolbox,
					vtOrientation:          vtOrientationUncertain,
				},
				done: make(chan struct{}),
			}
			close(session.done)

			if err := os.Chmod(outDir, mode.perm); err != nil {
				t.Fatalf("chmod %o: %v", mode.perm, err)
			}

			synctest.Test(t, func(t *testing.T) {
				enteredProbe, releaseProbe = make(chan struct{}), make(chan struct{})
				results := make(map[string]chan error)
				start := func(label string, call func() error) {
					ch := make(chan error, 1)
					results[label] = ch
					go func() { ch <- call() }()
				}
				restart := func() error { return session.Restart(t.Context(), 20, 10) }
				start("leader", restart)
				select {
				case <-enteredProbe:
				case <-time.After(time.Second):
					t.Fatal("leader never reached orientation probe")
				}
				start("joiner", restart)
				start("WaitForOpenSegmentContext", func() error {
					lease, err := session.WaitForOpenSegmentContext(t.Context(), "seg_00010.ts", 2*time.Second)
					if lease != nil {
						_ = lease.Close()
					}
					return err
				})
				start("WaitForSegment", func() error {
					_, err := session.WaitForSegment("seg_00010.ts", 2*time.Second)
					return err
				})
				start("WaitForManifestContext", func() error {
					_, err := session.WaitForManifestContext(t.Context(), 2*time.Second)
					return err
				})

				// Both restart channels and the readers' polling timers belong
				// to this bubble. Wait until every call has blocked, and reject
				// any call that already returned while the probe was gated.
				synctest.Wait()
				for label, ch := range results {
					if len(ch) != 0 {
						t.Errorf("%s returned before cleanup", label)
					}
				}
				close(releaseProbe)
				deadline := time.After(3 * time.Second)
				for label, ch := range results {
					select {
					case err := <-ch:
						if !errors.Is(err, ErrTranscodeCleanupFailed) {
							t.Errorf("%s under %o = %v, want ErrTranscodeCleanupFailed", label, mode.perm, err)
						}
					case <-deadline:
						t.Fatalf("%s did not finish after cleanup", label)
					}
				}
			})

			// Direct real-manifest reads must also reject the stale playlist
			// advertising blocked seg_00011.ts while cleanup is pending.
			if data, err := session.GetManifest(); !errors.Is(err, ErrTranscodeCleanupFailed) {
				t.Fatalf("GetManifest() under %o = (%q, %v), want ErrTranscodeCleanupFailed", mode.perm, string(data), err)
			}
			if data, err := session.BuildPlaybackManifestContext(context.Background(), "segment/", ""); !errors.Is(err, ErrTranscodeCleanupFailed) {
				t.Fatalf("BuildPlaybackManifestContext() under %o = (%q, %v), want ErrTranscodeCleanupFailed", mode.perm, string(data), err)
			}
			if data, err := session.BuildSourceAlignedPlaybackManifestContext(context.Background(), "", ""); !errors.Is(err, ErrTranscodeCleanupFailed) {
				t.Fatalf("BuildSourceAlignedPlaybackManifestContext() under %o = (%q, %v), want ErrTranscodeCleanupFailed", mode.perm, string(data), err)
			}

			// Restore permissions and retry restart at segment 2: stale files and
			// playlist must be purged, and fresh manifest + segment reads recover.
			if err := os.Chmod(outDir, 0o700); err != nil {
				t.Fatalf("restore chmod 0700: %v", err)
			}
			if err := session.Restart(context.Background(), 4.0, 2); err != nil {
				t.Fatalf("recovery Restart(2) error: %v", err)
			}
			<-session.done

			for _, stale := range []string{"seg_00004.ts", "seg_00011.ts", "stream.m3u8"} {
				if _, err := os.Stat(filepath.Join(outDir, stale)); !os.IsNotExist(err) {
					t.Fatalf("stale %s survived recovery restart, stat err = %v", stale, err)
				}
			}

			freshManifest := "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:2\n#EXTINF:2,\nseg_00002.ts\n"
			if err := os.WriteFile(filepath.Join(outDir, "seg_00002.ts"), []byte("clean-64-45"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(outDir, "stream.m3u8"), []byte(freshManifest), 0o644); err != nil {
				t.Fatal(err)
			}

			gotManifest, err := session.GetManifest()
			if err != nil {
				t.Fatalf("post-recovery GetManifest() error: %v", err)
			}
			if !strings.Contains(string(gotManifest), "seg_00002.ts") || strings.Contains(string(gotManifest), "seg_00011.ts") {
				t.Fatalf("post-recovery manifest = %q, want seg_00002.ts without seg_00011.ts", string(gotManifest))
			}
			lease, err := OpenSegmentWithRecovery(context.Background(), session, "seg_00002.ts", SegmentRecoveryOptions{
				SessionID: session.opts.SessionID,
			})
			if err != nil {
				t.Fatalf("post-recovery OpenSegmentWithRecovery(seg_00002.ts) error: %v", err)
			}
			if err := lease.Close(); err != nil {
				t.Fatalf("close segment lease: %v", err)
			}
		})
	}
}

func TestVideoToolboxH264OutputSARReducesTo16BitBounds(t *testing.T) {
	opts := TranscodeOpts{
		SourceVideoWidth:       1920,
		SourceVideoHeight:      1080,
		SourceVideoAspectRatio: "2352941:1000000",
		TargetResolution:       "480p",
		vtOrientation:          vtOrientationUnrotated,
	}
	num, den, ok := videoToolboxH264OutputSAR(opts)
	if !ok {
		t.Fatal("expected reduced SAR for high-precision anamorphic ratio")
	}
	if num <= 0 || den <= 0 || num > maxH264SARComponent || den > maxH264SARComponent {
		t.Fatalf("SAR %d/%d exceeds H.264 16-bit bounds [1, %d]", num, den, maxH264SARComponent)
	}
	wantDAR := 2.352941
	gotDAR := (854.0 / 480.0) * (float64(num) / float64(den))
	if math.Abs(gotDAR-wantDAR) > 1e-6 {
		t.Fatalf("reduced SAR %d/%d yields DAR %.9f, want %.9f", num, den, gotDAR, wantDAR)
	}

	// Verify exact reduction helper on a coprime fraction exceeding 65535.
	bigRatio := big.NewRat(70001, 50003)
	rNum, rDen, ok := reducePositiveRational(bigRatio, maxH264SARComponent)
	if !ok || rNum <= 0 || rDen <= 0 || rNum > maxH264SARComponent || rDen > maxH264SARComponent {
		t.Fatalf("reducePositiveRational(70001/50003) = %d/%d, %v", rNum, rDen, ok)
	}
	wantVal, _ := bigRatio.Float64()
	if math.Abs(float64(rNum)/float64(rDen)-wantVal) > 1e-8 {
		t.Fatalf("reduced fraction %d/%d drifted from %v", rNum, rDen, wantVal)
	}
}

func TestAppendVideoBitstreamFilterMergesExistingFlag(t *testing.T) {
	args := []string{"-c:v", "h264_videotoolbox", "-bsf:v", "filter_units=remove_types=9"}
	merged := appendVideoBitstreamFilter(args, "h264_metadata=sample_aspect_ratio=45/34")
	got, count := findFlagValues(merged, "-bsf:v")
	want := "filter_units=remove_types=9,h264_metadata=sample_aspect_ratio=45/34"
	if count != 1 || got[0] != want {
		t.Fatalf("merged -bsf:v = %v (count=%d), want [%q]", got, count, want)
	}
}

func TestSourceVideoAspectRatio(t *testing.T) {
	if got := SourceVideoAspectRatio(nil); got != "" {
		t.Fatalf("nil file aspect ratio = %q, want empty", got)
	}
	file := &models.MediaFile{
		VideoTracks: []models.VideoTrack{{Width: 1920, Height: 1080, AspectRatio: " 40:17 "}},
	}
	if got := SourceVideoAspectRatio(file); got != "40:17" {
		t.Fatalf("SourceVideoAspectRatio() = %q, want %q", got, "40:17")
	}
}

func TestMonitorLocalTranscodeExitPreservesPendingCleanupAndExpires(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permission checks")
	}

	modes := []struct {
		name string
		perm os.FileMode
	}{
		{name: "dir_0500", perm: 0o500},
		{name: "dir_0300", perm: 0o300},
	}

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			binDir := t.TempDir()
			ffmpegPath := filepath.Join(binDir, "ffmpeg")
			ffprobePath := filepath.Join(binDir, "ffprobe")
			argsLog := filepath.Join(binDir, "restart-args.log")

			ffprobeScript := "#!/bin/sh\nprintf '{\"streams\":[{\"width\":720,\"height\":576}],\"frames\":[{}]}\\n'\n"
			ffmpegScript := "#!/bin/sh\n" +
				"start_num=0\n" +
				"prev=''\n" +
				"last=''\n" +
				"for arg in \"$@\"; do\n" +
				"  case \"$arg\" in\n" +
				"    -h) exit 0;;\n" +
				"    -hwaccels) printf 'Hardware acceleration methods:\\nvideotoolbox\\n'; exit 0;;\n" +
				"    -encoders) printf ' V..... h264_videotoolbox\\n V..... libx264\\n'; exit 0;;\n" +
				"    -filters) printf ' ... scale V->V\\n'; exit 0;;\n" +
				"    null) printf 'Output #0, null, to pipe:\\n  Stream #0:0: Video: wrapped_avframe, yuv420p10le(progressive), 600x480 [SAR 64:45 DAR 16:9], q=2-31\\n' >&2; exit 0;;\n" +
				"  esac\n" +
				"  if [ \"$prev\" = \"-start_number\" ]; then start_num=\"$arg\"; fi\n" +
				"  prev=\"$arg\"\n" +
				"  last=\"$arg\"\n" +
				"done\n" +
				"printf 'start=%s\\n' \"$start_num\" >> \"" + argsLog + "\"\n" +
				"dir=$(dirname \"$last\")\n" +
				"seg=$(printf 'seg_%05d.ts' \"$start_num\")\n" +
				"printf 'recovered-%s' \"$start_num\" > \"$dir/$seg\"\n" +
				"printf '#EXTM3U\\n#EXT-X-VERSION:3\\n#EXT-X-TARGETDURATION:2\\n#EXT-X-MEDIA-SEQUENCE:%s\\n#EXTINF:2.0,\\n%s\\n' \"$start_num\" \"$seg\" > \"$dir/stream.m3u8\"\n" +
				"exit 0\n"

			if err := os.WriteFile(ffmpegPath, []byte(ffmpegScript), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(ffprobePath, []byte(ffprobeScript), 0o755); err != nil {
				t.Fatal(err)
			}

			mediaPath := filepath.Join(t.TempDir(), "high10.mkv")
			if err := os.WriteFile(mediaPath, []byte("fixture"), 0o644); err != nil {
				t.Fatal(err)
			}

			transcodeRoot := t.TempDir()
			sessionID := "monitor-pending-cleanup-" + mode.name
			outDir := filepath.Join(transcodeRoot, sessionID)
			if err := os.MkdirAll(outDir, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(outDir, 0o700) })

			opts := TranscodeOpts{
				FFmpegPath:             ffmpegPath,
				InputPath:              mediaPath,
				OutputDir:              outDir,
				SessionID:              sessionID,
				SourceVideoCodec:       "h264",
				SourceVideoProfile:     "High 10",
				SourceVideoBitDepth:    10,
				SourceVideoProgressive: true,
				SourceVideoWidth:       720,
				SourceVideoHeight:      576,
				SourceVideoAspectRatio: "16:9",
				TargetCodecVideo:       "h264",
				TargetCodecAudio:       "aac",
				TargetResolution:       "480p",
				TargetBitrateKbps:      2000,
				SegmentDuration:        2,
				TotalDuration:          120,
				StartSegmentNumber:     3,
				HWAccel:                transcodeHWVideoToolbox,
			}

			session, err := StartTranscode(context.Background(), opts)
			if err != nil {
				t.Fatalf("StartTranscode() error: %v", err)
			}
			<-session.Done()

			sessions := NewSessionManager(0, 0)
			sessions.RegisterReconstructed(&Session{
				ID: sessionID, UserID: 1, ProfileID: "profile-1", MediaFileID: 42,
				PlayMethod: PlayTranscode, BasePlayMethod: PlayTranscode,
			})
			m := NewTranscodeManager()
			m.Sessions = sessions
			m.Config = func() TranscodeRuntimeConfig { return TranscodeRuntimeConfig{TranscodeDir: transcodeRoot} }
			m.RegisterTranscodeSession(sessionID, session)
			t.Cleanup(func() {
				_ = os.Chmod(outDir, 0o700)
				m.CloseTranscodeSession(sessionID, "")
			})

			var hookCalls atomic.Int32
			session.SetRestartHook(func(context.Context) {
				hookCalls.Add(1)
			})

			if err := os.WriteFile(filepath.Join(outDir, "seg_00004.ts"), []byte("stale-no-sar"), 0o644); err != nil {
				t.Fatal(err)
			}
			// Simulate an unverified first generation followed by a verified
			// incompatible restart targeting segment 10 under restricted permissions.
			session.mu.Lock()
			session.opts.vtOrientation = vtOrientationUncertain
			session.mu.Unlock()
			if err := os.Chmod(outDir, mode.perm); err != nil {
				t.Fatalf("chmod %o: %v", mode.perm, err)
			}
			if err := session.Restart(context.Background(), 20.0, 10); !errors.Is(err, ErrTranscodeCleanupFailed) {
				t.Fatalf("Restart(10) under %o = %v, want ErrTranscodeCleanupFailed", mode.perm, err)
			}

			// Production exit monitor runs past its 2s delay and must preserve
			// the pending-cleanup session (and its target segment 10) while the
			// parent playback session is live.
			synctest.Test(t, func(t *testing.T) {
				m.MonitorLocalTranscodeExit(sessionID, session)
				time.Sleep(3 * time.Second) //nolint:forbidigo // synctest advances virtual time past the monitor's two-second delay
				synctest.Wait()
			})

			if got := m.GetTranscodeSession(sessionID); got != session {
				t.Fatalf("MonitorLocalTranscodeExit dropped pending-cleanup session under %o", mode.perm)
			}
			if !session.NeedsCleanupRecovery() {
				t.Fatalf("NeedsCleanupRecovery() = false after monitor under %o, want true", mode.perm)
			}

			// Restore permissions and perform delayed recovery via
			// RecoverCleanupLocked: it must recover at segment 10 (not 3).
			if err := os.Chmod(outDir, 0o700); err != nil {
				t.Fatalf("restore chmod 0700: %v", err)
			}
			if err := m.RecoverCleanupLocked(context.Background(), sessionID, session); err != nil {
				t.Fatalf("RecoverCleanupLocked() error: %v", err)
			}
			<-session.Done()

			if session.Opts().StartSegmentNumber != 10 {
				t.Fatalf("recovered StartSegmentNumber = %d, want 10", session.Opts().StartSegmentNumber)
			}
			if hookCalls.Load() != 1 {
				t.Fatalf("restart hook calls = %d, want 1", hookCalls.Load())
			}
			if _, statErr := os.Stat(filepath.Join(outDir, "seg_00004.ts")); !os.IsNotExist(statErr) {
				t.Fatalf("stale seg_00004.ts survived delayed recovery, stat err = %v", statErr)
			}
			if _, statErr := os.Stat(filepath.Join(outDir, "seg_00010.ts")); statErr != nil {
				t.Fatalf("recovered seg_00010.ts missing: %v", statErr)
			}
		})
	}

	t.Run("bounded_eventual_expiration_and_genuine_crash_control", func(t *testing.T) {
		transcodeRoot := t.TempDir()
		m := NewTranscodeManager()
		m.Config = func() TranscodeRuntimeConfig { return TranscodeRuntimeConfig{TranscodeDir: transcodeRoot} }

		// 1. If the parent playback session is already gone when the exit
		// monitor runs, the pending-cleanup transcode is dropped immediately.
		sessions := NewSessionManager(0, 0)
		m.Sessions = sessions
		goneDir := filepath.Join(transcodeRoot, "gone-parent")
		if err := os.MkdirAll(goneDir, 0o700); err != nil {
			t.Fatal(err)
		}
		goneDone := make(chan struct{})
		close(goneDone)
		goneSession := &TranscodeSession{
			outputDir:           goneDir,
			done:                goneDone,
			staleCleanupPending: true,
			pendingCleanupSince: time.Now(),
			waitErr:             fmt.Errorf("%w: permission denied", ErrTranscodeCleanupFailed),
		}
		m.RegisterTranscodeSession("gone-parent", goneSession)
		synctest.Test(t, func(t *testing.T) {
			m.MonitorLocalTranscodeExit("gone-parent", goneSession)
			time.Sleep(3 * time.Second) //nolint:forbidigo // synctest advances virtual time past the monitor's two-second delay
			synctest.Wait()
		})
		if m.GetTranscodeSession("gone-parent") != nil {
			t.Fatal("pending-cleanup session whose parent session is gone stayed registered")
		}

		// 2. Even without SessionManager expiration, CleanupOrphanedTranscodes
		// enforces bounded retention for aged pending-cleanup sessions.
		m.Sessions = nil
		agedDir := filepath.Join(transcodeRoot, "aged-pending")
		if err := os.MkdirAll(agedDir, 0o700); err != nil {
			t.Fatal(err)
		}
		agedDone := make(chan struct{})
		close(agedDone)
		agedSession := &TranscodeSession{
			outputDir:           agedDir,
			done:                agedDone,
			staleCleanupPending: true,
			pendingCleanupSince: time.Now().Add(-pendingCleanupMaxAge - time.Minute),
			waitErr:             fmt.Errorf("%w: permission denied", ErrTranscodeCleanupFailed),
		}
		m.RegisterTranscodeSession("aged-pending", agedSession)
		if _, err := m.CleanupOrphanedTranscodes(); err != nil {
			t.Fatalf("CleanupOrphanedTranscodes() error: %v", err)
		}
		if m.GetTranscodeSession("aged-pending") != nil {
			t.Fatal("aged pending-cleanup session survived CleanupOrphanedTranscodes")
		}

		// 3. Control: a genuine FFmpeg crash is still dropped after 2s.
		crashDir := filepath.Join(transcodeRoot, "genuine-crash")
		if err := os.MkdirAll(crashDir, 0o700); err != nil {
			t.Fatal(err)
		}
		crashed := NewExitedTranscodeSessionForTest(crashDir, errors.New("signal: killed"))
		m.RegisterTranscodeSession("genuine-crash", crashed)
		synctest.Test(t, func(t *testing.T) {
			m.MonitorLocalTranscodeExit("genuine-crash", crashed)
			time.Sleep(3 * time.Second) //nolint:forbidigo // synctest advances virtual time past the monitor's two-second delay
			synctest.Wait()
		})
		if m.GetTranscodeSession("genuine-crash") != nil {
			t.Fatal("genuine crashed transcode stayed registered after monitor")
		}
	})
}

func TestRecoverCleanupLockedRespectsCancellationAndPreservesInFlight(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permission checks")
	}

	setupPendingSession := func(t *testing.T, probeGate bool) (*TranscodeManager, *TranscodeSession, string, string, string, string) {
		t.Helper()
		binDir := t.TempDir()
		ffmpegPath := filepath.Join(binDir, "ffmpeg")
		ffprobePath := filepath.Join(binDir, "ffprobe")
		launchLog := filepath.Join(binDir, "ffmpeg-launches.log")
		probeEntered := filepath.Join(binDir, "probe-entered")
		probeRelease := filepath.Join(binDir, "probe-release")

		ffprobeScript := "#!/bin/sh\nprintf '{\"streams\":[{\"width\":720,\"height\":576}],\"frames\":[{}]}\\n'\n"
		if probeGate {
			ffprobeScript = "#!/bin/sh\n" +
				"if [ -f \"" + filepath.Join(binDir, "enable-gate") + "\" ]; then\n" +
				"  touch \"" + probeEntered + "\"\n" +
				"  i=0\n" +
				"  while [ ! -f \"" + probeRelease + "\" ] && [ $i -lt 200 ]; do sleep 0.02; i=$((i+1)); done\n" +
				"fi\n" +
				"printf '{\"streams\":[{\"width\":720,\"height\":576}],\"frames\":[{}]}\\n'\n"
		}
		ffmpegScript := "#!/bin/sh\n" +
			"start_num=0\n" +
			"prev=''\n" +
			"last=''\n" +
			"for arg in \"$@\"; do\n" +
			"  case \"$arg\" in\n" +
			"    -h) exit 0;;\n" +
			"    -hwaccels) printf 'Hardware acceleration methods:\\nvideotoolbox\\n'; exit 0;;\n" +
			"    -encoders) printf ' V..... h264_videotoolbox\\n V..... libx264\\n'; exit 0;;\n" +
			"    -filters) printf ' ... scale V->V\\n'; exit 0;;\n" +
			"    null) printf 'Output #0, null, to pipe:\\n  Stream #0:0: Video: wrapped_avframe, yuv420p10le(progressive), 600x480 [SAR 64:45 DAR 16:9], q=2-31\\n' >&2; exit 0;;\n" +
			"  esac\n" +
			"  if [ \"$prev\" = \"-start_number\" ]; then start_num=\"$arg\"; fi\n" +
			"  prev=\"$arg\"\n" +
			"  last=\"$arg\"\n" +
			"done\n" +
			"printf 'launch:%s\\n' \"$start_num\" >> \"" + launchLog + "\"\n" +
			"dir=$(dirname \"$last\")\n" +
			"seg=$(printf 'seg_%05d.ts' \"$start_num\")\n" +
			"printf 'clean-%s' \"$start_num\" > \"$dir/$seg\"\n" +
			"exit 0\n"

		if err := os.WriteFile(ffmpegPath, []byte(ffmpegScript), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(ffprobePath, []byte(ffprobeScript), 0o755); err != nil {
			t.Fatal(err)
		}

		mediaPath := filepath.Join(t.TempDir(), "high10.mkv")
		if err := os.WriteFile(mediaPath, []byte("fixture"), 0o644); err != nil {
			t.Fatal(err)
		}

		outDir := t.TempDir()
		t.Cleanup(func() { _ = os.Chmod(outDir, 0o700) })

		opts := TranscodeOpts{
			FFmpegPath:             ffmpegPath,
			InputPath:              mediaPath,
			OutputDir:              outDir,
			SessionID:              "cancel-cleanup-session",
			SourceVideoCodec:       "h264",
			SourceVideoProfile:     "High 10",
			SourceVideoBitDepth:    10,
			SourceVideoProgressive: true,
			SourceVideoWidth:       720,
			SourceVideoHeight:      576,
			SourceVideoAspectRatio: "16:9",
			TargetCodecVideo:       "h264",
			TargetCodecAudio:       "aac",
			TargetResolution:       "480p",
			TargetBitrateKbps:      2000,
			SegmentDuration:        2,
			TotalDuration:          120,
			StartSegmentNumber:     3,
			HWAccel:                transcodeHWVideoToolbox,
		}
		session, err := StartTranscode(context.Background(), opts)
		if err != nil {
			t.Fatalf("StartTranscode() error: %v", err)
		}
		<-session.Done()
		if err := os.Remove(launchLog); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outDir, "seg_00004.ts"), []byte("stale-no-sar"), 0o644); err != nil {
			t.Fatal(err)
		}
		session.mu.Lock()
		session.opts.vtOrientation = vtOrientationUncertain
		session.mu.Unlock()
		if err := os.Chmod(outDir, 0o500); err != nil {
			t.Fatalf("chmod 0500: %v", err)
		}
		if err := session.Restart(context.Background(), 20.0, 10); !errors.Is(err, ErrTranscodeCleanupFailed) {
			t.Fatalf("Restart(10) under 0500 = %v, want ErrTranscodeCleanupFailed", err)
		}
		if err := os.Chmod(outDir, 0o700); err != nil {
			t.Fatalf("restore chmod 0700: %v", err)
		}

		m := NewTranscodeManager()
		m.RegisterTranscodeSession(opts.SessionID, session)
		t.Cleanup(func() { m.CloseTranscodeSession(opts.SessionID, "") })
		return m, session, launchLog, probeEntered, probeRelease, binDir
	}

	t.Run("already_canceled_before_and_after_lifecycle_lock", func(t *testing.T) {
		m, session, launchLog, _, _, _ := setupPendingSession(t, false)
		sessionID := session.Opts().SessionID

		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()

		if err := m.RecoverCleanupLocked(canceledCtx, sessionID, session); !errors.Is(err, context.Canceled) {
			t.Fatalf("RecoverCleanupLocked(canceled) = %v, want context.Canceled", err)
		}
		if err := session.RecoverPendingCleanup(canceledCtx); !errors.Is(err, context.Canceled) {
			t.Fatalf("RecoverPendingCleanup(canceled) = %v, want context.Canceled", err)
		}

		// Canceled while blocked waiting for the per-session lifecycle lock:
		// must check ctx.Err() after acquiring the lock and never launch FFmpeg.
		errCh := make(chan error, 1)
		func() {
			unlock := m.LockSessionLifecycle(sessionID)
			defer unlock()
			waitCtx, cancelWait := context.WithCancel(t.Context())
			defer cancelWait()
			go func() {
				errCh <- m.RecoverCleanupLocked(waitCtx, sessionID, session)
			}()
			waitForLifecycleRefs(t, m, sessionID, 2)
		}()

		if err := <-errCh; !errors.Is(err, context.Canceled) {
			t.Fatalf("RecoverCleanupLocked(canceled while waiting on lock) = %v, want context.Canceled", err)
		}
		if data, err := os.ReadFile(launchLog); !os.IsNotExist(err) {
			t.Fatalf("canceled cleanup retry launched FFmpeg: %q (err=%v)", string(data), err)
		}
		if !session.NeedsCleanupRecovery() {
			t.Fatal("NeedsCleanupRecovery() = false after canceled retries, want true")
		}
	})

	t.Run("mid_flight_cancellation_preserves_completion", func(t *testing.T) {
		m, session, launchLog, probeEntered, probeRelease, binDir := setupPendingSession(t, true)
		sessionID := session.Opts().SessionID
		// Bump source file size so the cached seek-20s orientation entry misses
		// and RecoverCleanupLocked enters the gated ffprobe inside s.restart.
		if err := os.WriteFile(session.Opts().InputPath, []byte("fixture-v2"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(binDir, "enable-gate"), []byte("1"), 0o644); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			errCh <- m.RecoverCleanupLocked(ctx, sessionID, session)
		}()

		deadline := time.Now().Add(2 * time.Second)
		for {
			if _, err := os.Stat(probeEntered); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("orientation probe did not enter during in-flight recovery")
			}
			waitTimer := time.NewTimer(10 * time.Millisecond)
			<-waitTimer.C
			waitTimer.Stop()
		}

		// Cancel caller after recovery has entered detached restart, then release probe.
		cancel()
		if err := os.WriteFile(probeRelease, []byte("go"), 0o644); err != nil {
			t.Fatal(err)
		}

		if err := <-errCh; err != nil {
			t.Fatalf("in-flight RecoverCleanupLocked() error after mid-flight cancel: %v", err)
		}
		<-session.Done()

		if session.NeedsCleanupRecovery() {
			t.Fatal("NeedsCleanupRecovery() = true after in-flight recovery completed")
		}
		if session.Opts().StartSegmentNumber != 10 {
			t.Fatalf("recovered StartSegmentNumber = %d, want 10", session.Opts().StartSegmentNumber)
		}
		data, err := os.ReadFile(launchLog)
		if err != nil || !strings.Contains(string(data), "launch:10") {
			t.Fatalf("expected FFmpeg launch at segment 10, log=%q err=%v", string(data), err)
		}
		if _, statErr := os.Stat(filepath.Join(session.Opts().OutputDir, "seg_00004.ts")); !os.IsNotExist(statErr) {
			t.Fatalf("stale seg_00004.ts survived in-flight recovery, stat err = %v", statErr)
		}
	})
}

func findFlagValues(args []string, flag string) ([]string, int) {
	var values []string
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			values = append(values, args[i+1])
		}
	}
	return values, len(values)
}
