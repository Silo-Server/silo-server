package blobgc

import (
	"fmt"
	"testing"
	"time"
)

func (s *fakeStore) Identity() string { return "blobgc-test:" + fmt.Sprintf("%p", s) }

func TestSweeperDefersPrefixSpanningBoundedRunsDB(t *testing.T) {
	pool := testPool(t)
	store := newFakeStore()
	prefix := testPrefix(1700)
	for n := range 1001 {
		store.objects[fmt.Sprintf("%s%04d.webp", prefix, n)] = time.Now().Add(-48 * time.Hour)
	}
	store.objects[prefix+"1000.webp"] = time.Now()
	for run := range 2 {
		stats, err := NewSweeper(pool, store, testNamespace(nil)).Sweep(t.Context(), 1)
		if err != nil {
			t.Fatal(err)
		}
		if stats.Namespaces[0].Queued != 0 {
			t.Fatalf("queued a prefix before seeing its recent object: %+v", stats)
		}
		if run == 1 && stats.Namespaces[0].TooNew != 1 {
			t.Fatalf("lost the partial prefix across runs: %+v", stats)
		}
	}
}
