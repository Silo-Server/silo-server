package playback

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func withSDRCapabilitySeams(t *testing.T, configure func()) {
	t.Helper()
	prevScale := siloScaleSupported
	prevScaleCUDA := siloScaleCUDASupported
	prevScaleVT := siloScaleVTSupported
	prevVTVBR := vtVBRSupported
	prevQSVVME := qsvSupportsVME
	prevH264TF := nvencH264TFSupported
	prevHEVCQualityTF := nvencHEVCQualityTFSupported
	prevHEVCSplit := nvencHEVCSplitEncodeSupported
	configure()
	t.Cleanup(func() {
		siloScaleSupported = prevScale
		siloScaleCUDASupported = prevScaleCUDA
		siloScaleVTSupported = prevScaleVT
		vtVBRSupported = prevVTVBR
		qsvSupportsVME = prevQSVVME
		nvencH264TFSupported = prevH264TF
		nvencHEVCQualityTFSupported = prevHEVCQualityTF
		nvencHEVCSplitEncodeSupported = prevHEVCSplit
	})
}

func assertTokens(t *testing.T, args string, want, forbid []string) {
	t.Helper()
	for _, token := range want {
		if !strings.Contains(args, token) {
			t.Errorf("args missing %q:\n%s", token, args)
		}
	}
	for _, token := range forbid {
		if strings.Contains(args, token) {
			t.Errorf("args contain forbidden %q:\n%s", token, args)
		}
	}
}

func nvencSDRBaseOpts() TranscodeOpts {
	return TranscodeOpts{
		InputPath:              "/media/movie.mkv",
		OutputDir:              "/tmp/out",
		SessionID:              "sdr-nvenc",
		SourceVideoCodec:       "h264",
		SourceVideoBitDepth:    8,
		SourceVideoProgressive: true,
		SourceVideoWidth:       1920,
		SourceVideoHeight:      1080,
		SourceFrameRate:        23.976,
		TargetResolution:       "720p",
		TargetCodecVideo:       "h264",
		TargetCodecAudio:       "aac",
		TargetBitrateKbps:      2000,
		SegmentDuration:        2,
		HWAccel:                transcodeHWNVENC,
	}
}

func TestSDRPresetsNVENCH264(t *testing.T) {
	base := nvencSDRBaseOpts()

	t.Run("speed/balanced/quality with silo6 Blackwell capabilities", func(t *testing.T) {
		withSDRCapabilitySeams(t, func() {
			siloScaleCUDASupported = func(context.Context, string) bool { return true }
			nvencH264TFSupported = func(context.Context, string, string) bool { return true }
		})

		speed := base
		speed.TranscodePreset = TranscodePresetSpeed
		assertTokens(t, strings.Join(buildFFmpegArgs(speed), " "),
			[]string{
				"-hwaccel_flags +unsafe_output -threads 1",
				"-c:v h264_nvenc -rc:v vbr -profile:v high -preset p1 -cq:v 25 -b:v 0 -maxrate 2000k -bufsize 4000k",
				"-vf silo_scale_cuda=w=1280:h=720:algo=lanczos:format=nv12 -noautoscale",
				"-force_key_frames expr:gte(t,n_forced*2) -forced-idr 1 -g 60 -keyint_min 48 -no-scenecut 1",
			},
			[]string{"bwdif", "-spatial-aq", ",scale_cuda=w=1280"},
		)

		balanced := base
		balanced.TranscodePreset = TranscodePresetBalanced
		assertTokens(t, strings.Join(buildFFmpegArgs(balanced), " "),
			[]string{
				"-c:v h264_nvenc -rc:v vbr -profile:v high -preset p3 -cq:v 24 -b:v 0 -maxrate 2000k -bufsize 4000k",
				"-vf silo_scale_cuda=w=1280:h=720:algo=lanczos:format=nv12 -noautoscale",
				"-force_key_frames expr:gte(t,n_forced*2) -forced-idr 1 -g 60 -keyint_min 48 -no-scenecut 1",
			},
			[]string{"+unsafe_output", "bwdif", "-spatial-aq", ",scale_cuda=w=1280"},
		)

		quality := base
		quality.TranscodePreset = TranscodePresetQuality
		assertTokens(t, strings.Join(buildFFmpegArgs(quality), " "),
			[]string{
				"-c:v h264_nvenc -rc:v vbr -profile:v high -preset p7 -bf 4 -tf_level 4 -cq:v 24 -b:v 0 -maxrate 2000k -bufsize 4000k",
			},
			[]string{"+unsafe_output", "bwdif", "-spatial-aq"},
		)
	})

	t.Run("quality pre-Blackwell fallback and unpinned 1:1", func(t *testing.T) {
		quality := base
		quality.TranscodePreset = TranscodePresetQuality
		assertTokens(t, strings.Join(buildFFmpegArgs(quality), " "),
			[]string{
				"-c:v h264_nvenc -rc:v vbr -profile:v high -preset p7 -bf 4 -cq:v 24 -b:v 0 -maxrate 2000k -bufsize 4000k",
				"-vf scale_cuda=w=1280:h=720:interp_algo=lanczos:format=nv12 -noautoscale",
			},
			[]string{"-tf_level", ",scale_cuda=w=1280"},
		)

		oneToOne := base
		oneToOne.SourceVideoWidth, oneToOne.SourceVideoHeight = 0, 0
		oneToOne.TargetResolution = ""
		assertTokens(t, strings.Join(buildFFmpegArgs(oneToOne), " "),
			[]string{"-c:v h264_nvenc"},
			[]string{"-vf ", "scale_cuda", "bwdif"},
		)
	})
}

