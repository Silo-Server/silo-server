package tv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
)

// clipsFixture is a channel of one-minute clips from two hours before the
// fixture's start to thirty hours after it, every tenth of them a file in a
// second library, with a five-minute guide minimum.
type clipsFixture struct {
	*projectionFixture
	clips             string
	adult, restricted access.Scope
}

func newClipsFixture(t *testing.T) *clipsFixture {
	t.Helper()
	f := &clipsFixture{projectionFixture: newProjectionFixture(t)}
	other := f.addLibrary(t, "other")
	open, elsewhere := f.addMovie(t, movie{Name: "clip", Folder: f.folderID}), f.addMovie(t, movie{Name: "elsewhere", Folder: other})
	f.clips = f.addChannel(t, "Clips", true, "")
	f.setGuideMinimum(t, f.clips, DefaultGuideMinSeconds)
	f.exec(t, `
		INSERT INTO tv_epg_programs (id, channel_id, start_at, end_at, title, origin, file_id)
		SELECT gen_random_uuid()::text, $1, $4::timestamptz + n * interval '1 minute', $4::timestamptz + (n + 1) * interval '1 minute', 'clip',
			'scheduled', CASE WHEN n % 10 = 7 THEN $3::bigint ELSE $2::bigint END
		FROM generate_series(-120, 30 * 60 - 1) AS n`, f.clips, open, elsewhere, f.start)
	f.adult, f.restricted = f.addProfile(t, "adult", false), f.addProfile(t, "restricted", false)
	f.restricted.AllowedLibraryIDs = []int{f.folderID}
	return f
}

func (f *projectionFixture) setGuideMinimum(t *testing.T, channelID string, seconds int) {
	t.Helper()
	ctx := context.Background()
	channel, err := f.repo.GetChannel(ctx, channelID)
	if err != nil {
		t.Fatalf("read channel: %v", err)
	}
	channel.GuideMinSeconds = seconds
	if _, err := f.repo.UpdateChannel(ctx, channel); err != nil {
		t.Fatalf("set the guide minimum: %v", err)
	}
}

// row reads one channel's guide row over [from, to).
func (f *projectionFixture) row(t *testing.T, profile access.Scope, channelID string, from, to time.Time) []GuideCell {
	t.Helper()
	guide, err := f.projector.GuideWindow(context.Background(), profile, []string{channelID}, from, to)
	if err != nil || len(guide.Rows) != 1 {
		t.Fatalf("guide: %d rows, %v", len(guide.Rows), err)
	}
	return guide.Rows[0].Cells
}

// requireTiles fails unless cells tile [from, to) without a gap.
func requireTiles(t *testing.T, cells []GuideCell, from, to time.Time) {
	t.Helper()
	at := from
	for _, cell := range cells {
		if !cell.StartAt.Equal(at) || !cell.EndAt.After(cell.StartAt) {
			t.Fatalf("cell %s-%s does not start where the one before ends (%s)", cell.StartAt, cell.EndAt, at)
		}
		at = cell.EndAt
	}
	if !at.Equal(to) {
		t.Fatalf("the cells end at %s, want %s", at, to)
	}
}

