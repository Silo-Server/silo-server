package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/autoscan"
	"github.com/Silo-Server/silo-server/internal/scanqueue"
	"github.com/Silo-Server/silo-server/internal/taskmanager"
)

type fakeScanRunPruner struct {
	calls   int
	cutoffs scanqueue.PruneCutoffs
	result  scanqueue.PruneResult
}

func (f *fakeScanRunPruner) PruneFinished(_ context.Context, cutoffs scanqueue.PruneCutoffs, _, _ int) (scanqueue.PruneResult, error) {
	f.calls++
	f.cutoffs = cutoffs
	return f.result, nil
}

func TestScanRunCleanupTaskUsesBothRetentionSettings(t *testing.T) {
	store := &fakeSettingsStore{values: map[string]string{
		taskmanager.SettingKeyHistoryRetentionDays: "7",
		autoscan.SettingKeyEventsRetentionDays:     "90",
	}}
	pruner := &fakeScanRunPruner{result: scanqueue.PruneResult{Deleted: 100000, LimitReached: true}}
	progress := &taskHistoryCleanupProgress{}

	before := time.Now().UTC()
	if err := NewScanRunCleanupTask(pruner, store).Execute(context.Background(), progress); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	after := time.Now().UTC()
	within := func(name string, got time.Time, days int) {
		t.Helper()
		if got.Before(before.AddDate(0, 0, -days)) || got.After(after.AddDate(0, 0, -days)) {
			t.Fatalf("%s cutoff = %v, want %d days back", name, got, days)
		}
	}
	within("other", pruner.cutoffs.Other, 7)
	within("autoscan", pruner.cutoffs.Autoscan, 90)
	var result taskmanager.HistoryPruneResult
	if err := json.Unmarshal(progress.result, &result); err != nil {
		t.Fatalf("unmarshal result data: %v", err)
	}
	if result.Deleted != 100000 || !result.LimitReached {
		t.Fatalf("result = %#v, want 100000 deleted with the limit reached", result)
	}
}

func TestScanRunCleanupTaskSkipsWhenARetentionSettingIsUnreadable(t *testing.T) {
	readErr := errors.New("settings unavailable")
	store := &fakeSettingsStore{values: map[string]string{}, getErr: readErr}
	pruner := &fakeScanRunPruner{}

	err := NewScanRunCleanupTask(pruner, store).Execute(context.Background(), &taskHistoryCleanupProgress{})

	if !errors.Is(err, readErr) {
		t.Fatalf("Execute() error = %v, want the read error", err)
	}
	if pruner.calls != 0 {
		t.Fatalf("pruned %d times, want none: a default window could be shorter than the admin's", pruner.calls)
	}
}
