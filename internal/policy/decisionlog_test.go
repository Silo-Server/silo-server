package policy

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/partman"
)

func TestDecisionLoggerDropsWhenBufferFull(t *testing.T) {
	logger := newDecisionLogger(nil, "node-a", WithDecisionLogBufferSize(1))

	logger.Log(testDecisionEntry())
	logger.Log(testDecisionEntry())

	if got := logger.DroppedCount(); got != 1 {
		t.Fatalf("DroppedCount() = %d, want 1", got)
	}
}

func TestDecisionLoggerDenialsAndErrorsBypassScopeSampling(t *testing.T) {
	logger := newDecisionLogger(nil, "node-a", WithDecisionLogBufferSize(10))
	logger.SetScopeSampleRate(100)
	denied := false

	logger.Log(Entry{DecisionName: DecisionScope, Allowed: &denied, InputDigest: "digest"})
	logger.Log(Entry{DecisionName: DecisionScope, Error: "boom", InputDigest: "digest"})

	if got := len(logger.ch); got != 2 {
		t.Fatalf("buffered entries = %d, want 2", got)
	}
}

func testDecisionEntry() Entry {
	return Entry{
		DecisionName:     DecisionName("silo.permission.decision"),
		PolicyGeneration: 1,
		EvalTimeNS:       100,
		InputDigest:      "digest",
	}
}

type fakeDecisionLogPartitions struct {
	ensureErr      error
	dropErr        error
	defaultDeleted int64
}

func (f fakeDecisionLogPartitions) EnsureFuturePartitions(context.Context) error { return f.ensureErr }

func (f fakeDecisionLogPartitions) DropExpiredPartitions(context.Context, time.Time) ([]string, error) {
	return nil, f.dropErr
}

func (f fakeDecisionLogPartitions) DeleteExpiredRowsFromDefault(context.Context, time.Time) (int64, error) {
	return f.defaultDeleted, nil
}

func TestCleanupDecisionLogsOnceAfterAPartitionError(t *testing.T) {
	broken := errors.New("partition statement failed")
	busy := fmt.Errorf("partition p: %w", partman.ErrPartitionBusy)
	for _, tc := range []struct {
		name      string
		ensureErr error
		dropErr   error
		want      error
	}{
		// A busy table is retried later; the row deletes still prune this run.
		{"busy drop", nil, busy, nil},
		{"other drop error", nil, broken, broken},
		{"busy create", busy, nil, nil},
		{"other create error", broken, nil, broken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The row-delete fallback must not drop the default partition's count.
			deleted, err := CleanupDecisionLogsOnce(t.Context(), nil, nil, fakeDecisionLogPartitions{ensureErr: tc.ensureErr, dropErr: tc.dropErr, defaultDeleted: 3})
			if !errors.Is(err, tc.want) || deleted != 3 {
				t.Fatalf("got %d rows, %v; want 3 rows, %v", deleted, err, tc.want)
			}
		})
	}
}
