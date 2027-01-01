package ingest

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// encodedStream is a few seconds of open-GOP H.264 with AAC-LC stereo at
// 48 kHz, as an encoder writes it, with extra muxer arguments.
func encodedStream(t *testing.T, muxer ...string) []byte {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	out := filepath.Join(t.TempDir(), "in.ts")
	args := []string{"-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=1280x720:rate=30000/1001:duration=3",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=3",
		"-c:v", "libx264", "-preset", "veryfast", "-bf", "3", "-pix_fmt", "yuv420p",
		"-x264-params", "keyint=60:min-keyint=60:scenecut=0:open-gop=1",
		"-c:a", "aac", "-b:a", "128k", "-ac", "2"}
	args = append(append(append(args, muxer...), "-f", "mpegts"), out)
	if msg, err := exec.CommandContext(t.Context(), ffmpeg, args...).CombinedOutput(); err != nil {
		t.Fatalf("making the stream: %v\n%s", err, msg)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// An open-GOP stream's AAC-LC stereo is read like any other's: its rate,
// channels and profile are known to the first plan, so the plan made again
// when the copy finds the open groups has them too.
func TestProbeReadsTheAudioOfAnOpenGOPStream(t *testing.T) {
	p, err := probeStream(t.Context(), bytes.NewReader(encodedStream(t)), nil)
	if err != nil {
		t.Fatal(err)
	}
	if in := p.info; in.AudioCodec != "aac" || in.AudioSampleRate != 48000 || in.AudioChannels != 2 ||
		in.AudioCoreProfile != livetv.AudioProfileLC {
		t.Errorf("audio read as %s %d Hz, %d channels, core %q; want aac 48000 Hz, 2 channels, core lc",
			in.AudioCodec, in.AudioSampleRate, in.AudioChannels, in.AudioCoreProfile)
	}
}

// AAC in the multiplexed framing (stream type 0x11) is named as FFmpeg names
// it, and its configuration says its rate, channels and core; as for ADTS,
// AAC-LC is reported as its core, since HE-AAC can signal itself inside the
// coded audio.
func TestProbeReadsTheLATMConfiguration(t *testing.T) {
	p, err := probeStream(t.Context(), bytes.NewReader(encodedStream(t, "-mpegts_flags", "latm")), nil)
	if err != nil {
		t.Fatal(err)
	}
	if in := p.info; in.AudioCodec != codecAACLATM || in.AudioSampleRate != 48000 || in.AudioChannels != 2 ||
		in.AudioCoreProfile != livetv.AudioProfileLC || in.AudioProfile != "" {
		t.Errorf("audio read as %s %d Hz, %d channels, core %q, profile %q; want aac_latm 48000 Hz, 2 channels, core lc",
			in.AudioCodec, in.AudioSampleRate, in.AudioChannels, in.AudioCoreProfile, in.AudioProfile)
	}
}
