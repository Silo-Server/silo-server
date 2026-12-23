package nodemetrics

import (
	"bufio"
	"context"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// WSL's dxg driver can log a kernel error each time nvidia-smi starts,
// even when the query succeeds. Reuse it until the sampling rate changes.
// The extra count column delimits multi-GPU readings in headerless CSV.
func runNVIDIALoop(ctx context.Context, interval time.Duration, compat bool, out io.Writer) error {
	fields := "count," + nvidiaSMIFields
	delay := "--loop-ms=" + strconv.FormatInt(max(1, interval.Milliseconds()), 10)
	if compat {
		fields = nvidiaSMIFields
		if interval%time.Second == 0 {
			delay = "--loop=" + strconv.FormatInt(int64(interval/time.Second), 10)
		}
	}
	cmd := exec.CommandContext(ctx, "nvidia-smi", //nolint:gosec // G204: fixed fields and a numeric interval.
		"--query-gpu="+fields, "--format=csv,noheader,nounits", delay)
	cmd.Stdout = out
	cmd.WaitDelay = nvidiaSMITimeout
	return runNVIDIAChild(cmd)
}

type nvidiaReading struct {
	at       time.Time
	gpus     []nvidiaGPU
	expected int
	complete bool
}

type nvidiaLoop struct {
	interval time.Duration
	compat   bool
	cancel   context.CancelFunc
	latest   chan nvidiaReading
	done     chan struct{}
	err      error // readable after latest closes

	// Only the sampling goroutine touches these.
	lastRead time.Time
	stopping bool
}

// The process belongs to the sampler. Only waiting for the next reading
// uses the short query deadline.
func (s *Sampler) startNVIDIALoop(ctx context.Context, interval time.Duration) *nvidiaLoop {
	ctx, cancel := context.WithCancel(ctx)
	loop := &nvidiaLoop{
		interval: interval, compat: s.nvidiaCompat, cancel: cancel,
		latest: make(chan nvidiaReading, 1), done: make(chan struct{}),
	}
	reader, writer := io.Pipe()
	scanned := make(chan struct{})
	go func() {
		defer cancel()
		loop.err = s.runNVIDIALoop(ctx, interval, loop.compat, writer)
		_ = writer.Close()
		// EOF can produce a final row. Let the scanner publish it before
		// ending the stream, so a receiver drains it before seeing the exit.
		<-scanned
		close(loop.latest)
		close(loop.done)
	}()
	go func() {
		defer close(scanned)
		defer cancel()
		loop.scan(reader)
		_ = reader.Close()
	}()
	return loop
}

// Allow a short gap for extra rows when the driver omits the GPU count
// or a reader is waiting for the sampler to wake from idle.
const nvidiaRowGrace = 100 * time.Millisecond

func (loop *nvidiaLoop) fresh(reading nvidiaReading) bool {
	return reading.at.After(loop.lastRead) && time.Since(reading.at) < loop.interval
}

// Check the age at delivery too. A buffered row can expire while we wait
// for another GPU, and EOF can arrive before the grace period ends.
func (loop *nvidiaLoop) accept(ctx context.Context, reading nvidiaReading) []nvidiaGPU {
	if ctx.Err() != nil || !loop.fresh(reading) {
		return nil
	}
	loop.lastRead = reading.at
	return reading.gpus
}

func (s *Sampler) readNVIDIALoop(ctx, queryCtx context.Context) ([]nvidiaGPU, error) {
	loop := s.nvidiaLoop
	waking := !s.rest && s.Snapshot().resting
	var resume <-chan struct{}
	if s.rest {
		resume = s.resume
	}
	var partial nvidiaReading
	var flush <-chan time.Time
	for {
		select {
		case <-resume:
			// Finish the idle pass early, leaving the wake queued for
			// Start to rebaseline and take the requested active sample.
			resume = nil
			s.requestResume()
			waking = true
			if gpus := loop.accept(ctx, partial); gpus != nil {
				return gpus, nil
			}
		case <-queryCtx.Done():
			if gpus := loop.accept(ctx, partial); gpus != nil {
				return gpus, nil
			}
			loop.stopping = true
			loop.cancel()
			return nil, queryCtx.Err()
		case <-flush:
			if gpus := loop.accept(ctx, partial); gpus != nil {
				return gpus, nil
			}
		case reading, ok := <-loop.latest:
			if !ok {
				// Leave the exited reader for the next pass to count if
				// this one can still report a measurement.
				if gpus := loop.accept(ctx, partial); gpus != nil {
					return gpus, nil
				}
				s.nvidiaLoop = nil
				return nil, loop.err
			}
			if reading.complete {
				if gpus := loop.accept(ctx, reading); gpus != nil {
					return gpus, nil
				}
				continue
			}
			if loop.fresh(reading) {
				partial = reading
				// Wait for expected cards until the query deadline, leaving
				// time to publish buffered rows before they expire. On wake
				// Fresh has a shorter deadline, so keep the short grace.
				grace := min(nvidiaRowGrace, loop.interval/2)
				delay := grace
				if !waking && len(reading.gpus) < reading.expected {
					delay = max(grace, loop.interval-time.Since(reading.at)-grace)
				}
				flush = time.After(delay)
			}
		}
	}
}

// Drain stdout independently of the sampler. Each update extends the current
// listing without modifying previously published rows. A new pass starts a
// new slice, so a missing card never inherits a reading from the last pass.
func (loop *nvidiaLoop) scan(r io.Reader) {
	scanner := bufio.NewScanner(r)
	var batch nvidiaReading
	for scanner.Scan() {
		row := scanner.Text()
		count := 0
		if !loop.compat {
			var field string
			field, row, _ = strings.Cut(row, ",")
			count, _ = strconv.Atoi(strings.TrimSpace(field))
			if count < 1 {
				continue
			}
		}
		gpus := parseNVIDIASMI([]byte(row))
		if len(gpus) == 0 {
			continue // Driver events and malformed rows.
		}
		gpu := gpus[0]
		n := len(batch.gpus)
		if n == 0 || batch.complete || gpu.Index <= batch.gpus[n-1].Index || time.Since(batch.at) >= loop.interval {
			// The compatibility command omits the count. Use the size
			// of the previous listing, including rows that arrived after
			// it was sampled, without reusing any of its measurements.
			expected := count
			if loop.compat {
				expected = n
			}
			batch = nvidiaReading{at: time.Now(), expected: expected}
		}
		batch.gpus = append(batch.gpus, gpu)
		batch.complete = len(batch.gpus) == count
		select {
		case <-loop.latest:
		default:
		}
		loop.latest <- batch
	}
}
