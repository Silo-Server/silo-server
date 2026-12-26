package tv

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

// MaxGuideCells bounds both the page projection and the wire renderer.
// Keep one more cell on a first row that runs over so the renderer can
// shorten the window to its last cell, including when bytes run out first.
const MaxGuideCells = 1500

// originEdge marks, in guideRows' stream alone, the listing just outside
// the read on either side of a channel's: only its times are read.
const originEdge ProgramOrigin = "edge"

// guideRead describes the rows of a guide window, a page, or a tune. A
// tune needs only the first cell and never combines short programs.
type guideRead struct {
	from, to time.Time
	limit    int
	tune     bool
	position ListPosition
}

// order is the order in which rows consume the budget. Starting at the
// target and alternating sides keeps an around page contiguous and makes
// the target the one row a dense page always contains.
func (q guideRead) order(channels []VisibleChannel) []int {
	target := 0
	if q.position.Backward {
		target = len(channels) - 1
	} else if id := q.position.Around; id != "" {
		target = max(0, slices.IndexFunc(channels, func(c VisibleChannel) bool { return c.ID == id }))
	}
	order := make([]int, 0, len(channels))
	order = append(order, target)
	for step := 1; len(order) < len(channels); step++ {
		if i := target - step; i >= 0 {
			order = append(order, i)
		}
		if i := target + step; i < len(channels) {
			order = append(order, i)
		}
	}
	return order
}

// guideRows reads only the fields needed to decide visibility, merge short
// runs and place the cells. The second statement fills the visible programs
// of the retained rows. Both statements read the same snapshot.
func (r *Repository) guideRows(ctx context.Context, l lineup, channels []VisibleChannel, q guideRead) ([]GuideRow, int, error) {
	if len(channels) == 0 {
		return nil, 0, nil
	}
	order := q.order(channels)
	ids, open := make([]string, len(channels)), make([]bool, len(channels))
	var largest time.Duration
	scheduled, gaps := true, false
	for i, place := range order {
		ch := channels[place]
		ids[i] = ch.ID
		scheduled = scheduled && ch.SourceID == ScheduledSourceID
		open[i] = ch.hasNoListings()
		gaps = gaps || open[i]
		if !q.tune {
			largest = max(largest, time.Duration(ch.GuideMinSeconds)*time.Second)
		}
	}
	from, to := guideBlockRead(q.from, q.to, largest)
	// Scheduled slots run end to end. After the SQL file check each
	// unmerged slot contributes at least one cell. Bound the database
	// result too, since closing a pgx stream drains any unread rows.
	var maxSlots *int
	if scheduled && largest == 0 && q.limit == MaxGuideCells {
		maxSlots = new(MaxGuideCells + 1)
	}
	if scheduled && q.tune {
		maxSlots = new(1)
	}
	// Check scheduled file access as the slots stream in channel order.
	// The lateral lookup uses playback's predicates for one file.
	files, args := playableFileSQL(l.viewer.filter, "mf.id = p.file_id", []any{ids, from, to, maxSlots, open})
	edges, tie := "", ""
	if gaps {
		// The listing on air when the read begins comes twice; its edge
		// first, so that no stretch is taken to end where it starts.
		tie = `, p.origin = '` + string(originEdge) + `' DESC`
		// The listings on either side of the read, for what a stretch
		// without one at its edge begins and ends with.
		edges = `UNION ALL
			(SELECT '', start_at, end_at, '` + string(originEdge) + `', '', NULL FROM tv_epg_programs
			WHERE c.open AND channel_id = c.id AND start_at < $2 AND origin <> 'placeholder' ORDER BY start_at DESC LIMIT 1)
			UNION ALL
			(SELECT '', start_at, end_at, '` + string(originEdge) + `', '', NULL FROM tv_epg_programs
			WHERE c.open AND channel_id = c.id AND start_at >= $3 AND origin <> 'placeholder' ORDER BY start_at LIMIT 1)`
	}
	slots, err := r.db.Query(ctx, `
		SELECT (c.place - 1)::int, p.id, p.start_at, p.end_at, p.origin, p.rating,
		       COALESCE(f.item, ''), COALESCE(f.seconds, 0)
		FROM unnest($1::text[], $5::bool[]) WITH ORDINALITY AS c(id, open, place)
		CROSS JOIN LATERAL (
			(SELECT id, start_at, end_at, origin, rating, file_id
			FROM `+guidePrograms(ids)+`
			WHERE channel_id = c.id AND end_at > $2 AND start_at < $3 AND origin <> 'placeholder'
			ORDER BY start_at)
			`+edges+`
		) p
		LEFT JOIN LATERAL (`+files+` LIMIT 1) f ON p.origin = 'scheduled'
		WHERE p.origin <> 'scheduled' OR f.id IS NOT NULL
		ORDER BY c.place, p.start_at`+tie+` LIMIT $4`, args...)
	if err != nil {
		return nil, 0, storeError(err)
	}
	defer slots.Close()
	rows, skipped, err := q.project(slots, l, channels, order)
	// Drain the stream before checking for a late error and issuing the
	// program detail query on this connection.
	slots.Close()
	if err != nil {
		return nil, 0, err
	}
	if err := slots.Err(); err != nil {
		return nil, 0, storeError(err)
	}
	if err := r.fillGuidePrograms(ctx, rows); err != nil {
		return nil, 0, err
	}
	return rows, skipped, nil
}

