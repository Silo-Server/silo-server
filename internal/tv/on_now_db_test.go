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

// onNowRow finds channelID's row on a page.
func onNowRow(page OnNowPage, channelID string) (OnNowRow, bool) {
	for _, row := range page.Rows {
		if row.Now.Channel.ID == channelID {
			return row, true
		}
	}
	return OnNowRow{}, false
}

// onNowFixture is a lineup of three channels: one with four slots (a film
// anyone may play, one in a second library, one rated for adults, and a
// fourth), one with nothing scheduled, and one outside the collection a child
// is granted.
type onNowFixture struct {
	*projectionFixture
	slots                     []Program
	empty, ungranted, granted string
	adult, restricted, capped access.Scope
	child, lone               access.Scope
}

func newOnNowFixture(t *testing.T) *onNowFixture {
	t.Helper()
	f := &onNowFixture{projectionFixture: newProjectionFixture(t)}
	other := f.addLibrary(t, "other")
	f.slots = f.addSlots(t, f.channelID,
		f.addMovie(t, movie{Name: "open", Folder: f.folderID}),
		f.addMovie(t, movie{Name: "elsewhere", Folder: other}),
		f.addMovie(t, movie{Name: "mature", Folder: f.folderID, Age: 17}),
		f.addMovie(t, movie{Name: "later", Folder: f.folderID}))
	f.empty = f.addChannel(t, "Empty", true, "")
	f.ungranted = f.addChannel(t, "Ungranted", true, "")
	f.addSlots(t, f.ungranted, f.addMovie(t, movie{Name: "ungranted", Folder: f.folderID}))
	f.granted = f.addCollection(t, "granted", f.channelID, f.empty)
	f.adult, f.restricted, f.capped = f.addProfile(t, "adult", false), f.addProfile(t, "restricted", false), f.addProfile(t, "capped", false)
	f.restricted.AllowedLibraryIDs = []int{f.folderID}
	// The fixture's films carry no rating but the one given an age.
	f.capped.MaxContentRating, f.capped.AllowUnratedContent = "PG-13", true
	f.child, f.lone = f.addProfile(t, "child", true), f.addProfile(t, "lone", true)
	f.grant(t, f.child, f.granted)
	return f
}

func (f *onNowFixture) owned() []string { return []string{f.channelID, f.empty, f.ungranted} }

func (f *onNowFixture) read(t *testing.T, profile access.Scope, at time.Time) OnNowPage {
	t.Helper()
	page, err := f.projector.OnNow(context.Background(), profile, OnNowQuery{Limit: MaxScheduledChannels, At: at})
	if err != nil {
		t.Fatalf("on now: %v", err)
	}
	return page
}

// onNowLine says what a tune answer has on air, and cellLine what a guide
// cell holds, in one comparable line.
func onNowLine(tune Tune) string {
	if tune.Program == nil {
		return fmt.Sprintf("nothing (%s) item %q", tune.Unavailable, tune.MediaItemID)
	}
	return fmt.Sprintf("%s item %q at %s", tune.Program.ID, tune.MediaItemID, tune.Position)
}

func cellLine(cell *GuideCell) string {
	if cell == nil {
		return "none"
	}
	return fmt.Sprintf("%s item %q from %s", cell.Program.ID, cell.MediaItemID, cell.StartAt.UTC().Format(time.RFC3339))
}

// nextProgram is the first cell after the first that holds a program.
func nextProgram(cells []GuideCell) *GuideCell {
	for i := 1; i < len(cells); i++ {
		if cells[i].Program != nil {
			return &cells[i]
		}
	}
	return nil
}

