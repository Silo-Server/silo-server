package nodemetrics

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

const nvidiaSMIOutput = "0, GPU-1234abcd, 00000000:03:00.0, 71, 63, 12, 812, 8192\n" +
	"1, GPU-5678efgh, 00000000:04:00.0, 5, 0, 0, 100, 8192\n"

func TestParseNVIDIASMI(t *testing.T) {
	gpus := parseNVIDIASMI([]byte(nvidiaSMIOutput))
	if len(gpus) != 2 {
		t.Fatalf("gpus = %+v, want 2", gpus)
	}
	first := gpus[0]
	if first.Index != 0 || first.UUID != "GPU-1234abcd" {
		t.Fatalf("gpus[0] identity = %+v", first)
	}
	// The wide domain nvidia-smi prints has to normalize to the sysfs form or it
	// will never join with a DRM device.
	if first.PCIAddress != "0000:03:00.0" {
		t.Fatalf("PCIAddress = %q, want the normalized sysfs form", first.PCIAddress)
	}
	if *first.GPUUtil != 71 || *first.EncoderUtil != 63 || *first.DecoderUtil != 12 {
		t.Fatalf("gpus[0] utilization = %d/%d/%d", *first.GPUUtil, *first.EncoderUtil, *first.DecoderUtil)
	}
	if *first.MemUsedMB != 812 || *first.MemTotalMB != 8192 {
		t.Fatalf("gpus[0] memory = %d/%d", *first.MemUsedMB, *first.MemTotalMB)
	}
}

// On WSL every nvidia-smi start logs a kernel error (#6683), so one process has
// to answer every pass until the sampling rate changes.
func TestNVIDIAWSLReusesOneReader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tree := newProcTree(t)
		tree.writeIdleHost()
		tree.write("dxg", "")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s := newTestSampler(t, tree, nil, Options{Now: time.Now, RestUnread: true})
		var starts []time.Duration
		s.runNVIDIALoop = func(ctx context.Context, interval time.Duration, out io.Writer) error {
			starts = append(starts, interval)
			for i := 1; ; i++ {
				_, _ = fmt.Fprintf(out, "0, GPU-A, , %d, 1, 3, 10, 20\n", i)
				time.Sleep(20 * time.Millisecond) //nolint:forbidigo // Synctest clock: cards answer one at a time.
				_, _ = io.WriteString(out, "1, GPU-B, , 5, 0, 0, 100, 8192\n")
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(interval + 500*time.Millisecond): // A slow driver falls behind the sampler.
				}
			}
		}
		s.Start(ctx)
		time.Sleep(8*DefaultInterval + time.Second) //nolint:forbidigo // Advance the synctest clock.
		synctest.Wait()
		if gpu := s.Snapshot().GPU; len(gpu) != 2 || *gpu[0].TotalBusyPct < 8 {
			t.Fatalf("want a current reading for both cards, got %+v", gpu)
		}
		time.Sleep(demandWindow + 2*idleInterval) //nolint:forbidigo // Advance the synctest clock.
		asked := time.Now()
		got := s.Fresh(ctx)
		if got.SampledAt.Before(asked) || len(got.GPU) != 2 || *got.GPU[0].TotalBusyPct != 1 {
			t.Fatalf("want a new reading on wake, got %+v taken %v before", got.GPU, asked.Sub(got.SampledAt))
		}
		cancel()
		synctest.Wait()
		if want := []time.Duration{DefaultInterval, idleInterval, DefaultInterval}; !slices.Equal(starts, want) {
			t.Fatalf("started at %v, want %v", starts, want)
		}
	})
}

