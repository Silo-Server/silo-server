package tv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/database/dbtest"
)

// TestGuidePagesCoverTheListedChannelsOnceDB pins the guide's paging against
// the real store: read a few channels at a time, the pages hold every channel
// the profile lists for the query exactly once, in the list's order, each
// with cells that tile the window, and say how many channels the list has. A
// child profile with no grant has no row and no channel to page over.
func TestGuidePagesCoverTheListedChannelsOnceDB(t *testing.T) {
	// Its pages carry the lineup's revision, of every channel of the
	// database: in a database of its own, no other test's channel moves it
	// between two pages.
	f := newProjectionFixtureOn(t, newScheduleFixtureAt(t, dbtest.Own(t)))
	ctx := context.Background()
	channels := []string{f.channelID}
	for i := range 6 {
		channels = append(channels, f.addChannel(t, fmt.Sprintf("Paged %d", i), true, ""))
	}
	collection := f.addCollection(t, "paged", channels...)
	f.addSlots(t, channels[3], f.addMovie(t, movie{Name: "paged", Folder: f.folderID}))
	adult, child := f.addProfile(t, "adult", false), f.addProfile(t, "child", true)
	query := GuideQuery{ChannelQuery: ChannelQuery{CollectionID: collection}, Limit: 3, From: f.start, To: f.start.Add(2 * time.Hour)}

	listed, revision, err := f.projector.VisibleChannels(ctx, adult, query.ChannelQuery)
	if err != nil {
		t.Fatalf("visible channels: %v", err)
	}
	var want, got []string
	for _, channel := range listed {
		want = append(want, channel.ID)
	}
	if len(want) != len(channels) {
		t.Fatalf("the profile lists %d channels of the collection, want %d", len(want), len(channels))
	}
	for query.Offset = 0; query.Offset < len(want); query.Offset += query.Limit {
		page, err := f.projector.GuidePage(ctx, adult, query)
		if err != nil {
			t.Fatalf("guide page at %d: %v", query.Offset, err)
		}
		if page.Channels != len(want) || page.LineupRevision != revision {
			t.Errorf("page at %d: %d channels at revision %s, want %d at %s", query.Offset, page.Channels, page.LineupRevision, len(want), revision)
		}
		for _, row := range page.Rows {
			got = append(got, row.Channel.ID)
			cells := row.Cells
			tiles := len(cells) > 0 && cells[0].StartAt.Equal(query.From) && cells[len(cells)-1].EndAt.Equal(query.To)
			for i := 1; i < len(cells); i++ {
				tiles = tiles && cells[i].StartAt.Equal(cells[i-1].EndAt)
			}
			if !tiles {
				t.Errorf("cells of %s do not tile the window: %+v", row.Channel.ID, cells)
			}
			if onAir := cells[0].Program != nil; onAir != (row.Channel.ID == channels[3]) {
				t.Errorf("channel %s has a program on air = %v", row.Channel.ID, onAir)
			}
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("pages hold channels %v, want the listed %v", got, want)
	}
	if past, err := f.projector.GuidePage(ctx, adult, query); err != nil || len(past.Rows) != 0 || past.Channels != len(want) {
		t.Errorf("a page past the end = %d rows, %v; want none and no error", len(past.Rows), err)
	}

	query.ChannelQuery, query.Offset = ChannelQuery{}, 0
	empty, err := f.projector.GuidePage(ctx, child, query)
	if err != nil || len(empty.Rows) != 0 || empty.Channels != 0 {
		t.Errorf("guide of a child with no grant = %d rows of %d channels, %v; want none", len(empty.Rows), empty.Channels, err)
	}
}

// statements is a pgx tracer that counts the statements a pool runs.
type statements struct{ n atomic.Int64 }

func (s *statements) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	s.n.Add(1)
	return ctx
}

