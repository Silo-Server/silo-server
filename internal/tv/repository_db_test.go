package tv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestDeletingAMediaFileRemovesItsSlotsDB pins what the schedule relies on
// when a file leaves the library: its scheduled slots go with it, while the
// channel, its rule and the other files' slots stay for the next run to fill
// the gap.
func TestDeletingAMediaFileRemovesItsSlotsDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	suffix := time.Now().UnixNano()
	var folderID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`,
		fmt.Sprintf("tv-slots-%d", suffix)).Scan(&folderID); err != nil {
		t.Fatalf("seed folder: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folderID) })
	seedFile := func(name string) int {
		t.Helper()
		var id int
		if err := pool.QueryRow(ctx, `
			INSERT INTO media_files (content_id, media_folder_id, file_path) VALUES ($1, $2, $3) RETURNING id`,
			fmt.Sprintf("tv-slots-%s-%d", name, suffix), folderID, fmt.Sprintf("/tv-slots-%d/%s.mkv", suffix, name)).Scan(&id); err != nil {
			t.Fatalf("seed file %s: %v", name, err)
		}
		return id
	}
	leaving, staying := seedFile("leaving"), seedFile("staying")

	repo := NewRepository(pool)
	channel, err := repo.CreateChannel(ctx, Channel{SourceID: ScheduledSourceID, Name: "Movies", Enabled: true, Present: true})
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM tv_channels WHERE id = $1`, channel.ID) })
	anchor := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)
	if _, err := repo.CreateRule(ctx, Rule{ChannelID: channel.ID, Ordering: RuleOrderingShuffle, Seed: 7, AnchorAt: anchor}); err != nil {
		t.Fatalf("create rule: %v", err)
	}
	// The leaving file airs twice, around the staying one.
	var stayingSlot string
	for i, fileID := range []int{leaving, staying, leaving} {
		start := anchor.Add(time.Duration(i) * time.Hour)
		slot, err := repo.CreateProgram(ctx, Program{
			ChannelID: channel.ID, StartAt: start, EndAt: start.Add(time.Hour),
			Title: "Slot", Origin: ProgramOriginScheduled, FileID: &fileID,
		})
		if err != nil {
			t.Fatalf("create slot %d: %v", i, err)
		}
		if fileID == staying {
			stayingSlot = slot.ID
		}
	}

	if _, err := pool.Exec(ctx, `DELETE FROM media_files WHERE id = $1`, leaving); err != nil {
		t.Fatalf("delete media file: %v", err)
	}

	slots, err := repo.ListPrograms(ctx, ProgramFilter{ChannelIDs: []string{channel.ID}})
	if err != nil {
		t.Fatalf("list slots: %v", err)
	}
	if len(slots) != 1 || slots[0].ID != stayingSlot || slots[0].FileID == nil || *slots[0].FileID != staying {
		t.Fatalf("slots after delete = %+v, want only slot %s of file %d", slots, stayingSlot, staying)
	}
	if _, err := repo.GetChannel(ctx, channel.ID); err != nil {
		t.Fatalf("channel after delete: %v", err)
	}
	if _, err := repo.GetRule(ctx, channel.ID); err != nil {
		t.Fatalf("rule after delete: %v", err)
	}
}

// TestChannelUpdatesInATransactionDB pins what the admin routes build on: a
// write with a revision someone else already replaced is told apart from a
// write to a channel that is gone, a disabled source takes its channels out
// of the enabled list, and all of it rolls back with the caller's transaction.
func TestChannelUpdatesInATransactionDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	repo := NewRepository(pool).WithTx(tx)

	created, err := repo.CreateChannel(ctx, Channel{SourceID: ScheduledSourceID, Name: "Movies", Enabled: true, Present: true})
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	renamed := created
	renamed.Name = "Films"
	if renamed, err = repo.UpdateChannel(ctx, renamed); err != nil || renamed.Name != "Films" || renamed.Revision == created.Revision {
		t.Fatalf("update with the current revision = %+v, %v", renamed, err)
	}
	if _, err := repo.UpdateChannel(ctx, created); !errors.Is(err, ErrStaleRevision) {
		t.Fatalf("update with a replaced revision: got %v, want ErrStaleRevision", err)
	}
	gone := created
	gone.ID = created.ID + "-gone"
	if _, err := repo.UpdateChannel(ctx, gone); !errors.Is(err, ErrNotFound) {
		t.Fatalf("update of a missing channel: got %v, want ErrNotFound", err)
	}

	enabledIDs := func() []string {
		t.Helper()
		channels, err := repo.ListChannels(ctx, ChannelFilter{IDs: []string{created.ID}, EnabledOnly: true})
		if err != nil {
			t.Fatalf("list enabled channels: %v", err)
		}
		ids := make([]string, 0, len(channels))
		for _, c := range channels {
			ids = append(ids, c.ID)
		}
		return ids
	}
	if got := enabledIDs(); len(got) != 1 {
		t.Fatalf("enabled channels under an enabled source = %v, want the channel", got)
	}
	if _, err := tx.Exec(ctx, `UPDATE tv_sources SET enabled = false WHERE id = $1`, ScheduledSourceID); err != nil {
		t.Fatalf("disable source: %v", err)
	}
	if got := enabledIDs(); len(got) != 0 {
		t.Fatalf("enabled channels under a disabled source = %v, want none", got)
	}

	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if _, err := NewRepository(pool).GetChannel(ctx, created.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("channel after rollback: got %v, want ErrNotFound", err)
	}
}
