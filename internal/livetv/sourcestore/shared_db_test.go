package sourcestore

import (
	"context"
	"testing"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// A channel whose guide id is shared by unrelated channels of its source
// (shared_id) is listed as such, counted on the source apart and among the
// unmapped channels, and kept by the filter for channels with no guide.
func TestASharedGuideIDIsListedAndCountedDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := context.Background()
	src := f.playlist("shared")
	if _, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, grouped(6, 2)); err != nil {
		t.Fatal(err)
	}
	all := readAll(t, f, src.ID, livetv.SourceChannelQuery{})
	if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET guide_match = 'name' WHERE id = $1`, all[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET guide_match = 'shared_id' WHERE id = ANY($1)`, []string{all[1].ID, all[2].ID}); err != nil {
		t.Fatal(err)
	}
	got, err := f.store.GetSource(ctx, src.ID)
	if err != nil || got.MappedCount != 1 || got.UnmappedCount != 5 || got.SharedGuideIDCount != 2 {
		t.Errorf("counts %d mapped, %d unmapped, %d shared, %v; want 1, 5 and 2", got.MappedCount, got.UnmappedCount, got.SharedGuideIDCount, err)
	}
	no := false
	unmatched := readAll(t, f, src.ID, livetv.SourceChannelQuery{SourceChannelFilter: livetv.SourceChannelFilter{Matched: &no}})
	shared := 0
	for _, c := range unmatched {
		if c.Guide.Match == livetv.GuideMatchSharedID {
			shared++
		}
	}
	if len(unmatched) != 5 || shared != 2 {
		t.Errorf("with no guide: %d channels, %d of them shared_id; want 5 and 2", len(unmatched), shared)
	}
}
