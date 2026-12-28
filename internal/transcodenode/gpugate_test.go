package transcodenode

import "testing"

// The bug this gate exists for: a node idle at a point-in-time check accepts a
// transcode milliseconds later, and the re-probe's smoke encode — minutes long
// — then races a live encoder session and publishes working hardware as failed.
// Admitted work has to keep the re-probe out even before it is visible as an
// active job.
func TestGPUGateRefusesReprobeWhileWorkIsAdmitted(t *testing.T) {
	var gate gpuGate

	if !gate.beginWork() {
		t.Fatal("beginWork on an idle gate was refused")
	}
	// activeJobs is still 0 here: the counter only moves once ffmpeg is running,
	// which is exactly the window a point-in-time check missed.
	if busy, ok := gate.beginReprobe(otherWork(0)); ok {
		t.Fatal("re-probe admitted while a transcode was starting")
	} else if busy != 1 {
		t.Fatalf("busy = %d, want the admitted work counted", busy)
	}

	gate.endWork()
	if _, ok := gate.beginReprobe(otherWork(0)); !ok {
		t.Fatal("re-probe refused after the work finished")
	}
}

// A re-probe holds the encoder for the whole rebuild, so work arriving mid-probe
// is refused rather than queued: a viewer pressing play must not wait minutes
// for a probe, and the API retries elsewhere.
func TestGPUGateRefusesWorkWhileReprobing(t *testing.T) {
	var gate gpuGate

	if _, ok := gate.beginReprobe(otherWork(0)); !ok {
		t.Fatal("re-probe refused on an idle gate")
	}
	if gate.beginWork() {
		t.Fatal("GPU work admitted while a re-probe held the encoder")
	}
	if _, ok := gate.beginReprobe(otherWork(0)); ok {
		t.Fatal("a second concurrent re-probe was admitted")
	}

	gate.endReprobe()
	if !gate.beginWork() {
		t.Fatal("GPU work refused after the re-probe released the encoder")
	}
	gate.endWork()
}

// otherWork builds the callback beginReprobe reads under its own lock, for
// tests that want a fixed count.
func otherWork(count int) func() int { return func() int { return count } }
