package scanner

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// A repair can wait for a probe slot longer than its caller waits for it. Only
// a caller that asks for it takes the queued repair along when it gives up, and
// only while no other kind of caller has joined.
func TestQueuedProbeRepairAfterItsCallerGivesUp(t *testing.T) {
	const patience = 2 * time.Second // how long the first caller waits
	for _, tc := range []struct {
		name            string
		limited         bool
		follower        time.Duration // how long a second caller waits, if any
		followerLimited bool
		probes          int32
	}{
		{name: "limited caller", limited: true},
		{name: "other callers", probes: 1},
		{name: "limited caller with another one waiting", limited: true, follower: time.Minute, probes: 1},
		{name: "limited caller with a limited one waiting", limited: true, follower: time.Minute, followerLimited: true, probes: 1},
		{name: "limited caller after another one gave up", limited: true, follower: time.Second, probes: 1},
		{name: "limited caller after a limited one gave up", limited: true, follower: time.Second, followerLimited: true},
		{name: "other caller after a limited one gave up", follower: time.Second, followerLimited: true, probes: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				file := &models.MediaFile{ID: 42, FilePath: "/library/movie.mkv", FileSize: 1_000_000}
				slots := make(chan struct{}, 1)
				slots <- struct{}{}
				var probes atomic.Int32
				ensurer := &PlaybackProbeEnsurer{
					fileRepo:    &probeRepairTestRepository{files: map[int]*models.MediaFile{file.ID: file}},
					ffprobePath: "ffprobe",
					timeout:     10 * time.Second,
					probeSlots:  slots,
					probeFile: func(context.Context, string, string) (*ProbeData, error) {
						probes.Add(1)
						return completeProbeRepairTestData(), nil
					},
				}
				ctx, cancel := context.WithTimeout(t.Context(), patience)
				defer cancel()
				if tc.limited {
					ctx = WithRepairStartLimit(ctx)
				}
				led, followed := make(chan error, 1), make(chan error, 1)
				go func() {
					_, err := ensurer.EnsureCopySafetyCached(ctx, file)
					led <- err
				}()
				synctest.Wait() // its repair is queued
				if tc.follower > 0 {
					followCtx, cancelFollow := context.WithTimeout(t.Context(), tc.follower)
					defer cancelFollow()
					if tc.followerLimited {
						followCtx = WithRepairStartLimit(followCtx)
					}
					go func() {
						repaired, err := ensurer.EnsureCopySafetyCached(followCtx, file)
						if err == nil && NeedsCriticalProbeRepair(repaired) {
							err = errors.New("the file still needs a repair")
						}
						followed <- err
					}()
				}
				if err := <-led; !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("queued repair returned %v, want its deadline", err)
				}
				synctest.Wait()
				<-slots
				synctest.Wait()
				if got := probes.Load(); got != tc.probes {
					t.Fatalf("%d probes started after the deadline, want %d", got, tc.probes)
				}
				if tc.follower > 0 {
					var want error
					if tc.follower < patience {
						want = context.DeadlineExceeded
					}
					if err := <-followed; !errors.Is(err, want) {
						t.Fatalf("the second caller got %v, want %v", err, want)
					}
				}
			})
		})
	}
}
