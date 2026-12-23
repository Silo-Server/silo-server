package playback

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/tonemap"
)

func withSDRCapabilitySeams(t *testing.T, configure func()) {
	t.Helper()
	prevScale := siloScaleSupported
	prevScaleCUDA := siloScaleCUDASupported
	prevScaleVT := siloScaleVTSupported
	prevVTVBR := vtVBRSupported
	prevAMD := isAMDDRMDevice
	prevRadeon := isRadeon780M
	prevQSVVME := qsvSupportsVME
	prevIntelLP := intelLowPowerSupported
	prevQSVNativeDec := qsvNativeDecoderSupported
	prevQSVVPP := qsvVPPCapabilities
	prevH264TF := nvencH264TFSupported
	prevHEVCQualityTF := nvencHEVCQualityTFSupported
	prevHEVCSplit := nvencHEVCSplitEncodeSupported
	configure()
	t.Cleanup(func() {
		siloScaleSupported = prevScale
		siloScaleCUDASupported = prevScaleCUDA
		siloScaleVTSupported = prevScaleVT
		vtVBRSupported = prevVTVBR
		isAMDDRMDevice = prevAMD
		isRadeon780M = prevRadeon
		qsvSupportsVME = prevQSVVME
		intelLowPowerSupported = prevIntelLP
		qsvNativeDecoderSupported = prevQSVNativeDec
		qsvVPPCapabilities = prevQSVVPP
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
				"-threads 1",
				"-c:v h264_nvenc -rc:v vbr -profile:v high -preset p1 -cq:v 25 -b:v 0 -maxrate 2000k -bufsize 4000k",
				"-vf silo_scale_cuda=w=1280:h=720:algo=lanczos:format=nv12 -noautoscale",
				"-force_key_frames expr:gte(t,n_forced*2) -forced-idr 1 -g 60 -keyint_min 48 -no-scenecut 1",
			},
			[]string{"+unsafe_output", "bwdif", "-spatial-aq", ",scale_cuda=w=1280"},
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

// VP9 uses VAAPI decode. At the same height, 1917 pixels must
// round to 1918 instead of being cropped to 1916 by the encoder.
func TestQSVScalesOddWidthAtSourceHeight(t *testing.T) {
	opts := qsvSDRBaseOpts()
	opts.SourceVideoCodec = "vp9"
	opts.SourceVideoWidth = 1917
	opts.TargetResolution = "1080p"
	assertTokens(t, strings.Join(buildFFmpegArgs(opts), " "),
		[]string{"-vf scale_vaapi=w=-2:h=1080:format=nv12"}, nil)
}

// Intel's QSV HEVC decoder hangs the GPU on some files that VAAPI decodes with
// the same driver (#6771), so HEVC decodes through VAAPI and only encodes on
// QSV, on every Intel GPU and under each name the codec goes by. One decode
// thread keeps VAAPI from holding an extra 4K surface for each of the others.
func TestQSVDecodesHEVCThroughVAAPI(t *testing.T) {
	for _, codec := range []string{"hevc", "h265", "hvc1", "HEV1"} {
		for _, resolution := range []string{"1080p", "2160p"} {
			opts := qsvSDRBaseOpts()
			opts.SourceVideoCodec = codec
			opts.SourceVideoBitDepth = 10
			opts.SourceVideoWidth, opts.SourceVideoHeight = 3840, 2160
			opts.TargetResolution = resolution
			assertTokens(t, strings.Join(buildFFmpegArgs(resolveSDRCapabilities(opts)), " "),
				[]string{"-hwaccel vaapi -hwaccel_output_format vaapi -threads:v:0 1 -noautorotate", ",hwmap=derive_device=qsv,format=qsv", "-c:v h264_qsv"},
				[]string{"hevc_qsv", "-hwaccel qsv", "vpp_qsv"})
		}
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
				"-c:v:0 h264_qsv -threads:v:0 1 -async_depth 8 -hwaccel qsv",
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
		[]string{"-vf ", "vpp_qsv", "scale_vaapi", "-async_depth 8"},
	)
}

func TestQSVDecodeDepthFollowsDeviceLoadOnRestart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script fake ffmpeg")
	}
	resetDeviceLoad(t)
	opts := qsvSDRBaseOpts()
	fakeOpenableDevices(t, opts.HWDevice)
	opts.OutputDir = t.TempDir()
	opts.FFmpegPath = filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(opts.FFmpegPath, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	session, err := StartTranscode(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	check := func(depth string) {
		t.Helper()
		<-session.Done()
		input, _, _ := strings.Cut(strings.Join(session.cmd.Args, " "), " -i ")
		assertTokens(t, input, []string{"-async_depth " + depth + " -hwaccel qsv"}, nil)
	}
	check("8")
	_, release := AcquireHWDevice(opts.HWDevice, opts.HWAccel)
	defer release()
	if err := session.Restart(t.Context(), 6, 3); err != nil {
		t.Fatal(err)
	}
	check("2")
	release()
	if err := session.Restart(t.Context(), 12, 6); err != nil {
		t.Fatal(err)
	}
	check("8")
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
				"-init_hw_device qsv=qs@va -filter_hw_device va -hwaccel vaapi -hwaccel_output_format vaapi -threads:v:0 1 -noautorotate",
				"-c:v h264_qsv -profile:v high -low_power 1 -preset medium -mbbrc 1 -b:v 4000k -maxrate 4000001 -bufsize 8000k",
				"-vf scale_vaapi=w=-2:h=720:format=nv12:mode=default:extra_hw_frames=24,hwmap=derive_device=qsv,format=qsv",
			},
			[]string{"-async_depth 2", "async_depth=2"},
		)

		// The same iGPU still decodes H.264 with QSV, without the dGPU's queue limits.
		avc := base
		avc.TranscodePreset = TranscodePresetSpeed
		assertTokens(t, strings.Join(buildFFmpegArgs(avc), " "),
			[]string{
				"-c:v:0 h264_qsv -threads:v:0 1 -hwaccel qsv -hwaccel_output_format qsv -noautorotate -extra_hw_frames 24",
				"-vf vpp_qsv=w=trunc(oh*a/2+0.5)*2:h=720:scale_mode=ve",
			},
			[]string{"-async_depth 2", "async_depth=2"},
		)

		med := base
		med.TranscodePreset = TranscodePresetBalanced
		assertTokens(t, strings.Join(buildFFmpegArgs(med), " "),
			[]string{"-c:v h264_qsv -profile:v high -low_power 0 -preset faster -mbbrc 1 -b:v 4000k -maxrate 4000k -bufsize 8000k"},
			[]string{"4000001", "-async_depth 8"},
		)

		hevc := med
		hevc.TargetCodecVideo = transcodeCodecHEVC
		assertTokens(t, strings.Join(buildFFmpegArgs(hevc), " "),
			[]string{"-c:v:0 h264_qsv -threads:v:0 1 -async_depth 8 -hwaccel qsv", "-c:v hevc_qsv -profile:v main -low_power 1"},
			[]string{"async_depth=8"},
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

func TestAMDVAAPILiveH264Presets(t *testing.T) {
	withSDRCapabilitySeams(t, func() {
		isAMDDRMDevice = func(device string) bool { return device == "/dev/dri/renderD129" }
	})
	opts := qsvSDRBaseOpts()
	opts.HWAccel = transcodeHWVAAPI
	opts.HWDevice = "/dev/dri/renderD129"
	opts.vaapiRateControl = vaapiRateControlVBR

	for preset, want := range map[string]string{
		TranscodePresetSpeed:    "-quality 3 -bf 0",
		TranscodePresetBalanced: "-quality 4",
		TranscodePresetQuality:  "-quality 13",
	} {
		opts.TranscodePreset = preset
		assertTokens(t, strings.Join(buildFFmpegArgs(opts), " "),
			[]string{"-c:v h264_vaapi -profile:v high " + want + " -rc_mode VBR -b:v 4000k -maxrate 4000k"},
			[]string{"-low_power"})
	}
}

func TestAMDVAAPILiveDecode(t *testing.T) {
	withSDRCapabilitySeams(t, func() {
		isAMDDRMDevice = func(string) bool { return true }
		qsvSupportsVME = func(context.Context, string, string) bool {
			t.Error("an AMD transcode probed the Intel encoder")
			return false
		}
	})
	opts := qsvSDRBaseOpts()
	opts.HWAccel = transcodeHWVAAPI
	opts.SourceVideoCodec = transcodeCodecHEVC
	opts.SourceVideoBitDepth = 10
	opts.SourceFrameRate = 24000.0 / 1001
	opts.TargetCodecVideo = transcodeCodecHEVC
	opts.TranscodePreset = TranscodePresetBalanced
	opts.vaapiRateControl = vaapiRateControlVBR
	input, output, _ := strings.Cut(strings.Join(buildFFmpegArgs(opts), " "), " -i ")
	assertTokens(t, input, []string{"-hwaccel vaapi", "-threads:v 1"}, nil)
	assertTokens(t, output, []string{"-c:v hevc_vaapi", "scale_vaapi=w=-2:h=720:format=nv12"}, []string{"-threads:v 1", "hwdownload"})

	// High 10 AVC is decoded on the CPU even when VAAPI encodes the output.
	opts.SourceVideoCodec = transcodeCodecH264
	opts.TargetCodecVideo = transcodeCodecH264
	opts.sdrCaps.siloScale = sdrCapNo
	input, output, _ = strings.Cut(strings.Join(buildFFmpegArgs(opts), " "), " -i ")
	assertTokens(t, input, nil, []string{"-threads:v 1", "-hwaccel vaapi"})
	assertTokens(t, output, []string{"-c:v h264_vaapi", "format=nv12,hwupload"}, nil)

	opts.SourceVideoBitDepth = 8
	for _, fps := range []float64{60, 0} {
		opts.SourceFrameRate = fps
		input, _, _ = strings.Cut(strings.Join(buildFFmpegArgs(opts), " "), " -i ")
		assertTokens(t, input, []string{"-hwaccel vaapi"}, []string{"-threads:v 1"})
	}
}

func TestVAAPIDecodedCaptionThreads(t *testing.T) {
	withSDRCapabilitySeams(t, func() {
		isAMDDRMDevice = func(string) bool { return true }
		isRadeon780M = func(device string) bool { return device == "/dev/dri/renderD129" }
	})
	opts := qsvSDRBaseOpts()
	opts.HWAccel, opts.HWDevice = transcodeHWVAAPI, "/dev/dri/renderD129"
	opts.vaapiRateControl = vaapiRateControlVBR
	opts.SourceVideoWidth, opts.SourceVideoHeight, opts.SourceVideoProfile = 3840, 2160, "Main"
	opts.SourceFrameRate, opts.TargetBitrateKbps = 24000.0/1001, 2000
	opts.SubtitleBurnIn, opts.SubtitleCodec = true, "ass"
	args := strings.Join(buildFFmpegArgs(opts), " ")
	assertTokens(t, args, []string{"-threads:v 1 -filter_threads 4", "hwdownload,format=nv12,format=yuv420p,scale=-2:720,subtitles=", "h264_vaapi"}, nil)
	hd := opts
	hd.SourceVideoWidth, hd.SourceVideoHeight, hd.SourceFrameRate = 1920, 1080, 60
	assertTokens(t, strings.Join(buildFFmpegArgs(hd), " "), []string{"-threads:v 1 -filter_threads 2 "}, nil)
	hd.HWAccel = transcodeHWQSV
	assertTokens(t, strings.Join(buildFFmpegArgs(hd), " "), []string{"-threads:v:0 1 -filter_threads 2 "}, nil)
	// A CPU deinterlacer needs the threads.
	hd.SourceVideoProgressive = false
	assertTokens(t, strings.Join(buildFFmpegArgs(hd), " "), nil, []string{"-filter_threads"})
	for _, change := range []func(*TranscodeOpts){
		func(o *TranscodeOpts) { o.HWDevice = "/dev/dri/renderD128" },
		func(o *TranscodeOpts) {
			o.SourceVideoCodec, o.SourceVideoProfile, o.SourceVideoBitDepth = transcodeCodecHEVC, "Main 10", 10
		},
		func(o *TranscodeOpts) { o.SoftwareVideoDecode = true },
		func(o *TranscodeOpts) { o.SourceFrameRate = 60 },
		func(o *TranscodeOpts) { o.TargetBitrateKbps = 5000 },
		func(o *TranscodeOpts) { o.TargetResolution = "1080p" },
		func(o *TranscodeOpts) { o.SourceVideoProgressive = false },
		func(o *TranscodeOpts) { o.vaapiRateControl = vaapiRateControlCBR },
		func(o *TranscodeOpts) { o.TranscodePreset = TranscodePresetQuality },
		func(o *TranscodeOpts) { o.SubtitleBurnIn = false },
	} {
		other := opts
		change(&other)
		assertTokens(t, strings.Join(buildFFmpegArgs(other), " "), nil, []string{"-filter_threads 4"})
	}
	t.Run("reuse after a new device or cap", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX shell fake FFmpeg")
		}
		opts.FFmpegPath, _ = hevcEncoderTestFFmpeg(t, true, true)
		opts.InputPath = filepath.Join(t.TempDir(), "input.mkv")
		start := func(o TranscodeOpts, want bool) TranscodeOpts {
			t.Helper()
			o.OutputDir = t.TempDir()
			s, err := StartTranscode(t.Context(), o)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			<-s.Done()
			if strings.Contains(strings.Join(s.cmd.Args, " "), "-filter_threads 4") != want {
				t.Errorf("unexpected caption worker limit for %s at %d kbps", o.HWDevice, o.TargetBitrateKbps)
			}
			return s.Opts()
		}
		first := start(opts, true)
		other := first
		other.HWDevice = "/dev/dri/renderD128"
		start(other, false)
		first.TargetBitrateKbps = 0
		start(first, false)
	})
}

