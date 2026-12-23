package nodemetrics

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

const nvidiaSMIOutput = "0, GPU-1234abcd, 00000000:03:00.0, 71, 63, 12, 812, 8192\n" +
	"1, GPU-5678efgh, 00000000:04:00.0, 5, 0, 0, 100, 8192\n"

// On WSL each launch can log a dxg error even though the query succeeds.
// Count launches across active sampling, idle sampling and a reader waking it.
func TestNVIDIAWSLSampling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tree := newProcTree(t)
		tree.writeIdleHost()
		tree.write("dxg", "")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		// The work before the GPU query must not accumulate into an
		// interval of lag behind the reader's independent clock.
		s := newTestSampler(t, tree, nil, Options{Now: time.Now, RestUnread: true, DeviceSessions: func() map[string]int {
			select {
			case <-time.After(time.Second):
			case <-ctx.Done():
			}
			return nil
		}})
		var starts []time.Duration
		var stopped int
		idlePartial := make(chan struct{})
		s.runNVIDIASMI = func(context.Context) ([]byte, error) {
			starts = append(starts, 0)
			return []byte(nvidiaSMIOutput), nil
		}
		s.runNVIDIALoop = func(ctx context.Context, interval time.Duration, _ bool, out io.Writer) error {
			starts = append(starts, interval)
			defer func() { stopped++ }()
			for i := 1; ; i++ {
				if _, err := fmt.Fprintf(out, "2, 0, GPU-A, , %d, 1, 3, 10, 20\n", i); err != nil {
					return err
				}
				if interval == idleInterval && i == 2 {
					close(idlePartial)
				} else if _, err := io.WriteString(out, "2, 1, GPU-B, , 5, 0, 0, 100, 8192\n"); err != nil {
					return err
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(interval):
				}
			}
		}
		s.Start(ctx)
		time.Sleep(8*DefaultInterval + 2*time.Second) //nolint:forbidigo // Advance the synctest clock.
		synctest.Wait()
		if gpu := s.Snapshot().GPU; len(gpu) != 2 || *gpu[0].TotalBusyPct != 9 || *gpu[1].VRAMUsedMB != 100 {
			t.Fatalf("expected the ninth reading for both GPUs, got %+v", gpu)
		}
		select {
		case <-idlePartial:
		case <-time.After(demandWindow + 2*idleInterval):
			t.Fatal("no partial idle listing")
		}
		// Let DeviceSessions finish. Fresh must interrupt the wait for GPU-B
		// and still get a new active sample within its two-second deadline.
		time.Sleep(time.Second + nvidiaRowGrace) //nolint:forbidigo // Advance the synctest clock.
		synctest.Wait()
		asked := time.Now()
		got := s.Fresh(ctx)
		if got.SampledAt.Before(asked) || len(got.GPU) != 2 || *got.GPU[0].TotalBusyPct != 1 {
			t.Fatalf("after %v, sample age %v, GPUs %+v", time.Since(asked), time.Since(got.SampledAt), got.GPU)
		}
		cancel()
		synctest.Wait()
		if !slices.Equal(starts, []time.Duration{DefaultInterval, idleInterval, DefaultInterval}) || stopped != 3 {
			t.Fatalf("launch intervals = %v, stopped = %d", starts, stopped)
		}
	})
}

// A hardware re-probe needs a new reading, but a toolkit that rejected
// the count column should not lose a sample retrying it.
func TestNVIDIAWSLReprobeCompatibility(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tree := newProcTree(t)
		tree.write("dxg", "")
		s := newTestSampler(t, tree, nil, Options{Now: time.Now})
		starts := 0
		s.runNVIDIALoop = func(ctx context.Context, _ time.Duration, compat bool, out io.Writer) error {
			if !compat {
				return errors.New("count unsupported")
			}
			starts++
			if _, err := fmt.Fprintf(out, "0, GPU-A, , %d, 1, 3, 10, 20\n", starts); err != nil {
				return err
			}
			<-ctx.Done()
			return ctx.Err()
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		if len(s.queryNVIDIA(ctx)) != 0 || len(s.queryNVIDIA(ctx)) != 1 {
			t.Fatal("expected the compatibility stream to recover the first failed read")
		}
		s.RetrySources()
		if gpus := s.queryNVIDIA(ctx); len(gpus) != 1 || *gpus[0].GPUUtil != 2 {
			t.Fatalf("missing new compatibility reading after re-probe: %+v", gpus)
		}
	})
}

