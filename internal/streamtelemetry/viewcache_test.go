package streamtelemetry

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// countingStore wraps LocalStore so a test can count how many times the cache
// actually rebuilt the view, and force a build failure.
type countingStore struct {
	mu     sync.Mutex
	inner  *LocalStore
	loads  int
	failed error
	gate   chan struct{} // when set, a load waits for it to close
}

func newCountingStore() *countingStore { return &countingStore{inner: NewLocalStore()} }

func (s *countingStore) Publish(ctx context.Context, snapshot Snapshot) error {
	return s.inner.Publish(ctx, snapshot)
}
func (s *countingStore) Load(ctx context.Context) (Snapshot, error) { return s.inner.Load(ctx) }
func (s *countingStore) Leave(ctx context.Context) error            { return s.inner.Leave(ctx) }
func (s *countingStore) LoadAll(ctx context.Context) (PublisherSet, error) {
	s.mu.Lock()
	s.loads++
	failed, gate := s.failed, s.gate
	s.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return PublisherSet{}, ctx.Err()
		}
	}
	if failed != nil {
		return PublisherSet{}, failed
	}
	return s.inner.LoadAll(ctx)
}
func (s *countingStore) fail(err error) {
	s.mu.Lock()
	s.failed = err
	s.mu.Unlock()
}

func newCacheFixture(t *testing.T, ttl time.Duration) (*ViewCache, *Registry, *countingStore) {
	t.Helper()
	store := newCountingStore()
	registry := NewRegistry(testConfig(), store, nil)
	t.Cleanup(func() { _ = registry.Stop(context.Background()) })
	// Publish one snapshot so the merged view has a publisher to report.
	if err := store.Publish(context.Background(), registry.Snapshot()); err != nil {
		t.Fatal(err)
	}
	return NewViewCache(registry, ttl, nil), registry, store
}

// A failed refresh must keep the last good view rather than going blind: a
// consumer that saw an empty view would read it as "nothing is streaming".
func TestViewCacheKeepsLastGoodViewOnFailure(t *testing.T) {
	cache, _, store := newCacheFixture(t, time.Minute)
	if _, status := cache.View(context.Background()); !status.Available {
		t.Fatal("first read failed")
	}

	store.fail(errors.New("redis is down"))
	restore := now
	now = func() time.Time { return restore().Add(2 * time.Minute) }
	t.Cleanup(func() { now = restore })

	view, status := cache.View(context.Background())
	if !status.Available {
		t.Fatal("a failed refresh discarded the last good view")
	}
	if !status.Stale {
		t.Fatalf("a failed refresh was not reported stale: %+v", status)
	}
	if status.LastError == "" || status.Failures != 1 {
		t.Fatalf("failure not reported: %+v", status)
	}
	if view.Epoch == "" && len(view.Publishers) == 0 {
		t.Fatalf("served view is empty: %+v", view)
	}
}