// A reader that answers once and then dies or hangs, or never answers, must
// back off like a failing query instead of starting a process every pass. It
// must not hold up the other metrics, or run beside one that has not exited.
func TestNVIDIAWSLReaderBacksOff(t *testing.T) {
	for _, failure := range []string{"exit", "stall", "silent"} {
		t.Run(failure, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tree := newProcTree(t)
				tree.writeIdleHost()
				tree.write("dxg", "")
				ctx, cancel := context.WithCancel(t.Context())
				t.Cleanup(func() {
					cancel()
					time.Sleep(2 * time.Minute) //nolint:forbidigo // Synctest clock: let a stuck reader exit.
				})
				s := newTestSampler(t, tree, nil, Options{Now: time.Now})
				var starts, running atomic.Int32
				var healthy atomic.Bool
				var slow atomic.Int32
				s.sessions = func() map[string]int { // Runs once per pass.
					if last := s.Snapshot().Attribution; last != nil && last.SampleDurationSeconds >= nvidiaSMITimeout.Seconds() {
						slow.Add(1)
						if last.SampleDurationSeconds > (nvidiaSMITimeout + nvidiaSettle).Seconds() {
							t.Errorf("a pass took %.1fs", last.SampleDurationSeconds)
						}
					}
					return nil
				}
				s.runNVIDIALoop = func(ctx context.Context, interval time.Duration, out io.Writer) error {
					starts.Add(1)
					if running.Add(1) > 1 {
						t.Error("two readers at once")
					}
					defer running.Add(-1)
					for {
						if !healthy.Load() && failure == "silent" {
							<-ctx.Done()
							return ctx.Err()
						}
						_, _ = io.WriteString(out, "0, GPU-A, , 71, 63, 12, 812, 8192\n")
						if !healthy.Load() && failure == "exit" {
							return errors.New("driver reset")
						}
						if !healthy.Load() {
							<-ctx.Done()
							time.Sleep(time.Minute) //nolint:forbidigo // Synctest clock: stuck in the driver.
							return ctx.Err()
						}
						select {
						case <-ctx.Done():
							return ctx.Err()
						case <-time.After(interval):
						}
					}
				}
				s.Start(ctx)
				time.Sleep(8 * time.Minute) //nolint:forbidigo // Synctest clock: five readers stuck for a minute each, but no retry yet.
				synctest.Wait()
				failed := starts.Load()
				if failed > sourceFailureLimit || s.Snapshot().GPU != nil {
					t.Fatalf("%d starts, want at most %d then no reading: %+v", failed, sourceFailureLimit, s.Snapshot().GPU)
				}
				if slow.Load() > failed {
					t.Fatalf("%d passes waited for %d readers", slow.Load(), failed)
				}
				healthy.Store(true)
				time.Sleep(2 * sourceRetryInterval) //nolint:forbidigo // Advance the synctest clock.
				synctest.Wait()
				if starts.Load() != failed+1 || len(s.Snapshot().GPU) != 1 {
					t.Fatalf("%d starts, want one retry that lasts: %+v", starts.Load(), s.Snapshot().GPU)
				}
				// Once recovered, it gets its full allowance of failures again.
				healthy.Store(false)
				time.Sleep(4 * time.Minute) //nolint:forbidigo // Advance the synctest clock.
				synctest.Wait()
				if starts.Load() < failed+3 {
					t.Fatalf("%d starts, want a recovered reader replaced without a long wait", starts.Load())
				}
			})
		})
	}
}

// Replacing a reader that works is not a retry. After an outage the breaker
// allows one start per ten minutes, and a page opened just after that start
// changes the sampling rate: the GPU must not vanish until the next one.
func TestNVIDIAWSLReplacesWorkingReader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tree := newProcTree(t)
		tree.write("dxg", "")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s := newTestSampler(t, tree, nil, Options{Now: time.Now})
		starts := 0
		s.runNVIDIALoop = func(ctx context.Context, _ time.Duration, out io.Writer) error {
			starts++
			slow := starts == 3
			_, _ = fmt.Fprintf(out, "0, GPU-A, , %d, 1, 3, 10, 20\n", starts)
			<-ctx.Done()
			if slow {
				time.Sleep(2 * nvidiaSMITimeout) //nolint:forbidigo // Synctest clock: outlives the wait for it.
			}
			return ctx.Err()
		}
		s.nvidiaBreaker.tripped = true
		s.rest = true
		for i, change := range []func(){
			func() {},
			func() { s.rest = false },
			s.RetrySources, // A re-probe starts over too, in case the old process lost its device.
		} {
			change()
			if gpus := s.queryNVIDIA(ctx); len(gpus) != 1 || *gpus[0].GPUUtil != i+1 {
				t.Fatalf("step %d: want a reading from reader %d, got %+v", i, i+1, gpus)
			}
		}
		// The next one has to wait for a slow exit, but not for the breaker.
		s.nvidiaBreaker.tripped, s.nvidiaBreaker.retryAt = true, time.Now().Add(sourceRetryInterval)
		s.rest = true
		s.queryNVIDIA(ctx)
		time.Sleep(2 * nvidiaSMITimeout) //nolint:forbidigo // Advance the synctest clock.
		if gpus := s.queryNVIDIA(ctx); len(gpus) != 1 || *gpus[0].GPUUtil != 4 {
			t.Fatalf("want a reading from reader 4 once the slow one exits, got %+v", gpus)
		}
		// Losing the device node must not start a query beside a running reader.
		if err := os.Remove(s.dxgPath); err != nil {
			t.Fatal(err)
		}
		s.runNVIDIASMI = func(context.Context) ([]byte, error) { return []byte(nvidiaSMIOutput), nil }
		if gpus := s.queryNVIDIA(ctx); len(gpus) != 1 || *gpus[0].GPUUtil != 4 {
			t.Fatalf("want reader 4 to keep answering, got %+v", gpus)
		}
	})
}