func TestNVIDIAWSLStalledReader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tree := newProcTree(t)
		s := newTestSampler(t, tree, nil, Options{Now: time.Now})
		tree.write("dxg", "")
		starts := 0
		wedged, release := context.WithCancel(t.Context())
		defer release()
		s.runNVIDIALoop = func(ctx context.Context, _ time.Duration, compat bool, out io.Writer) error {
			starts++
			if compat {
				return errors.New("seconds-based loop unsupported")
			}
			data := "2, 0, GPU-A, , 71, 63, 12, 812, 8192\n"
			if starts == 1 {
				// A damaged row on the second card must not hide the first one.
				data += "2, 1, invalid\n"
			} else {
				data += "2, 1, GPU-B, , 5, 0, 0, 100, 8192\n"
			}
			if _, err := io.WriteString(out, data); err != nil {
				return err
			}
			<-ctx.Done()
			if starts == 1 {
				<-wedged.Done() // The process does not exit immediately on cancellation.
			}
			return ctx.Err()
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		if len(s.queryNVIDIA(ctx)) != 1 {
			t.Fatal("missing initial reading")
		}
		before := time.Now()
		if len(s.queryNVIDIA(ctx)) != 0 || time.Since(before) != nvidiaSMITimeout {
			t.Fatal("stalled reader must time out without repeating the last reading")
		}
		if s.nextSampleDelay() != DefaultInterval {
			t.Fatal("a stalled reader accelerated sampling")
		}
		before = time.Now()
		if len(s.queryNVIDIA(ctx)) != 0 || time.Since(before) != nvidiaSMITimeout || starts != 1 {
			t.Fatal("launched a second process or blocked on the first")
		}
		release()
		if len(s.queryNVIDIA(ctx)) != 0 {
			t.Fatal("expected an unsuccessful compatibility attempt after the stall")
		}
		if gpus := s.queryNVIDIA(ctx); len(gpus) != 2 || gpus[1].UUID != "GPU-B" || starts != 3 {
			t.Fatalf("did not retry the recovered default stream, starts = %d, GPUs = %+v", starts, gpus)
		}
	})
}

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

// Retiring a source until the process restarts confuses "this host has no
// toolkit" with "this driver is resetting" — they look identical for the five
// samples the limit counts. An NVENC node that hit a transient driver outage
// would then report no utilization and no VRAM for as long as it stayed up.
func TestNVIDIACircuitBreakerHalfOpensAfterItsRetryInterval(t *testing.T) {
	tree := newProcTree(t)
	clock := newFakeClock()
	s := newTestSampler(t, tree, clock, Options{})
	calls := 0
	fail := true
	s.runNVIDIASMI = func(context.Context) ([]byte, error) {
		calls++
		if fail {
			return nil, errors.New("nvidia-smi: driver/library version mismatch")
		}
		return []byte(nvidiaSMIOutput), nil
	}

	for range sourceFailureLimit + 5 {
		s.queryNVIDIA(context.Background())
	}
	if calls != sourceFailureLimit {
		t.Fatalf("nvidia-smi invoked %d times, want it retired after %d failures", calls, sourceFailureLimit)
	}

	// Still retired just short of the interval: the point of the breaker is that
	// a toolkit-less host stops paying for a subprocess every few seconds.
	clock.advance(sourceRetryInterval - time.Second)
	s.queryNVIDIA(context.Background())
	if calls != sourceFailureLimit {
		t.Fatalf("nvidia-smi invoked %d times before the retry interval elapsed, want %d", calls, sourceFailureLimit)
	}

	// One probationary query per interval, and a failure buys another interval
	// rather than a burst.
	clock.advance(2 * time.Second)
	s.queryNVIDIA(context.Background())
	s.queryNVIDIA(context.Background())
	if calls != sourceFailureLimit+1 {
		t.Fatalf("nvidia-smi invoked %d times, want exactly one probationary query", calls)
	}

	// The driver comes back. The probationary query that succeeds closes the
	// breaker, and sampling resumes at its normal rate.
	fail = false
	clock.advance(sourceRetryInterval)
	if gpus := s.queryNVIDIA(context.Background()); len(gpus) != 2 {
		t.Fatalf("recovered query returned %d gpus, want 2", len(gpus))
	}
	if gpus := s.queryNVIDIA(context.Background()); len(gpus) != 2 {
		t.Fatalf("query after recovery returned %d gpus, want the breaker closed", len(gpus))
	}
	if calls != sourceFailureLimit+3 {
		t.Fatalf("nvidia-smi invoked %d times, want the breaker to stop gating once it answered", calls)
	}
}

