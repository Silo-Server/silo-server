package playback

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/nodesource/nodesourcetest"
)

func buildPrepareFileArgs(opts TranscodeOpts, outputPath string) []string {
	args, _ := buildPrepareFileArgsContext(context.Background(), opts, outputPath)
	return args
}

// prepareGPUCountSink records the NVENC workload count at each progress
// reading, which arrives while FFmpeg is still running.
type prepareGPUCountSink struct{ counts []int }

func (s *prepareGPUCountSink) PrepareProgress(PrepareProgress) {
	s.counts = append(s.counts, hwDeviceActiveCount(DefaultNVENCDevice))
}

// A download under explicit NVENC whose NVDEC rejects the source decodes on
// the CPU with NVENC, and moves on to software only when that attempt failed
// before writing any output. The software stage holds no GPU reservation.
func TestPrepareFileRetriesRejectedDecodeOnCPU(t *testing.T) {
	for _, tt := range []struct {
		name         string
		mixedWrites  bool
		wantErr      bool
		wantSoftware bool
	}{
		{name: "mixed attempt dies while starting", wantSoftware: true},
		{name: "mixed attempt fails after writing output", mixedWrites: true, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resetDeviceLoad(t)
			dir := t.TempDir()
			logPath := filepath.Join(dir, "invocations.log")
			mixed := "exit 1"
			if tt.mixedWrites {
				mixed = "printf partial > \"$last\"; exit 1"
			}
			script := filepath.Join(dir, "ffmpeg")
			fake := "#!/bin/sh\n" +
				"for last; do :; done\n" +
				"printf '%s\\n' \"$*\" >> " + logPath + "\n" +
				"case \"$*\" in\n" +
				"  *'-hwaccel cuda'*) echo '[hevc @ 0x1] Hardware is lacking required capabilities' >&2; exit 1 ;;\n" +
				"  *h264_nvenc*) " + mixed + " ;;\n" +
				"  *) printf 'progress=continue\\n'; printf x > \"$last\"; exit 0 ;;\n" +
				"esac\n"
			if err := os.WriteFile(script, []byte(fake), 0o755); err != nil {
				t.Fatalf("write fake ffmpeg: %v", err)
			}

			sink := &prepareGPUCountSink{}
			err := PrepareFile(context.Background(), TranscodeOpts{
				InputPath:           "/media/movie.mkv",
				FFmpegPath:          script,
				PrepareProgressSink: sink,
				SourceVideoCodec:    "hevc",
				TargetCodecVideo:    "h264",
				TargetCodecAudio:    "aac",
				TargetResolution:    "720p",
				TargetBitrateKbps:   2000,
				HWAccel:             transcodeHWNVENC,
				AudioTrackIndex:     -1,
			}, filepath.Join(dir, "artifact.mp4"))
			if (err != nil) != tt.wantErr {
				t.Fatalf("PrepareFile() error = %v, want error %v", err, tt.wantErr)
			}
			log, readErr := os.ReadFile(logPath)
			if readErr != nil {
				t.Fatalf("read invocation log: %v", readErr)
			}
			attempts := strings.Split(strings.TrimSpace(string(log)), "\n")
			wantAttempts := 2
			if tt.wantSoftware {
				wantAttempts = 3
			}
			if len(attempts) != wantAttempts || !strings.Contains(attempts[1], "h264_nvenc") || strings.Contains(attempts[1], "-hwaccel cuda") {
				t.Fatalf("attempts = %q, want CUDA decode, then CPU decode with NVENC", attempts)
			}
			if tt.wantSoftware && !strings.Contains(attempts[2], "libx264") {
				t.Fatalf("third attempt = %q, want libx264", attempts[2])
			}
			if tt.wantSoftware && (len(sink.counts) != 1 || sink.counts[0] != 0) {
				t.Fatalf("NVENC workloads during the software encode = %v, want [0]", sink.counts)
			}
		})
	}
}

// FFmpeg that can't finish reading its source still finalizes what it has and
// exits 0. That file must not become the artifact. A source FFmpeg can read
// but not parse to its end still prepares as far as it goes.
func TestPrepareFileStopsWhenTheSourceCannotBeRead(t *testing.T) {
	const demuxError = "[in#0/mov @ 0x1] Error during demuxing: "
	const invalidData = demuxError + "Invalid data found when processing input"
	for _, tt := range []struct {
		name         string
		stderr       string
		relayed      bool
		wantPrepared bool
	}{
		{name: "read error", stderr: demuxError + "Input/output error"},
		{name: "damaged data", stderr: invalidData, wantPrepared: true},
		{name: "content FFmpeg can't parse", stderr: demuxError + "Cannot allocate memory", wantPrepared: true},
		// The source is six bytes long.
		{name: "failed seek inside the source", stderr: "[mov @ 0x2] stream 0, offset 0x4: partial file\n" + invalidData, relayed: true},
		{name: "seek past the end of the source", stderr: "[mov @ 0x2] stream 0, offset 0x40: partial file\n" + invalidData, relayed: true, wantPrepared: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			input := filepath.Join(dir, "movie.mp4")
			stderrPath := filepath.Join(dir, "stderr.txt")
			logPath := filepath.Join(dir, "encodes.log")
			script := filepath.Join(dir, "ffmpeg")
			// Capability probes write no .part file and aren't counted.
			fake := "#!/bin/sh\n" +
				"for last; do :; done\n" +
				"case \"$last\" in\n" +
				"  *.part) printf x > \"$last\"; echo encode >> '" + logPath + "'; cat '" + stderrPath + "' >&2; exit 0 ;;\n" +
				"esac\n"
			for path, content := range map[string]string{input: "source", stderrPath: tt.stderr + "\n", script: fake} {
				if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if tt.relayed {
				input = nodesourcetest.NewCore(t, input).Open(t).Input()
			}

			output := filepath.Join(dir, "artifact.mp4")
			err := PrepareFile(t.Context(), TranscodeOpts{
				InputPath:        input,
				FFmpegPath:       script,
				SourceVideoCodec: "hevc",
				TargetCodecVideo: "h264",
				TargetCodecAudio: "aac",
				HWAccel:          transcodeHWVideoToolbox,
				AudioTrackIndex:  -1,
			}, output)
			_, statErr := os.Stat(output)
			if (err == nil) != tt.wantPrepared || (statErr == nil) != tt.wantPrepared {
				t.Fatalf("PrepareFile() error = %v, artifact stat error = %v, want prepared %v", err, statErr, tt.wantPrepared)
			}
			encodes, readErr := os.ReadFile(logPath)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if got := strings.Count(string(encodes), "encode"); got != 1 {
				t.Fatalf("encodes = %d, want 1", got)
			}
		})
	}
}
