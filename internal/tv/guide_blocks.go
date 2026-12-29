package tv

import "time"

// GuideBlock is a run of consecutive programs, each shorter than their
// channel's GuideMinSeconds, that the guide shows as one entry. It says when
// the run starts and ends and how many programs it holds, and nothing of any
// of them. Like a program's, its StartAt and EndAt are its own and can lie
// outside the cell.
type GuideBlock struct {
	StartAt  time.Time
	EndAt    time.Time
	Programs int
}

const (
	// guideBlockCadence is the wall-clock grid a block never crosses: a run
	// of short programs is cut at the first program that starts at or after
	// each mark of it, counted from the Unix epoch in UTC. Half an hour
	// lands on a line of the guide's grid in every time zone whose offset is
	// a multiple of thirty minutes.
	guideBlockCadence = 30 * time.Minute
)

// guideBlockRead is the stretch of a timeline to read so that every block
// that touches [from, to) is whole, for channels whose guide minimum is at
// most largest. A member of such a block is shorter than largest and ends
// after from, so it starts less than largest before from, and the block's
// first member starts in the same cadence period: less than one more period
// before that. Its last member starts in that period too, so less than one
// period after to. With nothing to merge the window is read as it is.
//
// A block cut short by the edge of this stretch does not touch the window:
// one cut on the near side ends before from, one on the far side starts
// after to. TestGuideBlocksAreTheSameThroughAnyWindow holds the bound.
func guideBlockRead(from, to time.Time, largest time.Duration) (time.Time, time.Time) {
	if largest <= 0 {
		return from, to
	}
	return from.Add(-guideBlockCadence - largest), to.Add(guideBlockCadence)
}

// guideEntry is what one cell of a guide row is cut from: a program, or a
// block of them.
type guideEntry struct {
	startAt, endAt time.Time
	program        *Program
	programs       int
	// noListing is short time without a listing right after the run. It
	// becomes part of the run when another program joins behind it, and is
	// an entry of its own when none does.
	noListing *Program
	// A streamed slot carries only its id and file until the projection
	// knows it needs the program's details.
	id   string
	file playableFile
}

// guideEntries turns one channel's slots, in start order, into the entries
// its guide row shows. A run of two or more slots, each shorter than
// minimum, each starting where the one before ends, and all starting within
// one period of guideBlockCadence, is one block; every other slot is an
// entry of its own, a short one with no short neighbor in its period
// included. A minimum of zero merges nothing. Short time without a listing
// between two programs does not part them, and is not counted as one.
//
// slots are those the profile is admitted to and no other: a slot it may not
// play is left out before, and the time it takes parts the run it would have
// been in. So a block's span and count are of programs the profile could see
// as separate entries, and say nothing of one it could not.
//
// Where a block starts and ends depends on the slots and the cadence alone,
// never on the window asked for: the period a slot starts in is a property
// of the slot. So the same timeline gives the same blocks at any window,
// page and limit, provided every slot of a block's period is among slots.
// guideRows reads far enough on both sides for each block that touches the
// window (guideBlockRead); a block cut short by the edge of what was read
// lies wholly outside the window and gets no cell.
func guideEntries(slots []*Program, minimum time.Duration) []guideEntry {
	entries := make([]guideEntry, 0, len(slots))
	for _, slot := range slots {
		entry := guideEntry{startAt: slot.StartAt, endAt: slot.EndAt, program: slot}
		if len(entries) == 0 || !entries[len(entries)-1].merge(entry, minimum) {
			entries = append(entries, entry)
		}
	}
	return entries
}

// merge extends a run of adjacent short slots within one UTC half hour.
// Truncate rounds down before the epoch, unlike integer division.
func (e *guideEntry) merge(next guideEntry, minimum time.Duration) bool {
	end := e.endAt
	if e.noListing != nil {
		end = e.noListing.EndAt
	}
	if minimum <= 0 || e.unlisted() || !end.Equal(next.startAt) || next.endAt.Sub(next.startAt) >= minimum ||
		e.programs == 0 && e.endAt.Sub(e.startAt) >= minimum ||
		!e.startAt.UTC().Truncate(guideBlockCadence).Equal(next.startAt.UTC().Truncate(guideBlockCadence)) {
		return false
	}
	if next.unlisted() {
		e.noListing = next.program
		return true
	}
	*e = guideEntry{startAt: e.startAt, endAt: next.endAt, programs: max(1, e.programs) + 1}
	return true
}

// unlisted reports an entry that is time without a listing.
func (e *guideEntry) unlisted() bool {
	return e.program != nil && e.program.Origin == ProgramOriginPlaceholder
}

// guideTiles clips successive entries to the window, filling gaps with
// unavailable time. It retains only cells that fit the page projection.
type guideTiles struct {
	cursor, to time.Time
	limit      int
	cells      []GuideCell
}

func (t *guideTiles) full() bool { return len(t.cells) >= t.limit }

func (t *guideTiles) gap(to time.Time) {
	if t.cursor.Before(to) && !t.full() {
		t.cells = append(t.cells, GuideCell{StartAt: t.cursor, EndAt: to, Unavailable: UnavailableNoProgram})
		t.cursor = to
	}
}

func (t *guideTiles) add(entry guideEntry) {
	t.cell(entry)
	if none := entry.noListing; none != nil && !t.full() {
		t.cell(guideEntry{startAt: none.StartAt, endAt: none.EndAt, program: none})
	}
}

func (t *guideTiles) cell(entry guideEntry) {
	start, end := entry.startAt, entry.endAt
	if start.Before(t.cursor) {
		start = t.cursor
	}
	if end.After(t.to) {
		end = t.to
	}
	if !start.Before(end) {
		return
	}
	t.gap(start)
	if t.full() {
		return
	}
	cell := GuideCell{StartAt: start, EndAt: end, Program: entry.program}
	switch {
	case entry.programs > 1:
		cell.Block = &GuideBlock{StartAt: entry.startAt, EndAt: entry.endAt, Programs: entry.programs}
	case entry.program == nil:
		cell.Program = &Program{ID: entry.id}
		cell.MediaItemID = entry.file.Item
		cell.fileDuration = entry.file.Duration
	}
	t.cells = append(t.cells, cell)
	t.cursor = end
}

func (t *guideTiles) finish() []GuideCell {
	t.gap(t.to)
	return t.cells
}

// tileGuide tiles [from, to) with entries, which are in start order.
// Overlaps are clipped to the previous cell's end.
func tileGuide(entries []guideEntry, from, to time.Time) []GuideCell {
	tiles := guideTiles{cursor: from, to: to, limit: allOfList}
	for _, entry := range entries {
		tiles.add(entry)
	}
	return tiles.finish()
}
