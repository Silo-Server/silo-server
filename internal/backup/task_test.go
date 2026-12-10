package backup

import (
	"context"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/taskmanager"
)

// TestAnyTimeCutoffCoversEveryBackupTime: on the night Antarctica/Troll moves
// from +00 to +02, the 04:00 slot comes 22 hours after the previous night's,
// so that slot must not count as covering tonight when backup.time can't be
// read; the readable path would back up.
func TestAnyTimeCutoffCoversEveryBackupTime(t *testing.T) {
	troll, err := time.LoadLocation("Antarctica/Troll")
	if err != nil {
		t.Skipf("time zone data: %v", err)
	}
	now := time.Date(2026, 3, 29, 4, 0, 30, 0, troll)
	_, previous := nightlySlot(now, "04:00", troll)
	if cutoff := anyTimeCutoff(now, troll); previous.After(cutoff) {
		t.Fatalf("anyTimeCutoff(%v) = %v; the previous night's slot %v must not cover tonight", now, cutoff, previous)
	}
}

// recordingScheduleManager is a ScheduleManager holding the backup task's
// triggers.
type recordingScheduleManager struct {
	triggers []taskmanager.TriggerConfig
	updates  int
}

func (m *recordingScheduleManager) GetTaskInfo(string) taskmanager.TaskInfo {
	return taskmanager.TaskInfo{Triggers: m.triggers}
}

func (m *recordingScheduleManager) UpdateTriggers(_ string, triggers []taskmanager.TriggerConfig) error {
	m.triggers = triggers
	m.updates++
	return nil
}

// TestSyncScheduleKeepsTheTriggerWhenBackupTimeIsUnreadable: a backup.time
// read that fails must not move the nightly trigger to the default 04:00.
func TestSyncScheduleKeepsTheTriggerWhenBackupTimeIsUnreadable(t *testing.T) {
	settings := &mapSettings{values: map[string]string{config.BackupTimeSettingKey: "22:00"}}
	mgr := &recordingScheduleManager{}
	svc := &Service{opts: Options{Settings: settings}}
	if err := svc.SyncSchedule(context.Background(), mgr); err != nil {
		t.Fatalf("SyncSchedule with a readable backup.time: %v", err)
	}
	want := scheduleFor("22:00")

	svc.opts.Settings = unreadableSettings{settings, config.BackupTimeSettingKey}
	if err := svc.SyncSchedule(context.Background(), mgr); err == nil {
		t.Error("SyncSchedule with an unreadable backup.time returned no error; the caller logs it")
	}
	if len(mgr.triggers) != 1 || mgr.triggers[0] != want[0] || mgr.updates != 1 {
		t.Fatalf("triggers after an unreadable backup.time = %+v (%d updates), want %+v left alone", mgr.triggers, mgr.updates, want)
	}
}

// TestSyncScheduleUsesTheDefaultForAnUnsetBackupTime: an unset backup.time
// still means the default.
func TestSyncScheduleUsesTheDefaultForAnUnsetBackupTime(t *testing.T) {
	mgr := &recordingScheduleManager{triggers: scheduleFor("22:00")}
	svc := &Service{opts: Options{Settings: &mapSettings{values: map[string]string{}}}}
	if err := svc.SyncSchedule(context.Background(), mgr); err != nil {
		t.Fatal(err)
	}
	if want := scheduleFor(config.DefaultBackupTime); len(mgr.triggers) != 1 || mgr.triggers[0] != want[0] {
		t.Fatalf("triggers for an unset backup.time = %+v, want %+v", mgr.triggers, want)
	}
}
