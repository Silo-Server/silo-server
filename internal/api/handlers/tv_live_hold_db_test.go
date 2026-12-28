package handlers

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/ingest"
	"github.com/Silo-Server/silo-server/internal/livetv/livetvfake"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// gatedAdapter is the fixture's adapter whose lineup read fails while fail
// is set, and waits for gate when it is not nil.
type gatedAdapter struct {
	*livetvfake.Adapter
	fail    bool
	gate    chan struct{}
	started chan int64
}

func (a *gatedAdapter) Lineup(ctx context.Context, ref livetv.SourceRef, config livetv.SourceConfig) (livetv.Lineup, error) {
	if a.started != nil {
		a.started <- ref.ConfigGeneration
	}
	if a.gate != nil {
		<-a.gate
	}
	if a.fail {
		return livetv.Lineup{}, errors.New("unreachable")
	}
	return a.Adapter.Lineup(ctx, ref, config)
}

// gated puts a gatedAdapter in front of the fixture's adapter.
func (f *liveSourcesFixture) gated() *gatedAdapter {
	a := &gatedAdapter{Adapter: f.adapter}
	f.parts.Adapters = ingest.Adapters{tv.SourceKindPlaylist: a, tv.SourceKindTuner: a}
	return a
}

func numberedChannels(n int) []livetv.LineupChannel {
	out := make([]livetv.LineupChannel, n)
	for i := range n {
		out[i] = livetv.LineupChannel{Key: fmt.Sprintf("id:%03d", i), KeyMethod: livetv.KeyChannelID, Name: fmt.Sprintf("Channel %d", i),
			Locator: livetv.NewSecret(fmt.Sprintf("http://h.example/%d.ts", i))}
	}
	return out
}

// wait reads job until it finishes.
func (f *liveSourcesFixture) wait(job livetv.Job) livetv.Job {
	f.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for job.FinishedAt == nil {
		if time.Now().After(deadline) {
			f.t.Fatalf("the job did not finish: %+v", job)
		}
		time.Sleep(10 * time.Millisecond) //nolint:forbidigo // polls the job, the observable state
		var err error
		if job, err = f.parts.Jobs.Get(job.ID); err != nil {
			f.t.Fatal(err)
		}
	}
	return job
}

// A forced refresh that fails applies nothing and leaves nothing armed: the
// next refresh that reads a far shorter list is held, as if no one had
// forced anything.
func TestAFailedForcedRefreshLeavesNothingArmedDB(t *testing.T) {
	f := newLiveSourcesFixture(t)
	adapter := f.gated()
	src := f.source("forced-fails", livetv.SourceEdit{})
	f.adapter.Channels = numberedChannels(200)
	if job := f.refresh(src.ID); job.State != livetv.JobSucceeded {
		t.Fatalf("first refresh %+v", job)
	}
	adapter.fail = true
	forced, err := f.admin.ForceRefreshSource(context.Background(), src.ID)
	if err != nil {
		t.Fatal(err)
	}
	if forced = f.wait(forced); forced.State != livetv.JobFailed || !forced.Forced {
		t.Fatalf("forced refresh of an unreachable source %+v; want a forced job that failed", forced)
	}
	adapter.fail = false
	f.adapter.Channels = numberedChannels(20)
	if job := f.refresh(src.ID); job.Held == nil || job.Forced {
		t.Fatalf("the next refresh after a failed forced one %+v; want it held", job)
	}
	if got, _ := f.store.GetSource(context.Background(), src.ID); got.Status != livetv.SourceHeld || got.PresentCount != 200 {
		t.Fatalf("source %s with %d present; want held with 200", got.Status, got.PresentCount)
	}
}

// A forced refresh asked for while one runs without force is a job of its
// own, which applies what it reads: the running one may have read its
// list, and met the gate, before the administrator asked.
func TestAForcedRefreshDoesNotJoinARunningOneDB(t *testing.T) {
	f := newLiveSourcesFixture(t)
	adapter := f.gated()
	src := f.source("forced-joins", livetv.SourceEdit{})
	f.adapter.Channels = numberedChannels(200)
	if job := f.refresh(src.ID); job.State != livetv.JobSucceeded {
		t.Fatalf("first refresh %+v", job)
	}
	f.adapter.Channels = numberedChannels(20)
	adapter.gate = make(chan struct{})
	running, err := f.admin.RefreshSource(context.Background(), src.ID)
	if err != nil {
		t.Fatal(err)
	}
	forced, err := f.admin.ForceRefreshSource(context.Background(), src.ID)
	if err != nil {
		t.Fatal(err)
	}
	if forced.ID == running.ID || !forced.Forced {
		t.Fatalf("forced %+v beside running %+v; want a forced job of its own", forced, running)
	}
	close(adapter.gate)
	f.wait(running)
	if forced = f.wait(forced); forced.State != livetv.JobSucceeded || forced.Held != nil || forced.Refresh == nil {
		t.Fatalf("forced refresh %+v held %+v; want it applied", forced, forced.Held)
	}
	if got, _ := f.store.GetSource(context.Background(), src.ID); got.PresentCount != 20 {
		t.Fatalf("%d present after the forced refresh; want 20", got.PresentCount)
	}
}

// A forced guide refresh is a forced job that the refresher runs past the
// gate; an unforced one is not.
func TestAForcedGuideRefreshIsAForcedJobDB(t *testing.T) {
	f := newGuideRequestFixture(t)
	plain, err := f.guide.RefreshGuideSource(context.Background(), f.source.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.waitJob(plain.ID)
	forced, err := f.guide.ForceRefreshGuideSource(context.Background(), f.source.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done := f.waitJob(forced.ID); !done.Forced || done.State != livetv.JobSucceeded || done.Publish == nil {
		t.Fatalf("forced guide refresh %+v; want a forced job that published", done)
	}
	if runs, forcedRuns := f.refreshes.runs.Load(), f.refreshes.forced.Load(); runs != 2 || forcedRuns != 1 {
		t.Errorf("%d refreshes, %d forced; want 2 and 1", runs, forcedRuns)
	}
	if _, err := f.guide.ForceRefreshGuideSource(context.Background(), "00000000-0000-0000-0000-000000000000"); !errors.Is(err, livetv.ErrNotFound) {
		t.Errorf("a forced refresh of a guide source that is not there: %v; want ErrNotFound", err)
	}
}

// waitJob reads the job until it finishes.
func (f *guideRequestFixture) waitJob(id string) livetv.Job {
	f.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		job, err := f.jobs.Get(id)
		if err != nil {
			f.t.Fatal(err)
		}
		if job.FinishedAt != nil {
			return job
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("job %s is still %s", id, job.State)
		}
		time.Sleep(10 * time.Millisecond) //nolint:forbidigo // polls the job, the observable state
	}
}