// TestGuideBlocksDoNotDependOnTheWindowDB pins that a block is a property of
// the schedule. Read through windows of every length that start at every
// odd offset, through pages and limits, and through the one-channel read,
// each block of a channel of one-minute clips is the same block: thirty
// programs from one UTC half-hour mark to the next, however the window cuts
// its cell. A day of the channel is forty-eight cells where it was 1,440.
func TestGuideBlocksDoNotDependOnTheWindowDB(t *testing.T) {
	f := newClipsFixture(t)
	ctx := context.Background()
	check := func(name string, cells []GuideCell, from, to time.Time) {
		t.Helper()
		requireTiles(t, cells, from, to)
		for _, cell := range cells {
			block := cell.Block
			if block == nil || cell.Program != nil || cell.MediaItemID != "" || cell.Unavailable != "" {
				t.Fatalf("%s: cell %s-%s is %+v; want a block and nothing else", name, cell.StartAt, cell.EndAt, cell)
			}
			if block.Programs != 30 || block.StartAt.Unix()%1800 != 0 || block.EndAt.Sub(block.StartAt) != guideBlockCadence ||
				block.StartAt.After(cell.StartAt) || block.EndAt.Before(cell.EndAt) {
				t.Fatalf("%s: cell %s-%s holds block %s-%s of %d; want the thirty clips of the half-hour the cell lies in",
					name, cell.StartAt, cell.EndAt, block.StartAt, block.EndAt, block.Programs)
			}
		}
	}
	for _, offset := range []time.Duration{0, time.Minute, 7 * time.Minute, 29*time.Minute + 30*time.Second, 30 * time.Minute, 44 * time.Minute, 26 * time.Hour} {
		for _, length := range []time.Duration{time.Second, 13 * time.Minute, time.Hour, 3 * time.Hour, 6 * time.Hour} {
			from := f.start.Add(offset)
			if to := from.Add(length); !to.After(f.start.Add(30 * time.Hour)) {
				check(fmt.Sprintf("a window of %s from +%s", length, offset), f.row(t, f.adult, f.clips, from, to), from, to)
			}
		}
	}
	day := 0
	for hour := 0; hour < 24; hour += 6 {
		from := f.start.Add(time.Duration(hour) * time.Hour)
		day += len(f.row(t, f.adult, f.clips, from, from.Add(6*time.Hour)))
	}
	if day != 48 {
		t.Errorf("a day of the clips channel is %d cells, want 48", day)
	}

	// The paged guide and the one-channel read give the same blocks at any
	// limit and offset.
	other := f.addChannel(t, "Other", true, "")
	collection := f.addCollection(t, "both", other, f.clips)
	from, to := f.start.Add(7*time.Minute), f.start.Add(2*time.Hour+7*time.Minute)
	want := f.row(t, f.adult, f.clips, from, to)
	for name, query := range map[string]GuideQuery{
		"one channel":             {ChannelID: f.clips, Limit: 25},
		"the second of two pages": {ChannelQuery: ChannelQuery{CollectionID: collection}, Offset: 1, Limit: 1},
		"one page of fifty":       {ChannelQuery: ChannelQuery{CollectionID: collection}, Limit: 50},
	} {
		query.From, query.To = from, to
		page, err := f.projector.GuidePage(ctx, f.adult, query)
		if err != nil || len(page.Rows) == 0 {
			t.Fatalf("%s: %d rows, %v", name, len(page.Rows), err)
		}
		got := page.Rows[len(page.Rows)-1]
		if got.Channel.ID != f.clips || len(got.Cells) != len(want) {
			t.Fatalf("%s: %d cells of %s, want the window read's %d", name, len(got.Cells), got.Channel.ID, len(want))
		}
		for i, cell := range got.Cells {
			if !cell.StartAt.Equal(want[i].StartAt) || !cell.EndAt.Equal(want[i].EndAt) || *cell.Block != *want[i].Block {
				t.Errorf("%s: cell %d is %s-%s %+v, the window read has %s-%s %+v", name, i, cell.StartAt, cell.EndAt, cell.Block, want[i].StartAt, want[i].EndAt, want[i].Block)
			}
		}
	}

	// With the minimum turned off the row is its programs again, and the
	// profile's lineup revision moved, so a client drops the pages it holds.
	before := f.revision(t, f.adult)
	f.setGuideMinimum(t, f.clips, 0)
	if cells := f.row(t, f.adult, f.clips, f.start, f.start.Add(time.Hour)); len(cells) != 60 || cells[0].Program == nil || cells[0].Block != nil {
		t.Errorf("with a minimum of zero an hour is %d cells; want its sixty programs", len(cells))
	}
	if f.revision(t, f.adult) == before {
		t.Errorf("the lineup revision did not move when the channel's guide minimum changed")
	}
}

