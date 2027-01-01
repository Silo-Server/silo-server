package livetvscale

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/ingest"
	"github.com/Silo-Server/silo-server/internal/livetv/sourcestore"
	"github.com/Silo-Server/silo-server/internal/livetv/tunerfixture"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// TestListOrderRefreshScaleDB measures what numbering a source in list
// order costs a refresh, beside a source that takes its numbers from the
// list, at each size SILO_TV_SCALE_CHANNELS names: a first import of a
// list without a tenth of its entries, the same list again, then the whole
// list (a tenth new), and for the list order source turning the mode on
// over every channel and moving the start.
func TestListOrderRefreshScaleDB(t *testing.T) {
	for _, n := range sizes(t) {
		t.Run(strconv.Itoa(n), func(t *testing.T) { measureListOrder(t, n) })
	}
}

func measureListOrder(t *testing.T, n int) {
	h := newHarness(t)
	ctx := context.Background()
	whole := tunerfixture.Large{Channels: n, GuideChannels: 1, Programs: 1, Start: time.Now()}
	part := whole
	part.Gone = 1
	h.writeFile("whole.txt", func(f *os.File) error { return whole.WritePlaylist(f) })
	h.writeFile("part.txt", func(f *os.File) error { return part.WritePlaylist(f) })
	store := sourcestore.New(h.pool, h.cipher)
	adapter := ingest.NewPlaylist(h.dir)
	read := func(src livetv.Source, file string) livetv.Lineup {
		t.Helper()
		config := livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{File: file}}}
		lineup, err := adapter.Lineup(ctx, livetv.SourceRef{ID: src.ID, ConfigGeneration: src.ConfigGeneration}, config)
		if err != nil {
			t.Fatal(err)
		}
		return lineup
	}
	var results []measurement
	for _, mode := range []livetv.NumberMode{livetv.NumberModeSource, livetv.NumberModeListOrder} {
		config := livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{File: "whole.txt"}}}
		src, err := store.CreateSource(ctx, tv.SourceKindPlaylist, livetv.SourceEdit{Name: new(h.prefix + string(mode)), Config: &config, NumberMode: &mode})
		if err != nil {
			t.Fatal(err)
		}
		partLineup, wholeLineup := read(src, "part.txt"), read(src, "whole.txt")
		apply := func(step string, lineup livetv.Lineup) {
			m := h.measure(fmt.Sprintf("%s: %s", mode, step), "", func() (string, error) {
				r, err := store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, lineup)
				return fmt.Sprintf("%+v", r), err
			})
			t.Log(m.String())
			results = append(results, m)
		}
		apply("first import, a tenth left out", partLineup)
		apply("same list again", partLineup)
		apply("whole list, a tenth new", wholeLineup)
		var total, numbered, distinct, highest int
		if err := h.pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE number <> ''), count(DISTINCT NULLIF(number, '')),
			COALESCE(max(CASE WHEN number ~ '^[0-9]{1,9}$' THEN number::int END), 0) FROM tv_channels WHERE source_id = $1`,
			src.ID).Scan(&total, &numbered, &distinct, &highest); err != nil {
			t.Fatal(err)
		}
		t.Logf("%s: %d of %d channels numbered, %d distinct, highest %d", mode, numbered, total, distinct, highest)
		if mode == livetv.NumberModeListOrder && (numbered != total || distinct != total || highest != total) {
			t.Errorf("list order gave %d numbers, %d distinct, up to %d; want 1 to %d once each", numbered, distinct, highest, total)
		}
		edit := func(step string, e livetv.SourceEdit) {
			current, err := store.GetSource(ctx, src.ID)
			if err != nil {
				t.Fatal(err)
			}
			m := h.measure(fmt.Sprintf("%s: %s", mode, step), "", func() (string, error) {
				_, err := store.UpdateSource(ctx, src.ID, current.Revision, e)
				return "", err
			})
			t.Log(m.String())
			results = append(results, m)
		}
		if mode == livetv.NumberModeSource {
			listOrder := livetv.NumberModeListOrder
			edit("turn list order on", livetv.SourceEdit{NumberMode: &listOrder})
		} else {
			start := 1000
			edit("move the start", livetv.SourceEdit{NumberStart: &start})
		}
	}
	t.Log("| step | time | peak heap | allocated | statements | longest tx | stall read / key share / edit | note |")
	for _, m := range results {
		t.Log(m.String())
	}
}
