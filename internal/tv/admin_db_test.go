package tv

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"
)

// TestAdminListsPageWithoutGapsDB pins the admin lists' paging: reading page
// after page from the key of the last row returns every channel and every
// collection once, in list order, including rows that tie on every sort
// column but the id.
func TestAdminListsPageWithoutGapsDB(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	repo := NewRepository(pool)
	prefix := fmt.Sprintf("tv-page-%d-", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tv_channels WHERE starts_with(id, $1)`, prefix)
		_, _ = pool.Exec(context.Background(), `DELETE FROM tv_collections WHERE starts_with(id, $1)`, prefix)
	})
	// Five rows each; the middle three share a creation time, and for the
	// collections a sort order, so only the id tells them apart.
	stamp := time.Now().UTC().Truncate(time.Second)
	var want []string
	for i, offset := range []int{0, 1, 1, 1, 2} {
		id := fmt.Sprintf("%s%d", prefix, i)
		want = append(want, id)
		at := stamp.Add(time.Duration(offset) * time.Second)
		if _, err := pool.Exec(ctx, `INSERT INTO tv_channels (id, source_id, source_channel_id, name, created_at) VALUES ($1, $2, $1, $1, $3)`,
			id, ScheduledSourceID, at); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO tv_collections (id, name, sort_order, created_at) VALUES ($1, $1, $2, $3)`, id, 2_000_000+offset, at); err != nil {
			t.Fatal(err)
		}
	}
	mine := func(id string) bool { return slices.Contains(want, id) }

	var channels []string
	for after := (*AdminChannelKey)(nil); ; {
		got, err := NewAdminChannels(repo).List(ctx, AdminChannelQuery{After: after, Limit: 2})
		if err != nil {
			t.Fatal(err)
		}
		page := got.Channels
		for _, channel := range page {
			if mine(channel.ID) {
				channels = append(channels, channel.ID)
			}
		}
		if !got.More {
			break
		}
		after = &AdminChannelKey{CreatedAt: page[len(page)-1].CreatedAt, ID: page[len(page)-1].ID}
	}
	if !slices.Equal(channels, want) {
		t.Errorf("channels paged as %v\nwant           %v", channels, want)
	}

	var collections []string
	for after := (*CollectionPageKey)(nil); ; {
		page, err := repo.ListAdminCollectionsPage(ctx, after, 2, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, collection := range page {
			if mine(collection.ID) {
				collections = append(collections, collection.ID)
			}
		}
		if len(page) < 2 {
			break
		}
		last := page[len(page)-1]
		after = &CollectionPageKey{SortOrder: last.SortOrder, CreatedAt: last.CreatedAt, ID: last.ID}
	}
	if !slices.Equal(collections, want) {
		t.Errorf("collections paged as %v\nwant              %v", collections, want)
	}
}
