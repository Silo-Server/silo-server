package metadata

import (
	"context"
	"errors"
	"testing"
)

// childStore answers the calls the plan makes before it reads anything else:
// the libraries of the series' children, and the series' lock.
type childStore struct {
	localSidecarStore
	stateErr, lockErr error
	locked            bool
	released          int
}

func (s *childStore) ChildArtworkState(context.Context, string) (map[childArtworkKey][]int, error) {
	return map[childArtworkKey][]int{{targetType: RefreshTargetSeason, contentID: "season-1"}: {1, 2}}, s.stateErr
}

func (s *childStore) LockItem(context.Context, string) (func(), bool, error) {
	return func() { s.released++ }, s.locked, s.lockErr
}

// A plan that cannot read the children's libraries or take the series' lock
// fails busy, so the write's caller retries and its fingerprints stay; it never
// returns a raw storage error that a caller would treat as a permanent failure.
func TestChildArtworkPlanStorageFailuresAreBusy(t *testing.T) {
	boom := errors.New("connection reset")
	cases := map[string]*childStore{
		"reading the children's libraries": {stateErr: boom},
		"taking the lock":                  {lockErr: boom},
		"the lock held elsewhere":          {},
	}
	for name, store := range cases {
		t.Run(name, func(t *testing.T) {
			service := &MetadataService{localSidecars: store, imageCacheJobs: &recordingImageCacheJobEnqueuer{}}
			service.autoCacheImages.Store(true)
			ctx := withChildArtworkViews(context.Background(), 1)
			plan, err := service.beginChildArtwork(ctx, "series-1", true)
			if !errors.Is(err, errLocalSidecarBusy) || plan != nil {
				t.Fatalf("beginChildArtwork = %v, %v; want no plan and errLocalSidecarBusy", plan, err)
			}
		})
	}

	t.Run("a non-canonical write takes no plan", func(t *testing.T) {
		store := &childStore{stateErr: boom}
		service := &MetadataService{localSidecars: store, imageCacheJobs: &recordingImageCacheJobEnqueuer{}}
		service.autoCacheImages.Store(true)
		plan, err := service.beginChildArtwork(withChildArtworkViews(context.Background(), 1), "series-1", false)
		if plan != nil || err != nil {
			t.Fatalf("beginChildArtwork = %v, %v; want neither", plan, err)
		}
	})
}