// The first sample after waking must finish before Fresh times out even
// if one card is missing. The remaining rows arrive less than one grace
// period apart, but the whole listing takes longer than that period.
func TestNVIDIAWSLMissingCard(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tree := newProcTree(t)
		tree.write("dxg", "")
		s := newTestSampler(t, tree, nil, Options{Now: time.Now})
		s.snapshot.Store(&Snapshot{resting: true})
		s.runNVIDIALoop = func(ctx context.Context, _ time.Duration, _ bool, out io.Writer) error {
			for i := 1; i <= 3; i++ {
				if i > 1 {
					select {
					case <-time.After(75 * time.Millisecond):
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				if _, err := fmt.Fprintf(out, "driver event\n4, %d, GPU-%d, , 71, 63, 12, 812, 8192\n", i, i); err != nil {
					return err
				}
			}
			<-ctx.Done()
			return ctx.Err()
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		gpus := s.queryNVIDIA(ctx)
		if len(gpus) != 3 || gpus[2].UUID != "GPU-3" || time.Since(start) >= freshTimeout {
			t.Fatalf("missing healthy GPU after %v: %+v", time.Since(start), gpus)
		}
	})
}

// The second card consistently answers after the grace period. A counted
// listing can wait for it immediately. Without a count, the next listing
// can use the size of the first one.
func TestNVIDIAWSLSlowCard(t *testing.T) {
	for _, compat := range []bool{false, true} {
		t.Run(fmt.Sprintf("compat=%t", compat), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tree := newProcTree(t)
				tree.write("dxg", "")
				s := newTestSampler(t, tree, nil, Options{Now: time.Now})
				s.nvidiaCompat = compat
				s.runNVIDIALoop = func(ctx context.Context, interval time.Duration, compat bool, out io.Writer) error {
					prefix := "2, "
					if compat {
						prefix = ""
					}
					for i := 1; i <= 2; i++ {
						if _, err := fmt.Fprintf(out, "%s0, GPU-A, , %d, 1, 3, 10, 20\n", prefix, i); err != nil {
							return err
						}
						select {
						case <-ctx.Done():
							return ctx.Err()
						case <-time.After(2 * nvidiaRowGrace):
						}
						if _, err := fmt.Fprintf(out, "%s1, GPU-B, , %d, 1, 3, 10, 20\n", prefix, i); err != nil {
							return err
						}
						select {
						case <-ctx.Done():
							return ctx.Err()
						case <-time.After(interval):
						}
					}
					return nil
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if gpus := s.queryNVIDIA(ctx); !compat && len(gpus) != 2 {
					t.Fatalf("missing slow GPU in counted listing: %+v", gpus)
				}
				time.Sleep(s.nextSampleDelay()) //nolint:forbidigo // Advance the synctest clock to the next pass.
				if gpus := s.queryNVIDIA(ctx); len(gpus) != 2 || *gpus[1].GPUUtil != 2 {
					t.Fatalf("missing fresh reading for slow GPU: %+v", gpus)
				}
			})
		})
	}
}

