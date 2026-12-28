package nodemetrics

import (
	"bufio"
	"context"
	"io"
	"os/exec"
	"slices"
	"strconv"
	"sync"
	"time"
)

// nvidiaSettle is how long a new reader's first listing gets to finish after
// its first row: nvidia-smi prints one row per card.
const nvidiaSettle = 100 * time.Millisecond

// runNVIDIALoop prints a listing every interval until ctx ends. On WSL the
// kernel logs an error each time nvidia-smi starts, even though the query
// succeeds, so one process answers every pass.
func runNVIDIALoop(ctx context.Context, interval time.Duration, out io.Writer) error {
	cmd := exec.CommandContext(ctx, "nvidia-smi", //nolint:gosec // G204: fixed fields and a numeric interval.
		"--query-gpu="+nvidiaSMIFields, "--format=csv,noheader,nounits",
		"--loop-ms="+strconv.FormatInt(interval.Milliseconds(), 10))
	cmd.Stdout = out
	cmd.WaitDelay = nvidiaSMITimeout
	return runNVIDIAChild(cmd)
}

// nvidiaLoop is one running nvidia-smi and the latest row it printed per card.
type nvidiaLoop struct {
	interval time.Duration
	cancel   context.CancelFunc
	first    chan struct{} // closed at the first row
	done     chan struct{} // closed once the process is reaped and its rows are stored
	err      error         // readable after done

	// Only the sampling goroutine touches these.
	stopping bool
	working  bool // it had current rows when it was stopped

	mu       sync.Mutex
	rows     map[int]nvidiaRow
	repeated bool // some card has answered twice
}

type nvidiaRow struct {
	gpu nvidiaGPU
	at  time.Time
}

func (s *Sampler) startNVIDIALoop(ctx context.Context, interval time.Duration) *nvidiaLoop {
	ctx, cancel := context.WithCancel(ctx)
	loop := &nvidiaLoop{
		interval: interval, cancel: cancel, rows: map[int]nvidiaRow{},
		first: make(chan struct{}), done: make(chan struct{}),
	}
	reader, writer := io.Pipe()
	scanned := make(chan struct{})
	go func() {
		defer close(loop.done)
		defer cancel()
		loop.err = s.runNVIDIALoop(ctx, interval, writer)
		_ = writer.Close()
		<-scanned
	}()
	go func() {
		defer close(scanned)
		scanner := bufio.NewScanner(reader)
		for scanner.Scan() {
			loop.add(parseNVIDIASMI(scanner.Bytes()))
		}
		_ = reader.CloseWithError(scanner.Err())
	}()
	return loop
}

func (l *nvidiaLoop) add(gpus []nvidiaGPU) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, gpu := range gpus {
		if gpu.blank() {
			continue // A new process may still read a card this one has lost.
		}
		if len(l.rows) == 0 {
			close(l.first)
		}
		_, seen := l.rows[gpu.Index]
		l.repeated = l.repeated || seen
		l.rows[gpu.Index] = nvidiaRow{gpu: gpu, at: time.Now()}
	}
}

// current returns the cards that answered recently. The reader and the sampler
// keep separate clocks, so a row can be a whole interval old in normal use. Two
// intervals without one means that card, or the reader, has stopped.
func (l *nvidiaLoop) current() (gpus []nvidiaGPU, repeated bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, row := range l.rows {
		if time.Since(row.at) < 2*l.interval {
			gpus = append(gpus, row.gpu)
		}
	}
	slices.SortFunc(gpus, func(a, b nvidiaGPU) int { return a.Index - b.Index })
	return gpus, l.repeated
}

// queryNVIDIALoop answers a pass from the running reader, starting one when
// there is none, the sampling rate changed or an operator re-probed. The
// breaker gates starts, except to replace a working reader. Only a reader that
// answers twice counts as a success, so one that keeps dying or hanging after
// its first row still backs off.
func (s *Sampler) queryNVIDIALoop(ctx context.Context) []nvidiaGPU {
	now := s.now()
	deadline := time.After(nvidiaSMITimeout)
	reprobed := s.restartNVIDIA.Swap(false)
	replacing := false // a working reader needs no permission to be replaced
	if loop := s.nvidiaLoop; loop != nil {
		select {
		case <-loop.done:
			s.nvidiaLoop = nil
			if !loop.stopping {
				s.nvidiaBreaker.failed(now, loop.err)
			}
		default:
			if loop.stopping {
				// A wedged driver can keep a killed process around. Never
				// start a second one beside it, and wait for it only once.
				return nil
			}
			gpus, repeated := loop.current()
			if len(gpus) == 0 {
				s.nvidiaBreaker.failed(now, errNoNVIDIARows)
			} else if loop.interval == s.sampleInterval() && !reprobed {
				if repeated {
					s.nvidiaBreaker.succeeded()
				}
				return gpus
			}
			loop.working = len(gpus) > 0
			loop.stopping = true
			loop.cancel()
			select {
			case <-loop.done:
				s.nvidiaLoop = nil
			case <-deadline:
				return nil
			}
		}
		replacing = loop.working
	}
	if !replacing && !s.nvidiaBreaker.allow(now) {
		return nil
	}
	loop := s.startNVIDIALoop(ctx, s.sampleInterval())
	s.nvidiaLoop = loop
	select {
	case <-loop.first:
		select {
		case <-loop.done:
		case <-time.After(nvidiaSettle):
		}
	case <-loop.done:
	case <-deadline:
	}
	gpus, _ := loop.current()
	return gpus
}