func TestSDRPresetsNVENCHEVC(t *testing.T) {
	hevcBase := nvencSDRBaseOpts()
	hevcBase.TargetCodecVideo = transcodeCodecHEVC
	hevcBase.SourceFrameRate = 59.94

	withSDRCapabilitySeams(t, func() {
		nvencHEVCSplitEncodeSupported = func(context.Context, string, string) bool { return true }
		nvencHEVCQualityTFSupported = func(context.Context, string, string) bool { return true }
	})

	med := hevcBase
	med.TranscodePreset = TranscodePresetBalanced
	assertTokens(t, strings.Join(buildFFmpegArgs(med), " "),
		[]string{
			"-c:v hevc_nvenc -rc:v vbr -profile:v main -preset p4 -split_encode_mode 2 -cq:v 24 -b:v 0 -maxrate 2000k -bufsize 4000k",
			"-force_key_frames expr:gte(t,n_forced*2) -forced-idr 1 -g 132 -keyint_min 120 -no-scenecut 1",
		},
		nil,
	)

	// Quality uses -preset p7 -tune hq + lookahead_level 3 + tf_level 4 while
	// retaining time-based -force_key_frames so HLS cuts stay aligned to the
	// synthetic timeline across fractional, VFR, and unknown-FPS inputs.
	hi := hevcBase
	hi.TranscodePreset = TranscodePresetQuality
	assertTokens(t, strings.Join(buildFFmpegArgs(hi), " "),
		[]string{
			"-c:v hevc_nvenc -rc:v vbr -profile:v main -preset p7 -tune hq -multipass qres -rc-lookahead 20 -lookahead_level 3 -bf 4 -tf_level 4 -cq:v 24 -b:v 0 -maxrate 2000k -bufsize 4000k",
			"-force_key_frames expr:gte(t,n_forced*2) -forced-idr 1 -g 132 -keyint_min 120 -no-scenecut 1",
		},
		[]string{"-tune uhq"},
	)

	// Pre-Blackwell / silo4 fallback omits tf_level/lookahead_level and keeps -force_key_frames.
	withSDRCapabilitySeams(t, func() {
		nvencHEVCSplitEncodeSupported = func(context.Context, string, string) bool { return false }
		nvencHEVCQualityTFSupported = func(context.Context, string, string) bool { return false }
	})
	hiFallback := hevcBase
	hiFallback.TranscodePreset = TranscodePresetQuality
	assertTokens(t, strings.Join(buildFFmpegArgs(hiFallback), " "),
		[]string{
			"-c:v hevc_nvenc -rc:v vbr -profile:v main -preset p5 -multipass qres -rc-lookahead 20 -cq:v 24 -b:v 0 -maxrate 2000k -bufsize 4000k",
			"-force_key_frames expr:gte(t,n_forced*2) -forced-idr 1 -g 132 -keyint_min 120 -no-scenecut 1",
		},
		[]string{"-tune uhq", "-tf_level", "-lookahead_level", "-bf "},
	)
}

func qsvSDRBaseOpts() TranscodeOpts {
	return TranscodeOpts{
		InputPath:              "/media/movie.mkv",
		OutputDir:              "/tmp/out",
		SessionID:              "sdr-qsv",
		SourceVideoCodec:       "h264",
		SourceVideoBitDepth:    8,
		SourceVideoProgressive: true,
		SourceVideoWidth:       1920,
		SourceVideoHeight:      1080,
		SourceFrameRate:        59.94,
		TargetResolution:       "720p",
		TargetCodecVideo:       "h264",
		TargetCodecAudio:       "aac",
		TargetBitrateKbps:      4000,
		SegmentDuration:        2,
		HWAccel:                transcodeHWQSV,
		HWDevice:               "/dev/dri/renderD130",
	}
}