func (*statements) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// TestWithheldProgramReadsAsMissingDB pins what a profile can learn by
// asking for a program by id. A slot whose file is in a library the profile
// cannot see, a slot on a channel a child was not granted, and an id no slot
// has all answer ErrNotFound, and each costs the database the same number of
// statements as the others, so neither the answer nor how long it takes
// tells a withheld slot from one that never existed. A slot the profile may
// play is returned with the catalog item it plays.
func TestWithheldProgramReadsAsMissingDB(t *testing.T) {
	f := newProjectionFixture(t)
	ctx := context.Background()
	other := f.addLibrary(t, "other")
	open := f.addMovie(t, movie{Name: "open", Folder: f.folderID})
	hidden := f.addMovie(t, movie{Name: "hidden", Folder: other})
	slots := f.addSlots(t, f.channelID, open, hidden)
	restricted, child := f.addProfile(t, "restricted", false), f.addProfile(t, "child", true)
	restricted.AllowedLibraryIDs = []int{f.folderID}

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
	read := func(scope string, id string) (VisibleProgram, int64, error) {
		profile := restricted
		if scope == "child" {
			profile = child
		}
		before := counted.n.Load()
		program, err := projector.VisibleProgram(ctx, profile, id)
		return program, counted.n.Load() - before, err
	}

	shown, cost, err := read("restricted", slots[0].ID)
	if err != nil || shown.ID != slots[0].ID || shown.MediaItemID != f.prefix+"open" {
		t.Fatalf("a slot the profile may play = %+v, %v; want it with its movie's id", shown, err)
	}
	for name, c := range map[string]struct{ profile, id string }{
		"a slot whose file is in a library the profile cannot see": {"restricted", slots[1].ID},
		"an id no slot has":                                        {"restricted", "no-such-program"},
		"an id the database refuses as text":                       {"restricted", "bad\x00id"},
		"a child's read of a slot on a channel it was not granted": {"child", slots[0].ID},
		"a child's read of an id no slot has":                      {"child", "no-such-program"},
	} {
		program, got, err := read(c.profile, c.id)
		if !errors.Is(err, ErrNotFound) || program.ID != "" || program.MediaItemID != "" {
			t.Errorf("%s = %+v, %v; want ErrNotFound and nothing of the slot", name, program, err)
		}
		if got != cost {
			t.Errorf("%s ran %d statements, a slot that is shown %d: the difference tells them apart", name, got, cost)
		}
	}
}

// TestOnlyAScheduledSlotNamesItsCatalogItemDB pins which programs name a
// catalog item. A scheduled channel's slot plays a library file and names
// the item; a slot from guide data describes a broadcast, and names none
// even when its row points at a file the profile may play: it would hand a
// client a library title as if the broadcast were that title.
func TestOnlyAScheduledSlotNamesItsCatalogItemDB(t *testing.T) {
	f := newProjectionFixture(t)
	ctx := context.Background()
	file := f.addMovie(t, movie{Name: "open", Folder: f.folderID})
	scheduled := f.addSlots(t, f.channelID, file)[0]
	broadcast, err := f.repo.CreateProgram(ctx, Program{
		ChannelID: f.channelID, StartAt: f.start.Add(time.Hour), EndAt: f.start.Add(2 * time.Hour),
		Title: "broadcast", Rating: "TV-G", Origin: ProgramOriginXMLTV, FileID: &file,
	})
	if err != nil {
		t.Fatalf("create broadcast slot: %v", err)
	}
	adult := f.addProfile(t, "adult", false)

	shown, err := f.projector.VisibleProgram(ctx, adult, scheduled.ID)
	if err != nil || shown.MediaItemID != f.prefix+"open" {
		t.Errorf("a scheduled slot = %q, %v; want its movie's id", shown.MediaItemID, err)
	}
	shown, err = f.projector.VisibleProgram(ctx, adult, broadcast.ID)
	if err != nil || shown.ID != broadcast.ID || shown.MediaItemID != "" {
		t.Errorf("a broadcast slot = %+v, %v; want the slot with no catalog item", shown, err)
	}
}
