//go:build !windows

package playback

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/Silo-Server/silo-server/internal/mediaprobe"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

// The live tone-map source fixtures drive ffmpeg/ffprobe through POSIX shell
// scripts, so the tests exercising them are gated to non-Windows builds.

func TestStartTranscodeRejectsLivePrimaryVideoMismatchBeforeFFmpeg(t *testing.T) {
	opts, ffmpegMarker := mismatchedToneMapExecutionFixture(t)
	opts.OutputDir = filepath.Join(t.TempDir(), "hls")
	opts.SessionID = "metadata-mismatch"
	opts.SegmentDuration = 2

	session, err := StartTranscode(context.Background(), opts)
	if session != nil {
		_ = session.Close()
	}
	if !errors.Is(err, tonemap.ErrSourceRevisionChanged) {
		t.Fatalf("StartTranscode() error = %v, want ErrSourceRevisionChanged", err)
	}
	if _, statErr := os.Stat(ffmpegMarker); !os.IsNotExist(statErr) {
		t.Fatalf("FFmpeg ran before live source rejection: %v", statErr)
	}
}

func TestRestartRejectsChangedToneMapSourceBeforeStoppingCurrentProcess(t *testing.T) {
	opts, ffmpegMarker := mismatchedToneMapExecutionFixture(t)
	dir := filepath.Dir(opts.InputPath)
	done := make(chan struct{})
	close(done)
	canceled := false
	session := &TranscodeSession{
		cancel:    func() { canceled = true },
		done:      done,
		running:   true,
		outputDir: dir,
		opts:      opts,
	}

	if err := session.Restart(context.Background(), 20, 10); !errors.Is(err, tonemap.ErrSourceRevisionChanged) {
		t.Fatalf("Restart() error = %v, want ErrSourceRevisionChanged", err)
	}
	if canceled {
		t.Fatal("Restart() stopped the current process before validating the frozen source")
	}
	if _, statErr := os.Stat(ffmpegMarker); !os.IsNotExist(statErr) {
		t.Fatalf("restart FFmpeg ran before live source rejection: %v", statErr)
	}
	session.mu.Lock()
	restartCount := session.restartCount
	restarting := session.restarting
	session.mu.Unlock()
	if restarting != nil || restartCount != 0 {
		t.Fatalf("failed validation left restarting=%v restartCount=%d, want nil/0", restarting, restartCount)
	}
}

// TestPrepareFileAppliesProfile81RPU freezes the plain PQ recipe every node
// accepts. The executor applies the RPU only to a live Profile 8.1 track and only
// where its filter passed the Dolby Vision conversion. A start on one GPU of a
// probed list takes the list's answer: the second probe that would run here gives
// the opposite one.
func TestPrepareFileAppliesProfile81RPU(t *testing.T) {
	for _, tt := range []struct {
		name, codec string
		profile     int
		listProbe   string // exit status of the list's Dolby Vision conversion, if probed
		want        string
	}{
		{name: "software, nothing probed yet", codec: "hevc", profile: 8, want: ":apply_dovi=1"},
		{name: "one GPU of a list that passed", codec: "hevc", profile: 8, listProbe: "0", want: ":apply_dovi=1"},
		{name: "one GPU of a list that failed", codec: "hevc", profile: 8, listProbe: "1", want: ":apply_dovi=0"},
		{name: "AV1 profile 10.1", codec: "av1", profile: 10, want: ":apply_dovi=0"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			opts, dir := dolbyVisionToneMapFixture(t, tt.codec, tt.profile, "")
			if tt.listProbe != "" {
				opts.HWAccel, opts.HWDevice = transcodeHWNVENC, "0"
				opts.ToneMapPolicy, opts.ToneMapMode, opts.ToneMapFilter = tonemap.PolicyHardwareOnly, tonemap.ModeHardware, tonemap.HardwareFilterSiloCUDA
				verdict := filepath.Join(dir, "rpu-exit")
				if err := os.WriteFile(verdict, []byte(tt.listProbe), 0o600); err != nil {
					t.Fatal(err)
				}
				probed, err := tonemap.Probe(t.Context(), opts.FFmpegPath, opts.HWAccel, "0,1")
				if err != nil || probed.FilterFor(opts.ToneMapMode, tonemap.SourcePQ) != opts.ToneMapFilter {
					t.Fatalf("probe = %#v, %v, want %s for PQ", probed, err, opts.ToneMapFilter)
				}
				if err := os.WriteFile(verdict, []byte(map[string]string{"0": "1", "1": "0"}[tt.listProbe]), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := PrepareFile(t.Context(), opts, filepath.Join(dir, "out.mp4")); err != nil {
				t.Fatal(err)
			}
			args, err := os.ReadFile(filepath.Join(dir, "encode"))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(args), tt.want) {
				t.Fatalf("encode arguments lack %q: %s", tt.want, args)
			}
		})
	}
}