func TestSDRPresetsIntelQSVArcDGPU(t *testing.T) {
	base := qsvSDRBaseOpts()

	for _, tc := range []struct {
		preset string
		codec  string
		want   []string
	}{
		{
			preset: TranscodePresetSpeed, codec: "h264",
			want: []string{
				"-init_hw_device qsv=qs:hw_any,child_device=/dev/dri/renderD130 -filter_hw_device qs -c:v:0 h264_qsv -threads:v:0 1 -async_depth 2 -hwaccel qsv -hwaccel_output_format qsv -noautorotate -extra_hw_frames 24",
				"-c:v h264_qsv -profile:v high -preset veryfast -async_depth 2 -bf 3 -mbbrc 1 -b:v 4000k -maxrate 4000001 -bufsize 8000k",
				"-vf vpp_qsv=w=trunc(oh*a/2+0.5)*2:h=720:scale_mode=ve:async_depth=2",
				"-g 120 -keyint_min 120 -forced_idr 1",
			},
		},
		{
			preset: TranscodePresetBalanced, codec: "h264",
			want: []string{
				"-c:v h264_qsv -profile:v high -preset medium -async_depth 2 -bf 3 -mbbrc 1 -b:v 4000k -maxrate 4000001 -bufsize 8000k",
			},
		},
		{
			preset: TranscodePresetQuality, codec: "h264",
			want: []string{
				"-c:v h264_qsv -profile:v high -preset slower -async_depth 2 -bf 3 -mbbrc 1 -b:v 4000k -maxrate 4000001 -bufsize 8000k",
			},
		},
		{
			preset: TranscodePresetBalanced, codec: "hevc",
			want: []string{
				"-c:v hevc_qsv -profile:v main -low_power 1 -preset medium -async_depth 2 -mbbrc 1 -extbrc 1 -gpb 0 -b:v 4000k -maxrate 4000001 -bufsize 8000k",
			},
		},
		{
			preset: TranscodePresetQuality, codec: "hevc",
			want: []string{
				"-c:v hevc_qsv -profile:v main -low_power 1 -preset slower -async_depth 2 -mbbrc 1 -extbrc 1 -gpb 0",
			},
		},
	} {
		opts := base
		opts.TranscodePreset = tc.preset
		opts.TargetCodecVideo = tc.codec
		assertTokens(t, strings.Join(buildFFmpegArgs(opts), " "), tc.want, []string{"-async_depth 1", "-bf 0", "-look_ahead 0", "hwmap="})
	}

	oneToOne := base
	oneToOne.TargetResolution = "1080p"
	assertTokens(t, strings.Join(buildFFmpegArgs(oneToOne), " "),
		[]string{"-c:v:0 h264_qsv", "-hwaccel qsv -hwaccel_output_format qsv"},
		[]string{"-vf ", "vpp_qsv", "scale_vaapi"},
	)
}

func TestSDRPresetsIntelQSVVMEAndVAAPI(t *testing.T) {
	base := qsvSDRBaseOpts()

	t.Run("VME iGPU QSV H.264/HEVC presets and VAAPI mode=default", func(t *testing.T) {
		withSDRCapabilitySeams(t, func() {
			qsvSupportsVME = func(context.Context, string, string) bool { return true }
		})

		low := base
		low.SourceVideoCodec = "hevc"
		low.SourceVideoBitDepth = 10
		low.TranscodePreset = TranscodePresetSpeed
		assertTokens(t, strings.Join(buildFFmpegArgs(low), " "),
			[]string{
				"-c:v:0 hevc_qsv -threads:v:0 1 -hwaccel qsv -hwaccel_output_format qsv -noautorotate -extra_hw_frames 24",
				"-c:v h264_qsv -profile:v high -low_power 1 -preset medium -mbbrc 1 -b:v 4000k -maxrate 4000001 -bufsize 8000k",
				"-vf vpp_qsv=w=trunc(oh*a/2+0.5)*2:h=720:format=nv12:scale_mode=ve",
			},
			[]string{"-async_depth 2", "async_depth=2"},
		)

		med := base
		med.TranscodePreset = TranscodePresetBalanced
		assertTokens(t, strings.Join(buildFFmpegArgs(med), " "),
			[]string{"-c:v h264_qsv -profile:v high -low_power 0 -preset faster -mbbrc 1 -b:v 4000k -maxrate 4000k -bufsize 8000k"},
			[]string{"4000001"},
		)

		hi := base
		hi.TranscodePreset = TranscodePresetQuality
		assertTokens(t, strings.Join(buildFFmpegArgs(hi), " "),
			[]string{"-c:v h264_qsv -profile:v high -low_power 0 -preset veryslow -mbbrc 1 -b:v 4000k -maxrate 4000k -bufsize 8000k"},
			nil,
		)

		hevcHi := base
		hevcHi.TargetCodecVideo = "hevc"
		hevcHi.TranscodePreset = TranscodePresetQuality
		assertTokens(t, strings.Join(buildFFmpegArgs(hevcHi), " "),
			[]string{"-c:v hevc_qsv -profile:v main -low_power 1 -preset veryslow -mbbrc 1 -extbrc 1 -gpb 0 -b:v 4000k -maxrate 4000001 -bufsize 8000k"},
			[]string{"-async_depth 2"},
		)

		vaapiLow := base
		vaapiLow.HWAccel = transcodeHWVAAPI
		vaapiLow.vaapiRateControl = vaapiRateControlVBR
		vaapiLow.TranscodePreset = TranscodePresetSpeed
		assertTokens(t, strings.Join(buildFFmpegArgs(vaapiLow), " "),
			[]string{
				"-c:v h264_vaapi -profile:v high -low_power 1 -bf 0 -rc_mode VBR -b:v 4000k -maxrate 4000k -bufsize 8000k",
				"-vf scale_vaapi=w=-2:h=720:format=nv12:mode=default:extra_hw_frames=24",
			},
			[]string{"mode=hq"},
		)
	})

	t.Run("non-VME VAAPI uses mode=hq and quality ladder", func(t *testing.T) {
		vaapiOpts := base
		vaapiOpts.HWAccel = transcodeHWVAAPI
		vaapiOpts.vaapiRateControl = vaapiRateControlVBR
		for preset, wantQuality := range map[string]string{
			TranscodePresetSpeed:    "-quality 7",
			TranscodePresetBalanced: "-quality 4",
			TranscodePresetQuality:  "-quality 1",
		} {
			o := vaapiOpts
			o.TranscodePreset = preset
			assertTokens(t, strings.Join(buildFFmpegArgs(o), " "),
				[]string{
					"-c:v h264_vaapi -profile:v high " + wantQuality + " -rc_mode VBR -b:v 4000k -maxrate 4000k -bufsize 8000k",
					"-vf scale_vaapi=w=-2:h=720:format=nv12:mode=hq:extra_hw_frames=24",
				},
				[]string{"-low_power", "mode=default"},
			)
		}
	})
}

