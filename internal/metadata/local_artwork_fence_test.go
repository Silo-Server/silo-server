package metadata

import (
	"context"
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
