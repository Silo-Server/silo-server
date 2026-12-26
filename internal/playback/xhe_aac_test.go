package playback

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// FFmpeg exits 0 whether it lacks a decoder for part of the track or met some
// damaged packets, so the probe has to tell them apart by what it printed.
func TestAudioTrackDecodesReadsFFmpegsErrors(t *testing.T) {
	const prefix = "[aist#0:0/aac @ 0x1] [dec:aac @ 0x2] Error submitting packet to decoder: "
	for _, test := range []struct {
		name, stderr string
		want         bool
	}{
		{name: "missing decoder", stderr: prefix + "Not yet implemented in FFmpeg, patches welcome", want: false},
		{name: "damaged packets", stderr: prefix + "Invalid data found when processing input", want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ffmpeg := filepath.Join(t.TempDir(), "ffmpeg")
			script := "#!/bin/sh\necho '" + test.stderr + "' >&2\n"
			if err := os.WriteFile(ffmpeg, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			if got := AudioTrackDecodes(context.Background(), ffmpeg, writeProbeFile(t, "audio"), 0, 3600); got != test.want {
				t.Fatalf("decodes = %v, want %v", got, test.want)
			}
		})
	}
}
