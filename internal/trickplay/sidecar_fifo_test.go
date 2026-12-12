//go:build unix

package trickplay

import (
	"errors"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// TestSidecarFIFODoesNotBlock checks that a FIFO named like a .trickplay
// folder, with no writer, blocks neither a scan's fingerprint nor an import.
func TestSidecarFIFODoesNotBlock(t *testing.T) {
	f := newSidecarFixture(t)
	if err := syscall.Mkfifo(filepath.Join(f.dir, "Movie.trickplay"), 0o644); err != nil {
		t.Skip("no FIFOs here:", err)
	}
	done := make(chan error, 1)
	go func() {
		sidecarFingerprint(f.dir, []string{"Movie.trickplay"})
		_, _, err := f.importFolder(t, 600)
		done <- err
	}()
	select {
	case err := <-done:
		var invalid *sidecarInvalidError
		if !errors.As(err, &invalid) {
			t.Fatalf("err = %v, want invalid", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a FIFO named like a sidecar blocked")
	}
}