// TestGuideBlocksShowOnlyWhatTheProfileMayPlayDB pins what a block tells a
// profile that may not play every program of a run. Every tenth clip is a
// file in a library the restricted profile cannot see. For that profile the
// clip's minute is unavailable time, exactly as when programs are shown one
// by one, and it parts the run: the blocks on either side count and span
// only programs the profile may play, so nothing of the hidden clip, not
// even that it is one program, is in a block. The unrestricted profile's
// blocks are whole.
func TestGuideBlocksShowOnlyWhatTheProfileMayPlayDB(t *testing.T) {
	f := newClipsFixture(t)
	from, to := f.start, f.start.Add(time.Hour)
	cells := f.row(t, f.restricted, f.clips, from, to)
	requireTiles(t, cells, from, to)
	programs, hidden := 0, 0
	for _, cell := range cells {
		minute := int(cell.StartAt.Sub(f.start) / time.Minute)
		switch {
		case cell.Block != nil:
			programs += cell.Block.Programs
			// A block lies between two hidden minutes (7, 17, 27, …) and
			// within its half-hour.
			length := cell.Block.EndAt.Sub(cell.Block.StartAt)
			if length != time.Duration(cell.Block.Programs)*time.Minute || !cell.Block.StartAt.Equal(cell.StartAt) || !cell.Block.EndAt.Equal(cell.EndAt) {
				t.Errorf("block %s-%s of %d in cell %s-%s; want the cell's own programs, a minute each", cell.Block.StartAt, cell.Block.EndAt, cell.Block.Programs, cell.StartAt, cell.EndAt)
			}
			for m := minute; m < minute+cell.Block.Programs; m++ {
				if m%10 == 7 {
					t.Errorf("the block from minute %d spans minute %d, whose clip the profile may not play", minute, m)
				}
			}
		case cell.Program != nil:
			t.Errorf("minute %d is a program cell; every admitted clip here has an admitted neighbor in its half-hour", minute)
		default:
			hidden++
			if minute%10 != 7 || cell.EndAt.Sub(cell.StartAt) != time.Minute || cell.Unavailable != UnavailableNoProgram || cell.MediaItemID != "" {
				t.Errorf("unavailable cell %s-%s at minute %d: %+v; want the one hidden minute and nothing of its clip", cell.StartAt, cell.EndAt, minute, cell)
			}
		}
	}
	if programs != 54 || hidden != 6 {
		t.Errorf("the restricted profile's hour: %d programs in blocks and %d unavailable minutes; want 54 and 6", programs, hidden)
	}
	// Shown one by one the same hour gives the same programs and the same gaps.
	f.setGuideMinimum(t, f.clips, 0)
	shown, gaps := 0, 0
	for _, cell := range f.row(t, f.restricted, f.clips, from, to) {
		if cell.Program != nil {
			shown++
		} else {
			gaps++
		}
	}
	if shown != programs || gaps != hidden {
		t.Errorf("one by one the hour is %d programs and %d gaps; the blocks said %d and %d", shown, gaps, programs, hidden)
	}
	f.setGuideMinimum(t, f.clips, DefaultGuideMinSeconds)
	if cells := f.row(t, f.adult, f.clips, from, to); len(cells) != 2 || cells[0].Block == nil || cells[0].Block.Programs != 30 {
		t.Errorf("the unrestricted profile's hour is %d cells; want two whole blocks", len(cells))
	}
	// A minimum that leaves one admitted clip alone between two hidden
	// minutes cannot arise here; a channel of two-minute clips does it.
	lone := f.addChannel(t, "Lone", true, "")
	f.setGuideMinimum(t, lone, DefaultGuideMinSeconds)
	slots := f.addSlots(t, lone, f.addMovie(t, movie{Name: "long", Folder: f.folderID}))
	f.exec(t, `UPDATE tv_epg_programs SET end_at = start_at + interval '2 minutes' WHERE id = $1`, slots[0].ID)
	if cells := f.row(t, f.adult, lone, f.start, f.start.Add(10*time.Minute)); len(cells) != 2 || cells[0].Program == nil || cells[0].Program.ID != slots[0].ID || cells[0].MediaItemID == "" {
		t.Errorf("a short program with no neighbor: %+v; want it as a program with its item", cells)
	}
}