func (q guideRead) project(slots pgx.Rows, l lineup, channels []VisibleChannel, order []int) ([]GuideRow, int, error) {
	rows := make([]GuideRow, len(channels))
	start, end := len(rows), 0
	remaining := q.limit
	var row int
	var entry guideEntry
	var seconds int64
	var rating string
	var origin ProgramOrigin
	fields := []any{&row, &entry.id, &entry.startAt, &entry.endAt, &origin, &rating, &entry.file.Item, &seconds}
	scan := func() (bool, error) {
		if !slots.Next() {
			return false, slots.Err()
		}
		if err := slots.Scan(fields...); err != nil {
			return false, err
		}
		entry.file.Duration = time.Duration(seconds) * time.Second
		return true, nil
	}
	more, err := scan()
	for ordinal, place := range order {
		channel := channels[place]
		_, granted := l.granted[channel.ID]
		minimum := time.Duration(channel.GuideMinSeconds) * time.Second
		if q.tune {
			minimum = 0
		}
		// A page needs one extra cell to detect an overflowing row. A tune
		// stops as soon as the boundary of its first cell is known.
		limit := remaining
		if !q.tune && q.limit == MaxGuideCells {
			limit++
		}
		tiles := guideTiles{cursor: q.from, to: q.to, limit: limit}
		var run guideEntry
		pending := false
		// next takes an entry the profile may see, and reports whether the
		// row takes more.
		next := func(e guideEntry) bool {
			if pending && run.merge(e, minimum) {
				return true
			}
			if pending {
				tiles.add(run)
				if tiles.full() {
					return false
				}
			}
			run, pending = e, true
			return true
		}
		gaps := listingGaps{channel: channel.Channel, from: q.from, to: q.to}
		if q.tune {
			// A tune is of its moment, as On Now is; it reads on for the
			// next program alone.
			gaps.to = q.from
		}
		openTime := l.viewer.admitsSlot(channel.Channel, granted, Program{Origin: ProgramOriginPlaceholder}, nil)
		// noListing takes the time without a listing before start.
		noListing := func(start time.Time) bool {
			if none := gaps.upTo(start); none != nil && openTime {
				return next(guideEntry{startAt: none.StartAt, endAt: none.EndAt, program: none})
			}
			return true
		}
		for ; more && row == ordinal; more, err = scan() {
			if origin == originEdge && entry.startAt.Before(q.from) {
				gaps.pass(entry.endAt)
				continue
			}
			if !noListing(entry.startAt) {
				break
			}
			gaps.pass(entry.endAt)
			if origin == originEdge || origin != ProgramOriginScheduled && !l.viewer.admitsSlot(channel.Channel, granted, Program{Origin: origin, Rating: rating}, nil) {
				continue
			}
			if !next(entry) {
				break
			}
		}
		if err != nil {
			return nil, 0, storeError(err)
		}
		if !tiles.full() && gaps.after.Before(q.to) {
			noListing(time.Time{})
		}
		if pending && !tiles.full() {
			tiles.add(run)
		}
		cells := tiles.finish()
		if len(cells) > remaining && ordinal != 0 {
			break
		}
		rows[place] = GuideRow{Channel: channel, Cells: cells}
		start, end = min(start, place), max(end, place+1)
		remaining -= len(cells)
		if remaining <= 0 {
			break
		}
	}
	return rows[start:end], start, nil
}

func (r *Repository) fillGuidePrograms(ctx context.Context, rows []GuideRow) error {
	var ids []string
	var dest []*Program
	for _, row := range rows {
		for _, cell := range row.Cells {
			if cell.Program != nil && cell.Program.Origin != ProgramOriginPlaceholder {
				ids = append(ids, cell.Program.ID)
				dest = append(dest, cell.Program)
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	programs, err := r.db.Query(ctx, `
		SELECT p.* FROM unnest($1::text[]) WITH ORDINALITY AS c(id, place)
		CROSS JOIN LATERAL (SELECT `+programColumns+` FROM `+guidePrograms(ids)+` WHERE id = c.id) p
		ORDER BY c.place`, ids)
	if err != nil {
		return storeError(err)
	}
	defer programs.Close()
	for _, target := range dest {
		if !programs.Next() {
			if err := programs.Err(); err != nil {
				return storeError(err)
			}
			return errors.New("tv: guide program missing from snapshot")
		}
		if *target, err = scanProgram(programs); err != nil {
			return storeError(err)
		}
	}
	programs.Close()
	if err := programs.Err(); err != nil {
		return storeError(err)
	}
	return nil
}
