package tv

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
)

// guideText is a channel's row as a test reads it: each cell as its hours
// from from, and "none", "-" for unavailable time, or the program's title.
func (f *liveFixture) guideText(t *testing.T, scope access.Scope, channelID string, from time.Time, hours int) (cells []string, none []Program) {
	t.Helper()
	guide, err := f.projector.GuideWindow(context.Background(), scope, []string{channelID}, from, from.Add(time.Duration(hours)*time.Hour))
	if err != nil || len(guide.Rows) != 1 {
		t.Fatalf("guide: %d rows, %v", len(guide.Rows), err)
	}
	for _, cell := range guide.Rows[0].Cells {
		what := "-"
		if cell.Program != nil {
			what = cell.Program.Title
			if cell.Program.Origin == ProgramOriginPlaceholder {
				what = "none"
				none = append(none, *cell.Program)
			}
		}
		cells = append(cells, cell.StartAt.Sub(from).String()+" "+what)
	}
	return cells, none
}

// TestTimeWithoutAListingIsOneSlotDB: a stretch of a live channel that no
// listing covers is one slot, however long and through whichever window it
// is read, with one id that reads back as the same slot; a program the
// profile may not see is not such time, and rows an older server stored for
// it are not read.
func TestTimeWithoutAListingIsOneSlotDB(t *testing.T) {
	f := newLiveFixture(t, true)
	ctx := context.Background()
	adult := f.addProfile(t, "adult", false)
	limited := restricted(f.addProfile(t, "limited", false), "PG-13", false)
	start := time.Now().UTC().Truncate(time.Hour)
	at := func(hours float64) time.Time { return start.Add(time.Duration(hours * float64(time.Hour))) }
	add := func(channelID, title, rating string, origin ProgramOrigin, from, to time.Time) {
		t.Helper()
		if _, err := f.repo.CreateProgram(ctx, Program{ChannelID: channelID, StartAt: from, EndAt: to, Title: title, Rating: rating, Origin: origin}); err != nil {
			t.Fatal(err)
		}
	}
	bare, busy, rated, blank := f.addLive(t, "Bare", ""), f.addLive(t, "Busy", ""), f.addLive(t, "Rated", "PG"), f.addLive(t, "Blank", "")
	if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET placeholder_seconds = 0 WHERE id = $1`, blank); err != nil {
		t.Fatal(err)
	}
	add(bare, "stored", "", ProgramOriginPlaceholder, at(0), at(1))
	add(busy, "one", "", ProgramOriginXMLTV, at(1), at(2))
	add(busy, "two", "", ProgramOriginXMLTV, at(2).Add(30*time.Second), at(3))
	add(busy, "stored", "", ProgramOriginPlaceholder, at(3), at(4))
	add(busy, "late", "", ProgramOriginXMLTV, at(8), at(9))
	add(rated, "mature", "R", ProgramOriginXMLTV, at(1), at(2))

	for _, c := range []struct {
		name    string
		scope   access.Scope
		channel string
		from    time.Time
		want    []string
	}{
		{"a channel with no guide", adult, bare, at(0), []string{"0s none"}},
		{"between, before and after listings", adult, busy, at(0), []string{"0s none", "1h0m0s one", "2h0m0s -", "2h0m30s two", "3h0m0s none"}},
		{"the same stretch from its middle", adult, busy, at(6), []string{"0s none", "2h0m0s late", "3h0m0s none"}},
		{"a hidden program", limited, rated, at(0), []string{"0s none", "1h0m0s -", "2h0m0s none"}},
		{"a channel the profile may see nothing on", limited, busy, at(0), []string{"0s -"}},
		{"a channel set to show nothing", adult, blank, at(0), []string{"0s -"}},
	} {
		if got, _ := f.guideText(t, c.scope, c.channel, c.from, 6); !slices.Equal(got, c.want) {
			t.Errorf("%s: %q; want %q", c.name, got, c.want)
		}
	}

	_, early := f.guideText(t, adult, busy, at(0), 6)
	_, late := f.guideText(t, adult, busy, at(6), 6)
	between := early[1]
	if between.ID != late[0].ID || !between.StartAt.Equal(at(3)) || !between.EndAt.Equal(at(8)) || between.Title != "Busy" {
		t.Errorf("the stretch reads %+v and %+v; want one slot from 3h to 8h with one id", between, late[0])
	}
	_, today := f.guideText(t, adult, bare, at(0), 6)
	_, tomorrow := f.guideText(t, adult, bare, at(30), 6)
	if today[0].ID != tomorrow[0].ID {
		t.Errorf("a channel with no guide has ids %q and %q; want one", today[0].ID, tomorrow[0].ID)
	}
	read, err := f.projector.VisibleProgram(ctx, adult, between.ID)
	if err != nil || read.ID != between.ID || !read.StartAt.Equal(at(3)) || !read.EndAt.Equal(at(8)) || read.Title != "Busy" {
		t.Errorf("read by id: %+v, %v", read, err)
	}
	page, err := f.projector.OnNow(ctx, adult, OnNowQuery{ChannelID: busy, Limit: 1, At: at(3.5), Upcoming: 5})
	if err != nil || len(page.Rows) != 1 {
		t.Fatalf("on now: %+v, %v", page, err)
	}
	row := page.Rows[0]
	if row.Now.Program == nil || row.Now.Program.ID != between.ID || row.Next == nil || row.Next.Program.Title != "late" || len(row.Upcoming) != 1 {
		t.Errorf("on now %+v, next %+v, %d upcoming; want the stretch, then only the next program", row.Now.Program, row.Next, len(row.Upcoming))
	}

	if _, err := f.projector.VisibleProgram(ctx, limited, between.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("a slot the guide hides from the profile: %v; want not found", err)
	}
	if _, err := f.pool.Exec(ctx, `DELETE FROM tv_epg_programs WHERE channel_id = $1 AND title = 'two'`, busy); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{between.ID, "nl.", "nl.zz", "nl.-1." + busy, "nl.0.no-such-channel"} {
		if _, err := f.projector.VisibleProgram(ctx, adult, id); !errors.Is(err, ErrNotFound) {
			t.Errorf("%q: %v; want not found", id, err)
		}
	}
}

// TestATuneAndOnNowEndTheSameSlotDB: in the last hour of a UTC day a tune of
// a channel with no guide has the slot On Now shows, which ends with the day.
func TestATuneAndOnNowEndTheSameSlotDB(t *testing.T) {
	f := newLiveFixture(t, true)
	adult, bare := f.addProfile(t, "adult", false), f.addLive(t, "Bare", "")
	midnight := time.Now().UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
	at := midnight.Add(-30 * time.Minute)
	tune, err := f.projector.CanTune(t.Context(), adult, bare, at)
	if err != nil || tune.Program == nil {
		t.Fatalf("tune %+v, %v", tune, err)
	}
	page, err := f.projector.OnNow(t.Context(), adult, OnNowQuery{ChannelID: bare, Limit: 1, At: at})
	if err != nil || len(page.Rows) != 1 || page.Rows[0].Now.Program == nil {
		t.Fatalf("on now %+v, %v", page, err)
	}
	if now := page.Rows[0].Now.Program; tune.Program.ID != now.ID || !tune.Program.EndAt.Equal(midnight) || !now.EndAt.Equal(midnight) {
		t.Errorf("a tune ends the slot at %s and On Now at %s; want both at %s", tune.Program.EndAt, now.EndAt, midnight)
	}
}
