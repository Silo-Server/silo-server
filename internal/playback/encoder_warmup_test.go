package playback

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/tonemap"
)

func writeWarmupFakeFFmpeg(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "ffmpeg")
	logPath := filepath.Join(dir, "warmup.log")
	script := fmt.Sprintf(`#!/bin/sh
echo "$*" >> '%s'
case " $* " in
  *" -filters "*)
    echo ' ... silo_scale V->V scale'
    echo ' ... silo_scale_cuda V->V scale'
    echo ' ... scale_cuda V->V scale'
    echo ' ... scale_vaapi V->V scale'
    echo ' ... scale_opencl V->V scale'
    echo ' ... overlay_opencl VV->V overlay'
    echo ' ... hwmap V->V map'
    echo ' ... hwupload V->V upload'
    echo ' ... hwdownload V->V download'
    echo ' ... sidedata V->V sidedata'
    echo ' ... silo_tonemap V->V tm'
    echo ' ... silo_tonemap_cuda V->V tm'
    echo ' ... silo_tonemap_opencl V->V tm'
    echo ' ... libplacebo N->V tm'
    echo ' ... tonemap_vaapi V->V tm'
    exit 0 ;;
  *" -decoders "*)
    echo ' V..... h264_qsv H.264 QSV'
    exit 0 ;;
  *" -encoders "*)
    echo ' V..... libx264 H.264'
    echo ' V..... h264_qsv H.264 QSV'
    echo ' V..... hevc_qsv HEVC QSV'
    echo ' V..... h264_vaapi H.264 VAAPI'
    echo ' V..... hevc_vaapi HEVC VAAPI'
    echo ' V..... h264_nvenc H.264 NVENC'
    echo ' V..... hevc_nvenc HEVC NVENC'
    exit 0 ;;
  *" -h filter=vpp_qsv "*)
    echo 'Filter vpp_qsv'
    echo '   scale_mode <int>'
    echo '     ve 1'
    exit 0 ;;
  *" -h filter=libplacebo "*)
    echo 'Filter libplacebo'
    echo '   shader_cache <string>'
    echo '   silo_amd_queue <boolean>'
    exit 0 ;;
  *" -hwaccels "*)
    echo 'cuda'
    echo 'qsv'
    echo 'vaapi'
    exit 0 ;;
  *)
    exit 0 ;;
esac
`, logPath)
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, logPath
}

func TestWarmHardwareEncoderPrimesQSVCapabilitiesAndCachesRepeatCalls(t *testing.T) {
	env := setupHEVCEncoderTest(t)
	tonemap.InvalidateProbeCache()
	t.Cleanup(tonemap.InvalidateProbeCache)
	env.addRenderDevice(t, "renderD128", "0x8086")
	dev := filepath.Join(env.driDir, "renderD128")
	bin, logPath := writeWarmupFakeFFmpeg(t)

	if err := WarmHardwareEncoder(t.Context(), bin, transcodeHWQSV, dev, TranscodePresetBalanced); err != nil {
		t.Fatalf("WarmHardwareEncoder(qsv) = %v", err)
	}

	logged, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	logText := string(logged)
	for _, want := range []string{
		"-filters",
		"-decoders",
		"-h filter=vpp_qsv",
		"-c:v hevc_qsv",
		"-low_power 1",
		"-encoders",
	} {
		if !strings.Contains(logText, want) {
			t.Errorf("QSV warmup missed probe %q; log:\n%s", want, logText)
		}
	}

	// Second call must hit every cache without spawning any extra commands.
	beforeLines := len(strings.Split(strings.TrimSpace(logText), "\n"))
	if err := WarmHardwareEncoder(t.Context(), bin, transcodeHWQSV, dev, TranscodePresetBalanced); err != nil {
		t.Fatalf("second WarmHardwareEncoder(qsv) = %v", err)
	}
	loggedAfter, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	afterLines := len(strings.Split(strings.TrimSpace(string(loggedAfter)), "\n"))
	if afterLines != beforeLines {
		t.Fatalf("repeat QSV warmup spawned %d extra commands:\n%s", afterLines-beforeLines, string(loggedAfter))
	}
}

func TestWarmHardwareEncoderPrimesAMDVAAPIRateControlVulkanQueueAndToneMap(t *testing.T) {
	env := setupHEVCEncoderTest(t)
	tonemap.InvalidateProbeCache()
	t.Cleanup(tonemap.InvalidateProbeCache)
	prevAMD := isAMDDRMDevice
	isAMDDRMDevice = func(string) bool { return true }
	t.Cleanup(func() { isAMDDRMDevice = prevAMD })

	env.addRenderDevice(t, "renderD128", "0x1002")
	dev := filepath.Join(env.driDir, "renderD128")
	bin, logPath := writeWarmupFakeFFmpeg(t)

	if err := WarmHardwareEncoder(t.Context(), bin, transcodeHWVAAPI, dev, TranscodePresetBalanced); err != nil {
		t.Fatalf("WarmHardwareEncoder(vaapi/amd) = %v", err)
	}

	logged, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	logText := string(logged)
	for _, want := range []string{
		"-filters",
		"-decoders",
		"-abort_on partial_hls -h filter=libplacebo",
		"-c:v h264_vaapi -rc_mode VBR",
		"-c:v hevc_vaapi -rc_mode VBR",
		"-encoders",
	} {
		if !strings.Contains(logText, want) {
			t.Errorf("AMD VAAPI warmup missed probe %q; log:\n%s", want, logText)
		}
	}
}

func TestWarmHardwareEncoderPrimesNVENCCapabilitiesAndRespectsCancel(t *testing.T) {
	setupHEVCEncoderTest(t)
	tonemap.InvalidateProbeCache()
	t.Cleanup(tonemap.InvalidateProbeCache)
	bin, logPath := writeWarmupFakeFFmpeg(t)

	if err := WarmHardwareEncoder(t.Context(), bin, transcodeHWNVENC, "", TranscodePresetBalanced); err != nil {
		t.Fatalf("WarmHardwareEncoder(nvenc) = %v", err)
	}

	logged, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	logText := string(logged)
	for _, want := range []string{
		"-filters",
		"-split_encode_mode 2",
		"-tf_level 4",
		"-c:v hevc_nvenc",
		"-encoders",
	} {
		if !strings.Contains(logText, want) {
			t.Errorf("NVENC warmup missed probe %q; log:\n%s", want, logText)
		}
	}
	if !supportsSiloScaleCUDA(t.Context(), bin) {
		t.Fatal("silo_scale_cuda was not warmed into sdrFilters cache")
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := WarmHardwareEncoder(canceled, bin, transcodeHWNVENC, "", TranscodePresetBalanced); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled WarmHardwareEncoder() = %v, want context.Canceled", err)
	}
}
