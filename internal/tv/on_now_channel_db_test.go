package tv

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
)

// oneChannel reads one channel's on-now row with five programs after it.
func (f *projectionFixture) oneChannel(t *testing.T, profile access.Scope, channelID string, at time.Time) OnNowRow {
	t.Helper()
	page, err := f.projector.OnNow(context.Background(), profile, OnNowQuery{ChannelID: channelID, Limit: 1, At: at, Upcoming: MaxOnNowUpcoming})
	if err != nil || len(page.Rows) != 1 || page.Channels != 1 || page.Rows[0].Now.Channel.ID != channelID {
		t.Fatalf("on now of one channel: %d rows of %d, %v", len(page.Rows), page.Channels, err)
	}
	return page.Rows[0]
}

// minutesOf writes a row as the minutes after start its programs begin at:
// "3 | 4 5 6 8 9" is the program on air and those after it, "-" nothing on
// air. It fails on a block, and on a program that is not one minute long.
func minutesOf(t *testing.T, start time.Time, row OnNowRow) string {
	t.Helper()
	minute := func(cell GuideCell) string {
		if cell.Block != nil || cell.Program == nil || cell.Program.EndAt.Sub(cell.Program.StartAt) != time.Minute || cell.MediaItemID == "" {
			t.Fatalf("an upcoming entry is %+v; want one program of a minute with its item", cell)
		}
		return strconv.Itoa(int(cell.Program.StartAt.Sub(start) / time.Minute))
	}
	now := "-"
	if row.Now.Program != nil {
		now = strconv.Itoa(int(row.Now.Program.StartAt.Sub(start) / time.Minute))
	}
	var after []string
	for _, cell := range row.Upcoming {
		after = append(after, minute(cell))
	}
	return now + " | " + strings.Join(after, " ")
}

// TestOnNowOfOneChannelNamesRealProgramsDB pins the read of one channel's
// program on air and those after it, on a channel of one-minute clips whose
// guide row is all blocks. It answers the clip that is playing, which is
// the tune's answer, and the five clips after it, each a single program
// with its own start and end, never a block. For a profile that may not
// play every tenth clip, a hidden clip is in no list: its minute is passed
// over, and while it is on air nothing is, with the programs after it still
// listed. The first of the list is the row's next.
func TestOnNowOfOneChannelNamesRealProgramsDB(t *testing.T) {
	f := newClipsFixture(t)
	ctx := context.Background()
	at := func(minute, second int) time.Time {
		return f.start.Add(time.Duration(minute)*time.Minute + time.Duration(second)*time.Second)
	}
	for name, c := range map[string]struct {
		profile access.Scope
		at      time.Time
		want    string
	}{
		"every clip playable":                  {f.adult, at(3, 20), "3 | 4 5 6 7 8"},
		"across a half-hour mark":              {f.adult, at(28, 0), "28 | 29 30 31 32 33"},
		"a hidden clip is passed over":         {f.restricted, at(5, 20), "5 | 6 8 9 10 11"},
		"while a hidden clip is on air":        {f.restricted, at(7, 20), "- | 8 9 10 11 12"},
		"two hidden clips within the list":     {f.restricted, at(16, 0), "16 | 18 19 20 21 22"},
		"the last second before a hidden clip": {f.restricted, at(6, 59), "6 | 8 9 10 11 12"},
	} {
		row := f.oneChannel(t, c.profile, f.clips, c.at)
		if got := minutesOf(t, f.start, row); got != c.want {
			t.Errorf("%s: %s; want %s", name, got, c.want)
		}
		tune, err := f.projector.CanTune(ctx, c.profile, f.clips, c.at)
		if err != nil || onNowLine(row.Now) != onNowLine(tune) {
			t.Errorf("%s: on air %s, a tune %s (%v)", name, onNowLine(row.Now), onNowLine(tune), err)
		}
		if row.Next == nil || len(row.Upcoming) == 0 || row.Next.Program.ID != row.Upcoming[0].Program.ID {
			t.Errorf("%s: next %+v is not the first of the list", name, row.Next)
		}
	}
	// The list is as long as asked, and absent when not asked for: the
	// lineup read without the parameter is what it was.
	for want := 0; want <= MaxOnNowUpcoming; want++ {
		page, err := f.projector.OnNow(ctx, f.adult, OnNowQuery{ChannelID: f.clips, Limit: 1, At: at(3, 20), Upcoming: want})
		if err != nil || len(page.Rows[0].Upcoming) != want || page.Rows[0].Next == nil {
			t.Errorf("a list of %d: %d programs, %v", want, len(page.Rows[0].Upcoming), err)
		}
	}
	listed, err := f.projector.OnNow(ctx, f.adult, OnNowQuery{Limit: MaxScheduledChannels, At: at(3, 20), Upcoming: 3})
	if err != nil {
		t.Fatalf("on now: %v", err)
	}
	if row, ok := onNowRow(listed, f.clips); !ok || minutesOf(t, f.start, row) != "3 | 4 5 6" {
		t.Errorf("the lineup read with a list of three: %v", ok)
	}
	if _, err := f.projector.OnNow(ctx, f.adult, OnNowQuery{ChannelID: f.clips, Limit: 1, At: at(3, 20), Upcoming: MaxOnNowUpcoming + 1}); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("a list longer than the most: %v, want ErrInvalidInput", err)
	}
}

