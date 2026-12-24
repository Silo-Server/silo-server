package tasks

import (
	"context"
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
}

func (f *fakeScanRunPruner) PruneFinished(_ context.Context, cutoffs scanqueue.PruneCutoffs, _, _ int) (scanqueue.PruneResult, error) {
	f.calls++
	f.cutoffs = cutoffs
	return scanqueue.PruneResult{}, nil
}

func TestScanRunCleanupTaskUsesBothRetentionSettings(t *testing.T) {
	store := &fakeSettingsStore{values: map[string]string{
		taskmanager.SettingKeyHistoryRetentionDays: "7",
		autoscan.SettingKeyEventsRetentionDays:     "90",
	}}
	pruner := &fakeScanRunPruner{}
	now := time.Now().UTC()
	if err := NewScanRunCleanupTask(pruner, store).Execute(context.Background(), &taskHistoryCleanupProgress{}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if days := now.Sub(pruner.cutoffs.Other).Round(time.Hour).Hours() / 24; days != 7 {
		t.Errorf("other cutoff is %v days back, want 7", days)
	}
	if days := now.Sub(pruner.cutoffs.Autoscan).Round(time.Hour).Hours() / 24; days != 90 {
		t.Errorf("autoscan cutoff is %v days back, want 90", days)
	}
}

func TestScanRunCleanupTaskSkipsWhenARetentionSettingIsUnreadable(t *testing.T) {
	readErr := errors.New("settings unavailable")
	pruner := &fakeScanRunPruner{}
	err := NewScanRunCleanupTask(pruner, &fakeSettingsStore{getErr: readErr}).Execute(context.Background(), &taskHistoryCleanupProgress{})
	if !errors.Is(err, readErr) || pruner.calls != 0 {
		t.Fatalf("Execute() = %v after %d prunes, want the read error and none: the default could be shorter than the admin's window", err, pruner.calls)
	}
}
