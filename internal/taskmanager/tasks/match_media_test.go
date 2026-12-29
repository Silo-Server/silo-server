package tasks

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

type endlessMatcher struct{ batches int }

func (m *endlessMatcher) HasWork(context.Context) (bool, error) { return true, nil }

func (m *endlessMatcher) ProcessBatch(context.Context) (int, bool, error) {
	m.batches++
	time.Sleep(3 * time.Minute)     //nolint:forbidigo // synctest's fake clock
	return 500, m.batches < 20, nil // Ends a run that ignores its limit.
}

// A queue that is filled as fast as it is emptied must not keep one run going
// for good.
func TestMatchMediaTaskEndsWhileThereIsWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		matcher := &endlessMatcher{}
		if err := NewMatchMediaTask(matcher).Execute(t.Context(), noopProgressReporter{}); err != nil {
			t.Fatal(err)
		}
		if matcher.batches != 4 {
			t.Errorf("ran %d batches of 3 minutes, want 4", matcher.batches)
		}
	})
}
