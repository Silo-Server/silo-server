package repository

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/taskmanager"
)

// A saved schedule reports when its triggers were saved, and saving it again
// moves that time; a task with no saved schedule reports none.
func TestPgTriggerRepositoryReportsWhenAScheduleWasSavedDB(t *testing.T) {
	pool := taskHistoryTestPool(t)
	ctx := context.Background()
	repo := NewPgTriggerRepository(pool)
	key := fmt.Sprintf("test_%s_%d", t.Name(), time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM task_triggers WHERE task_key = $1`, key)
		_, _ = pool.Exec(context.Background(), `DELETE FROM task_schedules WHERE task_key = $1`, key)
	})
	weekly := []taskmanager.TriggerConfig{{Type: taskmanager.TriggerTypeInterval, IntervalMs: int64(7 * 24 * time.Hour / time.Millisecond)}}

	if schedule, err := repo.GetSchedule(ctx, key); err != nil || !schedule.SavedAt.IsZero() {
		t.Fatalf("unsaved schedule = %+v, %v; want no saved time", schedule, err)
	}

	if _, err := repo.GetOrCreateTriggers(ctx, key, weekly); err != nil {
		t.Fatal(err)
	}
	firstSave := time.Date(2026, 10, 21, 22, 34, 46, 0, time.UTC)
	if _, err := pool.Exec(ctx, `UPDATE task_triggers SET created_at = $2 WHERE task_key = $1`, key, firstSave); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.GetOrCreateTriggers(ctx, key, weekly); err != nil { // a later start finds it saved
		t.Fatal(err)
	}
	schedule, err := repo.GetSchedule(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if !schedule.SavedAt.Equal(firstSave) {
		t.Fatalf("saved at = %v, want %v", schedule.SavedAt, firstSave)
	}

	if _, err := repo.ReplaceSchedule(ctx, key, schedule.Revision, weekly); err != nil {
		t.Fatal(err)
	}
	schedule, err = repo.GetSchedule(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if !schedule.SavedAt.After(firstSave.Add(24 * time.Hour)) {
		t.Fatalf("saved at after an edit = %v, want the edit's time", schedule.SavedAt)
	}
}