func TestSDRPresetsVideoToolbox(t *testing.T) {
	vtFFmpeg := videoToolboxTestFFmpeg(t)
	base := TranscodeOpts{
		FFmpegPath:             vtFFmpeg,
		InputPath:              "/media/movie.mkv",
		OutputDir:              "/tmp/out",
		SessionID:              "sdr-vt",
		SourceVideoCodec:       "h264",
		SourceVideoBitDepth:    8,
		SourceVideoProgressive: true,
		SourceVideoWidth:       1920,
		SourceVideoHeight:      1080,
		SourceFrameRate:        23.976,
		TargetResolution:       "720p",
		TargetCodecVideo:       "h264",
		TargetCodecAudio:       "aac",
		TargetBitrateKbps:      2000,
		SegmentDuration:        2,
		HWAccel:                transcodeHWVideoToolbox,
	}

	t.Run("silo6 Metal silo_scale_vt and VBR+Lookahead presets", func(t *testing.T) {
		withSDRCapabilitySeams(t, func() {
			siloScaleVTSupported = func(context.Context, string) bool { return true }
			vtVBRSupported = func(context.Context, string) bool { return true }
		})

		low := base
		low.TranscodePreset = TranscodePresetSpeed
		assertTokens(t, strings.Join(buildFFmpegArgs(low), " "),
			[]string{
				"-init_hw_device videotoolbox=vt -hwaccel videotoolbox -hwaccel_output_format videotoolbox_vld",
				"-c:v h264_videotoolbox -profile:v high -b:v 2000k -vbr 1 -maxrate 2000k -vbv_buf_dur 2.0 -prio_speed 1 -bf 2 -spatial_aq 0",
				"-vf silo_scale_vt=w=-2:h=720:format=nv12:kernel=lanczos3",
				"-g 60 -keyint_min 60",
			},
			[]string{"-pix_fmt yuv420p", "bwdif", "-noautorotate", "-lookahead"},
		)

		med := base
		med.TranscodePreset = TranscodePresetBalanced
		assertTokens(t, strings.Join(buildFFmpegArgs(med), " "),
			[]string{"-b:v 2000k -vbr 1 -maxrate 2000k -vbv_buf_dur 2.5 -prio_speed 0 -bf 2 -lookahead 4 -spatial_aq 0"},
			[]string{"-pix_fmt yuv420p", "-noautorotate"},
		)

		hi := base
		hi.TranscodePreset = TranscodePresetQuality
		assertTokens(t, strings.Join(buildFFmpegArgs(hi), " "),
			[]string{"-b:v 2000k -vbr 1 -maxrate 2000k -vbv_buf_dur 4.0 -prio_speed 0 -bf 2 -lookahead 16 -spatial_aq 0"},
			[]string{"-pix_fmt yuv420p", "-noautorotate"},
		)

		// 8-bit progressive 1:1 omits -vf completely.
		oneToOne := base
		oneToOne.TargetResolution = "1080p"
		assertTokens(t, strings.Join(buildFFmpegArgs(oneToOne), " "),
			[]string{"-hwaccel_output_format videotoolbox_vld"},
			[]string{"-vf ", "silo_scale_vt", "scale_vt", "bwdif", "-noautorotate"},
		)

		// 10-bit HEVC progressive 1:1 uses silo_scale_vt=w=iw:h=ih:format=nv12:kernel=lanczos3.
		tenBit1to1 := base
		tenBit1to1.SourceVideoCodec = "hevc"
		tenBit1to1.SourceVideoBitDepth = 10
		tenBit1to1.TargetResolution = "1080p"
		assertTokens(t, strings.Join(buildFFmpegArgs(tenBit1to1), " "),
			[]string{"-vf silo_scale_vt=w=iw:h=ih:format=nv12:kernel=lanczos3"},
			[]string{"-noautorotate"},
		)
	})

	t.Run("silo4/stock 8-bit fallback uses stock scale_vt and avoids -maxrate starvation", func(t *testing.T) {
		low := base
		low.TranscodePreset = TranscodePresetSpeed
		assertTokens(t, strings.Join(buildFFmpegArgs(low), " "),
			[]string{
				"-init_hw_device videotoolbox=vt -hwaccel videotoolbox -hwaccel_output_format videotoolbox_vld",
				"-b:v 2000k -prio_speed 1 -qmin -1 -qmax -1 -bf 2 -spatial_aq 0",
				"-vf scale_vt=w=-2:h=720",
			},
			[]string{"-vbr", "-maxrate", "-lookahead", "silo_scale_vt", "-pix_fmt yuv420p", "-noautorotate"},
		)
	})
}

