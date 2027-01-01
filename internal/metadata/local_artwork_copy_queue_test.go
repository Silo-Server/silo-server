package metadata

import (
	"sync"
	"testing"
)

func TestLocalArtworkQueueBoundsAndReleasesWhenDrained(t *testing.T) {
	t.Parallel()

	var q localArtworkCopies
	q.cond = sync.NewCond(&q.mu)

	inputs := []EnqueueImageCacheJobInput{
		{TargetContentID: "m1"},
		{TargetContentID: "m2"},
		{TargetContentID: "m3"},
		{TargetContentID: "m4"},
	}
	if dropped := q.push(inputs, 3); dropped != 1 {
		t.Fatalf("dropped = %d, want 1", dropped)
	}

	for i, want := range []string{"m1", "m2", "m3"} {
		got := q.pop()
		if got.TargetContentID != want {
			t.Fatalf("pop[%d] = %q, want %q", i, got.TargetContentID, want)
		}
		// Count only succeeded items (skip i == 1).
		drained := q.done(i != 1)
		wantDrained := 0
		if i == 2 {
			wantDrained = 2
		}
		if drained != wantDrained {
			t.Fatalf("done[%d] = %d, want %d", i, drained, wantDrained)
		}
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	if q.pending != nil || cap(q.pending) != 0 || q.head != 0 || q.active != 0 {
		t.Fatalf("queue retained backing slice after drain: len=%d cap=%d head=%d active=%d",
			len(q.pending), cap(q.pending), q.head, q.active)
	}
}