// TestOnNowShowsWhatTheTuneAndTheGuideShowDB pins the on-now read against
// the real store. For every profile and moment, a channel's row is in the
// page exactly when the channel list lists the channel; what it has on air
// is the tune answer for that channel, profile and instant, item included;
// and what is next is the first later program of the guide's own row. So
// the read is no second projection: a slot in a library a profile cannot
// see, a slot over its rating ceiling, and a channel a child was not
// granted show in it as they show in the guide, which is not at all.
func TestOnNowShowsWhatTheTuneAndTheGuideShowDB(t *testing.T) {
	f := newOnNowFixture(t)
	ctx := context.Background()
	profiles := map[string]access.Scope{"adult": f.adult, "restricted": f.restricted, "capped": f.capped, "child": f.child, "lone": f.lone}
	for name, profile := range profiles {
		for _, at := range []time.Time{f.start.Add(10 * time.Minute), f.start.Add(70 * time.Minute), f.start.Add(130 * time.Minute)} {
			page := f.read(t, profile, at)
			listed, revision, err := f.projector.VisibleChannels(ctx, profile, ChannelQuery{})
			if err != nil {
				t.Fatalf("%s: channels: %v", name, err)
			}
			if page.LineupRevision != revision || page.Channels != len(listed) || len(page.Rows) != len(listed) {
				t.Fatalf("%s at %s: page of %d rows of %d channels at %s; want the %d listed channels at %s",
					name, at, len(page.Rows), page.Channels, page.LineupRevision, len(listed), revision)
			}
			for i, channel := range listed {
				if page.Rows[i].Now.Channel.ID != channel.ID {
					t.Fatalf("%s at %s: row %d is %s, the channel list has %s there", name, at, i, page.Rows[i].Now.Channel.ID, channel.ID)
				}
			}
			for _, id := range f.own(listed, f.owned()...) {
				row, _ := onNowRow(page, id)
				tune, err := f.projector.CanTune(ctx, profile, id, at)
				if err != nil {
					t.Fatalf("%s: tune %s: %v", name, id, err)
				}
				if got, want := onNowLine(row.Now), onNowLine(tune); got != want {
					t.Errorf("%s at %s on %s: on-now has %s on air, a tune %s", name, at, id, got, want)
				}
				guide, err := f.projector.GuideWindow(ctx, profile, []string{id}, at, at.Add(onNowHorizon))
				if err != nil {
					t.Fatalf("%s: guide %s: %v", name, id, err)
				}
				next := nextProgram(guide.Rows[0].Cells)
				if got, want := cellLine(row.Next), cellLine(next); got != want || (next != nil && next.MediaItemID == "") {
					t.Errorf("%s at %s on %s: next is %s, the guide's next program is %s", name, at, id, got, want)
				}
			}
		}
	}
}

// TestOnNowLeavesOutWhatTheProfileMayNotPlayDB pins the rows themselves:
// what is next skips a slot the profile may not play and names nothing of
// it, a slot over a rating ceiling reads as nothing on air with no item, a
// channel with nothing scheduled still has a row, a child has rows for its
// granted channels alone and none without a grant, and the list filters are
// the channel list's.
func TestOnNowLeavesOutWhatTheProfileMayNotPlayDB(t *testing.T) {
	f := newOnNowFixture(t)
	ctx := context.Background()
	at := f.start.Add(10 * time.Minute)
	line := func(profile access.Scope, at time.Time, channelID string) string {
		row, ok := onNowRow(f.read(t, profile, at), channelID)
		if !ok {
			return "no row"
		}
		next := "none"
		if row.Next != nil {
			next = row.Next.Program.ID
		}
		if row.Now.Program == nil {
			return fmt.Sprintf("nothing (%s) item %q, next %s", row.Now.Unavailable, row.Now.MediaItemID, next)
		}
		return fmt.Sprintf("%s, next %s", row.Now.Program.ID, next)
	}
	for name, c := range map[string]struct{ got, want string }{
		"restricted, past the slot in another library": {line(f.restricted, at, f.channelID), f.slots[0].ID + ", next " + f.slots[2].ID},
		"capped at the first slot":                     {line(f.capped, at, f.channelID), f.slots[0].ID + ", next " + f.slots[1].ID},
		"capped during the slot over its ceiling": {line(f.capped, f.start.Add(130*time.Minute), f.channelID),
			`nothing (no_program) item "", next ` + f.slots[3].ID},
		"a channel with nothing scheduled":    {line(f.adult, at, f.empty), `nothing (no_program) item "", next none`},
		"a channel the child was not granted": {line(f.child, at, f.ungranted), "no row"},
		"a channel the child was granted":     {line(f.child, at, f.channelID), f.slots[0].ID + ", next " + f.slots[1].ID},
	} {
		if c.got != c.want {
			t.Errorf("%s: %s; want %s", name, c.got, c.want)
		}
	}
	if own := f.own(visibleOf(f.read(t, f.child, at)), f.owned()...); len(own) != 2 {
		t.Errorf("the child's page holds %v; want its two granted channels", own)
	}
	if page := f.read(t, f.lone, at); len(page.Rows) != 0 || page.Channels != 0 {
		t.Errorf("a child with no grant has %d rows of %d channels; want none", len(page.Rows), page.Channels)
	}
	inCollection, err := f.projector.OnNow(ctx, f.adult, OnNowQuery{ChannelQuery: ChannelQuery{CollectionID: f.granted}, Limit: 1, Offset: 1, At: at})
	if err != nil || inCollection.Channels != 2 || len(inCollection.Rows) != 1 || inCollection.Rows[0].Now.Channel.ID != f.empty {
		t.Errorf("the second page of the collection = %+v, %v; want its second channel of two", inCollection.Rows, err)
	}
	if _, err := f.projector.OnNow(ctx, f.lone, OnNowQuery{ChannelQuery: ChannelQuery{CollectionID: f.granted}, Limit: 10, At: at}); !errors.Is(err, ErrNotFound) {
		t.Errorf("a collection the profile is not shown: %v, want ErrNotFound", err)
	}
}

