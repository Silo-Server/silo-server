package database

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/pressly/goose/v3"
)

type fakeMigrationStepper struct {
	statuses []*goose.MigrationStatus
	// steps are returned by successive ApplyVersion calls.
	steps    []fakeMigrationStep
	calls    int
	versions []int64
}

type fakeMigrationStep struct {
	result *goose.MigrationResult
	err    error
}

func (f *fakeMigrationStepper) Status(context.Context) ([]*goose.MigrationStatus, error) {
	return f.statuses, nil
}

func (f *fakeMigrationStepper) HasPending(context.Context) (bool, error) {
	for _, status := range f.statuses {
		if status != nil && status.State == goose.StatePending {
			return true, nil
		}
	}
	return false, nil
}

func (f *fakeMigrationStepper) ApplyVersion(_ context.Context, version int64, direction bool) (*goose.MigrationResult, error) {
	if !direction {
		panic("expected an up migration")
	}
	f.versions = append(f.versions, version)
	if f.calls >= len(f.steps) {
		f.calls++
		return nil, goose.ErrAlreadyApplied
	}
	step := f.steps[f.calls]
	f.calls++
	return step.result, step.err
}

// syncBuffer lets the heartbeat goroutine and the test share a log buffer.
type syncBuffer struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	writes chan string
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.writes != nil {
		select {
		case b.writes <- string(p):
		default:
		}
	}
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newMigrationTestLogger() (*slog.Logger, *syncBuffer) {
	var out syncBuffer
	return slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug})), &out
}

func source(version int64, name string) *goose.Source {
	return &goose.Source{Type: goose.TypeSQL, Path: "migrations/sql/" + name, Version: version}
}

func TestApplyMigrationsLoggedStopsWhenAnotherNodeFinished(t *testing.T) {
	first := source(501, "501_first.sql")
	second := source(502, "502_second.sql")
	stepper := &fakeMigrationStepper{
		statuses: []*goose.MigrationStatus{
			{Source: first, State: goose.StatePending},
			{Source: second, State: goose.StatePending},
		},
		steps: []fakeMigrationStep{
			{err: goose.ErrAlreadyApplied},
			{result: &goose.MigrationResult{Source: second}},
		},
	}
	logger, out := newMigrationTestLogger()
	if err := applyMigrationsLogged(t.Context(), stepper, logger, 0, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `msg="database migrations finished" applied=1`) {
		t.Fatalf("logs:\n%s", out.String())
	}
	if !slices.Equal(stepper.versions, []int64{501, 502}) {
		t.Fatalf("versions = %v, want [501 502]", stepper.versions)
	}
	if !strings.Contains(out.String(), `msg="database migration already applied" version=501`) ||
		!strings.Contains(out.String(), `msg="database migration applied" version=502`) {
		t.Fatalf("concurrent completion logged incorrectly:\n%s", out.String())
	}
}
