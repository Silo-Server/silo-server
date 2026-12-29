package scanbench

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/Silo-Server/silo-server/internal/libraryingest"
	"github.com/Silo-Server/silo-server/internal/taskmanager/tasks"
)

// A second server is another process of this binary on the same database, with
// its own connections, plugins and memory, as in a cluster. The run tells it
// what to do over its standard input, one JSON line per command, and it answers
// each with a line.

// What the second server does while the first one scans.
const (
	// SecondMatches runs the match task, as every server of a cluster does.
	SecondMatches = "match"
	// SecondScans scans the TV library while the first server scans the movies.
	SecondScans = "scan"
)

// The pause between two runs of the match task. A server waits 30 seconds, and
// a small library would be finished before the first. The parity check wants
// both servers to match as much as possible at the same time.
const (
	matchTaskEvery       = time.Second
	matchTaskEveryParity = 50 * time.Millisecond
)

type secondSetup struct {
	Config      PipelineConfig      `json:"config"`
	Database    string              `json:"database"`
	WorkDir     string              `json:"work_dir"`
	CatalogPath string              `json:"catalog_path"`
	Roots       map[string][]string `json:"roots"`
}

type secondCommand struct {
	Do    string `json:"do"`
	Kind  string `json:"kind,omitempty"`
	Scope string `json:"scope,omitempty"`
}

const (
	secondStart  = "start"  // measuring
	secondStop   = "stop"   // measuring; answers with the cost
	secondIngest = "ingest" // scan one library or folder
	secondTask   = "task"   // run the match task until told to rest
	secondRest   = "rest"   // finish what the match task has claimed
	secondQuiet  = "quiet"  // answers when nothing is left to do
	secondReload = "reload" // the providers' catalog has changed
	secondForget = "forget" // empty the plugins' caches
)

type secondAnswer struct {
	Error    string                `json:"error,omitempty"`
	Ingested *libraryingest.Result `json:"ingested,omitempty"`
	Matched  int                   `json:"matched,omitempty"` // files the match task handled
	LastUsed time.Time             `json:"last_used,omitzero"`
	Cost     *serverCost           `json:"cost,omitempty"`
	Warnings map[string]int64      `json:"warnings,omitempty"` // since the server started
}

// secondServer is the first server's side of the conversation.
type secondServer struct {
	mu   sync.Mutex
	cmd  *exec.Cmd
	in   io.WriteCloser
	to   *json.Encoder
	from *json.Decoder
	log  bytes.Buffer
}

// startSecondServer starts it and waits until it can scan.
func startSecondServer(ctx context.Context, setup secondSetup) (_ *secondServer, err error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	s := &secondServer{cmd: gentleCommand(ctx, self, "second-server")}
	s.cmd.Stderr = &s.log
	if s.in, err = s.cmd.StdinPipe(); err != nil {
		return nil, err
	}
	out, err := s.cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	s.to, s.from = json.NewEncoder(s.in), json.NewDecoder(out)
	if err := s.cmd.Start(); err != nil {
		return nil, err
	}
	if err := s.to.Encode(setup); err != nil {
		return nil, errors.Join(err, s.stop())
	}
	if _, err := s.answer(); err != nil {
		return nil, errors.Join(err, s.stop())
	}
	return s, nil
}

// ask sends a command and waits for the answer. When ctx ends first, the second
// server is interrupted: it gives up what it does and answers with an error.
func (s *secondServer) ask(ctx context.Context, command secondCommand) (*secondAnswer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	answered := context.AfterFunc(ctx, func() { _ = s.cmd.Process.Signal(os.Interrupt) })
	defer answered()
	if err := s.to.Encode(command); err != nil {
		return nil, s.failed(command.Do, err)
	}
	answer, err := s.answer()
	if err != nil {
		return nil, s.failed(command.Do, err)
	}
	return answer, nil
}

func (s *secondServer) answer() (*secondAnswer, error) {
	answer := new(secondAnswer)
	if err := s.from.Decode(answer); err != nil {
		return nil, err
	}
	if answer.Error != "" {
		return nil, errors.New(answer.Error)
	}
	return answer, nil
}

func (s *secondServer) failed(what string, err error) error {
	return fmt.Errorf("the second server, asked to %s: %w", what, err)
}

// stop ends the second server, which leaves when its input closes. What it
// printed explains a failure.
func (s *secondServer) stop() error {
	if s == nil {
		return nil
	}
	const leavingTakes = 20 * time.Second
	defer time.AfterFunc(leavingTakes, func() { _ = s.cmd.Process.Kill() }).Stop()
	err := s.in.Close()
	if waitErr := s.cmd.Wait(); waitErr != nil {
		return fmt.Errorf("the second server: %w\n%s", waitErr, lastLines(s.log.Bytes(), 5))
	}
	return err
}

// RunSecondServer is the second server's side. It returns when in ends.
func RunSecondServer(ctx context.Context, in io.Reader, out io.Writer) error {
	warnings, restoreLog := countWarnings()
	defer restoreLog()
	from, to := json.NewDecoder(in), json.NewEncoder(out)
	var setup secondSetup
	if err := from.Decode(&setup); err != nil {
		return err
	}
	setup.Config.JoinDatabase, setup.Config.Browse = setup.Database, false // The first server has the viewer.
	b, err := newBench(ctx, setup.Config, setup.WorkDir, setup.CatalogPath, setup.Roots)
	if err != nil {
		return err
	}
	defer b.close()
	second := &secondWorker{bench: b, warnings: warnings}
	defer func() { _, _ = second.rest() }()
	if err := to.Encode(secondAnswer{}); err != nil {
		return err
	}
	for {
		var command secondCommand
		if err := from.Decode(&command); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		answer, err := second.do(ctx, command)
		if err != nil {
			answer = &secondAnswer{Error: err.Error()}
		}
		if err := to.Encode(answer); err != nil {
			return err
		}
	}
}

