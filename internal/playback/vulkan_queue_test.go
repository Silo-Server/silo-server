package playback

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/tonemap"
)

func TestVulkanQueueCandidateExtendsTo4K1080pAndH264(t *testing.T) {
	base := func() TranscodeOpts {
		return TranscodeOpts{
			FastStart: true, ExecutionMode: "integrated",
			HWAccel: transcodeHWVAAPI, HWDevice: "/dev/dri/renderD128",
			SourceVideoCodec: transcodeCodecHEVC, SourceVideoProfile: "Main 10", SourceVideoBitDepth: 10, SourceVideoProgressive: true,
			SourceVideoWidth: 3840, SourceVideoHeight: 2160, TargetResolution: "2160p",
			TargetCodecVideo: transcodeCodecHEVC, TargetBitrateKbps: 20000,
			ToneMapMode: tonemap.ModeHardware, ToneMapFilter: tonemap.HardwareFilterLibplacebo,
			ToneMapSourceKind: tonemap.SourcePQ,
		}
	}

	tests := []struct {
		name   string
		mutate func(*TranscodeOpts)
		want   bool
	}{
		{name: "4K to 4K HEVC HDR10", mutate: func(*TranscodeOpts) {}, want: true},
		{name: "4K to 1080p H.264 HDR10", mutate: func(o *TranscodeOpts) {
			o.TargetResolution = "1080p"
			o.TargetCodecVideo = transcodeCodecH264
		}, want: true},
		{name: "4K to 1080p HEVC DV P5", mutate: func(o *TranscodeOpts) {
			o.TargetResolution = "1080p"
			o.ToneMapSourceKind = tonemap.SourceDolbyVision
			o.ToneMapDVConfigPresent = true
			o.ToneMapDVBLCompatIDPresent = true
			o.ToneMapDVBLPresent = true
			o.ToneMapDVRPUPresent = true
		}, want: true},
		{name: "4K to 1080p H.264 DV P5", mutate: func(o *TranscodeOpts) {
			o.TargetResolution = "1080p"
			o.TargetCodecVideo = transcodeCodecH264
			o.ToneMapSourceKind = tonemap.SourceDolbyVision
			o.ToneMapDVConfigPresent = true
			o.ToneMapDVBLCompatIDPresent = true
			o.ToneMapDVBLPresent = true
			o.ToneMapDVRPUPresent = true
		}, want: true},
		{name: "cropped 4K to 1080p H.264", mutate: func(o *TranscodeOpts) {
			o.SourceVideoHeight = 1608
			o.TargetResolution = "1080p"
			o.TargetCodecVideo = transcodeCodecH264
		}, want: true},
		{name: "cropped 4K native height", mutate: func(o *TranscodeOpts) {
			o.SourceVideoHeight = 1608
			o.TargetResolution = "1608p"
		}, want: true},
		{name: "rejects 720p downscale", mutate: func(o *TranscodeOpts) {
			o.TargetResolution = "720p"
			o.TargetCodecVideo = transcodeCodecH264
		}, want: false},
		{name: "rejects 1080p source", mutate: func(o *TranscodeOpts) {
			o.SourceVideoWidth = 1920
			o.SourceVideoHeight = 1080
			o.TargetResolution = "1080p"
		}, want: false},
		{name: "rejects seek start", mutate: func(o *TranscodeOpts) { o.SeekSeconds = 15 }, want: false},
		{name: "rejects copy codec", mutate: func(o *TranscodeOpts) { o.TargetCodecVideo = codecCopyV3 }, want: false},
		{name: "rejects subtitle burn-in", mutate: func(o *TranscodeOpts) { o.SubtitleBurnIn = true }, want: false},
		{name: "rejects multi-GPU list", mutate: func(o *TranscodeOpts) { o.HWDevice = "/dev/dri/renderD128,/dev/dri/renderD129" }, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := base()
			tt.mutate(&opts)
			if got := opts.VulkanQueueCandidate(); got != tt.want {
				t.Fatalf("VulkanQueueCandidate() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestVulkanStartupFilesMatchFMP4AndMPEGTS(t *testing.T) {
	hevcOpts := TranscodeOpts{TargetCodecVideo: transcodeCodecHEVC}
	if !vulkanStartupFilesMatch(hevcOpts, []string{hlsInitSegmentName, "seg_00000.m4s"}) {
		t.Fatal("fMP4 HEVC startup files unexpectedly rejected")
	}
	if vulkanStartupFilesMatch(hevcOpts, []string{"seg_00000.m4s"}) {
		t.Fatal("fMP4 HEVC without init.mp4 unexpectedly accepted")
	}
	if vulkanStartupFilesMatch(hevcOpts, []string{hlsInitSegmentName, "seg_00001.m4s"}) {
		t.Fatal("fMP4 HEVC with wrong opening segment unexpectedly accepted")
	}

	h264Opts := TranscodeOpts{TargetCodecVideo: transcodeCodecH264}
	if !vulkanStartupFilesMatch(h264Opts, []string{"seg_00000.ts"}) {
		t.Fatal("MPEG-TS H.264 startup files unexpectedly rejected")
	}
	if vulkanStartupFilesMatch(h264Opts, []string{hlsInitSegmentName, "seg_00000.ts"}) {
		t.Fatal("MPEG-TS H.264 with unexpected init.mp4 accepted")
	}
	if vulkanStartupFilesMatch(h264Opts, []string{"seg_00001.ts"}) {
		t.Fatal("MPEG-TS H.264 with wrong opening segment unexpectedly accepted")
	}
}

func TestSupportsVulkanQueueCachesCoalescesAndInvalidates(t *testing.T) {
	setupHEVCEncoderTest(t)
	tonemap.InvalidateProbeCache()
	t.Cleanup(tonemap.InvalidateProbeCache)

	dir := t.TempDir()
	bin := filepath.Join(dir, "ffmpeg")
	logPath := filepath.Join(dir, "calls.log")
	writeScript := func(withQueue bool) {
		t.Helper()
		queueLine := ""
		if withQueue {
			queueLine = "echo '   silo_amd_queue    <boolean>    ..FV.......'\n"
		}
		script := fmt.Sprintf("#!/bin/sh\necho \"$*\" >> '%s'\necho '   shader_cache      <string>     ..FV.......'\n%sexit 0\n", logPath, queueLine)
		if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeScript(true)

	// Concurrent callers coalesce via singleflight and reuse the cached entry.
	var wg sync.WaitGroup
	results := make([]bool, 6)
	for i := range results {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx] = supportsVulkanQueue(t.Context(), bin)
		}(i)
	}
	wg.Wait()
	for i, got := range results {
		if !got {
			t.Fatalf("caller %d got supportsVulkanQueue=false, want true", i)
		}
	}
	// Repeat call hits cache with zero extra spawns.
	if !supportsVulkanQueue(t.Context(), bin) {
		t.Fatal("cached supportsVulkanQueue returned false")
	}
	countCalls := func() int {
		data, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		trimmed := strings.TrimSpace(string(data))
		if trimmed == "" {
			return 0
		}
		return len(strings.Split(trimmed, "\n"))
	}
	if n := countCalls(); n != 1 {
		t.Fatalf("ffmpeg invocation count = %d, want 1 (cached + singleflight)", n)
	}
	// Observing help output also enabled libplacebo shader_cache without an extra probe.
	if !strings.Contains(tonemap.VulkanFilter(tonemap.SourcePQ, 1080), ":shader_cache=") {
		t.Fatal("supportsVulkanQueue did not record libplacebo shader_cache support")
	}

	// Replacing the binary in place with updated mtime/size invalidates the cache.
	writeScript(false)
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(bin, future, future); err != nil {
		t.Fatal(err)
	}
	if supportsVulkanQueue(t.Context(), bin) {
		t.Fatal("replaced ffmpeg without silo_amd_queue unexpectedly returned true")
	}
	if n := countCalls(); n != 2 {
		t.Fatalf("after binary replacement calls = %d, want 2", n)
	}

	// InvalidateHWProbeCache forces a fresh check even without changing the file.
	InvalidateHWProbeCache()
	if supportsVulkanQueue(t.Context(), bin) {
		t.Fatal("post-invalidation supportsVulkanQueue unexpectedly returned true")
	}
	if n := countCalls(); n != 3 {
		t.Fatalf("after InvalidateHWProbeCache calls = %d, want 3", n)
	}
}