func TestSDRPresetsVideoToolbox10BitStockFallback(t *testing.T) {
	base := TranscodeOpts{
		FFmpegPath:             videoToolboxTestFFmpeg(t),
		InputPath:              "/media/movie.mkv",
		OutputDir:              "/tmp/out",
		SessionID:              "sdr-vt-10bit",
		SourceVideoCodec:       "hevc",
		SourceVideoBitDepth:    10,
		SourceVideoProgressive: true,
		SourceVideoWidth:       1920,
		SourceVideoHeight:      1080,
		SourceFrameRate:        23.976,
		TargetResolution:       "720p",
		TargetCodecVideo:       "h264",
		TargetCodecAudio:       "aac",
		TargetBitrateKbps:      2000,
		SegmentDuration:        2,
		HWAccel:                transcodeHWVideoToolbox,
	}

	// 10-bit scaled without silo_scale_vt lands in system memory and converts to 8-bit yuv420p.
	assertTokens(t, strings.Join(buildFFmpegArgs(base), " "),
		[]string{
			"-hwaccel videotoolbox",
			"-pix_fmt yuv420p",
			"-vf scale=-2:720:flags=lanczos",
		},
		[]string{"videotoolbox_vld", "scale_vt", "silo_scale_vt"},
	)

	// 10-bit 1:1 without silo_scale_vt lands in system memory with format=yuv420p.
	tenBit1to1 := base
	tenBit1to1.TargetResolution = "1080p"
	assertTokens(t, strings.Join(buildFFmpegArgs(tenBit1to1), " "),
		[]string{
			"-hwaccel videotoolbox",
			"-pix_fmt yuv420p",
			"-vf format=yuv420p",
		},
		[]string{"videotoolbox_vld", "scale_vt", "silo_scale_vt"},
	)
}

