package downloadstorage

import (
	"context"
	"errors"
	"testing"
	"time"
)

// A read parked on a hung mount times out, and until it returns no second
// read starts.
func TestDirGuardBoundsAndSerializesReads(t *testing.T) {
	release := make(chan struct{})
	in := &DirGuard{read: func(dir, _ string, now time.Time) Listing {
		<-release
		return Listing{Usage: Usage{Dir: dir, MeasuredAt: now}}
	}}
	if _, err := in.Inspect(context.Background(), "/hung", "", 10*time.Millisecond); !errors.Is(err, ErrDirTimeout) {
		t.Fatalf("hung read = %v, want ErrDirTimeout", err)
	}
	if _, err := in.Inspect(context.Background(), "/hung", "", time.Second); !errors.Is(err, ErrDirBusy) {
		t.Fatalf("second read while the first is parked = %v, want ErrDirBusy", err)
	}
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for {
		listing, err := in.Inspect(context.Background(), "/back", "", time.Second)
		if err == nil {
			if listing.Usage.Dir != "/back" {
				t.Fatalf("listing = %+v", listing)
			}
			return
		}
		if !errors.Is(err, ErrDirBusy) || time.Now().After(deadline) {
			t.Fatalf("read after the mount answered = %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