func TestAMDVAAPIBitmapBurnIn(t *testing.T) {
	withSDRCapabilitySeams(t, func() {
		isAMDDRMDevice = func(string) bool { return true }
	})
	opts := qsvSDRBaseOpts()
	opts.HWAccel = transcodeHWVAAPI
	opts.vaapiRateControl = vaapiRateControlVBR
	opts.SubtitleBurnIn = true
	for _, codec := range []string{subtitleCodecPGSFFmpeg, subtitleCodecDVDFFmpeg, subtitleCodecDVBFFmpeg} {
		opts.SubtitleCodec = codec
		assertTokens(t, strings.Join(buildFFmpegArgs(opts), " "),
			[]string{"-c:v h264_vaapi", "overlay=", "format=nv12,hwupload"},
			[]string{"-hwaccel vaapi", "overlay_vaapi"})
	}

	// A client without a bitrate limit still needs a working overlay.
	opts.TargetBitrateKbps, opts.TargetResolution = 0, ""
	opts.TranscodePreset = TranscodePresetQuality
	assertTokens(t, strings.Join(buildFFmpegArgs(opts), " "),
		[]string{"-quality 1", "-qp 23", "overlay=", "format=nv12,hwupload"},
		[]string{"-hwaccel vaapi", "overlay_vaapi", "-quality 13"})

	opts.SubtitleCodec = "subrip"
	assertTokens(t, strings.Join(buildFFmpegArgs(opts), " "),
		[]string{"-hwaccel vaapi", "hwdownload", "subtitles="}, nil)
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

		// 8-bit progressive 1:1 with no target height omits -vf completely.
		oneToOne := base
		oneToOne.TargetResolution = ""
		assertTokens(t, strings.Join(buildFFmpegArgs(oneToOne), " "),
			[]string{"-hwaccel_output_format videotoolbox_vld"},
			[]string{"-vf ", "silo_scale_vt", "scale_vt", "bwdif", "-noautorotate"},
		)

		// 1920x1080 targeting 1080p retains silo_scale_vt (zero-copy passthrough
		// when unrotated, scales down rotated 1080x1920 frames after autorotation).
		rotatedSafe := base
		rotatedSafe.TargetResolution = "1080p"
		assertTokens(t, strings.Join(buildFFmpegArgs(rotatedSafe), " "),
			[]string{"-vf silo_scale_vt=w=-2:h=1080:format=nv12:kernel=lanczos3"},
			[]string{"-noautorotate"},
		)

		// 10-bit HEVC progressive 1:1 uses silo_scale_vt=w=iw:h=ih:format=nv12:kernel=lanczos3.
		tenBit1to1 := base
		tenBit1to1.SourceVideoCodec = "hevc"
		tenBit1to1.SourceVideoBitDepth = 10
		tenBit1to1.TargetResolution = ""
		assertTokens(t, strings.Join(buildFFmpegArgs(tenBit1to1), " "),
			[]string{"-vf silo_scale_vt=w=iw:h=ih:format=nv12:kernel=lanczos3"},
			[]string{"-noautorotate"},
		)
	})

	t.Run("silo4/stock 8-bit fallback keeps cap on capped encodes and omits -spatial_aq", func(t *testing.T) {
		low := base
		low.TranscodePreset = TranscodePresetSpeed
		assertTokens(t, strings.Join(buildFFmpegArgs(low), " "),
			[]string{
				"-init_hw_device videotoolbox=vt -hwaccel videotoolbox -hwaccel_output_format videotoolbox_vld",
				"-b:v 2000k -maxrate 2000k -bufsize 4000k -prio_speed 1 -bf 2",
				"-vf scale_vt=w=-2:h=720",
			},
			[]string{"-vbr", "-lookahead", "-spatial_aq", "silo_scale_vt", "-pix_fmt yuv420p", "-noautorotate"},
		)

		uncapped := base
		uncapped.TargetBitrateKbps = 0
		uncapped.TranscodePreset = TranscodePresetBalanced
		assertTokens(t, strings.Join(buildFFmpegArgs(uncapped), " "),
			[]string{"-b:v 2000k -qmin -1 -qmax -1 -bf 2"},
			[]string{"-maxrate", "-vbr", "-lookahead", "-spatial_aq", "-noautorotate"},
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

	// 10-bit 1:1 without target resolution lands in system memory with format=yuv420p.
	tenBit1to1 := base
	tenBit1to1.TargetResolution = ""
	assertTokens(t, strings.Join(buildFFmpegArgs(tenBit1to1), " "),
		[]string{
			"-hwaccel videotoolbox",
			"-pix_fmt yuv420p",
			"-vf format=yuv420p",
		},
		[]string{"videotoolbox_vld", "scale_vt", "silo_scale_vt"},
	)
}

func cpuSDRBaseOpts() TranscodeOpts {
	return TranscodeOpts{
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
}

func TestSDRPresetsCPUH264(t *testing.T) {
	base := cpuSDRBaseOpts()

	withSDRCapabilitySeams(t, func() {
		siloScaleSupported = func(context.Context, string) bool { return true }
	})

	low := base
	low.TranscodePreset = TranscodePresetSpeed
	lowArgs := strings.Join(buildFFmpegArgs(low), " ")
	assertTokens(t, lowArgs,
		[]string{
			"-c:v libx264 -preset superfast -crf 23 -pix_fmt yuv420p -profile:v high -x264-params open-gop=0:mbtree=1:rc-lookahead=10:trellis=1:aq-mode=2:aq-strength=0.8:deblock=-1,-1 -maxrate 2000k -bufsize 4000k",
			"-vf silo_scale=w=-2:h=720:algo=lanczos:format=yuv420p",
		},
		[]string{"bwdif", "sliced-threads=1", "rc-lookahead=0"},
	)
	// Speed preset omits input decode -threads (auto threading).
	beforeInput, _, _ := strings.Cut(lowArgs, " -i ")
	if strings.Contains(beforeInput, "-threads ") {
		t.Errorf("CPU speed preset should omit decode -threads before -i: %s", beforeInput)
	}

	med := base
	med.TranscodePreset = TranscodePresetBalanced
	assertTokens(t, strings.Join(buildFFmpegArgs(med), " "),
		[]string{"-c:v libx264 -preset faster -crf 22 -pix_fmt yuv420p -profile:v high -x264-params open-gop=0:mbtree=1:rc-lookahead=15:trellis=1:aq-mode=2:aq-strength=0.8:deblock=-1,-1"},
		[]string{"bwdif"},
	)

	hi := base
	hi.TranscodePreset = TranscodePresetQuality
	assertTokens(t, strings.Join(buildFFmpegArgs(hi), " "),
		[]string{"-c:v libx264 -preset medium -crf 21 -pix_fmt yuv420p -profile:v high -x264-params open-gop=0:mbtree=1:rc-lookahead=25:trellis=1:aq-mode=2:aq-strength=0.8:deblock=-1,-1"},
		[]string{"bwdif"},
	)

	// 8-bit progressive 1:1 with no target resolution omits -vf; 10-bit emits format=yuv420p.
	oneToOne := base
	oneToOne.TargetResolution = ""
	assertTokens(t, strings.Join(buildFFmpegArgs(oneToOne), " "), nil, []string{"-vf ", "silo_scale", "scale=", "bwdif"})

	tenBit1to1 := oneToOne
	tenBit1to1.SourceVideoBitDepth = 10
	assertTokens(t, strings.Join(buildFFmpegArgs(tenBit1to1), " "), []string{"-vf format=yuv420p"}, []string{"silo_scale", "bwdif"})

	// 1920x1080 targeting 1080p on CPU retains scaling so 90-degree
	// autorotated frames (1080x1920) still scale to 1080p while non-rotated
	// 1920x1080 frames take silo_scale's zero-copy passthrough.
	sameCodedHeight := base
	sameCodedHeight.TargetResolution = "1080p"
	assertTokens(t, strings.Join(buildFFmpegArgs(sameCodedHeight), " "),
		[]string{"-vf silo_scale=w=-2:h=1080:algo=lanczos:format=yuv420p"},
		[]string{"bwdif"},
	)
}

func TestSDRPresetsCPUHEVC(t *testing.T) {
	hevc := cpuSDRBaseOpts()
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
    if [ "$mode" = "silo6" ] || [ "$mode" = "broken-opencl" ] || [ "$mode" = "broken-vaapi" ]; then
      printf ' ... silo_scale        V->V\n ... silo_scale_cuda   V->V\n ... silo_scale_vt     V->V\n ... silo_scale_opencl V->V\n ... scale_vaapi V->V\n'
    else
      printf ' ... scale             V->V\n'
    fi
    exit 0
    ;;
  *silo_scale_opencl*w=1280*h=720*stream.m3u8*)
    echo "silo_scale_opencl: alloc horiz_y_img failed: -40" >&2
    exit 1
    ;;
  *silo_scale_opencl*)
    test "$mode" = "silo6"
    exit $?
    ;;
  *scale_vaapi*)
    test "$mode" != "broken-vaapi"
    exit $?
    ;;
  *" -decoders "*)
    if [ "$mode" = "silo6" ]; then
      printf ' V....D h264_qsv             H264 video (Intel QSV)\n V....D hevc_qsv             HEVC video (Intel QSV)\n'
    else
      printf ' VFS..D h264                 H.264\n'
    fi
    exit 0
    ;;
  *" -h filter=vpp_qsv "*)
    if [ "$mode" = "silo6" ]; then
      printf 'Filter vpp_qsv\nvpp_qsv AVOptions:\n   scale_mode <int>\n     auto 0\n     hq 2\n     ve 5\n'
    elif [ "$mode" = "libmfx" ]; then
      printf 'Filter vpp_qsv\nvpp_qsv AVOptions:\n   scale_mode <int>\n     auto 0\n     low_power 1\n     hq 2\n'
    else
      printf "Unknown filter 'vpp_qsv'.\n"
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
    if [ "$mode" = "no-vme" ]; then
      exit 1
    fi
    if [ "$mode" = "arc" ]; then
      echo "[h264_qsv @ 0x1] VDENC: ON" >&2
      exit 0
    fi
    echo "[h264_qsv @ 0x1] VDENC: OFF" >&2
    exit 0
    ;;
  *" -low_power 1 "*)
    if [ "$mode" = "gen9" ]; then
      echo "[hevc_qsv @ 0x1] Selected ratecontrol mode is unsupported" >&2
      exit 1
    fi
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