func TestSDRPresetsCPU(t *testing.T) {
	base := TranscodeOpts{
		InputPath:              "/media/movie.mkv",
		OutputDir:              "/tmp/out",
		SessionID:              "sdr-cpu",
		SourceVideoCodec:       "h264",
		SourceVideoBitDepth:    8,
		SourceVideoProgressive: true,
		SourceVideoWidth:       1920,
		SourceVideoHeight:      1080,
		SourceFrameRate:        23.976,
		TargetResolution:       "720p",
		TargetCodecVideo:       "h264",
		TargetCodecAudio:       "aac",
		TargetBitrateKbps:      2000,
		SegmentDuration:        2,
		HWAccel:                HWAccelNone,
		FastStart:              true,
	}

	t.Run("libx264 speed/balanced/quality with silo_scale and fallback", func(t *testing.T) {
		withSDRCapabilitySeams(t, func() {
			siloScaleSupported = func(context.Context, string) bool { return true }
		})

		low := base
		low.TranscodePreset = TranscodePresetSpeed
		assertTokens(t, strings.Join(buildFFmpegArgs(low), " "),
			[]string{
				"-c:v libx264 -preset superfast -crf 23 -pix_fmt yuv420p -profile:v high -level 4.1 -x264-params open-gop=0:mbtree=1:rc-lookahead=10:trellis=1:aq-mode=2:aq-strength=0.8:deblock=-1,-1 -maxrate 2000k -bufsize 4000k",
				"-vf silo_scale=w=-2:h=720:algo=lanczos:format=yuv420p",
			},
			[]string{"bwdif", "sliced-threads=1", "rc-lookahead=0"},
		)
		// Speed preset omits input decode -threads (auto threading).
		lowArgs := strings.Join(buildFFmpegArgs(low), " ")
		beforeInput, _, _ := strings.Cut(lowArgs, " -i ")
		if strings.Contains(beforeInput, "-threads ") {
			t.Errorf("CPU speed preset should omit decode -threads before -i: %s", beforeInput)
		}

		med := base
		med.TranscodePreset = TranscodePresetBalanced
		assertTokens(t, strings.Join(buildFFmpegArgs(med), " "),
			[]string{
				"-c:v libx264 -preset faster -crf 22 -pix_fmt yuv420p -profile:v high -level 4.1 -x264-params open-gop=0:mbtree=1:rc-lookahead=15:trellis=1:aq-mode=2:aq-strength=0.8:deblock=-1,-1",
			},
			[]string{"bwdif"},
		)

		hi := base
		hi.TranscodePreset = TranscodePresetQuality
		assertTokens(t, strings.Join(buildFFmpegArgs(hi), " "),
			[]string{
				"-c:v libx264 -preset medium -crf 21 -pix_fmt yuv420p -profile:v high -level 4.1 -x264-params open-gop=0:mbtree=1:rc-lookahead=25:trellis=1:aq-mode=2:aq-strength=0.8:deblock=-1,-1",
			},
			[]string{"bwdif"},
		)

		// 8-bit progressive 1:1 omits -vf; 10-bit progressive 1:1 emits format=yuv420p.
		oneToOne := base
		oneToOne.TargetResolution = "1080p"
		assertTokens(t, strings.Join(buildFFmpegArgs(oneToOne), " "), nil, []string{"-vf ", "silo_scale", "scale=", "bwdif"})

		tenBit1to1 := oneToOne
		tenBit1to1.SourceVideoBitDepth = 10
		assertTokens(t, strings.Join(buildFFmpegArgs(tenBit1to1), " "), []string{"-vf format=yuv420p"}, []string{"silo_scale", "bwdif"})
	})

	t.Run("libx265 omits output -threads and sets x265-params cleanly", func(t *testing.T) {
		hevc := base
		hevc.TargetCodecVideo = transcodeCodecHEVC
		hevc.SourceFrameRate = 59.94
		hevc.TranscodePreset = TranscodePresetQuality
		args := strings.Join(buildFFmpegArgs(hevc), " ")
		_, afterInput, _ := strings.Cut(args, " -i ")
		if strings.Contains(afterInput, " -threads ") {
			t.Errorf("libx265 must omit output -threads after -i: %s", afterInput)
		}
		want := []string{
			"-c:v libx265 -preset veryfast -crf 22 -pix_fmt yuv420p",
			"keyint=120:min-keyint=120:scenecut=0:open-gop=0:info=0:pools=",
			":frame-threads=4:",
			"rc-lookahead=20:bframes=4:aq-mode=2:rskip=2:rskip-edge-threshold=2:sao=0:strong-intra-smoothing=0:subme=3:merange=25:ctu=32:max-tu-size=32",
			"-vf scale=-2:720:flags=lanczos",
		}
		if runtime.GOARCH == "amd64" {
			want = append(want, ":asm=avx512:")
		}
		assertTokens(t, args, want, []string{"bwdif"})

		// Unknown FPS omits keyint/min-keyint so -force_key_frames drives segment cadence.
		unknownFPS := hevc
		unknownFPS.SourceFrameRate = 0
		assertTokens(t, strings.Join(buildFFmpegArgs(unknownFPS), " "),
			[]string{"-x265-params scenecut=0:open-gop=0:info=0:pools="},
			[]string{"keyint=", "min-keyint="},
		)
	})
}

