package playback

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/tonemap"
)

// These tests verify codec admission, not probe deadlines. Preserve the
// production timeout so package-level parallelism cannot kill healthy fakes.
func setupHEVCEncoderTest(t *testing.T) *hwAccelTestEnv {
	t.Helper()
	timeout := hwProbeCommandTimeout
	env := setupHWAccelTest(t)
	hwProbeCommandTimeout = timeout
	return env
}

func hevcEncoderTestFFmpeg(t *testing.T, hardwareOK, softwareOK bool) (string, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "ffmpeg")
	logPath := filepath.Join(dir, "commands")
	exitStatus := func(ok bool) int {
		if ok {
			return 0
		}
		return 1
	}
	script := fmt.Sprintf(`#!/bin/sh
echo "$*" >> '%s'
case " $* " in
*' -hwaccels '*) echo videotoolbox; exit 0 ;;
*' -encoders '*) echo ' V....D h264_videotoolbox'; echo ' V....D hevc_videotoolbox'; exit 0 ;;
*' -c:v hevc_'*) exit %d ;;
*' -c:v libx265 '*) exit %d ;;
esac
`, logPath, exitStatus(hardwareOK), exitStatus(softwareOK))
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path, logPath
}

func TestHEVCSoftwareFallbackPreservesHardwareToneMapping(t *testing.T) {
	for _, backend := range []string{transcodeHWQSV, transcodeHWVAAPI, transcodeHWNVENC, transcodeHWVideoToolbox} {
		for _, subtitle := range []string{"none", "text", "bitmap"} {
			t.Run(backend+"/"+subtitle, func(t *testing.T) {
				setupHEVCEncoderTest(t)
				ffmpeg, _ := hevcEncoderTestFFmpeg(t, false, true)
				filter := map[string]string{
					transcodeHWQSV: tonemap.HardwareFilterOpenCL, transcodeHWVAAPI: tonemap.HardwareFilterVAAPI,
					transcodeHWNVENC: tonemap.HardwareFilterCUDA, transcodeHWVideoToolbox: tonemap.HardwareFilterVideoToolbox,
				}[backend]
				opts := TranscodeOpts{
					InputPath: "/media/source.mkv", OutputDir: t.TempDir(), FFmpegPath: ffmpeg,
					TargetCodecVideo: transcodeCodecHEVC, HWAccel: backend, HWDevice: "selected-device", TargetResolution: "1080p",
					ToneMapMode: tonemap.ModeHardware, ToneMapSourceKind: tonemap.SourcePQ, ToneMapFilter: filter,
					SourceVideoCodec: transcodeCodecHEVC, SourceVideoProfile: "Main 10", SourceVideoBitDepth: 10,
				}
				if subtitle != "none" {
					opts.SubtitleBurnIn = true
					opts.SubtitleTrackIndex = 0
					opts.SubtitleCodec = "subrip"
					if subtitle == "bitmap" {
						opts.SubtitleCodec = "hdmv_pgs_subtitle"
					}
				}
				resolved, err := resolveHEVCTranscodeEncoder(context.Background(), opts)
				if err != nil {
					t.Fatal(err)
				}
				if resolved.HWAccel != backend || resolved.ToneMapMode != tonemap.ModeHardware || resolved.ToneMapFilter != filter {
					t.Fatalf("fallback changed frozen tone-map executor: %#v", resolved)
				}
				args := strings.Join(buildFFmpegArgs(resolved), " ")
				if !strings.Contains(args, "-c:v libx265") || !strings.Contains(args, filter) {
					t.Fatalf("fallback lost software encode or hardware conversion: %s", args)
				}
				if backend != transcodeHWVideoToolbox {
					end := "hwdownload,format=nv12"
					if subtitle == "bitmap" {
						end += "[vout]"
					}
					if !strings.Contains(args, end+" -") {
						t.Fatalf("fallback does not download converted output for libx265: %s", args)
					}
				}
			})
		}
	}
}