func TestQSVTextSubtitleScalerRequiresAvailableDevice(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script fake ffmpeg")
	}
	bin, mode, _ := writeSDRProbeFakeFFmpeg(t)
	t.Cleanup(InvalidateHWProbeCache)
	opts := qsvSDRBaseOpts()
	opts.FFmpegPath = bin
	opts.SourceVideoWidth, opts.SourceVideoHeight = 4096, 2128
	opts.SourceVideoCodec, opts.SourceVideoProfile, opts.SourceVideoBitDepth = transcodeCodecHEVC, "Main 10", 10
	opts.TargetResolution = "998p"
	opts.SubtitleBurnIn, opts.SubtitleCodec = true, "ass"
	const scaler = "silo_scale_opencl=w=1920:h=998:algo=lanczos:format=nv12,hwdownload,format=nv12,subtitles="
	for _, driver := range []string{"broken-opencl", "silo6"} {
		if err := os.WriteFile(mode, []byte(driver), 0o644); err != nil {
			t.Fatal(err)
		}
		InvalidateHWProbeCache()
		args := strings.Join(buildFFmpegArgs(opts), " ")
		if driver == "broken-opencl" {
			assertTokens(t, args, []string{"hwdownload,format=p010le,"}, []string{"opencl", "-noautoscale"})
		} else {
			assertTokens(t, args, []string{"opencl=ocl@va", "-noautoscale", scaler, "hwupload,hwmap=derive_device=qsv"}, []string{"hwdownload,format=p010le"})
		}
	}
	// A restarted stream may still carry the successful probe when its
	// decoder falls back to the CPU.
	retry := resolveSDRCapabilities(opts)
	retry.SoftwareVideoDecode = true
	assertTokens(t, strings.Join(buildFFmpegArgs(retry), " "), []string{"scale=-2:998,subtitles="}, []string{"opencl", "hwdownload"})
	// Restart an idle session while another job holds the same device.
	// The replacement must reserve it before selecting the scaler.
	opts.OutputDir = t.TempDir()
	s := &TranscodeSession{opts: resolveSDRCapabilities(opts), outputDir: opts.OutputDir, hwWorkloadDevice: opts.HWDevice}
	t.Cleanup(func() { _ = s.Close() })
	release := countHWDeviceWorkload(opts.HWDevice)
	t.Cleanup(release)
	if err := s.Restart(t.Context(), 4, 2); err != nil {
		t.Fatal(err)
	}
	<-s.Done()
	assertTokens(t, strings.Join(s.cmd.Args, " "), []string{"hwdownload,format=p010le,"}, []string{"opencl", "-noautoscale"})
	release()
	if err := s.Restart(t.Context(), 8, 4); err != nil {
		t.Fatal(err)
	}
	<-s.Done()
	assertTokens(t, strings.Join(s.cmd.Args, " "), []string{scaler, "-noautoscale"}, nil)
}