// The last healthy row can arrive too late to wait a full grace period.
// The pass should keep it and continue reading from the same process.
func TestNVIDIAWSLPartialAtDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tree := newProcTree(t)
		tree.write("dxg", "")
		s := newTestSampler(t, tree, nil, Options{Now: time.Now})
		s.runNVIDIALoop = func(ctx context.Context, _ time.Duration, _ bool, out io.Writer) error {
			for i := 1; i <= 2; i++ {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(nvidiaSMITimeout - nvidiaRowGrace/2):
				}
				if _, err := fmt.Fprintf(out, "2, 0, GPU-A, , %d, 1, 3, 10, 20\n", i); err != nil {
					return err
				}
			}
			<-ctx.Done()
			return ctx.Err()
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		for i := 1; i <= 2; i++ {
			if gpus := s.queryNVIDIA(ctx); len(gpus) != 1 || *gpus[0].GPUUtil != i {
				t.Fatalf("lost reading %d at the query deadline: %+v", i, gpus)
			}
		}
	})
}

// A row can already be nearly one interval old when the sampler picks
// it up. If it expires during the grace period, wait for the next row.
func TestNVIDIAWSLPartialExpiresDuringGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tree := newProcTree(t)
		tree.write("dxg", "")
		s := newTestSampler(t, tree, nil, Options{Now: time.Now})
		s.runNVIDIALoop = func(ctx context.Context, interval time.Duration, _ bool, out io.Writer) error {
			if _, err := io.WriteString(out, "2, 0, GPU-A, , 1, 1, 3, 10, 20\n"); err != nil {
				return err
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(interval + nvidiaRowGrace):
			}
			if _, err := io.WriteString(out, "1, 0, GPU-A, , 2, 1, 3, 10, 20\n"); err != nil {
				return err
			}
			<-ctx.Done()
			return ctx.Err()
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s.nvidiaLoop = s.startNVIDIALoop(ctx, s.interval)
		time.Sleep(s.interval - nvidiaRowGrace/2) //nolint:forbidigo // Age the buffered row on the synctest clock.
		if gpus := s.queryNVIDIA(ctx); len(gpus) != 1 || *gpus[0].GPUUtil != 2 {
			t.Fatalf("expected the next fresh reading, got %+v", gpus)
		}
	})
}

// An unterminated final line is only available to the scanner at EOF.
// Keep that reading once and still count the unexpected exit.
func TestNVIDIAWSLFinalReading(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tree := newProcTree(t)
		tree.write("dxg", "")
		s := newTestSampler(t, tree, nil, Options{Now: time.Now})
		starts := 0
		s.runNVIDIALoop = func(_ context.Context, _ time.Duration, compat bool, out io.Writer) error {
			starts++
			prefix := "1, "
			if compat {
				prefix = "" // Without a count, every reading is partial until the grace period ends.
			} else if starts > 1 {
				prefix = "2, " // The second GPU never answers.
			}
			_, err := fmt.Fprintf(out, "%s0, GPU-A, , %d, 1, 3, 10, 20", prefix, starts)
			return err
		}
		for i := 1; i <= sourceFailureLimit; i++ {
			if gpus := s.queryNVIDIA(t.Context()); len(gpus) != 1 || *gpus[0].GPUUtil != i {
				t.Fatalf("lost final reading from reader %d: %+v", i, gpus)
			}
			synctest.Wait()
		}
		if len(s.queryNVIDIA(t.Context())) != 0 || starts != sourceFailureLimit {
			t.Fatalf("final readings masked repeated exits: %d launches", starts)
		}
	})
}

