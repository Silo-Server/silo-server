package playback

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/tonemap"
)

func TestFastSoftwareSegmentDynamicGate(t *testing.T) {
	writeFile := func(t *testing.T, dir, name string, size int) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), bytes.Repeat([]byte("a"), size), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("admits fast opening segment across 1080p, 4K HEVC fMP4, HDR, Quality, and resume", func(t *testing.T) {
		cases := []struct {
			name     string
			opts     TranscodeOpts
			manifest string
			files    map[string]int
			elapsed  time.Duration
		}{
			{
				name: "1080p->1080p H264 0.5s ramp",
				opts: TranscodeOpts{
					HWAccel: transcodeHWNone, TargetCodecVideo: "h264", TargetResolution: "1080p",
					SourceVideoHeight: 1080, SegmentDuration: 2, TotalDuration: 120, FastStart: true,
					StartupRampMode: StartupRampHalfSecond, StartupRampSlot: 0, StartSegmentNumber: 0,
				},
				manifest: "#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:0.500500,\nseg_00000.ts\n",
				files:    map[string]int{"seg_00000.ts": 8192},
				elapsed:  400 * time.Millisecond, // <= 0.75 * 500ms + 50ms = 425ms
			},
			{
				name: "4K->4K HEVC fMP4 0.25s ramp with spawn overhead allowance",
				opts: TranscodeOpts{
					HWAccel: transcodeHWNone, TargetCodecVideo: "hevc", TargetResolution: "2160p",
					SourceVideoHeight: 2160, SegmentDuration: 2, TotalDuration: 120, FastStart: true,
					StartupRampMode: StartupRampQuarterSecond, StartupRampSlot: 0, StartSegmentNumber: 0,
				},
				manifest: "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:0.250250,\nseg_00000.m4s\n",
				files:    map[string]int{"init.mp4": 1024, "seg_00000.m4s": 4096},
				elapsed:  215 * time.Millisecond, // <= 0.75 * 250ms + 50ms = 237.5ms
			},
			{
				name: "HDR software tone-map Quality preset 0.5s ramp",
				opts: TranscodeOpts{
					HWAccel: transcodeHWNone, TargetCodecVideo: "h264", TranscodePreset: TranscodePresetQuality,
					ToneMapMode: tonemap.ModeSoftware, ToneMapSourceKind: tonemap.SourcePQ,
					SegmentDuration: 2, TotalDuration: 120, FastStart: true,
					StartupRampMode: StartupRampHalfSecond, StartupRampSlot: 0, StartSegmentNumber: 0,
				},
				manifest: "#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:0.500000,\nseg_00000.ts\n",
				files:    map[string]int{"seg_00000.ts": 4096},
				elapsed:  250 * time.Millisecond,
			},
			{
				name: "mid-file resume slot 12 on remote node",
				opts: TranscodeOpts{
					HWAccel: transcodeHWNone, TargetCodecVideo: "h264",
					SegmentDuration: 2, TotalDuration: 120, FastStart: true,
					StartupRampMode: StartupRampHalfSecond, StartupRampSlot: 12, StartSegmentNumber: 12,
					SeekSeconds: 24,
				},
				manifest: "#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:12\n#EXTINF:0.500000,\nseg_00012.ts\n",
				files:    map[string]int{"seg_00012.ts": 4096},
				elapsed:  150 * time.Millisecond,
			},
			{
				name: "non-ramped 2.0s fast CPU start",
				opts: TranscodeOpts{
					HWAccel: transcodeHWNone, TargetCodecVideo: "h264",
					SegmentDuration: 2, TotalDuration: 120, FastStart: true,
				},
				manifest: "#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:2.000000,\nseg_00000.ts\n",
				files:    map[string]int{"seg_00000.ts": 16384},
				elapsed:  900 * time.Millisecond, // <= 0.75 * 2000ms = 1500ms
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				for name, size := range tc.files {
					writeFile(t, dir, name, size)
				}
				s := &TranscodeSession{
					outputDir:           dir,
					opts:                tc.opts,
					running:             true,
					generationStartedAt: time.Now().Add(-tc.elapsed),
				}
				if !s.fastSoftwareSegment([]byte(tc.manifest), 4) {
					t.Fatalf("expected fastSoftwareSegment to admit %s", tc.name)
				}
				if !s.servedEarly {
					t.Fatalf("expected servedEarly=true after admitting %s", tc.name)
				}
				// Sticky once admitted even if wall clock advances past the window.
				s.generationStartedAt = time.Now().Add(-10 * time.Second)
				if !s.fastSoftwareSegment([]byte(tc.manifest), 4) {
					t.Fatalf("expected sticky admission once servedEarly=true for %s", tc.name)
				}
			})
		}
	})

	t.Run("rejects slow encode (>0.75x duration + 50ms) and tiny/invalid stubs", func(t *testing.T) {
		opts := TranscodeOpts{
			HWAccel: transcodeHWNone, TargetCodecVideo: "h264",
			SegmentDuration: 2, TotalDuration: 120, FastStart: true,
			StartupRampMode: StartupRampHalfSecond, StartupRampSlot: 0, StartSegmentNumber: 0,
		}
		manifest := []byte("#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:0.500000,\nseg_00000.ts\n")

		// Slower than threshold (460ms > 0.75*500ms + 50ms = 425ms): falls back to 2 segments.
		slowDir := t.TempDir()
		writeFile(t, slowDir, "seg_00000.ts", 8192)
		slow := &TranscodeSession{
			outputDir:           slowDir,
			opts:                opts,
			running:             true,
			generationStartedAt: time.Now().Add(-460 * time.Millisecond),
		}
		if slow.fastSoftwareSegment(manifest, 4) {
			t.Fatal("slow opening segment should wait for 2 segments")
		}

		// Tiny stub below byte floor (512 bytes < 2048 floor for 0.5s).
		tinyDir := t.TempDir()
		writeFile(t, tinyDir, "seg_00000.ts", 512)
		tiny := &TranscodeSession{
			outputDir:           tinyDir,
			opts:                opts,
			running:             true,
			generationStartedAt: time.Now().Add(-50 * time.Millisecond),
		}
		if tiny.fastSoftwareSegment(manifest, 4) {
			t.Fatal("tiny stub segment should be rejected")
		}

		// Missing fMP4 init segment.
		hevcOpts := opts
		hevcOpts.TargetCodecVideo = "hevc"
		hevcDir := t.TempDir()
		writeFile(t, hevcDir, "seg_00000.m4s", 8192)
		hevcManifest := []byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:0.500000,\nseg_00000.m4s\n")
		hevcSession := &TranscodeSession{
			outputDir:           hevcDir,
			opts:                hevcOpts,
			running:             true,
			generationStartedAt: time.Now().Add(-50 * time.Millisecond),
		}
		if hevcSession.fastSoftwareSegment(hevcManifest, 4) {
			t.Fatal("fMP4 segment without init.mp4 should not pass")
		}

		// Gap manifest, wrong first segment, reconstructed session.
		gapManifest := append([]byte("#EXT-X-GAP\n"), manifest...)
		fastDir := t.TempDir()
		writeFile(t, fastDir, "seg_00000.ts", 8192)
		s := &TranscodeSession{outputDir: fastDir, opts: opts, running: true, generationStartedAt: time.Now().Add(-50 * time.Millisecond)}
		if s.fastSoftwareSegment(gapManifest, 4) {
			t.Fatal("gap manifest should not pass")
		}
		wrongStart := []byte("#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:3\n#EXTINF:0.500000,\nseg_00003.ts\n")
		writeFile(t, fastDir, "seg_00003.ts", 8192)
		if s.fastSoftwareSegment(wrongStart, 4) {
			t.Fatal("mismatched StartSegmentNumber should not pass")
		}
		s.opts.Reconstructed = true
		if s.fastSoftwareSegment(manifest, 4) {
			t.Fatal("reconstructed session should not use fastSoftwareSegment")
		}
	})
}

func TestStartupSegmentRequirement(t *testing.T) {
	cases := []struct {
		name string
		opts TranscodeOpts
		want int
	}{
		{"copy video", TranscodeOpts{TargetCodecVideo: "copy"}, 1},
		{"hardware fresh", TranscodeOpts{HWAccel: transcodeHWQSV, TargetCodecVideo: "h264", FastStart: true}, 1},
		{"hardware reconstruct", TranscodeOpts{HWAccel: transcodeHWQSV, TargetCodecVideo: "h264", FastStart: false, Reconstructed: true}, 1},
		{"NVENC reconstruct", TranscodeOpts{HWAccel: transcodeHWNVENC, TargetCodecVideo: "hevc", FastStart: false, Reconstructed: true}, 1},
		{"software fresh", TranscodeOpts{HWAccel: transcodeHWNone, TargetCodecVideo: "h264", FastStart: true}, 2},
		{"software reconstruct", TranscodeOpts{HWAccel: transcodeHWNone, TargetCodecVideo: "h264", FastStart: false, Reconstructed: true}, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := startupSegmentRequirement(tc.opts); got != tc.want {
				t.Fatalf("startupSegmentRequirement(%s) = %d, want %d", tc.name, got, tc.want)
			}
		})
	}
}