type secondWorker struct {
	bench    *bench
	warnings *warningCounts
	meter    *serverMeter
	pool     *poolWatch
	task     *matchTask // nil while it rests
}

func (w *secondWorker) do(ctx context.Context, command secondCommand) (*secondAnswer, error) {
	answer := new(secondAnswer)
	var err error
	switch command.Do {
	case secondStart:
		err = w.startMeasuring(ctx)
	case secondStop:
		answer.Cost, err = w.stopMeasuring(ctx)
		answer.Warnings = w.warnings.snapshot()
	case secondIngest:
		answer.Ingested, err = w.bench.ingest(ctx, command.Kind, command.Scope)
	case secondTask:
		w.task = startMatchTask(ctx, w.bench)
	case secondRest:
		answer.Matched, err = w.rest()
	case secondQuiet:
		answer.LastUsed, err = w.bench.waitQuiet(ctx)
	case secondReload:
		err = w.bench.plugins.reload(ctx)
	case secondForget:
		err = w.bench.plugins.forget(ctx)
	default:
		err = fmt.Errorf("unknown command %q", command.Do)
	}
	return answer, err
}

func (w *secondWorker) startMeasuring(ctx context.Context) error {
	if err := flushStatistics(ctx, w.bench.pool); err != nil {
		return err
	}
	var err error
	if w.pool, err = w.bench.watchPool(ctx, 0); err != nil {
		return err
	}
	w.meter, err = startServerMeter(ctx, w.bench)
	return err
}

func (w *secondWorker) stopMeasuring(ctx context.Context) (*serverCost, error) {
	cost, err := w.meter.stop(ctx)
	if err != nil {
		return nil, err
	}
	if cost.Pool, err = w.pool.stop(); err != nil {
		return nil, err
	}
	return cost, flushStatistics(ctx, w.bench.pool)
}

func (w *secondWorker) rest() (int, error) {
	if w.task == nil {
		return 0, nil
	}
	task := w.task
	w.task = nil
	return task.rest()
}

// matchTask runs the server's match task over and over, as its trigger does.
type matchTask struct {
	stop    chan struct{}
	done    sync.WaitGroup
	matched int
	err     error
}

// Report adds up the files of the runs that ended.
func (t *matchTask) Report(percent float64, message string) {
	var files int
	if n, _ := fmt.Sscanf(message, "Processed %d files", &files); n == 1 && percent == 100 {
		t.matched += files
	}
}

func (t *matchTask) SetResultData(json.RawMessage) {}

func startMatchTask(ctx context.Context, b *bench) *matchTask {
	t := &matchTask{stop: make(chan struct{})}
	task := tasks.NewMatchMediaTask(b.matcher)
	ctx = context.WithValue(ctx, phaseKey{}, "match task")
	t.done.Go(func() {
		for {
			select {
			case <-t.stop:
				return
			case <-time.After(cmp.Or(b.cfg.MatchTaskEvery, matchTaskEvery)):
			}
			due, err := task.ShouldRun(ctx)
			if err == nil && due {
				err = task.Execute(ctx, t)
			}
			if err != nil {
				t.err = err
				return
			}
		}
	})
	return t
}

func (t *matchTask) rest() (int, error) {
	close(t.stop)
	t.done.Wait()
	return t.matched, t.err
}

// scanTogether runs one operation of a pass on both servers. It returns what
// the scans did and when the last title was matched.
func (b *bench) scanTogether(whole context.Context, kinds, scopes []string) ([]*libraryingest.Result, time.Time, error) {
	results := make([]*libraryingest.Result, len(kinds))
	matching := b.second != nil && b.cfg.SecondServer == SecondMatches
	if matching {
		if _, err := b.second.ask(whole, secondCommand{Do: secondTask}); err != nil {
			return nil, time.Time{}, err
		}
	}
	scans, ctx := errgroup.WithContext(whole) // A scan that fails stops the other.
	for i, kind := range kinds {
		scans.Go(func() (err error) {
			if i == 0 {
				results[i], err = b.ingest(ctx, kind, scopes[i])
				return err
			}
			answer, err := b.second.ask(ctx, secondCommand{Do: secondIngest, Kind: kind, Scope: scopes[i]})
			if err == nil {
				results[i] = answer.Ingested
			}
			return err
		})
	}
	if err := scans.Wait(); err != nil || !matching {
		return results, time.Now(), err
	}
	answer, err := b.second.ask(whole, secondCommand{Do: secondRest})
	if err == nil {
		b.secondMatched += answer.Matched
	}
	return results, time.Now(), err
}

// waitAllQuiet waits until neither server has anything left to do.
func (b *bench) waitAllQuiet(ctx context.Context) (time.Time, error) {
	last, err := b.waitQuiet(ctx)
	if err != nil || b.second == nil {
		return last, err
	}
	answer, err := b.second.ask(ctx, secondCommand{Do: secondQuiet})
	if err == nil && answer.LastUsed.After(last) {
		last = answer.LastUsed
	}
	return last, err
}
