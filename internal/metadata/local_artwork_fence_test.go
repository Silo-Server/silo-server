package metadata

import (
	"context"
	"errors"
	"testing"
)

// fenceStore answers the three calls a fence makes. A title it describes is
// held by two libraries, so every entry needs the lock.
type fenceStore struct {
	localSidecarStore
	stateErr, lockErr, tryErr error
	locks, tries              int
}

func (s *fenceStore) ItemArtworkState(context.Context, string) ([]int, bool, error) {
	return []int{1, 2}, false, s.stateErr
}

func (s *fenceStore) LockItem(context.Context, string) (func(), bool, error) {
	s.locks++
	return func() {}, s.lockErr == nil, s.lockErr
}

func (s *fenceStore) TryLockItem(context.Context, string) (func(), bool, error) {
	s.tries++
	return func() {}, s.tryErr == nil, s.tryErr
}

func newTestFence(store *fenceStore) *artworkFence {
	return &artworkFence{s: &MetadataService{localSidecars: store}, eligible: true}
}

// A fence that cannot read or lock a title fails busy, so the write's caller
// retries; it never returns a raw storage error that a caller would treat as a
// permanent failure.
func TestArtworkFenceStorageFailuresAreBusy(t *testing.T) {
	boom := errors.New("connection reset")
	cases := map[string]struct {
		store *fenceStore
		ids   []string
	}{
		"reading the libraries of the title": {&fenceStore{stateErr: boom}, []string{"a"}},
		"the waiting first lock":             {&fenceStore{lockErr: boom}, []string{"a"}},
		"a later trying lock":                {&fenceStore{tryErr: boom}, []string{"a", "b"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fence := newTestFence(tc.store)
			defer fence.close()
			var err error
			for _, id := range tc.ids {
				if err = fence.enter(context.Background(), id); err != nil {
					break
				}
			}
			if !errors.Is(err, errLocalSidecarBusy) {
				t.Fatalf("enter error = %v, want errLocalSidecarBusy", err)
			}
			if !errors.Is(err, boom) {
				t.Fatalf("enter error = %v, want it to keep the cause", err)
			}
		})
	}
}

// A write that moves away from the title its caller holds the fence of fails
// busy: releasing that fence is the caller's, and the new title's cannot be
// taken without it.
func TestArtworkFenceFailsBusyWhenTheCallerHeldTheOldTitle(t *testing.T) {
	store := &fenceStore{}
	fence := newTestFence(store)
	defer fence.close()
	ctx := withHeldArtworkFence(context.Background(), "a")
	if err := fence.enter(ctx, "a"); err != nil {
		t.Fatalf("enter the title the caller holds: %v", err)
	}
	if err := fence.enter(ctx, "b"); !errors.Is(err, errLocalSidecarBusy) {
		t.Fatalf("move away from the caller's fence = %v, want errLocalSidecarBusy", err)
	}
	if store.locks != 0 || store.tries != 0 {
		t.Fatalf("waiting locks = %d, trying locks = %d; want none", store.locks, store.tries)
	}
}

// Only the first enter, before the dedup lock is taken, may wait for a lock.
// A write with no ID yet (a new item) enters once with "", and the move to its
// conflict-rebind target after the dedup lock must still only try.
func TestArtworkFenceWaitsOnlyBeforeTheDedupLock(t *testing.T) {
	cases := map[string]struct {
		ids            []string
		locks, tries   int
		wantFinalTitle string
	}{
		"first call has the ID":     {[]string{"a"}, 1, 0, "a"},
		"first call has no ID":      {[]string{"", "b"}, 0, 1, "b"},
		"a move after the first ID": {[]string{"a", "b"}, 1, 1, "b"},
		"no ID then a repeat of it": {[]string{"", "", "b"}, 0, 1, "b"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			store := &fenceStore{}
			fence := newTestFence(store)
			defer fence.close()
			for _, id := range tc.ids {
				if err := fence.enter(context.Background(), id); err != nil {
					t.Fatalf("enter(%q): %v", id, err)
				}
			}
			if store.locks != tc.locks || store.tries != tc.tries {
				t.Fatalf("waiting locks = %d, trying locks = %d; want %d and %d", store.locks, store.tries, tc.locks, tc.tries)
			}
			if fence.id != tc.wantFinalTitle {
				t.Fatalf("fence covers %q, want %q", fence.id, tc.wantFinalTitle)
			}
		})
	}
}