// TestStartTranscodeStopsWhenCanceledDuringRPUProbe ends the request while the
// start waits for a probe. The encode outlives its request by design, so one
// launched after that has nobody to stop it.
func TestStartTranscodeStopsWhenCanceledDuringRPUProbe(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "probing")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	opts, dir := dolbyVisionToneMapFixture(t, "hevc", 8, fifo)
	opts.OutputDir, opts.SessionID, opts.SegmentDuration = filepath.Join(dir, "hls"), "canceled", 2
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	returned := make(chan struct{})
	go func() {
		// Opening it waits until the probe reads it, and closing it lets the
		// probe go on.
		probing, err := os.OpenFile(fifo, os.O_WRONLY, 0)
		cancel()
		<-returned
		if err == nil {
			_ = probing.Close()
		}
	}()

	session, err := StartTranscode(ctx, opts)
	close(returned)
	if session != nil {
		_ = session.Close()
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("StartTranscode() error = %v, want the request's cancellation", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "encode")); !os.IsNotExist(statErr) {
		t.Fatalf("FFmpeg ran for a canceled request: %v", statErr)
	}
}

// dolbyVisionToneMapFixture returns a software plain PQ recipe for a live track
// with an HDR10-compatible Dolby Vision configuration. Its FFmpeg passes every
// probe, except that a Dolby Vision conversion exits with the status in
// <dir>/rpu-exit, and a probe reads probeFIFO first when one is given. An encode
// leaves its arguments in <dir>/encode.
func dolbyVisionToneMapFixture(t *testing.T, codec string, profile int, probeFIFO string) (opts TranscodeOpts, dir string) {
	t.Helper()
	dir = t.TempDir()
	write := func(name, body string, mode os.FileMode) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	input := write("movie.mkv", "source", 0o600)
	ffprobe := write("ffprobe", `#!/bin/sh
printf '%s' '{"streams":[{"index":0,"codec_name":"`+codec+`","codec_type":"video","profile":"`+map[string]string{"hevc": "Main 10", "av1": "Main"}[codec]+`","width":3840,"height":2160,"avg_frame_rate":"24/1","pix_fmt":"yuv420p10le","color_range":"tv","color_primaries":"bt2020","color_transfer":"smpte2084","color_space":"bt2020nc","side_data_list":[{"side_data_type":"DOVI configuration record","dv_profile":`+
		strconv.Itoa(profile)+`,"dv_level":6,"rpu_present_flag":1,"el_present_flag":0,"bl_present_flag":1,"dv_bl_signal_compatibility_id":1}]}]}'
`, 0o755)
	waitForTest := ""
	if probeFIFO != "" {
		waitForTest = "read _ < '" + probeFIFO + "'; "
	}
	ffmpeg := write("ffmpeg", `#!/bin/sh
case "$*" in
*-filters) `+waitForTest+`for f in silo_tonemap sidedata silo_tonemap_cuda scale_cuda; do echo " .. $f V->V x"; done; exit;;
*-encoders) echo libx264 h264_nvenc; exit;;
*"-f null -") case "$*" in *apply_dovi=1*) exit "$(cat '`+dir+`/rpu-exit' 2>/dev/null || echo 0)";; esac; exit;;
esac
printf '%s' "$*" > '`+dir+`/encode'
for last; do :; done
printf output > "$last"
`, 0o755)
	track, err := mediaprobe.ProbePrimaryVideoTrack(t.Context(), ffprobe, input)
	if err != nil {
		t.Fatal(err)
	}
	return TranscodeOpts{
		InputPath: input, FFmpegPath: ffmpeg, TargetCodecVideo: "h264", TargetCodecAudio: "aac", TargetResolution: "1080p",
		ToneMapPolicy: tonemap.PolicySoftwareOnly, ToneMapMode: tonemap.ModeSoftware,
		ToneMapSourceKind: tonemap.SourcePQ, ToneMapFilter: tonemap.SoftwareFilterSilo,
		ToneMapRecipeVersion:  TransformationHDRToSDRToneMapRecipeVersionV3,
		ToneMapSourceRevision: tonemap.RevisionForFile(&models.MediaFile{ID: 42, FileSize: 6, VideoTracks: []models.VideoTrack{track}}),
	}, dir
}

