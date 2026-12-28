package abs

import (
	"context"
)

// fakeProgressStore is a minimal in-memory ProgressStore for the play
// resume tests. It returns a fixed row on GetProgress; other methods are
// no-ops sufficient to satisfy the interface.
type fakeProgressStore struct {
	ProgressStore

	row    *ProgressRow
	getErr error
}

func (f *fakeProgressStore) GetProgress(_ context.Context, _, _, _ string) (*ProgressRow, error) {
	return f.row, f.getErr
}
func (f *fakeProgressStore) ResolveProgressID(_ context.Context, _, _, _ string) (string, error) {
	return "", nil
}
func (f *fakeProgressStore) ListSeriesHiddenFromContinue(_ context.Context, _, _ string) ([]string, error) {
	return nil, nil
}
