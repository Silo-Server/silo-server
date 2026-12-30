package blobstore

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
)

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

// The image cache publishes an image it finds already stored without writing
// it. During a storage move that check must wait like a write, or an upload
// saved after the move's final read names files the new storage lacks.
func TestFencedMatchesWaitsForTheFence(t *testing.T) {
	base, err := NewFilesystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		store := WithMutationFence(base)
		const key = "local/movies/1/1a2b3c4d/poster/original.r1.webp"
		if err := store.Put(t.Context(), key, []byte("image")); err != nil {
			t.Fatal(err)
		}
		resume, err := PauseMutations(t.Context(), store)
		if err != nil {
			t.Fatal(err)
		}
		matcher := store.(interface {
			Matches(context.Context, string, []byte) (bool, error)
		})
		var matched bool
		done := make(chan error, 1)
		go func() {
			var err error
			matched, err = matcher.Matches(t.Context(), key, []byte("image"))
			done <- err
		}()
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("Matches passed the fence: %v, %v", matched, err)
		default:
		}
		resume()
		if err := <-done; err != nil || !matched {
			t.Fatalf("Matches after the fence = %v, %v; want true, nil", matched, err)
		}
	})
}