func TestQSVSubtitleImageRetry(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script fake ffmpeg")
	}
	bin, mode, _ := writeSDRProbeFakeFFmpeg(t)
	t.Cleanup(InvalidateHWProbeCache)
	if err := os.WriteFile(mode, []byte("silo6"), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := qsvSDRBaseOpts()
	opts.FFmpegPath, opts.OutputDir, opts.HWDevice = bin, t.TempDir(), os.DevNull
	opts.SourceVideoWidth, opts.SourceVideoHeight, opts.SourceVideoProfile = 3840, 2160, "High"
	opts.SubtitleBurnIn, opts.SubtitleCodec = true, "ass"
	s, err := StartTranscode(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	<-s.Done()
	if s.WaitError() == nil || !strings.Contains(s.stderr.String(), "alloc horiz_y_img failed:") {
		t.Fatalf("expected an OpenCL allocation failure, got %v", s.WaitError())
	}
	check := func(target string, want bool) {
		t.Helper()
		opts.TargetResolution = target
		args := strings.Join(buildFFmpegArgs(opts), " ")
		if strings.Contains(args, "silo_scale_opencl=") != want {
			t.Errorf("%s: want OpenCL = %t, got %s", target, want, args)
		}
	}
	check("720p", false)
	check("1080p", true)
	before := hwProbeNow
	t.Cleanup(func() { hwProbeNow = before })
	later := time.Now().Add(hwProbeNegativeTTL + time.Second)
	hwProbeNow = func() time.Time { return later }
	check("720p", true)
}

func TestQSVSharedSubtitleScaler(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script fake ffmpeg")
	}
	bin, mode, _ := writeSDRProbeFakeFFmpeg(t)
	if err := os.WriteFile(mode, []byte("silo6"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(InvalidateHWProbeCache)
	opts := qsvSDRBaseOpts()
	opts.FFmpegPath, opts.HWDevice, opts.SourceFrameRate = bin, os.DevNull, 23.976
	opts.SourceVideoWidth, opts.SourceVideoHeight, opts.SourceVideoProfile = 3840, 2160, "High"
	opts.SubtitleBurnIn, opts.SubtitleCodec = true, "ass"
	previous := isArcA310
	t.Cleanup(func() { isArcA310 = previous })
	arc := true
	isArcA310 = func(device string) bool { return arc && device == opts.HWDevice }
	check := func(input TranscodeOpts, want bool) {
		t.Helper()
		args := strings.Join(buildFFmpegArgs(input), " ")
		if strings.Contains(args, "silo_scale_opencl=") != want || strings.Contains(args, "-threads:v:0 1") != want {
			t.Errorf("expected OpenCL = %t for %d jobs, got %s", want, hwDeviceActiveCount(input.HWDevice), args)
		}
	}
	for range 2 {
		t.Cleanup(countHWDeviceWorkload(opts.HWDevice))
	}
	check(opts, true)
	arc = false
	check(opts, false)
	arc = true
	other := opts
	other.SourceVideoProfile = "High 4:2:2"
	check(other, false)
	other.SourceVideoCodec, other.SourceVideoProfile = transcodeCodecHEVC, "Main"
	check(other, false)
	other = opts
	other.TargetResolution = "1080p"
	check(other, false)
	other = opts
	other.SourceFrameRate = 60
	check(other, false)
	for range 2 {
		t.Cleanup(countHWDeviceWorkload(opts.HWDevice))
	}
	check(opts, true)
	main10 := opts
	main10.SourceVideoCodec, main10.SourceVideoProfile, main10.SourceVideoBitDepth = transcodeCodecHEVC, "Main 10", 10
	assertTokens(t, strings.Join(buildFFmpegArgs(main10), " "),
		[]string{"scale_vaapi=w=1920:h=1080", "scale=1280:720:flags=lanczos", "-threads:v:0 1"}, []string{"opencl"})

	// Without a working OpenCL transfer, keep the intermediate resize
	// only if VAAPI can actually download its result on this device.
	for _, driver := range []string{"broken-opencl", "broken-vaapi"} {
		if err := os.WriteFile(mode, []byte(driver), 0o644); err != nil {
			t.Fatal(err)
		}
		InvalidateHWProbeCache()
		chosen := resolveSDRCapabilities(opts)
		args := strings.Join(buildFFmpegArgs(chosen), " ")
		if driver == "broken-opencl" {
			assertTokens(t, args, []string{"scale_vaapi=w=1920:h=1080", "scale=1280:720:flags=lanczos,subtitles=", "-threads:v:0 1", "h264_qsv"}, []string{"opencl"})
			for _, filter := range []string{"scale_vaapi_0", "hwdownload_1", "scale_4"} {
				if !gpuSubtitleScaleFailure(chosen, "[Parsed_"+filter+" @ 0x1] Failed to configure output pad") {
					t.Errorf("failure in %s did not allow the original scaler to retry", filter)
				}
			}
			chosen.gpuSubtitleScaleFailed = true
			args = strings.Join(buildFFmpegArgs(chosen), " ")
			// A working NV12 probe does not prove P010 input can be resized.
			if err := os.WriteFile(mode, []byte("broken-vaapi"), 0o644); err != nil {
				t.Fatal(err)
			}
			assertTokens(t, strings.Join(buildFFmpegArgs(main10), " "), []string{"hwdownload,format=p010le"}, []string{"scale_vaapi", "opencl"})
		}
		assertTokens(t, args, []string{"hwdownload,format=nv12,format=yuv420p,scale=-2:720,subtitles="}, []string{"scale_vaapi", "opencl", "-threads:v:0 1", "-noautoscale"})
	}
	if err := os.WriteFile(mode, []byte("silo6"), 0o644); err != nil {
		t.Fatal(err)
	}
	InvalidateHWProbeCache()
	// The fifth job must also count reservations under another name for
	// the same render node. Non-Linux builds have no DRM device numbers.
	peer := opts.HWDevice
	if runtime.GOOS == "linux" {
		peer = filepath.Join(t.TempDir(), "by-path")
		if err := os.Symlink(opts.HWDevice, peer); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(countHWDeviceWorkload(peer))
	check(opts, false)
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

func TestSDRCapabilityProbesQSVVPPAndDecoders(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script fake ffmpeg")
	}
	bin, modeFile, _ := writeSDRProbeFakeFFmpeg(t)
	InvalidateHWProbeCache()
	t.Cleanup(InvalidateHWProbeCache)
	bg := context.Background()

	for _, tc := range []struct {
		mode    string
		wantVPP bool
		wantVE  bool
		wantDec bool
	}{
		{mode: "silo6", wantVPP: true, wantVE: true, wantDec: true},
		{mode: "libmfx", wantVPP: true, wantVE: false, wantDec: false},
		{mode: "silo4", wantVPP: false, wantVE: false, wantDec: false},
	} {
		if err := os.WriteFile(modeFile, []byte(tc.mode), 0o644); err != nil {
			t.Fatal(err)
		}
		InvalidateHWProbeCache()
		hasVPP, hasVE := probeQSVVPPCapabilities(bg, bin)
		if hasVPP != tc.wantVPP || hasVE != tc.wantVE {
			t.Fatalf("%s vpp_qsv probe = (%v, %v), want (%v, %v)", tc.mode, hasVPP, hasVE, tc.wantVPP, tc.wantVE)
		}
		if gotDec := supportsQSVNativeDecoder(bg, bin, "h264_qsv"); gotDec != tc.wantDec {
			t.Fatalf("%s h264_qsv decoder probe = %v, want %v", tc.mode, gotDec, tc.wantDec)
		}
	}

	if err := os.WriteFile(modeFile, []byte("gen9"), 0o644); err != nil {
		t.Fatal(err)
	}
	InvalidateHWProbeCache()
	if probeIntelLowPower(bg, bin, transcodeHWQSV, transcodeCodecH264, "/dev/dri/renderD128", "") ||
		probeIntelLowPower(bg, bin, transcodeHWQSV, transcodeCodecHEVC, "/dev/dri/renderD128", "") ||
		probeIntelLowPower(bg, bin, transcodeHWVAAPI, transcodeCodecH264, "/dev/dri/renderD128", "") ||
		probeIntelLowPower(bg, bin, transcodeHWVAAPI, transcodeCodecHEVC, "/dev/dri/renderD128", "") {
		t.Fatal("gen9 fake ffmpeg must report low_power=false for H.264 and HEVC on QSV and VAAPI")
	}
	if err := os.WriteFile(modeFile, []byte("silo6"), 0o644); err != nil {
		t.Fatal(err)
	}
	InvalidateHWProbeCache()
	if !probeIntelLowPower(bg, bin, transcodeHWQSV, transcodeCodecH264, "/dev/dri/renderD128", "") ||
		!probeIntelLowPower(bg, bin, transcodeHWQSV, transcodeCodecHEVC, "/dev/dri/renderD128", "") ||
		!probeIntelLowPower(bg, bin, transcodeHWVAAPI, transcodeCodecH264, "/dev/dri/renderD128", "") ||
		!probeIntelLowPower(bg, bin, transcodeHWVAAPI, transcodeCodecHEVC, "/dev/dri/renderD128", "") {
		t.Fatal("silo6 fake ffmpeg must report low_power=true for H.264 and HEVC on QSV and VAAPI")
	}
}

func TestSDRPresetsQSVLibmfxAndMissingVPPCapabilityFallback(t *testing.T) {
	base := qsvSDRBaseOpts()

	t.Run("libmfx omits scale_mode=ve while keeping native QSV", func(t *testing.T) {
		withSDRCapabilitySeams(t, func() {
			qsvNativeDecoderSupported = func(context.Context, string, string) bool { return true }
			qsvVPPCapabilities = func(context.Context, string) (bool, bool) { return true, false }
		})
		assertTokens(t, strings.Join(buildFFmpegArgs(base), " "),
			[]string{
				"-c:v:0 h264_qsv",
				"-vf vpp_qsv=w=trunc(oh*a/2+0.5)*2:h=720:async_depth=2",
			},
			[]string{"scale_mode=ve", "hwmap=derive_device=qsv"},
		)
	})

	t.Run("missing vpp_qsv or native decoder falls back to VAAPI->QSV", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			hasDec bool
			hasVPP bool
		}{
			{name: "no vpp_qsv", hasDec: true, hasVPP: false},
			{name: "no native decoder", hasDec: false, hasVPP: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				withSDRCapabilitySeams(t, func() {
					qsvNativeDecoderSupported = func(context.Context, string, string) bool { return tc.hasDec }
					qsvVPPCapabilities = func(context.Context, string) (bool, bool) { return tc.hasVPP, tc.hasVPP }
				})
				assertTokens(t, strings.Join(buildFFmpegArgs(base), " "),
					[]string{
						"-hwaccel vaapi -hwaccel_output_format vaapi",
						"scale_vaapi=w=-2:h=720:format=nv12:mode=hq:extra_hw_frames=24,hwmap=derive_device=qsv,format=qsv",
					},
					[]string{"-c:v:0 h264_qsv", "vpp_qsv"},
				)
			})
		}
	})

	t.Run("Gen8/Gen9 VME-only omits -low_power 1 on H.264 speed and HEVC QSV/VAAPI", func(t *testing.T) {
		withSDRCapabilitySeams(t, func() {
			qsvSupportsVME = func(context.Context, string, string) bool { return true }
			intelLowPowerSupported = func(context.Context, string, string, string, string, string) bool { return false }
		})

		qsvH264Speed := base
		qsvH264Speed.TranscodePreset = TranscodePresetSpeed
		assertTokens(t, strings.Join(buildFFmpegArgs(qsvH264Speed), " "),
			[]string{"-c:v h264_qsv -profile:v high -low_power 0 -preset veryfast -mbbrc 1 -b:v 4000k -maxrate 4000k -bufsize 8000k"},
			[]string{"-low_power 1", "4000001"},
		)

		vaapiH264Speed := base
		vaapiH264Speed.HWAccel = transcodeHWVAAPI
		vaapiH264Speed.TranscodePreset = TranscodePresetSpeed
		assertTokens(t, strings.Join(buildFFmpegArgs(vaapiH264Speed), " "),
			[]string{"-c:v h264_vaapi -profile:v high -low_power 0 -quality 7 -bf 0"},
			[]string{"-low_power 1"},
		)

		qsvHEVC := base
		qsvHEVC.TargetCodecVideo = transcodeCodecHEVC
		qsvHEVC.TranscodePreset = TranscodePresetBalanced
		assertTokens(t, strings.Join(buildFFmpegArgs(qsvHEVC), " "),
			[]string{"-c:v hevc_qsv -profile:v main -preset medium -mbbrc 1 -extbrc 1 -gpb 0"},
			[]string{"-low_power 1"},
		)

		vaapiHEVC := base
		vaapiHEVC.HWAccel = transcodeHWVAAPI
		vaapiHEVC.TargetCodecVideo = transcodeCodecHEVC
		vaapiHEVC.TranscodePreset = TranscodePresetSpeed
		assertTokens(t, strings.Join(buildFFmpegArgs(vaapiHEVC), " "),
			[]string{"-c:v hevc_vaapi -profile:v main -quality 7"},
			[]string{"-low_power 1"},
		)
	})
}

