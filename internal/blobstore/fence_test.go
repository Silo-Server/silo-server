package blobstore

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
)

func TestMutationFenceBlockedWriteHonorsContext(t *testing.T) {
	base, err := NewFilesystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		store := WithMutationFence(base)
		release, err := store.(MutationFencer).BeginMutationFence(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer release()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- store.Put(ctx, "tmdb/poster.webp", []byte("image")) }()
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("write passed an active fence: %v", err)
		default:
		}
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("blocked write error = %v, want context.Canceled", err)
		}
	})
}

func TestPauseMutationsFencesSharedStoreOnceAndResumes(t *testing.T) {
	base, err := NewFilesystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		store := WithMutationFence(base)
		// A local root is both the assets and the operational store.
		resume, err := PauseMutations(t.Context(), store, store, nil)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- store.Put(context.Background(), "tmdb/poster.webp", []byte("image")) }()
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("write passed paused mutations: %v", err)
		default:
		}
		resume()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

func TestPauseMutationsReleasesTakenFencesWhenCanceled(t *testing.T) {
	first, err := NewFilesystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewFilesystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		assets, operational := WithMutationFence(first), WithMutationFence(second)
		held, err := operational.(MutationFencer).BeginMutationFence(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer held()
		ctx, cancel := context.WithCancel(t.Context())
		paused := make(chan error, 1)
		go func() {
			_, err := PauseMutations(ctx, assets, operational)
			paused <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-paused; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled pause = %v", err)
		}
		// The assets fence taken before the cancel must be released.
		if err := assets.Put(t.Context(), "tmdb/poster.webp", []byte("image")); err != nil {
			t.Fatal(err)
		}
	})
}

// A checked delete runs its check after the fence's wait, not before it, so a
// check that proves the caller still holds its lock is not stale by the time
// the delete starts.
func TestFencedDeleteCheckedRunsCheckAfterTheFence(t *testing.T) {
	base, err := NewFilesystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		store := WithMutationFence(base)
		keys := []string{"profile-avatars/1/p/original.webp", "profile-avatars/1/p/w256.webp"}
		put := func() {
			t.Helper()
			for _, key := range keys {
				if err := store.Put(t.Context(), key, []byte("image")); err != nil {
					t.Fatal(err)
				}
			}
		}
		exists := func(key string) bool {
			t.Helper()
			_, err := store.Stat(t.Context(), key)
			if err != nil && !errors.Is(err, ErrNotFound) {
				t.Fatal(err)
			}
			return err == nil
		}
		put()

		resume, err := PauseMutations(t.Context(), store)
		if err != nil {
			t.Fatal(err)
		}
		type result struct {
			deleted int
			err     error
		}
		checks := 0
		done := make(chan result, 1)
		go func() {
			n, err := DeleteChecked(t.Context(), store, keys, func(context.Context) error {
				checks++
				return nil
			})
			done <- result{n, err}
		}()
		synctest.Wait()
		select {
		case r := <-done:
			t.Fatalf("DeleteChecked passed the fence: %d, %v", r.deleted, r.err)
		default:
		}
		if checks != 0 {
			t.Fatalf("check ran %d times while the fence was held, want 0", checks)
		}
		for _, key := range keys {
			if !exists(key) {
				t.Fatalf("%s was deleted while the fence was held", key)
			}
		}

		resume()
		r := <-done
		if r.err != nil || r.deleted != len(keys) {
			t.Fatalf("DeleteChecked() = %d, %v; want %d, nil", r.deleted, r.err, len(keys))
		}
		if checks != 1 {
			t.Fatalf("check ran %d times after the fence, want 1", checks)
		}
		for _, key := range keys {
			if exists(key) {
				t.Fatalf("%s survived the delete", key)
			}
		}

		// A check that fails deletes nothing and its error comes back as it is.
		put()
		errLost := errors.New("lock lost")
		n, err := DeleteChecked(t.Context(), store, keys, func(context.Context) error { return errLost })
		if !errors.Is(err, errLost) || n != 0 {
			t.Fatalf("DeleteChecked() with a failing check = %d, %v; want 0 and its error", n, err)
		}
		for _, key := range keys {
			if !exists(key) {
				t.Fatalf("%s was deleted after a failed check", key)
			}
		}
	})
}

// A store without a checked delete is refused, so the guard fails closed.
func TestDeleteCheckedRefusesAStoreWithoutIt(t *testing.T) {
	base, err := NewFilesystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := base.Put(t.Context(), "profile-avatars/1/p/original.webp", []byte("image")); err != nil {
		t.Fatal(err)
	}
	n, err := DeleteChecked(t.Context(), base, []string{"profile-avatars/1/p/original.webp"}, func(context.Context) error { return nil })
	if !errors.Is(err, ErrCheckedDeleteUnsupported) || n != 0 {
		t.Fatalf("DeleteChecked() = %d, %v; want 0 and ErrCheckedDeleteUnsupported", n, err)
	}
	if _, err := base.Stat(t.Context(), "profile-avatars/1/p/original.webp"); err != nil {
		t.Fatalf("a refused delete removed the key: %v", err)
	}
}
