package tv

import (
	"context"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
)

// layFiles puts one program for each of files end to end on a channel from
// at, each as long as length says for its place.
func (f *projectionFixture) layFiles(t *testing.T, channelID string, at time.Time, length func(i int) time.Duration, files ...int) []Program {
	t.Helper()
	slots := make([]Program, len(files))
	for i, fileID := range files {
		slot, err := f.repo.CreateProgram(context.Background(), Program{ChannelID: channelID, StartAt: at, EndAt: at.Add(length(i)),
			Title: "program", Origin: ProgramOriginScheduled, FileID: &fileID})
		if err != nil {
			t.Fatalf("create slot: %v", err)
		}
		slots[i], at = slot, slot.EndAt
	}
	return slots
}

// TestOnNowUsesEverySlotItReadDB pins that a program the read fetched is not
// dropped for starting more than a day ahead. After a two-hour program on
// air, five six-hour programs are all listed, the last of which starts
// twenty-five hours from the instant asked for. And after five five-hour
// programs a profile may not play, the sixth is what is next, twenty-five
// and a half hours ahead, with or without a list.
func TestOnNowUsesEverySlotItReadDB(t *testing.T) {
	f := newProjectionFixture(t)
	ctx := context.Background()
	other := f.addLibrary(t, "other")
	open, elsewhere := f.addMovie(t, movie{Name: "open", Folder: f.folderID}), f.addMovie(t, movie{Name: "elsewhere", Folder: other})
	adult, restricted := f.addProfile(t, "adult", false), f.addProfile(t, "restricted", false)
	restricted.AllowedLibraryIDs = []int{f.folderID}

	long := f.layFiles(t, f.channelID, f.start, func(i int) time.Duration {
		if i == 0 {
			return 2 * time.Hour
		}
		return 6 * time.Hour
	}, open, open, open, open, open, open)
	page, err := f.projector.OnNow(ctx, adult, OnNowQuery{ChannelID: f.channelID, Limit: 1, At: f.start.Add(time.Hour), Upcoming: 5})
	if err != nil || len(page.Rows[0].Upcoming) != 5 || page.Rows[0].Upcoming[4].Program.ID != long[5].ID {
		t.Errorf("five six-hour programs after the one on air: %d listed, %v; want all five, the last starting 25 hours ahead", len(page.Rows[0].Upcoming), err)
	}

	gap := f.addChannel(t, "Gap", true, "")
	slots := f.layFiles(t, gap, f.start, func(i int) time.Duration {
		if i == 0 {
			return time.Hour
		}
		return 5 * time.Hour
	}, open, elsewhere, elsewhere, elsewhere, elsewhere, elsewhere, open)
	for list := 0; list <= MaxOnNowUpcoming; list++ {
		page, err := f.projector.OnNow(ctx, restricted, OnNowQuery{ChannelID: gap, Limit: 1, At: f.start.Add(30 * time.Minute), Upcoming: list})
		if err != nil || page.Rows[0].Next == nil || page.Rows[0].Next.Program.ID != slots[6].ID || len(page.Rows[0].Upcoming) != min(list, 1) {
			t.Errorf("a list of %d past five withheld five-hour programs: next %+v, %d listed, %v; want the sixth program", list, page.Rows[0].Next, len(page.Rows[0].Upcoming), err)
		}
	}
}

// TestOnNowNextDoesNotDependOnTheListDB pins that what is next on a channel
// is one answer at one instant, whatever list is asked for, and that a
// shorter list is the start of a longer one. With zero to twelve programs a
// profile may not play between the one on air and the next it may, next is
// the same for every list length from none to five: that next program while
// it is among the ten slots the read looks ahead, and none past them. So
// asking for a longer list never reaches further, and cannot be used to
// count the programs in between.
func TestOnNowNextDoesNotDependOnTheListDB(t *testing.T) {
	f := newProjectionFixture(t)
	ctx := context.Background()
	other := f.addLibrary(t, "other")
	open, elsewhere := f.addMovie(t, movie{Name: "open", Folder: f.folderID}), f.addMovie(t, movie{Name: "elsewhere", Folder: other})
	restricted := f.addProfile(t, "restricted", false)
	restricted.AllowedLibraryIDs = []int{f.folderID}
	minute := func(int) time.Duration { return time.Minute }
	for withheld := 0; withheld <= 12; withheld++ {
		channel := f.addChannel(t, "Hidden", true, "")
		files := []int{open}
		for range withheld {
			files = append(files, elsewhere)
		}
		slots := f.layFiles(t, channel, f.start, minute, append(files, open, open, open, open, open, open, open)...)
		read := func(profile access.Scope, list int) OnNowRow {
			t.Helper()
			page, err := f.projector.OnNow(ctx, profile, OnNowQuery{ChannelID: channel, Limit: 1, At: f.start.Add(20 * time.Second), Upcoming: list})
			if err != nil || len(page.Rows) != 1 {
				t.Fatalf("on now: %v", err)
			}
			return page.Rows[0]
		}
		// The first playable program after the one on air is slot
		// withheld+1; the read looks ten slots ahead.
		wantNext, longest := "", read(restricted, MaxOnNowUpcoming)
		if withheld+1 <= onNowLookahead {
			wantNext = slots[withheld+1].ID
		}
		if want := min(MaxOnNowUpcoming, max(0, onNowLookahead-withheld)); len(longest.Upcoming) != want {
			t.Errorf("%d withheld: a list of five holds %d; want the %d playable programs among the ten slots read", withheld, len(longest.Upcoming), want)
		}
		for list := 0; list <= MaxOnNowUpcoming; list++ {
			row := read(restricted, list)
			next := ""
			if row.Next != nil {
				next = row.Next.Program.ID
			}
			if next != wantNext {
				t.Errorf("%d withheld, a list of %d: next is %q; want %q for every list", withheld, list, next, wantNext)
			}
			if want := min(list, len(longest.Upcoming)); len(row.Upcoming) != want {
				t.Errorf("%d withheld, a list of %d: %d listed; want the first %d of the list of five", withheld, list, len(row.Upcoming), want)
			}
			for i, cell := range row.Upcoming {
				if cell.Program.ID != longest.Upcoming[i].Program.ID {
					t.Errorf("%d withheld, a list of %d: entry %d is not the list of five's", withheld, list, i)
				}
			}
		}
	}
}
