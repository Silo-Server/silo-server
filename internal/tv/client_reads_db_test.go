package tv

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
)

// TestTuneNamesTheItemTheProgramReadNamesDB pins the catalog item a tune
// answers with, against the real store: for a slot on air it is the item
// VisibleProgram names for that slot and profile, so a client that tunes
// needs no program read. A tune answers it under the program read's rule
// and no other. Where the program read is not found for the profile (a file
// in a library it cannot see, a file that went missing) the tune names no
// item, and neither does a slot from guide data, whose row can point at a
// library file.
func TestTuneNamesTheItemTheProgramReadNamesDB(t *testing.T) {
	f := newProjectionFixture(t)
	ctx := context.Background()
	other := f.addLibrary(t, "other")
	open := f.addMovie(t, movie{Name: "open", Folder: f.folderID})
	hidden := f.addMovie(t, movie{Name: "hidden", Folder: other})
	missing := f.addMovie(t, movie{Name: "missing", Folder: f.folderID, Missing: true})
	slots := f.addSlots(t, f.channelID, open, hidden, missing)
	broadcast, err := f.repo.CreateProgram(ctx, Program{
		ChannelID: f.channelID, StartAt: f.start.Add(3 * time.Hour), EndAt: f.start.Add(4 * time.Hour),
		Title: "broadcast", Rating: "TV-G", Origin: ProgramOriginXMLTV, FileID: &open,
	})
	if err != nil {
		t.Fatalf("create broadcast slot: %v", err)
	}
	adult, restricted := f.addProfile(t, "adult", false), f.addProfile(t, "restricted", false)
	restricted.AllowedLibraryIDs = []int{f.folderID}

	for name, c := range map[string]struct {
		slot     Program
		wantItem string
	}{
		"a slot the profile may play":                {slots[0], f.prefix + "open"},
		"a slot in a library the profile cannot see": {slots[1], ""},
		"a slot whose file went missing":             {slots[2], ""},
		"a slot from guide data with a file":         {broadcast, ""},
	} {
		tune, err := f.projector.CanTune(ctx, restricted, f.channelID, c.slot.StartAt.Add(10*time.Minute))
		if err != nil {
			t.Fatalf("%s: tune: %v", name, err)
		}
		read, readErr := f.projector.VisibleProgram(ctx, restricted, c.slot.ID)
		if tune.MediaItemID != c.wantItem || tune.MediaItemID != read.MediaItemID {
			t.Errorf("%s: tune names item %q, the program read %q (%v); want %q from both", name, tune.MediaItemID, read.MediaItemID, readErr, c.wantItem)
		}
		if _, playable := tune.PlayableFile(); playable != (c.wantItem != "") {
			t.Errorf("%s: tune offers a file = %v with item %q; want an item exactly with a file", name, playable, tune.MediaItemID)
		}
	}
	// The same slot, read by a profile that may play it, names its item.
	tune, err := f.projector.CanTune(ctx, adult, f.channelID, slots[1].StartAt.Add(10*time.Minute))
	if err != nil || tune.MediaItemID != f.prefix+"hidden" {
		t.Errorf("an unrestricted profile's tune of the second slot names %q, %v; want its movie", tune.MediaItemID, err)
	}
}

