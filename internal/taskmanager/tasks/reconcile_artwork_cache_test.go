package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/metadata"
)

type fakeSettingsStore struct {
	values map[string]string
	getErr error
}

func (f *fakeSettingsStore) Get(_ context.Context, key string) (string, error) {
	if f.getErr != nil {
		return "", f.getErr
	}
	return f.values[key], nil
}

func (f *fakeSettingsStore) GetMany(_ context.Context, keys ...string) (map[string]string, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	out := make(map[string]string, len(keys))
	for _, key := range keys {
		if value, ok := f.values[key]; ok {
			out[key] = value
		}
	}
	return out, nil
}

func (f *fakeSettingsStore) Set(_ context.Context, key, value string) error {
	if f.values == nil {
		f.values = map[string]string{}
	}
	f.values[key] = value
	return nil
}

func (f *fakeSettingsStore) UpdateAtomic(_ context.Context, update func(map[string]string) (map[string]string, error)) error {
	writes, err := update(f.values)
	if err != nil {
		return err
	}
	for key, value := range writes {
		f.values[key] = value
	}
	return nil
}

type fakeReconcileRunner struct {
	stats metadata.ArtworkReconcileStats
	err   error
	runs  int
}

type blockingReconcileRunner struct {
	entered chan struct{}
	resume  chan struct{}
}

func (r *blockingReconcileRunner) Run(ctx context.Context, _ func(float64, string)) (metadata.ArtworkReconcileStats, error) {
	close(r.entered)
	select {
	case <-r.resume:
		return metadata.ArtworkReconcileStats{Mode: metadata.ArtworkReconcileModeVerify}, nil
	case <-ctx.Done():
		return metadata.ArtworkReconcileStats{}, ctx.Err()
	}
}

func (f *fakeReconcileRunner) Run(context.Context, func(float64, string)) (metadata.ArtworkReconcileStats, error) {
	f.runs++
	return f.stats, f.err
}

type fakeBrandingReconciler struct {
	checked int
	cleared int
	err     error
}

func (f *fakeBrandingReconciler) ReconcileMissingAssets(context.Context) (int, int, error) {
	return f.checked, f.cleared, f.err
}

type fakeProgress struct {
	lastMessage string
	resultData  json.RawMessage
}

func (f *fakeProgress) Report(_ float64, message string)   { f.lastMessage = message }
func (f *fakeProgress) SetResultData(data json.RawMessage) { f.resultData = data }

func TestReconcileArtworkCachePreservesTransitionCommitDuringSweep(t *testing.T) {
	store := &fakeSettingsStore{values: map[string]string{
		ArtworkStorageIdentityKey:            "old",
		ArtworkStorageReconcileCheckpointKey: "manual-checkpoint",
	}}
	runner := &blockingReconcileRunner{entered: make(chan struct{}), resume: make(chan struct{})}
	task := NewReconcileArtworkCacheTask(runner, store, nil, "old")
	done := make(chan error, 1)
	go func() { done <- task.Execute(t.Context(), &fakeProgress{}) }()

	select {
	case <-runner.entered:
	case <-t.Context().Done():
		t.Fatal("manual reconcile did not start")
	}
	// A concurrent settings update changes the storage identity and
	// checkpoint while the manual sweep is running. The stale task must
	// preserve both when its sweep finishes.
	if err := store.UpdateAtomic(t.Context(), func(map[string]string) (map[string]string, error) {
		return map[string]string{
			ArtworkStorageIdentityKey:            "new",
			ArtworkStorageReconcileCheckpointKey: "transition-checkpoint",
		}, nil
	}); err != nil {
		t.Fatal(err)
	}
	close(runner.resume)
	select {
	case err := <-done:
		if !errors.Is(err, ErrArtworkReconcileIdentityChanged) {
			t.Fatalf("manual reconcile after transition commit = %v, want identity changed", err)
		}
	case <-t.Context().Done():
		t.Fatal("manual reconcile did not finish")
	}
	if got := store.values[ArtworkStorageIdentityKey]; got != "new" {
		t.Fatalf("storage identity = %q, want committed target", got)
	}
	if got := store.values[ArtworkStorageReconcileCheckpointKey]; got != "transition-checkpoint" {
		t.Fatalf("recovery checkpoint = %q, want committed transition checkpoint", got)
	}
}

func TestReconcileArtworkCacheExecuteDoesNotCertifyOnSweepErrors(t *testing.T) {
	// Rows skipped on storage errors were never verified, so the sweep did
	// not fully cover the catalog: the fingerprint must stay stale so the
	// next startup retries.
	store := &fakeSettingsStore{values: map[string]string{ArtworkStorageIdentityKey: "old"}}
	runner := &fakeReconcileRunner{stats: metadata.ArtworkReconcileStats{
		Mode: "verify", Verified: 10, Errors: 3, SweepErrors: 3,
	}}
	branding := &fakeBrandingReconciler{checked: 4}
	task := NewReconcileArtworkCacheTask(runner, store, branding, "new")
	if err := task.Execute(context.Background(), &fakeProgress{}); err == nil {
		t.Fatal("Execute with sweep errors returned nil error")
	}
	if got := store.values[ArtworkStorageIdentityKey]; got != "old" {
		t.Fatalf("fingerprint after sweep errors = %q, want unchanged %q", got, "old")
	}
}
