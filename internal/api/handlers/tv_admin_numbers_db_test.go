package handlers

import (
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// TestANumberEditWaitsForItsSourceDB pins the order of a channel number
// edit against a refresh or a renumber of its live source: the edit takes
// the source first, shared, so it waits for one that holds the source and a
// number a source gives is never one set by hand meanwhile. An edit that
// changes no number does not wait.
func TestANumberEditWaitsForItsSourceDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx := context.Background()
	source := f.prefix + "numbers-source"
	f.exec(`INSERT INTO tv_sources (id, kind, name, number_mode) VALUES ($1, 'playlist', $1, 'list_order')`, source)
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM tv_sources WHERE id = $1`, source) })
	channelID := f.prefix + "numbered"
	f.exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, name, number) VALUES ($1, $2, $1, $3, '1')`,
		channelID, source, f.prefix+"Numbered")

	// A refresh holds its source so.
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	var holder int
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holder); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT id FROM tv_sources WHERE id = $1 FOR NO KEY UPDATE`, source); err != nil {
		t.Fatal(err)
	}
	edit := func(number, name string) chan error {
		c, err := f.repo.GetChannel(ctx, channelID)
		if err != nil {
			t.Fatal(err)
		}
		c.Number, c.Name = number, name
		done := make(chan error, 1)
		go func() {
			_, err := f.h.UpdateAdminTVChannels(ctx, []tv.Channel{c})
			done <- err
		}()
		return done
	}
	// A name alone goes through.
	select {
	case err := <-edit("1", f.prefix+"Renamed"):
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("an edit that changes no number waited for its source")
	}
	done := edit("5", f.prefix+"Renamed")
	deadline := time.Now().Add(10 * time.Second)
	for {
		select {
		case err := <-done:
			t.Fatalf("a number edit went through while a refresh held its source (%v)", err)
		default:
		}
		var waiting bool
		if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`, holder).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the number edit neither waited nor finished")
		}
		runtime.Gosched()
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
