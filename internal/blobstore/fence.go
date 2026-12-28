package blobstore

import (
	"context"
	"io"
	"slices"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"
)

const mutationFenceWeight int64 = 1 << 30

// MutationFencer waits for active mutations and prevents new ones until the
// returned release function is called. Reads remain available during a move,
// except Matches, which lets a caller skip a write.
type MutationFencer interface {
	BeginMutationFence(context.Context) (func(), error)
}

type fencedStore struct {
	Store
	mutations *semaphore.Weighted
}

func (s *fencedStore) unwrapStore() Store { return s.Store }

func (s *fencedStore) Put(ctx context.Context, key string, data []byte) error {
	if err := s.mutations.Acquire(ctx, 1); err != nil {
		return err
	}
	defer s.mutations.Release(1)
	return s.Store.Put(ctx, key, data)
}

// PutChecked waits for the fence, runs check once, then writes through the
// wrapped store's Put. The check runs after the wait, so a fence held across a
// lock's death cannot let a stale write through.
func (s *fencedStore) PutChecked(ctx context.Context, key string, data []byte, check func(context.Context) error) error {
	if err := s.mutations.Acquire(ctx, 1); err != nil {
		return err
	}
	defer s.mutations.Release(1)
	if err := check(ctx); err != nil {
		return err
	}
	return s.Store.Put(ctx, key, data)
}

func (s *fencedStore) PutStream(ctx context.Context, key string, r io.Reader, contentType string) error {
	if err := s.mutations.Acquire(ctx, 1); err != nil {
		return err
	}
	defer s.mutations.Release(1)
	return s.Store.PutStream(ctx, key, r, contentType)
}

// PutStreamParts is PutStream at partSize for a store that takes a part
// size (S3), and PutStream for one that does not, under the same fence.
func (s *fencedStore) PutStreamParts(ctx context.Context, key string, r io.Reader, contentType string, partSize int64, concurrency int) error {
	if err := s.mutations.Acquire(ctx, 1); err != nil {
		return err
	}
	defer s.mutations.Release(1)
	if sized, ok := s.Store.(interface {
		PutStreamParts(ctx context.Context, key string, r io.Reader, contentType string, partSize int64, concurrency int) error
	}); ok {
		return sized.PutStreamParts(ctx, key, r, contentType, partSize, concurrency)
	}
	return s.Store.PutStream(ctx, key, r, contentType)
}

func (s *fencedStore) Delete(ctx context.Context, keys []string) (int, error) {
	if err := s.mutations.Acquire(ctx, 1); err != nil {
		return 0, err
	}
	defer s.mutations.Release(1)
	return s.Store.Delete(ctx, keys)
}

// DeleteChecked waits for the fence, runs check once, then deletes keys
// through the wrapped store's Delete (the local chain, which has no wait of
// its own). The check runs after the wait, so a fence held across a lock's
// death cannot let a stale delete through.
func (s *fencedStore) DeleteChecked(ctx context.Context, keys []string, check func(context.Context) error) (int, error) {
	if err := s.mutations.Acquire(ctx, 1); err != nil {
		return 0, err
	}
	defer s.mutations.Release(1)
	if err := check(ctx); err != nil {
		return 0, err
	}
	return s.Store.Delete(ctx, keys)
}

func (s *fencedStore) DeletePrefix(ctx context.Context, prefix string) (int, error) {
	if err := s.mutations.Acquire(ctx, 1); err != nil {
		return 0, err
	}
	defer s.mutations.Release(1)
	return s.Store.DeletePrefix(ctx, prefix)
}

// Matches waits for the fence like the write it stands in for: a caller that
// finds the object stored publishes it without writing, and during a move that
// object may not be among the ones copied. Forwarding it keeps the image
// cache's immutable-object reuse check working on a fenced store.
func (s *fencedStore) Matches(ctx context.Context, key string, data []byte) (bool, error) {
	if err := s.mutations.Acquire(ctx, 1); err != nil {
		return false, err
	}
	defer s.mutations.Release(1)
	if matcher, ok := s.Store.(interface {
		Matches(context.Context, string, []byte) (bool, error)
	}); ok {
		return matcher.Matches(ctx, key, data)
	}
	return false, nil
}

func (s *fencedStore) BeginMutationFence(ctx context.Context) (func(), error) {
	if err := s.mutations.Acquire(ctx, mutationFenceWeight); err != nil {
		return nil, err
	}
	var once sync.Once
	return func() { once.Do(func() { s.mutations.Release(mutationFenceWeight) }) }, nil
}

// PauseMutations fences each distinct store once and returns the function that
// resumes their writes. A store shared by two roles, such as a local root, has
// one fence, and a second acquire would never return. If ctx ends first, the
// fences already taken are released.
func PauseMutations(ctx context.Context, stores ...Store) (func(), error) {
	var releases []func()
	resume := func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}
	seen := make([]Store, 0, len(stores))
	for _, store := range stores {
		fencer, ok := store.(MutationFencer)
		if !ok || slices.Contains(seen, store) {
			continue
		}
		seen = append(seen, store)
		release, err := fencer.BeginMutationFence(ctx)
		if err != nil {
			resume()
			return nil, err
		}
		releases = append(releases, release)
	}
	return resume, nil
}

type fencedDirectStore struct {
	*fencedStore
	direct DirectURLer
}

func (s *fencedDirectStore) DirectURL(ctx context.Context, key string, ttl, window time.Duration) (string, time.Time, error) {
	return s.direct.DirectURL(ctx, key, ttl, window)
}

func (s *fencedDirectStore) ServerURL(ctx context.Context, key string, ttl time.Duration) (string, error) {
	return s.direct.ServerURL(ctx, key, ttl)
}

// WithMutationFence wraps a store once and preserves optional direct delivery.
func WithMutationFence(store Store) Store {
	if store == nil {
		return nil
	}
	if _, ok := store.(MutationFencer); ok {
		return store
	}
	base := &fencedStore{Store: store, mutations: semaphore.NewWeighted(mutationFenceWeight)}
	if direct, ok := store.(DirectURLer); ok {
		return &fencedDirectStore{fencedStore: base, direct: direct}
	}
	return base
}
