package playback

import (
	"context"
	"errors"
	"testing"
	"time"
)

// The walk's budget can also run out *inside* a probe rather than between two of
// them. Checking the context only at the top of the loop misses that entirely on
// the last candidate of the last backend: the probe returns a context error, the
// loop ends normally, and the report goes out claiming a verified regression —
// a new hash, a recorded drift note, and a node routed to software, for a GPU
// that is fine and merely slow to answer.
func TestDetectHWAccelReportsADeadlineInsideTheFinalProbe(t *testing.T) {
	env := setupHWAccelTest(t)
	// An AMD card so VAAPI is the only backend with candidates: with QSV also in
	// play, the walk's between-backends check would mask the gap.
	env.addRenderDevice(t, "renderD128", "0x1002")
	probe := successfulVAAPIProbe()
	probe.hang = true
	ffmpeg := writeFakeFFmpeg(t, probe)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	t.Cleanup(cancel)

	info, err := DetectHWAccelWithFFmpegContextResult(ctx, hwAccelAuto, ffmpeg.path, "")
	if !errors.Is(err, ErrHardwareDetectionIncomplete) {
		t.Fatalf("error = %v, want ErrHardwareDetectionIncomplete for a deadline inside the probe", err)
	}
	for _, backend := range info.DetectedBackends {
		if backend.Backend == transcodeHWVAAPI && backend.Verified {
			t.Fatalf("vaapi = %+v, want no verification claimed", backend)
		}
	}
}