// TestOnNowAgreesWithTheTuneOnALongTimelineDB pins the on-now read where a
// channel's timeline runs past the slots the read takes: fourteen hour-long
// slots, every third over a rating ceiling and every third in a second
// library. For an unrestricted, a rating-capped and a library-restricted
// profile, at each slot's start, ten minutes in and a millisecond before its
// end, what is on air is the tune's answer, and what is next is a later slot
// that profile may play.
func TestOnNowAgreesWithTheTuneOnALongTimelineDB(t *testing.T) {
	f := newProjectionFixture(t)
	ctx := context.Background()
	other := f.addLibrary(t, "other")
	files := make([]int, 14)
	for i := range files {
		m := movie{Name: fmt.Sprintf("film-%d", i), Folder: f.folderID}
		switch i % 3 {
		case 1:
			m.Age = 17
		case 2:
			m.Folder = other
		}
		files[i] = f.addMovie(t, m)
	}
	slots := f.addSlots(t, f.channelID, files...)
	adult, capped, restricted := f.addProfile(t, "adult", false), f.addProfile(t, "capped", false), f.addProfile(t, "restricted", false)
	capped.MaxContentRating, capped.AllowUnratedContent = "PG-13", true
	restricted.AllowedLibraryIDs = []int{f.folderID}
	for name, profile := range map[string]access.Scope{"adult": adult, "capped": capped, "restricted": restricted} {
		for i, slot := range slots {
			for _, at := range []time.Time{slot.StartAt, slot.StartAt.Add(10 * time.Minute), slot.EndAt.Add(-time.Millisecond)} {
				page, err := f.projector.OnNow(ctx, profile, OnNowQuery{Limit: MaxScheduledChannels, At: at})
				if err != nil {
					t.Fatalf("%s: on now: %v", name, err)
				}
				row, _ := onNowRow(page, f.channelID)
				tune, err := f.projector.CanTune(ctx, profile, f.channelID, at)
				if err != nil {
					t.Fatalf("%s: tune: %v", name, err)
				}
				if got, want := onNowLine(row.Now), onNowLine(tune); got != want {
					t.Errorf("%s in slot %d at %s: on-now has %s on air, a tune %s", name, i, at, got, want)
				}
				if row.Next != nil && (!row.Next.StartAt.After(at) || row.Next.MediaItemID == "" || (tune.Program != nil && row.Next.Program.ID == tune.Program.ID)) {
					t.Errorf("%s in slot %d at %s: next is %s; want a later slot than the one on air, with its item", name, i, at, cellLine(row.Next))
				}
				// Six slots are read ahead, and no profile here is denied
				// more than two in a row, so there is a next until the
				// timeline's last playable slot.
				if last := len(slots) - 1 - i; row.Next == nil && last > 2 {
					t.Errorf("%s in slot %d at %s: nothing is next with %d slots still to come", name, i, at, last)
				}
			}
		}
	}
}

func visibleOf(page OnNowPage) []VisibleChannel {
	channels := make([]VisibleChannel, len(page.Rows))
	for i, row := range page.Rows {
		channels[i] = row.Now.Channel
	}
	return channels
}

