package tv

import (
	"context"
	"slices"
	"testing"
	"time"
)

// TestScanFindingAFileGoneRebuildsUpcomingSlotsDB pins what happens after a
// library scan marked a scheduled file missing, against the real catalog and
// store. The channel is rebuilt at once instead of at the hourly run: no
// slot that has not started plays the missing file any more, the files after
// it moved up so the timeline has no hole, and the slot on air keeps its id
// and its times. A scan of another library rebuilds nothing, and a second
// pass finds nothing to do. A slot on air whose own file is gone is replaced.
func TestScanFindingAFileGoneRebuildsUpcomingSlotsDB(t *testing.T) {
	f := newScheduleFixture(t, 60, 60, 60)
	ctx := context.Background()
	otherLibrary := f.addLibrary(t, "other")
	if _, err := f.materializer.Materialize(ctx, f.channelID, time.Now()); err != nil {
		t.Fatalf("build the schedule: %v", err)
	}
	now := time.Now()
	onAir, err := f.repo.SlotAt(ctx, f.channelID, now)
	if err != nil {
		t.Fatalf("the slot on air: %v", err)
	}
	gone := 0
	for _, slot := range f.slots(t) {
		if slot.StartAt.After(now) && *slot.FileID != *onAir.FileID {
			gone = *slot.FileID
			break
		}
	}
	if gone == 0 {
		t.Fatal("no upcoming slot plays another file than the one on air")
	}

	// The scanner marks a file it no longer finds at once, and deletes the
	// row only after its grace period.
	f.exec(t, `UPDATE media_files SET missing_since = now() WHERE id = $1`, gone)

	if changed, err := f.materializer.RebuildStale(ctx, []int{otherLibrary}); err != nil || len(changed) != 0 {
		t.Fatalf("a scan of another library rebuilt %v (%v); want nothing", changed, err)
	}
	changed, err := f.materializer.RebuildStale(ctx, []int{otherLibrary, f.folderID})
	if err != nil || !slices.Equal(changed, []string{f.channelID}) {
		t.Fatalf("the scan rebuilt %v (%v); want the channel that scheduled the missing file", changed, err)
	}

	slots := f.slots(t)
	upcoming := 0
	for i, slot := range slots {
		if i > 0 && !slot.StartAt.Equal(slots[i-1].EndAt) {
			t.Fatalf("slot %d starts at %s, but the one before ends at %s: the missing file left a hole", i, slot.StartAt, slots[i-1].EndAt)
		}
		if slot.ID == onAir.ID && (!slot.StartAt.Equal(onAir.StartAt) || !slot.EndAt.Equal(onAir.EndAt)) {
			t.Errorf("the slot on air is now %s to %s; want it as it was, %s to %s", slot.StartAt, slot.EndAt, onAir.StartAt, onAir.EndAt)
		}
		if slot.StartAt.After(now) {
			upcoming++
			if *slot.FileID == gone {
				t.Fatalf("the slot at %s still plays the missing file", slot.StartAt)
			}
		}
	}
	if upcoming == 0 {
		t.Fatal("the rebuild left no upcoming slot")
	}
	if kept, err := f.repo.SlotAt(ctx, f.channelID, time.Now()); err != nil || kept.ID != onAir.ID {
		t.Errorf("the slot on air after the rebuild = %+v, %v; want slot %s", kept, err, onAir.ID)
	}
	if changed, err := f.materializer.RebuildStale(ctx, []int{f.folderID}); err != nil || len(changed) != 0 {
		t.Errorf("a second pass rebuilt %v (%v); want nothing", changed, err)
	}

	// The file on air goes too, and with it every other slot of it: a long
	// channel plays a file once in the window.
	f.exec(t, `DELETE FROM tv_epg_programs WHERE channel_id = $1 AND file_id = $2 AND start_at > now()`, f.channelID, *onAir.FileID)
	f.exec(t, `UPDATE media_files SET missing_since = now() WHERE id = $1`, *onAir.FileID)
	if changed, err := f.materializer.RebuildStale(ctx, []int{f.folderID}); err != nil || !slices.Equal(changed, []string{f.channelID}) {
		t.Fatalf("the scan that lost the file on air rebuilt %v (%v); want its channel", changed, err)
	}
	if next, err := f.repo.SlotAt(ctx, f.channelID, time.Now()); err != nil || *next.FileID == *onAir.FileID {
		t.Errorf("on air after the file was lost: %+v, %v; want another file", next, err)
	}
	if changed, err := f.materializer.RebuildStale(ctx, []int{f.folderID}); err != nil || len(changed) != 0 {
		t.Errorf("a pass after that rebuilt %v (%v); want nothing", changed, err)
	}
}