// The reader can finish a pass and exit while the sampler is busy elsewhere.
func TestNVIDIAWSLBufferedFinalReading(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tree := newProcTree(t)
		tree.write("dxg", "")
		s := newTestSampler(t, tree, nil, Options{Now: time.Now})
		starts := 0
		s.runNVIDIALoop = func(_ context.Context, _ time.Duration, _ bool, out io.Writer) error {
			starts++
			_, err := io.WriteString(out, "2, 0, GPU-A, , 71, 63, 12, 812, 8192\n")
			return err
		}
		s.nvidiaLoop = s.startNVIDIALoop(t.Context(), s.interval)
		synctest.Wait()
		if gpus := s.queryNVIDIA(t.Context()); len(gpus) != 1 || starts != 1 {
			t.Fatalf("lost final buffered row: starts=%d, GPUs=%+v", starts, gpus)
		}
	})
}

// Each process answers once, then fails during the next query. Its first
// answer must not erase the previous failure or launches will never stop.
func TestNVIDIAWSLSecondReadFails(t *testing.T) {
	for _, failure := range []string{"exit", "stall"} {
		t.Run(failure, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tree := newProcTree(t)
				tree.write("dxg", "")
				s := newTestSampler(t, tree, nil, Options{Now: time.Now})
				starts := 0
				s.runNVIDIALoop = func(ctx context.Context, _ time.Duration, compat bool, out io.Writer) error {
					starts++
					row := "0, GPU-A, , 71, 63, 12, 812, 8192\n"
					if !compat {
						row = "1, " + row
					}
					if _, err := io.WriteString(out, row); err != nil {
						return err
					}
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(time.Second):
					}
					if starts > sourceFailureLimit {
						if _, err := io.WriteString(out, row); err != nil {
							return err
						}
					} else if failure == "exit" {
						return errors.New("driver reset")
					}
					<-ctx.Done()
					return ctx.Err()
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				for i := range sourceFailureLimit {
					if len(s.queryNVIDIA(ctx)) != 1 || len(s.queryNVIDIA(ctx)) != 0 {
						t.Fatalf("expected one reading then a failure on launch %d", i+1)
					}
				}
				if len(s.queryNVIDIA(ctx)) != 0 || starts != sourceFailureLimit {
					t.Fatalf("breaker allowed %d launches", starts)
				}
				time.Sleep(sourceRetryInterval) //nolint:forbidigo // Advance the synctest clock.
				for i := range 2 {
					if len(s.queryNVIDIA(ctx)) != 1 || starts != sourceFailureLimit+1 {
						t.Fatalf("expected reading %d from the same reader after backoff, starts = %d", i+1, starts)
					}
				}
			})
		})
	}
}

// A driver reset between samples should not cost the next reading. A reader
// that exits after every reading must not turn back into a launch every tick.
func TestNVIDIAWSLReaderExits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tree := newProcTree(t)
		tree.write("dxg", "")
		s := newTestSampler(t, tree, nil, Options{Now: time.Now})
		exit := make(chan struct{})
		starts := 0
		s.runNVIDIALoop = func(ctx context.Context, _ time.Duration, compat bool, out io.Writer) error {
			starts++
			row := "1, 0, GPU-A, , 71, 63, 12, 812, 8192\n"
			if compat {
				row = nvidiaSMIOutput
			}
			if _, err := io.WriteString(out, row); err != nil {
				return err
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-exit:
				return errors.New("driver reset")
			}
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		for i := range sourceFailureLimit {
			if got := len(s.queryNVIDIA(ctx)); got != 1+i%2 {
				t.Fatalf("expected the other stream after each exit, pass %d got %d GPUs", i, got)
			}
			exit <- struct{}{}
			synctest.Wait()
		}
		for range 3 {
			if len(s.queryNVIDIA(ctx)) != 0 || starts != sourceFailureLimit {
				t.Fatalf("continually restarting a broken reader: %d starts", starts)
			}
		}
		s.RetrySources()
		if len(s.queryNVIDIA(ctx)) != 1 || starts != sourceFailureLimit+1 {
			t.Fatal("re-probe did not recover the source")
		}
	})
}
