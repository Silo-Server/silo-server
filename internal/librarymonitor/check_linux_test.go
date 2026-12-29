//go:build linux

package librarymonitor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Setup tells an admin that monitoring works on this result alone, so it must
// follow a real change and nothing else.
func TestCheckFolderSeesOnlyARealChange(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "old.mkv"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	quiet, err := CheckFolder(t.Context(), dir, 50*time.Millisecond)
	if err != nil || quiet.State != StateMonitoring || quiet.Changed {
		t.Fatalf("untouched folder = %+v, %v; want monitoring without a change", quiet, err)
	}

	type outcome struct {
		check FolderCheck
		err   error
	}
	done := make(chan outcome, 1)
	go func() {
		check, err := CheckFolder(t.Context(), dir, 20*time.Second)
		done <- outcome{check, err}
	}()
	// The watch may not be in place yet, so keep changing the folder until
	// the check reports one.
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for i := 0; ; i++ {
		select {
		case got := <-done:
			if got.err != nil || !got.check.Changed {
				t.Fatalf("changed folder = %+v, %v; want a change", got.check, got.err)
			}
			return
		case <-tick.C:
			name := filepath.Join(dir, "new")
			if i%2 == 0 {
				_ = os.Mkdir(name, 0o755)
			} else {
				_ = os.Remove(name)
			}
		}
	}
}

func TestCheckFolderEnds(t *testing.T) {
	missing, err := CheckFolder(t.Context(), filepath.Join(t.TempDir(), "gone"), time.Minute)
	if err != nil || missing.State != StateRootUnavailable {
		t.Fatalf("missing folder = %+v, %v; want root_unavailable at once", missing, err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := CheckFolder(ctx, t.TempDir(), time.Minute)
		done <- err
	}()
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled check error = %v", err)
	}
	// Every slot is free again.
	for range maxFolderChecks {
		folderChecks <- struct{}{}
	}
	if _, err := CheckFolder(t.Context(), t.TempDir(), 0); !errors.Is(err, ErrFolderCheckBusy) {
		t.Fatalf("check over the limit = %v, want busy", err)
	}
	for range maxFolderChecks {
		<-folderChecks
	}
}