type hdrToneMapCase struct {
	name   string
	opts   TranscodeOpts
	want   []string
	forbid []string
}

func hdrToneMapPresetCases(vtFFmpeg string) []hdrToneMapCase {
	return []hdrToneMapCase{
		{
			name: "CPU software tone-map fresh start keeps fastStartX264Params and CRF 23",
			opts: TranscodeOpts{
				InputPath: "/media/hdr.mkv", OutputDir: "/tmp/out", SessionID: "hdr-cpu-fresh",
				TargetCodecVideo: "h264", TargetCodecAudio: "aac", TargetResolution: "1080p",
				TargetBitrateKbps: 6000, SegmentDuration: 2, HWAccel: HWAccelNone, FastStart: true,
				ToneMapPolicy: tonemap.PolicySoftwareOnly, ToneMapMode: tonemap.ModeSoftware,
				ToneMapSourceKind: tonemap.SourcePQ, ToneMapFilter: tonemap.SoftwareFilterBT2390,
			},
			want:   []string{"-c:v libx264 -preset superfast -crf 23", "-x264-params sync-lookahead=0:rc-lookahead=0:sliced-threads=1"},
			forbid: []string{"-preset medium", "-crf 21", "rc-lookahead=25", "trellis=1", "-level "},
		},
		{
			name: "CPU software tone-map seek restart keeps restartX264Params",
			opts: TranscodeOpts{
				InputPath: "/media/hdr.mkv", OutputDir: "/tmp/out", SessionID: "hdr-cpu-restart",
				TargetCodecVideo: "h264", TargetCodecAudio: "aac", TargetResolution: "1080p",
				TargetBitrateKbps: 6000, SegmentDuration: 2, HWAccel: HWAccelNone, FastStart: false,
				ToneMapPolicy: tonemap.PolicySoftwareOnly, ToneMapMode: tonemap.ModeSoftware,
				ToneMapSourceKind: tonemap.SourcePQ, ToneMapFilter: tonemap.SoftwareFilterBT2390,
			},
			want:   []string{"-c:v libx264 -preset superfast -crf 23", "-x264-params mbtree=1:rc-lookahead=10"},
			forbid: []string{"-preset medium", "-crf 21", "rc-lookahead=25"},
		},
		{
			name: "NVENC hardware tone-map keeps p2 and 90% capped VBR",
			opts: TranscodeOpts{
				InputPath: "/media/hdr.mkv", OutputDir: "/tmp/out", SessionID: "hdr-nvenc",
				SourceVideoCodec: "hevc", SourceVideoBitDepth: 10, SourceVideoProgressive: true, SourceFrameRate: 60000.0 / 1001,
				TargetCodecVideo: "h264", TargetCodecAudio: "aac", TargetResolution: "1080p",
				TargetBitrateKbps: 6000, SegmentDuration: 2, HWAccel: transcodeHWNVENC,
				ToneMapPolicy: tonemap.PolicyHardwareOnly, ToneMapMode: tonemap.ModeHardware,
				ToneMapSourceKind: tonemap.SourcePQ, ToneMapFilter: tonemap.HardwareFilterCUDA,
			},
			want:   []string{"-c:v h264_nvenc -rc:v vbr -preset p2 -rc-lookahead 0 -b:v 5400k -maxrate 6000k -bufsize 12000k", "-g 120 -keyint_min 120 -forced-idr 1"},
			forbid: []string{"-preset p7", "-preset p1", "-tf_level", "+unsafe_output", "-threads 1", "-forced_idr"},
		},
		{
			name: "QSV full size 4K HEVC overlaps two frames after OpenCL tone mapping",
			opts: TranscodeOpts{
				InputPath: "/media/hdr.mkv", OutputDir: "/tmp/out", SessionID: "hdr-qsv-4k",
				SourceVideoCodec: "hevc", SourceVideoProfile: "Main 10", SourceVideoBitDepth: 10,
				SourceVideoWidth: 3840, SourceVideoHeight: 2160, SourceVideoProgressive: true, SourceFrameRate: 24000.0 / 1001,
				TargetCodecVideo: "hevc", TargetCodecAudio: "aac", TargetResolution: "2160p",
				TargetBitrateKbps: 20000, SegmentDuration: 2, HWAccel: transcodeHWQSV,
				ToneMapPolicy: tonemap.PolicyHardwareOnly, ToneMapMode: tonemap.ModeHardware,
				ToneMapSourceKind: tonemap.SourcePQ, ToneMapFilter: tonemap.HardwareFilterSiloOpenCL,
			},
			want:   []string{"-c:v hevc_qsv -preset veryfast -async_depth 2 -bf 0", "-g 48 -keyint_min 48 -forced_idr 1"},
			forbid: []string{"-low_power"},
		},
		{
			name: "QSV hardware tone-map keeps veryfast low-latency flags",
			opts: TranscodeOpts{
				InputPath: "/media/hdr.mkv", OutputDir: "/tmp/out", SessionID: "hdr-qsv",
				SourceVideoCodec: "hevc", SourceVideoBitDepth: 10, SourceVideoProgressive: true, SourceFrameRate: 24000.0 / 1001,
				TargetCodecVideo: "h264", TargetCodecAudio: "aac", TargetResolution: "1080p",
				TargetBitrateKbps: 6000, SegmentDuration: 2, HWAccel: transcodeHWQSV,
				ToneMapPolicy: tonemap.PolicyHardwareOnly, ToneMapMode: tonemap.ModeHardware,
				ToneMapSourceKind: tonemap.SourcePQ, ToneMapFilter: tonemap.HardwareFilterOpenCL,
			},
			want:   []string{"-c:v h264_qsv -preset veryfast -async_depth 1 -bf 0 -look_ahead 0 -b:v 5400k -maxrate 6000k -bufsize 12000k", "-g 48 -keyint_min 48 -forced_idr 1", "-hwaccel_output_format vaapi -threads:v:0 1 "},
			forbid: []string{"-mbbrc 1", "-bf 3", "-preset slower"},
		},
		{
			name: "VAAPI hardware tone-map decodes on one thread",
			opts: TranscodeOpts{
				InputPath: "/media/hdr.mkv", OutputDir: "/tmp/out", SessionID: "hdr-vaapi",
				SourceVideoCodec: "hevc", SourceVideoBitDepth: 10, SourceVideoProgressive: true, SourceFrameRate: 60000.0 / 1001,
				TargetCodecVideo: "h264", TargetCodecAudio: "aac", TargetResolution: "1080p",
				TargetBitrateKbps: 6000, SegmentDuration: 2, HWAccel: transcodeHWVAAPI,
				ToneMapPolicy: tonemap.PolicyHardwareOnly, ToneMapMode: tonemap.ModeHardware,
				ToneMapSourceKind: tonemap.SourcePQ, ToneMapFilter: tonemap.HardwareFilterVAAPI,
			},
			want: []string{"-c:v h264_vaapi", "-hwaccel_output_format vaapi -threads:v 1 "},
		},
		{
			name: "QSV hardware tone-map keeps decoder threads under image subtitles",
			opts: TranscodeOpts{
				InputPath: "/media/hdr.mkv", OutputDir: "/tmp/out", SessionID: "hdr-qsv-pgs",
				SourceVideoCodec: "hevc", SourceVideoBitDepth: 10, SourceVideoProgressive: true, SourceFrameRate: 24000.0 / 1001,
				TargetCodecVideo: "h264", TargetCodecAudio: "aac", TargetResolution: "1080p",
				TargetBitrateKbps: 6000, SegmentDuration: 2, HWAccel: transcodeHWQSV,
				ToneMapPolicy: tonemap.PolicyHardwareOnly, ToneMapMode: tonemap.ModeHardware,
				ToneMapSourceKind: tonemap.SourcePQ, ToneMapFilter: tonemap.HardwareFilterOpenCL,
				SubtitleBurnIn: true, SubtitleCodec: "hdmv_pgs_subtitle",
			},
			want:   []string{"-c:v h264_qsv", "overlay_opencl"},
			forbid: []string{"-threads:v"},
		},
		{
			name: "VideoToolbox hardware tone-map keeps base bitrate cap without SDR VBR/B-frames",
			opts: TranscodeOpts{
				FFmpegPath: vtFFmpeg, InputPath: "/media/hdr.mkv", OutputDir: "/tmp/out", SessionID: "hdr-vt",
				SourceVideoCodec: "hevc", SourceVideoBitDepth: 10, SourceVideoProgressive: true,
				TargetCodecVideo: "h264", TargetCodecAudio: "aac", TargetResolution: "1080p",
				TargetBitrateKbps: 6000, SegmentDuration: 2, HWAccel: transcodeHWVideoToolbox,
				ToneMapPolicy: tonemap.PolicyHardwareOnly, ToneMapMode: tonemap.ModeHardware,
				ToneMapSourceKind: tonemap.SourcePQ, ToneMapFilter: tonemap.HardwareFilterVideoToolbox,
			},
			want:   []string{"-c:v h264_videotoolbox -profile:v high -b:v 6000k -maxrate 6000k -bufsize 12000k", "-g 60 -keyint_min 60"},
			forbid: []string{"-vbr 1", "-lookahead", "-bf 2", "-spatial_aq"},
		},
	}
}

