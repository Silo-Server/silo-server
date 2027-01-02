package tv

import (
	"testing"
)

// TestAMovedChannelWaitsAgainDB pins what the database forgets on its own: a
// channel allowed in a collection for limited profiles is allowed no longer
// once its source moves it to another group, also after it comes back. A
// refresh that changes anything else, or drops the channel for a while,
// keeps the answer.
func TestAMovedChannelWaitsAgainDB(t *testing.T) {
	f := newLiveFixture(t, true)
	id := f.addLive(t, "Toons", "")
	f.exec(t, `UPDATE tv_channels SET source_group = 'Kids' WHERE id = $1`, id)
	collection := f.prefix + "kids"
	f.exec(t, `INSERT INTO tv_collections (id, name) VALUES ($1, $1)`, collection)
	t.Cleanup(func() { f.exec(t, `DELETE FROM tv_collections WHERE id = $1`, collection) })
	f.exec(t, `INSERT INTO tv_collection_allowed (collection_id, channel_id, source_group) VALUES ($1, $2, 'Kids')`, collection, id)
	allowed := func() (n int) {
		t.Helper()
		if err := f.pool.QueryRow(t.Context(), `SELECT count(*) FROM tv_collection_allowed WHERE channel_id = $1`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	f.exec(t, `UPDATE tv_channels SET name = 'Toons HD', source_group = 'Kids', present = false WHERE id = $1`, id)
	f.exec(t, `UPDATE tv_channels SET present = true, source_group = 'Kids' WHERE id = $1`, id)
	if allowed() != 1 {
		t.Fatal("a refresh that keeps the channel's group forgot that it is allowed")
	}
	f.exec(t, `UPDATE tv_channels SET source_group = 'Late night' WHERE id = $1`, id)
	f.exec(t, `UPDATE tv_channels SET source_group = 'Kids' WHERE id = $1`, id)
	if allowed() != 0 {
		t.Error("a channel that left its group and came back is still allowed")
	}
}
