package tv

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestAdminChannelSaysWhereALiveChannelComesFromDB pins what an
// administrator's read of a live channel carries beside the channel: its
// source, whether the source is on, how the source numbers, what the source
// calls and numbers the channel, and which of those an administrator
// overrode. A scheduled channel has none of it.
func TestAdminChannelSaysWhereALiveChannelComesFromDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	repo := NewRepository(pool).WithTx(tx)

	if _, err := tx.Exec(ctx, `INSERT INTO tv_sources (id, kind, name, enabled, number_mode) VALUES ('origin-src', 'playlist', 'Made-up list', true, 'list_order')`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO tv_channels (id, source_id, source_channel_id, number, name, source_number, source_name,
			name_overridden, number_overridden, present, enabled)
		VALUES ('origin-live', 'origin-src', 'id:7', '3', 'World News', '7', 'News', true, false, false, true)`); err != nil {
		t.Fatal(err)
	}
	scheduled, err := repo.CreateChannel(ctx, Channel{SourceID: ScheduledSourceID, Name: "Movies", Number: "900", Enabled: true, Present: true})
	if err != nil {
		t.Fatal(err)
	}

	want := LiveOrigin{SourceName: "Made-up list", SourceEnabled: true, NumberMode: "list_order", Name: "News", Number: "7",
		NameOverridden: true}
	got, err := repo.GetAdminChannel(ctx, "origin-live")
	if err != nil {
		t.Fatal(err)
	}
	if got.Live == nil || *got.Live != want || got.Present {
		t.Errorf("live channel: %+v, present %t; want %+v, gone from its source", got.Live, got.Present, want)
	}
	if got, err := repo.GetAdminChannel(ctx, scheduled.ID); err != nil || got.Live != nil {
		t.Errorf("scheduled channel: %+v, %v; want no live origin", got.Live, err)
	}
	page, err := NewAdminChannels(repo).List(ctx, AdminChannelQuery{Limit: 10_000})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range page.Channels {
		if c.ID == "origin-live" && (c.Live == nil || *c.Live != want) {
			t.Errorf("listed live channel: %+v; want %+v", c.Live, want)
		}
	}
}