func TestHDRToneMapHEVCUsesIndependentHLSSegments(t *testing.T) {
	opts := cpuSDRBaseOpts()
	opts.TargetCodecVideo = transcodeCodecHEVC
	opts.ToneMapMode, opts.ToneMapSourceKind, opts.ToneMapFilter = tonemap.ModeSoftware, tonemap.SourcePQ, tonemap.SoftwareFilterSilo
	for _, fresh := range []bool{true, false} {
		opts.FastStart = fresh
		_, output, _ := strings.Cut(strings.Join(buildFFmpegArgs(opts), " "), " -i ")
		assertTokens(t, output,
			[]string{"-c:v libx265", "scenecut=0", "open-gop=0", "pools=", "-force_key_frames expr:gte(t,n_forced*2)"},
			[]string{" -threads "})
		if strings.Contains(output, "rc-lookahead=5") != fresh {
			t.Errorf("unexpected x265 lookahead for FastStart=%t: %s", fresh, output)
		}
	}
}

func TestFastHDR720pX264Workers(t *testing.T) {
	opts := TranscodeOpts{
		InputPath: "/media/hdr.mkv", OutputDir: "/tmp/out", SessionID: "hdr-720p",
		SourceVideoCodec: "hevc", SourceVideoBitDepth: 10, SourceVideoProgressive: true,
		SourceVideoWidth: 3840, SourceVideoHeight: 2160, SourceFrameRate: 60000.0 / 1001,
		TargetCodecVideo: "h264", TargetCodecAudio: "aac", TargetResolution: "720p", TargetBitrateKbps: 2000,
		SegmentDuration: 2, HWAccel: HWAccelNone, FastStart: true, ToneMapPolicy: tonemap.PolicySoftwareOnly,
		ToneMapMode: tonemap.ModeSoftware, ToneMapSourceKind: tonemap.SourcePQ, ToneMapFilter: tonemap.SoftwareFilterSilo,
	}
	args := strings.Join(buildFFmpegArgs(opts), " ")
	if runtime.NumCPU() >= 8 {
		assertTokens(t, args, []string{"-threads 4 -filter_threads 8 -c:v libx264", "sync-lookahead=0:rc-lookahead=0:sliced-threads=0"}, []string{"trellis=1"})
	} else {
		assertTokens(t, args, []string{"sliced-threads=1"}, nil)
	}
	// The lowest 720p rung needs slice control to protect moving detail.
	opts.TargetBitrateKbps = 1500
	assertTokens(t, strings.Join(buildFFmpegArgs(opts), " "), []string{"sliced-threads=1"}, nil)
	opts.TargetBitrateKbps = 2000
	opts.SourceVideoProfile = "Main 10"
	opts.SourceFrameRate = 24000.0 / 1001
	assertTokens(t, strings.Join(buildFFmpegArgs(opts), " "), []string{"sliced-threads=1"}, nil)

	opts.TargetBitrateKbps = 4000
	args = strings.Join(buildFFmpegArgs(opts), " ")
	if runtime.NumCPU() >= 8 {
		assertTokens(t, args, []string{"-threads 4 -filter_threads 8 -c:v libx264", "sync-lookahead=0:rc-lookahead=0:sliced-threads=0:trellis=1"}, nil)
	} else {
		assertTokens(t, args, []string{"sliced-threads=1"}, nil)
	}
	opts.ToneMapSourceKind = tonemap.SourceHLG
	assertTokens(t, strings.Join(buildFFmpegArgs(opts), " "), []string{"sliced-threads=1"}, nil)
}

