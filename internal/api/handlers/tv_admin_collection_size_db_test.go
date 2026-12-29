package handlers

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// TestALargeCollectionIsEditableThroughTheHandlerDB pins the size of a
// channel list the handler takes: as many as a collection of its own holds
// (tv.MaxCollectionChannels), not the scheduled channel limit, so a copy or
// an unlinked collection of a large group can be edited.
func TestALargeCollectionIsEditableThroughTheHandlerDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx := context.Background()
	source := f.prefix + "wide-source"
	f.exec(`INSERT INTO tv_sources (id, kind, name, number_mode) VALUES ($1, 'playlist', $1, 'list_order')`, source)
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM tv_sources WHERE id = $1`, source) })
	f.exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, name, number)
		SELECT $1 || n, $2, $1 || n, $3 || n, n::text FROM generate_series(1, 600) n`, f.prefix+"wide-", source, f.prefix+"Wide ")
	ids := make([]string, 600)
	for i := range ids {
		ids[i] = fmt.Sprintf("%swide-%d", f.prefix, i+1)
	}
	collection := f.collection(f.prefix + "wide")
	got, err := f.h.ReplaceAdminTVCollectionChannels(ctx, collection.ID, collection.Revision, ids)
	if err != nil || len(got.ChannelIDs) != len(ids) {
		t.Fatalf("a list of 600 channels: %d held, %v", len(got.ChannelIDs), err)
	}
	_, err = f.h.ReplaceAdminTVCollectionChannels(ctx, collection.ID, got.Revision, make([]string, tv.MaxCollectionChannels+1))
	if refused, ok := errors.AsType[*tv.FieldError](err); !ok || refused.Field != "channel_ids" {
		t.Errorf("a list one past tv.MaxCollectionChannels: %v; want refused at channel_ids", err)
	}
}