// TestOnNowCostsTheSameForShortClipsDB pins what keeps the on-now read cheap
// at any lineup: a page runs the same number of statements for one channel
// of hour-long films and for that channel beside one whose timeline is
// thousands of one-minute clips, the clip channel's row is right, and the
// read fetches a bounded number of the clip channel's slots, not a window
// of them.
func TestOnNowCostsTheSameForShortClipsDB(t *testing.T) {
	f := newProjectionFixture(t)
	ctx := context.Background()
	film := f.addMovie(t, movie{Name: "film", Folder: f.folderID})
	f.addSlots(t, f.channelID, film, film, film)
	clips := f.addChannel(t, "Clips", true, "")
	// Two days back to two days ahead, a minute each: 5,760 slots.
	f.exec(t, `
		INSERT INTO tv_epg_programs (id, channel_id, start_at, end_at, title, origin, file_id)
		SELECT gen_random_uuid()::text, $1, at, at + interval '1 minute', 'clip', 'scheduled', $2
		FROM generate_series($3::timestamptz - interval '2 days', $3::timestamptz + interval '2 days' - interval '1 minute', interval '1 minute') AS at`,
		clips, film, f.start)
	adult := f.addProfile(t, "adult", false)
	both := f.addCollection(t, "both", f.channelID, clips)
	films := f.addCollection(t, "films", f.channelID)
	at := f.start.Add(90 * time.Second)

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
	cost := func(collection string) (OnNowPage, int64) {
		before := counted.n.Load()
		page, err := projector.OnNow(ctx, adult, OnNowQuery{ChannelQuery: ChannelQuery{CollectionID: collection}, Limit: 100, At: at})
		if err != nil {
			t.Fatalf("on now: %v", err)
		}
		return page, counted.n.Load() - before
	}
	_, filmCost := cost(films)
	page, bothCost := cost(both)
	before := counted.n.Load()
	if _, _, err := projector.VisibleChannels(ctx, adult, ChannelQuery{CollectionID: both}); err != nil {
		t.Fatalf("channels: %v", err)
	}
	listCost := counted.n.Load() - before
	t.Logf("an on-now page runs %d statements: the channel list's %d, one read of slots and one file check", bothCost, listCost)
	if filmCost != bothCost || bothCost != listCost+2 {
		t.Errorf("on-now ran %d statements for the film channel and %d with the clip channel beside it; want the channel list's %d and two more for both",
			filmCost, bothCost, listCost)
	}
	row, ok := onNowRow(page, clips)
	if !ok || row.Now.Program == nil || !row.Now.Program.StartAt.Equal(f.start.Add(time.Minute)) || row.Now.Position != 30*time.Second ||
		row.Next == nil || !row.Next.Program.StartAt.Equal(f.start.Add(2*time.Minute)) {
		t.Errorf("the clip channel's row = %+v next %+v; want the clip that started a minute in, thirty seconds into it, and the clip after", row.Now, row.Next)
	}
	// The read of slots is bounded by a count, not by time.
	around, err := f.repo.listSlotsAround(ctx, []string{f.channelID, clips}, at, onNowLookahead)
	if err != nil {
		t.Fatalf("slots around: %v", err)
	}
	perChannel := map[string]int{}
	for _, slot := range around {
		perChannel[slot.ChannelID]++
	}
	if perChannel[clips] != onNowLookahead+1 || perChannel[f.channelID] != 3 {
		t.Errorf("slots read: %v; want %d of the clip channel's thousands and the film channel's three", perChannel, onNowLookahead+1)
	}
}

// TestChannelBrandingIsStoredAndMovesTheLineupDB pins a channel's color and
// logo in the store: both are written and read back by every channel read,
// an edit of the channel's other fields keeps them, and a change to either
// moves the lineup revision of a profile that sees the channel, so a client
// holding the channel list reloads it.
func TestChannelBrandingIsStoredAndMovesTheLineupDB(t *testing.T) {
	f := newProjectionFixture(t)
	ctx := context.Background()
	adult := f.addProfile(t, "adult", false)
	channel, err := f.repo.GetChannel(ctx, f.channelID)
	if err != nil {
		t.Fatalf("read channel: %v", err)
	}
	revisions := []string{f.revision(t, adult)}
	channel.Color = "teal"
	if channel, err = f.repo.UpdateChannel(ctx, channel); err != nil || channel.Color != "teal" {
		t.Fatalf("set color: %+v, %v", channel, err)
	}
	revisions = append(revisions, f.revision(t, adult))
	ref := "tv-channel-images/" + channel.ID + "/logo/original.r1.webp"
	if channel, err = f.repo.SetChannelArtwork(ctx, channel.ID, channel.Revision, ref); err != nil || channel.ArtworkRef != ref || channel.Color != "teal" {
		t.Fatalf("set logo: %+v, %v", channel, err)
	}
	revisions = append(revisions, f.revision(t, adult))
	if _, err := f.repo.SetChannelArtwork(ctx, channel.ID, channel.Revision-1, ""); !errors.Is(err, ErrStaleRevision) {
		t.Errorf("a logo write at an old revision: %v, want ErrStaleRevision", err)
	}
	channel.Name = f.prefix + "renamed"
	if channel, err = f.repo.UpdateChannel(ctx, channel); err != nil || channel.ArtworkRef != ref || channel.Color != "teal" {
		t.Fatalf("rename: %+v, %v; want the color and the logo kept", channel, err)
	}
	if revisions[0] == revisions[1] || revisions[1] == revisions[2] {
		t.Errorf("lineup revisions %v; want a new one after the color and after the logo", revisions)
	}
	visible, err := f.projector.VisibleChannel(ctx, adult, channel.ID)
	if err != nil || visible.Color != "teal" || visible.ArtworkRef != ref {
		t.Errorf("the viewer's channel = %+v, %v; want its color and logo key", visible, err)
	}
	admin, err := f.repo.GetAdminChannel(ctx, channel.ID)
	if err != nil || admin.Color != "teal" || admin.ArtworkRef != ref {
		t.Errorf("the admin's channel = %+v, %v; want its color and logo key", admin.Channel, err)
	}
}