func TestHDRToneMapPreservesBaseEncoderSettingsAcrossPresets(t *testing.T) {
	vtFFmpeg := videoToolboxTestFFmpeg(t)
	withSDRCapabilitySeams(t, func() {
		siloScaleSupported = func(context.Context, string) bool { return true }
		siloScaleCUDASupported = func(context.Context, string) bool { return true }
		siloScaleVTSupported = func(context.Context, string) bool { return true }
		vtVBRSupported = func(context.Context, string) bool { return true }
		nvencH264TFSupported = func(context.Context, string, string) bool { return true }
		nvencHEVCQualityTFSupported = func(context.Context, string, string) bool { return true }
	})

	for _, tc := range hdrToneMapPresetCases(vtFFmpeg) {
		t.Run(tc.name, func(t *testing.T) {
			speedOpts, balOpts, qualOpts := tc.opts, tc.opts, tc.opts
			speedOpts.TranscodePreset = TranscodePresetSpeed
			balOpts.TranscodePreset = TranscodePresetBalanced
			qualOpts.TranscodePreset = TranscodePresetQuality

			speedArgs := strings.Join(buildFFmpegArgs(speedOpts), " ")
			balArgs := strings.Join(buildFFmpegArgs(balOpts), " ")
			qualArgs := strings.Join(buildFFmpegArgs(qualOpts), " ")
			if speedArgs != balArgs || balArgs != qualArgs {
				t.Fatalf("HDR tone-map args diverged across presets:\nspeed: %s\nbalanced: %s\nquality: %s", speedArgs, balArgs, qualArgs)
			}
			assertTokens(t, qualArgs, tc.want, tc.forbid)
		})
	}

	// Sibling SDR request with ToneMapMode empty still responds to speed vs quality.
	sdrSpeed := cpuSDRBaseOpts()
	sdrSpeed.TranscodePreset = TranscodePresetSpeed
	sdrQual := sdrSpeed
	sdrQual.TranscodePreset = TranscodePresetQuality
	if strings.Join(buildFFmpegArgs(sdrSpeed), " ") == strings.Join(buildFFmpegArgs(sdrQual), " ") {
		t.Fatal("SDR CPU args did not vary between speed and quality presets")
	}
}