func TestHEVCEncoderRejectsUnverifiedSoftwareFallback(t *testing.T) {
	setupHEVCEncoderTest(t)
	ffmpeg, logPath := hevcEncoderTestFFmpeg(t, false, false)
	session, err := StartTranscode(context.Background(), TranscodeOpts{
		InputPath: "/media/source.mkv", OutputDir: t.TempDir(), FFmpegPath: ffmpeg,
		TargetCodecVideo: transcodeCodecHEVC, HWAccel: transcodeHWVAAPI, HWDevice: "selected-device",
	})
	if err == nil || session != nil {
		if session != nil {
			session.cancel()
			<-session.done
		}
		t.Fatal("started HEVC without a working hardware or software encoder")
	}
	commands, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(commands), "/media/source.mkv") {
		t.Fatalf("unverified recipe reached media execution: %s", commands)
	}
	if count := hwDeviceActiveCount("selected-device"); count != 0 {
		t.Fatalf("failed HEVC startup leaked %d GPU reservations", count)
	}
}

// A capped VAAPI encode forces the first verified capped mode, and moves to
// software when the device verifies none, keeping a frozen GPU tone-map graph.
func TestVAAPIRateControlFallsBackToCBRThenSoftware(t *testing.T) {
	for _, tc := range []struct {
		name     string
		vbr, cbr bool
		codec    string
		x265     bool
		noX264   bool
		toneMap  tonemap.Mode
		wantMode string
		wantHW   string
		wantSW   bool
		wantErr  bool
	}{
		{name: "vbr", vbr: true, cbr: true, wantMode: vaapiRateControlVBR, wantHW: transcodeHWVAAPI},
		{name: "cbr only", cbr: true, wantMode: vaapiRateControlCBR, wantHW: transcodeHWVAAPI},
		{name: "neither", wantHW: transcodeHWNone},
		{name: "neither, hardware tone map", toneMap: tonemap.ModeHardware, wantHW: transcodeHWVAAPI, wantSW: true},
		{name: "neither, HEVC without libx265", codec: transcodeCodecHEVC, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupHEVCEncoderTest(t)
			exit := func(ok bool) int {
				if ok {
					return 0
				}
				return 1
			}
			ffmpeg := filepath.Join(t.TempDir(), "ffmpeg")
			script := fmt.Sprintf("#!/bin/sh\ncase \" $* \" in\n*' -rc_mode VBR '*) exit %d ;;\n*' -rc_mode CBR '*) exit %d ;;\n*' -c:v hevc_vaapi '*) exit 1 ;;\n*' -c:v libx265 '*) exit %d ;;\n*' -c:v libx264 '*) exit %d ;;\nesac\n", exit(tc.vbr), exit(tc.cbr), exit(tc.x265), exit(!tc.noX264))
			if err := os.WriteFile(ffmpeg, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			codec := tc.codec
			if codec == "" {
				codec = transcodeCodecH264
			}
			opts := TranscodeOpts{
				FFmpegPath: ffmpeg, HWAccel: transcodeHWVAAPI, HWDevice: "selected-device",
				TargetCodecVideo: codec, TargetBitrateKbps: 5000, ToneMapMode: tc.toneMap,
			}
			resolved, err := resolveHEVCTranscodeEncoder(t.Context(), opts)
			if err == nil {
				resolved, err = resolveVAAPIRateControl(t.Context(), resolved)
			}
			if tc.wantErr {
				if err == nil {
					t.Fatalf("software fallback started without a working software encoder: %#v", resolved)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if resolved.vaapiRateControl != tc.wantMode || resolved.HWAccel != tc.wantHW || resolved.softwareEncode != tc.wantSW {
				t.Fatalf("mode/backend/software = %q/%q/%v, want %q/%q/%v",
					resolved.vaapiRateControl, resolved.HWAccel, resolved.softwareEncode, tc.wantMode, tc.wantHW, tc.wantSW)
			}
			if tc.wantHW == transcodeHWNone || tc.wantSW {
				want := map[string]string{transcodeCodecH264: "-c:v libx264", transcodeCodecHEVC: "-c:v libx265"}[codec]
				if args := strings.Join(appendVideoArgs(nil, resolved), " "); !strings.Contains(args, want) {
					t.Fatalf("software fallback args missing %q: %s", want, args)
				}
			}
		})
	}
}