func writeSDRProbeFakeFFmpeg(t *testing.T) (bin, modeFile string, countCalls func() int) {
	t.Helper()
	dir := t.TempDir()
	counterFile := filepath.Join(dir, "count")
	modeFile = filepath.Join(dir, "mode")
	bin = filepath.Join(dir, "fake-ffmpeg.sh")

	script := `#!/bin/sh
echo 1 >> ` + counterFile + `
mode="$(cat ` + modeFile + `)"
case " $* " in
  *" -filters "*)
    if [ "$mode" = "silo6" ]; then
      printf ' ... silo_scale        V->V\n ... silo_scale_cuda   V->V\n ... silo_scale_vt     V->V\n'
    else
      printf ' ... scale             V->V\n'
    fi
    exit 0
    ;;
  *" -h encoder=h264_videotoolbox "*)
    if [ "$mode" = "silo6" ]; then
      printf '  -vbr <boolean>\n  -lookahead <int>\n  -vbv_buf_dur <double>\n'
    else
      printf '  -prio_speed <boolean>\n'
    fi
    exit 0
    ;;
  *" -low_power 0 "*)
    if [ "$mode" = "arc" ]; then
      echo "[h264_qsv @ 0x1] VDENC: ON" >&2
      exit 0
    fi
    echo "[h264_qsv @ 0x1] VDENC: OFF" >&2
    exit 0
    ;;
esac
exit 0
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	countCalls = func() int {
		data, err := os.ReadFile(counterFile)
		if err != nil {
			return 0
		}
		return len(strings.Split(strings.TrimSpace(string(data)), "\n"))
	}
	return bin, modeFile, countCalls
}

func TestSDRCapabilityProbesCachingAndInvalidation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script fake ffmpeg")
	}
	bin, modeFile, countCalls := writeSDRProbeFakeFFmpeg(t)
	InvalidateHWProbeCache()
	t.Cleanup(InvalidateHWProbeCache)

	// 1. silo4 binary: filters & VT VBR probe false and cache permanently.
	if err := os.WriteFile(modeFile, []byte("silo4"), 0o644); err != nil {
		t.Fatal(err)
	}
	bg := context.Background()
	if supportsSiloScale(bg, bin) || supportsSiloScaleCUDA(bg, bin) || supportsSiloScaleVT(bg, bin) || supportsVideoToolboxVBR(bg, bin) {
		t.Fatal("silo4/5 fake ffmpeg unexpectedly reported silo6 capabilities")
	}
	callsAfterSilo4 := countCalls()
	if callsAfterSilo4 != 2 {
		t.Fatalf("silo4 probes ran %d subprocesses, want 2", callsAfterSilo4)
	}
	_ = supportsSiloScale(bg, bin)
	_ = supportsSiloScaleCUDA(bg, bin)
	_ = supportsVideoToolboxVBR(bg, bin)
	if countCalls() != callsAfterSilo4 {
		t.Fatalf("cached silo4 probes re-ran ffmpeg: got %d, want %d", countCalls(), callsAfterSilo4)
	}

	// 2. After InvalidateHWProbeCache, silo6 binary reports true.
	if err := os.WriteFile(modeFile, []byte("silo6"), 0o644); err != nil {
		t.Fatal(err)
	}
	InvalidateHWProbeCache()
	if !supportsSiloScale(bg, bin) || !supportsSiloScaleCUDA(bg, bin) || !supportsSiloScaleVT(bg, bin) || !supportsVideoToolboxVBR(bg, bin) {
		t.Fatal("silo6 fake ffmpeg should report all silo6 capabilities")
	}

	// 3. QSV VME probe distinguishes Arc VDENC: ON (cached definite false) from VME iGPU VDENC: OFF (true).
	if err := os.WriteFile(modeFile, []byte("arc"), 0o644); err != nil {
		t.Fatal(err)
	}
	if probeQSVSupportsVME(context.Background(), bin, "/dev/dri/renderD130") {
		t.Fatal("Arc VDENC: ON must report qsvSupportsVME=false")
	}
	callsAfterArc := countCalls()
	if probeQSVSupportsVME(context.Background(), bin, "/dev/dri/renderD130") || countCalls() != callsAfterArc {
		t.Fatalf("definite Arc VDENC: ON verdict was not cached: calls=%d want %d", countCalls(), callsAfterArc)
	}
	if err := os.WriteFile(modeFile, []byte("igpu"), 0o644); err != nil {
		t.Fatal(err)
	}
	InvalidateHWProbeCache()
	if !probeQSVSupportsVME(context.Background(), bin, "/dev/dri/renderD128") {
		t.Fatal("VME iGPU VDENC: OFF must report qsvSupportsVME=true")
	}
}

func TestNVENCProbeRejectsSilo5SoftDowngrade(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script fake ffmpeg")
	}
	smoke := strings.Join(nvencFeatureSmokeArgs("", "hevc_nvenc", "-tf_level", "4"), " ")
	if !strings.Contains(smoke, "-loglevel warning") {
		t.Fatalf("nvencFeatureSmokeArgs must use -loglevel warning to observe silo6 soft downgrades: %s", smoke)
	}

	dir := t.TempDir()
	modeFile := filepath.Join(dir, "mode")
	bin := filepath.Join(dir, "fake-nvenc-ffmpeg.sh")
	script := `#!/bin/sh
mode="$(cat ` + modeFile + `)"
if [ "$mode" = "downgrade" ]; then
  case " $* " in
    *" -tf_level 4 "*)
      echo "[nvenc @ 0x1] Temporal filtering (tf_level=4) not supported by the device; disabling temporal filtering" >&2
      ;;
    *" -split_encode_mode 2 "*)
      echo "[hevc_nvenc @ 0x1] Split frame encoding (split_encode_mode=2) requires >1 NVENC engine (device reports 1); falling back to auto" >&2
      ;;
  esac
