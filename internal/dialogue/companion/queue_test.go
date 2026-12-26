package companion

import (
	"context"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
)

// slotRun starts calls that wait for a slot, note their name once they have
// one and give it back.
type slotRun struct {
	slots *Slots
	mu    sync.Mutex
	order []string
}

// start queues a call at priority p and returns once it waits.
func (r *slotRun) start(ctx context.Context, name string, p Priority) {
	go func() {
		release, err := r.slots.Acquire(ctx, p)
		if err != nil {
			return
		}
		r.mu.Lock()
		r.order = append(r.order, name)
		r.mu.Unlock()
		release()
	}()
	synctest.Wait()
}

func (r *slotRun) granted() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.order)
}

// TestSlotsGrantHighPriorityFirst holds the node's one slot while a digest
// call and then a "So far" call queue, and shows the "So far" call is granted
// first when the slot frees, so a viewer waiting at the pause card is not
// stuck behind a binge's digests. The grant order is the node-order control.
func TestSlotsGrantHighPriorityFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		sem := make(chan struct{}, 1)
		sem <- struct{}{} // another job holds the only slot
		r := &slotRun{slots: NewSlots(ctx, sem)}

		r.start(ctx, "digest", PriorityLow)
		r.start(ctx, "so far", PriorityHigh)
		<-sem // the other job lets go
		synctest.Wait()

		if want := []string{"so far", "digest"}; !slices.Equal(r.granted(), want) {
			t.Fatalf("slots were granted in the order %v, want %v: a call a viewer waits on goes before a digest", r.granted(), want)
		}
	})
}

// TestSlotsFairness queues a digest call and more "So far" calls than the
// grant run allows while the node's one slot is held, and shows the digest is
// granted after three of them. Without that bound, a steady stream of calls a
// viewer waits on would leave digests waiting for good.
func TestSlotsFairness(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		sem := make(chan struct{}, 1)
		sem <- struct{}{} // another job holds the only slot
		r := &slotRun{slots: NewSlots(ctx, sem)}

		r.start(ctx, "digest", PriorityLow)
		for _, name := range []string{"so far 1", "so far 2", "so far 3", "so far 4"} {
			r.start(ctx, name, PriorityHigh)
		}
		<-sem // the other job lets go
		synctest.Wait()

		if want := []string{"so far 1", "so far 2", "so far 3", "digest", "so far 4"}; !slices.Equal(r.granted(), want) {
			t.Fatalf("slots were granted in the order %v, want %v: a waiting digest gets a slot after three high-priority grants", r.granted(), want)
		}
	})
}

// TestSlotsReturnAWaiterThatLeft shows a call whose context ends while it
// waits leaves the line without keeping a slot: the next call still gets one.
// A leaked slot would stall every AI job on the node.
func TestSlotsReturnAWaiterThatLeft(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		sem := make(chan struct{}, 1)
		sem <- struct{}{}
		r := &slotRun{slots: NewSlots(ctx, sem)}

		leaver, leave := context.WithCancel(ctx)
		r.start(leaver, "left", PriorityHigh)
		leave()
		synctest.Wait()
		r.start(ctx, "stayed", PriorityLow)
		<-sem
		synctest.Wait()

		if want := []string{"stayed"}; !slices.Equal(r.granted(), want) {
			t.Fatalf("slots were granted to %v, want %v: the call that left must not be granted one", r.granted(), want)
		}
		if len(sem) != 0 {
			t.Fatalf("%d slots are still held after every call finished, want 0", len(sem))
		}
	})
}