// TestGuideBlocksLeaveTheProgramOnAirAloneDB pins what merging does not
// touch. On a channel whose guide row is all blocks, a tune and the on-now
// read answer the one-minute program that is playing with its own end, the
// program read finds a program inside a block by its id, and a guide page
// skips the program detail query when it holds only blocks.
func TestGuideBlocksLeaveTheProgramOnAirAloneDB(t *testing.T) {
	f := newClipsFixture(t)
	ctx := context.Background()
	at := f.start.Add(3*time.Minute + 20*time.Second)
	tune, err := f.projector.CanTune(ctx, f.adult, f.clips, at)
	if err != nil || tune.Program == nil || !tune.Program.StartAt.Equal(f.start.Add(3*time.Minute)) || !tune.Program.EndAt.Equal(f.start.Add(4*time.Minute)) ||
		tune.Position != 20*time.Second || tune.MediaItemID == "" {
		t.Fatalf("tune = %+v, %v; want the clip that started three minutes in, twenty seconds into it", tune, err)
	}
	page, err := f.projector.OnNow(ctx, f.adult, OnNowQuery{Limit: MaxScheduledChannels, At: at})
	if err != nil {
		t.Fatalf("on now: %v", err)
	}
	row, ok := onNowRow(page, f.clips)
	if !ok || row.Now.Program == nil || row.Now.Program.ID != tune.Program.ID || row.Next == nil || row.Next.Block != nil ||
		row.Next.Program == nil || !row.Next.Program.StartAt.Equal(f.start.Add(4*time.Minute)) {
		t.Errorf("on now = %+v next %+v; want the tuned clip and the clip after it, neither a block", row.Now.Program, row.Next)
	}
	read, err := f.projector.VisibleProgram(ctx, f.adult, tune.Program.ID)
	if err != nil || read.ID != tune.Program.ID || read.MediaItemID != tune.MediaItemID {
		t.Errorf("the program read of a clip inside a block: %+v, %v; want the clip", read, err)
	}
	if _, err := f.projector.VisibleProgram(ctx, f.restricted, f.hiddenClip(t)); !errors.Is(err, ErrNotFound) {
		t.Errorf("the program read of a clip the profile may not play: %v, want ErrNotFound", err)
	}

	config, err := pgxpool.ParseConfig(os.Getenv("SILO_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatalf("parse test database url: %v", err)
	}
	counted := &statements{}
	config.ConnConfig.Tracer = counted
	traced, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(traced.Close)
	projector := NewProjector(NewRepository(traced))
	cost := func() int64 {
		before := counted.n.Load()
		if _, err := projector.GuidePage(ctx, f.adult, GuideQuery{ChannelID: f.clips, Limit: 1, From: f.start, To: f.start.Add(6 * time.Hour)}); err != nil {
			t.Fatalf("guide page: %v", err)
		}
		return counted.n.Load() - before
	}
	merged := cost()
	f.setGuideMinimum(t, f.clips, 0)
	if plain := cost(); merged != 7 || plain != 8 {
		t.Errorf("a guide page of twelve blocks ran %d statements and of 360 programs %d; want 7 and 8", merged, plain)
	}
}

// hiddenClip is the id of a clip whose file is in the second library.
func (f *clipsFixture) hiddenClip(t *testing.T) string {
	t.Helper()
	var id string
	if err := f.pool.QueryRow(context.Background(), `SELECT id FROM tv_epg_programs WHERE channel_id = $1 AND start_at = $2`,
		f.clips, f.start.Add(7*time.Minute)).Scan(&id); err != nil {
		t.Fatalf("find the hidden clip: %v", err)
	}
	return id
}

// TestChannelGuideMinimumDefaultsInTheStoreDB pins the column: a channel row
// written without the setting has the default of five minutes, and the store
// refuses a value outside the setting's range whatever wrote it.
func TestChannelGuideMinimumDefaultsInTheStoreDB(t *testing.T) {
	f := newProjectionFixture(t)
	ctx := context.Background()
	id := f.prefix + "legacy"
	f.exec(t, `INSERT INTO tv_channels (id, source_id, source_channel_id, name) VALUES ($1, $2, $1, $1)`, id, ScheduledSourceID)
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM tv_channels WHERE id = $1`, id) })
	channel, err := f.repo.GetChannel(ctx, id)
	if err != nil || channel.GuideMinSeconds != DefaultGuideMinSeconds {
		t.Fatalf("a row written without the setting has %d seconds, %v; want %d", channel.GuideMinSeconds, err, DefaultGuideMinSeconds)
	}
	admin, err := f.repo.GetAdminChannel(ctx, id)
	if err != nil || admin.GuideMinSeconds != DefaultGuideMinSeconds {
		t.Errorf("the admin read has %d seconds, %v", admin.GuideMinSeconds, err)
	}
	for _, seconds := range []int{-1, MaxGuideMinSeconds + 1} {
		channel.GuideMinSeconds = seconds
		if _, err := f.repo.UpdateChannel(ctx, channel); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("storing %d seconds: %v, want ErrInvalidInput", seconds, err)
		}
	}
	channel.GuideMinSeconds = MaxGuideMinSeconds
	if stored, err := f.repo.UpdateChannel(ctx, channel); err != nil || stored.GuideMinSeconds != MaxGuideMinSeconds {
		t.Errorf("storing the maximum: %d, %v", stored.GuideMinSeconds, err)
	}
}

// layPrograms puts programs of the given lengths end to end on a channel
// from at, repeating the pattern until the timeline passes until, all of
// one file.
func (f *projectionFixture) layPrograms(t *testing.T, channelID string, fileID int, at, until time.Time, pattern ...time.Duration) {
	t.Helper()
	for i := 0; at.Before(until); i++ {
		length := pattern[i%len(pattern)]
		if _, err := f.repo.CreateProgram(context.Background(), Program{ChannelID: channelID, StartAt: at, EndAt: at.Add(length),
			Title: "program", Origin: ProgramOriginScheduled, FileID: &fileID}); err != nil {
			t.Fatalf("create slot: %v", err)
		}
		at = at.Add(length)
	}
}

// A page must stop at the first row the cell budget cannot hold. Keep a
// single extra cell when the first channel alone runs over, so the wire
// renderer can report the shorter end.
func TestDenseGuidePageStopsAtCellBudgetDB(t *testing.T) {
	f := newProjectionFixture(t)
	profile := f.addProfile(t, "guide", false)
	file := f.addMovie(t, movie{Name: "clip", Folder: f.folderID})
	dense := f.channelID
	other := f.addChannel(t, "Other", true, "")
	f.setGuideMinimum(t, dense, 0)
	f.exec(t, `
		INSERT INTO tv_epg_programs (id, channel_id, start_at, end_at, title, origin, file_id)
		SELECT gen_random_uuid()::text, $1, $3::timestamptz + n * interval '10 seconds',
			$3::timestamptz + (n + 1) * interval '10 seconds', 'clip', 'scheduled', $2
		FROM generate_series(0,2159) AS n`, dense, file, f.start)
	collection := f.addCollection(t, "dense", other, dense, f.addChannel(t, "Last", true, ""))
	for name, pos := range map[string]ListPosition{
		"forward": {Offset: 1}, "backward": {Offset: 2, Backward: true}, "around": {Around: dense},
	} {
		page, err := f.projector.GuidePage(t.Context(), profile, GuideQuery{ChannelQuery: ChannelQuery{CollectionID: collection},
			ListPosition: pos, Limit: 3, From: f.start, To: f.start.Add(6 * time.Hour)})
		if err != nil || page.Offset != 1 || page.Channels != 3 || len(page.Rows) != 1 || page.Rows[0].Channel.ID != dense || len(page.Rows[0].Cells) != MaxGuideCells+1 {
			t.Fatalf("%s: got %d rows at offset %d of %d, %v", name, len(page.Rows), page.Offset, page.Channels, err)
		}
		cells := page.Rows[0].Cells
		requireTiles(t, cells, f.start, f.start.Add((MaxGuideCells+1)*10*time.Second))
		if cells[MaxGuideCells-1].Program == nil || cells[MaxGuideCells-1].MediaItemID == "" {
			t.Errorf("%s: last program within the budget is missing", name)
		}
	}
}

// TestGuideBlocksAreWholeAtTheEdgeOfTheReadDB sends through the real read
// the cases that depend on how far the guide reads around its window. One
// channel, under an hour's minimum, repeats a five-minute program, a
// fifty-nine-minute one and a film, starting off the half-hour: its blocks
// are a short program and a long one, so a window that starts in the long
// one's last minutes finds the block's start more than an hour back.
// Another is clips of a hundred seconds off the half-hour, one endless run
// far longer than any read reaches back. A third has the smallest minimum
// and shares the page. For windows that start every few minutes across four
// hours, read alone and on one page with the others, every cell is the cell
// of one read of the whole day: the same block with the same span and
// count, or the same program.
func TestGuideBlocksAreWholeAtTheEdgeOfTheReadDB(t *testing.T) {
	f := newProjectionFixture(t)
	ctx := context.Background()
	file := f.addMovie(t, movie{Name: "any", Folder: f.folderID})
	adult := f.addProfile(t, "adult", false)
	from, until := f.start.Add(-3*time.Hour), f.start.Add(9*time.Hour)
	long, clips, small := f.channelID, f.addChannel(t, "Clips", true, ""), f.addChannel(t, "Small", true, "")
	f.setGuideMinimum(t, long, MaxGuideMinSeconds)
	f.setGuideMinimum(t, clips, DefaultGuideMinSeconds)
	f.setGuideMinimum(t, small, 60)
	f.layPrograms(t, long, file, from.Add(2*time.Minute), until, 5*time.Minute, 59*time.Minute, 61*time.Minute)
	f.layPrograms(t, clips, file, from.Add(7*time.Minute+30*time.Second), until, 100*time.Second)
	f.layPrograms(t, small, file, from, until, 40*time.Second, 40*time.Second, 10*time.Minute)
	collection := f.addCollection(t, "page", long, clips, small)

	type cellKey struct {
		block    bool
		start    time.Time
		end      time.Time
		programs int
		id       string
	}
	keyOf := func(cell GuideCell) cellKey {
		switch {
		case cell.Block != nil:
			return cellKey{block: true, start: cell.Block.StartAt, end: cell.Block.EndAt, programs: cell.Block.Programs}
		case cell.Program != nil:
			return cellKey{start: cell.Program.StartAt, end: cell.Program.EndAt, id: cell.Program.ID}
		}
		return cellKey{start: cell.StartAt, end: cell.EndAt}
	}
	blocks := map[string]int{}
	for _, channel := range []string{long, clips, small} {
		whole := map[cellKey]bool{}
		for _, cell := range f.row(t, adult, channel, from.Add(time.Hour), until.Add(-time.Hour)) {
			whole[keyOf(cell)] = true
			if cell.Block != nil {
				blocks[channel]++
			}
		}
		for offset := time.Duration(0); offset < 4*time.Hour; offset += 3*time.Minute + 17*time.Second {
			start := f.start.Add(offset)
			end := start.Add(20*time.Minute + offset/7)
			alone := f.row(t, adult, channel, start, end)
			requireTiles(t, alone, start, end)
			page, err := f.projector.GuidePage(ctx, adult, GuideQuery{ChannelQuery: ChannelQuery{CollectionID: collection}, Limit: 50, From: start, To: end})
			if err != nil {
				t.Fatalf("guide page: %v", err)
			}
			var paged []GuideCell
			for _, row := range page.Rows {
				if row.Channel.ID == channel {
					paged = row.Cells
				}
			}
			if len(paged) != len(alone) {
				t.Fatalf("channel %s from +%s: %d cells on the page, %d alone", channel, offset, len(paged), len(alone))
			}
			for i, cell := range alone {
				if key := keyOf(cell); !whole[key] {
					t.Fatalf("channel %s, window from +%s: cell %s-%s is %+v, which the read of the whole day does not hold", channel, offset, cell.StartAt, cell.EndAt, key)
				}
				if keyOf(paged[i]) != keyOf(cell) {
					t.Fatalf("channel %s from +%s: cell %d is %+v on the page and %+v alone", channel, offset, i, keyOf(paged[i]), keyOf(cell))
				}
			}
		}
	}
	// Each channel has blocks, or the comparison says nothing: the long
	// channel's are a five-minute program with a fifty-nine-minute one.
	if blocks[long] == 0 || blocks[clips] == 0 || blocks[small] == 0 {
		t.Errorf("blocks in the whole-day read: %v; want some on each channel", blocks)
	}
}
