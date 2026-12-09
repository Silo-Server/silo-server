package blobstore

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

// Every store an operational caller can hold takes a checked put: the fenced
// local chain, its direct-delivery form, and the private S3 bucket.
var (
	_ CheckedPutter = (*fencedStore)(nil)
	_ CheckedPutter = (*fencedDirectStore)(nil)
	_ CheckedPutter = (*S3)(nil)
)

// A checked put queued at a held fence runs its check after the fence opens,
// so a lock that died during the wait writes nothing. The store is the one
// Open builds for a local install: the fence over the recording wrapper.
func TestOpenOperationalStoreRunsPutChecksAfterTheFence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		settings := &testSettings{values: map[string]string{}}
		stores, _, err := Open(t.Context(), Options{Backend: BackendLocal, LocalPath: t.TempDir(), Settings: settings})
		if err != nil {
			t.Fatal(err)
		}
		store := stores.Operational
		const key = "profile-avatars/1/p/original.webp"
		errLost := errors.New("lock lost")
		var lost atomic.Bool
		check := func(context.Context) error {
			if lost.Load() {
				return errLost
			}
			return nil
		}

		resume, err := PauseMutations(t.Context(), store)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- PutChecked(t.Context(), store, key, []byte("image"), check) }()
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("PutChecked passed the fence: %v", err)
		default:
		}
		lost.Store(true)
		resume()
		if err := <-done; !errors.Is(err, errLost) {
			t.Fatalf("PutChecked() after the lock died = %v, want the check's error", err)
		}
		if _, err := store.Stat(t.Context(), key); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Stat() after a refused put = %v, want ErrNotFound", err)
		}
		if settings.values[IdentitySettingKey] != "" {
			t.Fatalf("a refused put recorded the storage identity: %#v", settings.values)
		}

		lost.Store(false)
		if err := PutChecked(t.Context(), store, key, []byte("image"), check); err != nil {
			t.Fatalf("PutChecked() with a passing check = %v", err)
		}
		if _, err := store.Stat(t.Context(), key); err != nil {
			t.Fatalf("Stat() after a checked put = %v", err)
		}
		if settings.values[IdentitySettingKey] != stores.Assets.Identity() {
			t.Fatalf("a checked put did not record the storage identity: %#v", settings.values)
		}
	})
}

// A store without a checked put is refused, so the guard fails closed.
func TestPutCheckedRefusesAStoreWithoutIt(t *testing.T) {
	base, err := NewFilesystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const key = "profile-avatars/1/p/original.webp"
	err = PutChecked(t.Context(), base, key, []byte("image"), func(context.Context) error { return nil })
	if !errors.Is(err, ErrCheckedPutUnsupported) {
		t.Fatalf("PutChecked() = %v, want ErrCheckedPutUnsupported", err)
	}
	if _, err := base.Stat(t.Context(), key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a refused put wrote the key: %v", err)
	}
}
