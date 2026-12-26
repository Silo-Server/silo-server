package tasks

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/opslog"
	"github.com/Silo-Server/silo-server/internal/partman"
)

type slowLogPartitions struct {
	opslog.PartitionManager
	cleanups, builds int
	finished         chan struct{}
	stopped          bool
}

func (p *slowLogPartitions) EnsureFuturePartitions(context.Context) error {
	p.cleanups++
	return nil
}

func (p *slowLogPartitions) ReplaceIndexes(ctx context.Context, _ []partman.IndexReplacement) error {
	p.builds++
	if p.builds == 1 {
		select {
		case <-time.After(90 * time.Second):
			close(p.finished)
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if p.builds == 2 {
		return nil
	}
	<-ctx.Done()
	p.stopped = true
	return ctx.Err()
}

// Restarting a long leaf build at every cleanup makes it impossible to
// finish. Retention must keep running, and shutdown must stop the builder.
func TestOperationalLogBuildOutlivesRetentionPass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pm := &slowLogPartitions{finished: make(chan struct{})}
		task := NewOperationalLogCleanupTask(nil, &fakeSettingsStore{}, pm)
		stop := task.StartIndexMaintenance(t.Context())
		defer stop()
		for range 3 {
			if err := task.Execute(t.Context(), noopProgressReporter{}); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
		}
		if pm.cleanups != 3 {
			t.Fatalf("got %d cleanups, want three", pm.cleanups)
		}
		select {
		case <-pm.finished:
			t.Fatal("retention waited for the slow index build")
		default:
		}
		select {
		case <-pm.finished:
		case <-time.After(2 * time.Minute):
			t.Fatal("a 90-second build never completed")
		}
		synctest.Wait()
		if pm.builds != 2 {
			t.Fatalf("started %d builds, want the first and one coalesced follow-up", pm.builds)
		}
		if err := task.Execute(t.Context(), noopProgressReporter{}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		stop()
		if !pm.stopped {
			t.Fatal("follow-up was still running after shutdown")
		}
	})
}