// TestOnNowOfOneChannelFollowsTheChannelReadDB pins which channels the read
// of one channel answers for: exactly those the channel read answers for.
// A channel the profile took out of its lists by hiding its only collection
// has a row, marked not listed, though the lineup read leaves it out. A
// channel with nothing scheduled, and one whose files are all missing, have
// a row with nothing on air and nothing after. A channel a child was not
// granted, one that is turned off and an id no channel has answer
// ErrNotFound, each at the cost of the channel read, so neither the answer
// nor how long it takes tells a withheld channel from one that never was.
// A read that finds its channel runs the statements a lineup page runs.
func TestOnNowOfOneChannelFollowsTheChannelReadDB(t *testing.T) {
	f := newClipsFixture(t)
	ctx := context.Background()
	at := f.start.Add(3*time.Minute + 20*time.Second)
	empty, gone, off := f.addChannel(t, "Empty", true, ""), f.addChannel(t, "Gone", true, ""), f.addChannel(t, "Off", false, "")
	f.addSlots(t, gone, f.addMovie(t, movie{Name: "gone", Folder: f.folderID, Missing: true}), f.addMovie(t, movie{Name: "gone-too", Folder: f.folderID, Missing: true}))
	f.addSlots(t, off, f.addMovie(t, movie{Name: "off", Folder: f.folderID}))
	collection := f.addCollection(t, "clips", f.clips)
	child := f.addProfile(t, "child", true)

	for name, id := range map[string]string{"nothing scheduled": empty, "files missing": gone} {
		if row := f.oneChannel(t, f.adult, id, at); row.Now.Program != nil || row.Now.Unavailable != UnavailableNoProgram || row.Now.MediaItemID != "" || row.Next != nil || len(row.Upcoming) != 0 {
			t.Errorf("%s: %+v, next %+v, %d after; want nothing on air and nothing after", name, row.Now, row.Next, len(row.Upcoming))
		}
	}
	if err := f.projector.SetCollectionHidden(ctx, f.adult, collection, true); err != nil {
		t.Fatalf("hide collection: %v", err)
	}
	lineup, err := f.projector.OnNow(ctx, f.adult, OnNowQuery{Limit: MaxScheduledChannels, At: at})
	if _, listed := onNowRow(lineup, f.clips); err != nil || listed {
		t.Fatalf("the lineup read holds the unlisted channel = %v, %v; want it left out", listed, err)
	}
	if row := f.oneChannel(t, f.adult, f.clips, at); row.Now.Channel.Listed || minutesOf(t, f.start, row) != "3 | 4 5 6 7 8" {
		t.Errorf("the unlisted channel's row: listed %v, %s; want it not listed, with its programs", row.Now.Channel.Listed, minutesOf(t, f.start, row))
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
	// A child's first read on a server runs twice and reads the guide's
	// ratings (withRatings): none of what is measured here.
	if _, _, err := projector.VisibleChannels(ctx, child, ChannelQuery{}); err != nil {
		t.Fatalf("the child's first read: %v", err)
	}
	cost := func(read func() error) (int64, error) {
		before := counted.n.Load()
		err := read()
		return counted.n.Load() - before, err
	}
	one := func(profile access.Scope, id string) func() error {
		return func() error {
			_, err := projector.OnNow(ctx, profile, OnNowQuery{ChannelID: id, Limit: 1, At: at, Upcoming: MaxOnNowUpcoming})
			return err
		}
	}
	for name, c := range map[string]struct {
		profile access.Scope
		id      string
	}{"a channel a child was not granted": {child, f.clips}, "a channel that is turned off": {f.adult, off}, "an id no channel has": {f.adult, "no-such-channel"}, "an id that cannot be stored": {f.adult, "bad\x00id"}} {
		readCost, readErr := cost(one(c.profile, c.id))
		channelCost, channelErr := cost(func() error { _, err := projector.VisibleChannel(ctx, c.profile, c.id); return err })
		if !errors.Is(readErr, ErrNotFound) || !errors.Is(channelErr, ErrNotFound) || readCost != channelCost {
			t.Errorf("%s: on-now %v in %d statements, the channel read %v in %d; want ErrNotFound from both at one cost", name, readErr, readCost, channelErr, channelCost)
		}
	}
	found, err := cost(one(f.adult, f.clips))
	page, _ := cost(func() error {
		_, err := projector.OnNow(ctx, f.adult, OnNowQuery{Limit: MaxScheduledChannels, At: at})
		return err
	})
	if err != nil || found != 8 || page != 8 {
		t.Errorf("one channel with five after ran %d statements and a lineup page %d (%v); want 8 for both", found, page, err)
	}
}
