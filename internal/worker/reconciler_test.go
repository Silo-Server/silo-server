package worker

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

// Stop returns only once no session sync can still write: it joins a periodic
// tick, cancels and joins a request's sync, drops the pass queued behind it,
// and refuses later ones (#5861).
func TestReconcilerStopDrainsSessionSync(t *testing.T) {
	for _, source := range []string{"periodic", "request"} {
		t.Run(source, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started, release := make(chan struct{}), make(chan struct{})
				hold := func() {
					close(started)
					<-release
				}
				captures := 0
				r := NewReconciler(newUndialedPool(t, nil), "test-node", func() []SessionSync {
					if captures++; captures == 1 && source == "request" {
						hold()
					}
					return nil
				})
				syncErr, wantErr, wantCaptures := error(nil), error(nil), 0
				if source == "periodic" {
					r.PreSync = hold
					r.Start()
				} else {
					wantErr, wantCaptures = context.Canceled, 1
					go func() { syncErr = r.SyncNow(context.Background()) }()
				}
				<-started
				if source == "request" {
					_ = r.SyncNow(t.Context()) // queues a follow-up pass
				}

				stopped := make(chan struct{})
				go func() {
					r.Stop()
					close(stopped)
				}()
				synctest.Wait()
				select {
				case <-stopped:
					t.Error("Stop returned while a sync was still in flight")
				default:
				}
				close(release)
				<-stopped
				_ = r.SyncNow(t.Context())
				synctest.Wait()
				if captures != wantCaptures || !errors.Is(syncErr, wantErr) {
					t.Errorf("captured %d snapshots, sync error %v; want %d, %v", captures, syncErr, wantCaptures, wantErr)
				}
			})
		})
	}
}

// TestSyncNowCoalescesPendingPass guards the follow-up contract: a SyncNow
// call that arrives while a sync is in flight returns immediately, and the
// running owner re-captures a fresh snapshot afterwards — so a stop that lands
// mid-sync is still reflected without waiting for the periodic tick.
func TestSyncNowCoalescesPendingPass(t *testing.T) {
	captures := make(chan struct{}, 16)
	release := make(chan struct{})
	first := true
	provider := func() []SessionSync {
		captures <- struct{}{}
		if first {
			first = false
			<-release // hold the first sync mid-flight
		}
		return nil
	}
	r := NewReconciler(nil, "", provider)

	ownerDone := make(chan error, 1)
	go func() { ownerDone <- r.SyncNow(context.Background()) }()
	<-captures // owner is now blocked inside its snapshot capture

	// A second sync while the first is in flight must not block.
	done := make(chan struct{})
	go func() {
		_ = r.SyncNow(context.Background())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("SyncNow blocked behind an in-flight sync; it must coalesce and return")
	}

	close(release)
	if err := <-ownerDone; err != nil {
		t.Fatalf("owner SyncNow: %v", err)
	}
	select {
	case <-captures: // the owner's follow-up pass with a fresh snapshot
	default:
		t.Fatal("no follow-up snapshot capture ran; the coalesced sync was lost")
	}
}