// TestGuideOfOneChannelFollowsTheChannelReadDB pins the single-channel guide
// page against the real store. It is the row GuideWindow lays out for that
// channel and profile, under the profile's own lineup revision, and the
// channel is found as the channel read finds it: one the profile unlisted by
// hiding its collection still has a row.
func TestGuideOfOneChannelFollowsTheChannelReadDB(t *testing.T) {
	f := newProjectionFixture(t)
	ctx := context.Background()
	other := f.addLibrary(t, "other")
	slots := f.addSlots(t, f.channelID,
		f.addMovie(t, movie{Name: "open", Folder: f.folderID}), f.addMovie(t, movie{Name: "hidden", Folder: other}))
	collection := f.addCollection(t, "one", f.channelID)
	adult, restricted := f.addProfile(t, "adult", false), f.addProfile(t, "restricted", false)
	restricted.AllowedLibraryIDs = []int{f.folderID}
	query := GuideQuery{ChannelID: f.channelID, Limit: 25, From: f.start, To: f.start.Add(3 * time.Hour)}

	for name, c := range map[string]struct {
		profile access.Scope
		shown   int
	}{"adult": {adult, len(slots)}, "restricted": {restricted, 1}} {
		profile := c.profile
		page, err := f.projector.GuidePage(ctx, profile, query)
		if err != nil {
			t.Fatalf("%s: guide of one channel: %v", name, err)
		}
		window, err := f.projector.GuideWindow(ctx, profile, []string{f.channelID}, query.From, query.To)
		if err != nil {
			t.Fatalf("%s: guide window: %v", name, err)
		}
		if page.Channels != 1 || len(page.Rows) != 1 || page.Rows[0].Channel.ID != f.channelID || page.LineupRevision != window.LineupRevision {
			t.Fatalf("%s: page = %d rows of %d channels at %s; want the one channel at %s", name, len(page.Rows), page.Channels, page.LineupRevision, window.LineupRevision)
		}
		got, want := page.Rows[0].Cells, window.Rows[0].Cells
		same := len(got) == len(want)
		for i := 0; same && i < len(got); i++ {
			same = got[i].StartAt.Equal(want[i].StartAt) && got[i].EndAt.Equal(want[i].EndAt) &&
				(got[i].Program == nil) == (want[i].Program == nil) && (got[i].Program == nil || got[i].Program.ID == want[i].Program.ID)
		}
		if !same {
			t.Errorf("%s: cells = %+v; want the guide window's %+v", name, got, want)
		}
		// The second slot's file is in a library the restricted profile
		// cannot see: its hour is unavailable time for it alone.
		shown := 0
		for _, cell := range got {
			if cell.Program != nil {
				shown++
			}
		}
		if shown != c.shown {
			t.Errorf("%s: the row shows %d programs, want %d", name, shown, c.shown)
		}
	}

	// A page past the one channel holds no row; the list filters are not
	// applied to a channel read by id.
	past := query
	past.Offset = 1
	if page, err := f.projector.GuidePage(ctx, adult, past); err != nil || len(page.Rows) != 0 || page.Channels != 1 {
		t.Errorf("a page past the channel = %d rows of %d, %v; want none of one", len(page.Rows), page.Channels, err)
	}

	// Hiding the only collection that shows the channel unlists it; the
	// channel list leaves it out and the row is still read by id.
	if err := f.projector.SetCollectionHidden(ctx, adult, collection, true); err != nil {
		t.Fatalf("hide collection: %v", err)
	}
	listed, _, err := f.projector.VisibleChannels(ctx, adult, ChannelQuery{})
	if err != nil {
		t.Fatalf("visible channels: %v", err)
	}
	if len(f.own(listed, f.channelID)) != 0 {
		t.Fatalf("the channel is still listed after its only collection was hidden")
	}
	if page, err := f.projector.GuidePage(ctx, adult, query); err != nil || len(page.Rows) != 1 || page.Rows[0].Channel.Listed {
		t.Errorf("guide of an unlisted channel = %d rows, %v; want its row, marked not listed", len(page.Rows), err)
	}
}

// TestGuideOfAChannelOutsideTheProjectionCostsTheChannelReadDB pins what the
// single-channel guide read tells about a channel the profile cannot see. A
// channel a child was not granted answers ErrNotFound at the cost of an id
// that never existed, which is the cost of the channel read itself: the
// lineup is read and no slot is, so neither the answer nor how long it takes
// tells a withheld channel from one that does not exist.
func TestGuideOfAChannelOutsideTheProjectionCostsTheChannelReadDB(t *testing.T) {
	f := newProjectionFixture(t)
	ctx := context.Background()
	f.addSlots(t, f.channelID, f.addMovie(t, movie{Name: "open", Folder: f.folderID}))
	second := f.addChannel(t, "Second", true, "")
	// The child is granted nothing, so it sees neither channel.
	child := f.addProfile(t, "child", true)
	query := GuideQuery{Limit: 25, From: f.start, To: f.start.Add(3 * time.Hour)}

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
	var costs []int64
	for _, id := range []string{f.channelID, second, "no-such-channel", "bad\x00id"} {
		q := query
		q.ChannelID = id
		guideCost, guideErr := cost(func() error { _, err := projector.GuidePage(ctx, child, q); return err })
		channelCost, channelErr := cost(func() error { _, err := projector.VisibleChannel(ctx, child, id); return err })
		if !errors.Is(guideErr, ErrNotFound) || !errors.Is(channelErr, ErrNotFound) {
			t.Errorf("channel %q for a child with no grant: guide %v, channel read %v; want ErrNotFound from both", id, guideErr, channelErr)
		}
		if guideCost != channelCost {
			t.Errorf("channel %q: the guide ran %d statements, the channel read %d: the guide read more than the lineup", id, guideCost, channelCost)
		}
		costs = append(costs, guideCost)
	}
	for _, c := range costs {
		if c != costs[0] {
			t.Errorf("the not-found guide reads ran %v statements; want the same for a withheld channel and one that never existed", costs)
			break
		}
	}
}