fi
exit 0
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	InvalidateHWProbeCache()
	t.Cleanup(InvalidateHWProbeCache)

	if err := os.WriteFile(modeFile, []byte("downgrade"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if probeNVENCHEVCQualityTF(ctx, bin, "") {
		t.Fatal("soft-downgraded HEVC tf_level must probe false")
	}
	if probeNVENCH264TF(ctx, bin, "") {
		t.Fatal("soft-downgraded H.264 tf_level must probe false")
	}
	if probeNVENCHEVCSplitEncode(ctx, bin, "") {
		t.Fatal("soft-downgraded -split_encode_mode must probe false")
	}

	if err := os.WriteFile(modeFile, []byte("native"), 0o644); err != nil {
		t.Fatal(err)
	}
	InvalidateHWProbeCache()
	if !probeNVENCHEVCQualityTF(ctx, bin, "") || !probeNVENCH264TF(ctx, bin, "") || !probeNVENCHEVCSplitEncode(ctx, bin, "") {
		t.Fatal("native Blackwell NVENC probes should return true when no downgrade warning is emitted")
	}
}

func TestSDRCapabilityProbesRespectContextCancellation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script fake ffmpeg")
	}
	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	bin := filepath.Join(dir, "slow-ffmpeg.sh")
	script := "#!/bin/sh\necho 1 > " + started + "\nsleep 10\nexit 0\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	InvalidateHWProbeCache()
	t.Cleanup(InvalidateHWProbeCache)

	withSDRCapabilitySeams(t, func() {
		siloScaleVTSupported = supportsSiloScaleVT
		vtVBRSupported = supportsVideoToolboxVBR
	})

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	opts := TranscodeOpts{
		FFmpegPath:       bin,
		HWAccel:          transcodeHWVideoToolbox,
		TargetCodecVideo: transcodeCodecH264,
		TargetResolution: "720p",
	}
	start := time.Now()
	_, err := resolveSDRCapabilitiesContext(ctx, opts)
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("resolveSDRCapabilitiesContext err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed > time.Second {
		t.Fatalf("canceled probe blocked for %v, expected immediate return on context cancellation", elapsed)
	}
}

func TestRecipeCardAndStreamTokenPreserveSDRPresetAndFrameRate(t *testing.T) {
	opts := TranscodeOpts{
		SessionID:       "sess-1",
		InputPath:       "/media/movie.mkv",
		SourceFrameRate: 59.94,
		TranscodePreset: TranscodePresetQuality,
		SegmentDuration: 2,
	}
	card := NewRecipeCard(7, "prof-1", 42, "http://node-1:8080", opts)
	if card.SourceFrameRate != 59.94 || card.TranscodePreset != TranscodePresetQuality {
		t.Fatalf("NewRecipeCard lost fields: %+v", card)
	}
	claims := card.ToClaims()
	if claims.SourceFrameRate != 59.94 || claims.TranscodePreset != TranscodePresetQuality {
		t.Fatalf("ToClaims lost fields: %+v", claims)
	}
	rebuiltCard := RecipeCardFromClaims(&claims)
	if rebuiltCard.SourceFrameRate != 59.94 || rebuiltCard.TranscodePreset != TranscodePresetQuality {
		t.Fatalf("RecipeCardFromClaims lost fields: %+v", rebuiltCard)
	}
	rebuiltOpts := rebuiltCard.TranscodeOpts("/tmp/out", "/usr/bin/ffmpeg", nil)
	if rebuiltOpts.SourceFrameRate != 59.94 || rebuiltOpts.TranscodePreset != TranscodePresetQuality {
		t.Fatalf("TranscodeOpts lost fields: %+v", rebuiltOpts)
	}

	// Legacy card with empty preset / zero FPS decodes cleanly and defaults to balanced + 30fps GOP.
	legacy := RecipeCard{SessionID: "legacy", SegmentDuration: 2}
	legacyOpts := legacy.TranscodeOpts("/tmp/out", "/usr/bin/ffmpeg", nil)
	if NormalizeTranscodePreset(legacyOpts.TranscodePreset) != TranscodePresetBalanced {
		t.Fatalf("legacy preset = %q, want balanced", NormalizeTranscodePreset(legacyOpts.TranscodePreset))
	}
	if got := segmentGOPFrames(legacyOpts); got != 60 {
		t.Fatalf("legacy GOP = %d, want 60", got)
	}
}
