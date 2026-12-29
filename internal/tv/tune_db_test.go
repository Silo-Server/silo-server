package tv

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestTuneChangesSlotExactlyAtItsEndDB pins the position a tune answers at a
// slot boundary, against the real store. Up to the last millisecond of a
// slot the channel is in that slot, at that offset into its file; at the
// slot's end instant it is in the next slot at offset zero. A client that
// tunes again at slot_end_at therefore gets the next file from its start,
// never the last instant of the old one.
func TestTuneChangesSlotExactlyAtItsEndDB(t *testing.T) {
	f := newProjectionFixture(t)
	ctx := context.Background()
	slots := f.addSlots(t, f.channelID,
		f.addMovie(t, movie{Name: "first", Folder: f.folderID}), f.addMovie(t, movie{Name: "second", Folder: f.folderID}))
	adult := f.addProfile(t, "adult", false)
	boundary := slots[0].EndAt
	for name, c := range map[string]struct {
		at       time.Time
		slot     Program
		position time.Duration
	}{
		"the slot's start":             {slots[0].StartAt, slots[0], 0},
		"a millisecond before its end": {boundary.Add(-time.Millisecond), slots[0], time.Hour - time.Millisecond},
		"its end":                      {boundary, slots[1], 0},
		"a millisecond after its end":  {boundary.Add(time.Millisecond), slots[1], time.Millisecond},
	} {
		tune, err := f.projector.CanTune(ctx, adult, f.channelID, c.at)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		file, ok := tune.PlayableFile()
		if tune.Program == nil || tune.Program.ID != c.slot.ID || tune.Position != c.position || !tune.Until.Equal(c.slot.EndAt) ||
			!ok || file != *c.slot.FileID {
			t.Errorf("%s: tune = slot %+v at %s until %s, file %d; want slot %s at %s until %s", name, tune.Program, tune.Position, tune.Until, file,
				c.slot.ID, c.position, c.slot.EndAt)
		}
	}
}

// TestTuneOffersNoFileTheProfileMayNotPlayDB pins tune's refusals against
// the real store. A slot whose file is in a library the profile cannot see,
// and a slot whose file went missing, answer as time with nothing to play:
// no program, no file, and an end that is the guide's own boundary for that
// profile, so the wait tells nothing the guide does not. The slot after
// them, which the profile may play, is offered once it is on air. A channel
// a child was not granted is not found, like one that does not exist.
func TestTuneOffersNoFileTheProfileMayNotPlayDB(t *testing.T) {
	f := newProjectionFixture(t)
	ctx := context.Background()
	other := f.addLibrary(t, "other")
	hidden := f.addMovie(t, movie{Name: "hidden", Folder: other})
	missing := f.addMovie(t, movie{Name: "missing", Folder: f.folderID, Missing: true})
	open := f.addMovie(t, movie{Name: "open", Folder: f.folderID})
	slots := f.addSlots(t, f.channelID, hidden, missing, open)
	restricted, child := f.addProfile(t, "restricted", false), f.addProfile(t, "child", true)
	restricted.AllowedLibraryIDs = []int{f.folderID}

	for name, at := range map[string]time.Time{
		"a slot in a library the profile cannot see": slots[0].StartAt.Add(10 * time.Minute),
		"a slot whose file went missing":             slots[1].StartAt.Add(10 * time.Minute),
	} {
		tune, err := f.projector.CanTune(ctx, restricted, f.channelID, at)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		guide, err := f.projector.GuideWindow(ctx, restricted, []string{f.channelID}, at, at.Add(time.Hour))
		if err != nil {
			t.Fatalf("%s: guide: %v", name, err)
		}
		if _, ok := tune.PlayableFile(); ok || tune.Program != nil || tune.Position != 0 || tune.Unavailable != UnavailableNoProgram {
			t.Errorf("%s: tune = %+v; want nothing to play and nothing of the slot", name, tune)
		}
		if shown := guide.Rows[0].Cells[0]; shown.Program != nil || !tune.Until.Equal(shown.EndAt) {
			t.Errorf("%s: tune ends its wait at %s, the guide's cell at %s; want the same instant", name, tune.Until, shown.EndAt)
		}
	}
	tune, err := f.projector.CanTune(ctx, restricted, f.channelID, slots[2].StartAt)
	if file, ok := tune.PlayableFile(); err != nil || !ok || file != open {
		t.Errorf("the slot the profile may play = %+v, %v; want file %d", tune, err, open)
	}
	for name, id := range map[string]string{"a channel the child was not granted": f.channelID, "a channel that does not exist": "no-such-channel"} {
		if tune, err := f.projector.CanTune(ctx, child, id, slots[2].StartAt); !errors.Is(err, ErrNotFound) || tune.Program != nil {
			t.Errorf("%s: tune = %+v, %v; want ErrNotFound", name, tune, err)
		}
	}
}

