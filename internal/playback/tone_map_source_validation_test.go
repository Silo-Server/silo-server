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

func TestToneMapPathHashFailureIsTransient(t *testing.T) {
	path := filepath.Join(t.TempDir(), "short-source.mkv")
	if err := os.WriteFile(path, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := validateToneMapSource(context.Background(), TranscodeOpts{
		InputPath: path, ToneMapMode: tonemap.ModeSoftware,
		ToneMapSourceRevision: tonemap.SourceRevision{MediaFileID: 1, FileSize: 5, FileHash: "0123456789abcdef"},
	})
	if !errors.Is(err, ErrToneMapSourceValidationUnavailable) || errors.Is(err, tonemap.ErrSourceRevisionChanged) {
		t.Fatalf("validateToneMapSource() error = %v, want transient validation unavailable", err)
	}
}

// With hw_accel=auto and no hw_device, the tone-map probe has to smoke-test the
// GPU detection verified and execution will open: not a fixed renderD128 the
// host may not have (#5918), and not the first render node, which here belongs
// to another vendor.
func TestResolveToneMapExecutorProbesTheVerifiedRenderDevice(t *testing.T) {
	env := setupHWAccelTest(t)
	env.addRenderDevice(t, "renderD128", "0x1002")
	env.addRenderDevice(t, "renderD129", "0x8086")
	device := filepath.Join(env.driDir, "renderD129")
	t.Cleanup(tonemap.InvalidateProbeCache)

	dir := t.TempDir()
	ffmpeg, logPath := filepath.Join(dir, "ffmpeg"), filepath.Join(dir, "commands.log")
	script := "#!/bin/sh\n" +
		fmt.Sprintf("printf '%%s\\n' \"$*\" >> %q\n", logPath) +
		"case \"$*\" in\n" +
		"  *-hwaccels*) echo qsv ;;\n" +
		"  *-encoders*) printf ' V..... h264_qsv\\n V..... hevc_qsv\\n V..... libx264\\n' ;;\n" +
		"  *-filters*) printf ' ... tonemap_opencl V->V\\n ... hwmap V->V\\n ... scale_vaapi V->V\\n ... overlay_opencl VV->V\\n ... scale_opencl V->V\\n ... tonemapx V->V\\n ... zscale V->V\\n ... sidedata V->V\\n' ;;\n" +
		"esac\n"
	if err := os.WriteFile(ffmpeg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	opts, err := ResolveToneMapExecutor(context.Background(), TranscodeOpts{
		FFmpegPath:            ffmpeg,
		HWAccel:               HWAccelAuto,
		ToneMapPolicy:         tonemap.PolicyHardwareOnly,
		ToneMapMode:           tonemap.ModeHardware,
		ToneMapSourceKind:     tonemap.SourcePQ,
		ToneMapRecipeVersion:  TransformationHDRToSDRToneMapRecipeVersionV3,
		ToneMapSourceRevision: tonemap.SourceRevision{MediaFileID: 1, FileSize: 5},
	})
	if err != nil {
		t.Fatalf("ResolveToneMapExecutor() error = %v, want the QSV executor detection verified", err)
	}
	if opts.HWAccel != transcodeHWQSV || opts.ToneMapFilter != tonemap.HardwareFilterOpenCL {
		t.Fatalf("executor = %s/%s, want qsv/%s", opts.HWAccel, opts.ToneMapFilter, tonemap.HardwareFilterOpenCL)
	}
	logged := fakeFFmpegLog(t, fakeFFmpegBinary{path: ffmpeg, logPath: logPath})
	smokes := 0
	for _, line := range strings.Split(logged, "\n") {
		if !strings.Contains(line, tonemap.HardwareFilterOpenCL) {
			continue
		}
		smokes++
		if !strings.Contains(line, device) {
			t.Fatalf("hardware tone-map smoke ran on another device, want %s: %s", device, line)
		}
	}
	if smokes == 0 {
		t.Fatalf("no hardware tone-map smoke ran; commands:\n%s", logged)
	}
}

func TestResolveToneMapExecutorClassifiesCanceledProbeAsUnavailable(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := ResolveToneMapExecutor(ctx, TranscodeOpts{
		ToneMapPolicy:        tonemap.PolicySoftwareOnly,
		ToneMapMode:          tonemap.ModeSoftware,
		ToneMapSourceKind:    tonemap.SourcePQ,
		ToneMapRecipeVersion: TransformationHDRToSDRToneMapRecipeVersionV3,
		ToneMapSourceRevision: tonemap.SourceRevision{
			MediaFileID: 1,
			FileSize:    5,
		},
	})
	if !errors.Is(err, ErrToneMapExecutorUnavailable) || !errors.Is(err, context.Canceled) {
		t.Fatalf("ResolveToneMapExecutor() error = %v, want executor unavailable + canceled", err)
	}
}
