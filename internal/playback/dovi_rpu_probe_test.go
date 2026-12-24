package playback

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func writeProbeFile(t *testing.T, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "film.mkv")
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("write probe fixture: %v", err)
	}
	return path
}

// Anything that stops the probe from reaching a conclusion — a cancelled
// request, a cold mount that outruns the timeout, an ffmpeg that will not
// start — must leave the strip on and leave the cache empty. Caching it would
// disable the strip for that file for every later viewer, which is the
// opposite of the nil-probe rule above.
func TestInconclusiveProbeIsNeitherFatalNorCached(t *testing.T) {
	path := writeProbeFile(t, "not really a movie")
	probe := NewDVRPUProbe()

	// A binary that does not exist fails to start: no verdict on the file.
	if !probe.CanStrip(context.Background(), filepath.Join(t.TempDir(), "no-such-ffmpeg"), path) {
		t.Fatal("an ffmpeg that could not run suppressed the strip")
	}
	probe.mu.Lock()
	cached := len(probe.results)
	probe.mu.Unlock()
	if cached != 0 {
		t.Fatalf("an inconclusive probe was cached: %d entries", cached)
	}
}
