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

func TestDVRPUProbeUsesBoundedFramesAndTightProbeForNonTS(t *testing.T) {
	dir := t.TempDir()
	argLog := filepath.Join(dir, "args.log")
	bin := filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + argLog + "\nexit 0\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake ffmpeg: %v", err)
	}
	mkv := filepath.Join(dir, "film.mkv")
	ts := filepath.Join(dir, "broadcast.ts")
	for _, p := range []string{mkv, ts} {
		if err := os.WriteFile(p, []byte("stub"), 0o600); err != nil {
			t.Fatalf("write fixture %s: %v", p, err)
		}
	}

	probe := NewDVRPUProbe()
	if !probe.CanStrip(context.Background(), bin, mkv) {
		t.Fatal("mkv probe unexpectedly returned false")
	}
	if !probe.CanStrip(context.Background(), bin, ts) {
		t.Fatal("ts probe unexpectedly returned false")
	}
	raw, err := os.ReadFile(argLog)
	if err != nil {
		t.Fatalf("read arg log: %v", err)
	}
	lines := splitNonEmptyLines(string(raw))
	if len(lines) != 2 {
		t.Fatalf("recorded %d probe calls, want 2:\n%s", len(lines), raw)
	}
	mkvArgs, tsArgs := lines[0], lines[1]
	if !containsSubstring(mkvArgs, "-frames:v 16") || containsSubstring(mkvArgs, " -t ") {
		t.Fatalf("mkv probe args = %q, want -frames:v 16 without -t", mkvArgs)
	}
	if !containsSubstring(mkvArgs, "-analyzeduration 500000 -probesize 500000") {
		t.Fatalf("mkv probe args = %q, want tight 500000 probe budget", mkvArgs)
	}
	if !containsSubstring(tsArgs, "-frames:v 16") || containsSubstring(tsArgs, "-analyzeduration 500000") {
		t.Fatalf("ts probe args = %q, want -frames:v 16 without tight probe cap", tsArgs)
	}
}

func splitNonEmptyLines(s string) []string {
	var out []string
	start := 0
	for i := 0; i <= len(s); i++ {
		if i == len(s) || s[i] == '\n' {
			if i > start {
				out = append(out, s[start:i])
			}
			start = i + 1
		}
	}
	return out
}

func containsSubstring(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