// TestTuneStopsWhereAShortenedFileEndsDB pins what a tune answers after a
// file is replaced, under the same id, by a shorter one. The schedule's next
// run leaves the slot on air as long as it was laid out (a slot that started
// keeps its place) and gives the file's later slots the new length. So for
// the rest of the slot on air the channel is past the end of its file, and a
// tune there answers time with nothing to play until the slot ends, never a
// position the file does not have. Before the file's end, and from the next
// slot on, the channel plays as ever.
func TestTuneStopsWhereAShortenedFileEndsDB(t *testing.T) {
	f := newProjectionFixture(t)
	ctx := context.Background()
	file := f.addMovie(t, movie{Name: "replaced", Folder: f.folderID})
	adult := f.addProfile(t, "adult", false)
	now := time.Now()
	if _, err := f.materializer.Materialize(ctx, f.channelID, now); err != nil {
		t.Fatalf("build the schedule: %v", err)
	}
	onAir, err := f.repo.SlotAt(ctx, f.channelID, now)
	if err != nil {
		t.Fatalf("the slot on air: %v", err)
	}

	const shorter = 10 * time.Minute
	f.exec(t, `UPDATE media_files SET duration = $2 WHERE id = $1`, file, int(shorter.Seconds()))
	if _, err := f.materializer.Materialize(ctx, f.channelID, now); err != nil {
		t.Fatalf("rebuild the schedule: %v", err)
	}
	kept, err := f.repo.SlotAt(ctx, f.channelID, now)
	if err != nil || kept.ID != onAir.ID || !kept.EndAt.Equal(onAir.EndAt) || onAir.EndAt.Sub(onAir.StartAt) != time.Hour {
		t.Fatalf("the slot on air after the rebuild = %+v, %v; want the hour-long slot %s as it was", kept, err, onAir.ID)
	}
	next, err := f.repo.SlotAt(ctx, f.channelID, onAir.EndAt)
	if err != nil || next.EndAt.Sub(next.StartAt) != shorter {
		t.Fatalf("the slot after it = %+v, %v; want one of the file's new length", next, err)
	}

	for name, c := range map[string]struct {
		at       time.Time
		slot     *Program
		position time.Duration
	}{
		"a second before the file's end": {onAir.StartAt.Add(shorter - time.Second), &onAir, shorter - time.Second},
		"the file's end":                 {onAir.StartAt.Add(shorter), nil, 0},
		"between its end and the slot's": {onAir.StartAt.Add(shorter + 20*time.Minute), nil, 0},
		"the slot's end":                 {onAir.EndAt, &next, 0},
	} {
		tune, err := f.projector.CanTune(ctx, adult, f.channelID, c.at)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		playing, ok := tune.PlayableFile()
		if c.slot == nil {
			if ok || tune.Program != nil || tune.Position != 0 || tune.Unavailable != UnavailableNoProgram || !tune.Until.Equal(onAir.EndAt) {
				t.Errorf("%s: tune = %+v; want nothing to play until the slot ends at %s", name, tune, onAir.EndAt)
			}
			continue
		}
		if !ok || playing != file || tune.Program == nil || tune.Program.ID != c.slot.ID || tune.Position != c.position || tune.Unavailable != "" {
			t.Errorf("%s: tune = %+v; want slot %s at %s", name, tune, c.slot.ID, c.position)
		}
	}
}

// TestTunePlaysAFileOfUnknownLengthToItsSlotsEndDB pins a tune of a slot
// whose file the catalog has no length for: a probe that failed after the
// file changed, or read none, stores no duration or zero. The guide shows
// the slot, so a tune answers it, at the channel's offset, to the slot's
// end. An unknown length is not a file with nothing in it.
func TestTunePlaysAFileOfUnknownLengthToItsSlotsEndDB(t *testing.T) {
	f := newProjectionFixture(t)
	ctx := context.Background()
	file := f.addMovie(t, movie{Name: "unprobed", Folder: f.folderID})
	slot := f.addSlots(t, f.channelID, file)[0]
	adult := f.addProfile(t, "adult", false)
	for name, length := range map[string]*int{"no duration": nil, "a duration of zero": new(0), "a negative duration": new(-1)} {
		f.exec(t, `UPDATE media_files SET duration = $2 WHERE id = $1`, file, length)
		for at, position := range map[time.Time]time.Duration{
			slot.StartAt:                       0,
			slot.StartAt.Add(40 * time.Minute): 40 * time.Minute,
			slot.EndAt.Add(-time.Millisecond):  time.Hour - time.Millisecond,
		} {
			tune, err := f.projector.CanTune(ctx, adult, f.channelID, at)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if playing, ok := tune.PlayableFile(); !ok || playing != file || tune.Program == nil || tune.Program.ID != slot.ID || tune.Position != position {
				t.Errorf("%s, %s into the slot: tune = %+v; want the slot's file at that offset", name, position, tune)
			}
		}
	}
}