func waitUntilCondition(t *testing.T, timeout time.Duration, cond func() bool) bool {
	t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for !cond() {
		select {
		case <-ticker.C:
		case <-deadline.C:
			return false
		}
	}
	return true
}

func TestQSVVMEProbeCountsInFlightAndDeadlockFreeInvalidation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script fake ffmpeg")
	}
	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	release := filepath.Join(dir, "release")
	bin := filepath.Join(dir, "slow-qsv-vme.sh")
	script := "#!/bin/sh\necho 1 > " + started + "\nwhile [ ! -f " + release + " ]; do sleep 0.02; done\necho '[h264_qsv @ 0x1] VDENC: OFF' >&2\nexit 0\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	InvalidateHWProbeCache()
	t.Cleanup(InvalidateHWProbeCache)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan bool, 1)
	go func() {
		done <- probeQSVSupportsVME(ctx, bin, "/dev/dri/renderD128")
	}()

	if !waitUntilCondition(t, 3*time.Second, func() bool {
		_, err := os.Stat(started)
		return err == nil
	}) {
		cancel()
		_ = os.WriteFile(release, []byte("go"), 0o644)
		t.Fatal("fake QSV VME probe never started")
	}

	cancel()
	if got := <-done; got {
		t.Fatal("canceled probeQSVSupportsVME returned true")
	}
	if inFlight := HWProbesInFlight(); inFlight < 1 {
		t.Fatalf("HWProbesInFlight() after caller cancellation = %d, want >= 1 while smoke encode runs", inFlight)
	}

	// Hammer InvalidateHWProbeCache concurrently while the background probe
	// finishes and publishes to verify the unified lock order never deadlocks.
	var wg sync.WaitGroup
	stopInvalidating := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stopInvalidating:
				return
			default:
				InvalidateHWProbeCache()
				runtime.Gosched()
			}
		}
	}()

	if err := os.WriteFile(release, []byte("go"), 0o644); err != nil {
		t.Fatal(err)
	}
	ok := waitUntilCondition(t, 5*time.Second, func() bool { return HWProbesInFlight() == 0 })
	close(stopInvalidating)
	wg.Wait()
	if !ok {
		t.Fatalf("HWProbesInFlight() stayed at %d after probe exited", HWProbesInFlight())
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
if [ "$mode" = "unknown" ]; then
  echo "Split frame encoding (split_encode_mode=2) requires >1 NVENC engine (device reports 0); falling back to auto" >&2
elif [ "$mode" = "downgrade" ]; then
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
	now := time.Now()
	clock := hwProbeNow
	hwProbeNow = func() time.Time { return now }
	t.Cleanup(func() { hwProbeNow = clock })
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

	if err := os.WriteFile(modeFile, []byte("unknown"), 0o644); err != nil {
		t.Fatal(err)
	}
	if probeNVENCHEVCSplitEncode(ctx, bin, "1") {
		t.Fatal("unconfirmed engine count enabled split encoding")
	}
	if err := os.WriteFile(modeFile, []byte("native"), 0o644); err != nil {
		t.Fatal(err)
	}
	now = now.Add(hwProbeNegativeTTL + time.Second)
	if probeNVENCHEVCSplitEncode(ctx, bin, "") {
		t.Fatal("repeated the probe despite a confirmed single engine")
	}
	if !probeNVENCHEVCSplitEncode(ctx, bin, "1") {
		t.Fatal("failed to retry an unknown engine count on another GPU")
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

func TestHEVCAdmissionUsesQSVLowPowerProbe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script fake ffmpeg")
	}
	withSDRCapabilitySeams(t, func() { intelLowPowerSupported = probeIntelLowPower })
	for _, tc := range []struct {
		mode         string
		prepared     bool
		wantLowPower bool
		probes       int
	}{
		{"silo6", false, true, 1},
		{"gen9", false, false, 2},
		{"gen9", true, false, 1},
	} {
		bin, mode, probes := writeSDRProbeFakeFFmpeg(t)
		if err := os.WriteFile(mode, []byte(tc.mode), 0o600); err != nil {
			t.Fatal(err)
		}
		opts := qsvSDRBaseOpts()
		opts.FFmpegPath = bin
		opts.TargetCodecVideo = transcodeCodecHEVC
		opts.preparedFileEncode = tc.prepared
		opts, err := resolveHEVCTranscodeEncoder(t.Context(), opts)
		if err != nil {
			t.Fatal(err)
		}
		args := strings.Join(appendVideoArgs(nil, opts), " ")
		if !strings.Contains(args, "-c:v hevc_qsv") || strings.Contains(args, "-low_power 1") != tc.wantLowPower || probes() != tc.probes {
			t.Errorf("%s prepared=%t, got %d probes and %s, want %d probes and low power %t",
				tc.mode, tc.prepared, probes(), args, tc.probes, tc.wantLowPower)
		}
	}
}

func TestQSVWarmupCachesEncoderMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script fake ffmpeg")
	}
	InvalidateHWProbeCache()
	t.Cleanup(InvalidateHWProbeCache)
	for _, tc := range []struct {
		mode    string
		wantVME bool
		calls   int
	}{
		{"arc", false, 1},
		{"gen9", true, 1},
		{"no-vme", false, 2}, // Retry the default encoder if the requested mode failed.
	} {
		bin, modeFile, calls := writeSDRProbeFakeFFmpeg(t)
		if err := os.WriteFile(modeFile, []byte(tc.mode), 0o600); err != nil {
			t.Fatal(err)
		}
		device := "/dev/dri/renderD130"
		if err := WarmHardwareEncoder(t.Context(), bin, transcodeHWQSV, device, TranscodePresetBalanced); err != nil {
			t.Fatal(err)
		}
		if vme := probeQSVSupportsVME(t.Context(), bin, device); vme != tc.wantVME || calls() != tc.calls {
			t.Errorf("%s got VME=%v and %d probes after warmup, want VME=%v and %d probes", tc.mode, vme, calls(), tc.wantVME, tc.calls)
		}
	}
}

func TestIntelRejectsLowPowerWithoutCappedRateControl(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script fake ffmpeg")
	}
	withSDRCapabilitySeams(t, func() { intelLowPowerSupported = probeIntelLowPower })
	bin := filepath.Join(t.TempDir(), "ffmpeg")
	script := `#!/bin/sh
case " $* " in
  *" -low_power 1 "*" -maxrate "*) exit 1 ;;
  *" -low_power 1 "*) exit 0 ;;
  *" -c:v hevc_qsv "*" -maxrate "*) exit 0 ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, backend := range []string{transcodeHWQSV, transcodeHWVAAPI} {
		opts := qsvSDRBaseOpts()
		opts.FFmpegPath = bin
		opts.HWAccel = backend
		opts.TranscodePreset = TranscodePresetSpeed
		opts.sdrCaps.qsvVME = sdrCapYes
		opts.vaapiRateControl = vaapiRateControlVBR
		resolved := resolveSDRCapabilities(opts)
		if args := strings.Join(appendVideoArgs(nil, resolved), " "); strings.Contains(args, "-low_power 1") {
			t.Errorf("%s accepted capped H.264 without a working low power rate mode: %s", backend, args)
		}
	}
	opts := qsvSDRBaseOpts()
	opts.FFmpegPath = bin
	opts.TargetCodecVideo = transcodeCodecHEVC
	for _, rate := range []int{0, 2000, 0} {
		opts.TargetBitrateKbps = rate
		resolved, err := resolveHEVCTranscodeEncoder(t.Context(), opts)
		if err != nil {
			t.Fatal(err)
		}
		args := strings.Join(appendVideoArgs(nil, resolved), " ")
		if !strings.Contains(args, "-c:v hevc_qsv") || strings.Contains(args, "-low_power 1") != (rate == 0) {
			t.Errorf("rate %d got %s", rate, args)
		}
		opts = resolved
	}
}
