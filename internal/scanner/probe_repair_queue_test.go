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
// a caller that asks for it takes the queued repair along when it gives up.
func TestQueuedProbeRepairAfterItsCallerGivesUp(t *testing.T) {
	for _, tc := range []struct {
		name     string
		limited  bool
		follower bool
		probes   int32
	}{
		{name: "limited caller", limited: true},
		{name: "other callers", probes: 1},
		{name: "limited caller with another one waiting", limited: true, follower: true, probes: 1},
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
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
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
				if tc.follower {
					go func() {
						repaired, err := ensurer.EnsureCopySafetyCached(t.Context(), file)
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
				if tc.follower {
					if err := <-followed; err != nil {
						t.Fatalf("the caller still waiting got %v", err)
					}
				}
			})
		})
	}
}