func mismatchedToneMapExecutionFixture(t *testing.T) (TranscodeOpts, string) {
	t.Helper()
	dir := t.TempDir()
	inputPath := filepath.Join(dir, "movie.mkv")
	if err := os.WriteFile(inputPath, []byte("source"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(inputPath)
	if err != nil {
		t.Fatal(err)
	}
	frozenTrack := toneMapValidationTrack("Main 10")
	revision := tonemap.RevisionForFile(&models.MediaFile{
		ID: 42, FileSize: info.Size(), VideoTracks: []models.VideoTrack{frozenTrack},
	})
	ffprobePath := filepath.Join(dir, "ffprobe")
	liveJSON := `{"streams":[{"index":0,"codec_name":"hevc","codec_type":"video","profile":"Main","level":153,"width":3840,"height":2160,"avg_frame_rate":"24000/1001","pix_fmt":"yuv420p10le","color_range":"tv","color_primaries":"bt2020","color_transfer":"smpte2084","color_space":"bt2020nc"}]}`
	if err := os.WriteFile(ffprobePath, []byte("#!/bin/sh\nprintf '%s' '"+liveJSON+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ffmpegMarker := filepath.Join(dir, "ffmpeg-ran")
	ffmpegPath := filepath.Join(dir, "ffmpeg")
	ffmpegScript := "#!/bin/sh\ntouch '" + ffmpegMarker + "'\nfor last; do :; done\nprintf output > \"$last\"\n"
	if err := os.WriteFile(ffmpegPath, []byte(ffmpegScript), 0o755); err != nil {
		t.Fatal(err)
	}
	return TranscodeOpts{
		InputPath: inputPath, TargetCodecVideo: "h264", TargetCodecAudio: "aac", FFmpegPath: ffmpegPath,
		ToneMapPolicy: tonemap.PolicySoftwareOnly, ToneMapMode: tonemap.ModeSoftware,
		ToneMapSourceKind: tonemap.SourcePQ, ToneMapFilter: tonemap.SoftwareFilterBT2390,
		ToneMapRecipeVersion:  TransformationHDRToSDRToneMapRecipeVersionV3,
		ToneMapSourceRevision: revision,
	}, ffmpegMarker
}

func toneMapValidationTrack(profile string) models.VideoTrack {
	return models.VideoTrack{
		Codec: "hevc", Profile: profile, Level: 153, Width: 3840, Height: 2160, FrameRate: "23.976",
		ColorRange: "tv", ColorPrimaries: "bt2020", ColorTransfer: "smpte2084", ColorSpace: "bt2020nc",
		BitDepth: 10, PixelFormat: "yuv420p10le",
	}
}
