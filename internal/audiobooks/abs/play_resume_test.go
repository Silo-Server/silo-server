package abs

import (
	"context"
)

// fakeProgressStore is a minimal in-memory ProgressStore for the play
// resume tests. It returns a fixed row on GetProgress; other methods are
// no-ops sufficient to satisfy the interface.
type fakeProgressStore struct {
	row    *ProgressRow
	getErr error
}

func (f *fakeProgressStore) GetProgress(_ context.Context, _, _, _ string) (*ProgressRow, error) {
	return f.row, f.getErr
}
func (f *fakeProgressStore) ListProgressForAudiobooks(_ context.Context, _, _ string, _ int) ([]ProgressRow, error) {
	return nil, nil
}
func (f *fakeProgressStore) ApplyProgress(_ context.Context, _ ProgressPatch) (*ProgressRow, error) {
	return nil, nil
}
func (f *fakeProgressStore) ResolveProgressID(_ context.Context, _, _, _ string) (string, error) {
	return "", nil
}
func (f *fakeProgressStore) SetSeriesHiddenFromContinue(_ context.Context, _, _, _ string, _ bool) (bool, error) {
	return false, nil
}
func (f *fakeProgressStore) ListSeriesHiddenFromContinue(_ context.Context, _, _ string) ([]string, error) {
	return nil, nil
}
func (f *fakeProgressStore) SetHideFromContinue(_ context.Context, _, _, _ string, _ bool) error {
	return nil
}
func (f *fakeProgressStore) DeleteProgress(_ context.Context, _, _, _ string) error {
	return nil
}
