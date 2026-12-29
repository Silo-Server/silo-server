package playback

import (
	"math"
	"math/big"
	"path/filepath"
	"strings"
	"testing"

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

	opts.SourceVideoAspectRatio = "16:9"
	args = buildPrepareFileArgs(opts, filepath.Join(t.TempDir(), "square.mp4"))
	if enc, encCount := findFlagValues(args, "-c:v"); encCount != 1 || enc[0] != "h264_videotoolbox" {
		t.Fatalf("square-pixel prepare args -c:v = %v, want [h264_videotoolbox]", enc)
	}
	if got, count := findFlagValues(args, "-bsf:v"); count != 0 {
		t.Fatalf("square-pixel prepare args got -bsf:v %v, want omitted", got)
	}
}

func TestVideoToolboxH264OutputSARReducesTo16BitBounds(t *testing.T) {
	opts := TranscodeOpts{
		SourceVideoWidth:       1920,
		SourceVideoHeight:      1080,
		SourceVideoAspectRatio: "2352941:1000000",
		TargetResolution:       "480p",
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

func findFlagValues(args []string, flag string) ([]string, int) {
	var values []string
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			values = append(values, args[i+1])
		}
	}
	return values, len(values)
}
