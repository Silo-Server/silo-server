package scanner

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// Reuse the driver's path buffer on every row, including the last.
type inventoryRows struct {
	pgx.Rows
	plans [3]pgtype.ScanPlan
	rows  [][][]byte
	buf   []byte
}

func (r *inventoryRows) Next() bool {
	clear(r.buf)
	return len(r.rows) > 0
}

func (r *inventoryRows) Err() error { return nil }
func (r *inventoryRows) Close()     {}
func (r *inventoryRows) Scan(dest ...any) error {
	row := r.rows[0]
	r.rows = r.rows[1:]
	r.buf = append(r.buf[:0], row[1]...)
	if r.plans[0] == nil {
		types := pgtype.NewMap()
		for i, oid := range []uint32{pgtype.Int4OID, pgtype.TextOID, pgtype.TimestamptzOID} {
			r.plans[i] = types.PlanScan(oid, pgx.TextFormatCode, dest[i])
		}
	}
	for i, v := range [...][]byte{row[0], r.buf, row[2]} {
		if err := r.plans[i].Scan(v, dest[i]); err != nil {
			return err
		}
	}
	return nil
}

func TestScanPresenceRetainsOnlyMissingPaths(t *testing.T) {
	const n = 4100
	rows := make([][][]byte, n)
	var paths []string
	for i := range rows {
		p := fmt.Sprintf("/show/同/season/episode-%05d.mkv", i)
		rows[i] = [][]byte{[]byte(strconv.Itoa(i + 1)), []byte(p), nil}
		if i != 1024 && i != n-1 {
			paths = append(paths, p)
		}
	}
	rows[1024][2] = []byte("2025-02-03 04:05:06+00")
	alreadyMissing, newlyMissing := string(rows[1024][1]), string(rows[n-1][1])
	// Force the collation fallback for every present file.
	slices.Reverse(rows)
	var missing []scanPresence
	allocs := testing.AllocsPerRun(3, func() {
		existing, err := scanPresenceRows(&inventoryRows{rows: rows})
		if err != nil {
			t.Fatal(err)
		}
		missing, _ = unseenScanPresence(existing, paths)
	})
	since := time.Date(2025, 2, 3, 4, 5, 6, 0, time.UTC)
	if len(missing) != 2 {
		t.Fatalf("got %d missing paths, want 2", len(missing))
	}
	newRow, oldRow := missing[0], missing[1]
	if oldRow.ID != 1025 || oldRow.FilePath != alreadyMissing || oldRow.MissingSince == nil || !oldRow.MissingSince.Equal(since) {
		t.Fatalf("already missing row = %+v", oldRow)
	}
	if newRow.ID != n || newRow.FilePath != newlyMissing || newRow.MissingSince != nil {
		t.Fatalf("newly missing row = %+v", newRow)
	}
	// A full scan must not allocate an individual path per catalog row.
	if allocs >= n {
		t.Fatalf("%.0f allocations for %d catalog rows", allocs, n)
	}
}

// A failed walk can leave the whole inventory to reconcile. Copying all
// its paths must not keep a second copy in the packed blocks.
func TestScanPresenceConsumesInventory(t *testing.T) {
	const n = 2050
	rows := make([][][]byte, n)
	for i := range rows {
		// An unusually long first path is a poor estimate for the rest of a block.
		size := 120
		if i%1024 == 0 {
			size = 1024
		}
		path := fmt.Sprintf("/movies/%04d - %s.mkv", i, strings.Repeat("x", size))
		rows[i] = [][]byte{[]byte(strconv.Itoa(i + 1)), []byte(path), nil}
	}
	small, err := scanPresenceRows(&inventoryRows{rows: rows[:1]})
	if err != nil {
		t.Fatal(err)
	}
	if capacity := cap(small.blocks[0].rows); capacity > 64 {
		t.Errorf("reserved %d rows for a single file", capacity)
	}
	for _, walked := range [][]string{nil, {string(rows[1][1]), string(rows[0][1])}} {
		existing, err := scanPresenceRows(&inventoryRows{rows: rows})
		if err != nil {
			t.Fatal(err)
		}
		blocks := existing.blocks
		var used, reserved int
		for _, block := range blocks {
			used += len(block.suffixes)
			reserved += cap(block.suffixes)
		}
		// Allow for allocator rounding but not a second copy of the paths.
		if reserved-used > used/8+4096 {
			t.Errorf("reserved %d bytes for %d bytes of suffixes", reserved, used)
		}
		missing, _ := unseenScanPresence(existing, walked)
		if existing.count != n || len(missing) != n-len(walked) {
			t.Fatalf("walked %d, cataloged %d, missing %d", len(walked), existing.count, len(missing))
		}
		for i, row := range missing {
			idx := i + len(walked)
			if row.ID != idx+1 || row.FilePath != string(rows[idx][1]) {
				t.Fatalf("missing row %d = %+v", idx, row)
			}
		}
		for i, block := range blocks {
			if block.rows != nil || block.suffixes != nil {
				t.Fatalf("retained catalog block %d after reconciliation", i)
			}
		}
	}
}
